package config

import (
	"fmt"

	"github.com/darkace1998/video-converter-common/models"
	"gopkg.in/yaml.v3"
)

// applyDefaults fills settings that data does not mention with the built-in
// defaults. Sections missing entirely (the auto-generated file only holds
// server, database and logging) get their complete default section, so a master
// behaves the same on its second start as on its first one. Settings that are
// present in the file are never changed.
func applyDefaults(cfg *models.MasterConfig, data []byte) error {
	doc := map[string]any{}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("failed to parse config file: %w", err)
	}
	def := models.DefaultMasterConfig()

	server := section(doc, "server")
	if _, ok := server["host"]; !ok {
		cfg.Server.Host = def.Server.Host
	}
	if _, ok := server["port"]; !ok {
		cfg.Server.Port = def.Server.Port
	}
	if cfg.Database.Path == "" {
		cfg.Database.Path = def.Database.Path
	}
	if doc["logging"] == nil {
		cfg.Logging = def.Logging
	}
	if doc["monitoring"] == nil {
		cfg.Monitoring = def.Monitoring
	}
	if doc["conversion"] == nil {
		cfg.Conversion = def.Conversion
	}
	if doc["worker_defaults"] == nil {
		cfg.WorkerDefaults = def.WorkerDefaults
	}
	if doc["scanner"] == nil {
		cfg.Scanner = def.Scanner
		return nil
	}
	applyScannerDefaults(cfg, section(doc, "scanner"), def)
	return nil
}

// applyScannerDefaults completes a partially filled scanner section.
func applyScannerDefaults(cfg *models.MasterConfig, scanner map[string]any, def *models.MasterConfig) {
	if len(cfg.Scanner.VideoExtensions) == 0 {
		cfg.Scanner.VideoExtensions = def.Scanner.VideoExtensions
	}
	if _, ok := scanner["recursive_depth"]; !ok {
		cfg.Scanner.RecursiveDepth = def.Scanner.RecursiveDepth
	}

	// An omitted recursive_depth inherits the scanner-level value; an explicit
	// 0 means "root only" and must be kept.
	locations, _ := scanner["locations"].([]any)
	for i := range cfg.Scanner.Locations {
		if i >= len(locations) {
			break
		}
		fields, _ := locations[i].(map[string]any)
		if _, ok := fields["recursive_depth"]; !ok {
			cfg.Scanner.Locations[i].RecursiveDepth = cfg.Scanner.RecursiveDepth
		}
	}
}

// section returns the named top-level mapping, or nil when it is missing or
// not a mapping. Reading keys from the nil result is safe.
func section(doc map[string]any, name string) map[string]any {
	values, _ := doc[name].(map[string]any)
	return values
}
