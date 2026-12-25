package server

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // checksum format of a scan location, not security
	"encoding/hex"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"
	"github.com/stretchr/testify/require"
)

const (
	testOriginal   = "original"
	testConverted  = "converted"
	otherWorkerID  = "worker-2"
	testUploadName = "output.mp4"
	testMP4Name    = "a.mp4"
)

// newReplaceJob creates a claimed replace-source job for a.avi.
func newReplaceJob(t *testing.T, srv *Server) (*models.Job, string) {
	t.Helper()
	dir := t.TempDir()
	srv.AddAllowedDirs(dir)
	source := filepath.Join(dir, "a.avi")
	require.NoError(t, os.WriteFile(source, []byte(testOriginal), 0o600))
	require.NoError(t, srv.db.CreateJob(&models.Job{
		ID: "replace", SourcePath: source, OutputPath: source, Status: statusPending, MaxRetries: 3,
	}))
	return claimTestJob(t, srv, testWorkerID), dir
}

func claimTestJob(t *testing.T, srv *Server, workerID string) *models.Job {
	t.Helper()
	job, err := srv.db.ClaimNextPendingJob(context.Background(), workerID)
	require.NoError(t, err)
	require.NotNil(t, job)
	return job
}

// uploadBody is a request body that runs hook once, before its last byte.
type uploadBody struct {
	*bytes.Reader
	hook func()
}

func (b *uploadBody) Read(p []byte) (int, error) {
	if b.hook != nil && b.Len() <= len(p) {
		b.hook()
		b.hook = nil
	}
	return b.Reader.Read(p)
}

func postUpload(t *testing.T, srv *Server, query, fileName string, hook func()) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("video", fileName)
	require.NoError(t, err)
	_, err = part.Write([]byte(testConverted))
	require.NoError(t, err)
	require.NoError(t, form.Close())

	req := httptest.NewRequest(http.MethodPost, "/api/worker/upload-video?"+query, &uploadBody{bytes.NewReader(body.Bytes()), hook})
	req.Header.Set("Content-Type", form.FormDataContentType())
	rec := httptest.NewRecorder()
	srv.UploadVideo(rec, req)
	return rec
}

func requireContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, want, string(got))
}

func requireFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	require.Equal(t, names, got)
}

// A job cancelled during the upload must not have its original replaced.
func TestUploadAfterCancelKeepsOriginal(t *testing.T) {
	srv := newTestServer(t)
	job, dir := newReplaceJob(t, srv)

	rec := postUpload(t, srv, "job_id="+job.ID, "output.avi", func() {
		updated, err := srv.db.MarkJobCancelled(job.ID, "stop", job.StartedAt)
		require.NoError(t, err)
		require.True(t, updated)
	})
	require.Equal(t, http.StatusConflict, rec.Code)
	requireContent(t, job.SourcePath, testOriginal)
	requireFiles(t, dir, "a.avi")
}

func TestReplaceSourceUpload(t *testing.T) {
	tests := map[string]struct {
		upload   string
		existing string // unrelated file next to the source
		want     []string
	}{
		"same extension":      {upload: "output.avi", want: []string{"a.avi"}},
		"new extension":       {upload: testUploadName, want: []string{testMP4Name}},
		"name already in use": {upload: testUploadName, existing: testMP4Name, want: []string{"a.avi.mp4", testMP4Name}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			srv := newTestServer(t)
			job, dir := newReplaceJob(t, srv)
			if tc.existing != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, tc.existing), []byte("another video"), 0o600))
			}
			rec := postUpload(t, srv, "job_id="+job.ID+"&worker_id="+testWorkerID, tc.upload, nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			requireFiles(t, dir, tc.want...)
			requireContent(t, filepath.Join(dir, tc.want[0]), testConverted)
			if tc.existing != "" {
				requireContent(t, filepath.Join(dir, tc.existing), "another video")
			}
			done, err := srv.db.GetJobByID(job.ID)
			require.NoError(t, err)
			require.Equal(t, statusCompleted, done.Status)
			require.Equal(t, filepath.Join(dir, tc.want[0]), done.OutputPath)

			// Scan locations hash with SHA-1 by default; the output must be
			// recognised with either algorithm.
			sum := sha1.Sum([]byte(testConverted)) //nolint:gosec // see import
			for _, checksum := range []string{done.OutputChecksum, hex.EncodeToString(sum[:])} {
				known, err := srv.db.HasKnownOutputChecksum(checksum)
				require.NoError(t, err)
				require.True(t, known, checksum)
			}
		})
	}
}

