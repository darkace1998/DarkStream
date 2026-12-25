// Package db provides database tracking for jobs and workers.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/darkace1998/video-converter-common/models"
	// SQLite driver for database/sql
	_ "github.com/mattn/go-sqlite3"

	"github.com/darkace1998/video-converter-common/utils"
)

// Tracker manages job and worker state in SQLite database
type Tracker struct {
	db *sql.DB
}

// ErrWorkerNotFound is returned when an operation names an unknown worker
var ErrWorkerNotFound = errors.New("worker not found")

// ErrJobAlreadyExists is returned when attempting to create a job that already exists
var ErrJobAlreadyExists = errors.New("job already exists")

// sqlAndStartedAt is the SQL fragment appended to guard job transitions against a stale started_at value.
const sqlAndStartedAt = " AND started_at = ?"

// Job statuses accepted by the prune/query helpers.
const (
	statusCompleted = "completed"
	statusFailed    = "failed"
	statusCancelled = "cancelled"
	statusAll       = "all"
)

// sqlTypeInteger is the SQLite column type used by the schema migrations.
const sqlTypeInteger = "INTEGER"

// ConnectionPoolConfig holds configuration for database connection pooling
type ConnectionPoolConfig struct {
	MaxOpenConnections int           // Maximum number of open connections to the database
	MaxIdleConnections int           // Maximum number of idle connections in the pool
	ConnMaxLifetime    time.Duration // Maximum lifetime of a connection (0 = unlimited)
	ConnMaxIdleTime    time.Duration // Maximum idle time of a connection (0 = unlimited)
}

// DefaultConnectionPoolConfig returns default connection pool configuration
func DefaultConnectionPoolConfig() ConnectionPoolConfig {
	return ConnectionPoolConfig{
		MaxOpenConnections: 25,               // SQLite typically works well with 25 connections
		MaxIdleConnections: 5,                // Keep 5 idle connections ready
		ConnMaxLifetime:    time.Hour,        // Recycle connections after 1 hour
		ConnMaxIdleTime:    10 * time.Minute, // Close idle connections after 10 minutes
	}
}

// New creates a new database tracker instance with default connection pool configuration
func New(dbPath string) (*Tracker, error) {
	return NewWithConfig(dbPath, DefaultConnectionPoolConfig())
}

// NewWithConfig creates a new database tracker instance with custom connection pool configuration
func NewWithConfig(dbPath string, poolConfig ConnectionPoolConfig) (*Tracker, error) {
	// WAL + busy_timeout let the parallel scan engines, watchers and HTTP
	// handlers share one database. synchronous=NORMAL skips the per-commit
	// fsync in WAL mode (still crash-safe for application crashes; only a
	// power loss can lose the last commits), which matters a lot when the DB
	// lives on slow/network storage and scans upsert per-file state.
	db, err := sql.Open("sqlite3", dbPath+"?_journal_mode=WAL&_busy_timeout=15000&_synchronous=NORMAL&_foreign_keys=on")
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	// Configure connection pool
	if poolConfig.MaxOpenConnections > 0 {
		db.SetMaxOpenConns(poolConfig.MaxOpenConnections)
		slog.Info("Database connection pool configured",
			"max_open_connections", poolConfig.MaxOpenConnections)
	}

	if poolConfig.MaxIdleConnections > 0 {
		db.SetMaxIdleConns(poolConfig.MaxIdleConnections)
		slog.Info("Database idle connections configured",
			"max_idle_connections", poolConfig.MaxIdleConnections)
	}

	if poolConfig.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(poolConfig.ConnMaxLifetime)
		slog.Info("Database connection max lifetime configured",
			"conn_max_lifetime", poolConfig.ConnMaxLifetime)
	}

	if poolConfig.ConnMaxIdleTime > 0 {
		db.SetConnMaxIdleTime(poolConfig.ConnMaxIdleTime)
		slog.Info("Database connection max idle time configured",
			"conn_max_idle_time", poolConfig.ConnMaxIdleTime)
	}

	err = db.Ping()
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	tracker := &Tracker{db: db}
	err = tracker.initSchema()
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to initialize schema: %w", err)
	}

	return tracker, nil
}

// GetFileScanState returns the stored scan state for path. ok is false when
// the file has never been scanned (or its record was removed).
func (t *Tracker) GetFileScanState(path string) (size int64, mtimeNs int64, hash string, algo string, ok bool, err error) {
	err = t.db.QueryRow(`
		SELECT size, mtime_ns, COALESCE(hash, ''), COALESCE(algo, '')
		FROM files WHERE path = ?
	`, path).Scan(&size, &mtimeNs, &hash, &algo)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, "", "", false, nil
		}
		return 0, 0, "", "", false, fmt.Errorf("failed to query file scan state: %w", err)
	}
	return size, mtimeNs, hash, algo, true, nil
}

// UpsertFileScanState records the scan state of a file so later scans can skip
// re-hashing it when size and mtime are unchanged.
func (t *Tracker) UpsertFileScanState(path string, size int64, mtimeNs int64, hash, algo string) error {
	now := time.Now()
	_, err := t.db.Exec(`
		INSERT INTO files (path, size, mtime_ns, hash, algo, first_seen, last_seen)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
			size = excluded.size,
			mtime_ns = excluded.mtime_ns,
			hash = excluded.hash,
			algo = excluded.algo,
			last_seen = excluded.last_seen
	`, path, size, mtimeNs, hash, algo, now, now)
	if err != nil {
		return fmt.Errorf("failed to upsert file scan state: %w", err)
	}
	return nil
}

// DeleteFileScanState removes the scan state for a file (e.g. when the source
// file is deleted from disk).
func (t *Tracker) DeleteFileScanState(path string) error {
	_, err := t.db.Exec(`DELETE FROM files WHERE path = ?`, path)
	if err != nil {
		return fmt.Errorf("failed to delete file scan state: %w", err)
	}
	return nil
}

