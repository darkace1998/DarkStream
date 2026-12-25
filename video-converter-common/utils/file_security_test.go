package utils

import (
	"path/filepath"
	"strings"
	"testing"

	"os"
)

const (
	// errSuspiciousTraversal is the substring expected in errors raised for
	// paths containing a suspicious traversal pattern.
	errSuspiciousTraversal = "suspicious traversal pattern"
	// testTmpBasePath is the base path used by the path-sanitization table tests.
	testTmpBasePath = "/tmp/test"
)

func TestValidatePathWithinBase(t *testing.T) {
	// Use a temporary base path for testing
	basePath := "/mnt/storage/videos"

	tests := []struct {
		name        string
		basePath    string
		targetPath  string
		shouldError bool
		errContains string
	}{
		{
			name:        "valid relative path",
			basePath:    basePath,
			targetPath:  "subdir/video.mp4",
			shouldError: false,
		},
		{
			name:        "valid absolute path within base",
			basePath:    basePath,
			targetPath:  "/mnt/storage/videos/subdir/video.mp4",
			shouldError: false,
		},
		{
			name:        "path traversal with ../",
			basePath:    basePath,
			targetPath:  "../../../etc/passwd",
			shouldError: true,
			errContains: errSuspiciousTraversal,
		},
		{
			name:        "path traversal with absolute path",
			basePath:    basePath,
			targetPath:  "/etc/passwd",
			shouldError: true,
			errContains: "path traversal detected",
		},
		{
			name:        "path with .. in the middle",
			basePath:    basePath,
			targetPath:  "subdir/../../../etc/passwd",
			shouldError: true,
			errContains: errSuspiciousTraversal,
		},
		{
			name:        "valid path with similar name",
			basePath:    basePath,
			targetPath:  "video..mp4",
			shouldError: false,
		},
		{
			name:        "path with null byte",
			basePath:    basePath,
			targetPath:  "video\x00.mp4",
			shouldError: true,
			errContains: "null byte",
		},
		{
			name:        "empty target path",
			basePath:    basePath,
			targetPath:  "",
			shouldError: false, // Empty path resolves to base path
		},
		{
			name:        "path exactly at base",
			basePath:    basePath,
			targetPath:  basePath,
			shouldError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ValidatePathWithinBase(tt.basePath, tt.targetPath)

			if tt.shouldError {
				if err == nil {
					t.Errorf("expected error but got none, result: %s", result)
				} else if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("expected error containing %q, got: %v", tt.errContains, err)
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				// Verify result is absolute and clean
				if !filepath.IsAbs(result) {
					t.Errorf("expected absolute path, got: %s", result)
				}
			}
		})
	}
}

func TestValidatePathInAllowedDirs(t *testing.T) {
	sourceDir := "/mnt/storage/videos"
	outputDir := "/mnt/storage/converted"

	tests := []struct {
		name        string
		allowedDirs []string
		targetPath  string
		shouldError bool
		errContains string
	}{
		{
			name:        "valid path in source dir",
			allowedDirs: []string{sourceDir, outputDir},
			targetPath:  "/mnt/storage/videos/video.mp4",
			shouldError: false,
		},
		{
			name:        "valid path in output dir",
			allowedDirs: []string{sourceDir, outputDir},
			targetPath:  "/mnt/storage/converted/video.mp4",
			shouldError: false,
		},
		{
			name:        "invalid path outside allowed dirs",
			allowedDirs: []string{sourceDir, outputDir},
			targetPath:  "/etc/passwd",
			shouldError: true,
			errContains: "not in any allowed directory",
		},
		{
			name:        "path traversal attempt",
			allowedDirs: []string{sourceDir, outputDir},
			targetPath:  "/mnt/storage/videos/../../../etc/passwd",
			shouldError: true,
			errContains: errSuspiciousTraversal,
		},
		{
			name:        "empty allowed dirs",
			allowedDirs: []string{},
			targetPath:  "/mnt/storage/videos/video.mp4",
			shouldError: true,
			errContains: "no allowed directories",
		},
		{
			name:        "relative path in source dir",
			allowedDirs: []string{sourceDir, outputDir},
			targetPath:  "video.mp4",
			shouldError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ValidatePathInAllowedDirs(tt.allowedDirs, tt.targetPath)

			if tt.shouldError {
				if err == nil {
					t.Errorf("expected error but got none, result: %s", result)
				} else if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("expected error containing %q, got: %v", tt.errContains, err)
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				// Verify result is absolute
				if !filepath.IsAbs(result) {
					t.Errorf("expected absolute path, got: %s", result)
				}
			}
		})
	}
}

