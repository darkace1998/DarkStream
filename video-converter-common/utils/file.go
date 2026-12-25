package utils

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// FileExists checks if a file exists and is not a directory
func FileExists(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return !info.IsDir()
}

// DirExists checks if a directory exists
func DirExists(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return info.IsDir()
}

// EnsureDir creates a directory if it doesn't exist
func EnsureDir(path string) error {
	if !DirExists(path) {
		err := os.MkdirAll(path, 0o750)
		if err != nil {
			return fmt.Errorf("failed to create directory: %w", err)
		}
	}
	return nil
}

// GetFileSize returns the size of a file in bytes
func GetFileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("failed to get file info: %w", err)
	}
	return info.Size(), nil
}

// GetRelativePath returns the relative path between two paths
func GetRelativePath(basePath, targetPath string) (string, error) {
	relPath, err := filepath.Rel(basePath, targetPath)
	if err != nil {
		return "", fmt.Errorf("failed to get relative path: %w", err)
	}
	return relPath, nil
}

// ValidatePathWithinBase validates that targetPath is within basePath and prevents path traversal.
// It returns an error if:
// - targetPath attempts to escape basePath (e.g., using ../)
// - targetPath contains suspicious patterns
// - Paths cannot be resolved to absolute paths
//
// Parameters:
//   - basePath: The allowed base directory (e.g., /mnt/storage/videos)
//   - targetPath: The path to validate (can be relative or absolute)
//
// Returns:
//   - The cleaned absolute path if valid
//   - An error if the path is invalid or attempts traversal
func ValidatePathWithinBase(basePath, targetPath string) (string, error) {
	// An empty base would silently resolve to the current working directory and
	// allow everything below it.
	if basePath == "" {
		return "", errors.New("base path is empty")
	}
	if strings.Contains(targetPath, "\x00") {
		return "", errors.New("path contains null byte")
	}

	// Convert both paths to absolute paths
	absBase, err := filepath.Abs(basePath)
	if err != nil {
		return "", fmt.Errorf("failed to get absolute base path: %w", err)
	}

	// Clean the base path to remove any .., ., or duplicate separators
	absBase = filepath.Clean(absBase)

	// If targetPath is relative, join it with basePath first
	var absTarget string
	if filepath.IsAbs(targetPath) {
		absTarget = targetPath
	} else {
		absTarget = filepath.Join(absBase, targetPath)
	}

	// Clean the target path to resolve .., ., and duplicate separators
	absTarget = filepath.Clean(absTarget)

	// Resolve symlinks so a link inside the base directory cannot point
	// outside it. Neither path has to exist completely yet (uploads create
	// missing output directories), so the longest existing part is resolved
	// and the remaining components are appended unchanged.
	absBase, err = resolveExistingPrefix(absBase)
	if err != nil {
		return "", fmt.Errorf("failed to resolve base path: %w", err)
	}
	absTarget, err = resolveExistingPrefix(absTarget)
	if err != nil {
		return "", fmt.Errorf("failed to resolve path: %w", err)
	}

	// Early detection: Check for explicit ".." components in the original input
	// This catches obvious path traversal attempts before processing
	// Note: This is defense in depth - the final validation is done after cleaning
	// URL encoding is not a concern here as these are file system paths, not URLs
	pathComponents := strings.Split(filepath.ToSlash(targetPath), "/")
	if slices.Contains(pathComponents, "..") {
		return "", fmt.Errorf("path contains suspicious traversal pattern: %s", targetPath)
	}

	// Authoritative validation: Ensure the cleaned, resolved path is within the base directory
	// Use filepath.Rel to check if target is within base after all path manipulation
	relPath, err := filepath.Rel(absBase, absTarget)
	if err != nil {
		return "", fmt.Errorf("failed to compute relative path: %w", err)
	}

	// If the relative path is ".." or steps up through a ".." path segment, the
	// target is outside base. Checking for the ".." segment specifically (rather
	// than any "" prefix) avoids rejecting legitimate in-base names that merely
	// begin with two dots, e.g. "<base>/..config".
	if relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path traversal detected: %s attempts to escape %s", targetPath, basePath)
	}

	return absTarget, nil
}

// resolveExistingPrefix resolves symlinks in the longest existing prefix of an
// absolute, cleaned path and re-appends the components that do not exist yet.
// A symlink that cannot be resolved (dangling or looping) is an error, because
// writing through it would land at a location that was never validated.
func resolveExistingPrefix(path string) (string, error) {
	missing := ""
	for current := path; ; {
		_, statErr := os.Lstat(current)
		if statErr == nil {
			resolved, err := filepath.EvalSymlinks(current)
			if err != nil {
				return "", fmt.Errorf("failed to resolve symlinks: %w", err)
			}
			return filepath.Join(resolved, missing), nil
		}

		parent := filepath.Dir(current)
		if parent == current {
			return path, nil
		}
		missing = filepath.Join(filepath.Base(current), missing)
		current = parent
	}
}

// ValidatePathInAllowedDirs validates that a path is within one of the allowed base directories.
// This is useful when multiple allowed directories exist (e.g., source and output directories).
//
// Parameters:
//   - allowedDirs: List of allowed base directories
//   - targetPath: The path to validate
//
// Returns:
//   - The cleaned absolute path if valid
//   - An error if the path is not within any allowed directory
func ValidatePathInAllowedDirs(allowedDirs []string, targetPath string) (string, error) {
	if len(allowedDirs) == 0 {
		return "", fmt.Errorf("no allowed directories configured")
	}

	// Try to validate against each allowed directory
	var lastErr error
	for _, baseDir := range allowedDirs {
		validPath, err := ValidatePathWithinBase(baseDir, targetPath)
		if err == nil {
			return validPath, nil
		}
		lastErr = err
	}

	// Path is not within any allowed directory
	return "", fmt.Errorf("path not in any allowed directory: %w", lastErr)
}
