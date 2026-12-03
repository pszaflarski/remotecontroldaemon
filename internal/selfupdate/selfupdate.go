// Package selfupdate stages and applies rcdaemon binary updates.
//
// Flow:
//  1. A job builds or downloads a new binary somewhere (never over the running one).
//  2. The job runs `rcdaemon stage-update <path>`, which validates the new binary and
//     copies it next to the running executable as `<exe>.new`.
//  3. The daemon notices `<exe>.new`, stops claiming new jobs, waits for all running
//     jobs (including the staging job) to finish and upload, then calls Apply and exits
//     so the service manager restarts it on the new binary.
package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// StagedPath is where a validated pending update is stored.
func StagedPath(exe string) string { return exe + ".new" }

// BackupPath is where the previous binary is kept after an update (for manual rollback).
func BackupPath(exe string) string { return exe + ".old" }

// FailedPath is where a staged update is moved if it cannot be applied.
func FailedPath(exe string) string { return exe + ".new.failed" }

// CurrentExecutable returns the resolved path of the running binary.
func CurrentExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, rErr := filepath.EvalSymlinks(exe); rErr == nil {
		exe = resolved
	}
	return filepath.Abs(exe)
}

// Pending reports whether a staged update exists for exe.
func Pending(exe string) bool {
	info, err := os.Stat(StagedPath(exe))
	return err == nil && !info.IsDir() && info.Size() > 0
}

// Validator runs the candidate binary to prove it starts and accepts the current config.
// It returns the candidate's reported version.
type Validator func(ctx context.Context, candidate, envFile string) (string, error)

// DefaultValidator runs `<candidate> [--env envFile] version`.
func DefaultValidator(ctx context.Context, candidate, envFile string) (string, error) {
	args := []string{}
	if envFile != "" {
		args = append(args, "--env", envFile)
	}
	args = append(args, "version")
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, candidate, args...).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("new binary failed validation (%s version): %w (%s)", filepath.Base(candidate), err, text)
	}
	return text, nil
}

// Stage validates candidate and copies it to StagedPath(exe).
func Stage(ctx context.Context, candidate, exe, envFile string, validate Validator) (string, error) {
	if validate == nil {
		validate = DefaultValidator
	}
	candAbs, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Errorf("resolve %q: %w", candidate, err)
	}
	info, err := os.Stat(candAbs)
	if err != nil {
		return "", fmt.Errorf("stat new binary %q: %w", candAbs, err)
	}
	if info.IsDir() || info.Size() == 0 {
		return "", fmt.Errorf("new binary %q is not a non-empty file", candAbs)
	}
	if exeInfo, eErr := os.Stat(exe); eErr == nil && os.SameFile(info, exeInfo) {
		return "", errors.New("new binary is the currently running executable; build it to a different path first")
	}

	version, err := validate(ctx, candAbs, envFile)
	if err != nil {
		return "", err
	}

	staged := StagedPath(exe)
	tmp := staged + ".tmp"
	if err := copyFile(candAbs, tmp, 0o755); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("copy new binary to %q: %w", tmp, err)
	}
	if err := os.Rename(tmp, staged); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("stage new binary at %q: %w", staged, err)
	}
	return version, nil
}

// Apply swaps StagedPath(exe) into exe, keeping the previous binary at BackupPath(exe).
// Renaming a running executable is permitted on both Windows (NTFS) and Unix.
// If the swap fails, the staged file is moved to FailedPath(exe) so the daemon does not
// loop trying to apply it after restarting.
func Apply(exe string) error {
	staged := StagedPath(exe)
	if !Pending(exe) {
		return fmt.Errorf("no staged update at %q", staged)
	}
	backup := BackupPath(exe)
	_ = os.Remove(backup)
	if err := os.Rename(exe, backup); err != nil {
		quarantine(exe)
		return fmt.Errorf("move current binary to %q: %w", backup, err)
	}
	if err := os.Rename(staged, exe); err != nil {
		_ = os.Rename(backup, exe)
		quarantine(exe)
		return fmt.Errorf("move staged binary into place: %w", err)
	}
	return nil
}

func quarantine(exe string) {
	failed := FailedPath(exe)
	_ = os.Remove(failed)
	_ = os.Rename(StagedPath(exe), failed)
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
