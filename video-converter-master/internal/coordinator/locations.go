package coordinator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/darkace1998/video-converter-common/constants"
	"github.com/darkace1998/video-converter-common/models"
	"github.com/darkace1998/video-converter-common/utils"
	"github.com/darkace1998/video-converter-master/internal/db"
	"github.com/darkace1998/video-converter-master/internal/metrics"
	"github.com/darkace1998/video-converter-master/internal/scanner"
	"github.com/darkace1998/video-converter-master/internal/server"
	"github.com/fsnotify/fsnotify"
)

// LocationManager runs one scan pool (and optional fsnotify watcher) per
// configured scan location. Locations can be added, updated and removed at
// runtime (e.g. from the Web UI / /api/scan-locations).
type LocationManager struct {
	mu       sync.Mutex
	db       *db.Tracker
	srv      *server.Server
	rootCtx  context.Context
	runtimes map[string]*locationRuntime
	wg       sync.WaitGroup
}

// locationRuntime is the running state of a single scan location.
type locationRuntime struct {
	loc     models.ScanLocation
	scanner *scanner.Scanner
	watcher *scanner.Watcher
	cancel  context.CancelFunc
	// ctx is the location's lifecycle context; it is canceled on removal or
	// shutdown so an in-flight scan aborts promptly.
	ctx      context.Context //nolint:containedctx // per-location lifecycle context
	running  atomic.Bool
	scanning atomic.Bool
	// rescan requests one more pass after the running one (see requestScan).
	rescan atomic.Bool
}

// NewLocationManager creates a LocationManager. srv may be nil in tests.
func NewLocationManager(tracker *db.Tracker, srv *server.Server, rootCtx context.Context) *LocationManager {
	return &LocationManager{
		db:       tracker,
		srv:      srv,
		rootCtx:  rootCtx,
		runtimes: make(map[string]*locationRuntime),
	}
}

// StartAll normalizes the config and starts every configured location.
func (m *LocationManager) StartAll(cfg *models.MasterConfig) {
	cfg.NormalizeScanLocations()
	if cfg.Server.APIKey == "" {
		slog.Warn("No API key configured: the scan-locations and server-settings endpoints accept requests without authentication; anyone who can reach the master can add or remove scan locations",
			"hint", "set server.api_key in the config file to require authentication")
	}
	for _, loc := range cfg.Scanner.Locations {
		if err := m.Add(loc); err != nil {
			slog.Error("Failed to start scan location", "id", loc.ID, "error", err)
		}
	}
}

// Add starts a new scan location. It performs an initial scan in the
// background, then periodic scans and/or watching per the location settings.
func (m *LocationManager) Add(loc models.ScanLocation) error {
	if loc.RootPath == "" {
		return fmt.Errorf("root_path is required")
	}
	if loc.ID == "" {
		return fmt.Errorf("id is required")
	}

	m.mu.Lock()
	if _, exists := m.runtimes[loc.ID]; exists {
		m.mu.Unlock()
		return fmt.Errorf("scan location %q already exists", loc.ID)
	}

	rt := &locationRuntime{loc: loc}
	rt.scanner = scanner.New(loc.RootPath, loc.VideoExtensions, loc.OutputBase)
	rt.scanner.SetOptions(scanner.ScanOptions{
		MaxDepth:           loc.RecursiveDepth,
		MinFileSize:        loc.MinFileSize,
		MaxFileSize:        loc.MaxFileSize,
		SkipHiddenFiles:    loc.SkipHiddenFiles,
		SkipHiddenDirs:     loc.SkipHiddenDirs,
		ReplaceSource:      loc.ReplaceSource,
		DetectDuplicates:   loc.DetectDuplicates,
		HashAlgo:           loc.HashAlgo,
		HashMode:           loc.HashMode,
		Priority:           loc.EffectivePriority(),
		FileStore:          m.db, // *db.Tracker implements scanner.FileStore
		DuplicateChecker:   m.db.HasJobWithSourceChecksum,
		KnownOutputChecker: m.db.HasKnownOutputChecksum,
	})

	ctx, cancel := context.WithCancel(m.rootCtx)
	rt.ctx = ctx
	rt.cancel = cancel
	m.runtimes[loc.ID] = rt
	m.mu.Unlock()

	if m.srv != nil {
		m.srv.AddAllowedDirs(loc.RootPath, loc.OutputBase)
	}

	m.wg.Add(1)
	go m.run(rt, ctx)
	return nil
}

