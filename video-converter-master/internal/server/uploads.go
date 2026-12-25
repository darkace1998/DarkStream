package server

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/darkace1998/video-converter-common/models"
	"github.com/darkace1998/video-converter-common/utils"
)

// errJobMoved is answered to an upload whose job was cancelled, requeued or
// reassigned while the file was being transferred.
var errJobMoved = errors.New("Job state changed while uploading") //nolint:staticcheck // HTTP error text

// uploadError is an upload failure together with the HTTP status to answer
// with. The error text is safe to send to the client.
type uploadError struct {
	status int
	err    error
}

func (e *uploadError) Error() string { return e.err.Error() }
func (e *uploadError) Unwrap() error { return e.err }

func newUploadError(status int, text string) *uploadError {
	return &uploadError{status: status, err: errors.New(text)}
}

// receivedUpload is a completely received output file that has not been moved
// to its final location yet.
type receivedUpload struct {
	tempPath string
	name     string // file name (or just the extension) the worker gave it
	size     int64
	sha256   string
	sha1     string
	metadata []byte // optional JSON source metadata from the worker
}

// UploadVideo handles video file upload requests from workers
func (s *Server) UploadVideo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	s.auditRequest(r, "worker.upload-video")

	// Get job_id from query parameters
	jobID := r.URL.Query().Get(fieldJobID)
	if !validateJobID(jobID) {
		http.Error(w, "Invalid job_id parameter", http.StatusBadRequest)
		return
	}

	// Fetch the job
	job, err := s.db.GetJobByID(jobID)
	if err != nil {
		slog.Error("Failed to fetch job", fieldJobID, jobID, "error", err)
		http.Error(w, "Job not found", http.StatusNotFound)
		return
	}
	if !s.checkAssignedWorker(w, r, job) {
		return
	}

	// Validate job is in processing status
	if job.Status != statusProcessing {
		slog.Warn("Upload rejected - job not in processing status", fieldJobID, jobID, fieldStatus, job.Status)
		http.Error(w, "Job is not in processing status", http.StatusBadRequest)
		return
	}

	// Validate output path to prevent path traversal attacks
	// This is defense-in-depth: paths are validated during job creation,
	// but we re-validate here to protect against database tampering
	outputPath, err := utils.ValidatePathInAllowedDirs(s.getAllowedDirs(), job.OutputPath)
	if err != nil {
		slog.Error("Path validation failed for output file",
			fieldJobID, jobID,
			"path", job.OutputPath,
			"error", err)
		http.Error(w, "Invalid file path", http.StatusForbidden)
		return
	}

	extendTransferDeadline(w)

	// Stream the multipart body straight to its destination. ParseMultipartForm
	// would first spool the whole (multi-gigabyte) upload into the system temp
	// directory and only then copy it, doubling the I/O and requiring as much
	// free temp space as the largest video.
	multipartReader, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "Failed to parse multipart form", http.StatusBadRequest)
		return
	}
	file, metadata, err := nextVideoPart(multipartReader)
	if err != nil {
		http.Error(w, "Failed to get video file from form", http.StatusBadRequest)
		return
	}
	defer func() {
		cerr := file.Close()
		if cerr != nil {
			slog.Warn("Failed to close uploaded file", "error", cerr)
		}
	}()

	upload, uploadErr := s.receiveUpload(file, filepath.Dir(outputPath))
	if uploadErr == nil {
		defer removeUploadTemp(upload.tempPath)
		upload.name = file.FileName()
		upload.metadata = metadata
		uploadErr = s.publishUpload(job, upload)
	}
	if uploadErr != nil {
		slog.Error("Failed to store uploaded video", fieldJobID, jobID, "output", outputPath, "error", uploadErr)
		http.Error(w, uploadErr.Error(), uploadErr.status)
		return
	}

	// Return success response with file size
	w.Header().Set("Content-Type", contentTypeJSON)
	response := map[string]any{
		"file_size": upload.size,
		fieldStatus: statusCompleted,
	}
	err = json.NewEncoder(w).Encode(response)
	if err != nil {
		slog.Error("Failed to encode upload response", "error", err)
		return
	}
}

// transferDeadline bounds a single download or upload request. The server-wide
// read/write timeouts are far too short for large videos on slow links; how
// long a transfer may take is the worker's download_timeout/upload_timeout.
const transferDeadline = 24 * time.Hour

