package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"remote-control-daemon/internal/config"
	"remote-control-daemon/internal/job"
)

// RemoteSubmitFunc is invoked by a RemotePoller when a new remote YAML job is ready to claim.
// fetchAndArchiveRemote receives the assigned jobID, downloads the remote YAML bytes, and
// atomically moves the remote inbox item into the remote archive folder.
type RemoteSubmitFunc func(originalName string, fetchAndArchiveRemote func(jobID string) ([]byte, error)) (claimed bool, err error)

// RemotePoller polls an external inbox (such as Google Drive) and submits claimed jobs.
type RemotePoller interface {
	Run(ctx context.Context, submit RemoteSubmitFunc) error
	Close() error
}

// RemoteStopNotifier is an optional interface implemented by RemotePollers that
// detect a remote emergency STOP folder and notify the daemon of its state.
type RemoteStopNotifier interface {
	SetStopHandler(fn func(active bool))
}

type inboxFileState struct {
	size        int64
	modTime     time.Time
	stableSince time.Time
}

// Daemon polls the inbox directory, claims YAML jobs atomically, and runs them concurrently.
type Daemon struct {
	cfg          *config.Config
	idGen        *job.IDGenerator
	runner       *job.Runner
	logger       *log.Logger
	sem          chan struct{}
	wg           sync.WaitGroup
	remotePoller RemotePoller

	jobsMu        sync.RWMutex
	jobsCtx       context.Context
	jobsCancel    context.CancelCauseFunc
	localStopped  bool
	remoteStopped bool
	stopActive    bool
	shuttingDown  bool
	updatePending bool

	// updateCheck reports whether a staged self-update is waiting to be applied.
	updateCheck func() bool
	activeJobs  atomic.Int64

	seenMu sync.Mutex
	seen   map[string]inboxFileState
}

// New creates a Daemon configured with cfg.
func New(cfg *config.Config, logger *log.Logger) *Daemon {
	if logger == nil {
		logger = log.Default()
	}
	idGen := job.NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
	runner := job.NewRunner(cfg, idGen, logger)

	var sem chan struct{}
	if cfg.MaxConcurrentJobs > 0 {
		sem = make(chan struct{}, cfg.MaxConcurrentJobs)
	}

	return &Daemon{
		cfg:    cfg,
		idGen:  idGen,
		runner: runner,
		logger: logger,
		sem:    sem,
		seen:   make(map[string]inboxFileState),
	}
}

// SetRemoteSync configures a RemoteSync backend on the daemon's runner.
func (d *Daemon) SetRemoteSync(rs job.RemoteSync) {
	d.runner.SetRemoteSync(rs)
}

// SetRemotePoller configures an optional external inbox poller (such as Google Drive).
func (d *Daemon) SetRemotePoller(rp RemotePoller) {
	d.remotePoller = rp
	if notifier, ok := rp.(RemoteStopNotifier); ok {
		notifier.SetStopHandler(d.SetRemoteEmergencyStop)
	}
}

// SetRemoteEmergencyStop updates the daemon's remote emergency STOP state.
func (d *Daemon) SetRemoteEmergencyStop(active bool) {
	d.updateEmergencyStop("remote", active)
}

// IsEmergencyStopped reports whether either the local or remote STOP folder is active.
func (d *Daemon) IsEmergencyStopped() bool {
	d.jobsMu.RLock()
	defer d.jobsMu.RUnlock()
	return d.stopActive
}

func (d *Daemon) updateEmergencyStop(source string, active bool) {
	d.jobsMu.Lock()
	defer d.jobsMu.Unlock()

	if source == "local" {
		d.localStopped = active
	} else if source == "remote" {
		d.remoteStopped = active
	}

	nowStopped := d.localStopped || d.remoteStopped
	if nowStopped == d.stopActive {
		return
	}

	d.stopActive = nowStopped
	if nowStopped {
		d.logger.Printf("EMERGENCY STOP activated (source=%s): halting all running jobs and blocking new jobs until STOP folder is removed", source)
		if d.jobsCancel != nil {
			d.jobsCancel(job.ErrEmergencyStop)
		}
		return
	}

	d.logger.Printf("EMERGENCY STOP cleared (source=%s): resuming job processing", source)
	if !d.shuttingDown {
		d.jobsCtx, d.jobsCancel = context.WithCancelCause(context.Background())
	}
}