// Update replaces a location's settings by restarting its runtime.
func (m *LocationManager) Update(loc models.ScanLocation) error {
	if err := m.Remove(loc.ID); err != nil {
		return err
	}
	return m.Add(loc)
}

// Remove stops and removes a scan location.
func (m *LocationManager) Remove(id string) error {
	m.mu.Lock()
	rt, exists := m.runtimes[id]
	if exists {
		delete(m.runtimes, id)
	}
	m.mu.Unlock()
	if !exists {
		return fmt.Errorf("scan location %q not found", id)
	}
	rt.cancel()
	return nil
}

// List returns all locations with their running state.
func (m *LocationManager) List() []models.LocationStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]models.LocationStatus, 0, len(m.runtimes))
	for _, rt := range m.runtimes {
		out = append(out, models.LocationStatus{ScanLocation: rt.loc, Running: rt.running.Load()})
	}
	// Map iteration order is random; keep the list (and the config file written
	// from it) stable.
	slices.SortFunc(out, func(a, b models.LocationStatus) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// ScanNow triggers an immediate scan of one location in the background.
func (m *LocationManager) ScanNow(id string) error {
	m.mu.Lock()
	rt, exists := m.runtimes[id]
	m.mu.Unlock()
	if !exists {
		return fmt.Errorf("scan location %q not found", id)
	}
	m.wg.Go(func() {
		m.scanOnce(rt)
	})
	return nil
}

// Shutdown stops all location runtimes.
func (m *LocationManager) Shutdown() {
	m.mu.Lock()
	for _, rt := range m.runtimes {
		rt.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// run performs the initial scan, then the periodic scan loop and (optionally)
// the filesystem watcher for one location.
func (m *LocationManager) run(rt *locationRuntime, ctx context.Context) {
	defer m.wg.Done()
	rt.running.Store(true)
	defer rt.running.Store(false)

	// Watch before the initial scan: files that appear while it runs (possibly
	// for hours on a large library) would otherwise be missed.
	if rt.loc.EnableWatch {
		watcher, err := scanner.NewWatcher(rt.scanner)
		if err != nil {
			slog.Error("Failed to initialize file system watcher", "location", rt.loc.ID, "error", err)
		} else if err := watcher.Start(); err != nil {
			slog.Error("Failed to start file system watcher", "location", rt.loc.ID, "error", err)
			_ = watcher.Close()
		} else {
			rt.watcher = watcher
			m.wg.Add(1)
			go m.listenWatcherEvents(rt, watcher, ctx)
		}
	}

	m.scanOnce(rt)

	if rt.loc.ScanInterval > 0 {
		m.wg.Add(1)
		go m.periodicScan(rt, ctx)
	}

	<-ctx.Done()
	slog.Info("Scan location stopping", "location", rt.loc.ID)
}

// requestScan makes sure a complete scan pass starts after this call, even when
// a scan is currently running.
func (m *LocationManager) requestScan(rt *locationRuntime) {
	rt.rescan.Store(true)
	m.wg.Go(func() {
		for rt.ctx.Err() == nil && !rt.scanning.Load() && rt.rescan.Swap(false) {
			m.scanOnce(rt)
		}
	})
}

// scanOnce runs one parallel scan pass of the location and inserts new jobs.
// Passes never overlap: while a scan is already running for the location, the
// call returns immediately instead of queueing another full scan. The scan
// aborts promptly when the location's context is canceled (location removal
// or shutdown), and an aborted pass inserts nothing.
func (m *LocationManager) scanOnce(rt *locationRuntime) {
	if !rt.scanning.CompareAndSwap(false, true) {
		slog.Debug("Scan already in progress, skipping", "location", rt.loc.ID)
		return
	}
	defer func() {
		rt.scanning.Store(false)
		if rt.rescan.Load() {
			m.requestScan(rt)
		}
	}()

	jobs, stats, err := rt.scanner.ScanDirectoryParallelCtx(rt.ctx, rt.loc.Engines)
	if err != nil {
		if errors.Is(err, scanner.ErrScanAborted) {
			slog.Info("Scan aborted before completion", "location", rt.loc.ID)
			return
		}
		slog.Error("Scan failed", "location", rt.loc.ID, "error", err)
		return
	}
	newJobs := m.insertJobs(rt.loc.ID, jobs)
	metrics.New().RecordScan(rt.loc.ID, stats.Duration.Seconds(), stats.Hashed, stats.SkippedUnchanged, stats.SkippedOutput, stats.Duplicates, stats.Files)
	slog.Info("Scan complete",
		"location", rt.loc.ID,
		"engines", rt.loc.Engines,
		"hash_algo", rt.loc.HashAlgo,
		"dirs", stats.Dirs,
		"videos", stats.Videos,
		"hashed", stats.Hashed,
		"skipped_unchanged", stats.SkippedUnchanged,
		"new_jobs", newJobs,
		"duration", stats.Duration,
	)
}

// periodicScan rescans the location on its configured interval.
func (m *LocationManager) periodicScan(rt *locationRuntime, ctx context.Context) {
	defer m.wg.Done()
	ticker := time.NewTicker(rt.loc.ScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.scanOnce(rt)
		}
	}
}

// insertJobs stores scanned jobs and returns how many were new.
func (m *LocationManager) insertJobs(locationID string, jobs []*models.Job) int {
	newJobs := 0
	for _, job := range jobs {
		err := m.db.CreateJob(job)
		if err != nil {
			if errors.Is(err, db.ErrJobAlreadyExists) {
				m.refreshExistingJob(locationID, job)
				continue
			}
			slog.Error("Failed to create job", "location", locationID, "job_id", job.ID, "error", err)
			continue
		}
		newJobs++
	}
	if m.srv != nil {
		m.srv.RefreshQueueDepth()
	}
	if newJobs > 0 {
		slog.Info("Inserted new jobs from scan", "location", locationID, "count", newJobs)
	}
	return newJobs
}

// refreshExistingJob updates the stored job of a source whose content changed
// since it was queued, for example a file that was discovered while it was still
// being copied. Without this the worker's download never matches the outdated
// checksum and the job fails for good. Jobs that already ran against the old
// content are queued again.
func (m *LocationManager) refreshExistingJob(locationID string, job *models.Job) {
	if job.SourceChecksum == "" {
		return
	}
	existing, err := m.db.GetJobByID(job.ID)
	if err != nil {
		slog.Warn("Failed to load existing job", "location", locationID, "job_id", job.ID, "error", err)
		return
	}
	if existing.SourceChecksum == job.SourceChecksum {
		return
	}

	// Digests of different length come from different hash algorithms and say
	// nothing about the content.
	changed := existing.SourceChecksum != "" && len(existing.SourceChecksum) == len(job.SourceChecksum)
	completed := existing.Status == constants.JobStatusCompleted

	// A completed replace-source job leaves its own output at the source path.
	if completed && job.OutputPath == job.SourcePath {
		checksum, hashErr := utils.CalculateFileHash(job.SourcePath, utils.HashAlgoSHA256)
		if hashErr != nil || existing.OutputChecksum == "" {
			return
		}
		if checksum == existing.OutputChecksum {
			if err := m.db.RecordKnownOutput(job.SourceChecksum, job.SourcePath); err != nil {
				slog.Warn("Failed to record known output", "job_id", job.ID, "error", err)
			}
			return
		}
	}

	requeue := changed && (completed || existing.Status == constants.JobStatusFailed)
	updated, err := m.db.RefreshJobSource(existing, job.SourceChecksum, job.OutputPath, requeue)
	if err != nil {
		slog.Error("Failed to refresh job of changed source", "location", locationID, "job_id", job.ID, "error", err)
		return
	}
	if updated && requeue {
		slog.Info("Source changed, job queued again", "location", locationID, "job_id", job.ID, "previous_status", existing.Status)
	}
}

// listenWatcherEvents processes jobs emitted by a location's fsnotify watcher.
func (m *LocationManager) listenWatcherEvents(rt *locationRuntime, w *scanner.Watcher, ctx context.Context) {
	defer m.wg.Done()
	defer func() { _ = w.Close() }()

	for {
		select {
		case <-ctx.Done():
			return
		case job, ok := <-w.Jobs:
			if !ok {
				return
			}
			err := m.db.CreateJob(job)
			if err != nil {
				if errors.Is(err, db.ErrJobAlreadyExists) {
					m.refreshExistingJob(rt.loc.ID, job)
				} else {
					slog.Error("Failed to insert job from watcher", "location", rt.loc.ID, "job_id", job.ID, "error", err)
				}
			} else {
				slog.Info("Inserted job from watcher", "location", rt.loc.ID, "job_id", job.ID)
				if m.srv != nil {
					m.srv.RefreshQueueDepth()
				}
			}
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			slog.Error("Watcher reported error", "location", rt.loc.ID, "error", err)
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				// Events were dropped; only a full pass finds the missed files.
				m.requestScan(rt)
			}
		}
	}
}
