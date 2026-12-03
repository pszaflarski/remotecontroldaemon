package job

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"remote-control-daemon/internal/config"
)

// ErrEmergencyStop is the cancellation cause used when an emergency STOP folder is active.
var ErrEmergencyStop = errors.New("emergency STOP folder detected")

// Runner executes claimed inbox YAML files and recovers orphaned jobs.
type Runner struct {
	cfg        *config.Config
	idGen      *IDGenerator
	logger     *log.Logger
	remoteSync RemoteSync
}

// NewRunner creates a Runner for the given config, ID generator, and logger.
func NewRunner(cfg *config.Config, idGen *IDGenerator, logger *log.Logger) *Runner {
	if logger == nil {
		logger = log.Default()
	}
	return &Runner{
		cfg:        cfg,
		idGen:      idGen,
		logger:     logger,
		remoteSync: NoopSync{},
	}
}

// SetRemoteSync configures a RemoteSync handler for mirroring job files.
func (r *Runner) SetRemoteSync(rs RemoteSync) {
	if rs == nil {
		r.remoteSync = NoopSync{}
		return
	}
	r.remoteSync = rs
}

// ExecuteClaimedFile parses an already-archived inbox YAML, runs its generated
// wrapper script in processing/, consolidates logs, and moves artifacts to completed/.
func (r *Runner) ExecuteClaimedFile(ctx context.Context, jobID, originalFileName, archivedPath string) {
	started := time.Now().UTC()
	archivedName := filepath.Base(archivedPath)

	raw, err := os.ReadFile(archivedPath)
	if err != nil {
		r.recordPreExecFailure(jobID, originalFileName, archivedName, started, "", fmt.Errorf("read archived input %q: %w", archivedPath, err))
		return
	}

	var input InputYAML
	if err := yaml.Unmarshal(raw, &input); err != nil {
		r.recordPreExecFailure(jobID, originalFileName, archivedName, started, "", fmt.Errorf("parse YAML: %w", err))
		return
	}

	if strings.TrimSpace(input.Command) == "" {
		r.recordPreExecFailure(jobID, originalFileName, archivedName, started, input.Shell, errors.New("YAML field 'command' is missing or empty"))
		return
	}

	scriptType, err := r.cfg.ResolveScriptType(input.Shell)
	if err != nil {
		r.recordPreExecFailure(jobID, originalFileName, archivedName, started, input.Shell, err)
		return
	}

	runAsTarget := strings.TrimSpace(input.RunAsUser)
	if r.cfg.ForceRunAsUser {
		if runAsTarget == "" {
			if defUser := strings.TrimSpace(r.cfg.DefaultRunAsUser); defUser != "" {
				runAsTarget = defUser
			} else {
				runAsTarget = "auto"
			}
		}
		if isSystemAccount(runAsTarget) {
			r.recordPreExecFailure(jobID, originalFileName, archivedName, started, scriptType, fmt.Errorf("FORCE_RUN_AS_USER=true forbids running jobs as privileged account %q", runAsTarget))
			return
		}
		if strings.EqualFold(runAsTarget, "auto") && isSystemAccount(r.cfg.DefaultRunAsUser) {
			r.recordPreExecFailure(jobID, originalFileName, archivedName, started, scriptType, fmt.Errorf("FORCE_RUN_AS_USER=true forbids DEFAULT_RUN_AS_USER=%q (privileged account)", r.cfg.DefaultRunAsUser))
			return
		}
	}

	scriptName := fmt.Sprintf("%s_input.%s", jobID, scriptType)
	scriptPath := filepath.Join(r.cfg.ProcessingDir, scriptName)
	procYAMLName := fmt.Sprintf("%s_input.yaml", jobID)
	procYAMLPath := filepath.Join(r.cfg.ProcessingDir, procYAMLName)

	meta := ProcessingYAML{
		InputFileName: originalFileName,
		CommandScript: scriptName,
		JobID:         jobID,
		Shell:         scriptType,
		Status:        "running",
		StartedUTC:    started.Format(time.RFC3339),
		ArchivedInput: archivedName,
	}
	if err := WriteYAMLAtomic(procYAMLPath, &meta); err != nil {
		r.logger.Printf("job %s: failed writing initial processing YAML: %v", jobID, err)
		r.recordPreExecFailure(jobID, originalFileName, archivedName, started, scriptType, fmt.Errorf("write processing YAML: %w", err))
		return
	}
	r.remoteSync.OnProcessingFile(ctx, jobID, procYAMLPath)

	if err := GenerateScript(scriptPath, scriptType, input.Command, input.WorkingDir, r.cfg.ShellPath); err != nil {
		r.finalizeFailedBeforeRun(&meta, procYAMLPath, scriptPath, started, fmt.Errorf("generate script: %w", err))
		return
	}
	r.remoteSync.OnProcessingFile(ctx, jobID, scriptPath)

	logWriter, err := NewPartLogWriter(
		r.cfg.ProcessingDir,
		jobID,
		r.cfg.LogFlushInterval,
		r.cfg.LogRotationInterval,
		JobHeader{
			JobID:      jobID,
			InputFile:  originalFileName,
			ScriptName: scriptName,
			Shell:      scriptType,
			StartedUTC: started,
		},
	)
	if err != nil {
		r.finalizeFailedBeforeRun(&meta, procYAMLPath, scriptPath, started, fmt.Errorf("create log writer: %w", err))
		return
	}
	logWriter.SetOnPartClosed(func(partPath string) {
		r.remoteSync.OnProcessingFile(ctx, jobID, partPath)
	})

	timeout := r.cfg.DefaultJobTimeout
	if input.TimeoutSeconds > 0 {
		timeout = time.Duration(input.TimeoutSeconds) * time.Second
	}

	jobCtx := ctx
	var jobCancel context.CancelFunc = func() {}
	if timeout > 0 {
		jobCtx, jobCancel = context.WithTimeout(ctx, timeout)
	} else {
		jobCtx, jobCancel = context.WithCancel(ctx)
	}
	defer jobCancel()

	if runAsTarget != "" {
		res := safeExecuteRunAsUser(jobCtx, runAsOptions{
			JobID:       jobID,
			TargetUser:  runAsTarget,
			DefaultUser: r.cfg.DefaultRunAsUser,
			ScriptPath:  scriptPath,
			ScriptType:  scriptType,
			ShellPath:   r.cfg.ShellPath,
			Cfg:         r.cfg,
			LogWriter:   logWriter,
			OnPID: func(pid int) {
				meta.PID = pid
				if err := WriteYAMLAtomic(procYAMLPath, &meta); err != nil {
					r.logger.Printf("job %s: failed updating PID in processing YAML: %v", jobID, err)
				}
			},
		})
		if res.ResolvedUser != "" {
			meta.RunAsUser = res.ResolvedUser
		}
		if res.Mode != "" {
			meta.RunAsMode = res.Mode
		}
		if !res.UseCurrentProcess {
			if res.Cleanup != nil {
				defer res.Cleanup()
			}
			runErr := res.Err
			if runErr != nil {
				if errors.Is(context.Cause(jobCtx), ErrEmergencyStop) {
					runErr = fmt.Errorf("job halted: %w", ErrEmergencyStop)
				} else if errors.Is(jobCtx.Err(), context.DeadlineExceeded) {
					runErr = fmt.Errorf("job timed out after %s (%w)", timeout, runErr)
				}
			}
			if res.ExitCode < 0 && runErr != nil {
				logWriter.WriteLine("ERR", runErr.Error())
			}
			partsCount, finishErr := logWriter.Finish(scriptName, res.ExitCode, time.Since(started), runErr)
			if finishErr != nil {
				r.logger.Printf("job %s: error finalizing log writer: %v", jobID, finishErr)
			}
			r.finishAndMove(&meta, procYAMLPath, scriptPath, res.ArtifactsDir, started, res.ExitCode, partsCount, runErr)
			return
		}
	}

	// Use context.Background() on exec.Command so termination goes through killProcessTree.
	cmd, err := BuildExecCommand(context.Background(), scriptPath, scriptType, r.cfg.ShellPath)
	if err != nil {
		_, _ = logWriter.Finish(scriptName, -1, time.Since(started), err)
		r.finishAndMove(&meta, procYAMLPath, scriptPath, "", started, -1, 1, err)
		return
	}

	jobArtifactsDir := filepath.Join(r.cfg.ProcessingDir, jobID+"_artifacts")
	if mkErr := os.MkdirAll(jobArtifactsDir, 0o700); mkErr != nil {
		_, _ = logWriter.Finish(scriptName, -1, time.Since(started), mkErr)
		r.finishAndMove(&meta, procYAMLPath, scriptPath, "", started, -1, 1, fmt.Errorf("create job artifacts dir: %w", mkErr))
		return
	}
	cmd.Env = buildJobEnv(jobID, jobArtifactsDir, r.cfg)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_, _ = logWriter.Finish(scriptName, -1, time.Since(started), err)
		r.finishAndMove(&meta, procYAMLPath, scriptPath, jobArtifactsDir, started, -1, 1, fmt.Errorf("stdout pipe: %w", err))
		return
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_, _ = logWriter.Finish(scriptName, -1, time.Since(started), err)
		r.finishAndMove(&meta, procYAMLPath, scriptPath, jobArtifactsDir, started, -1, 1, fmt.Errorf("stderr pipe: %w", err))
		return
	}

	if err := cmd.Start(); err != nil {
		logWriter.WriteLine("ERR", fmt.Sprintf("failed to start process: %v", err))
		parts, _ := logWriter.Finish(scriptName, -1, time.Since(started), err)
		r.finishAndMove(&meta, procYAMLPath, scriptPath, jobArtifactsDir, started, -1, parts, fmt.Errorf("start command: %w", err))
		return
	}

	if cmd.Process != nil {
		meta.PID = cmd.Process.Pid
		if err := WriteYAMLAtomic(procYAMLPath, &meta); err != nil {
			r.logger.Printf("job %s: failed updating PID in processing YAML: %v", jobID, err)
		}
	}

	var readerWG sync.WaitGroup
	readerWG.Add(2)
	go streamPipe(&readerWG, stdoutPipe, "OUT", logWriter)
	go streamPipe(&readerWG, stderrPipe, "ERR", logWriter)

	waitDone := make(chan struct{})
	var watchErrMu sync.Mutex
	var watchErr error
	go func() {
		select {
		case <-jobCtx.Done():
			cause := context.Cause(jobCtx)
			watchErrMu.Lock()
			if errors.Is(cause, ErrEmergencyStop) {
				watchErr = fmt.Errorf("job halted: %w", ErrEmergencyStop)
			} else if errors.Is(jobCtx.Err(), context.DeadlineExceeded) {
				watchErr = fmt.Errorf("job timed out after %s", timeout)
			} else {
				watchErr = fmt.Errorf("job canceled: %w", jobCtx.Err())
			}
			watchErrMu.Unlock()
			if errors.Is(cause, ErrEmergencyStop) {
				logWriter.WriteLine("INFO", "Terminating process tree due to emergency STOP...")
			} else {
				logWriter.WriteLine("INFO", "Terminating process tree due to timeout or shutdown...")
			}
			if kErr := killProcessTree(cmd); kErr != nil {
				logWriter.WriteLine("ERR", fmt.Sprintf("kill process tree error: %v", kErr))
			}
		case <-waitDone:
		}
	}()

	readerWG.Wait()
	waitErr := cmd.Wait()
	close(waitDone)

	watchErrMu.Lock()
	termErr := watchErr
	watchErrMu.Unlock()

	duration := time.Since(started)
	exitCode := extractExitCode(waitErr)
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

	partsCount, finishErr := logWriter.Finish(scriptName, exitCode, duration, runErr)
	if finishErr != nil {
		r.logger.Printf("job %s: error finalizing log writer: %v", jobID, finishErr)
	}

	r.finishAndMove(&meta, procYAMLPath, scriptPath, jobArtifactsDir, started, exitCode, partsCount, runErr)
}

