package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sync"
	"time"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"

	"strings"
)

// ActiveConfig represents the current active configuration with metadata
type ActiveConfig struct {
	Video     VideoConfig  `json:"video"`
	Audio     AudioConfig  `json:"audio"`
	Output    OutputConfig `json:"output"`
	Worker    WorkerConfig `json:"worker"`
	UpdatedAt time.Time    `json:"updated_at"`
	Version   int          `json:"version"`
}

// VideoConfig holds video-related settings
type VideoConfig struct {
	Resolution string `json:"resolution"`
	Codec      string `json:"codec"`
	Bitrate    string `json:"bitrate"`
	Preset     string `json:"preset"`
	// HWAccel selects the ffmpeg -hwaccel decoder: "", "auto", "none",
	// "cuda", "vaapi", "qsv" or "vulkan". Empty keeps the legacy behavior
	// driven by worker.use_vulkan.
	HWAccel string `json:"hw_accel"`
}

// AudioConfig holds audio-related settings
type AudioConfig struct {
	Codec   string `json:"codec"`
	Bitrate string `json:"bitrate"`
}

// OutputConfig holds output-related settings
type OutputConfig struct {
	Format string `json:"format"`
}

// WorkerConfig holds worker-related settings
type WorkerConfig struct {
	Concurrency          int    `json:"concurrency"`
	HeartbeatInterval    int    `json:"heartbeat_interval"` // seconds
	JobCheckInterval     int    `json:"job_check_interval"` // seconds
	JobTimeout           int    `json:"job_timeout"`        // seconds
	MaxAPIRequestsPerMin int    `json:"max_api_requests_per_min"`
	DownloadTimeout      int    `json:"download_timeout"`  // seconds
	UploadTimeout        int    `json:"upload_timeout"`    // seconds
	MaxCacheSize         int64  `json:"max_cache_size"`    // bytes
	CacheCleanupAge      int    `json:"cache_cleanup_age"` // seconds
	BandwidthLimit       int64  `json:"bandwidth_limit"`   // bytes per second
	EnableResumeDownload bool   `json:"enable_resume_download"`
	UseVulkan            bool   `json:"use_vulkan"`
	FFmpegTimeout        int    `json:"ffmpeg_timeout"` // seconds
	LogLevel             string `json:"log_level"`
	LogFormat            string `json:"log_format"`
}

// Manager handles configuration state with thread-safe access
type Manager struct {
	mu       sync.RWMutex
	config   *ActiveConfig
	filePath string
	// saveMu serializes updates including their file write, so the file always
	// ends up holding the newest version. It is taken before mu.
	saveMu sync.Mutex
}

// NewManager creates a new configuration manager
// It loads existing config from JSON file or falls back to YAML defaults
func NewManager(jsonPath string, yamlDefaults *models.ConversionSettings, workerDefaults *WorkerConfig) (*Manager, error) {
	m := &Manager{
		filePath: jsonPath,
	}

	// Try to load from JSON file first
	cfg, loadErr := m.loadFromFile()
	if loadErr == nil {
		normalizeWorkerConfig(&cfg.Worker)
		// Validate loaded config to catch manually edited invalid configurations
		validErr := validateConfig(cfg)
		if validErr != nil {
			slog.Warn("Loaded config failed validation, using YAML defaults", "error", validErr)
		} else {
			m.config = cfg
			return m, nil
		}
	}

	// Get worker defaults (use defaults if not provided)
	worker := getDefaultWorkerConfig()
	if workerDefaults != nil {
		worker = *workerDefaults
		normalizeWorkerConfig(&worker)
	}

	// Fall back to YAML defaults
	m.config = &ActiveConfig{
		Video: VideoConfig{
			Resolution: yamlDefaults.TargetResolution,
			Codec:      yamlDefaults.Codec,
			Bitrate:    yamlDefaults.Bitrate,
			Preset:     yamlDefaults.Preset,
			HWAccel:    yamlDefaults.HWAccel,
		},
		Audio: AudioConfig{
			Codec:   yamlDefaults.AudioCodec,
			Bitrate: yamlDefaults.AudioBitrate,
		},
		Output: OutputConfig{
			Format: getDefaultFormat(yamlDefaults.OutputFormat),
		},
		Worker:    worker,
		UpdatedAt: time.Now(),
		Version:   1,
	}

	// Persist the initial config
	err := m.saveToFile()
	if err != nil {
		return nil, fmt.Errorf("failed to save initial config: %w", err)
	}

	return m, nil
}