// extendTransferDeadline lifts the server-wide timeouts for a file transfer.
func extendTransferDeadline(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	deadline := time.Now().Add(transferDeadline)
	// Unsupported by the test recorder only; the defaults apply then.
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
}

// checkAssignedWorker rejects a transfer request that comes from another worker
// than the one the job is assigned to. Workers that do not send their worker_id
// are only checked by their token.
func (s *Server) checkAssignedWorker(w http.ResponseWriter, r *http.Request, job *models.Job) bool {
	if !s.checkWorkerBinding(w, r, job.WorkerID) {
		return false
	}
	if workerID := r.URL.Query().Get(fieldWorkerID); workerID != "" && workerID != job.WorkerID {
		http.Error(w, "Job is no longer assigned to this worker", http.StatusConflict)
		return false
	}
	return true
}

// sameAttempt reports whether current is still the processing attempt that job
// was read from.
func sameAttempt(job, current *models.Job) bool {
	if current.Status != statusProcessing || current.WorkerID != job.WorkerID {
		return false
	}
	if job.StartedAt == nil || current.StartedAt == nil {
		return job.StartedAt == current.StartedAt
	}
	return job.StartedAt.Equal(*current.StartedAt)
}

// publishUpload moves a completely received file to its final location and
// completes the job. Nothing is overwritten when the job was cancelled,
// requeued or reassigned while the file was being received; in replace-source
// mode that file would be the original video.
func (s *Server) publishUpload(job *models.Job, upload *receivedUpload) *uploadError {
	s.publishMu.Lock()
	defer s.publishMu.Unlock()

	current, err := s.db.GetJobByID(job.ID)
	if err != nil || !sameAttempt(job, current) {
		return &uploadError{status: http.StatusConflict, err: errJobMoved}
	}

	outputPath, err := s.uploadDestination(job, upload.name)
	if err != nil {
		slog.Error("Path validation failed for output file", fieldJobID, job.ID, "path", job.OutputPath, "error", err)
		return newUploadError(http.StatusForbidden, "Invalid file path")
	}

	// Remember the output before it appears on disk, so that the scanner never
	// takes it for a new source. Scan locations choose their hash algorithm.
	for _, checksum := range []string{upload.sha256, upload.sha1} {
		if err := s.db.RecordKnownOutput(checksum, outputPath); err != nil {
			slog.Warn("Failed to record output checksum", fieldJobID, job.ID, "error", err)
		}
	}

	// The temp file has mode 0600; converted videos are meant to be consumed by
	// other users/services (media servers, shares), so give the result ordinary
	// file permissions before publishing it.
	// #nosec G302 G703 -- output videos are intentionally world-readable; tempPath is created next to the validated output path
	if err := os.Chmod(upload.tempPath, 0o644); err != nil {
		slog.Warn("Failed to set permissions on output file", "path", upload.tempPath, "error", err)
	}
	// #nosec G703 -- tempPath is created next to the validated output path
	if err := os.Rename(upload.tempPath, outputPath); err != nil {
		slog.Error("Failed to move upload to output path", "temp", upload.tempPath, "output", outputPath, "error", err)
		return newUploadError(http.StatusInternalServerError, "Failed to finalize output file")
	}

	// Update job status to completed (only after successful file write)
	updated, err := s.db.MarkJobCompleted(job.ID, job.WorkerID, upload.size, upload.sha256, job.StartedAt)
	if err != nil {
		// File is saved but status update failed - this is acceptable
		// The job will remain in processing state and can be retried
		slog.Error("Failed to update job", fieldJobID, job.ID, "error", err)
		return newUploadError(http.StatusInternalServerError, "Failed to update job status")
	}
	if !updated {
		return &uploadError{status: http.StatusConflict, err: errJobMoved}
	}

	s.finalizeUploadedJob(job, outputPath, upload.metadata)
	s.recordJobCompletion(job)
	slog.Info("Video file uploaded", fieldJobID, job.ID, "size", upload.size, "checksum", upload.sha256, "output", outputPath)
	return nil
}