func (r *Runner) finishAndMove(meta *ProcessingYAML, procYAMLPath, scriptPath, jobArtifactsDir string, started time.Time, exitCode, partsCount int, runErr error) {
	finished := time.Now().UTC()
	duration := finished.Sub(started)
	consolidatedName := fmt.Sprintf("%s_output.log", meta.JobID)
	consolidatedDest := filepath.Join(r.cfg.CompletedDir, consolidatedName)

	partPaths, err := ConsolidateLogs(r.cfg.ProcessingDir, meta.JobID, consolidatedDest)
	if err != nil {
		r.logger.Printf("job %s: failed consolidating logs: %v", meta.JobID, err)
	}

	artifactNames, artifactPaths := r.collectArtifacts(meta.JobID, jobArtifactsDir)

	if exitCode == 0 && runErr == nil {
		meta.Status = "succeeded"
	} else {
		meta.Status = "failed"
	}
	ec := exitCode
	meta.ExitCode = &ec
	meta.FinishedUTC = finished.Format(time.RFC3339)
	meta.Duration = duration.Round(time.Millisecond).String()
	meta.LogPartsCount = partsCount
	meta.Artifacts = artifactNames
	if err == nil {
		meta.ConsolidatedLog = consolidatedName
	}
	if runErr != nil {
		meta.Error = runErr.Error()
	}

	var completedFiles []string
	if err == nil {
		completedFiles = append(completedFiles, consolidatedDest)
	}

	completedYAMLPath := filepath.Join(r.cfg.CompletedDir, filepath.Base(procYAMLPath))
	if wErr := WriteYAMLAtomic(completedYAMLPath, meta); wErr != nil {
		r.logger.Printf("job %s: failed writing final completed YAML: %v", meta.JobID, wErr)
	} else {
		completedFiles = append(completedFiles, completedYAMLPath)
		if rmErr := RemoveFileWithRetry(procYAMLPath, r.cfg.FileOpMaxRetries, r.cfg.FileOpRetryBackoff); rmErr != nil {
			r.logger.Printf("job %s: failed removing processing YAML %s: %v", meta.JobID, procYAMLPath, rmErr)
		}
	}

	if scriptPath != "" {
		if _, statErr := os.Stat(scriptPath); statErr == nil {
			completedScriptPath := filepath.Join(r.cfg.CompletedDir, filepath.Base(scriptPath))
			if mErr := MoveFileWithRetry(scriptPath, completedScriptPath, r.cfg.FileOpMaxRetries, r.cfg.FileOpRetryBackoff); mErr != nil {
				r.logger.Printf("job %s: failed moving %s to completed/: %v", meta.JobID, scriptPath, mErr)
			} else {
				completedFiles = append(completedFiles, completedScriptPath)
			}
		}
	}

	if err == nil {
		for _, partPath := range partPaths {
			if rmErr := RemoveFileWithRetry(partPath, r.cfg.FileOpMaxRetries, r.cfg.FileOpRetryBackoff); rmErr != nil {
				r.logger.Printf("job %s: failed removing part log %s: %v", meta.JobID, partPath, rmErr)
			}
		}
	}

	r.remoteSync.OnJobCompleted(context.Background(), meta.JobID, completedFiles, artifactPaths)
}

