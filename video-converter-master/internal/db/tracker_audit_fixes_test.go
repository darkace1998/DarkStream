package db

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"
)

func newTestTracker(t *testing.T) *Tracker {
	t.Helper()
	tracker, err := New(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tracker.Close() })
	return tracker
}

// A database written before the checksum and priority columns existed must be
// upgraded instead of failing on an index over a missing column.
func TestNewUpgradesOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	old, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`
		CREATE TABLE jobs (
			id TEXT PRIMARY KEY, source_path TEXT NOT NULL, output_path TEXT NOT NULL,
			status TEXT NOT NULL, worker_id TEXT, started_at TIMESTAMP, completed_at TIMESTAMP,
			error_message TEXT, retry_count INTEGER DEFAULT 0, max_retries INTEGER DEFAULT 3,
			source_duration REAL, output_size INTEGER, created_at TIMESTAMP NOT NULL);
		CREATE TABLE workers (
			id TEXT PRIMARY KEY, hostname TEXT NOT NULL, last_heartbeat TIMESTAMP,
			vulkan_available BOOLEAN, active_jobs INTEGER DEFAULT 0, gpu_name TEXT,
			cpu_usage REAL, memory_usage REAL);
		INSERT INTO jobs (id, source_path, output_path, status, created_at)
		VALUES ('old', '/a.mkv', '/a.mp4', 'pending', '2024-01-01 00:00:00');`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	tracker, err := New(path)
	if err != nil {
		t.Fatalf("opening an old database failed: %v", err)
	}
	defer func() { _ = tracker.Close() }()
	job, err := tracker.GetJobByID("old")
	if err != nil {
		t.Fatal(err)
	}
	if job.Priority != constants.JobPriorityNormal {
		t.Errorf("priority = %d", job.Priority)
	}
}

// Stored timestamps carry their UTC offset, so comparing them as text is wrong
// as soon as offsets differ.
func TestPruneJobsOlderThanIgnoresTimeZone(t *testing.T) {
	tracker := newTestTracker(t)
	completed := time.Date(2025, 6, 1, 23, 0, 0, 0, time.UTC)
	job := &models.Job{ID: "j", SourcePath: "/a", OutputPath: "/b", Status: constants.JobStatusCompleted, CreatedAt: completed}
	if err := tracker.CreateJob(job); err != nil {
		t.Fatal(err)
	}
	job.CompletedAt = &completed
	if err := tracker.UpdateJob(job); err != nil {
		t.Fatal(err)
	}

	// 00:30 on the 2nd at +02:00 is 22:30 UTC on the 1st: before completion.
	cutoff := time.Date(2025, 6, 2, 0, 30, 0, 0, time.FixedZone("", 2*3600))
	if n, err := tracker.PruneJobsOlderThan(cutoff); err != nil || n != 0 {
		t.Fatalf("pruned %d jobs (err %v), want 0", n, err)
	}
	if n, err := tracker.PruneJobsOlderThan(cutoff.Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("pruned %d jobs (err %v), want 1", n, err)
	}
}

func TestUpdateJobProgressReplacesWorker(t *testing.T) {
	tracker := newTestTracker(t)
	if err := tracker.CreateJob(&models.Job{ID: "j", SourcePath: "/a", OutputPath: "/b", Status: constants.JobStatusPending, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, worker := range []string{"w1", "w2"} {
		if err := tracker.UpdateJobProgress(&models.JobProgress{JobID: "j", WorkerID: worker, UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	progress, err := tracker.GetJobProgress("j")
	if err != nil {
		t.Fatal(err)
	}
	if progress.WorkerID != "w2" {
		t.Errorf("worker = %q, want w2", progress.WorkerID)
	}
}

func TestPauseAndResumeWorker(t *testing.T) {
	tracker := newTestTracker(t)
	if err := tracker.SetWorkerStatus("ghost", constants.WorkerStatusPaused); !errors.Is(err, ErrWorkerNotFound) {
		t.Errorf("pausing an unknown worker: err = %v", err)
	}
	if err := tracker.ResumeWorker("ghost"); !errors.Is(err, ErrWorkerNotFound) {
		t.Errorf("resuming an unknown worker: err = %v", err)
	}
	if err := tracker.UpdateWorkerHeartbeat(&models.WorkerHeartbeat{WorkerID: "w", Hostname: "h", Timestamp: time.Now(), Status: constants.WorkerStatusHealthy}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ before, after string }{
		{constants.WorkerStatusOffline, constants.WorkerStatusOffline},
		{constants.WorkerStatusPaused, constants.WorkerStatusOnline},
	} {
		if err := tracker.SetWorkerStatus("w", tc.before); err != nil {
			t.Fatal(err)
		}
		if err := tracker.ResumeWorker("w"); err != nil {
			t.Fatal(err)
		}
		workers, err := tracker.GetWorkers()
		if err != nil || len(workers) != 1 {
			t.Fatalf("workers = %v, err = %v", workers, err)
		}
		if workers[0].Status != tc.after {
			t.Errorf("%s worker became %q, want %q", tc.before, workers[0].Status, tc.after)
		}
	}
}

func TestListWebhookDeliveriesIsNeverNil(t *testing.T) {
	deliveries, err := newTestTracker(t).ListWebhookDeliveries(10)
	if err != nil {
		t.Fatal(err)
	}
	if deliveries == nil {
		t.Error("empty list must encode as [] instead of null")
	}
}
