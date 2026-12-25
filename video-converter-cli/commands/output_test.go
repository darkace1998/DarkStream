//go:build unix

package commands

import (
	"bytes"
	"log/slog"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

const keyJobs = "jobs"

// captureLog returns what fn reports through slog.
func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	fn()
	return buf.String()
}

func TestStatusCountsCancelledJobs(t *testing.T) {
	stats := map[string]any{statusCompleted: 3.0, statusFailed: 1.0, statusCancelled: 2.0}
	out := captureLog(t, func() { printStatusTable(stats) })
	for _, want := range []string{"Cancelled: 2", "Total: 6", "75.0%"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing in %s", want, out)
		}
	}
}

func TestJobsTableShowsCancelledJobs(t *testing.T) {
	result := map[string]any{"count": 1.0, keyJobs: []any{
		map[string]any{"id": jobIDOne, "status": statusCancelled, "source_path": "/a.mp4"},
	}}
	if out := captureLog(t, func() { printJobsTable(result, "") }); !strings.Contains(out, jobIDOne) {
		t.Errorf("cancelled job missing in %s", out)
	}
}

func TestJobsCSVIsComplete(t *testing.T) {
	want := []string{strings.Repeat("a", 16), "/videos/" + strings.Repeat("b", 80), strings.Repeat("c", 80), "2026-01-02T03:04:05Z"}
	_, rows := jobsToCSV(map[string]any{keyJobs: []any{map[string]any{
		"id": want[0], "source_path": want[1], "error_message": want[2], "created_at": want[3],
	}}})
	line := strings.Join(rows[0], ",")
	for _, value := range want {
		if !strings.Contains(line, value) {
			t.Errorf("%q missing in %q", value, line)
		}
	}
}

func TestStatsCSVOrderIsStable(t *testing.T) {
	_, rows := statsToCSV(map[string]any{keyJobs: map[string]any{statusPending: 1.0, statusCompleted: 2.0, statusFailed: 3.0}})
	got := make([]string, 0, len(rows))
	for _, row := range rows {
		got = append(got, strings.Join(row, "="))
	}
	if want := "jobs_completed=2 jobs_failed=3 jobs_pending=1"; strings.Join(got, " ") != want {
		t.Errorf("rows = %v, want %s", got, want)
	}
}

func TestTruncate(t *testing.T) {
	for _, tc := range []struct {
		in      string
		keepEnd bool
		want    string
	}{
		{"short", false, "short"},
		{"ääääääääää", false, "ääää..."},
		{"/path/ü.mp4", true, "....mp4"},
	} {
		if got := truncate(tc.in, 7, tc.keepEnd); got != tc.want {
			t.Errorf("truncate(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// The CLI must outlive the service it runs and pass signals on to it.
func TestRunForwardingSignals(t *testing.T) {
	var out bytes.Buffer
	cmd := exec.Command("sh", "-c", `trap 'echo stopped; exit 0' TERM; echo ready; while :; do sleep 0.05; done`)
	cmd.Stdout = &out
	go func() {
		time.Sleep(500 * time.Millisecond)
		_ = syscall.Kill(syscall.Getpid(), syscall.SIGTERM)
	}()
	if err := runForwardingSignals(cmd); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "stopped") {
		t.Errorf("output = %q", out.String())
	}
}