// getDefaultWorkerConfig returns sensible default worker configuration
func getDefaultWorkerConfig() WorkerConfig {
	return WorkerConfig{
		Concurrency:          3,
		HeartbeatInterval:    30,
		JobCheckInterval:     5,
		JobTimeout:           7200, // 2 hours
		MaxAPIRequestsPerMin: 60,
		DownloadTimeout:      1800,        // 30 minutes
		UploadTimeout:        1800,        // 30 minutes
		MaxCacheSize:         10737418240, // 10GB
		CacheCleanupAge:      86400,       // 24 hours
		BandwidthLimit:       0,           // unlimited
		EnableResumeDownload: true,
		UseVulkan:            true,
		FFmpegTimeout:        7200, // 2 hours
		LogLevel:             constants.LogLevelInfo,
		LogFormat:            constants.LogFormatJSON,
	}
}

// normalizeWorkerConfig replaces unset numeric settings with their defaults and
// caps the heartbeat interval. It keeps a partially filled worker_defaults
// section (or a file written by an older version) from failing validation,
// which would discard the whole stored configuration on the next start.
func normalizeWorkerConfig(w *WorkerConfig) {
	def := getDefaultWorkerConfig()
	for _, f := range []struct {
		value    *int
		fallback int
	}{
		{&w.Concurrency, def.Concurrency},
		{&w.HeartbeatInterval, def.HeartbeatInterval},
		{&w.JobCheckInterval, def.JobCheckInterval},
		{&w.JobTimeout, def.JobTimeout},
		{&w.DownloadTimeout, def.DownloadTimeout},
		{&w.UploadTimeout, def.UploadTimeout},
		{&w.CacheCleanupAge, def.CacheCleanupAge},
		{&w.FFmpegTimeout, def.FFmpegTimeout},
	} {
		if *f.value <= 0 {
			*f.value = f.fallback
		}
	}
	w.HeartbeatInterval = min(w.HeartbeatInterval, constants.MaxHeartbeatSeconds)
}

// getDefaultFormat returns a default format if none specified
func getDefaultFormat(format string) string {
	if format == "" {
		return "mp4"
	}
	return format
}

// Get returns a copy of the current configuration
func (m *Manager) Get() *ActiveConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()

	// Return a copy to prevent external modifications
	cfg := *m.config
	return &cfg
}

// GetConversionSettings returns the configuration as ConversionSettings for workers
func (m *Manager) GetConversionSettings() *models.ConversionSettings {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return &models.ConversionSettings{
		TargetResolution: m.config.Video.Resolution,
		Codec:            m.config.Video.Codec,
		Bitrate:          m.config.Video.Bitrate,
		Preset:           m.config.Video.Preset,
		AudioCodec:       m.config.Audio.Codec,
		AudioBitrate:     m.config.Audio.Bitrate,
		OutputFormat:     m.config.Output.Format,
		HWAccel:          m.config.Video.HWAccel,
	}
}

// GetWorkerConfig returns a copy of the worker configuration
func (m *Manager) GetWorkerConfig() *WorkerConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()

	cfg := m.config.Worker
	return &cfg
}

