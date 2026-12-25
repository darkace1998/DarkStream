package commands

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateLocal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	for content, valid := range map[string]bool{
		"scanner:\n  root_path: /videos\n  output_base: /converted\n": true,
		// Contains every keyword but is no YAML the master could read.
		"server: port: scanner: root_path: database:": false,
		"":                        false,
		"server:\n  port: 8080\n": false,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		err := runValidate([]string{"--type", "master", "--file", path, "--local"})
		if (err == nil) != valid {
			t.Errorf("runValidate(%q) = %v, want valid=%v", content, err, valid)
		}
	}
}