func (r *Runner) finalizeFailedBeforeRun(meta *ProcessingYAML, procYAMLPath, scriptPath string, started time.Time, failErr error) {
	scriptName := meta.CommandScript
	logPath := filepath.Join(r.cfg.CompletedDir, fmt.Sprintf("%s_output.log", meta.JobID))
	finished := time.Now().UTC()

	content := fmt.Sprintf(
		"=== Job Start ===\nJob ID: %s\nInput File: %s\nScript: %s\nShell: %s\nStarted UTC: %s\n=================\n"+
			"[%s] [ERR] %v\n\n"+
			"=== Job End ===\nFinished UTC: %s\nDuration: %s\nExit Code: -1\nError: %v\n%s failed\n",
		meta.JobID, meta.InputFileName, scriptName, meta.Shell, started.Format(time.RFC3339),
		finished.Format(time.RFC3339), failErr,
		finished.Format(time.RFC3339), finished.Sub(started).Round(time.Millisecond), failErr, scriptName,
	)
	var completedFiles []string
	if wErr := writeStringAtomic(logPath, content); wErr != nil {
		r.logger.Printf("job %s: failed writing pre-run failure log: %v", meta.JobID, wErr)
	} else {
		completedFiles = append(completedFiles, logPath)
	}

	ec := -1
	meta.Status = "failed"
	meta.ExitCode = &ec
	meta.FinishedUTC = finished.Format(time.RFC3339)
	meta.Duration = finished.Sub(started).Round(time.Millisecond).String()
	meta.ConsolidatedLog = filepath.Base(logPath)
	meta.Error = failErr.Error()

	completedYAMLPath := filepath.Join(r.cfg.CompletedDir, filepath.Base(procYAMLPath))
	if wErr := WriteYAMLAtomic(completedYAMLPath, meta); wErr != nil {
		r.logger.Printf("job %s: failed writing completed YAML: %v", meta.JobID, wErr)
	} else {
		completedFiles = append(completedFiles, completedYAMLPath)
		_ = RemoveFileWithRetry(procYAMLPath, r.cfg.FileOpMaxRetries, r.cfg.FileOpRetryBackoff)
	}
	if scriptPath != "" {
		if _, err := os.Stat(scriptPath); err == nil {
			completedScriptPath := filepath.Join(r.cfg.CompletedDir, filepath.Base(scriptPath))
			if mErr := MoveFileWithRetry(scriptPath, completedScriptPath, r.cfg.FileOpMaxRetries, r.cfg.FileOpRetryBackoff); mErr == nil {
				completedFiles = append(completedFiles, completedScriptPath)
			}
		}
	}
	r.remoteSync.OnJobCompleted(context.Background(), meta.JobID, completedFiles, nil)
}