// CreateJob inserts a new job into the database
// Returns error if insertion failed, nil if successful or if job already exists
func (t *Tracker) CreateJob(job *models.Job) error {
	result, err := t.db.Exec(`
		INSERT OR IGNORE INTO jobs (
			id, source_path, output_path, status, priority, retry_count,
			max_retries, created_at, source_checksum
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, job.ID, job.SourcePath, job.OutputPath, job.Status, job.Priority,
		job.RetryCount, job.MaxRetries, job.CreatedAt, job.SourceChecksum)
	if err != nil {
		return fmt.Errorf("failed to execute insert: %w", err)
	}

	// Check if a row was actually inserted
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	// Return a sentinel error if job already existed
	if rowsAffected == 0 {
		return ErrJobAlreadyExists
	}

	return nil
}

// maxLogTailSize caps how much of a worker-side job log is stored per job.
const maxLogTailSize = 64 << 10 // 64 KiB

// SetJobLogTail stores the (already truncated) worker-side log tail on the
// job, if the job exists. Best-effort: errors are logged, not returned, so a
// log write can never fail a job transition.
func (t *Tracker) SetJobLogTail(jobID, tail string) {
	if tail == "" {
		return
	}
	if len(tail) > maxLogTailSize {
		tail = tail[len(tail)-maxLogTailSize:]
	}
	if _, err := t.db.Exec(`UPDATE jobs SET log_tail = ? WHERE id = ?`, tail, jobID); err != nil {
		slog.Warn("Failed to store job log tail", "job_id", jobID, "error", err)
	}
}

// PruneJobsOlderThan removes finished jobs (completed/failed/cancelled) whose
// completion time is older than the cutoff. Pending/processing jobs are never
// touched. Orphaned job_progress rows are removed as well. Returns the number
// of deleted jobs. Timestamps are stored as text including their UTC offset, so
// they are compared via julianday() (see GetActiveWorkers).
func (t *Tracker) PruneJobsOlderThan(cutoff time.Time) (int, error) {
	// Run all deletes in one transaction on a single connection: a crash
	// mid-prune must not leave a half-pruned state, and one commit is cheaper
	// than three. Auxiliary tables (job_progress orphans, webhook deliveries,
	// audit log) age out with the same window so they cannot grow unbounded.
	// known_outputs is deliberately kept forever: it is what lets the
	// scanner recognise outputs it already produced instead of re-queuing
	// them (issue #142).
	conn, err := t.db.Conn(context.Background())
	if err != nil {
		return 0, fmt.Errorf("failed to get db connection for prune: %w", err)
	}
	defer func() { _ = conn.Close() }()

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, fmt.Errorf("failed to begin prune transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	result, err := tx.Exec(`
		DELETE FROM jobs
		WHERE status IN ('completed', 'failed', 'cancelled')
		  AND julianday(COALESCE(completed_at, created_at)) < julianday(?)
	`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("failed to prune old jobs: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to get deleted row count: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM job_progress WHERE job_id NOT IN (SELECT id FROM jobs)`); err != nil {
		slog.Warn("Failed to remove orphaned job progress rows", "error", err)
	}
	if _, err := tx.Exec(`DELETE FROM webhook_deliveries WHERE julianday(ts) < julianday(?)`, cutoff); err != nil {
		slog.Warn("Failed to prune webhook deliveries", "error", err)
	}
	if _, err := tx.Exec(`DELETE FROM audit_log WHERE julianday(ts) < julianday(?)`, cutoff); err != nil {
		slog.Warn("Failed to prune audit log", "error", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("failed to commit prune transaction: %w", err)
	}
	committed = true
	return int(rowsAffected), nil
}

// BackupDatabase writes a consistent online backup of the database to destPath
// using VACUUM INTO (safe with WAL while the master is running).
func (t *Tracker) BackupDatabase(destPath string) error {
	// #nosec G201 -- destPath is a server-generated path, not user input
	_, err := t.db.Exec(`VACUUM INTO ?`, destPath)
	if err != nil {
		return fmt.Errorf("failed to create database backup: %w", err)
	}
	return nil
}

// WebhookDelivery records the outcome of one webhook delivery.
type WebhookDelivery struct {
	ID         int64     `json:"id"`
	TS         time.Time `json:"ts"`
	Event      string    `json:"event"`
	JobID      string    `json:"job_id"`
	URL        string    `json:"url"`
	Attempts   int       `json:"attempts"`
	StatusCode int       `json:"status_code"`
	Error      string    `json:"error,omitempty"`
}

// RecordWebhookDelivery stores a webhook delivery outcome. Best-effort. The
// URL is stored credential-redacted (userinfo/query stripped) because webhook
// URLs frequently embed tokens.
func (t *Tracker) RecordWebhookDelivery(event, jobID, rawURL string, attempts, statusCode int, deliveryErr error) {
	errStr := ""
	if deliveryErr != nil {
		errStr = deliveryErr.Error()
	}
	url := utils.RedactURL(rawURL)
	if _, err := t.db.Exec(`
		INSERT INTO webhook_deliveries (ts, event, job_id, url, attempts, status_code, error)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, time.Now(), event, jobID, url, attempts, statusCode, errStr); err != nil {
		slog.Warn("Failed to record webhook delivery", "event", event, "job_id", jobID, "error", err)
	}
}

// ListWebhookDeliveries returns the most recent deliveries, newest first.
func (t *Tracker) ListWebhookDeliveries(limit int) ([]WebhookDelivery, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := t.db.Query(`
		SELECT id, ts, event, COALESCE(job_id, ''), url, attempts, COALESCE(status_code, 0), COALESCE(error, '')
		FROM webhook_deliveries ORDER BY id DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to list webhook deliveries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]WebhookDelivery, 0)
	for rows.Next() {
		var d WebhookDelivery
		if err := rows.Scan(&d.ID, &d.TS, &d.Event, &d.JobID, &d.URL, &d.Attempts, &d.StatusCode, &d.Error); err != nil {
			return nil, fmt.Errorf("failed to scan webhook delivery: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetJobByID retrieves a job by its ID
func (t *Tracker) GetJobByID(jobID string) (*models.Job, error) {
	var job models.Job
	var startedAt, completedAt sql.NullTime

	err := t.db.QueryRow(`
		SELECT id, source_path, output_path, status, COALESCE(priority, 5), created_at,
			COALESCE(worker_id, ''), retry_count, max_retries,
			started_at, completed_at, COALESCE(error_message, ''),
			COALESCE(source_duration, 0), COALESCE(output_size, 0),
			COALESCE(source_checksum, ''), COALESCE(output_checksum, ''),
			COALESCE(source_width, 0), COALESCE(source_height, 0),
			COALESCE(source_video_codec, ''), COALESCE(source_audio_codec, ''),
			COALESCE(source_bitrate, 0), COALESCE(source_file_size, 0),
			COALESCE(log_tail, '')
		FROM jobs WHERE id = ?
	`, jobID).Scan(&job.ID, &job.SourcePath, &job.OutputPath, &job.Status, &job.Priority, &job.CreatedAt,
		&job.WorkerID, &job.RetryCount, &job.MaxRetries,
		&startedAt, &completedAt, &job.ErrorMessage,
		&job.SourceDuration, &job.OutputSize,
		&job.SourceChecksum, &job.OutputChecksum,
		&job.SourceWidth, &job.SourceHeight,
		&job.SourceVideoCodec, &job.SourceAudioCodec,
		&job.SourceBitrate, &job.SourceFileSize, &job.LogTail)

	if err != nil {
		return nil, fmt.Errorf("failed to scan job row: %w", err)
	}

	if startedAt.Valid {
		job.StartedAt = &startedAt.Time
	}
	if completedAt.Valid {
		job.CompletedAt = &completedAt.Time
	}

	return &job, nil
}

// GetNextPendingJob retrieves the next pending job from the queue
func (t *Tracker) GetNextPendingJob() (*models.Job, error) {
	var job models.Job
	var startedAt, completedAt sql.NullTime

	err := t.db.QueryRow(`
		SELECT id, source_path, output_path, status, COALESCE(priority, 5), created_at,
			COALESCE(worker_id, ''), retry_count, max_retries,
			started_at, completed_at, COALESCE(error_message, ''),
			COALESCE(source_duration, 0), COALESCE(output_size, 0),
			COALESCE(source_checksum, ''), COALESCE(output_checksum, '')
		FROM jobs WHERE status = 'pending'
		ORDER BY priority DESC, created_at ASC LIMIT 1
	`).Scan(&job.ID, &job.SourcePath, &job.OutputPath, &job.Status, &job.Priority, &job.CreatedAt,
		&job.WorkerID, &job.RetryCount, &job.MaxRetries,
		&startedAt, &completedAt, &job.ErrorMessage,
		&job.SourceDuration, &job.OutputSize,
		&job.SourceChecksum, &job.OutputChecksum)

	if err != nil {
		return nil, fmt.Errorf("failed to scan job row: %w", err)
	}

	if startedAt.Valid {
		job.StartedAt = &startedAt.Time
	}
	if completedAt.Valid {
		job.CompletedAt = &completedAt.Time
	}

	return &job, nil
}

// ClaimNextPendingJob atomically claims the next pending job for a worker.
func (t *Tracker) ClaimNextPendingJob(ctx context.Context, workerID string) (*models.Job, error) {
	jobs, err := t.ClaimNextPendingJobs(ctx, workerID, 1)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	return jobs[0], nil
}

// ClaimNextPendingJobs atomically claims up to limit pending jobs for a worker.
func (t *Tracker) ClaimNextPendingJobs(ctx context.Context, workerID string, limit int) ([]*models.Job, error) {
	if limit <= 0 {
		return []*models.Job{}, nil
	}
	if limit > 100 {
		limit = 100
	}

	conn, err := t.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get database connection: %w", err)
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil {
			slog.Warn("Failed to close database connection", "error", closeErr)
		}
	}()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return nil, fmt.Errorf("failed to begin claim transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			if _, rollbackErr := conn.ExecContext(context.Background(), "ROLLBACK"); rollbackErr != nil {
				slog.Warn("Failed to rollback claim transaction", "error", rollbackErr)
			}
		}
	}()

	rows, err := conn.QueryContext(ctx, `
		SELECT id, source_path, output_path, status, COALESCE(priority, 5), created_at,
			COALESCE(worker_id, ''), retry_count, max_retries,
			started_at, completed_at, COALESCE(error_message, ''),
			COALESCE(source_duration, 0), COALESCE(output_size, 0),
			COALESCE(source_checksum, ''), COALESCE(output_checksum, '')
		FROM jobs WHERE status = 'pending'
		ORDER BY priority DESC, created_at ASC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query pending jobs for claim: %w", err)
	}

	jobs, scanErr := t.scanJobsFromRows(rows)
	if scanErr != nil {
		return nil, scanErr
	}

	if len(jobs) == 0 {
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return nil, fmt.Errorf("failed to commit empty claim transaction: %w", err)
		}
		committed = true
		return []*models.Job{}, nil
	}

	now := time.Now()
	for _, job := range jobs {
		job.Status = "processing"
		job.WorkerID = workerID
		job.StartedAt = &now

		_, err = conn.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'processing', worker_id = ?, started_at = ?
			WHERE id = ?
		`, workerID, now, job.ID)
		if err != nil {
			return nil, fmt.Errorf("failed to update claimed job: %w", err)
		}
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, fmt.Errorf("failed to commit claim transaction: %w", err)
	}
	committed = true

	sort.SliceStable(jobs, func(i, j int) bool {
		if jobs[i].Priority != jobs[j].Priority {
			return jobs[i].Priority > jobs[j].Priority
		}
		return jobs[i].CreatedAt.Before(jobs[j].CreatedAt)
	})

	return jobs, nil
}

