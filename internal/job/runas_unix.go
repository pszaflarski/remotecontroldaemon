//go:build !windows

package job

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

func executeRunAsUser(ctx context.Context, opts runAsOptions) runAsResult {
	target := strings.TrimSpace(opts.TargetUser)
	if target == "" {
		return runAsResult{UseCurrentProcess: true, Mode: "current"}
	}

	if cur, err := user.Current(); err == nil {
		if strings.EqualFold(target, "auto") && !isSystemUser(cur) {
			return runAsResult{
				ResolvedUser:      cur.Username,
				Mode:              "current",
				UseCurrentProcess: true,
			}
		}
		if !isSystemUser(cur) && normalizeUserMatch(target, cur.Username) {
			return runAsResult{
				ResolvedUser:      cur.Username,
				Mode:              "current",
				UseCurrentProcess: true,
			}
		}
	}

	if strings.EqualFold(target, "auto") {
		if candidate := strings.TrimSpace(opts.DefaultUser); candidate != "" {
			target = candidate
		} else if candidate := strings.TrimSpace(os.Getenv("SUDO_USER")); candidate != "" && !isSystemAccount(candidate) {
			target = candidate
		} else {
			return runAsResult{
				Mode:     "unix",
				ExitCode: -1,
				Err:      errors.New("run_as_user: auto on Unix requires DEFAULT_RUN_AS_USER when running as root without SUDO_USER"),
			}
		}
	}

	u, err := user.Lookup(target)
	if err != nil {
		return runAsResult{
			ResolvedUser: target,
			Mode:         "unix",
			ExitCode:     -1,
			Err:          fmt.Errorf("lookup user %q: %w", target, err),
		}
	}

	uid64, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return runAsResult{
			ResolvedUser: u.Username,
			Mode:         "unix",
			ExitCode:     -1,
			Err:          fmt.Errorf("parse uid %q: %w", u.Uid, err),
		}
	}
	gid64, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return runAsResult{
			ResolvedUser: u.Username,
			Mode:         "unix",
			ExitCode:     -1,
			Err:          fmt.Errorf("parse gid %q: %w", u.Gid, err),
		}
	}
	uid := uint32(uid64)
	gid := uint32(gid64)

	var suppGroups []uint32
	if gids, gErr := u.GroupIds(); gErr == nil {
		for _, gs := range gids {
			if g64, pErr := strconv.ParseUint(gs, 10, 32); pErr == nil {
				suppGroups = append(suppGroups, uint32(g64))
			}
		}
	}

	privDir := filepath.Join(os.TempDir(), "rcdaemon-runas-"+opts.JobID)
	artifactsDir := filepath.Join(privDir, "artifacts")
	if err := os.MkdirAll(artifactsDir, 0o700); err != nil {
		return runAsResult{
			ResolvedUser: u.Username,
			Mode:         "unix",
			ExitCode:     -1,
			Err:          fmt.Errorf("create runas dir %q: %w", artifactsDir, err),
		}
	}
	cleanup := func() { _ = os.RemoveAll(privDir) }

	jobScriptPath := filepath.Join(privDir, "job."+opts.ScriptType)
	if err := copyFileWithPerm(opts.ScriptPath, jobScriptPath, 0o700); err != nil {
		return runAsResult{
			ResolvedUser: u.Username,
			Mode:         "unix",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          err,
		}
	}

	if err := chownRecursive(privDir, int(uid), int(gid)); err != nil {
		return runAsResult{
			ResolvedUser: u.Username,
			Mode:         "unix",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("chown runas dir %q: %w", privDir, err),
		}
	}

	shellExe, shellArgs, err := ResolveShellCommand(jobScriptPath, opts.ScriptType, opts.ShellPath)
	if err != nil {
		return runAsResult{
			ResolvedUser: u.Username,
			Mode:         "unix",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          err,
		}
	}

	cmd := exec.Command(shellExe, shellArgs...)
	configureCmd(cmd)
	cmd.SysProcAttr.Credential = &syscall.Credential{
		Uid:    uid,
		Gid:    gid,
		Groups: suppGroups,
	}

	overrides := buildJobEnvMap(opts.JobID, artifactsDir, opts.Cfg)
	if u.HomeDir != "" {
		overrides["HOME"] = u.HomeDir
	}
	overrides["USER"] = u.Username
	overrides["LOGNAME"] = u.Username
	cmd.Env = mergeEnv(os.Environ(), overrides, defaultNonInteractiveEnv(), false)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return runAsResult{
			ResolvedUser: u.Username,
			Mode:         "unix",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("stdout pipe: %w", err),
		}
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return runAsResult{
			ResolvedUser: u.Username,
			Mode:         "unix",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("stderr pipe: %w", err),
		}
	}

	if err := cmd.Start(); err != nil {
		return runAsResult{
			ResolvedUser: u.Username,
			Mode:         "unix",
			ExitCode:     -1,
			ArtifactsDir: artifactsDir,
			Cleanup:      cleanup,
			Err:          fmt.Errorf("start command as %q: %w", u.Username, err),
		}
	}
	if cmd.Process != nil && opts.OnPID != nil {
		opts.OnPID(cmd.Process.Pid)
	}

	var readerWG sync.WaitGroup
	readerWG.Add(2)
	go streamPipe(&readerWG, stdoutPipe, "OUT", opts.LogWriter)
	go streamPipe(&readerWG, stderrPipe, "ERR", opts.LogWriter)

	waitDone := make(chan struct{})
	var watchErrMu sync.Mutex
	var watchErr error
	go func() {
		select {
		case <-ctx.Done():
			cause := context.Cause(ctx)
			watchErrMu.Lock()
			if errors.Is(cause, ErrEmergencyStop) {
				watchErr = fmt.Errorf("job halted: %w", ErrEmergencyStop)
			} else {
				watchErr = fmt.Errorf("job canceled or timed out: %w", ctx.Err())
			}
			watchErrMu.Unlock()
			if errors.Is(cause, ErrEmergencyStop) {
				opts.LogWriter.WriteLine("INFO", "Terminating user process tree due to emergency STOP...")
			} else {
				opts.LogWriter.WriteLine("INFO", "Terminating user process tree due to timeout or shutdown...")
			}
			if kErr := killProcessTree(cmd); kErr != nil {
				opts.LogWriter.WriteLine("ERR", fmt.Sprintf("kill process tree error: %v", kErr))
			}
		case <-waitDone:
		}
	}()

	readerWG.Wait()
	waitErr := cmd.Wait()
	close(waitDone)

	exitCode := extractExitCode(waitErr)
	watchErrMu.Lock()
	termErr := watchErr
	watchErrMu.Unlock()

	runErr := waitErr
	if termErr != nil {
		if runErr != nil {
			runErr = fmt.Errorf("%v (%w)", termErr, runErr)
		} else {
			runErr = termErr
		}
		if exitCode == 0 {
			exitCode = -1
		}
	}

	return runAsResult{
		ResolvedUser: u.Username,
		Mode:         "unix",
		ExitCode:     exitCode,
		ArtifactsDir: artifactsDir,
		Cleanup:      cleanup,
		Err:          runErr,
	}
}

func chownRecursive(root string, uid, gid int) error {
	return filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Chown(p, uid, gid)
	})
}