func (r *Runner) recordPreExecFailure(jobID, originalFileName, archivedName string, started time.Time, shellHint string, failErr error) {
	resolvedExt, err := r.cfg.ResolveScriptType(shellHint)
	if err != nil || resolvedExt == "" {
		resolvedExt, _ = r.cfg.ResolveScriptType("")
		if resolvedExt == "" {
			resolvedExt = "bat"
		}
	}

	scriptName := fmt.Sprintf("%s_input.%s", jobID, resolvedExt)
	finished := time.Now().UTC()
	ec := -1
	consolidatedName := fmt.Sprintf("%s_output.log", jobID)

	meta := ProcessingYAML{
		InputFileName:   originalFileName,
		CommandScript:   scriptName,
		JobID:           jobID,
		Shell:           resolvedExt,
		Status:          "failed",
		StartedUTC:      started.Format(time.RFC3339),
		FinishedUTC:     finished.Format(time.RFC3339),
		Duration:        finished.Sub(started).Round(time.Millisecond).String(),
		ExitCode:        &ec,
		ArchivedInput:   archivedName,
		ConsolidatedLog: consolidatedName,
		Error:           failErr.Error(),
	}

	logContent := fmt.Sprintf(
		"=== Job Start ===\nJob ID: %s\nInput File: %s\nScript: %s\nStarted UTC: %s\n=================\n"+
			"[%s] [ERR] Input validation failed: %v\n\n"+
			"=== Job End ===\nFinished UTC: %s\nDuration: %s\nExit Code: -1\nError: %v\n%s failed\n",
		jobID, originalFileName, scriptName, started.Format(time.RFC3339),
		finished.Format(time.RFC3339), failErr,
		finished.Format(time.RFC3339), finished.Sub(started).Round(time.Millisecond), failErr, scriptName,
	)

	var completedFiles []string
	logPath := filepath.Join(r.cfg.CompletedDir, consolidatedName)
	if wErr := writeStringAtomic(logPath, logContent); wErr != nil {
		r.logger.Printf("job %s: failed writing validation failure log: %v", jobID, wErr)
	} else {
		completedFiles = append(completedFiles, logPath)
	}
	yamlPath := filepath.Join(r.cfg.CompletedDir, fmt.Sprintf("%s_input.yaml", jobID))
	if wErr := WriteYAMLAtomic(yamlPath, &meta); wErr != nil {
		r.logger.Printf("job %s: failed writing validation failure YAML: %v", jobID, wErr)
	} else {
		completedFiles = append(completedFiles, yamlPath)
	}
	r.remoteSync.OnJobCompleted(context.Background(), jobID, completedFiles, nil)
}

