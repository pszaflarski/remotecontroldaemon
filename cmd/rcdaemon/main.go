package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/kardianos/service"

	"remote-control-daemon/internal/buildinfo"
	"remote-control-daemon/internal/config"
	"remote-control-daemon/internal/daemon"
	"remote-control-daemon/internal/gdrive"
	"remote-control-daemon/internal/job"
	"remote-control-daemon/internal/rclone"
	"remote-control-daemon/internal/selfupdate"
)

const (
	serviceName              = "RemoteControlDaemon"
	serviceDisplayName       = "Remote Control Daemon"
	serviceDescription       = "Privileged cross-platform YAML command inbox daemon"
	remoteInitInitialBackoff = 2 * time.Second
	remoteInitMaxBackoff     = 30 * time.Second
)

type remoteBackend interface {
	job.RemoteSync
	daemon.RemotePoller
}

type program struct {
	cfg    *config.Config
	logger *log.Logger

	mu     sync.Mutex
	cancel context.CancelFunc
	doneCh chan struct{}
}

func (p *program) Start(s service.Service) error {
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})

	if !service.Interactive() {
		if err := ensureServiceRecovery(serviceName); err != nil {
			p.logger.Printf("warning: could not configure service restart-on-failure (needed for self-update): %v", err)
		}
	}

	d := daemon.New(p.cfg, p.logger)
	if exe, err := selfupdate.CurrentExecutable(); err == nil {
		d.SetUpdateCheck(func() bool { return selfupdate.Pending(exe) })
	}
	p.logger.Printf("rcdaemon version %s", buildinfo.String())

	p.mu.Lock()
	p.cancel = cancel
	p.doneCh = doneCh
	p.mu.Unlock()

	go func() {
		defer close(doneCh)

		if p.cfg.RcloneEnabled {
			syncer, err := initRemoteWithRetry(ctx, "rclone", p.logger, remoteInitInitialBackoff, remoteInitMaxBackoff, func(ctx context.Context) (remoteBackend, error) {
				return rclone.NewSyncer(ctx, p.cfg, p.logger)
			})
			if err != nil {
				if ctx.Err() == nil {
					p.logger.Printf("initialize rclone sync stopped: %v", err)
				}
				return
			}
			d.SetRemoteSync(syncer)
			d.SetRemotePoller(syncer)
		} else if p.cfg.GDriveEnabled {
			syncer, err := initRemoteWithRetry(ctx, "Google Drive", p.logger, remoteInitInitialBackoff, remoteInitMaxBackoff, func(ctx context.Context) (remoteBackend, error) {
				return gdrive.NewSyncer(ctx, p.cfg, p.logger)
			})
			if err != nil {
				if ctx.Err() == nil {
					p.logger.Printf("initialize Google Drive sync stopped: %v", err)
				}
				return
			}
			d.SetRemoteSync(syncer)
			d.SetRemotePoller(syncer)
		}

		err := d.Run(ctx)
		if errors.Is(err, daemon.ErrRestartRequested) {
			p.applyUpdateAndRestart()
			return
		}
		if err != nil {
			p.logger.Printf("daemon exited with error: %v", err)
		}
	}()
	return nil
}

