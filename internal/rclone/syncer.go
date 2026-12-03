package rclone

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"remote-control-daemon/internal/buildinfo"
	"remote-control-daemon/internal/config"
	"remote-control-daemon/internal/daemon"
	"remote-control-daemon/internal/job"
)

type cmdRunner interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

type execRunner struct {
	binPath    string
	configFile string
}

func (r *execRunner) Run(ctx context.Context, args ...string) ([]byte, error) {
	fullArgs := make([]string, 0, len(args)+7)
	fullArgs = append(fullArgs,
		"--config", r.configFile,
		"--non-interactive",
		"--retries", "3",
		"--low-level-retries", "5",
	)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, r.binPath, fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		subcmd := ""
		if len(args) > 0 {
			subcmd = args[0]
		}
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return nil, fmt.Errorf("rclone %s failed: %w (stderr: %s)", subcmd, err, errText)
		}
		return nil, fmt.Errorf("rclone %s failed: %w", subcmd, err)
	}
	return stdout.Bytes(), nil
}

// ResolveBinary locates the rclone executable from configured or PATH.
func ResolveBinary(configured string) (string, error) {
	trimmed := strings.TrimSpace(configured)
	if trimmed != "" {
		if filepath.Base(trimmed) != trimmed {
			info, err := os.Stat(trimmed)
			if err != nil {
				return "", fmt.Errorf("stat RCLONE_BIN %q: %w", trimmed, err)
			}
			if info.IsDir() {
				return "", fmt.Errorf("RCLONE_BIN %q is a directory", trimmed)
			}
			abs, err := filepath.Abs(trimmed)
			if err == nil {
				return abs, nil
			}
			return trimmed, nil
		}
		path, err := exec.LookPath(trimmed)
		if err != nil {
			return "", fmt.Errorf("lookup RCLONE_BIN %q on PATH: %w", trimmed, err)
		}
		return path, nil
	}

	path, err := exec.LookPath("rclone")
	if err != nil {
		if runtime.GOOS == "windows" {
			return "", fmt.Errorf("rclone executable not found on PATH (%w); install via 'winget install Rclone.Rclone' or set RCLONE_BIN in .env", err)
		}
		return "", fmt.Errorf("rclone executable not found on PATH (%w); install rclone (https://rclone.org/install/) or set RCLONE_BIN in .env", err)
	}
	return path, nil
}

// Syncer implements directional synchronization with a remote (such as Google Drive)
// using the rclone CLI, matching the single-writer inbox/processing/completed/archive rule.
type Syncer struct {
	runner           cmdRunner
	cfg              *config.Config
	logger           *log.Logger
	pollInterval     time.Duration
	hostRemote       string
	inboxRemote      string
	processingRemote string
	completedRemote  string
	archiveRemote    string
	scratchpadRemote string
	artifactsRemote  string
	mu               sync.Mutex
	closed           bool
	tasks            chan func()
	workerDone       chan struct{}
	closeOnce        sync.Once
	stopHandlerMu    sync.RWMutex
	stopHandler      func(active bool)
}

// NewSyncer initializes an rclone Syncer, verifying the binary and config file and
// ensuring the remote messaging subfolders exist.
func NewSyncer(ctx context.Context, cfg *config.Config, logger *log.Logger) (*Syncer, error) {
	binPath, err := ResolveBinary(cfg.RcloneBin)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(cfg.RcloneConfigFile); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("rclone config file %q not found; run 'rcdaemon rclone-setup' first", cfg.RcloneConfigFile)
		}
		return nil, fmt.Errorf("stat rclone config file %q: %w", cfg.RcloneConfigFile, err)
	}

	runner := &execRunner{
		binPath:    binPath,
		configFile: cfg.RcloneConfigFile,
	}
	return NewSyncerWithRunner(ctx, cfg, runner, logger)
}

// NewSyncerWithRunner initializes a Syncer with a custom cmdRunner (useful for tests).
func NewSyncerWithRunner(ctx context.Context, cfg *config.Config, runner cmdRunner, logger *log.Logger) (*Syncer, error) {
	if logger == nil {
		logger = log.Default()
	}
	hostRemote := cfg.RcloneRemote
	if strings.TrimSpace(cfg.ComputerName) != "" {
		hostRemote = remoteJoin(cfg.RcloneRemote, cfg.ComputerName)
	}
	s := &Syncer{
		runner:           runner,
		cfg:              cfg,
		logger:           logger,
		pollInterval:     cfg.RclonePollInterval,
		hostRemote:       hostRemote,
		inboxRemote:      remoteJoin(hostRemote, "inbox"),
		processingRemote: remoteJoin(hostRemote, "processing"),
		completedRemote:  remoteJoin(hostRemote, "completed"),
		archiveRemote:    remoteJoin(hostRemote, "archive"),
		scratchpadRemote: remoteJoin(hostRemote, "scratchpad"),
		artifactsRemote:  remoteJoin(hostRemote, "artifacts"),
		tasks:            make(chan func(), 1024),
		workerDone:       make(chan struct{}),
	}

	if err := s.EnsureFolders(ctx); err != nil {
		return nil, err
	}
	if err := s.PublishHostInfo(ctx); err != nil {
		return nil, err
	}

	go s.runWorker()
	return s, nil
}