// RecoverOrphanedJobs inspects processing/ on daemon startup and finalizes any
// interrupted jobs as failed in completed/.
func (r *Runner) RecoverOrphanedJobs() error {
	entries, err := os.ReadDir(r.cfg.ProcessingDir)
	if err != nil {
		return fmt.Errorf("read processing dir %q: %w", r.cfg.ProcessingDir, err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, "_input.yaml") {
			continue
		}

		procYAMLPath := filepath.Join(r.cfg.ProcessingDir, name)
		raw, err := os.ReadFile(procYAMLPath)
		if err != nil {
			r.logger.Printf("recovery: failed reading %q: %v", procYAMLPath, err)
			continue
		}

		var meta ProcessingYAML
		if err := yaml.Unmarshal(raw, &meta); err != nil {
			r.logger.Printf("recovery: failed parsing %q: %v", procYAMLPath, err)
			continue
		}

		jobID := meta.JobID
		if jobID == "" {
			jobID = strings.TrimSuffix(name, "_input.yaml")
			meta.JobID = jobID
		}
		scriptName := meta.CommandScript
		if scriptName == "" {
			ext := meta.Shell
			if ext == "" {
				ext, _ = r.cfg.ResolveScriptType("")
			}
			scriptName = fmt.Sprintf("%s_input.%s", jobID, ext)
			meta.CommandScript = scriptName
		}

		finished := time.Now().UTC()
		parts, _ := FindLogParts(r.cfg.ProcessingDir, jobID)
		targetLog := PartLogPath(r.cfg.ProcessingDir, jobID, 1)
		if len(parts) > 0 {
			targetLog = parts[len(parts)-1].path
		}

		appendNote := fmt.Sprintf(
			"\n=== Job End ===\nFinished UTC: %s\nStatus: failed\nError: interrupted by daemon restart\n%s failed (interrupted by daemon restart)\n",
			finished.Format(time.RFC3339), scriptName,
		)
		if f, oErr := os.OpenFile(targetLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); oErr == nil {
			_, _ = f.WriteString(appendNote)
			_ = f.Sync()
			_ = f.Close()
		}

		consolidatedName := fmt.Sprintf("%s_output.log", jobID)
		consolidatedDest := filepath.Join(r.cfg.CompletedDir, consolidatedName)
		partPaths, cErr := ConsolidateLogs(r.cfg.ProcessingDir, jobID, consolidatedDest)
		if cErr != nil {
			r.logger.Printf("recovery: job %s log consolidation failed: %v", jobID, cErr)
		} else {
			meta.ConsolidatedLog = consolidatedName
			meta.LogPartsCount = len(partPaths)
		}

		jobArtifactsDir := filepath.Join(r.cfg.ProcessingDir, jobID+"_artifacts")
		artifactNames, artifactPaths := r.collectArtifacts(jobID, jobArtifactsDir)

		ec := -1
		meta.Status = "failed"
		meta.ExitCode = &ec
		meta.FinishedUTC = finished.Format(time.RFC3339)
		meta.Artifacts = artifactNames
		meta.Error = "interrupted by daemon restart"

		var completedFiles []string
		if cErr == nil {
			completedFiles = append(completedFiles, consolidatedDest)
		}
		completedYAMLPath := filepath.Join(r.cfg.CompletedDir, name)
		if wErr := WriteYAMLAtomic(completedYAMLPath, &meta); wErr == nil {
			completedFiles = append(completedFiles, completedYAMLPath)
			_ = RemoveFileWithRetry(procYAMLPath, r.cfg.FileOpMaxRetries, r.cfg.FileOpRetryBackoff)
		}

		scriptPath := filepath.Join(r.cfg.ProcessingDir, scriptName)
		if _, statErr := os.Stat(scriptPath); statErr == nil {
			completedScriptPath := filepath.Join(r.cfg.CompletedDir, scriptName)
			if mErr := MoveFileWithRetry(scriptPath, completedScriptPath, r.cfg.FileOpMaxRetries, r.cfg.FileOpRetryBackoff); mErr == nil {
				completedFiles = append(completedFiles, completedScriptPath)
			}
		}

		if cErr == nil {
			for _, p := range partPaths {
				_ = RemoveFileWithRetry(p, r.cfg.FileOpMaxRetries, r.cfg.FileOpRetryBackoff)
			}
		}
		r.remoteSync.OnJobCompleted(context.Background(), jobID, completedFiles, artifactPaths)
		r.logger.Printf("recovery: finalized orphaned job %s as failed", jobID)
	}
	return nil
}