// Update updates the configuration with validation
func (m *Manager) Update(cfg *ActiveConfig) error {
	err := validateConfig(cfg)
	if err != nil {
		return err
	}
	if incompatible := validateContainerCodecs(cfg); len(incompatible) > 0 {
		return &ValidationErrors{Errors: incompatible}
	}

	m.saveMu.Lock()
	defer m.saveMu.Unlock()

	m.mu.Lock()
	cfg.UpdatedAt = time.Now()
	cfg.Version = m.config.Version + 1
	// Store a copy rather than the caller's pointer, so a later mutation of cfg
	// by the caller cannot race with concurrent readers dereferencing m.config.
	stored := *cfg
	m.config = &stored
	// Marshal config data while still holding the lock to avoid a data race
	// with concurrent Update() calls that could change m.config.
	configData, marshalErr := json.MarshalIndent(m.config, "", "  ")
	m.mu.Unlock()

	if marshalErr != nil {
		slog.Error("Failed to marshal config", "error", marshalErr)
		return fmt.Errorf("failed to marshal config: %w", marshalErr)
	}

	// Perform file I/O outside mu so readers are not blocked by the disk
	saveErr := m.saveToFileData(configData)
	if saveErr != nil {
		// Log the error but don't fail - in-memory state is already updated
		slog.Error("Failed to persist config to file", "error", saveErr)
		return saveErr
	}

	return nil
}

// loadFromFile loads configuration from the JSON file
func (m *Manager) loadFromFile() (*ActiveConfig, error) {
	// #nosec G304 - filePath is from config, not untrusted input
	data, err := os.ReadFile(m.filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var cfg ActiveConfig
	err = json.Unmarshal(data, &cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	return &cfg, nil
}

// saveToFile persists configuration to the JSON file
func (m *Manager) saveToFile() error {
	data, err := json.MarshalIndent(m.config, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal config: %w", err)
	}

	return m.saveToFileData(data)
}

// saveToFileData writes pre-marshaled config data to the JSON file atomically
func (m *Manager) saveToFileData(data []byte) error {
	// Write to temp file first for atomic operation
	tempPath := m.filePath + ".tmp"
	err := os.WriteFile(tempPath, data, 0o600)
	if err != nil {
		return fmt.Errorf("failed to write temp config file: %w", err)
	}

	// Rename for atomic update
	err = os.Rename(tempPath, m.filePath)
	if err != nil {
		return fmt.Errorf("failed to rename config file: %w", err)
	}

	return nil
}

var (
	// Validate resolution format (e.g., "1920x1080")
	resolutionPattern = regexp.MustCompile(`^\d+x\d+$`)

	// Validate video bitrate format (e.g., "5M", "2000k")
	bitratePattern = regexp.MustCompile(`^\d+[kKmM]?$`)

	validVideoCodecs = map[string]bool{
		constants.CodecH264: true, constants.CodecH265: true, "hevc": true,
		constants.CodecVP9: true, constants.CodecAV1: true,
	}

	// Hardware encoders are passed through to ffmpeg by name.
	hwVideoCodecPattern = regexp.MustCompile(`^(h264|hevc|av1|vp9)_(nvenc|qsv|vaapi|vulkan|amf|videotoolbox)$`)

	validPresets = map[string]bool{
		"ultrafast": true, "superfast": true, "veryfast": true, "faster": true,
		constants.PresetFast: true, constants.PresetMedium: true, constants.PresetSlow: true,
		"slower": true, "veryslow": true, "placebo": true,
	}

	validAudioCodecs = map[string]bool{
		constants.AudioCodecAAC: true, constants.AudioCodecMP3: true,
		constants.AudioCodecOPUS: true, constants.AudioCodecVorbis: true,
	}

	validFormats = map[string]bool{
		constants.FormatMP4: true, constants.FormatMKV: true,
		constants.FormatWebM: true, constants.FormatAVI: true,
	}

	validHWAccels = map[string]bool{
		"":                    true,
		constants.HWAccelAuto: true, constants.HWAccelNone: true,
		constants.HWAccelCUDA: true, constants.HWAccelVAAPI: true,
		constants.HWAccelQSV: true, constants.HWAccelVulkan: true,
	}

	validLogLevels = map[string]bool{
		constants.LogLevelDebug: true, constants.LogLevelInfo: true,
		constants.LogLevelWarn: true, constants.LogLevelError: true,
	}

	validLogFormats = map[string]bool{
		constants.LogFormatJSON: true, constants.LogFormatText: true,
	}
)

// ValidationError represents a configuration validation error
type ValidationError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Field, e.Message)
}