// HostInfo is published to <remote>/<computer_name>/host_info.yaml for agent discovery.
type HostInfo struct {
	ComputerName        string   `yaml:"computer_name"`
	OS                  string   `yaml:"os"`
	Arch                string   `yaml:"arch"`
	DefaultShell        string   `yaml:"default_shell"`
	SupportedShells     []string `yaml:"supported_shells"`
	DefaultPersona      string   `yaml:"default_persona,omitempty"`
	ForceRunAsUser      bool     `yaml:"force_run_as_user,omitempty"`
	PollInterval        string   `yaml:"poll_interval"`
	LogRotationInterval string   `yaml:"log_rotation_interval"`
	MaxConcurrentJobs   int      `yaml:"max_concurrent_jobs"`
	DaemonStartedUTC    string   `yaml:"daemon_started_utc"`
	DaemonVersion       string   `yaml:"daemon_version"`
	RemoteRoot          string   `yaml:"remote_root"`
	HostRemote          string   `yaml:"host_remote"`
}

// PublishHostInfo writes host_info.yaml into the remote host directory.
func (s *Syncer) PublishHostInfo(ctx context.Context) error {
	defaultShell, err := s.cfg.ResolveScriptType("")
	if err != nil {
		defaultShell = s.cfg.ScriptType
	}
	supportedShells := []string{"sh"}
	if runtime.GOOS == "windows" {
		supportedShells = []string{"ps1", "bat"}
	}

	info := HostInfo{
		ComputerName:        s.cfg.ComputerName,
		OS:                  runtime.GOOS,
		Arch:                runtime.GOARCH,
		DefaultShell:        defaultShell,
		SupportedShells:     supportedShells,
		DefaultPersona:      s.cfg.DefaultPersona,
		ForceRunAsUser:      s.cfg.ForceRunAsUser,
		PollInterval:        s.cfg.RclonePollInterval.String(),
		LogRotationInterval: s.cfg.LogRotationInterval.String(),
		MaxConcurrentJobs:   s.cfg.MaxConcurrentJobs,
		DaemonStartedUTC:    time.Now().UTC().Format(time.RFC3339),
		DaemonVersion:       buildinfo.String(),
		RemoteRoot:          s.cfg.RcloneRemote,
		HostRemote:          s.hostRemote,
	}

	data, err := yaml.Marshal(&info)
	if err != nil {
		return fmt.Errorf("marshal host_info.yaml: %w", err)
	}

	tmp, err := os.CreateTemp("", "rcdaemon_host_info_*.yaml")
	if err != nil {
		return fmt.Errorf("create temp host_info.yaml: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp host_info.yaml: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp host_info.yaml: %w", err)
	}

	dst := remoteJoin(s.hostRemote, "host_info.yaml")
	if _, err := s.runner.Run(ctx, "copyto", tmpPath, dst); err != nil {
		return fmt.Errorf("upload host_info.yaml to %q: %w", dst, err)
	}
	return nil
}

// HostRemote returns the resolved remote path for this host (e.g. gdrive:RemoteControlMessaging/win-workstation).
func (s *Syncer) HostRemote() string {
	return s.hostRemote
}

// SetStopHandler registers a callback invoked whenever pollOnce checks the remote STOP folder.
func (s *Syncer) SetStopHandler(fn func(active bool)) {
	s.stopHandlerMu.Lock()
	s.stopHandler = fn
	s.stopHandlerMu.Unlock()
}

func (s *Syncer) notifyStop(active bool) {
	s.stopHandlerMu.RLock()
	fn := s.stopHandler
	s.stopHandlerMu.RUnlock()
	if fn != nil {
		fn(active)
	}
}

func (s *Syncer) isRemoteStopped(ctx context.Context) (bool, error) {
	out, err := s.runner.Run(ctx, "lsf", "--dirs-only", "--max-depth", "1", s.hostRemote)
	if err != nil {
		return false, err
	}
	for _, entry := range parseLineList(out) {
		name := strings.TrimRight(entry, "/")
		if strings.EqualFold(name, "STOP") {
			return true, nil
		}
	}
	return false, nil
}

