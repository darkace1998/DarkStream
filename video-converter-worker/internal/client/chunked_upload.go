package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"
	"github.com/darkace1998/video-converter-common/utils"
)

// ErrChunkedUploadUnsupported is returned when the master does not implement
// the chunked upload endpoint, so the caller can fall back to a single-stream
// multipart upload.
var ErrChunkedUploadUnsupported = errors.New("master does not support chunked uploads")

// defaultChunkSize is used when chunked uploads are enabled without an
// explicit chunk size (32 MiB).
const defaultChunkSize = 32 << 20

// maxServerChunkBody mirrors the master's maxChunkBodySize (256 MiB): chunks
// larger than this are rejected by the master with a permanent error.
const maxServerChunkBody = 256 << 20

// chunkUploadParallelism is the number of chunks uploaded concurrently.
const chunkUploadParallelism = 4

// chunkUpload is one file being uploaded in chunks.
type chunkUpload struct {
	mc        *MasterClient
	jobID     string
	file      *os.File
	totalSize int64
	outputExt string
	metadata  string

	mu          sync.Mutex
	transferred int64
	callback    ProgressCallback
	complete    bool
}

// UploadConvertedVideoChunked uploads a converted video, and the source metadata
// of the job (may be nil), in parallel chunks via POST /api/worker/upload-chunk.
// It returns ErrChunkedUploadUnsupported when the master is older and lacks the
// endpoint.
func (mc *MasterClient) UploadConvertedVideoChunked(jobID, filePath string, metadata *models.Job, progressCallback ProgressCallback) error {
	if err := utils.ValidateSecureTransport(mc.baseURL, mc.hasCredential()); err != nil {
		return err
	}

	// #nosec G304 - filePath comes from job metadata, not untrusted input
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("failed to open video file: %w", err)
	}
	defer func() { _ = file.Close() }()

	fileInfo, err := file.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat video file: %w", err)
	}
	if fileInfo.Size() == 0 {
		return fmt.Errorf("refusing to chunk-upload empty file %s", filePath)
	}

	upload := &chunkUpload{
		mc: mc, jobID: jobID, file: file, totalSize: fileInfo.Size(),
		outputExt: filepath.Ext(filePath), callback: progressCallback,
	}
	if metadata != nil {
		payload, err := uploadMetadata(metadata)
		if err != nil {
			return err
		}
		upload.metadata = string(payload)
	}

	chunkSize := mc.chunkSize
	if chunkSize <= 0 {
		chunkSize = defaultChunkSize
	}
	return upload.run(min(chunkSize, maxServerChunkBody))
}

// run uploads all chunks. The first chunk that fails for good stops the others.
func (cu *chunkUpload) run(chunkSize int64) error {
	ctx, cancel := context.WithCancelCause(cu.mc.reqContext())
	defer cancel(nil)

	offsets := make(chan int64)
	var wg sync.WaitGroup
	for range chunkUploadParallelism {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for off := range offsets {
				if err := cu.sendWithRetry(ctx, off, min(chunkSize, cu.totalSize-off)); err != nil {
					cancel(err) // only the first error is kept
				}
			}
		}()
	}
	for off := int64(0); off < cu.totalSize && ctx.Err() == nil; off += chunkSize {
		select {
		case offsets <- off:
		case <-ctx.Done():
		}
	}
	close(offsets)
	wg.Wait()

	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if !cu.complete {
		return errors.New("master did not complete the upload although all chunks were sent")
	}
	return nil
}

// sendWithRetry uploads one chunk with retries.
func (cu *chunkUpload) sendWithRetry(ctx context.Context, off, length int64) error {
	const maxRetries = 3
	baseDelay := 2 * time.Second

	var lastErr error
	for attempt := range maxRetries {
		if attempt > 0 {
			delay := baseDelay * time.Duration(1<<(attempt-1))
			if err := sleepWithContext(ctx, delay); err != nil {
				return fmt.Errorf("upload cancelled during retry backoff: %w", err)
			}
		}

		lastErr = cu.send(ctx, off, length)
		if lastErr == nil {
			return nil
		}
		if errors.Is(lastErr, ErrChunkedUploadUnsupported) || isPermanentHTTPError(lastErr) || ctx.Err() != nil {
			return lastErr
		}
		slog.Warn("Chunk upload failed, retrying", paramJobID, cu.jobID, "offset", off, "attempt", attempt+1, "error", lastErr)
	}
	return fmt.Errorf("chunk upload failed after %d attempts: %w", maxRetries, lastErr)
}

// chunkProgress tracks how much of one chunk is counted in the total. The HTTP
// transport may still read the body for a moment after the request returned, so
// updates after finish are ignored.
type chunkProgress struct {
	upload   *chunkUpload
	counted  int64
	finished bool
}

func (cp *chunkProgress) update(transferred, _ int64) { cp.set(transferred, false) }

// finish sets the final count: the whole chunk, or nothing if it has to be sent
// again.
func (cp *chunkProgress) finish(transferred int64) { cp.set(transferred, true) }

func (cp *chunkProgress) set(transferred int64, final bool) {
	cu := cp.upload
	// Holding the lock during the callback keeps the reported totals in order.
	cu.mu.Lock()
	defer cu.mu.Unlock()
	if cp.finished {
		return
	}
	cp.finished = final
	changed := transferred - cp.counted
	cp.counted = transferred
	cu.transferred += changed
	if cu.callback != nil && changed > 0 {
		cu.callback(cu.transferred, cu.totalSize)
	}
}

// send uploads one chunk as a raw body.
func (cu *chunkUpload) send(ctx context.Context, off, length int64) (err error) {
	mc := cu.mc
	progress := &chunkProgress{upload: cu}
	defer func() {
		if err != nil {
			progress.finish(0)
		} else {
			progress.finish(length)
		}
	}()
	body := NewProgressReader(mc.throttle(io.NewSectionReader(cu.file, off, length)), length, progress.update)

	requestURL, err := utils.BuildURL(mc.baseURL, "/api/worker/upload-chunk", url.Values{
		paramJobID:    {cu.jobID},
		paramWorkerID: {mc.workerID},
		"offset":      {strconv.FormatInt(off, 10)},
		"total_size":  {strconv.FormatInt(cu.totalSize, 10)},
		"output_ext":  {cu.outputExt},
	})
	if err != nil {
		return fmt.Errorf("failed to build chunk URL: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, body)
	if err != nil {
		return fmt.Errorf("failed to create chunk request: %w", err)
	}
	req.ContentLength = length
	req.Header.Set("Content-Type", "application/octet-stream")
	if cu.metadata != "" {
		req.Header.Set(constants.HeaderJobMetadata, cu.metadata)
	}
	mc.addAuthHeader(req)

	client := &http.Client{Timeout: mc.uploadTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("chunk upload request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		var result struct {
			Complete bool `json:"complete"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return fmt.Errorf("failed to decode chunk response: %w", err)
		}
		if result.Complete {
			cu.mu.Lock()
			cu.complete = true
			cu.mu.Unlock()
		}
		return nil
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return ErrChunkedUploadUnsupported
	default:
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &httpStatusError{statusCode: resp.StatusCode, body: string(message)}
	}
}

// SetChunkSize sets the chunk size in bytes for chunked uploads (0 = disabled).
func (mc *MasterClient) SetChunkSize(bytes int64) {
	mc.chunkSize = bytes
}