func TestTransfersRejectOtherWorkers(t *testing.T) {
	srv := newTestServer(t)
	job, _ := newReplaceJob(t, srv)
	query := "job_id=" + job.ID + "&worker_id=" + otherWorkerID

	require.Equal(t, http.StatusConflict, postUpload(t, srv, query, "output.avi", nil).Code)

	rec := httptest.NewRecorder()
	srv.UploadChunk(rec, httptest.NewRequest(http.MethodPost, "/api/worker/upload-chunk?offset=0&total_size=4&"+query, strings.NewReader("aaaa")))
	require.Equal(t, http.StatusConflict, rec.Code)

	rec = httptest.NewRecorder()
	srv.DownloadVideo(rec, httptest.NewRequest(http.MethodGet, "/api/worker/download-video?"+query, nil))
	require.Equal(t, http.StatusConflict, rec.Code)
	requireContent(t, job.SourcePath, testOriginal)
}

// Chunks of an earlier attempt come from another conversion; mixing them with
// those of the next attempt would produce a corrupt file.
func TestChunksOfEarlierAttemptAreDiscarded(t *testing.T) {
	srv, job, outDir := newChunkTestServer(t, "job-attempt")
	code, _ := postChunk(t, srv, job.ID, 0, 8, []byte("OLD!"))
	require.Equal(t, http.StatusOK, code)

	// The worker went offline and the job is handed to another one.
	updated, err := srv.db.ResetJobToPending(job.ID, false, statusProcessing, testWorkerID, job.StartedAt)
	require.NoError(t, err)
	require.True(t, updated)
	claimTestJob(t, srv, otherWorkerID)

	code, resp := postChunk(t, srv, job.ID, 4, 8, []byte("2222"))
	require.Equal(t, http.StatusOK, code)
	require.False(t, resp.Complete, "the old first half must not count")
	code, resp = postChunk(t, srv, job.ID, 0, 8, []byte("1111"))
	require.Equal(t, http.StatusOK, code)
	require.True(t, resp.Complete)
	requireContent(t, filepath.Join(outDir, "converted.mp4"), "11112222")
}

func TestChunkedUploadExtensionAndMetadata(t *testing.T) {
	srv, job, outDir := newChunkTestServer(t, "job-ext")
	url := fmt.Sprintf("/api/worker/upload-chunk?job_id=%s&offset=0&total_size=4&output_ext=.mkv", job.ID)
	req := httptest.NewRequest(http.MethodPost, url, strings.NewReader("aaaa"))
	req.Header.Set(constants.HeaderJobMetadata, `{"source_duration":12.5,"source_video_codec":"hevc"}`)
	rec := httptest.NewRecorder()
	srv.UploadChunk(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	requireFiles(t, outDir, "converted.mkv")
	done, err := srv.db.GetJobByID(job.ID)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(outDir, "converted.mkv"), done.OutputPath)
	require.InDelta(t, 12.5, done.SourceDuration, 0.001)

	// A late retransmission must not leave a new, never-completed upload.
	_, err = srv.getChunkState(job, filepath.Join(outDir, "converted.mp4"), 4)
	require.ErrorIs(t, err, errChunkUploadClosed)
	requireFiles(t, outDir, "converted.mkv")
}