// ValidationErrors represents multiple validation errors
type ValidationErrors struct {
	Errors []ValidationError `json:"errors"`
}

func (e *ValidationErrors) Error() string {
	return fmt.Sprintf("validation failed with %d errors", len(e.Errors))
}

// validateConfig validates all configuration values
func validateConfig(cfg *ActiveConfig) error {
	errors := make([]ValidationError, 0, 4)

	errors = append(errors, validateVideoConfig(cfg)...)
	errors = append(errors, validateAudioConfig(cfg)...)
	errors = append(errors, validateOutputConfig(cfg)...)
	errors = append(errors, validateWorkerConfig(cfg)...)

	if len(errors) > 0 {
		return &ValidationErrors{Errors: errors}
	}

	return nil
}

// validateVideoConfig validates the video section of the configuration.
func validateVideoConfig(cfg *ActiveConfig) []ValidationError {
	errors := make([]ValidationError, 0, 4)

	if cfg.Video.Resolution != "" && !resolutionPattern.MatchString(cfg.Video.Resolution) {
		errors = append(errors, ValidationError{
			Field:   "video.resolution",
			Message: "must be in format WIDTHxHEIGHT (e.g., 1920x1080)",
		})
	}

	if cfg.Video.Codec != "" && !validVideoCodecs[cfg.Video.Codec] && !hwVideoCodecPattern.MatchString(cfg.Video.Codec) {
		errors = append(errors, ValidationError{
			Field:   "video.codec",
			Message: "must be one of: h264, h265, hevc, vp9, av1, or a hardware encoder such as h264_nvenc, hevc_qsv, h264_vaapi",
		})
	}

	if cfg.Video.Bitrate != "" && !bitratePattern.MatchString(cfg.Video.Bitrate) {
		errors = append(errors, ValidationError{
			Field:   "video.bitrate",
			Message: "must be in format like 5M, 2000k, or 5000000",
		})
	}

	if cfg.Video.Preset != "" && !validPresets[cfg.Video.Preset] {
		errors = append(errors, ValidationError{
			Field:   "video.preset",
			Message: "must be one of: ultrafast, superfast, veryfast, faster, fast, medium, slow, slower, veryslow, placebo",
		})
	}

	if !validHWAccels[strings.ToLower(strings.TrimSpace(cfg.Video.HWAccel))] {
		errors = append(errors, ValidationError{
			Field:   "video.hw_accel",
			Message: "must be one of: auto, none, cuda, vaapi, qsv, vulkan (or empty for legacy use_vulkan behavior)",
		})
	}

	return errors
}

// validateAudioConfig validates the audio section of the configuration.
func validateAudioConfig(cfg *ActiveConfig) []ValidationError {
	errors := make([]ValidationError, 0, 4)

	if cfg.Audio.Codec != "" && !validAudioCodecs[cfg.Audio.Codec] {
		errors = append(errors, ValidationError{
			Field:   fieldAudioCodec,
			Message: "must be one of: aac, mp3, opus, vorbis",
		})
	}

	// Validate audio bitrate format
	if cfg.Audio.Bitrate != "" && !bitratePattern.MatchString(cfg.Audio.Bitrate) {
		errors = append(errors, ValidationError{
			Field:   "audio.bitrate",
			Message: "must be in format like 128k, 192k, or 320k",
		})
	}

	return errors
}

// validateOutputConfig validates the output section of the configuration.
func validateOutputConfig(cfg *ActiveConfig) []ValidationError {
	errors := make([]ValidationError, 0, 4)

	if cfg.Output.Format != "" && !validFormats[cfg.Output.Format] {
		errors = append(errors, ValidationError{
			Field:   "output.format",
			Message: "must be one of: mp4, mkv, webm, avi",
		})
	}

	return errors
}