// GetNextPendingJobs retrieves multiple pending jobs from the queue for batch processing
// Returns up to 'limit' jobs ordered by priority (highest first) and creation time
func (t *Tracker) GetNextPendingJobs(limit int) ([]*models.Job, error) {
	if limit <= 0 {
		limit = 1
	}
	if limit > 100 {
		limit = 100 // Cap at 100 to prevent excessive queries
	}

	query := `
		SELECT id, source_path, output_path, status, COALESCE(priority, 5), created_at,
			COALESCE(worker_id, ''), retry_count, max_retries,
			started_at, completed_at, COALESCE(error_message, ''),
			COALESCE(source_duration, 0), COALESCE(output_size, 0),
			COALESCE(source_checksum, ''), COALESCE(output_checksum, '')
		FROM jobs WHERE status = 'pending'
		ORDER BY priority DESC, created_at ASC
		LIMIT ?
	`

	rows, err := t.db.Query(query, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query pending jobs: %w", err)
	}
	defer func() {
		closeErr := rows.Close()
		if closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var jobs []*models.Job
	for rows.Next() {
		var job models.Job
		var startedAt, completedAt sql.NullTime

		scanErr := rows.Scan(
			&job.ID, &job.SourcePath, &job.OutputPath, &job.Status, &job.Priority, &job.CreatedAt,
			&job.WorkerID, &job.RetryCount, &job.MaxRetries,
			&startedAt, &completedAt, &job.ErrorMessage,
			&job.SourceDuration, &job.OutputSize,
			&job.SourceChecksum, &job.OutputChecksum,
		)
		if scanErr != nil {
			slog.Warn("Failed to scan job row", "error", scanErr)
			continue
		}

		if startedAt.Valid {
			job.StartedAt = &startedAt.Time
		}
		if completedAt.Valid {
			job.CompletedAt = &completedAt.Time
		}

		jobs = append(jobs, &job)
	}

	err = rows.Err()
	if err != nil {
		return nil, fmt.Errorf("error iterating job rows: %w", err)
	}

	return jobs, nil
}

// CountPendingJobs returns the number of jobs with pending status
func (t *Tracker) CountPendingJobs() (int, error) {
	var count int
	err := t.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status = 'pending'`).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("failed to count pending jobs: %w", err)
	}
	return count, nil
}

// UpdateJobPriority updates the priority of a specific job
func (t *Tracker) UpdateJobPriority(jobID string, priority int) error {
	result, err := t.db.Exec(`
		UPDATE jobs SET priority = ? WHERE id = ?
	`, priority, jobID)
	if err != nil {
		return fmt.Errorf("failed to update job priority: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return fmt.Errorf("job not found: %s", jobID)
	}

	return nil
}

// UpdateJob updates an existing job in the database
func (t *Tracker) UpdateJob(job *models.Job) error {
	_, err := t.db.Exec(`
		UPDATE jobs SET
			status = ?, priority = ?, worker_id = ?, started_at = ?,
			completed_at = ?, error_message = ?, retry_count = ?,
			source_duration = ?, output_size = ?,
			source_checksum = ?, output_checksum = ?,
			source_width = ?, source_height = ?,
			source_video_codec = ?, source_audio_codec = ?,
			source_bitrate = ?, source_file_size = ?
		WHERE id = ?
	`, job.Status, job.Priority, job.WorkerID, job.StartedAt, job.CompletedAt,
		job.ErrorMessage, job.RetryCount, job.SourceDuration,
		job.OutputSize, job.SourceChecksum, job.OutputChecksum,
		job.SourceWidth, job.SourceHeight,
		job.SourceVideoCodec, job.SourceAudioCodec,
		job.SourceBitrate, job.SourceFileSize, job.ID)
	if err != nil {
		return fmt.Errorf("failed to update job: %w", err)
	}
	return nil
}

// SetWorkerStatus sets the status of a specific worker. It returns
// ErrWorkerNotFound when the worker has never registered.
func (t *Tracker) SetWorkerStatus(workerID, status string) error {
	matched, err := t.execJobTransition(`
		UPDATE workers
		SET status = ?
		WHERE id = ?
	`, status, workerID)
	if err != nil {
		return fmt.Errorf("failed to set worker status: %w", err)
	}
	if !matched {
		return ErrWorkerNotFound
	}
	return nil
}

// ResumeWorker lifts a worker's pause. A worker that is not paused keeps its
// status, so resuming cannot make an offline worker look online.
func (t *Tracker) ResumeWorker(workerID string) error {
	matched, err := t.execJobTransition(`
		UPDATE workers
		SET status = CASE WHEN status = 'paused' THEN 'online' ELSE status END
		WHERE id = ?
	`, workerID)
	if err != nil {
		return fmt.Errorf("failed to resume worker: %w", err)
	}
	if !matched {
		return ErrWorkerNotFound
	}
	return nil
}

// DeleteWorker removes a worker from the database
func (t *Tracker) DeleteWorker(workerID string) error {
	_, err := t.db.Exec(`DELETE FROM workers WHERE id = ?`, workerID)
	if err != nil {
		return fmt.Errorf("failed to delete worker: %w", err)
	}
	return nil
}

// UpdateWorkerHeartbeat updates worker status in the database
func (t *Tracker) UpdateWorkerHeartbeat(hb *models.WorkerHeartbeat) error {
	_, err := t.db.Exec(`
		INSERT INTO workers (
			id, hostname, last_heartbeat, vulkan_available,
			active_jobs, gpu_name, cpu_usage, memory_usage, status
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			hostname = excluded.hostname,
			last_heartbeat = excluded.last_heartbeat,
			vulkan_available = excluded.vulkan_available,
			gpu_name = excluded.gpu_name,
			active_jobs = excluded.active_jobs,
			cpu_usage = excluded.cpu_usage,
			memory_usage = excluded.memory_usage,
			status = CASE WHEN workers.status = 'paused' THEN 'paused' ELSE excluded.status END
	`, hb.WorkerID, hb.Hostname, hb.Timestamp, hb.VulkanAvailable,
		hb.ActiveJobs, hb.GPU, hb.CPUUsage, hb.MemoryUsage, hb.Status)
	if err != nil {
		return fmt.Errorf("failed to upsert worker heartbeat: %w", err)
	}
	return nil
}

// HasJobWithSourceChecksum checks if a job already exists with the given source checksum
// and has a status other than 'failed' or 'cancelled'.
func (t *Tracker) HasJobWithSourceChecksum(checksum string) (bool, error) {
	if checksum == "" {
		return false, nil
	}

	var count int
	err := t.db.QueryRow(`
		SELECT COUNT(*) FROM jobs
		WHERE source_checksum = ? AND status NOT IN ('failed', 'cancelled')
	`, checksum).Scan(&count)

	if err != nil {
		return false, fmt.Errorf("failed to check job by checksum: %w", err)
	}

	return count > 0, nil
}

// GetJobStats returns statistics about job statuses
func (t *Tracker) GetJobStats() (map[string]any, error) {
	stats := make(map[string]any)

	rows, err := t.db.Query(`
		SELECT status, COUNT(*) as count
		FROM jobs
		GROUP BY status
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to query job stats: %w", err)
	}
	defer func() {
		closeErr := rows.Close()
		if closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	for rows.Next() {
		var status string
		var count int
		scanErr := rows.Scan(&status, &count)
		if scanErr != nil {
			slog.Warn("Failed to scan job stats row", "error", scanErr)
			continue
		}
		stats[status] = count
	}

	err = rows.Err()
	if err != nil {
		return nil, fmt.Errorf("error iterating job stats rows: %w", err)
	}

	return stats, nil
}

// execJobTransition executes a conditional job update and reports whether it matched any rows.
func (t *Tracker) execJobTransition(query string, args ...any) (bool, error) {
	result, err := t.db.Exec(query, args...)
	if err != nil {
		return false, err
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}

	return rowsAffected > 0, nil
}

// GetWorkers returns all workers from the database
func (t *Tracker) GetWorkers() ([]*models.WorkerHeartbeat, error) {
	rows, err := t.db.Query(`
		SELECT id, hostname, last_heartbeat, vulkan_available,
			active_jobs, gpu_name, cpu_usage, memory_usage,
			COALESCE(status, 'online') as status
		FROM workers
		ORDER BY last_heartbeat DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to query workers: %w", err)
	}
	defer func() {
		closeErr := rows.Close()
		if closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var workers []*models.WorkerHeartbeat
	for rows.Next() {
		var w models.WorkerHeartbeat
		var lastHeartbeat sql.NullTime
		scanErr := rows.Scan(
			&w.WorkerID, &w.Hostname, &lastHeartbeat, &w.VulkanAvailable,
			&w.ActiveJobs, &w.GPU, &w.CPUUsage, &w.MemoryUsage, &w.Status,
		)
		if scanErr != nil {
			slog.Warn("Failed to scan worker row", "error", scanErr)
			continue
		}
		if lastHeartbeat.Valid {
			w.Timestamp = lastHeartbeat.Time
		}
		workers = append(workers, &w)
	}

	err = rows.Err()
	if err != nil {
		return nil, fmt.Errorf("error iterating worker rows: %w", err)
	}

	return workers, nil
}

// GetJobsByStatus retrieves all jobs with a specific status
func (t *Tracker) GetJobsByStatus(status string, limit int) ([]*models.Job, error) {
	// Validate limit parameter to prevent SQL injection
	if limit < 0 {
		return nil, fmt.Errorf("limit must be non-negative")
	}

	query := `
		SELECT id, source_path, output_path, status, COALESCE(priority, 5), created_at,
			COALESCE(worker_id, ''), retry_count, max_retries,
			started_at, completed_at, COALESCE(error_message, ''),
			COALESCE(source_duration, 0), COALESCE(output_size, 0),
			COALESCE(source_checksum, ''), COALESCE(output_checksum, '')
		FROM jobs WHERE status = ?
		ORDER BY created_at DESC
	`

	args := []any{status}

	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}

	rows, err := t.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query jobs by status: %w", err)
	}
	defer func() {
		closeErr := rows.Close()
		if closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var jobs []*models.Job
	for rows.Next() {
		var job models.Job
		var startedAt, completedAt sql.NullTime
		scanErr := rows.Scan(
			&job.ID, &job.SourcePath, &job.OutputPath, &job.Status, &job.Priority, &job.CreatedAt,
			&job.WorkerID, &job.RetryCount, &job.MaxRetries,
			&startedAt, &completedAt, &job.ErrorMessage,
			&job.SourceDuration, &job.OutputSize,
			&job.SourceChecksum, &job.OutputChecksum,
		)
		if scanErr != nil {
			slog.Warn("Failed to scan job row", "error", scanErr)
			continue
		}

		if startedAt.Valid {
			job.StartedAt = &startedAt.Time
		}
		if completedAt.Valid {
			job.CompletedAt = &completedAt.Time
		}

		jobs = append(jobs, &job)
	}

	err = rows.Err()
	if err != nil {
		return nil, fmt.Errorf("error iterating job rows: %w", err)
	}

	return jobs, nil
}

// GetJobHistory retrieves job history within a time range
func (t *Tracker) GetJobHistory(startTime, endTime string, limit int) ([]*models.Job, error) {
	// Validate limit parameter to prevent SQL injection
	if limit < 0 {
		return nil, fmt.Errorf("limit must be non-negative")
	}

	query := `
		SELECT id, source_path, output_path, status, COALESCE(priority, 5), created_at,
			COALESCE(worker_id, ''), retry_count, max_retries,
			started_at, completed_at, COALESCE(error_message, ''),
			COALESCE(source_duration, 0), COALESCE(output_size, 0),
			COALESCE(source_checksum, ''), COALESCE(output_checksum, '')
		FROM jobs
		WHERE julianday(created_at) BETWEEN julianday(?) AND julianday(?)
		ORDER BY created_at DESC
	`

	args := []any{startTime, endTime}

	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}

	rows, err := t.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query job history: %w", err)
	}
	defer func() {
		closeErr := rows.Close()
		if closeErr != nil {
			slog.Warn("Failed to close rows", "error", closeErr)
		}
	}()

	var jobs []*models.Job
	for rows.Next() {
		var job models.Job
		var startedAt, completedAt sql.NullTime
		scanErr := rows.Scan(
			&job.ID, &job.SourcePath, &job.OutputPath, &job.Status, &job.Priority, &job.CreatedAt,
			&job.WorkerID, &job.RetryCount, &job.MaxRetries,
			&startedAt, &completedAt, &job.ErrorMessage,
			&job.SourceDuration, &job.OutputSize,
			&job.SourceChecksum, &job.OutputChecksum,
		)
		if scanErr != nil {
			slog.Warn("Failed to scan job row", "error", scanErr)
			continue
		}

		if startedAt.Valid {
			job.StartedAt = &startedAt.Time
		}
		if completedAt.Valid {
			job.CompletedAt = &completedAt.Time
		}

		jobs = append(jobs, &job)
	}

	err = rows.Err()
	if err != nil {
		return nil, fmt.Errorf("error iterating job rows: %w", err)
	}

	return jobs, nil
}

// GetJobMetrics returns aggregated metrics for jobs
func (t *Tracker) GetJobMetrics() (map[string]any, error) {
	metrics := make(map[string]any)

	// Get total conversion time
	var totalDuration sql.NullFloat64
	err := t.db.QueryRow(`
		SELECT SUM(
			JULIANDAY(completed_at) - JULIANDAY(started_at)
		) * 24 * 60 * 60 as total_duration_seconds
		FROM jobs
		WHERE status = 'completed' AND started_at IS NOT NULL AND completed_at IS NOT NULL
	`).Scan(&totalDuration)

	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("failed to calculate total duration: %w", err)
	}

	if totalDuration.Valid {
		metrics["total_conversion_time_seconds"] = totalDuration.Float64
	} else {
		metrics["total_conversion_time_seconds"] = 0.0
	}

	// Get average conversion time
	var avgDuration sql.NullFloat64
	err = t.db.QueryRow(`
		SELECT AVG(
			JULIANDAY(completed_at) - JULIANDAY(started_at)
		) * 24 * 60 * 60 as avg_duration_seconds
		FROM jobs
		WHERE status = 'completed' AND started_at IS NOT NULL AND completed_at IS NOT NULL
	`).Scan(&avgDuration)

	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("failed to calculate average duration: %w", err)
	}

	if avgDuration.Valid {
		metrics["average_conversion_time_seconds"] = avgDuration.Float64
	} else {
		metrics["average_conversion_time_seconds"] = 0.0
	}

	// Get total output size
	var totalSize sql.NullInt64
	err = t.db.QueryRow(`
		SELECT SUM(output_size) as total_size
		FROM jobs
		WHERE status = 'completed'
	`).Scan(&totalSize)

	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("failed to calculate total size: %w", err)
	}

	if totalSize.Valid {
		metrics["total_output_size_bytes"] = totalSize.Int64
	} else {
		metrics["total_output_size_bytes"] = int64(0)
	}

	// Get job counts by status
	statusCounts := make(map[string]int)
	rows, err := t.db.Query(`
		SELECT status, COUNT(*) as count
		FROM jobs
		GROUP BY status
	`)
	if err != nil {
		return nil, fmt.Errorf("failed to query status counts: %w", err)
	}
	defer func() {
		err := rows.Close()
		if err != nil {
			slog.Warn("Failed to close rows", "error", err)
		}
	}()

	for rows.Next() {
		var status string
		var count int
		err := rows.Scan(&status, &count)
		if err != nil {
			slog.Warn("Failed to scan status count", "error", err)
			continue
		}
		statusCounts[status] = count
	}

	err = rows.Err()
	if err != nil {
		return nil, fmt.Errorf("error iterating status rows: %w", err)
	}

	metrics["status_counts"] = statusCounts

	return metrics, nil
}

// GetActiveWorkers returns workers that have sent a heartbeat within the threshold.
//
// Timestamps are stored as text including their UTC offset, so they are compared
// via julianday() (which normalizes to UTC) rather than as raw strings; a plain
// string comparison against datetime('now') is wrong whenever the stored value
// was written in a non-UTC time zone.
func (t *Tracker) GetActiveWorkers(heartbeatThresholdSeconds int) ([]*models.WorkerHeartbeat, error) {
	query := `
		SELECT id, hostname, last_heartbeat, vulkan_available,
			active_jobs, gpu_name, cpu_usage, memory_usage,
			COALESCE(status, 'online') as status
		FROM workers
		WHERE julianday(last_heartbeat) >= julianday('now', '-' || ? || ' seconds')
		ORDER BY last_heartbeat DESC
	`

	rows, err := t.db.Query(query, heartbeatThresholdSeconds)
	if err != nil {
		return nil, fmt.Errorf("failed to query active workers: %w", err)
	}
	defer func() {
		err := rows.Close()
		if err != nil {
			slog.Warn("Failed to close rows", "error", err)
		}
	}()

	var workers []*models.WorkerHeartbeat
	for rows.Next() {
		var w models.WorkerHeartbeat
		var lastHeartbeat sql.NullTime
		err := rows.Scan(
			&w.WorkerID, &w.Hostname, &lastHeartbeat, &w.VulkanAvailable,
			&w.ActiveJobs, &w.GPU, &w.CPUUsage, &w.MemoryUsage, &w.Status,
		)
		if err != nil {
			slog.Warn("Failed to scan worker row", "error", err)
			continue
		}
		if lastHeartbeat.Valid {
			w.Timestamp = lastHeartbeat.Time
		}
		workers = append(workers, &w)
	}

	err = rows.Err()
	if err != nil {
		return nil, fmt.Errorf("error iterating worker rows: %w", err)
	}

	return workers, nil
}

// PruneJobs removes jobs with the specified status (completed, failed, cancelled, or all).
// Returns the number of jobs deleted and any error.
func (t *Tracker) PruneJobs(status string) (int, error) {
	if status != statusCompleted && status != statusFailed && status != statusCancelled && status != statusAll {
		return 0, fmt.Errorf("invalid status for pruning: %s", status)
	}

	var query string
	var args []any

	if status == "all" {
		query = `DELETE FROM jobs WHERE status IN ('completed', 'failed', 'cancelled')`
	} else {
		query = `DELETE FROM jobs WHERE status = ?`
		args = append(args, status)
	}

	result, err := t.db.Exec(query, args...)
	if err != nil {
		return 0, fmt.Errorf("failed to prune jobs: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to get deleted row count: %w", err)
	}

	// SQLite does not enforce the ON DELETE CASCADE on job_progress unless foreign
	// keys are switched on per connection, so remove orphaned progress rows
	// explicitly. Job IDs are derived from the source path, so a stale row would
	// otherwise resurface as bogus progress if the same file is queued again.
	if _, err := t.db.Exec(`DELETE FROM job_progress WHERE job_id NOT IN (SELECT id FROM jobs)`); err != nil {
		slog.Warn("Failed to remove orphaned job progress rows", "error", err)
	}

	return int(rowsAffected), nil
}

// MarkWorkerOffline marks a worker as offline in the database. A paused worker
// keeps its paused status so the operator's pause survives a restart/outage.
func (t *Tracker) MarkWorkerOffline(workerID string) error {
	_, err := t.db.Exec(`
		UPDATE workers
		SET status = 'offline'
		WHERE id = ? AND COALESCE(status, '') != 'paused'
	`, workerID)
	if err != nil {
		return fmt.Errorf("failed to mark worker offline: %w", err)
	}
	return nil
}

// GetWorkerStats returns aggregated statistics for workers
func (t *Tracker) GetWorkerStats() (map[string]any, error) {
	stats := make(map[string]any)

	// Get total workers
	var totalWorkers int
	err := t.db.QueryRow(`SELECT COUNT(*) FROM workers`).Scan(&totalWorkers)
	if err != nil {
		return nil, fmt.Errorf("failed to count workers: %w", err)
	}
	stats["total_workers"] = totalWorkers

	// Get workers with Vulkan support
	var vulkanWorkers int
	err = t.db.QueryRow(`
		SELECT COUNT(*) FROM workers WHERE vulkan_available = 1
	`).Scan(&vulkanWorkers)
	if err != nil {
		return nil, fmt.Errorf("failed to count vulkan workers: %w", err)
	}
	stats["vulkan_workers"] = vulkanWorkers

	// Get average active jobs
	var avgActiveJobs sql.NullFloat64
	err = t.db.QueryRow(`
		SELECT AVG(active_jobs) FROM workers
	`).Scan(&avgActiveJobs)
	if err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("failed to calculate average active jobs: %w", err)
	}
	if avgActiveJobs.Valid {
		stats["average_active_jobs"] = avgActiveJobs.Float64
	} else {
		stats["average_active_jobs"] = 0.0
	}

	// Get average CPU usage
	var avgCPUUsage sql.NullFloat64
	err = t.db.QueryRow(`
		SELECT AVG(cpu_usage) FROM workers WHERE cpu_usage > 0
	`).Scan(&avgCPUUsage)
	if err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("failed to calculate average CPU usage: %w", err)
	}
	if avgCPUUsage.Valid {
		stats["average_cpu_usage"] = avgCPUUsage.Float64
	} else {
		stats["average_cpu_usage"] = 0.0
	}

	// Get average memory usage
	var avgMemoryUsage sql.NullFloat64
	err = t.db.QueryRow(`
		SELECT AVG(memory_usage) FROM workers WHERE memory_usage > 0
	`).Scan(&avgMemoryUsage)
	if err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("failed to calculate average memory usage: %w", err)
	}
	if avgMemoryUsage.Valid {
		stats["average_memory_usage"] = avgMemoryUsage.Float64
	} else {
		stats["average_memory_usage"] = 0.0
	}

	return stats, nil
}

// GetStaleProcessingJobs returns jobs stuck in processing state longer than timeout
func (t *Tracker) GetStaleProcessingJobs(timeoutSeconds int) ([]*models.Job, error) {
	query := `
		SELECT id, source_path, output_path, status, COALESCE(priority, 5), created_at,
			COALESCE(worker_id, ''), retry_count, max_retries,
			started_at, completed_at, COALESCE(error_message, ''),
			COALESCE(source_duration, 0), COALESCE(output_size, 0),
			COALESCE(source_checksum, ''), COALESCE(output_checksum, '')
		FROM jobs
		WHERE status = 'processing'
		AND started_at IS NOT NULL
		AND julianday(started_at) <= julianday('now', '-' || ? || ' seconds')
		ORDER BY started_at ASC
	`

	rows, err := t.db.Query(query, timeoutSeconds)
	if err != nil {
		return nil, fmt.Errorf("failed to query stale jobs: %w", err)
	}

	return t.scanJobsFromRows(rows)
}

// GetRetryableFailedJobs returns failed jobs that can be retried
func (t *Tracker) GetRetryableFailedJobs() ([]*models.Job, error) {
	query := `
		SELECT id, source_path, output_path, status, COALESCE(priority, 5), created_at,
			COALESCE(worker_id, ''), retry_count, max_retries,
			started_at, completed_at, COALESCE(error_message, ''),
			COALESCE(source_duration, 0), COALESCE(output_size, 0),
			COALESCE(source_checksum, ''), COALESCE(output_checksum, '')
		FROM jobs
		WHERE status = 'failed'
		AND retry_count < max_retries
		ORDER BY created_at ASC
	`

	rows, err := t.db.Query(query)
	if err != nil {
		return nil, fmt.Errorf("failed to query retryable jobs: %w", err)
	}

	return t.scanJobsFromRows(rows)
}

// GetJobsForWorker returns all jobs assigned to a worker
func (t *Tracker) GetJobsForWorker(workerID string) ([]*models.Job, error) {
	query := `
		SELECT id, source_path, output_path, status, COALESCE(priority, 5), created_at,
			COALESCE(worker_id, ''), retry_count, max_retries,
			started_at, completed_at, COALESCE(error_message, ''),
			COALESCE(source_duration, 0), COALESCE(output_size, 0),
			COALESCE(source_checksum, ''), COALESCE(output_checksum, '')
		FROM jobs
		WHERE worker_id = ? AND status = 'processing'
		ORDER BY started_at ASC
	`

	rows, err := t.db.Query(query, workerID)
	if err != nil {
		return nil, fmt.Errorf("failed to query worker jobs: %w", err)
	}

	return t.scanJobsFromRows(rows)
}

// ResetJobToPending resets a job status to pending for retry.
// The expected status, worker ID, and start time protect against stale retries racing with newer state.
func (t *Tracker) ResetJobToPending(jobID string, incrementRetry bool, expectedStatus, expectedWorkerID string, expectedStartedAt *time.Time) (bool, error) {
	query := `
		UPDATE jobs
		SET status = 'pending',
			worker_id = '',
			started_at = NULL,
			completed_at = NULL,
			error_message = '',
			output_size = NULL,
			output_checksum = ''
	`
	if incrementRetry {
		query += ", retry_count = retry_count + 1"
	}
	query += " WHERE id = ?"

	args := []any{jobID}
	if expectedStatus != "" {
		query += " AND status = ?"
		args = append(args, expectedStatus)
	}
	if expectedWorkerID != "" {
		query += " AND worker_id = ?"
		args = append(args, expectedWorkerID)
	}
	if expectedStartedAt != nil {
		query += sqlAndStartedAt
		args = append(args, *expectedStartedAt)
	}

	matched, err := t.execJobTransition(query, args...)
	if err != nil {
		return false, fmt.Errorf("failed to reset job to pending: %w", err)
	}
	if matched {
		// Drop the previous attempt's progress so the requeued job does not
		// report a stale percentage until a worker picks it up again.
		if delErr := t.DeleteJobProgress(jobID); delErr != nil {
			slog.Warn("Failed to clear progress for requeued job", "job_id", jobID, "error", delErr)
		}
	}
	return matched, nil
}

// MarkJobCompleted transitions a processing job to completed if it still belongs to the worker.
func (t *Tracker) MarkJobCompleted(jobID, workerID string, outputSize int64, outputChecksum string, expectedStartedAt *time.Time) (bool, error) {
	now := time.Now()
	query := `
		UPDATE jobs
		SET status = 'completed',
			worker_id = ?,
			completed_at = ?,
			output_size = ?,
			output_checksum = ?,
			error_message = ''
		WHERE id = ? AND status = 'processing' AND worker_id = ?
	`
	args := []any{workerID, now, outputSize, outputChecksum, jobID, workerID}
	if expectedStartedAt != nil {
		query += sqlAndStartedAt
		args = append(args, *expectedStartedAt)
	}
	matched, err := t.execJobTransition(query, args...)
	if err != nil {
		return false, fmt.Errorf("failed to complete job: %w", err)
	}
	return matched, nil
}

// MarkJobFailed transitions a processing job to failed if it still belongs to the worker.
// completed_at records when the attempt failed, which the retry monitor uses to
// space out retries; ResetJobToPending clears it again when the job is requeued.
func (t *Tracker) MarkJobFailed(jobID, workerID, errorMessage string, expectedStartedAt *time.Time) (bool, error) {
	query := `
		UPDATE jobs
		SET status = 'failed',
			worker_id = ?,
			error_message = ?,
			completed_at = ?
		WHERE id = ? AND status = 'processing' AND worker_id = ?
	`
	args := []any{workerID, errorMessage, time.Now(), jobID, workerID}
	if expectedStartedAt != nil {
		query += sqlAndStartedAt
		args = append(args, *expectedStartedAt)
	}
	matched, err := t.execJobTransition(query, args...)
	if err != nil {
		return false, fmt.Errorf("failed to mark job as failed: %w", err)
	}
	return matched, nil
}

// MarkJobFailedPermanently transitions a stale processing job to failed and records completion time.
func (t *Tracker) MarkJobFailedPermanently(jobID, workerID, errorMessage string, completedAt time.Time, expectedStartedAt *time.Time) (bool, error) {
	query := `
		UPDATE jobs
		SET status = 'failed',
			worker_id = ?,
			error_message = ?,
			completed_at = ?
		WHERE id = ? AND status = 'processing' AND worker_id = ?
	`
	args := []any{workerID, errorMessage, completedAt, jobID, workerID}
	if expectedStartedAt != nil {
		query += sqlAndStartedAt
		args = append(args, *expectedStartedAt)
	}
	matched, err := t.execJobTransition(query, args...)
	if err != nil {
		return false, fmt.Errorf("failed to mark job as permanently failed: %w", err)
	}
	return matched, nil
}

// MarkJobCancelled cancels a job if it is still pending or processing.
// The job is moved to the distinct 'cancelled' terminal status so the retry
// monitor (which only reprocesses 'failed' jobs) cannot resurrect it.
func (t *Tracker) MarkJobCancelled(jobID, errorMessage string, expectedStartedAt *time.Time) (bool, error) {
	query := `
		UPDATE jobs
		SET status = 'cancelled',
			completed_at = ?,
			error_message = ?
		WHERE id = ? AND status IN ('pending', 'processing')
	`
	args := []any{time.Now(), errorMessage, jobID}
	if expectedStartedAt != nil {
		query += sqlAndStartedAt
		args = append(args, *expectedStartedAt)
	}
	matched, err := t.execJobTransition(query, args...)
	if err != nil {
		return false, fmt.Errorf("failed to cancel job: %w", err)
	}
	return matched, nil
}

// RefreshJobSource stores a new source checksum on an existing job whose source
// file changed. With requeue set the job additionally becomes pending again as
// if it had just been discovered. existing guards against concurrent changes:
// nothing is updated when the job moved on since it was read.
func (t *Tracker) RefreshJobSource(existing *models.Job, checksum, outputPath string, requeue bool) (bool, error) {
	query := `UPDATE jobs SET source_checksum = ?`
	args := []any{checksum}
	if requeue {
		query += `, status = 'pending', output_path = ?, worker_id = '', started_at = NULL,
			completed_at = NULL, error_message = '', retry_count = 0,
			output_size = NULL, output_checksum = ''`
		args = append(args, outputPath)
	}
	query += ` WHERE id = ? AND status = ? AND COALESCE(source_checksum, '') = ?`
	args = append(args, existing.ID, existing.Status, existing.SourceChecksum)

	matched, err := t.execJobTransition(query, args...)
	if err != nil {
		return false, fmt.Errorf("failed to refresh job source: %w", err)
	}
	if matched && requeue {
		if delErr := t.DeleteJobProgress(existing.ID); delErr != nil {
			slog.Warn("Failed to clear progress for requeued job", "job_id", existing.ID, "error", delErr)
		}
	}
	return matched, nil
}

// SetJobOutputPath updates where a job's converted output is stored.
func (t *Tracker) SetJobOutputPath(jobID, outputPath string) error {
	_, err := t.db.Exec(`UPDATE jobs SET output_path = ? WHERE id = ?`, outputPath, jobID)
	if err != nil {
		return fmt.Errorf("failed to update job output path: %w", err)
	}
	return nil
}

// UpdateJobSourceMetadata stores the source video metadata a worker extracted
// with ffprobe. Only the metadata columns are touched.
func (t *Tracker) UpdateJobSourceMetadata(job *models.Job) error {
	_, err := t.db.Exec(`
		UPDATE jobs SET
			source_duration = ?, source_width = ?, source_height = ?,
			source_video_codec = ?, source_audio_codec = ?,
			source_bitrate = ?, source_file_size = ?
		WHERE id = ?
	`, job.SourceDuration, job.SourceWidth, job.SourceHeight,
		job.SourceVideoCodec, job.SourceAudioCodec,
		job.SourceBitrate, job.SourceFileSize, job.ID)
	if err != nil {
		return fmt.Errorf("failed to update job metadata: %w", err)
	}
	return nil
}

// RecordKnownOutput remembers the checksum of a converted file. Unlike the jobs
// table this record survives pruning, so the scanner can keep recognising files
// the system produced itself (and not convert them again).
func (t *Tracker) RecordKnownOutput(checksum, path string) error {
	if checksum == "" {
		return nil
	}
	_, err := t.db.Exec(`
		INSERT INTO known_outputs (checksum, path, created_at) VALUES (?, ?, ?)
		ON CONFLICT(checksum) DO UPDATE SET path = excluded.path
	`, checksum, path, time.Now())
	if err != nil {
		return fmt.Errorf("failed to record known output: %w", err)
	}
	return nil
}

// HasKnownOutputChecksum reports whether a file with this checksum was produced
// by a completed conversion.
func (t *Tracker) HasKnownOutputChecksum(checksum string) (bool, error) {
	if checksum == "" {
		return false, nil
	}
	var count int
	err := t.db.QueryRow(`SELECT COUNT(*) FROM known_outputs WHERE checksum = ?`, checksum).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("failed to check known outputs: %w", err)
	}
	return count > 0, nil
}

// Close closes the database connection
func (t *Tracker) Close() error {
	// Best-effort ANALYZE so the query planner has fresh stats after big scans.
	_, _ = t.db.Exec(`PRAGMA optimize`)
	err := t.db.Close()
	if err != nil {
		return fmt.Errorf("failed to close database: %w", err)
	}
	return nil
}

// Ping checks database connectivity (used by readiness probes).
func (t *Tracker) Ping() error {
	return t.db.Ping()
}

// AuditEntry is one row of the audit log.
type AuditEntry struct {
	ID     int64     `json:"id"`
	TS     time.Time `json:"ts"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Detail string    `json:"detail,omitempty"`
}

// RecordAudit appends an audit log entry (actor/action changes to config,
// queue, workers, jobs).
func (t *Tracker) RecordAudit(actor, action, detail string) error {
	_, err := t.db.Exec(`INSERT INTO audit_log (ts, actor, action, detail) VALUES (?, ?, ?, ?)`,
		time.Now(), actor, action, detail)
	if err != nil {
		return fmt.Errorf("failed to record audit entry: %w", err)
	}
	return nil
}

// GetAuditLog returns the most recent audit entries, newest first.
func (t *Tracker) GetAuditLog(limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := t.db.Query(`
		SELECT id, ts, actor, action, COALESCE(detail, '')
		FROM audit_log ORDER BY id DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to query audit log: %w", err)
	}
	defer func() { _ = rows.Close() }()

	entries := make([]AuditEntry, 0, limit)
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.TS, &e.Actor, &e.Action, &e.Detail); err != nil {
			return nil, fmt.Errorf("failed to scan audit entry: %w", err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

// UpdateJobProgress updates the progress of a job
func (t *Tracker) UpdateJobProgress(progress *models.JobProgress) error {
	_, err := t.db.Exec(`
		INSERT INTO job_progress (job_id, worker_id, progress, fps, stage, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET
			worker_id = excluded.worker_id,
			progress = excluded.progress,
			fps = excluded.fps,
			stage = excluded.stage,
			updated_at = excluded.updated_at
	`, progress.JobID, progress.WorkerID, progress.Progress, progress.FPS,
		progress.Stage, progress.UpdatedAt)
	if err != nil {
		return fmt.Errorf("failed to upsert job progress: %w", err)
	}
	return nil
}

// GetJobProgress retrieves the progress of a job
func (t *Tracker) GetJobProgress(jobID string) (*models.JobProgress, error) {
	var progress models.JobProgress
	err := t.db.QueryRow(`
		SELECT job_id, worker_id, progress, fps, stage, updated_at
		FROM job_progress
		WHERE job_id = ?
	`, jobID).Scan(&progress.JobID, &progress.WorkerID, &progress.Progress,
		&progress.FPS, &progress.Stage, &progress.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("failed to get job progress: %w", err)
	}
	return &progress, nil
}

// DeleteJobProgress deletes the progress record for a job
func (t *Tracker) DeleteJobProgress(jobID string) error {
	_, err := t.db.Exec(`DELETE FROM job_progress WHERE job_id = ?`, jobID)
	if err != nil {
		return fmt.Errorf("failed to delete job progress: %w", err)
	}
	return nil
}

// GetWorkerConfig retrieves the configuration for a specific worker
func (t *Tracker) GetWorkerConfig(workerID string) (*models.WorkerSettings, error) {
	var config models.WorkerSettings
	err := t.db.QueryRow(`
		SELECT worker_id, concurrency, heartbeat_interval, job_check_interval,
			job_timeout, max_api_requests_per_min, download_timeout, upload_timeout,
			max_cache_size, cache_cleanup_age, bandwidth_limit, enable_resume_download,
			use_vulkan, ffmpeg_timeout, log_level, log_format
		FROM worker_configs WHERE worker_id = ?
	`, workerID).Scan(
		&config.WorkerID, &config.Concurrency, &config.HeartbeatInterval,
		&config.JobCheckInterval, &config.JobTimeout, &config.MaxAPIRequestsPerMin,
		&config.DownloadTimeout, &config.UploadTimeout, &config.MaxCacheSize,
		&config.CacheCleanupAge, &config.BandwidthLimit, &config.EnableResumeDownload,
		&config.UseVulkan, &config.FFmpegTimeout, &config.LogLevel, &config.LogFormat,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get worker config: %w", err)
	}
	return &config, nil
}

// SaveWorkerConfig saves or updates the configuration for a specific worker
func (t *Tracker) SaveWorkerConfig(config *models.WorkerSettings) error {
	_, err := t.db.Exec(`
		INSERT INTO worker_configs (
			worker_id, concurrency, heartbeat_interval, job_check_interval,
			job_timeout, max_api_requests_per_min, download_timeout, upload_timeout,
			max_cache_size, cache_cleanup_age, bandwidth_limit, enable_resume_download,
			use_vulkan, ffmpeg_timeout, log_level, log_format, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, datetime('now'))
		ON CONFLICT(worker_id) DO UPDATE SET
			concurrency = excluded.concurrency,
			heartbeat_interval = excluded.heartbeat_interval,
			job_check_interval = excluded.job_check_interval,
			job_timeout = excluded.job_timeout,
			max_api_requests_per_min = excluded.max_api_requests_per_min,
			download_timeout = excluded.download_timeout,
			upload_timeout = excluded.upload_timeout,
			max_cache_size = excluded.max_cache_size,
			cache_cleanup_age = excluded.cache_cleanup_age,
			bandwidth_limit = excluded.bandwidth_limit,
			enable_resume_download = excluded.enable_resume_download,
			use_vulkan = excluded.use_vulkan,
			ffmpeg_timeout = excluded.ffmpeg_timeout,
			log_level = excluded.log_level,
			log_format = excluded.log_format,
			updated_at = datetime('now')
	`, config.WorkerID, config.Concurrency, config.HeartbeatInterval,
		config.JobCheckInterval, config.JobTimeout, config.MaxAPIRequestsPerMin,
		config.DownloadTimeout, config.UploadTimeout, config.MaxCacheSize,
		config.CacheCleanupAge, config.BandwidthLimit, config.EnableResumeDownload,
		config.UseVulkan, config.FFmpegTimeout, config.LogLevel, config.LogFormat)
	if err != nil {
		return fmt.Errorf("failed to save worker config: %w", err)
	}
	return nil
}

// DeleteWorkerConfig removes the configuration for a specific worker
func (t *Tracker) DeleteWorkerConfig(workerID string) error {
	_, err := t.db.Exec(`DELETE FROM worker_configs WHERE worker_id = ?`, workerID)
	if err != nil {
		return fmt.Errorf("failed to delete worker config: %w", err)
	}
	return nil
}

// HasWorkerConfig checks if a worker has a custom configuration
func (t *Tracker) HasWorkerConfig(workerID string) (bool, error) {
	var count int
	err := t.db.QueryRow(`SELECT COUNT(*) FROM worker_configs WHERE worker_id = ?`, workerID).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("failed to check worker config: %w", err)
	}
	return count > 0, nil
}

// initSchema initializes the database schema
func (t *Tracker) initSchema() error {
	schema := `
	CREATE TABLE IF NOT EXISTS jobs (
		id TEXT PRIMARY KEY,
		source_path TEXT NOT NULL,
		output_path TEXT NOT NULL,
		status TEXT NOT NULL,
		priority INTEGER DEFAULT 5,
		worker_id TEXT,
		started_at TIMESTAMP,
		completed_at TIMESTAMP,
		error_message TEXT,
		retry_count INTEGER DEFAULT 0,
		max_retries INTEGER DEFAULT 3,
		source_duration REAL,
		output_size INTEGER,
		created_at TIMESTAMP NOT NULL,
		source_checksum TEXT,
		output_checksum TEXT,
		log_tail TEXT
	);

	CREATE TABLE IF NOT EXISTS workers (
		id TEXT PRIMARY KEY,
		hostname TEXT NOT NULL,
		last_heartbeat TIMESTAMP,
		vulkan_available BOOLEAN,
		active_jobs INTEGER DEFAULT 0,
		gpu_name TEXT,
		cpu_usage REAL,
		memory_usage REAL,
		status TEXT DEFAULT 'online'
	);

	CREATE TABLE IF NOT EXISTS job_progress (
		job_id TEXT PRIMARY KEY,
		worker_id TEXT NOT NULL,
		progress REAL DEFAULT 0,
		fps REAL DEFAULT 0,
		stage TEXT DEFAULT 'pending',
		updated_at TIMESTAMP NOT NULL,
		FOREIGN KEY (job_id) REFERENCES jobs(id) ON DELETE CASCADE
	);

	CREATE TABLE IF NOT EXISTS worker_configs (
		worker_id TEXT PRIMARY KEY,
		concurrency INTEGER DEFAULT 3,
		heartbeat_interval INTEGER DEFAULT 30,
		job_check_interval INTEGER DEFAULT 5,
		job_timeout INTEGER DEFAULT 7200,
		max_api_requests_per_min INTEGER DEFAULT 60,
		download_timeout INTEGER DEFAULT 1800,
		upload_timeout INTEGER DEFAULT 1800,
		max_cache_size INTEGER DEFAULT 10737418240,
		cache_cleanup_age INTEGER DEFAULT 86400,
		bandwidth_limit INTEGER DEFAULT 0,
		enable_resume_download BOOLEAN DEFAULT 1,
		use_vulkan BOOLEAN DEFAULT 1,
		ffmpeg_timeout INTEGER DEFAULT 7200,
		log_level TEXT DEFAULT 'info',
		log_format TEXT DEFAULT 'json',
		updated_at TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS known_outputs (
		checksum TEXT PRIMARY KEY,
		path TEXT NOT NULL,
		created_at TIMESTAMP NOT NULL
	);

	CREATE TABLE IF NOT EXISTS files (
		path TEXT PRIMARY KEY,
		size INTEGER NOT NULL,
		mtime_ns INTEGER NOT NULL,
		hash TEXT,
		algo TEXT,
		first_seen TIMESTAMP NOT NULL,
		last_seen TIMESTAMP NOT NULL
	);

	CREATE TABLE IF NOT EXISTS audit_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TIMESTAMP NOT NULL,
		actor TEXT NOT NULL,
		action TEXT NOT NULL,
		detail TEXT
	);

	CREATE TABLE IF NOT EXISTS webhook_deliveries (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TIMESTAMP NOT NULL,
		event TEXT NOT NULL,
		job_id TEXT,
		url TEXT NOT NULL,
		attempts INTEGER NOT NULL,
		status_code INTEGER,
		error TEXT
	);

	CREATE INDEX IF NOT EXISTS idx_jobs_status ON jobs(status);
	CREATE INDEX IF NOT EXISTS idx_audit_log_ts ON audit_log(ts);
	CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_ts ON webhook_deliveries(ts);
	CREATE INDEX IF NOT EXISTS idx_jobs_worker_id ON jobs(worker_id);
	-- Covers "WHERE status=? ORDER BY created_at DESC" list queries.
	CREATE INDEX IF NOT EXISTS idx_jobs_status_created ON jobs(status, created_at DESC);
	`

	_, err := t.db.Exec(schema)
	if err != nil {
		return fmt.Errorf("failed to execute schema: %w", err)
	}

	// Drop indexes no query uses anymore (they only tax write throughput).
	for _, idx := range []string{"idx_jobs_source_path", "idx_files_hash", "idx_job_progress_worker"} {
		if _, err := t.db.Exec("DROP INDEX IF EXISTS " + idx); err != nil {
			slog.Warn("Failed to drop unused index", "index", idx, "error", err)
		}
	}

	// Add checksum columns if they don't exist (migration)
	err = t.migrateChecksumColumns()
	if err != nil {
		return fmt.Errorf("failed to migrate checksum columns: %w", err)
	}

	// Add worker status column if it doesn't exist (migration)
	err = t.migrateWorkerStatusColumn()
	if err != nil {
		return fmt.Errorf("failed to migrate worker status column: %w", err)
	}

	// Add priority column if it doesn't exist (migration)
	err = t.migratePriorityColumn()
	if err != nil {
		return fmt.Errorf("failed to migrate priority column: %w", err)
	}

	// Indexes on migrated columns can only be created once the migrations ran:
	// on a database from an older version the columns do not exist before.
	_, err = t.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_jobs_source_checksum ON jobs(source_checksum);
		CREATE INDEX IF NOT EXISTS idx_jobs_priority ON jobs(priority);
		-- Composite covering the worker claim hot path (WHERE status='pending'
		-- ORDER BY priority DESC, created_at ASC) so polls don't sort all pending rows.
		CREATE INDEX IF NOT EXISTS idx_jobs_pending_queue ON jobs(status, priority DESC, created_at ASC);
	`)
	if err != nil {
		return fmt.Errorf("failed to create indexes on migrated columns: %w", err)
	}

	// Add video metadata columns if they don't exist (migration)
	err = t.migrateVideoMetadataColumns()
	if err != nil {
		return fmt.Errorf("failed to migrate video metadata columns: %w", err)
	}

	// Add log_tail column if it doesn't exist (migration)
	err = t.migrateLogTailColumn()
	if err != nil {
		return fmt.Errorf("failed to migrate log_tail column: %w", err)
	}

	return nil
}

// migrateLogTailColumn adds the log_tail column to jobs if it doesn't exist.
func (t *Tracker) migrateLogTailColumn() error {
	var columnExists int
	err := t.db.QueryRow(`
		SELECT COUNT(*) FROM pragma_table_info('jobs') WHERE name='log_tail'
	`).Scan(&columnExists)
	if err != nil {
		return fmt.Errorf("failed to check for log_tail column: %w", err)
	}
	if columnExists == 0 {
		slog.Info("Adding log_tail column to jobs table")
		_, err := t.db.Exec(`ALTER TABLE jobs ADD COLUMN log_tail TEXT`)
		if err != nil {
			return fmt.Errorf("failed to add log_tail column: %w", err)
		}
	}
	return nil
}

// migrateChecksumColumns adds checksum columns if they don't exist
func (t *Tracker) migrateChecksumColumns() error {
	// Check if source_checksum column exists
	var columnExists int
	err := t.db.QueryRow(`
		SELECT COUNT(*) FROM pragma_table_info('jobs') WHERE name='source_checksum'
	`).Scan(&columnExists)
	if err != nil {
		return fmt.Errorf("failed to check for source_checksum column: %w", err)
	}

	if columnExists == 0 {
		slog.Info("Adding source_checksum column to jobs table")
		_, err := t.db.Exec(`ALTER TABLE jobs ADD COLUMN source_checksum TEXT`)
		if err != nil {
			return fmt.Errorf("failed to add source_checksum column: %w", err)
		}
	}

	// Check if output_checksum column exists
	err = t.db.QueryRow(`
		SELECT COUNT(*) FROM pragma_table_info('jobs') WHERE name='output_checksum'
	`).Scan(&columnExists)
	if err != nil {
		return fmt.Errorf("failed to check for output_checksum column: %w", err)
	}

	if columnExists == 0 {
		slog.Info("Adding output_checksum column to jobs table")
		_, err := t.db.Exec(`ALTER TABLE jobs ADD COLUMN output_checksum TEXT`)
		if err != nil {
			return fmt.Errorf("failed to add output_checksum column: %w", err)
		}
	}

	return nil
}

// migrateWorkerStatusColumn adds status column to workers table if it doesn't exist
func (t *Tracker) migrateWorkerStatusColumn() error {
	// Check if status column exists in workers table
	var columnExists int
	err := t.db.QueryRow(`
		SELECT COUNT(*) FROM pragma_table_info('workers') WHERE name='status'
	`).Scan(&columnExists)
	if err != nil {
		return fmt.Errorf("failed to check for status column: %w", err)
	}

	if columnExists == 0 {
		slog.Info("Adding status column to workers table")
		_, err := t.db.Exec(`ALTER TABLE workers ADD COLUMN status TEXT DEFAULT 'online'`)
		if err != nil {
			return fmt.Errorf("failed to add status column: %w", err)
		}
	}

	return nil
}

// migratePriorityColumn adds priority column to jobs table if it doesn't exist
func (t *Tracker) migratePriorityColumn() error {
	// Check if priority column exists in jobs table
	var columnExists int
	err := t.db.QueryRow(`
		SELECT COUNT(*) FROM pragma_table_info('jobs') WHERE name='priority'
	`).Scan(&columnExists)
	if err != nil {
		return fmt.Errorf("failed to check for priority column: %w", err)
	}

	if columnExists == 0 {
		slog.Info("Adding priority column to jobs table")
		_, err := t.db.Exec(`ALTER TABLE jobs ADD COLUMN priority INTEGER DEFAULT 5`)
		if err != nil {
			return fmt.Errorf("failed to add priority column: %w", err)
		}

		// Create index on priority for efficient sorting
		slog.Info("Creating index on priority column")
		_, err = t.db.Exec(`CREATE INDEX IF NOT EXISTS idx_jobs_priority ON jobs(priority)`)
		if err != nil {
			return fmt.Errorf("failed to create priority index: %w", err)
		}
	}

	return nil
}

// migrateVideoMetadataColumns adds video metadata columns to jobs table if they don't exist
func (t *Tracker) migrateVideoMetadataColumns() error {
	// List of columns to add with their types
	columns := []struct {
		name     string
		dataType string
	}{
		{"source_width", sqlTypeInteger},
		{"source_height", sqlTypeInteger},
		{"source_video_codec", "TEXT"},
		{"source_audio_codec", "TEXT"},
		{"source_bitrate", sqlTypeInteger},
		{"source_file_size", sqlTypeInteger},
	}

	validName := regexp.MustCompile(`^[a-zA-Z0-9_]+$`)
	validType := regexp.MustCompile(`^[a-zA-Z]+$`)

	placeholders := make([]string, 0, len(columns))
	args := make([]any, 0, len(columns))
	for _, col := range columns {
		// Strict validation of column name and data type to prevent SQL injection
		if !validName.MatchString(col.name) {
			return fmt.Errorf("invalid column name: %s", col.name)
		}
		if !validType.MatchString(col.dataType) {
			return fmt.Errorf("invalid column data type: %s", col.dataType)
		}
		placeholders = append(placeholders, "?")
		args = append(args, col.name)
	}

	// #nosec G201 - placeholders are literal "?" markers; column names are bound as query args
	query := fmt.Sprintf(`SELECT name FROM pragma_table_info('jobs') WHERE name IN (%s)`, strings.Join(placeholders, ","))
	rows, err := t.db.Query(query, args...)
	if err != nil {
		return fmt.Errorf("failed to query existing columns: %w", err)
	}
	defer func() { _ = rows.Close() }()

	existingCols := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return fmt.Errorf("failed to scan column name: %w", err)
		}
		existingCols[name] = true
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("error iterating over existing columns: %w", err)
	}

	for _, col := range columns {
		if !existingCols[col.name] {
			slog.Info("Adding column to jobs table", "column", col.name)
			query := fmt.Sprintf(`ALTER TABLE jobs ADD COLUMN %q %s`, col.name, col.dataType)
			_, err := t.db.Exec(query)
			if err != nil {
				return fmt.Errorf("failed to add %s column: %w", col.name, err)
			}
		}
	}

	return nil
}

// scanJobsFromRows is a helper function that scans job rows from a SQL query result.
// This reduces code duplication between GetStaleProcessingJobs, GetJobsForWorker, etc.
func (t *Tracker) scanJobsFromRows(rows *sql.Rows) ([]*models.Job, error) {
	defer func() {
		err := rows.Close()
		if err != nil {
			slog.Warn("Failed to close rows", "error", err)
		}
	}()

	var jobs []*models.Job
	for rows.Next() {
		var job models.Job
		var startedAt, completedAt sql.NullTime
		err := rows.Scan(
			&job.ID, &job.SourcePath, &job.OutputPath, &job.Status, &job.Priority, &job.CreatedAt,
			&job.WorkerID, &job.RetryCount, &job.MaxRetries,
			&startedAt, &completedAt, &job.ErrorMessage,
			&job.SourceDuration, &job.OutputSize,
			&job.SourceChecksum, &job.OutputChecksum,
		)
		if err != nil {
			slog.Warn("Failed to scan job row", "error", err)
			continue
		}

		if startedAt.Valid {
			job.StartedAt = &startedAt.Time
		}
		if completedAt.Valid {
			job.CompletedAt = &completedAt.Time
		}

		jobs = append(jobs, &job)
	}

	err := rows.Err()
	if err != nil {
		return nil, fmt.Errorf("error iterating job rows: %w", err)
	}

	return jobs, nil
}