// errUpdatePending means new jobs are paused while a staged self-update waits for idle.
var errUpdatePending = errors.New("self-update pending")

// ErrRestartRequested is returned by Run when a staged self-update is ready to apply:
// all running jobs have finished and remote uploads have drained, so the caller should
// swap the binary and restart the process.
var ErrRestartRequested = errors.New("daemon restart requested to apply staged update")

// SetUpdateCheck installs a function reporting whether a staged self-update is pending.
func (d *Daemon) SetUpdateCheck(fn func() bool) {
	d.updateCheck = fn
}

// currentJobsCtx returns the context for new jobs, or a reason why no new jobs may start.
func (d *Daemon) currentJobsCtx() (context.Context, error) {
	d.jobsMu.RLock()
	defer d.jobsMu.RUnlock()
	switch {
	case d.stopActive:
		return nil, job.ErrEmergencyStop
	case d.shuttingDown || d.jobsCtx == nil || d.jobsCtx.Err() != nil:
		return nil, context.Canceled
	case d.updatePending:
		return nil, errUpdatePending
	}
	return d.jobsCtx, nil
}

// updateReadyToApply re-checks the staged update and reports whether it can be applied
// now (an update is pending and no jobs are running). While pending, new jobs are paused.
func (d *Daemon) updateReadyToApply() bool {
	if d.updateCheck == nil {
		return false
	}
	staged := d.updateCheck()

	d.jobsMu.Lock()
	if staged && !d.updatePending {
		d.updatePending = true
		d.logger.Printf("staged self-update detected: pausing new jobs until %d active job(s) finish", d.activeJobs.Load())
	} else if !staged && d.updatePending {
		d.updatePending = false
		d.logger.Printf("staged self-update was removed: resuming job processing")
	}
	pending := d.updatePending
	d.jobsMu.Unlock()

	return pending && d.activeJobs.Load() == 0
}

func (d *Daemon) startJob(jobsCtx context.Context, id, orig, arch string) {
	d.wg.Add(1)
	d.activeJobs.Add(1)
	go func() {
		defer d.wg.Done()
		defer d.activeJobs.Add(-1)
		if d.sem != nil {
			defer func() { <-d.sem }()
		}
		d.runner.ExecuteClaimedFile(jobsCtx, id, orig, arch)
	}()
}

