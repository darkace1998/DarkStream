package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"
	"github.com/stretchr/testify/require"
)

// Worker tokens identify a worker; they are not admin credentials.
func TestWorkerTokenIsNoAdminCredential(t *testing.T) {
	srv := newTestServer(t)
	srv.apiKey = testAPIKey
	srv.workerTokens = map[string]string{testWorkerID: testWorkerToken1}
	for path, want := range map[string]bool{
		"/api/worker/config":    true,
		"/api/worker/heartbeat": true,
		"/api/worker/settings":  false,
		"/api/worker/pause":     false,
		"/api/worker/resume":    false,
		"/api/worker":           false,
		"/api/config":           false,
	} {
		req := httptest.NewRequest(http.MethodGet, path+"?worker_id="+testWorkerID, nil)
		req.Header.Set("Authorization", "Bearer "+testWorkerToken1)
		if _, ok := srv.authenticateAPICall(req); ok != want {
			t.Errorf("%s accepts a worker token: %v, want %v", path, ok, want)
		}
	}
}

func TestPauseUnknownWorkerIsNotFound(t *testing.T) {
	srv := newTestServer(t)
	for path, handler := range map[string]http.HandlerFunc{"pause": srv.PauseWorker, "resume": srv.ResumeWorker} {
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodPost, "/api/worker/"+path+"?worker_id=ghost", nil))
		require.Equal(t, http.StatusNotFound, rec.Code, path)
	}
}

func TestValidateWorkerSettings(t *testing.T) {
	valid := models.WorkerSettings{Concurrency: 1, HeartbeatInterval: 30, JobCheckInterval: 5,
		JobTimeout: 60, DownloadTimeout: 60, UploadTimeout: 60}
	require.Empty(t, validateWorkerSettings(&valid))

	for name, change := range map[string]func(*models.WorkerSettings){
		"heartbeat above the offline threshold": func(s *models.WorkerSettings) { s.HeartbeatInterval = constants.MaxHeartbeatSeconds + 1 },
		"negative bandwidth":                    func(s *models.WorkerSettings) { s.BandwidthLimit = -1 },
		"negative cache size":                   func(s *models.WorkerSettings) { s.MaxCacheSize = -1 },
		"tiny ffmpeg timeout":                   func(s *models.WorkerSettings) { s.FFmpegTimeout = 1 },
	} {
		settings := valid
		change(&settings)
		require.NotEmpty(t, validateWorkerSettings(&settings), name)
	}
}

func TestUpdatePriorityRequiresPriority(t *testing.T) {
	srv := newTestServer(t)
	require.NoError(t, srv.db.CreateJob(&models.Job{ID: "j", SourcePath: "/a", OutputPath: "/b", Status: statusPending, Priority: 7}))
	for _, body := range []string{`{"job_id":"j"}`, ""} {
		req := httptest.NewRequest(http.MethodPost, "/api/job/priority?job_id=j", strings.NewReader(body))
		req.Header.Set("Content-Type", contentTypeJSON)
		rec := httptest.NewRecorder()
		srv.UpdateJobPriority(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
	}
	job, err := srv.db.GetJobByID("j")
	require.NoError(t, err)
	require.Equal(t, 7, job.Priority)
}

func TestListJobsCoversEveryStatus(t *testing.T) {
	srv := newTestServer(t)
	for _, status := range []string{statusCompleted, statusCancelled, statusFailed, statusProcessing, statusPending} {
		require.NoError(t, srv.db.CreateJob(&models.Job{ID: status, SourcePath: "/" + status, OutputPath: "/o", Status: status}))
	}
	list := func(query string) []string {
		rec := httptest.NewRecorder()
		srv.ListJobs(rec, httptest.NewRequest(http.MethodGet, "/api/jobs"+query, nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var resp struct {
			Jobs []models.Job `json:"jobs"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		ids := make([]string, 0, len(resp.Jobs))
		for i := range resp.Jobs {
			ids = append(ids, resp.Jobs[i].ID)
		}
		return ids
	}
	require.Equal(t, []string{statusPending, statusProcessing, statusFailed, statusCancelled, statusCompleted}, list(""))
	require.Equal(t, []string{statusPending, statusProcessing}, list("?limit=2"))
	require.Equal(t, []string{statusCompleted}, list("?status=completed"))
}

func TestDefaultOutputPathUsesMatchingLocation(t *testing.T) {
	srv := newTestServer(t)
	movies, shows, out := t.TempDir(), t.TempDir(), t.TempDir()
	srv.masterCfg.Scanner.Locations = []models.ScanLocation{
		{ID: "movies", RootPath: movies, OutputBase: filepath.Join(out, "movies"), VideoExtensions: []string{".mkv", ".avi"}},
		{ID: "shows", RootPath: shows, ReplaceSource: true},
	}
	srv.AddAllowedDirs(movies, shows, out)
	for _, name := range []string{"one.mkv", "two.mkv", "two.avi"} {
		require.NoError(t, os.WriteFile(filepath.Join(movies, name), nil, 0o600))
	}
	require.NoError(t, os.WriteFile(filepath.Join(shows, "s.mkv"), nil, 0o600))

	for source, want := range map[string]string{
		filepath.Join(movies, "one.mkv"): filepath.Join(out, "movies", "one.mp4"),
		filepath.Join(movies, "two.mkv"): filepath.Join(out, "movies", "two.mkv.mp4"),
		filepath.Join(shows, "s.mkv"):    filepath.Join(shows, "s.mkv"),
	} {
		got, err := srv.defaultOutputPath(source)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err := srv.defaultOutputPath(filepath.Join(out, "x.mkv"))
	require.Error(t, err)
}

// The page is the login form, so it is served to everyone.
func TestDashboardHidesServerPathsFromVisitors(t *testing.T) {
	srv := newTestServer(t)
	srv.apiKey = testAPIKey
	srv.masterCfg.Database.Path = "/secret/location/jobs.db"

	page := func(key string) string {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		srv.ServeWebUI(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.String()
	}
	require.NotContains(t, page(""), "/secret/location")
	require.Contains(t, page(testAPIKey), "/secret/location")
}

func TestRateLimiterKeepsFractionalTime(t *testing.T) {
	rl := newRateLimiter()
	defer rl.stop()
	const rate = time.Minute / rateLimitPerMinute
	require.True(t, rl.allow("ip", 1))
	require.False(t, rl.allow("ip", 1))

	// 1.9 intervals have passed: one token, and 0.9 towards the next one.
	rl.mu.Lock()
	rl.requestCounts["ip"].lastRefill = time.Now().Add(-rate * 19 / 10)
	rl.mu.Unlock()
	require.True(t, rl.allow("ip", 1))
	rl.mu.Lock()
	since := time.Since(rl.requestCounts["ip"].lastRefill)
	rl.mu.Unlock()
	require.GreaterOrEqual(t, since, rate*9/10)
}

// A signal can arrive before the server is up; Start must not block then.
func TestStartAfterShutdownReturns(t *testing.T) {
	srv := newTestServer(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv.addr = listener.Addr().String()
	require.NoError(t, listener.Close())

	require.NoError(t, srv.Shutdown(t.Context()))
	done := make(chan error, 1)
	go func() { done <- srv.Start() }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, http.ErrServerClosed)
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return")
	}
}
