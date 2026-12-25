package worker

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"
)

const testWorkerID = "worker-1"

// newJobTestWorker returns a worker with a fake ffmpeg that talks to handler.
func newJobTestWorker(t *testing.T, handler http.HandlerFunc) *Worker {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires a POSIX shell")
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	stub := "#!/bin/sh\nfor out; do :; done\nhead -c 4096 /dev/zero > \"$out\"\n"
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		// #nosec G306 -- the stub has to be executable
		if err := os.WriteFile(filepath.Join(dir, name), []byte(stub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &models.WorkerConfig{}
	cfg.Worker.ID = testWorkerID
	cfg.Worker.MasterURL = srv.URL
	cfg.Worker.HeartbeatInterval = time.Hour
	cfg.FFmpeg.Path = filepath.Join(dir, "ffmpeg")
	cfg.Storage.CachePath = filepath.Join(dir, "cache")
	w, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Shutdown() })
	return w
}

// A worker that is silent for longer than the master's offline threshold would
// lose its jobs between two heartbeats.
func TestHeartbeatIntervalIsLimited(t *testing.T) {
	w := newJobTestWorker(t, func(http.ResponseWriter, *http.Request) {})
	if got := w.config.Worker.HeartbeatInterval; got != constants.MaxHeartbeatSeconds*time.Second {
		t.Errorf("heartbeat interval = %v", got)
	}
}

// When the master refuses the upload because the job was cancelled meanwhile,
// the job must not be reported as failed.
func TestRefusedTransferOfCancelledJobIsNoFailure(t *testing.T) {
	for _, refused := range []string{"/api/worker/download-video", "/api/worker/upload-video"} {
		t.Run(filepath.Base(refused), func(t *testing.T) {
			var cancelled, reported atomic.Bool
			w := newJobTestWorker(t, func(rw http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch {
				case r.URL.Path == refused:
					cancelled.Store(true)
					rw.WriteHeader(http.StatusConflict)
				case r.URL.Path == "/api/worker/job-progress" && cancelled.Load():
					rw.WriteHeader(http.StatusConflict)
				case r.URL.Path == "/api/worker/job-failed":
					reported.Store(true)
				default:
					_, _ = rw.Write([]byte("{}"))
				}
			})
			job := &models.Job{ID: "job", SourcePath: "/a.mkv", OutputPath: "/b.mp4"}
			if err := w.executeJob(job, slog.Default()); !errors.Is(err, errJobAbandoned) {
				t.Errorf("executeJob() = %v, want errJobAbandoned", err)
			}
			cancelled.Store(false)
			w.processJob(&models.Job{ID: "job", SourcePath: "/a.mkv", OutputPath: "/b.mp4"})
			if reported.Load() {
				t.Error("cancelled job was reported as failed")
			}
		})
	}
}

// The per-job log is verbose; the worker's own log must keep its level.
func TestMultiHandlerRespectsLevels(t *testing.T) {
	var info, debug bytes.Buffer
	log := slog.New(newMultiSlogHandler(
		slog.NewTextHandler(&info, &slog.HandlerOptions{Level: slog.LevelInfo}),
		slog.NewTextHandler(&debug, &slog.HandlerOptions{Level: slog.LevelDebug}),
	))
	log.Debug("ffmpeg output")
	if info.Len() != 0 || !strings.Contains(debug.String(), "ffmpeg output") {
		t.Errorf("info log %q, debug log %q", info.String(), debug.String())
	}
}

func TestCleanupRemovesDirectoriesOfCrashedJobs(t *testing.T) {
	cache := t.TempDir()
	dir := filepath.Join(cache, "job_crashed")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "source.mkv")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	if err := NewCacheManager(cache, 0, time.Minute).Cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("directory still exists: %v", err)
	}
	if _, err := os.Stat(cache); err != nil {
		t.Errorf("cache directory is gone: %v", err)
	}
}
