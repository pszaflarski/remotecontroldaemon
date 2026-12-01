package daemon

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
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

	jobsMu  sync.RWMutex
	jobsCtx context.Context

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

	jobsCtx, jobsCancel := context.WithCancel(context.Background())
	defer jobsCancel()

	d.jobsMu.Lock()
	d.jobsCtx = jobsCtx
	d.jobsMu.Unlock()

	d.logger.Printf("daemon started (inbox=%s, script_type=%s, poll=%s, settle=%s, rot=%s, flush=%s, max_concurrent=%d, gdrive=%v)",
		d.cfg.InboxDir, d.cfg.ScriptType, d.cfg.PollInterval, d.cfg.InboxSettleDelay,
		d.cfg.LogRotationInterval, d.cfg.LogFlushInterval, d.cfg.MaxConcurrentJobs, d.cfg.GDriveEnabled)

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
	d.scanInbox(pollCtx, jobsCtx)

	ticker := time.NewTicker(d.cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			pollCancel()
			<-pollerDone
			d.logger.Printf("shutdown requested; waiting up to %s for active jobs...", d.cfg.ShutdownGracePeriod)
			d.waitForJobs(jobsCancel)
			if d.remotePoller != nil {
				if err := d.remotePoller.Close(); err != nil {
					d.logger.Printf("error closing remote poller: %v", err)
				}
			}
			d.logger.Printf("daemon stopped cleanly")
			return nil
		case <-ticker.C:
			d.scanInbox(pollCtx, jobsCtx)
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

	d.jobsMu.RLock()
	jobsCtx := d.jobsCtx
	d.jobsMu.RUnlock()
	if jobsCtx == nil || jobsCtx.Err() != nil {
		if d.sem != nil {
			<-d.sem
		}
		return false, context.Canceled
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
	d.wg.Add(1)
	go func(id, orig, arch string) {
		defer d.wg.Done()
		if d.sem != nil {
			defer func() { <-d.sem }()
		}
		d.runner.ExecuteClaimedFile(jobsCtx, id, orig, arch)
	}(jobID, cleanName, archivedPath)

	return true, nil
}

func (d *Daemon) waitForJobs(jobsCancel context.CancelFunc) {
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()

	if d.cfg.ShutdownGracePeriod == 0 {
		jobsCancel()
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
		jobsCancel()
		<-done
	}
}

func (d *Daemon) scanInbox(pollCtx, jobsCtx context.Context) {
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
		if pollCtx.Err() != nil {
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
		d.wg.Add(1)
		go func(id, orig, arch string) {
			defer d.wg.Done()
			if d.sem != nil {
				defer func() { <-d.sem }()
			}
			d.runner.ExecuteClaimedFile(jobsCtx, id, orig, arch)
		}(jobID, originalName, archivedPath)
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