func TestValidatePathWithinBase_EdgeCases(t *testing.T) {
	tests := []struct {
		name        string
		basePath    string
		targetPath  string
		shouldError bool
		description string
	}{
		{
			name:        "double dot in filename",
			basePath:    testTmpBasePath,
			targetPath:  "file..txt",
			shouldError: false,
			description: "Double dots in filename should be allowed",
		},
		{
			name:        "hidden file",
			basePath:    testTmpBasePath,
			targetPath:  ".hidden",
			shouldError: false,
			description: "Hidden files should be allowed",
		},
		{
			name:        "hidden directory",
			basePath:    testTmpBasePath,
			targetPath:  ".hidden/file.txt",
			shouldError: false,
			description: "Hidden directories should be allowed",
		},
		{
			name:        "multiple slashes",
			basePath:    testTmpBasePath,
			targetPath:  "dir//file.txt",
			shouldError: false,
			description: "Multiple slashes should be normalized",
		},
		{
			name:        "trailing slash",
			basePath:    testTmpBasePath,
			targetPath:  "dir/",
			shouldError: false,
			description: "Trailing slash should be handled",
		},
		{
			name:        "symbolic link name (not actual symlink)",
			basePath:    testTmpBasePath,
			targetPath:  "symlink.txt",
			shouldError: false,
			description: "File named symlink should be allowed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ValidatePathWithinBase(tt.basePath, tt.targetPath)

			if tt.shouldError {
				if err == nil {
					t.Errorf("%s: expected error but got none, result: %s", tt.description, result)
				}
			} else {
				if err != nil {
					t.Errorf("%s: unexpected error: %v", tt.description, err)
				}
			}
		})
	}
}

func TestValidatePathWithinBaseRejectsSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link.txt")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidatePathWithinBase(base, link); err == nil {
		t.Error("symlink inside base pointing outside must be rejected")
	}
	// A real file inside base still passes.
	realFile := filepath.Join(base, "real.txt")
	if err := os.WriteFile(realFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidatePathWithinBase(base, realFile); err != nil {
		t.Errorf("regular in-base file rejected: %v", err)
	}
	// A not-yet-existing target inside base passes (parent resolved).
	if _, err := ValidatePathWithinBase(base, filepath.Join(base, "newfile.txt")); err != nil {
		t.Errorf("non-existent in-base target rejected: %v", err)
	}
}

// Missing directories below a symlink must not hide where the link points.
func TestValidatePathWithinBaseResolvesDeepSymlinks(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(base, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "missing"), filepath.Join(base, "dangling")); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"escape/new/deeper/file.mp4", "dangling", "dangling/file.mp4"} {
		if got, err := ValidatePathWithinBase(base, target); err == nil {
			t.Errorf("%s: escaped to %s", target, got)
		}
	}
}

// A base reached through a symlink must accept targets in directories that do
// not exist yet.
func TestValidatePathWithinBaseAcceptsSymlinkedBase(t *testing.T) {
	realBase := t.TempDir()
	link := filepath.Join(t.TempDir(), "media")
	if err := os.Symlink(realBase, link); err != nil {
		t.Fatal(err)
	}
	got, err := ValidatePathWithinBase(link, filepath.Join(link, "new", "deeper", "file.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(realBase)
	if err != nil {
		t.Fatal(err)
	}
	if want = filepath.Join(want, "new", "deeper", "file.mp4"); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestValidatePathWithinBaseRejectsEmptyBase(t *testing.T) {
	if _, err := ValidatePathWithinBase("", "file.mp4"); err == nil {
		t.Error("empty base must be rejected instead of meaning the working directory")
	}
}
