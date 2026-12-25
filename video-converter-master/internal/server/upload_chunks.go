package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"
	"github.com/darkace1998/video-converter-common/utils"
)

// maxChunkBodySize caps a single chunk upload body (256 MiB).
const maxChunkBodySize = 256 << 20

// maxChunkTotalSize caps the declared total_size of a chunked upload so a
// worker cannot make the master preallocate a huge sparse .part file.
const maxChunkTotalSize = 1 << 40 // 1 TiB

// chunkUploadIdleTTL is how long an untouched in-progress chunked upload is
// kept before the janitor removes its state and .part file.
const chunkUploadIdleTTL = 24 * time.Hour

// errChunkTotalMismatch is returned when a chunk arrives with a different
// total_size than the in-progress upload (client bug -> 409).
var errChunkTotalMismatch = errors.New("total_size changed for in-progress upload")

// errChunkOverlap is returned when a chunk overlaps an already-received range
// at a different offset (client bug -> 400).
var errChunkOverlap = errors.New("chunk overlaps an existing range")

// chunkUploadState tracks one in-progress chunked upload.
type chunkUploadState struct {
	mu           sync.Mutex
	job          *models.Job // the processing attempt this upload belongs to
	closed       bool        // removed; its .part file may belong to a newer upload
	partPath     string
	total        int64
	received     int64
	offsets      map[int64]int64 // offset -> length
	createdAt    time.Time
	lastActivity time.Time

	finishOnce sync.Once
	finishErr  *uploadError
}

// errChunkUploadClosed is returned when the upload was dropped (job cancelled,
// requeued or reassigned) while a chunk was on its way.
var errChunkUploadClosed = errors.New("upload is no longer active")

// UploadChunk handles
// POST /api/worker/upload-chunk?job_id=&worker_id=&offset=&total_size=&output_ext=
// with a raw chunk body. Chunks are written at their offset into a .part file;
// when the received byte count reaches total_size the file is renamed into
// place and the job is completed exactly like a single-stream upload.
// output_ext is the container extension of the file, and the optional
// X-Darkstream-Job-Metadata header carries the source metadata as JSON.
func (s *Server) UploadChunk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	jobID, offset, totalSize, ok := parseChunkParams(w, r)
	if !ok {
		return
	}

	if !s.checkWorkerBinding(w, r, r.URL.Query().Get(fieldWorkerID)) {
		return
	}

	job, validatedPath, ok := s.resolveChunkTarget(w, jobID)
	if !ok {
		return
	}

	// The request must come from the worker the job was assigned to, otherwise
	// any valid worker token could complete another worker's job.
	if !s.checkAssignedWorker(w, r, job) {
		return
	}

	extendTransferDeadline(w)
	chunk, ok := readChunkBody(w, r, offset, totalSize)
	if !ok {
		return
	}
	s.metrics.RecordBytesUploaded(int64(len(chunk)))

	st, err := s.getChunkState(job, validatedPath, totalSize)
	if err != nil {
		if errors.Is(err, errChunkTotalMismatch) || errors.Is(err, errChunkUploadClosed) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		slog.Error("Failed to open chunk upload state", fieldJobID, jobID, "error", err)
		http.Error(w, "Failed to open chunk upload", http.StatusInternalServerError)
		return
	}

	complete, err := st.writeChunk(offset, chunk)
	if err != nil {
		switch {
		case errors.Is(err, errChunkOverlap):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, errChunkUploadClosed):
			http.Error(w, err.Error(), http.StatusConflict)
		default:
			slog.Error("Failed to write chunk", fieldJobID, jobID, "offset", offset, "error", err)
			http.Error(w, "Failed to write chunk", http.StatusInternalServerError)
		}
		return
	}

	if !complete {
		w.Header().Set("Content-Type", contentTypeJSON)
		if err := json.NewEncoder(w).Encode(map[string]any{
			"received": st.progress(),
			"complete": false,
		}); err != nil {
			slog.Error("Failed to encode chunk response", "error", err)
		}
		return
	}

	// All chunks received: finalize the upload like a single-stream upload. A
	// concurrent retransmission of the last chunk waits for the same result.
	st.finishOnce.Do(func() {
		st.finishErr = s.finishChunkUpload(r, st)
		s.dropChunkState(st)
	})
	if st.finishErr != nil {
		slog.Error("Failed to finalize chunked upload", fieldJobID, jobID, "error", st.finishErr)
		http.Error(w, st.finishErr.Error(), st.finishErr.status)
		return
	}

	w.Header().Set("Content-Type", contentTypeJSON)
	if err := json.NewEncoder(w).Encode(map[string]any{
		"received":  totalSize,
		"complete":  true,
		"file_size": totalSize,
		fieldStatus: statusCompleted,
	}); err != nil {
		slog.Error("Failed to encode chunk response", "error", err)
	}
}

