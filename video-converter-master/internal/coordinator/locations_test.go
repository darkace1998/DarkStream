package coordinator

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"
	"github.com/darkace1998/video-converter-common/utils"
	"github.com/darkace1998/video-converter-master/internal/db"
	"github.com/stretchr/testify/require"
)

const testSourceName = "a.mkv"

func newTestLocations(t *testing.T) (*LocationManager, *db.Tracker) {
	t.Helper()
	tracker, err := db.New(filepath.Join(t.TempDir(), "jobs.db"))
	require.NoError(t, err)
	m := NewLocationManager(tracker, nil, t.Context())
	t.Cleanup(func() {
		m.Shutdown()
		_ = tracker.Close()
	})
	return m, tracker
}

func sha1Of(t *testing.T, path string) string {
	t.Helper()
	sum, err := utils.CalculateFileHash(path, utils.HashAlgoSHA1)
	require.NoError(t, err)
	return sum
}

// A file queued while it was still being copied kept its first checksum, so
// every download was rejected and the job failed for good.
func TestRefreshExistingJobAfterSourceChange(t *testing.T) {
	const oldSum, newSum = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	tests := map[string]struct {
		status      string
		checksum    string
		wantStatus  string
		wantRetries int
	}{
		"pending":                {constants.JobStatusPending, oldSum, constants.JobStatusPending, 3},
		"processing":             {constants.JobStatusProcessing, oldSum, constants.JobStatusProcessing, 3},
		"cancelled":              {constants.JobStatusCancelled, oldSum, constants.JobStatusCancelled, 3},
		"failed":                 {constants.JobStatusFailed, oldSum, constants.JobStatusPending, 0},
		"completed":              {constants.JobStatusCompleted, oldSum, constants.JobStatusPending, 0},
		"other hash algorithm":   {constants.JobStatusCompleted, "abc", constants.JobStatusCompleted, 3},
		"no checksum known":      {constants.JobStatusCompleted, "", constants.JobStatusCompleted, 3},
		"unchanged failed stays": {constants.JobStatusFailed, newSum, constants.JobStatusFailed, 3},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			m, tracker := newTestLocations(t)
			job := &models.Job{ID: "j", SourcePath: "/in/a.mkv", OutputPath: "/out/a.mp4", Status: tc.status,
				SourceChecksum: tc.checksum, RetryCount: 3, MaxRetries: 3, CreatedAt: time.Now()}
			require.NoError(t, tracker.CreateJob(job))

			scanned := *job
			scanned.SourceChecksum = newSum
			require.Zero(t, m.insertJobs("loc", []*models.Job{&scanned}))

			got, err := tracker.GetJobByID("j")
			require.NoError(t, err)
			require.Equal(t, tc.wantStatus, got.Status)
			require.Equal(t, tc.wantRetries, got.RetryCount)
			require.Equal(t, newSum, got.SourceChecksum)
		})
	}
}

// In replace-source mode the file at the source path is the job's own output.
// It must be recognised, not converted again.
func TestRefreshExistingJobKeepsReplacedSource(t *testing.T) {
	m, tracker := newTestLocations(t)
	path := filepath.Join(t.TempDir(), testSourceName)
	require.NoError(t, os.WriteFile(path, []byte("converted"), 0o600))
	outputSum, err := utils.CalculateFileHash(path, utils.HashAlgoSHA256)
	require.NoError(t, err)

	started := time.Now()
	job := &models.Job{ID: "j", SourcePath: path, OutputPath: path, Status: constants.JobStatusCompleted,
		WorkerID: "w", StartedAt: &started, OutputChecksum: outputSum, CreatedAt: started,
		SourceChecksum: "1111111111111111111111111111111111111111"}
	require.NoError(t, tracker.CreateJob(job))
	require.NoError(t, tracker.UpdateJob(job))

	scanned := *job
	scanned.SourceChecksum = sha1Of(t, path)
	m.insertJobs("loc", []*models.Job{&scanned})

	got, err := tracker.GetJobByID("j")
	require.NoError(t, err)
	require.Equal(t, constants.JobStatusCompleted, got.Status)
	known, err := tracker.HasKnownOutputChecksum(scanned.SourceChecksum)
	require.NoError(t, err)
	require.True(t, known)

	// New content at the same path is a new source.
	require.NoError(t, os.WriteFile(path, []byte("a new episode"), 0o600))
	scanned.SourceChecksum = sha1Of(t, path)
	m.insertJobs("loc", []*models.Job{&scanned})
	got, err = tracker.GetJobByID("j")
	require.NoError(t, err)
	require.Equal(t, constants.JobStatusPending, got.Status)
}

func TestListIsSortedAndScanFindsFiles(t *testing.T) {
	m, tracker := newTestLocations(t)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, testSourceName), []byte("x"), 0o600))
	for _, id := range []string{"c", "a", "b"} {
		require.NoError(t, m.Add(models.ScanLocation{ID: id, RootPath: root, OutputBase: t.TempDir(),
			VideoExtensions: []string{".mkv"}, RecursiveDepth: -1, HashAlgo: utils.HashAlgoSHA1, EnableWatch: true}))
	}
	ids := make([]string, 0, 3)
	for _, l := range m.List() {
		ids = append(ids, l.ID)
	}
	require.Equal(t, []string{"a", "b", "c"}, ids)
	require.Eventually(t, func() bool {
		n, err := tracker.CountPendingJobs()
		return err == nil && n == 1
	}, 5*time.Second, 20*time.Millisecond)
}

// requestScan must also result in a pass when a scan is already running.
func TestRequestScanDuringRunningScan(t *testing.T) {
	m, tracker := newTestLocations(t)
	root := t.TempDir()
	require.NoError(t, m.Add(models.ScanLocation{ID: "a", RootPath: root, OutputBase: t.TempDir(),
		VideoExtensions: []string{".mkv"}, RecursiveDepth: -1}))
	m.mu.Lock()
	rt := m.runtimes["a"]
	m.mu.Unlock()

	// Take over the scan slot, as if a scan was running, and request another.
	require.Eventually(t, func() bool {
		return rt.running.Load() && rt.scanning.CompareAndSwap(false, true)
	}, 5*time.Second, time.Millisecond)
	require.NoError(t, os.WriteFile(filepath.Join(root, testSourceName), []byte("x"), 0o600))
	m.requestScan(rt)
	time.Sleep(50 * time.Millisecond)
	require.True(t, rt.rescan.Load(), "request must be kept while a scan runs")

	rt.scanning.Store(false)
	m.requestScan(rt)
	require.Eventually(t, func() bool {
		n, err := tracker.CountPendingJobs()
		return err == nil && n == 1
	}, 5*time.Second, 20*time.Millisecond)
}

