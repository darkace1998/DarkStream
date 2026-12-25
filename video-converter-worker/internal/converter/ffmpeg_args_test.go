package converter

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"
)

func TestBuildFFmpegCommandSettings(t *testing.T) {
	const vaapi = "h264_vaapi"
	tests := map[string]struct {
		cfg    models.ConversionConfig
		want   []string // consecutive arguments, joined by a space
		absent []string
	}{
		"empty settings use the defaults of ffmpeg": {
			cfg:    models.ConversionConfig{Codec: constants.CodecH264, AudioCodec: constants.AudioCodecAAC},
			want:   []string{"-c:v libx264", "-c:a aac"},
			absent: []string{"-vf", "-preset", "-b:v", "-b:a"},
		},
		"hw_accel none wins over use_vulkan": {
			cfg:    models.ConversionConfig{Codec: constants.CodecH264, UseVulkan: true, HWAccel: constants.HWAccelNone},
			want:   []string{"-c:v libx264"},
			absent: []string{"-hwaccel", "-init_hw_device"},
		},
		"another accelerator wins over use_vulkan": {
			cfg:  models.ConversionConfig{Codec: constants.CodecH264, UseVulkan: true, HWAccel: constants.HWAccelCUDA},
			want: []string{"-hwaccel cuda", "-c:v libx264"},
		},
		"vulkan has no av1 encoder": {
			cfg:  models.ConversionConfig{Codec: constants.CodecAV1, UseVulkan: true, Preset: "ultrafast"},
			want: []string{"-c:v libaom-av1", "-cpu-used 8"}, absent: []string{"-preset"},
		},
		"vp9 speed is limited": {
			cfg:  models.ConversionConfig{Codec: constants.CodecVP9, Preset: "ultrafast"},
			want: []string{"-c:v libvpx-vp9", "-cpu-used 5"}, absent: []string{"-preset"},
		},
		"vaapi frames are uploaded to the gpu": {
			cfg:    models.ConversionConfig{Codec: vaapi, TargetResolution: "1280x720", Preset: "fast"},
			want:   []string{"-filter_hw_device enc", "-vf scale=1280x720,format=nv12,hwupload", "-c:v " + vaapi},
			absent: []string{"-preset"},
		},
		"nvenc keeps the preset": {
			cfg:  models.ConversionConfig{Codec: "h264_nvenc", Preset: "fast"},
			want: []string{"-c:v h264_nvenc", "-preset fast"}, absent: []string{"-vf"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			args := testConverter("ffmpeg").buildFFmpegCommand(&models.Job{SourcePath: "in", OutputPath: "out"}, &tc.cfg, slog.Default())
			joined := " " + strings.Join(args, " ") + " "
			for _, want := range tc.want {
				if !strings.Contains(joined, " "+want+" ") {
					t.Errorf("%q missing in %s", want, joined)
				}
			}
			for _, option := range tc.absent {
				if slices.Contains(args, option) {
					t.Errorf("unexpected %s in %s", option, joined)
				}
			}
		})
	}
}

func TestUsesHardware(t *testing.T) {
	fc := testConverter("ffmpeg")
	for codec, want := range map[string]bool{"h264_nvenc": true, constants.CodecH264: false} {
		if got := fc.UsesHardware(&models.ConversionConfig{Codec: codec}); got != want {
			t.Errorf("UsesHardware(%s) = %v", codec, got)
		}
	}
}

// The callback is how a conversion learns that its job was cancelled.
func TestTrackProgressWithUnknownDuration(t *testing.T) {
	calls := 0
	testConverter("ffmpeg").trackProgress(strings.NewReader(sampleFFmpegStderr), 0, func(progress, _ float64) {
		calls++
		if progress != 0 {
			t.Errorf("progress = %v", progress)
		}
	}, slog.Default())
	if calls != 2 {
		t.Errorf("callback ran %d times, want 2", calls)
	}
}

func TestMetadataUsesFirstDefaultStream(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires a POSIX shell")
	}
	dir := t.TempDir()
	stub := `#!/bin/sh
echo '{"format":{"duration":"5"},"streams":[
 {"codec_type":"video","codec_name":"h264","width":640,"disposition":{"default":1}},
 {"codec_type":"video","codec_name":"mjpeg","width":10,"disposition":{"default":1}}]}'
`
	// #nosec G306 -- the stub has to be executable
	if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	metadata, err := NewMetadataExtractor(filepath.Join(dir, "ffmpeg")).GetVideoMetadata(filepath.Join(dir, "ffprobe"))
	if err != nil {
		t.Fatal(err)
	}
	if metadata.VideoCodec != constants.CodecH264 || metadata.Width != 640 {
		t.Errorf("metadata = %+v", metadata)
	}
}
