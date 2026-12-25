// Package configcheck validates master and worker configuration files. The master
// (POST /api/validate-config) and the CLI (validate --local) share it, so both
// give the same answer.
package configcheck

import (
	"bytes"
	"fmt"

	"github.com/darkace1998/video-converter-common/models"
	"gopkg.in/yaml.v3"
)

// Configuration types accepted by Validate.
const (
	TypeMaster = "master"
	TypeWorker = "worker"
)

const maxPort = 65535

// Validate checks the YAML content of a configuration file and returns the
// problems found. Settings that have a default may be left out.
func Validate(configType string, content []byte) []string {
	if len(bytes.TrimSpace(content)) == 0 {
		return []string{"Empty configuration"}
	}
	switch configType {
	case TypeMaster:
		var cfg models.MasterConfig
		if err := decodeStrict(content, &cfg); err != nil {
			return []string{err.Error()}
		}
		return validateMaster(&cfg)
	case TypeWorker:
		var cfg models.WorkerConfig
		if err := decodeStrict(content, &cfg); err != nil {
			return []string{err.Error()}
		}
		return validateWorker(&cfg)
	default:
		return []string{fmt.Sprintf("Unknown configuration type %q", configType)}
	}
}

func decodeStrict(content []byte, cfg any) error {
	dec := yaml.NewDecoder(bytes.NewReader(content))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		return fmt.Errorf("YAML parsing error: %w", err)
	}
	return nil
}

func validateWorker(cfg *models.WorkerConfig) []string {
	var problems []string
	if cfg.Worker.ID == "" {
		problems = append(problems, "Worker ID is required")
	}
	if cfg.Worker.MasterURL == "" {
		problems = append(problems, "Worker master_url is required")
	}
	if cfg.Worker.Concurrency < 0 {
		problems = append(problems, "Worker concurrency must not be negative")
	}
	return problems
}

func validateMaster(cfg *models.MasterConfig) []string {
	var problems []string
	if cfg.Server.Port < 0 || cfg.Server.Port > maxPort {
		problems = append(problems, "Invalid server port (must be 1-65535)")
	}
	if (cfg.Server.TLSCert == "") != (cfg.Server.TLSKey == "") {
		problems = append(problems, "server.tls_cert and server.tls_key must be set together")
	} else if cfg.Server.APIKey != "" && cfg.Server.TLSCert == "" {
		problems = append(problems, "server.api_key requires tls_cert and tls_key")
	}
	if cfg.Scanner.Locations == nil {
		if cfg.Scanner.RootPath == "" {
			problems = append(problems, "Scanner root_path or locations is required")
		}
		if cfg.Scanner.OutputBase == "" && !cfg.Scanner.ReplaceSource {
			problems = append(problems, "Scanner output_base is required")
		}
	}
	return append(problems, validateLocations(cfg.Scanner.Locations)...)
}

func validateLocations(locations []models.ScanLocation) []string {
	var problems []string
	seen := make(map[string]bool)
	for i := range locations {
		loc := &locations[i]
		if loc.ID == "" || seen[loc.ID] {
			problems = append(problems, fmt.Sprintf("Scanner location %d needs a unique id", i+1))
		}
		seen[loc.ID] = true
		if loc.RootPath == "" {
			problems = append(problems, fmt.Sprintf("Scanner location %q: root_path is required", loc.ID))
		}
		if loc.OutputBase == "" && !loc.ReplaceSource {
			problems = append(problems, fmt.Sprintf("Scanner location %q: output_base is required", loc.ID))
		}
	}
	return problems
}