// uploadDestination returns the validated path the output of job is stored at.
// The container format is a runtime setting, so the file the worker produced
// may not match the extension chosen when the job was created; it is stored
// under the extension it actually has.
func (s *Server) uploadDestination(job *models.Job, uploadName string) (string, error) {
	allowed := s.getAllowedDirs()
	path, err := utils.ValidatePathInAllowedDirs(allowed, job.OutputPath)
	if err != nil {
		return "", fmt.Errorf("invalid output path: %w", err)
	}
	adjusted := outputPathForUpload(path, uploadName)
	if adjusted == path {
		return path, nil
	}
	if job.OutputPath == job.SourcePath {
		adjusted = unusedReplacementPath(path, adjusted)
	}
	adjusted, err = utils.ValidatePathInAllowedDirs(allowed, adjusted)
	if err != nil {
		return "", fmt.Errorf("invalid adjusted output path: %w", err)
	}
	return adjusted, nil
}

// unusedReplacementPath picks the name for a replaced source that changes its
// extension. The preferred name may belong to an unrelated video ("a.mp4" next
// to "a.avi"), which must not be overwritten.
func unusedReplacementPath(sourcePath, preferred string) string {
	ext := filepath.Ext(preferred)
	candidate := preferred
	for i := 0; ; i++ {
		// #nosec G703 -- derived from the validated output path
		if _, err := os.Lstat(candidate); os.IsNotExist(err) {
			return candidate
		}
		if i == 0 {
			candidate = sourcePath + ext
		} else {
			candidate = fmt.Sprintf("%s.%d%s", sourcePath, i, ext)
		}
	}
}

// outputPathForUpload returns outputPath with its extension replaced by that of
// the uploaded file, when the upload carries a different, supported container
// extension. Otherwise outputPath is returned unchanged.
func outputPathForUpload(outputPath, uploadName string) string {
	uploadExt := strings.ToLower(filepath.Ext(uploadName))
	currentExt := filepath.Ext(outputPath)
	if !uploadOutputExtensions[uploadExt] || strings.EqualFold(currentExt, uploadExt) {
		return outputPath
	}
	return strings.TrimSuffix(outputPath, currentExt) + uploadExt
}

// receiveUpload writes the uploaded video to a temporary file in outputDir,
// from where publishUpload can move it into place atomically.
func (s *Server) receiveUpload(file io.Reader, outputDir string) (upload *receivedUpload, uploadErr *uploadError) {
	// Create output directory if needed
	// #nosec G703 - outputDir is derived from the validated output path
	if err := os.MkdirAll(outputDir, 0o750); err != nil {
		slog.Error("Failed to create output directory", "path", outputDir, "error", err)
		return nil, newUploadError(http.StatusInternalServerError, "Failed to create output directory")
	}
	tempFile, err := os.CreateTemp(outputDir, ".upload-*.tmp")
	if err != nil {
		slog.Error("Failed to create temp file", "error", err)
		return nil, newUploadError(http.StatusInternalServerError, "Failed to create temp file")
	}
	tempPath := tempFile.Name()
	defer func() {
		if uploadErr != nil {
			_ = tempFile.Close()
			removeUploadTemp(tempPath)
		}
	}()

	hashes, err := newUploadHashes()
	if err != nil {
		slog.Error("Failed to prepare checksums", "error", err)
		return nil, newUploadError(http.StatusInternalServerError, "Failed to prepare checksums")
	}

	startUploadTime := time.Now()
	bytesWritten, err := io.Copy(io.MultiWriter(tempFile, hashes), file)
	if bytesWritten > 0 {
		s.metrics.RecordBytesUploaded(bytesWritten)
		durationSecs := time.Since(startUploadTime).Seconds()
		if durationSecs > 0 {
			s.metrics.RecordTransferSpeed("upload", float64(bytesWritten)/durationSecs)
		}
	}
	if err != nil {
		slog.Error("Failed to write temp file", "error", err)
		return nil, newUploadError(http.StatusInternalServerError, "Failed to write output file")
	}
	if bytesWritten == 0 {
		// Never replace the output (or mark the job done) with an empty file.
		return nil, &uploadError{status: http.StatusBadRequest, err: errEmptyUpload}
	}
	if err := tempFile.Close(); err != nil {
		slog.Error("Failed to close temp file before rename", "error", err)
		return nil, newUploadError(http.StatusInternalServerError, "Failed to finalize output file")
	}
	upload = &receivedUpload{tempPath: tempPath, size: bytesWritten}
	upload.sha256, upload.sha1 = hashes.sums()
	return upload, nil
}