// finishChunkUpload publishes a chunked upload once every byte has arrived.
func (s *Server) finishChunkUpload(r *http.Request, st *chunkUploadState) *uploadError {
	upload := &receivedUpload{
		tempPath: st.partPath,
		name:     r.URL.Query().Get("output_ext"),
		size:     st.total,
	}
	if metadata := r.Header.Get(constants.HeaderJobMetadata); len(metadata) <= maxUploadMetadataSize {
		upload.metadata = []byte(metadata)
	}

	// Chunks arrive in any order, so the checksums need the assembled file.
	hashes, err := newUploadHashes()
	if err == nil {
		err = copyFileTo(hashes, st.partPath)
	}
	if err != nil {
		slog.Error("Failed to calculate output checksum", "path", st.partPath, "error", err)
		return newUploadError(http.StatusInternalServerError, "Failed to finalize upload")
	}
	upload.sha256, upload.sha1 = hashes.sums()

	if uploadErr := s.publishUpload(st.job, upload); uploadErr != nil {
		return uploadErr
	}
	// One audit row per completed upload (not per chunk), same action as the
	// single-stream upload path.
	s.auditRequest(r, "worker.upload-video")
	return nil
}

// copyFileTo writes the contents of the file at path to w.
func copyFileTo(w io.Writer, path string) error {
	f, err := os.Open(path) // #nosec G304 G703 -- the .part file next to the validated output path
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := io.CopyBuffer(w, f, make([]byte, 1<<20)); err != nil {
		return fmt.Errorf("failed to read file: %w", err)
	}
	return nil
}

// getChunkState returns the upload state for a job, creating the .part file
// on first use.
func (s *Server) getChunkState(job *models.Job, outputPath string, totalSize int64) (*chunkUploadState, error) {
	s.chunkMu.Lock()
	defer s.chunkMu.Unlock()

	if st, ok := s.chunkUploads[job.ID]; ok {
		if sameAttempt(st.job, job) {
			if st.total != totalSize {
				return nil, errChunkTotalMismatch
			}
			return st, nil
		}
		// Left over from an earlier attempt (e.g. by an offline worker): its
		// bytes come from another conversion and must not be mixed in.
		s.closeChunkStateLocked(st)
	}

	// A late retransmission may arrive after the upload was finished or dropped;
	// it must not start a new, never-completed upload.
	if current, err := s.db.GetJobByID(job.ID); err != nil || !sameAttempt(job, current) {
		return nil, errChunkUploadClosed
	}

	// #nosec G703 -- outputPath was validated against the allowed directories in resolveChunkTarget
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o750); err != nil {
		return nil, fmt.Errorf("failed to create output directory: %w", err)
	}
	partPath := outputPath + ".part"
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 G703 -- partPath is outputPath+".part"; outputPath was validated against the allowed directories in resolveChunkTarget
	if err != nil {
		return nil, fmt.Errorf("failed to create part file: %w", err)
	}
	truncateErr := f.Truncate(totalSize) // preallocate
	closeErr := f.Close()
	if err := errors.Join(truncateErr, closeErr); err != nil {
		removeUploadTemp(partPath)
		return nil, fmt.Errorf("failed to preallocate part file: %w", err)
	}

	st := &chunkUploadState{
		job:          job,
		partPath:     partPath,
		total:        totalSize,
		offsets:      map[int64]int64{},
		lastActivity: time.Now(),
	}
	s.chunkUploads[job.ID] = st
	return st, nil
}

// closeChunkStateLocked drops an upload together with its .part file. The
// caller must hold chunkMu, so that the file is gone before a new upload for
// the same output can create it again.
func (s *Server) closeChunkStateLocked(st *chunkUploadState) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return
	}
	st.closed = true
	if s.chunkUploads[st.job.ID] == st {
		delete(s.chunkUploads, st.job.ID)
	}
	removeUploadTemp(st.partPath)
}

// dropChunkState removes one particular upload.
func (s *Server) dropChunkState(st *chunkUploadState) {
	s.chunkMu.Lock()
	defer s.chunkMu.Unlock()
	s.closeChunkStateLocked(st)
}

// CleanupChunkUpload drops any in-progress chunked upload for a job (called
// when the job is cancelled, requeued, or fails) so its disk space is freed.
func (s *Server) CleanupChunkUpload(jobID string) {
	s.chunkMu.Lock()
	defer s.chunkMu.Unlock()
	if st, ok := s.chunkUploads[jobID]; ok {
		s.closeChunkStateLocked(st)
	}
}

// chunkUploadJanitor periodically removes chunked uploads that have been idle
// for longer than chunkUploadIdleTTL.
func (s *Server) chunkUploadJanitor() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.sweepIdleChunkUploads(time.Now())
		}
	}
}