// initRemoteWithRetry retries remote backend initialization with exponential backoff
// until it succeeds or ctx is canceled, preventing early-boot network/DNS races from
// failing service startup.
func initRemoteWithRetry(
	ctx context.Context,
	label string,
	logger *log.Logger,
	initialBackoff, maxBackoff time.Duration,
	initFn func(context.Context) (remoteBackend, error),
) (remoteBackend, error) {
	if initialBackoff <= 0 {
		initialBackoff = time.Second
	}
	if maxBackoff < initialBackoff {
		maxBackoff = initialBackoff
	}

	backoff := initialBackoff
	for attempt := 1; ; attempt++ {
		backend, err := initFn(ctx)
		if err == nil {
			if attempt > 1 && logger != nil {
				logger.Printf("initialized %s sync after %d attempts", label, attempt)
			}
			return backend, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if logger != nil {
			logger.Printf("initialize %s sync (attempt %d) failed: %v; retrying in %s", label, attempt, err, backoff)
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}

		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// applyUpdateAndRestart swaps in the staged binary and restarts the process.
// As a service, it exits non-zero so the service manager (Windows SCM recovery
// actions / systemd Restart=always) starts the new binary. Interactively, it
// relaunches itself with the same arguments.
func (p *program) applyUpdateAndRestart() {
	exe, err := selfupdate.CurrentExecutable()
	if err != nil {
		p.logger.Printf("self-update: cannot resolve executable: %v (restarting on current binary)", err)
	} else if err := selfupdate.Apply(exe); err != nil {
		p.logger.Printf("self-update: apply failed: %v (staged file moved to %s; restarting on current binary)", err, selfupdate.FailedPath(exe))
	} else {
		p.logger.Printf("self-update: installed new binary at %s (previous kept at %s); restarting", exe, selfupdate.BackupPath(exe))
	}

	if service.Interactive() && exe != "" {
		cmd := exec.Command(exe, os.Args[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			p.logger.Printf("self-update: relaunch failed: %v", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(restartExitCode)
}

// restartExitCode is a non-zero exit so service managers treat the exit as a failure
// and apply their restart policy.
const restartExitCode = 3

func (p *program) Stop(s service.Service) error {
	p.mu.Lock()
	cancel := p.cancel
	doneCh := p.doneCh
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if doneCh != nil {
		<-doneCh
	}
	return nil
}

func main() {
	envFlag := flag.String("env", "", "Path to .env configuration file")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [--env <path>] [run|install|uninstall|start|stop|status|version|stage-update <new-binary>|init-remote|scratchpad-list|scratchpad-get <name> <dest>|rclone-setup|gdrive-auth]\n", filepath.Base(os.Args[0]))
		flag.PrintDefaults()
	}
	flag.Parse()

	action := "run"
	if flag.NArg() > 0 {
		action = flag.Arg(0)
	}

	cfg, err := config.Load(*envFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "configuration error: %v\n", err)
		os.Exit(1)
	}

	logger, closeLog, err := setupLogger(cfg.DaemonLogFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "logger setup error: %v\n", err)
		os.Exit(1)
	}
	defer closeLog()

	var svcArgs []string
	if *envFlag != "" {
		absEnv, absErr := filepath.Abs(*envFlag)
		if absErr == nil {
			svcArgs = append(svcArgs, "--env", absEnv)
		} else {
			svcArgs = append(svcArgs, "--env", *envFlag)
		}
	} else if cfg.EnvFilePath != "" {
		svcArgs = append(svcArgs, "--env", cfg.EnvFilePath)
	}

	svcOpts := service.KeyValue{}
	if runtime.GOOS == "linux" {
		svcOpts["Restart"] = "always"
	} else if runtime.GOOS == "windows" {
		svcOpts["StartType"] = "automatic"
		// Restart automatically when the process exits unexpectedly (also used by self-update).
		svcOpts["OnFailure"] = "restart"
		svcOpts["OnFailureDelayDuration"] = "5s"
		svcOpts["OnFailureResetPeriod"] = 60
	}

	svcConfig := &service.Config{
		Name:        serviceName,
		DisplayName: serviceDisplayName,
		Description: serviceDescription,
		UserName:    cfg.ServiceUser,
		Arguments:   svcArgs,
		Option:      svcOpts,
	}

	prg := &program{
		cfg:    cfg,
		logger: logger,
	}
	svc, err := service.New(prg, svcConfig)
	if err != nil {
		logger.Fatalf("failed to initialize service wrapper: %v", err)
	}

	switch action {
	case "version":
		fmt.Println(buildinfo.String())
		return
	case "stage-update":
		if flag.NArg() < 2 {
			logger.Fatalf("usage: %s [--env <path>] stage-update <path-to-new-binary>", filepath.Base(os.Args[0]))
		}
		exe, eErr := selfupdate.CurrentExecutable()
		if eErr != nil {
			logger.Fatalf("stage-update: resolve current executable: %v", eErr)
		}
		newVersion, sErr := selfupdate.Stage(context.Background(), flag.Arg(1), exe, cfg.EnvFilePath, nil)
		if sErr != nil {
			logger.Fatalf("stage-update failed: %v", sErr)
		}
		fmt.Printf("staged update: %s -> %s\n", buildinfo.String(), newVersion)
		fmt.Printf("staged at %s; the daemon will pause new jobs, wait for running jobs (including this one) to finish, then swap binaries and restart.\n", selfupdate.StagedPath(exe))
		return
	case "init-remote":
		ctx := context.Background()
		if cfg.GDriveEnabled {
			syncer, sErr := gdrive.NewSyncer(ctx, cfg, logger)
			if sErr != nil {
				logger.Fatalf("init-remote (gdrive) failed: %v", sErr)
			}
			ids := syncer.FolderIDs()
			_ = syncer.Close()
			fmt.Println("Google Drive messaging folders verified:")
			fmt.Printf("  GDRIVE_FOLDER_ID=%s\n", ids.Root)
			fmt.Printf("  COMPUTER_NAME=%s\n", cfg.ComputerName)
			fmt.Printf("  host (%s)=%s\n", cfg.ComputerName, ids.Host)
			fmt.Printf("  host URL=https://drive.google.com/drive/folders/%s\n", ids.Host)
			fmt.Printf("  inbox=%s\n", ids.Inbox)
			fmt.Printf("  processing=%s\n", ids.Processing)
			fmt.Printf("  completed=%s\n", ids.Completed)
			fmt.Printf("  archive=%s\n", ids.Archive)
			fmt.Printf("  scratchpad=%s\n", ids.Scratchpad)
			fmt.Printf("  artifacts=%s\n", ids.Artifacts)
		} else if cfg.RcloneEnabled {
			syncer, sErr := rclone.NewSyncer(ctx, cfg, logger)
			if sErr != nil {
				logger.Fatalf("init-remote (rclone) failed: %v", sErr)
			}
			hostRemote := syncer.HostRemote()
			_ = syncer.Close()
			fmt.Printf("rclone remote host folders verified under: %s\n", hostRemote)
		} else {
			fmt.Println("No remote sync backend enabled (set GDRIVE_ENABLED=true or RCLONE_ENABLED=true in .env).")
		}
		return
	case "scratchpad-list":
		ctx := context.Background()
		if cfg.GDriveEnabled {
			syncer, sErr := gdrive.NewSyncer(ctx, cfg, logger)
			if sErr != nil {
				logger.Fatalf("scratchpad-list (gdrive) failed: %v", sErr)
			}
			files, lErr := syncer.ListScratchpadFiles(ctx)
			_ = syncer.Close()
			if lErr != nil {
				logger.Fatalf("scratchpad-list failed: %v", lErr)
			}
			for _, f := range files {
				fmt.Printf("%s\t%s\n", f.Name, f.MimeType)
			}
		} else if cfg.RcloneEnabled {
			syncer, sErr := rclone.NewSyncer(ctx, cfg, logger)
			if sErr != nil {
				logger.Fatalf("scratchpad-list (rclone) failed: %v", sErr)
			}
			files, lErr := syncer.ListScratchpadFiles(ctx)
			_ = syncer.Close()
			if lErr != nil {
				logger.Fatalf("scratchpad-list failed: %v", lErr)
			}
			for _, name := range files {
				fmt.Println(name)
			}
		} else {
			logger.Fatalf("scratchpad-list requires GDRIVE_ENABLED=true or RCLONE_ENABLED=true")
		}
		return
	case "scratchpad-get":
		if flag.NArg() < 3 {
			logger.Fatalf("usage: %s [--env <path>] scratchpad-get <remote-name> <local-dest>", filepath.Base(os.Args[0]))
		}
		remoteName := flag.Arg(1)
		localDest := flag.Arg(2)
		ctx := context.Background()
		if cfg.GDriveEnabled {
			syncer, sErr := gdrive.NewSyncer(ctx, cfg, logger)
			if sErr != nil {
				logger.Fatalf("scratchpad-get (gdrive) failed: %v", sErr)
			}
			dErr := syncer.DownloadScratchpadFile(ctx, remoteName, localDest)
			_ = syncer.Close()
			if dErr != nil {
				logger.Fatalf("scratchpad-get failed: %v", dErr)
			}
		} else if cfg.RcloneEnabled {
			syncer, sErr := rclone.NewSyncer(ctx, cfg, logger)
			if sErr != nil {
				logger.Fatalf("scratchpad-get (rclone) failed: %v", sErr)
			}
			dErr := syncer.DownloadScratchpadFile(ctx, remoteName, localDest)
			_ = syncer.Close()
			if dErr != nil {
				logger.Fatalf("scratchpad-get failed: %v", dErr)
			}
		} else {
			logger.Fatalf("scratchpad-get requires GDRIVE_ENABLED=true or RCLONE_ENABLED=true")
		}
		fmt.Printf("downloaded %s -> %s\n", remoteName, localDest)
		return
	case "rclone-setup":
		if err := rclone.SetupInteractive(context.Background(), cfg, os.Stdin, os.Stdout, os.Stderr); err != nil {
			logger.Fatalf("rclone-setup failed: %v", err)
		}
		return
	case "gdrive-auth":
		if err := gdrive.AuthorizeInteractive(context.Background(), cfg, os.Stdout); err != nil {
			logger.Fatalf("gdrive-auth failed: %v", err)
		}
		return
	case "run":
		if err := svc.Run(); err != nil {
			logger.Fatalf("service run failed: %v", err)
		}
	case "install", "uninstall", "start", "stop":
		if err := service.Control(svc, action); err != nil {
			logger.Fatalf("service %s failed: %v", action, err)
		}
		fmt.Printf("service %s succeeded\n", action)
	case "status":
		st, err := svc.Status()
		if err != nil {
			logger.Fatalf("service status failed: %v", err)
		}
		switch st {
		case service.StatusRunning:
			fmt.Println("running")
		case service.StatusStopped:
			fmt.Println("stopped")
		default:
			fmt.Println("unknown")
		}
	default:
		flag.Usage()
		os.Exit(2)
	}
}

func setupLogger(logFile string) (*log.Logger, func(), error) {
	if logFile == "" {
		return log.New(os.Stderr, "", log.LstdFlags|log.LUTC), func() {}, nil
	}

	if err := os.MkdirAll(filepath.Dir(logFile), 0o755); err != nil {
		return nil, nil, fmt.Errorf("create log dir for %q: %w", logFile, err)
	}
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("open daemon log %q: %w", logFile, err)
	}

	var out io.Writer = f
	if service.Interactive() {
		out = io.MultiWriter(f, os.Stderr)
	}
	return log.New(out, "", log.LstdFlags|log.LUTC), func() { _ = f.Close() }, nil
}
