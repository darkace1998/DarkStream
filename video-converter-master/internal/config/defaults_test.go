package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"
	"github.com/stretchr/testify/require"
)

// The generated file only holds server/database/logging. A second start used
// to read it onto a zero config, so scanning silently stopped after a restart.
func TestLoadOrGenerate_SecondStartKeepsDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")

	first, err := LoadOrGenerate(path)
	require.NoError(t, err)
	second, err := LoadOrGenerate(path)
	require.NoError(t, err)
	require.Equal(t, first, second)

	second.NormalizeScanLocations()
	require.Len(t, second.Scanner.Locations, 1)
}

func TestLoadOrGenerate_DeletedLocationsStayDeleted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	_, err := LoadOrGenerate(path)
	require.NoError(t, err)

	require.NoError(t, NewPersister(path).UpdateScanLocations(nil))
	cfg, err := LoadOrGenerate(path)
	require.NoError(t, err)
	cfg.NormalizeScanLocations()
	require.Empty(t, cfg.Scanner.Locations)
}

func TestLoadOrGenerate_RecursiveDepth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := `scanner:
  locations:
    - {id: omitted, root_path: /a, output_base: /o}
    - {id: rootonly, root_path: /b, output_base: /o, recursive_depth: 0}
    - {id: two, root_path: /c, output_base: /o, recursive_depth: 2}
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	cfg, err := LoadOrGenerate(path)
	require.NoError(t, err)
	cfg.NormalizeScanLocations()
	require.Len(t, cfg.Scanner.Locations, 3)
	require.Equal(t, -1, cfg.Scanner.Locations[0].RecursiveDepth)
	require.Equal(t, 0, cfg.Scanner.Locations[1].RecursiveDepth)
	require.Equal(t, 2, cfg.Scanner.Locations[2].RecursiveDepth)
	require.NotEmpty(t, cfg.Scanner.Locations[0].VideoExtensions)
	require.Equal(t, 8080, cfg.Server.Port)
}

// A partially filled worker_defaults section used to be stored with zeros,
// which failed validation on the next start and reset every runtime change.
func TestNewManager_PartialWorkerDefaultsSurviveRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "active-config.json")
	defaults := &models.ConversionSettings{Codec: constants.CodecH264}

	m, err := NewManager(path, defaults, &WorkerConfig{Concurrency: 2, HeartbeatInterval: 90})
	require.NoError(t, err)
	cfg := m.Get()
	require.Equal(t, constants.MaxHeartbeatSeconds, cfg.Worker.HeartbeatInterval)
	cfg.Video.Codec = "hevc_nvenc"
	require.NoError(t, m.Update(cfg))

	reloaded, err := NewManager(path, defaults, nil)
	require.NoError(t, err)
	require.Equal(t, "hevc_nvenc", reloaded.Get().Video.Codec)
	require.Equal(t, 2, reloaded.Get().Worker.Concurrency)
}

func TestManagerUpdate_Rejections(t *testing.T) {
	tests := map[string]struct {
		change func(*ActiveConfig)
		field  string
	}{
		"unknown hardware encoder": {func(c *ActiveConfig) { c.Video.Codec = "h264_foo" }, "video.codec"},
		"heartbeat above limit":    {func(c *ActiveConfig) { c.Worker.HeartbeatInterval = constants.WorkerOfflineSeconds }, "worker.heartbeat_interval"},
		"negative bandwidth":       {func(c *ActiveConfig) { c.Worker.BandwidthLimit = -1 }, "worker.bandwidth_limit"},
		"webm with h264":           {func(c *ActiveConfig) { c.Output.Format = constants.FormatWebM }, "video.codec"},
		"avi with opus": {func(c *ActiveConfig) {
			c.Output.Format = constants.FormatAVI
			c.Audio.Codec = constants.AudioCodecOPUS
		}, "audio.codec"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			m, err := NewManager(filepath.Join(t.TempDir(), "a.json"), &models.ConversionSettings{Codec: constants.CodecH264}, nil)
			require.NoError(t, err)
			cfg := m.Get()
			tc.change(cfg)
			var verrs *ValidationErrors
			require.True(t, errors.As(m.Update(cfg), &verrs))
			require.Equal(t, tc.field, verrs.Errors[0].Field)
		})
	}
}

func TestManagerUpdate_ConcurrentWritesKeepNewestVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "active-config.json")
	m, err := NewManager(path, &models.ConversionSettings{Codec: constants.CodecH264}, nil)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := m.Update(m.Get()); err != nil {
				t.Errorf("Update: %v", err)
			}
		})
	}
	wg.Wait()

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var stored ActiveConfig
	require.NoError(t, json.Unmarshal(data, &stored))
	require.Equal(t, m.Get().Version, stored.Version)
}
