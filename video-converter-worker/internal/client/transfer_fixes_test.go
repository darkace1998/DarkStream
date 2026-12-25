package client

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"
)

func writeTestFile(t *testing.T, name string, size int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), size), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Without these the master cannot name the file correctly, stores no source
// metadata and cannot reject an upload of a job it gave to another worker.
func TestChunkedUploadDescribesTheFile(t *testing.T) {
	fake := newFakeChunkMaster(100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("worker_id") != testWorkerID || query.Get("output_ext") != ".mkv" {
			t.Errorf("query = %s", r.URL.RawQuery)
		}
		if r.ContentLength <= 0 {
			t.Errorf("ContentLength = %d", r.ContentLength)
		}
		var metadata struct {
			Duration float64 `json:"source_duration"`
		}
		if err := json.Unmarshal([]byte(r.Header.Get(constants.HeaderJobMetadata)), &metadata); err != nil || metadata.Duration != 12.5 {
			t.Errorf("metadata header = %q", r.Header.Get(constants.HeaderJobMetadata))
		}
		fake.handler(t, w, r)
	}))
	defer srv.Close()

	mc := New(srv.URL, testWorkerID, false)
	mc.SetChunkSize(40)
	last := int64(0)
	err := mc.UploadConvertedVideoChunked("job", writeTestFile(t, "output.mkv", 100),
		&models.Job{SourceDuration: 12.5}, func(transferred, total int64) {
			if transferred <= last || transferred > total {
				t.Errorf("progress went from %d to %d of %d", last, transferred, total)
			}
			last = transferred
		})
	if err != nil {
		t.Fatal(err)
	}
}

func TestChunkedUploadStopsAfterPermanentError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "job is not processing", http.StatusConflict)
	}))
	defer srv.Close()

	mc := New(srv.URL, testWorkerID, false)
	mc.SetChunkSize(1)
	err := mc.UploadConvertedVideoChunked("job", writeTestFile(t, "output.mp4", 500), nil, nil)
	if !isPermanentHTTPError(err) {
		t.Errorf("error = %v, want the 409 of the master", err)
	}
	if n := calls.Load(); n > 4*chunkUploadParallelism {
		t.Errorf("%d chunks sent after the upload was refused", n)
	}
}

func TestChunkedUploadMustBeCompleted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"complete":false}`))
	}))
	defer srv.Close()
	mc := New(srv.URL, testWorkerID, false)
	if mc.UploadConvertedVideoChunked("job", writeTestFile(t, "output.mp4", 10), nil, nil) == nil {
		t.Error("an upload the master never completed was reported as successful")
	}
}

func TestTransfersNameTheWorker(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("worker_id") != testWorkerID {
			t.Errorf("%s has no worker_id", r.URL)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	mc := New(srv.URL, testWorkerID, false)
	if err := mc.DownloadSourceVideo("job", filepath.Join(t.TempDir(), "in.mp4")); err != nil {
		t.Error(err)
	}
	if err := mc.UploadConvertedVideo("job", writeTestFile(t, "output.mp4", 10)); err != nil {
		t.Error(err)
	}
}

// During shutdown the client's context is cancelled; the failure must be
// reported anyway, or the job stays assigned to a worker that is gone.
func TestReportJobFailedDuringShutdownRetries(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mc := New(srv.URL, testWorkerID, false)
	mc.SetContext(ctx)
	if err := mc.ReportJobFailed("job", "worker stopped", ""); err != nil || calls.Load() != 2 {
		t.Errorf("err = %v after %d calls", err, calls.Load())
	}
}

// The limit applies to all transfers together, not to each of them.
func TestBandwidthLimitIsShared(t *testing.T) {
	mc := New("http://localhost", testWorkerID, false)
	mc.SetBandwidthLimit(100_000)
	start := time.Now()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if n, err := io.Copy(io.Discard, mc.throttle(bytes.NewReader(make([]byte, 40_000)))); err != nil || n != 40_000 {
				t.Errorf("read %d bytes: %v", n, err)
			}
		}()
	}
	wg.Wait()
	// 160 kB, of which 100 kB are the initial burst.
	if elapsed := time.Since(start); elapsed < 550*time.Millisecond {
		t.Errorf("160 kB at 100 kB/s took only %v", elapsed)
	}
}