// Run ensures directories exist, recovers any orphaned jobs from processing/,
// and polls inbox/ (and any configured RemotePoller) until ctx is canceled.
func (d *Daemon) Run(ctx context.Context) error {
	if err := d.cfg.EnsureDirs(); err != nil {
		return err
	}
	if err := d.runner.RecoverOrphanedJobs(); err != nil {
		return err
	}

	jobsCtx, jobsCancel := context.WithCancelCause(context.Background())
	defer func() {
		d.jobsMu.Lock()
		cancel := d.jobsCancel
		d.jobsMu.Unlock()
		if cancel != nil {
			cancel(context.Canceled)
		}
	}()

	d.jobsMu.Lock()
	d.jobsCtx = jobsCtx
	d.jobsCancel = jobsCancel
	d.shuttingDown = false
	d.jobsMu.Unlock()

	d.logger.Printf("daemon started (inbox=%s, script_type=%s, poll=%s, settle=%s, rot=%s, flush=%s, max_concurrent=%d, gdrive=%v, force_run_as_user=%v)",
		d.cfg.InboxDir, d.cfg.ScriptType, d.cfg.PollInterval, d.cfg.InboxSettleDelay,
		d.cfg.LogRotationInterval, d.cfg.LogFlushInterval, d.cfg.MaxConcurrentJobs, d.cfg.GDriveEnabled, d.cfg.ForceRunAsUser)

	pollCtx, pollCancel := context.WithCancel(ctx)
	defer pollCancel()

	pollerDone := make(chan struct{})
	if d.remotePoller != nil {
		go func() {
			defer close(pollerDone)
			if err := d.remotePoller.Run(pollCtx, d.SubmitRemoteJob); err != nil && pollCtx.Err() == nil {
				d.logger.Printf("remote poller stopped with error: %v", err)
			}
		}()
	} else {
		close(pollerDone)
	}

	// Perform an immediate initial scan before waiting for the first tick.
	d.scanInbox(pollCtx)

	ticker := time.NewTicker(d.cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			d.jobsMu.Lock()
			d.shuttingDown = true
			d.jobsMu.Unlock()

			pollCancel()
			<-pollerDone
			d.logger.Printf("shutdown requested; waiting up to %s for active jobs...", d.cfg.ShutdownGracePeriod)
			d.waitForJobs(func() {
				d.jobsMu.Lock()
				cancel := d.jobsCancel
				d.jobsMu.Unlock()
				if cancel != nil {
					cancel(context.Canceled)
				}
			})
			if d.remotePoller != nil {
				if err := d.remotePoller.Close(); err != nil {
					d.logger.Printf("error closing remote poller: %v", err)
				}
			}
			d.logger.Printf("daemon stopped cleanly")
			return nil
		case <-ticker.C:
			// Check for a staged update before scanning so new jobs pause immediately.
			if d.updateReadyToApply() {
				d.logger.Printf("no active jobs; stopping pollers and draining uploads before applying staged update")
				pollCancel()
				<-pollerDone
				// A remote claim may have raced the pause; let any such job finish.
				d.wg.Wait()
				if d.remotePoller != nil {
					if err := d.remotePoller.Close(); err != nil {
						d.logger.Printf("error closing remote poller: %v", err)
					}
				}
				return ErrRestartRequested
			}
			d.scanInbox(pollCtx)
		}
	}
}

// SubmitRemoteJob acquires a concurrency slot, invokes fetchAndArchiveRemote with a fresh
// jobID, writes the YAML to local archive/, and starts asynchronous job execution.
func (d *Daemon) SubmitRemoteJob(originalName string, fetchAndArchiveRemote func(jobID string) ([]byte, error)) (bool, error) {
	if d.sem != nil {
		select {
		case d.sem <- struct{}{}:
		default:
			return false, nil
		}
	}

	jobsCtx, reason := d.currentJobsCtx()
	if reason != nil {
		if d.sem != nil {
			<-d.sem
		}
		if errors.Is(reason, errUpdatePending) {
			// Treat like backpressure: leave remote inbox items for after the restart.
			return false, nil
		}
		return false, reason
	}

	jobID := d.idGen.Next()
	data, err := fetchAndArchiveRemote(jobID)
	if err != nil {
		if d.sem != nil {
			<-d.sem
		}
		return false, err
	}

	cleanName := filepath.Base(originalName)
	archivedPath := filepath.Join(d.cfg.ArchiveDir, fmt.Sprintf("%s_%s", jobID, cleanName))
	if err := writeBytesAtomic(archivedPath, data); err != nil {
		if d.sem != nil {
			<-d.sem
		}
		return false, fmt.Errorf("write remote archive %q: %w", archivedPath, err)
	}

	d.logger.Printf("claimed remote %s -> job %s", cleanName, jobID)
	d.startJob(jobsCtx, jobID, cleanName, archivedPath)

	return true, nil
}