func streamPipe(wg *sync.WaitGroup, r io.Reader, stream string, lw *PartLogWriter) {
	defer wg.Done()
	br := bufio.NewReaderSize(r, 32*1024)
	for {
		line, err := br.ReadString('\n')
		if line != "" {
			trimmed := strings.TrimRight(line, "\r\n")
			lw.WriteLine(stream, trimmed)
		}
		if err != nil {
			return
		}
	}
}

func extractExitCode(waitErr error) int {
	if waitErr == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func writeStringAtomic(path, content string) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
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

func buildJobEnv(jobID, jobArtifactsDir string, cfg *config.Config) []string {
	return mergeEnv(os.Environ(), buildJobEnvMap(jobID, jobArtifactsDir, cfg), defaultNonInteractiveEnv(), envCaseInsensitive())
}

func (r *Runner) collectArtifacts(jobID, jobArtifactsDir string) ([]string, []string) {
	if jobArtifactsDir == "" {
		return nil, nil
	}
	info, err := os.Stat(jobArtifactsDir)
	if err != nil || !info.IsDir() {
		return nil, nil
	}
	defer func() {
		_ = os.RemoveAll(jobArtifactsDir)
	}()

	if r.cfg.ArtifactsDir != "" {
		if mkErr := os.MkdirAll(r.cfg.ArtifactsDir, 0o755); mkErr != nil {
			r.logger.Printf("job %s: failed creating artifacts dir %q: %v", jobID, r.cfg.ArtifactsDir, mkErr)
			return nil, nil
		}
	}

	type movedArtifact struct {
		name string
		path string
	}
	var moved []movedArtifact

	walkErr := filepath.WalkDir(jobArtifactsDir, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(jobArtifactsDir, path)
		if relErr != nil {
			rel = filepath.Base(path)
		}
		flat := strings.ReplaceAll(filepath.ToSlash(rel), "/", "_")
		destName := fmt.Sprintf("%s_%s", jobID, flat)
		destPath := filepath.Join(r.cfg.ArtifactsDir, destName)
		if mErr := MoveFileWithRetry(path, destPath, r.cfg.FileOpMaxRetries, r.cfg.FileOpRetryBackoff); mErr != nil {
			r.logger.Printf("job %s: failed moving artifact %q -> %q: %v", jobID, path, destPath, mErr)
			return nil
		}
		moved = append(moved, movedArtifact{name: destName, path: destPath})
		return nil
	})
	if walkErr != nil {
		r.logger.Printf("job %s: failed walking artifacts dir %q: %v", jobID, jobArtifactsDir, walkErr)
	}

	sort.Slice(moved, func(i, j int) bool {
		return moved[i].name < moved[j].name
	})

	names := make([]string, 0, len(moved))
	paths := make([]string, 0, len(moved))
	for _, m := range moved {
		names = append(names, m.name)
		paths = append(paths, m.path)
	}
	return names, paths
}