func (s *Server) sweepIdleChunkUploads(now time.Time) {
	s.chunkMu.Lock()
	defer s.chunkMu.Unlock()
	for _, st := range s.chunkUploads {
		st.mu.Lock()
		idle := now.Sub(st.lastActivity) > chunkUploadIdleTTL
		st.mu.Unlock()
		if idle {
			slog.Warn("Removing idle chunked upload", fieldJobID, st.job.ID, "path", st.partPath)
			s.closeChunkStateLocked(st)
		}
	}
}

// writeChunk writes one chunk at its offset and reports whether the upload is
// now complete (received bytes == total, no gaps). The range is validated
// before the file is touched, so a rejected chunk never leaves bytes in the
// .part file.
func (st *chunkUploadState) writeChunk(offset int64, chunk []byte) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return false, errChunkUploadClosed
	}

	end := offset + int64(len(chunk))
	for off, length := range st.offsets {
		if off == offset {
			if length == int64(len(chunk)) {
				// Idempotent retransmission of an already-received range:
				// nothing to write, just report current progress.
				return st.completeLocked(), nil
			}
			return false, fmt.Errorf("%w: offset %d retransmitted with length %d, already have %d", errChunkOverlap, offset, len(chunk), length)
		}
		if offset < off+length && off < end {
			return false, fmt.Errorf("%w: [%d,%d) intersects [%d,%d)", errChunkOverlap, offset, end, off, off+length)
		}
	}

	f, err := os.OpenFile(st.partPath, os.O_WRONLY, 0o600) // #nosec G703 G304 -- st.partPath derives from job.OutputPath, which resolveChunkTarget validated against the allowed directories
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()

	if _, err := f.WriteAt(chunk, offset); err != nil {
		return false, err
	}

	st.lastActivity = time.Now()
	st.offsets[offset] = int64(len(chunk))
	st.received += int64(len(chunk))
	return st.completeLocked(), nil
}

// completeLocked reports whether every byte [0,total) is covered exactly once.
// The caller must hold st.mu.
func (st *chunkUploadState) completeLocked() bool {
	if st.received < st.total {
		return false
	}
	offs := make([]int64, 0, len(st.offsets))
	for off := range st.offsets {
		offs = append(offs, off)
	}
	slices.Sort(offs)
	covered := int64(0)
	for _, off := range offs {
		if off != covered { // gap or overlap
			return false
		}
		covered += st.offsets[off]
	}
	return covered == st.total
}

// progress returns the received byte count (called with state lock held or not;
// uses its own lock).
func (st *chunkUploadState) progress() int64 {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.received
}

// parseChunkParams validates the query parameters of a chunk upload request.
func parseChunkParams(w http.ResponseWriter, r *http.Request) (jobID string, offset, totalSize int64, ok bool) {
	jobID = r.URL.Query().Get(fieldJobID)
	if !validateJobID(jobID) {
		http.Error(w, "Invalid job_id parameter", http.StatusBadRequest)
		return "", 0, 0, false
	}
	offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	if err != nil || offset < 0 {
		http.Error(w, "Invalid offset parameter", http.StatusBadRequest)
		return "", 0, 0, false
	}
	totalSize, err = strconv.ParseInt(r.URL.Query().Get("total_size"), 10, 64)
	if err != nil || totalSize <= 0 || totalSize > maxChunkTotalSize {
		http.Error(w, "Invalid total_size parameter", http.StatusBadRequest)
		return "", 0, 0, false
	}
	return jobID, offset, totalSize, true
}

// resolveChunkTarget loads the job and validates its output path.
func (s *Server) resolveChunkTarget(w http.ResponseWriter, jobID string) (*models.Job, string, bool) {
	job, err := s.db.GetJobByID(jobID)
	if err != nil {
		http.Error(w, "Job not found", http.StatusNotFound)
		return nil, "", false
	}
	if job.Status != statusProcessing {
		http.Error(w, "Job is not in processing status", http.StatusBadRequest)
		return nil, "", false
	}
	validatedPath, err := utils.ValidatePathInAllowedDirs(s.getAllowedDirs(), job.OutputPath)
	if err != nil {
		slog.Error("Path validation failed for chunked upload", fieldJobID, jobID, "path", job.OutputPath, "error", err)
		http.Error(w, "Invalid file path", http.StatusForbidden)
		return nil, "", false
	}
	return job, validatedPath, true
}

// readChunkBody reads and validates the raw chunk body.
func readChunkBody(w http.ResponseWriter, r *http.Request, offset, totalSize int64) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxChunkBodySize)
	chunk, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Failed to read chunk body", http.StatusBadRequest)
		return nil, false
	}
	if len(chunk) == 0 {
		http.Error(w, "Empty chunk", http.StatusBadRequest)
		return nil, false
	}
	if offset+int64(len(chunk)) > totalSize {
		http.Error(w, "Chunk exceeds total_size", http.StatusBadRequest)
		return nil, false
	}
	return chunk, true
}
