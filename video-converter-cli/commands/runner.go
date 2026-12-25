package commands

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

// runBinaryCommand is a shared helper to find and run a binary with a config file.
// It takes the command name (for help messages), the binary name, and the arguments.
func runBinaryCommand(cmdName, binaryName string, args []string) {
	_ = flag.NewFlagSet(cmdName, flag.ExitOnError)

	// Expect the config file path as the first positional argument
	if len(args) == 0 {
		slog.Error("config file path is required")
		slog.Info(fmt.Sprintf("Usage: video-converter-cli %s <config-file>", cmdName))
		os.Exit(1)
	}

	configPath := args[0]

	// Find the binary
	binaryPath, err := findBinary(binaryName)
	if err != nil {
		slog.Error("Error", "error", fmt.Sprintf("%v", err))
		slog.Info("")
		slog.Info(fmt.Sprintf("Please build the %s binary first:", cmdName))
		slog.Info(fmt.Sprintf("  cd %s", binaryName))
		slog.Info(fmt.Sprintf("  go build -o %s", binaryName))
		os.Exit(1)
	}

	// Execute the binary with the config
	// #nosec G204 - configPath is from command-line args, not user input from network
	cmd := exec.Command(binaryPath, "--config", configPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin

	err = runForwardingSignals(cmd)
	if err != nil {
		slog.Error(fmt.Sprintf("%s process failed", cmdName), "error", err)
		os.Exit(1)
	}
}

// runForwardingSignals runs cmd and stays alive until it has shut down.
// Otherwise a signal would end only the CLI and leave the service running
// without a parent. On Ctrl+C the terminal signals the service as well; a
// repeated signal does no harm.
func runForwardingSignals(cmd *exec.Cmd) error {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case sig := <-signals:
			_ = cmd.Process.Signal(sig)
		case err := <-done:
			return err
		}
	}
}

func findBinary(name string) (string, error) {
	candidates := []string{name}
	if alias := strings.TrimPrefix(name, "video-converter-"); alias != "" && alias != name {
		candidates = append(candidates, alias)
	}

	// Try to find in PATH
	for _, candidate := range candidates {
		path, err := exec.LookPath(candidate)
		if err == nil {
			return path, nil
		}
	}

	// Try to find in parent directory structure
	currentDir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current directory: %w", err)
	}

	for _, candidate := range candidates {
		// Try current directory
		localPath := filepath.Join(currentDir, name, candidate)
		_, err = os.Stat(localPath)
		if err == nil {
			return localPath, nil
		}

		// Try parent directory
		parentDir := filepath.Dir(currentDir)
		parentPath := filepath.Join(parentDir, name, candidate)
		_, err = os.Stat(parentPath)
		if err == nil {
			return parentPath, nil
		}
	}

	return "", fmt.Errorf("binary %s not found in PATH or local directories", name)
}