// EnsureFolders creates inbox, processing, completed, archive, scratchpad, and artifacts folders under RCLONE_REMOTE.
func (s *Syncer) EnsureFolders(ctx context.Context) error {
	for _, folder := range []string{s.inboxRemote, s.processingRemote, s.completedRemote, s.archiveRemote, s.scratchpadRemote, s.artifactsRemote} {
		if _, err := s.runner.Run(ctx, "mkdir", folder); err != nil {
			return fmt.Errorf("ensure remote folder %q: %w", folder, err)
		}
	}
	return nil
}

// Run polls the remote inbox/ on pollInterval until ctx is canceled.
func (s *Syncer) Run(ctx context.Context, submit daemon.RemoteSubmitFunc) error {
	s.logger.Printf("rclone poller started (remote=%s, poll=%s)", s.cfg.RcloneRemote, s.pollInterval)

	s.pollOnce(ctx, submit)

	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			s.pollOnce(ctx, submit)
		}
	}
}

func (s *Syncer) pollOnce(ctx context.Context, submit daemon.RemoteSubmitFunc) {
	if ctx.Err() != nil {
		return
	}

	stopped, err := s.isRemoteStopped(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("rclone STOP folder check error: %v", err)
		}
		return
	}
	s.notifyStop(stopped)
	if stopped {
		return
	}

	out, err := s.runner.Run(ctx, "lsf", "--files-only", "--max-depth", "1", s.inboxRemote)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("rclone poll error: %v", err)
		}
		return
	}

	names := parseLineList(out)
	sort.Strings(names)

	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		if !isClaimableYAMLName(name) {
			continue
		}

		fileName := name
		src := remoteJoin(s.inboxRemote, fileName)
		data, catErr := s.runner.Run(ctx, "cat", src)
		if catErr != nil {
			s.logger.Printf("rclone read failed for %s: %v", fileName, catErr)
			continue
		}
		if len(bytes.TrimSpace(data)) == 0 {
			continue
		}

		claimed, err := submit(fileName, func(jobID string) ([]byte, error) {
			dst := remoteJoin(s.archiveRemote, fmt.Sprintf("%s_%s", jobID, filepath.Base(fileName)))
			if _, mvErr := s.runner.Run(ctx, "moveto", src, dst); mvErr != nil {
				return nil, fmt.Errorf("move remote file %q -> %q: %w", src, dst, mvErr)
			}
			return data, nil
		})
		if err != nil {
			if errors.Is(err, job.ErrEmergencyStop) {
				return
			}
			s.logger.Printf("rclone claim failed for %s: %v", fileName, err)
			continue
		}
		if !claimed {
			// Concurrency limit reached; leave remaining files in remote inbox/.
			return
		}
	}
}

// ListScratchpadFiles returns filenames present in the remote scratchpad/ folder.
func (s *Syncer) ListScratchpadFiles(ctx context.Context) ([]string, error) {
	out, err := s.runner.Run(ctx, "lsf", "--files-only", "--max-depth", "1", s.scratchpadRemote)
	if err != nil {
		return nil, err
	}
	names := parseLineList(out)
	sort.Strings(names)
	return names, nil
}

