package commands

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"

	"github.com/darkace1998/video-converter-common/configcheck"
	"github.com/darkace1998/video-converter-common/utils"
)

// Validate validates a configuration file.
func Validate(args []string) {
	if err := runValidate(args); err != nil {
		os.Exit(1)
	}
}

func runValidate(args []string) error {
	fs := flag.NewFlagSet("validate", flag.ExitOnError)
	configType := fs.String("type", "", "Config type: 'master' or 'worker' (required)")
	configPath := fs.String("file", "", "Path to config file (required)")
	masterURL := fs.String("master-url", "http://localhost:8080", "Master server URL for remote validation")
	local := fs.Bool("local", false, "Validate locally without connecting to master")
	_ = fs.Parse(args)

	if *configType == "" {
		slog.Error("Config type is required")
		slog.Info("Usage: video-converter-cli validate --type <master|worker> --file <config-file>")
		return errCommandFailed
	}

	if *configType != "master" && *configType != "worker" {
		slog.Error("Invalid config type. Must be 'master' or 'worker'")
		return errCommandFailed
	}

	if *configPath == "" {
		slog.Error("Config file path is required")
		slog.Info("Usage: video-converter-cli validate --type <master|worker> --file <config-file>")
		return errCommandFailed
	}

	// Read config file
	// #nosec G304 - configPath is from command-line args, not untrusted network input
	configData, err := os.ReadFile(*configPath)
	if err != nil {
		slog.Error("Failed to read config file", "error", err, "path", *configPath)
		return err
	}

	if *local {
		// Local validation
		errors := configcheck.Validate(*configType, configData)
		printValidationResult(*configPath, *configType, errors)
		if len(errors) > 0 {
			return errCommandFailed
		}
		return nil
	}

	// Remote validation via master server
	requestURL, err := utils.BuildURL(*masterURL, "/api/validate-config", url.Values{"type": []string{*configType}})
	if err != nil {
		slog.Error("Error building request URL", "error", err)
		return err
	}
	req, err := newMasterRequest(http.MethodPost, requestURL, bytes.NewReader(configData), "application/yaml")
	if err != nil {
		slog.Error("Error creating request", "error", err)
		return err
	}

	resp, err := doMasterRequest(req)
	if err != nil {
		slog.Error("Error connecting to master server", "error", err)
		slog.Info("Use --local flag to validate without master server")
		return err
	}
	defer func() {
		err := resp.Body.Close()
		if err != nil {
			slog.Error("Error closing response body", "error", err)
		}
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		slog.Error("Error reading response", "error", err)
		return err
	}

	if resp.StatusCode != http.StatusOK {
		slog.Error("Validation request failed", "status", resp.StatusCode)
		slog.Info(string(body))
		return errCommandFailed
	}

	var result map[string]any
	err = json.Unmarshal(body, &result)
	if err != nil {
		slog.Error("Error parsing response", "error", err)
		return err
	}

	var errors []string
	if errList, ok := result["errors"].([]any); ok {
		for _, e := range errList {
			if s, ok := e.(string); ok {
				errors = append(errors, s)
			}
		}
	}

	printValidationResult(*configPath, *configType, errors)
	if len(errors) > 0 {
		// Exit non-zero so scripts/CI can detect an invalid config, matching the
		// local-validation path above.
		return errCommandFailed
	}
	return nil
}

func printValidationResult(path, configType string, errors []string) {
	if len(errors) == 0 {
		slog.Info("✅ Configuration is valid",
			"file", path,
			"type", configType)
	} else {
		slog.Error("❌ Configuration validation failed",
			"file", path,
			"type", configType)
		slog.Info("")
		slog.Info("Errors found:")
		for i, e := range errors {
			slog.Info(fmt.Sprintf("  %d. %s", i+1, e))
		}
	}
}