// uploadHashes computes every checksum a scan location may use in one pass.
type uploadHashes struct {
	io.Writer
	sha256, sha1 hash.Hash
}

func newUploadHashes() (*uploadHashes, error) {
	h := &uploadHashes{}
	var err error
	if h.sha256, err = utils.NewHash(utils.HashAlgoSHA256); err != nil {
		return nil, fmt.Errorf("sha256: %w", err)
	}
	if h.sha1, err = utils.NewHash(utils.HashAlgoSHA1); err != nil {
		return nil, fmt.Errorf("sha1: %w", err)
	}
	h.Writer = io.MultiWriter(h.sha256, h.sha1)
	return h, nil
}

func (h *uploadHashes) sums() (sha256Sum, sha1Sum string) {
	return hex.EncodeToString(h.sha256.Sum(nil)), hex.EncodeToString(h.sha1.Sum(nil))
}

// finalizeUploadedJob records the side information of a completed upload: the
// final output location and the source metadata reported by the worker. These
// are best effort; the job is already completed at this point.
func (s *Server) finalizeUploadedJob(job *models.Job, outputPath string, metadata []byte) {
	if outputPath != job.OutputPath {
		if err := s.db.SetJobOutputPath(job.ID, outputPath); err != nil {
			slog.Warn("Failed to record adjusted output path", fieldJobID, job.ID, "error", err)
		}
	}

	// Replace-source mode (output path == source path): when the converted file
	// landed next to the original under a new extension, remove the original to
	// complete the replacement.
	if job.OutputPath == job.SourcePath {
		sourcePath, err := utils.ValidatePathInAllowedDirs(s.getAllowedDirs(), job.SourcePath)
		if err == nil && sourcePath != outputPath {
			// #nosec G703 - sourcePath was validated against the allowed directories
			if rmErr := os.Remove(sourcePath); rmErr != nil && !os.IsNotExist(rmErr) {
				slog.Warn("Failed to remove replaced source file", fieldJobID, job.ID, "path", sourcePath, "error", rmErr)
			}
		}
	}

	if len(metadata) == 0 {
		return
	}
	var reported models.Job
	if err := json.Unmarshal(metadata, &reported); err != nil {
		slog.Warn("Ignoring malformed job metadata from worker", fieldJobID, job.ID, "error", err)
		return
	}
	reported.ID = job.ID
	if err := s.db.UpdateJobSourceMetadata(&reported); err != nil {
		slog.Warn("Failed to store job metadata", fieldJobID, job.ID, "error", err)
	}
}

// recordJobCompletion records completion metrics and fires the "completed"
// webhook for a job that has just been marked completed. The upload is what
// completes a job in the normal worker flow (workers do not send a separate
// job-complete call), so both completion paths share this.
func (s *Server) recordJobCompletion(job *models.Job) {
	if job.StartedAt != nil {
		s.metrics.RecordJobCompleted(time.Since(*job.StartedAt).Seconds())
	}
	s.metrics.RecordJobFinished()

	if updatedJob, fetchErr := s.db.GetJobByID(job.ID); fetchErr == nil {
		s.notifier.Notify(statusCompleted, updatedJob)
	}
}

// removeUploadTemp removes an upload's temp file unless it was already moved to
// its final location.
func removeUploadTemp(tempPath string) {
	// #nosec G703 - tempPath is created inside the validated output directory
	if err := os.Remove(tempPath); err != nil && !os.IsNotExist(err) {
		slog.Warn("Failed to remove temp file", "path", tempPath, "error", err)
	}
}

// nextVideoPart advances the multipart stream to the "video" file part. A
// "metadata" field that precedes it (JSON source metadata from the worker) is
// returned alongside; other fields are skipped.
func nextVideoPart(reader *multipart.Reader) (*multipart.Part, []byte, error) {
	var metadata []byte
	for {
		part, err := reader.NextPart()
		if err != nil {
			return nil, nil, fmt.Errorf("video part not found: %w", err)
		}
		switch part.FormName() {
		case "video":
			return part, metadata, nil
		case "metadata":
			data, readErr := io.ReadAll(io.LimitReader(part, maxUploadMetadataSize))
			if readErr == nil {
				metadata = data
			}
		}
		_ = part.Close()
	}
}
