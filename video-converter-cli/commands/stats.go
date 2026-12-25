package commands

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/darkace1998/video-converter-cli/commands/formatter"
	"github.com/darkace1998/video-converter-common/utils"
)

// Stats displays detailed statistics about jobs and workers from the master server.
func Stats(args []string) {
	fs := flag.NewFlagSet("stats", flag.ExitOnError)
	masterURL := fs.String("master-url", "http://localhost:8080", "Master server URL")
	format := fs.String("format", "table", "Output format: table, json, csv")
	detailed := fs.Bool("detailed", false, "Show detailed metrics including workers")
	_ = fs.Parse(args)

	displayStats(*masterURL, *format, *detailed)
}

func displayStats(masterURL, format string, detailed bool) {
	if err := runDisplayStats(masterURL, format, detailed); err != nil {
		os.Exit(1)
	}
}

func runDisplayStats(masterURL, format string, detailed bool) error {
	url, err := utils.BuildURL(masterURL, "/api/stats", nil)
	if err != nil {
		slog.Error("Error building request URL", "error", err)
		return err
	}

	req, err := newMasterRequest(http.MethodGet, url, nil, "")
	if err != nil {
		slog.Error("Error creating request", "error", err)
		return err
	}

	resp, err := doMasterRequest(req)
	if err != nil {
		slog.Error("Error connecting to master server", "error", err)
		slog.Info(fmt.Sprintf("Make sure the master server is running at %s", masterURL))
		return err
	}
	defer func() {
		err := resp.Body.Close()
		if err != nil {
			slog.Error("Error closing response body", "error", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		slog.Error("Error: received status code from master server", "status", resp.StatusCode)
		if len(body) > 0 {
			slog.Info(string(body))
		}
		return errCommandFailed
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		slog.Error("Error reading response", "error", err)
		return err
	}

	var stats map[string]any
	err = json.Unmarshal(body, &stats)
	if err != nil {
		slog.Error("Error parsing response", "error", err)
		return err
	}

	// If detailed, also fetch workers
	var workerData map[string]any
	if detailed {
		workerData = fetchDetailedWorkerStats(masterURL)
	}

	out := formatter.New(os.Stdout, formatter.ParseFormat(format))

	switch formatter.ParseFormat(format) {
	case formatter.FormatJSON:
		if detailed && workerData != nil {
			stats["worker_details"] = workerData
		}
		_ = out.PrintJSON(stats)
	case formatter.FormatCSV:
		headers, rows := statsToCSV(stats)
		_ = out.PrintCSV(headers, rows)
	default:
		printStatsTable(stats, workerData, detailed)
	}
	return nil
}

// fetchDetailedWorkerStats retrieves worker statistics for the detailed view.
// Any failure is reported as a warning and results in a nil map, matching the
// best-effort semantics of the detailed stats display.
func fetchDetailedWorkerStats(masterURL string) map[string]any {
	workerURL, err := utils.BuildURL(masterURL, "/api/workers", nil)
	if err != nil {
		slog.Warn("Failed to build detailed worker stats URL", "error", err)
		return nil
	}
	workerReq, err := newMasterRequest(http.MethodGet, workerURL, nil, "")
	if err != nil {
		slog.Warn("Failed to create detailed worker stats request", "error", err)
		return nil
	}
	workerResp, err := doMasterRequest(workerReq)
	if err != nil {
		slog.Warn("Failed to fetch detailed worker stats", "error", err)
		return nil
	}
	defer func() {
		_ = workerResp.Body.Close()
	}()
	workerBody, err := io.ReadAll(workerResp.Body)
	if err != nil {
		slog.Warn("Failed to read detailed worker stats response", "error", err)
		return nil
	}
	if workerResp.StatusCode != http.StatusOK {
		slog.Warn("Failed to fetch detailed worker stats", "status", workerResp.StatusCode, "body", string(workerBody))
		return nil
	}
	var workerData map[string]any
	_ = json.Unmarshal(workerBody, &workerData)
	return workerData
}

func statsToCSV(stats map[string]any) ([]string, [][]string) {
	headers := []string{"Metric", "Value"}
	var rows [][]string

	// Job statistics
	if jobs, ok := stats["jobs"].(map[string]any); ok {
		for _, status := range slices.Sorted(maps.Keys(jobs)) {
			rows = append(rows, []string{"jobs_" + status, strconv.Itoa(getIntValue(jobs, status))})
		}
	}

	// Timestamp
	if timestamp, ok := stats["timestamp"].(string); ok {
		rows = append(rows, []string{"timestamp", timestamp})
	}

	return headers, rows
}

//nolint:gocognit // Statistics display with multiple data sources is inherently complex
func printStatsTable(stats map[string]any, workerData map[string]any, detailed bool) {
	slog.Info("📈 Detailed Statistics")
	slog.Info("")

	// Job statistics
	if jobs, ok := stats["jobs"].(map[string]any); ok {
		total := 0
		slog.Info("📋 Job Status:")

		// Print in order
		statusOrder := []string{statusCompleted, statusProcessing, statusPending, statusFailed, statusCancelled}
		for _, status := range statusOrder {
			if count, ok := jobs[status]; ok {
				icon := getStatusIcon(status)
				countInt := 0
				switch v := count.(type) {
				case float64:
					countInt = int(v)
				case int:
					countInt = v
				}
				total += countInt
				slog.Info(fmt.Sprintf("  %s %s: %d", icon, status, countInt))
			}
		}
		slog.Info("  ───────────────")
		slog.Info(fmt.Sprintf("  📊 Total: %d", total))
		slog.Info("")
	}

	// Workers summary
	if workerData != nil {
		slog.Info("👷 Workers:")

		count := getIntValue(workerData, "count")
		slog.Info(fmt.Sprintf("  ├─ Registered: %d", count))

		if wStats, ok := workerData["stats"].(map[string]any); ok {
			if vulkan, ok := wStats["vulkan_workers"]; ok {
				slog.Info(fmt.Sprintf("  ├─ Vulkan-capable: %v", vulkan))
			}
			if avgJobs, ok := wStats["average_active_jobs"].(float64); ok {
				slog.Info(fmt.Sprintf("  ├─ Avg Active Jobs: %.1f", avgJobs))
			}
			if avgCPU, ok := wStats["average_cpu_usage"].(float64); ok {
				slog.Info(fmt.Sprintf("  ├─ Avg CPU Usage: %.1f%%", avgCPU))
			}
			if avgMem, ok := wStats["average_memory_usage"].(float64); ok {
				slog.Info(fmt.Sprintf("  └─ Avg Memory Usage: %.1f%%", avgMem))
			}
		}
		slog.Info("")
	}

	// Additional metrics if detailed
	if detailed {
		slog.Info("📊 Metrics:")

		// Calculate some derived metrics
		if jobs, ok := stats["jobs"].(map[string]any); ok {
			completed := getIntValueFromAny(jobs[statusCompleted])
			failed := getIntValueFromAny(jobs[statusFailed])
			if completed+failed > 0 {
				successRate := float64(completed) / float64(completed+failed) * 100
				slog.Info(fmt.Sprintf("  ├─ Success Rate: %.1f%%", successRate))
			}

			processing := getIntValueFromAny(jobs[statusProcessing])
			pending := getIntValueFromAny(jobs[statusPending])
			if processing > 0 || pending > 0 {
				slog.Info(fmt.Sprintf("  ├─ Queue Depth: %d pending, %d processing", pending, processing))
			}
		}
		slog.Info("")
	}

	// Timestamp
	if timestamp, ok := stats["timestamp"].(string); ok {
		t, err := time.Parse(time.RFC3339, timestamp)
		if err == nil {
			slog.Info(fmt.Sprintf("Last updated: %s", t.Format("2006-01-02 15:04:05")))
		}
	}
}

func getIntValueFromAny(val any) int {
	switch v := val.(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return 0
}