func (d *Daemon) waitForJobs(cancelCurrentJobs func()) {
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()

	if d.cfg.ShutdownGracePeriod == 0 {
		cancelCurrentJobs()
		<-done
		return
	}

	timer := time.NewTimer(d.cfg.ShutdownGracePeriod)
	defer timer.Stop()

	select {
	case <-done:
		return
	case <-timer.C:
		d.logger.Printf("grace period elapsed; canceling remaining active jobs")
		cancelCurrentJobs()
		<-done
	}
}

func (d *Daemon) scanInbox(pollCtx context.Context) {
	stopInfo, stopErr := os.Stat(filepath.Join(d.cfg.MessagingDir, "STOP"))
	d.updateEmergencyStop("local", stopErr == nil && stopInfo.IsDir())

	jobsCtx, reason := d.currentJobsCtx()
	if reason != nil {
		return
	}

	entries, err := os.ReadDir(d.cfg.InboxDir)
	if err != nil {
		d.logger.Printf("failed reading inbox %q: %v", d.cfg.InboxDir, err)
		return
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	present := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			present[entry.Name()] = struct{}{}
		}
	}
	d.pruneSeen(present)

	for _, entry := range entries {
		if pollCtx.Err() != nil || d.IsEmergencyStopped() {
			return
		}
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !isClaimableYAML(name) {
			continue
		}

		if !d.isFileSettled(entry) {
			continue
		}

		originalName := filepath.Base(name)
		inboxPath := filepath.Join(d.cfg.InboxDir, originalName)
		if isBlankLocalFile(inboxPath) {
			continue
		}

		if d.sem != nil {
			select {
			case d.sem <- struct{}{}:
			default:
				// Concurrency limit reached; leave remaining files in inbox for next tick.
				return
			}
		}

		jobID := d.idGen.Next()
		archivedPath := filepath.Join(d.cfg.ArchiveDir, fmt.Sprintf("%s_%s", jobID, originalName))

		err := job.RetryFileOp(d.cfg.FileOpMaxRetries, d.cfg.FileOpRetryBackoff, func() error {
			return os.Rename(inboxPath, archivedPath)
		})
		if err != nil {
			if d.sem != nil {
				<-d.sem
			}
			// File may still be locked by writer or already moved; try again next tick.
			continue
		}

		d.forgetSeen(name)
		d.logger.Printf("claimed %s -> job %s", originalName, jobID)
		d.startJob(jobsCtx, jobID, originalName, archivedPath)
	}
}

func (d *Daemon) isFileSettled(entry os.DirEntry) bool {
	info, err := entry.Info()
	if err != nil || info.Size() == 0 {
		return false
	}
	if d.cfg.InboxSettleDelay <= 0 {
		return true
	}

	name := entry.Name()
	now := time.Now()

	d.seenMu.Lock()
	defer d.seenMu.Unlock()

	prev, ok := d.seen[name]
	if !ok || info.Size() != prev.size || !info.ModTime().Equal(prev.modTime) {
		d.seen[name] = inboxFileState{
			size:        info.Size(),
			modTime:     info.ModTime(),
			stableSince: now,
		}
		return false
	}

	return now.Sub(prev.stableSince) >= d.cfg.InboxSettleDelay
}

func isBlankLocalFile(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return true
	}
	return len(strings.TrimSpace(string(data))) == 0
}

func (d *Daemon) pruneSeen(present map[string]struct{}) {
	d.seenMu.Lock()
	defer d.seenMu.Unlock()
	for name := range d.seen {
		if _, ok := present[name]; !ok {
			delete(d.seen, name)
		}
	}
}

func (d *Daemon) forgetSeen(name string) {
	d.seenMu.Lock()
	defer d.seenMu.Unlock()
	delete(d.seen, name)
}

func isClaimableYAML(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") {
		return false
	}
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".tmp") || strings.HasSuffix(lower, ".part") {
		return false
	}
	ext := filepath.Ext(lower)
	return ext == ".yaml" || ext == ".yml"
}

func writeBytesAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