// DownloadScratchpadFile downloads name from remote scratchpad/ and writes it atomically to destPath.
func (s *Syncer) DownloadScratchpadFile(ctx context.Context, name, destPath string) error {
	src := remoteJoin(s.scratchpadRemote, filepath.Base(name))
	data, err := s.runner.Run(ctx, "cat", src)
	if err != nil {
		return fmt.Errorf("download scratchpad file %q: %w", name, err)
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return fmt.Errorf("create dir for %q: %w", destPath, err)
	}
	tmp := destPath + ".tmp"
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
	if err := os.Rename(tmp, destPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// OnProcessingFile queues uploading localPath into remote processing/.
func (s *Syncer) OnProcessingFile(_ context.Context, jobID, localPath string) {
	s.enqueue(func() {
		opCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		dst := remoteJoin(s.processingRemote, filepath.Base(localPath))
		if _, err := s.runner.Run(opCtx, "copyto", localPath, dst); err != nil {
			s.logger.Printf("rclone upload processing file %q (job %s) failed: %v", localPath, jobID, err)
		}
	})
}

// OnJobCompleted queues uploading artifactFiles into remote artifacts/, completedFiles
// into remote completed/, and deleting any {jobID}_* entries from remote processing/.
func (s *Syncer) OnJobCompleted(_ context.Context, jobID string, completedFiles, artifactFiles []string) {
	completedCopy := append([]string(nil), completedFiles...)
	artifactsCopy := append([]string(nil), artifactFiles...)
	s.enqueue(func() {
		opCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		for _, localPath := range artifactsCopy {
			dst := remoteJoin(s.artifactsRemote, filepath.Base(localPath))
			if _, err := s.runner.Run(opCtx, "copyto", localPath, dst); err != nil {
				s.logger.Printf("rclone upload artifact file %q (job %s) failed: %v", localPath, jobID, err)
			}
		}

		for _, localPath := range completedCopy {
			dst := remoteJoin(s.completedRemote, filepath.Base(localPath))
			if _, err := s.runner.Run(opCtx, "copyto", localPath, dst); err != nil {
				s.logger.Printf("rclone upload completed file %q (job %s) failed: %v", localPath, jobID, err)
			}
		}

		out, err := s.runner.Run(opCtx, "lsf", "--files-only", "--max-depth", "1", s.processingRemote)
		if err != nil {
			s.logger.Printf("rclone list processing/ for cleanup (job %s) failed: %v", jobID, err)
			return
		}
		prefix := jobID + "_"
		for _, name := range parseLineList(out) {
			if strings.HasPrefix(name, prefix) {
				target := remoteJoin(s.processingRemote, name)
				if _, delErr := s.runner.Run(opCtx, "deletefile", target); delErr != nil {
					s.logger.Printf("rclone delete processing file %q failed: %v", target, delErr)
				}
			}
		}
	})
}

func (s *Syncer) enqueue(fn func()) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.tasks <- fn
	s.mu.Unlock()
}

func (s *Syncer) runWorker() {
	defer close(s.workerDone)
	for fn := range s.tasks {
		fn()
	}
}

// Close stops accepting new upload tasks and drains the upload queue.
func (s *Syncer) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		close(s.tasks)
		s.mu.Unlock()
	})
	<-s.workerDone
	return nil
}

// SetupInteractive launches `rclone config` bound to cfg.RcloneConfigFile, then
// verifies remote access and creates the messaging subfolders.
func SetupInteractive(ctx context.Context, cfg *config.Config, in io.Reader, out, errOut io.Writer) error {
	binPath, err := ResolveBinary(cfg.RcloneBin)
	if err != nil {
		return err
	}
	if cfg.RcloneConfigFile == "" {
		return errors.New("RCLONE_CONFIG_FILE must not be empty")
	}
	if err := os.MkdirAll(filepath.Dir(cfg.RcloneConfigFile), 0o700); err != nil {
		return fmt.Errorf("create config directory for %q: %w", cfg.RcloneConfigFile, err)
	}

	remoteName := strings.SplitN(cfg.RcloneRemote, ":", 2)[0]
	if remoteName == "" {
		remoteName = "gdrive"
	}

	fmt.Fprintf(out, "Starting interactive rclone setup using config file: %s\n", cfg.RcloneConfigFile)
	fmt.Fprintf(out, "Tip: create a new remote named %q (for Google Drive, provide your own GCP OAuth client_id & client_secret).\n\n", remoteName)

	cmd := exec.CommandContext(ctx, binPath, "--config", cfg.RcloneConfigFile, "config")
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = errOut
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("rclone config exited with error: %w", err)
	}

	verifyCfg := *cfg
	verifyCfg.RcloneBin = binPath
	syncer, err := NewSyncer(ctx, &verifyCfg, log.New(io.Discard, "", 0))
	if err != nil {
		return fmt.Errorf("verify rclone remote %q: %w", cfg.RcloneRemote, err)
	}
	_ = syncer.Close()

	fmt.Fprintln(out, "\nrclone remote and messaging folders verified!")
	fmt.Fprintln(out, "Update your .env with:")
	fmt.Fprintln(out, "  RCLONE_ENABLED=true")
	fmt.Fprintf(out, "  RCLONE_BIN=%s\n", binPath)
	fmt.Fprintf(out, "  RCLONE_CONFIG_FILE=%s\n", cfg.RcloneConfigFile)
	fmt.Fprintf(out, "  RCLONE_REMOTE=%s\n", cfg.RcloneRemote)
	return nil
}

func remoteJoin(base, sub string) string {
	b := strings.TrimRight(strings.TrimSpace(base), "/")
	s := strings.TrimLeft(strings.TrimSpace(sub), "/")
	if strings.HasSuffix(b, ":") {
		return b + s
	}
	return b + "/" + s
}

func parseLineList(raw []byte) []string {
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func isClaimableYAMLName(name string) bool {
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