const fieldAudioCodec = "audio.codec" // as reported in validation errors

// validateContainerCodecs rejects codec choices the output container cannot
// hold, because every job would fail: WebM takes only VP8/VP9/AV1 video with
// Vorbis/Opus audio, and ffmpeg cannot write Opus to AVI. The check applies to
// updates only, a stored configuration is still loaded as it is.
func validateContainerCodecs(cfg *ActiveConfig) []ValidationError {
	if cfg.Output.Format == constants.FormatAVI && cfg.Audio.Codec == constants.AudioCodecOPUS {
		return []ValidationError{{Field: fieldAudioCodec, Message: "avi output does not support opus"}}
	}
	if cfg.Output.Format != constants.FormatWebM {
		return nil
	}
	var errors []ValidationError
	video, _, _ := strings.Cut(cfg.Video.Codec, "_")
	if video != constants.CodecVP9 && video != constants.CodecAV1 {
		errors = append(errors, ValidationError{
			Field:   "video.codec",
			Message: "webm output requires vp9 or av1",
		})
	}
	if cfg.Audio.Codec != constants.AudioCodecOPUS && cfg.Audio.Codec != constants.AudioCodecVorbis {
		errors = append(errors, ValidationError{
			Field:   fieldAudioCodec,
			Message: "webm output requires opus or vorbis",
		})
	}
	return errors
}

// validateWorkerConfig validates the worker section of the configuration.
func validateWorkerConfig(cfg *ActiveConfig) []ValidationError {
	errors := make([]ValidationError, 0, 4)

	if cfg.Worker.Concurrency < 1 {
		errors = append(errors, ValidationError{
			Field:   "worker.concurrency",
			Message: "must be at least 1",
		})
	}
	if cfg.Worker.HeartbeatInterval < 1 || cfg.Worker.HeartbeatInterval > constants.MaxHeartbeatSeconds {
		errors = append(errors, ValidationError{
			Field:   "worker.heartbeat_interval",
			Message: fmt.Sprintf("must be between 1 and %d seconds", constants.MaxHeartbeatSeconds),
		})
	}
	if cfg.Worker.JobCheckInterval < 1 {
		errors = append(errors, ValidationError{
			Field:   "worker.job_check_interval",
			Message: "must be at least 1 second",
		})
	}
	if cfg.Worker.JobTimeout < 60 {
		errors = append(errors, ValidationError{
			Field:   "worker.job_timeout",
			Message: "must be at least 60 seconds",
		})
	}
	for _, f := range []struct {
		name  string
		value int64
	}{
		{"max_api_requests_per_min", int64(cfg.Worker.MaxAPIRequestsPerMin)},
		{"download_timeout", int64(cfg.Worker.DownloadTimeout)},
		{"upload_timeout", int64(cfg.Worker.UploadTimeout)},
		{"ffmpeg_timeout", int64(cfg.Worker.FFmpegTimeout)},
		{"cache_cleanup_age", int64(cfg.Worker.CacheCleanupAge)},
		{"max_cache_size", cfg.Worker.MaxCacheSize},
		{"bandwidth_limit", cfg.Worker.BandwidthLimit},
	} {
		if f.value < 0 {
			errors = append(errors, ValidationError{
				Field:   "worker." + f.name,
				Message: "must not be negative",
			})
		}
	}
	if cfg.Worker.LogLevel != "" && !validLogLevels[cfg.Worker.LogLevel] {
		errors = append(errors, ValidationError{
			Field:   "worker.log_level",
			Message: "must be one of: debug, info, warn, error",
		})
	}
	if cfg.Worker.LogFormat != "" && !validLogFormats[cfg.Worker.LogFormat] {
		errors = append(errors, ValidationError{
			Field:   "worker.log_format",
			Message: "must be one of: json, text",
		})
	}

	return errors
}
