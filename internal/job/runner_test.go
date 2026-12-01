package job

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"remote-control-daemon/internal/config"
)

func newTestConfig(t *testing.T, scriptType string) *config.Config {
	t.Helper()
	base := t.TempDir()
	cfg := &config.Config{
		BaseDir:             base,
		MessagingDir:        filepath.Join(base, "messaging"),
		InboxDir:            filepath.Join(base, "messaging", "inbox"),
		ProcessingDir:       filepath.Join(base, "messaging", "processing"),
		CompletedDir:        filepath.Join(base, "messaging", "completed"),
		ArchiveDir:          filepath.Join(base, "messaging", "archive"),
		ArtifactsDir:        filepath.Join(base, "messaging", "artifacts"),
		ScriptType:          scriptType,
		PollInterval:        50 * time.Millisecond,
		LogRotationInterval: 60 * time.Second,
		LogFlushInterval:    50 * time.Millisecond,
		MaxConcurrentJobs:   5,
		DefaultJobTimeout:   0,
		ShutdownGracePeriod: 5 * time.Second,
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	return cfg
}

func discardLogger() *log.Logger {
	return log.New(io.Discard, "", 0)
}

func TestRunnerSuccessPS1(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific PowerShell test")
	}

	cfg := newTestConfig(t, "ps1")
	idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
	runner := NewRunner(cfg, idGen, discardLogger())

	jobID := idGen.Next()
	origName := "hello_ps1.yaml"
	archivedPath := filepath.Join(cfg.ArchiveDir, jobID+"_"+origName)
	inputContent := "command: |\n  Write-Output 'hello from ps1'\n  Write-Output 'line two & % ^ !'\n"
	if err := os.WriteFile(archivedPath, []byte(inputContent), 0o600); err != nil {
		t.Fatalf("write archived input: %v", err)
	}

	runner.ExecuteClaimedFile(context.Background(), jobID, origName, archivedPath)

	// processing/ must be empty after completion.
	procEntries, err := os.ReadDir(cfg.ProcessingDir)
	if err != nil {
		t.Fatalf("ReadDir processing: %v", err)
	}
	if len(procEntries) != 0 {
		t.Fatalf("expected processing/ empty, got %d files", len(procEntries))
	}

	// Verify completed/{jobID}_input.yaml
	compYAMLPath := filepath.Join(cfg.CompletedDir, jobID+"_input.yaml")
	rawMeta, err := os.ReadFile(compYAMLPath)
	if err != nil {
		t.Fatalf("read completed yaml: %v", err)
	}
	var meta ProcessingYAML
	if err := yaml.Unmarshal(rawMeta, &meta); err != nil {
		t.Fatalf("unmarshal completed yaml: %v", err)
	}
	if meta.InputFileName != origName {
		t.Fatalf("input file name = %q, want %q", meta.InputFileName, origName)
	}
	wantScript := jobID + "_input.ps1"
	if meta.CommandScript != wantScript {
		t.Fatalf("command script = %q, want %q", meta.CommandScript, wantScript)
	}
	if meta.Status != "succeeded" {
		t.Fatalf("status = %q, want succeeded (error=%q)", meta.Status, meta.Error)
	}
	if meta.ExitCode == nil || *meta.ExitCode != 0 {
		t.Fatalf("exit_code = %v, want 0", meta.ExitCode)
	}

	// Verify script exists in completed/.
	if _, err := os.Stat(filepath.Join(cfg.CompletedDir, wantScript)); err != nil {
		t.Fatalf("expected script in completed/: %v", err)
	}

	// Verify consolidated log content and exact required footer.
	logBytes, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_output.log"))
	if err != nil {
		t.Fatalf("read consolidated log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "hello from ps1") || !strings.Contains(logText, "line two & % ^ !") {
		t.Fatalf("log missing expected stdout:\n%s", logText)
	}
	if !strings.HasSuffix(strings.TrimSpace(logText), wantScript+" ended successfully") {
		t.Fatalf("log does not end with expected success line:\n%s", logText)
	}
}

func TestRunnerSuccessBatWithSpecialChars(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific batch test")
	}

	cfg := newTestConfig(t, "ps1")
	idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
	runner := NewRunner(cfg, idGen, discardLogger())

	jobID := idGen.Next()
	origName := "hello_bat.yaml"
	archivedPath := filepath.Join(cfg.ArchiveDir, jobID+"_"+origName)
	inputContent := "shell: bat\ncommand: |\n  echo hello from bat\n  echo quotes \"inside\" and path C:\\Windows\n"
	if err := os.WriteFile(archivedPath, []byte(inputContent), 0o600); err != nil {
		t.Fatalf("write archived input: %v", err)
	}

	runner.ExecuteClaimedFile(context.Background(), jobID, origName, archivedPath)

	compYAMLPath := filepath.Join(cfg.CompletedDir, jobID+"_input.yaml")
	rawMeta, err := os.ReadFile(compYAMLPath)
	if err != nil {
		t.Fatalf("read completed yaml: %v", err)
	}
	var meta ProcessingYAML
	if err := yaml.Unmarshal(rawMeta, &meta); err != nil {
		t.Fatalf("unmarshal completed yaml: %v", err)
	}
	wantScript := jobID + "_input.bat"
	if meta.CommandScript != wantScript {
		t.Fatalf("command script = %q, want %q", meta.CommandScript, wantScript)
	}
	if meta.Status != "succeeded" {
		t.Fatalf("status = %q, want succeeded (error=%q)", meta.Status, meta.Error)
	}

	logBytes, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_output.log"))
	if err != nil {
		t.Fatalf("read consolidated log: %v", err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "hello from bat") {
		t.Fatalf("log missing bat output:\n%s", logText)
	}
	if !strings.HasSuffix(strings.TrimSpace(logText), wantScript+" ended successfully") {
		t.Fatalf("log does not end with expected success line:\n%s", logText)
	}
}

func TestRunnerFailuresCaptureStderrAndExitCode(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific failure test")
	}

	cases := []struct {
		name     string
		yamlBody string
		wantExt  string
		wantText string
		wantCode int
	}{
		{
			name:     "ps1 throw error",
			yamlBody: "shell: ps1\ncommand: |\n  [Console]::Error.WriteLine('ps1 stderr detail')\n  throw 'boom from ps1'\n",
			wantExt:  "ps1",
			wantText: "ps1 stderr detail",
			wantCode: 1,
		},
		{
			name:     "bat non-zero exit",
			yamlBody: "shell: bat\ncommand: |\n  echo bat stderr detail 1>&2\n  exit /b 42\n",
			wantExt:  "bat",
			wantText: "bat stderr detail",
			wantCode: 42,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newTestConfig(t, "auto")
			idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
			runner := NewRunner(cfg, idGen, discardLogger())

			jobID := idGen.Next()
			origName := "fail_case.yaml"
			archivedPath := filepath.Join(cfg.ArchiveDir, jobID+"_"+origName)
			if err := os.WriteFile(archivedPath, []byte(tc.yamlBody), 0o600); err != nil {
				t.Fatalf("write input: %v", err)
			}

			runner.ExecuteClaimedFile(context.Background(), jobID, origName, archivedPath)

			rawMeta, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_input.yaml"))
			if err != nil {
				t.Fatalf("read completed yaml: %v", err)
			}
			var meta ProcessingYAML
			if err := yaml.Unmarshal(rawMeta, &meta); err != nil {
				t.Fatalf("unmarshal yaml: %v", err)
			}
			if meta.Status != "failed" {
				t.Fatalf("status = %q, want failed", meta.Status)
			}
			if meta.ExitCode == nil || *meta.ExitCode != tc.wantCode {
				t.Fatalf("exit_code = %v, want %d", meta.ExitCode, tc.wantCode)
			}

			logBytes, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_output.log"))
			if err != nil {
				t.Fatalf("read log: %v", err)
			}
			logText := string(logBytes)
			if !strings.Contains(logText, tc.wantText) {
				t.Fatalf("log missing stderr text %q:\n%s", tc.wantText, logText)
			}
			wantFooter := fmt.Sprintf("%s_input.%s failed", jobID, tc.wantExt)
			if !strings.HasSuffix(strings.TrimSpace(logText), wantFooter) {
				t.Fatalf("log does not end with %q:\n%s", wantFooter, logText)
			}
		})
	}
}

func TestRunnerTimeSlicedRotationAndEmptyIntervalMarker(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific rotation test")
	}

	cfg := newTestConfig(t, "bat")
	cfg.LogRotationInterval = 250 * time.Millisecond
	cfg.LogFlushInterval = 50 * time.Millisecond

	idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
	runner := NewRunner(cfg, idGen, discardLogger())

	jobID := idGen.Next()
	origName := "rotate_job.yaml"
	archivedPath := filepath.Join(cfg.ArchiveDir, jobID+"_"+origName)
	// Print initial output, wait silently ~800ms across multiple 250ms slices, print final output.
	inputContent := "shell: bat\ncommand: |\n  echo first part line\n  powershell -NoProfile -Command \"Start-Sleep -Milliseconds 850\"\n  echo final part line\n"
	if err := os.WriteFile(archivedPath, []byte(inputContent), 0o600); err != nil {
		t.Fatalf("write input: %v", err)
	}

	runner.ExecuteClaimedFile(context.Background(), jobID, origName, archivedPath)

	// Verify all part logs were removed from processing/.
	procEntries, err := os.ReadDir(cfg.ProcessingDir)
	if err != nil {
		t.Fatalf("ReadDir processing: %v", err)
	}
	if len(procEntries) != 0 {
		t.Fatalf("expected processing/ empty after consolidation, got %d files", len(procEntries))
	}

	rawMeta, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_input.yaml"))
	if err != nil {
		t.Fatalf("read completed yaml: %v", err)
	}
	var meta ProcessingYAML
	if err := yaml.Unmarshal(rawMeta, &meta); err != nil {
		t.Fatalf("unmarshal yaml: %v", err)
	}
	if meta.Status != "succeeded" {
		t.Fatalf("status = %q, want succeeded (error=%q)", meta.Status, meta.Error)
	}
	if meta.LogPartsCount < 3 {
		t.Fatalf("LogPartsCount = %d, want >= 3", meta.LogPartsCount)
	}

	logBytes, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_output.log"))
	if err != nil {
		t.Fatalf("read consolidated log: %v", err)
	}
	logText := string(logBytes)

	if !strings.Contains(logText, "No output during this interval") {
		t.Fatalf("expected silent-interval marker in consolidated log:\n%s", logText)
	}
	p1 := strings.Index(logText, "--- [part 1:")
	p2 := strings.Index(logText, "--- [part 2:")
	p3 := strings.Index(logText, "--- [part 3:")
	if p1 == -1 || p2 == -1 || p3 == -1 || !(p1 < p2 && p2 < p3) {
		t.Fatalf("expected ordered part headers in consolidated log (p1=%d p2=%d p3=%d):\n%s", p1, p2, p3, logText)
	}
}

func TestConsolidateLogsNumericOrder(t *testing.T) {
	dir := t.TempDir()
	jobID := "20261130T180501Z"
	for _, n := range []int{1, 2, 10} {
		p := PartLogPath(dir, jobID, n)
		if err := os.WriteFile(p, []byte(fmt.Sprintf("content-%d\n", n)), 0o600); err != nil {
			t.Fatalf("write part %d: %v", n, err)
		}
	}

	dest := filepath.Join(t.TempDir(), jobID+"_output.log")
	parts, err := ConsolidateLogs(dir, jobID, dest)
	if err != nil {
		t.Fatalf("ConsolidateLogs: %v", err)
	}
	if len(parts) != 3 {
		t.Fatalf("len(parts) = %d, want 3", len(parts))
	}

	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read consolidated: %v", err)
	}
	text := string(raw)
	i1 := strings.Index(text, "content-1\n")
	i2 := strings.Index(text, "content-2\n")
	i10 := strings.Index(text, "content-10\n")
	if !(i1 >= 0 && i1 < i2 && i2 < i10) {
		t.Fatalf("parts not consolidated in numeric order: %s", text)
	}
}

func TestRunnerRecoverOrphanedJobs(t *testing.T) {
	cfg := newTestConfig(t, "auto")
	idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
	runner := NewRunner(cfg, idGen, discardLogger())

	jobID := "20261130T120000Z"
	scriptName := jobID + "_input.ps1"
	procYAML := filepath.Join(cfg.ProcessingDir, jobID+"_input.yaml")
	scriptPath := filepath.Join(cfg.ProcessingDir, scriptName)
	part1 := PartLogPath(cfg.ProcessingDir, jobID, 1)

	meta := ProcessingYAML{
		InputFileName: "orphan.yaml",
		CommandScript: scriptName,
		JobID:         jobID,
		Shell:         "ps1",
		Status:        "running",
		StartedUTC:    "2026-11-30T12:00:00Z",
	}
	if err := WriteYAMLAtomic(procYAML, &meta); err != nil {
		t.Fatalf("WriteYAMLAtomic: %v", err)
	}
	if err := os.WriteFile(scriptPath, []byte("Write-Output 'orphan'\n"), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}
	if err := os.WriteFile(part1, []byte("=== Job Start ===\n[2026-11-30T12:00:01Z] [OUT] partial output\n"), 0o600); err != nil {
		t.Fatalf("write part1: %v", err)
	}

	if err := runner.RecoverOrphanedJobs(); err != nil {
		t.Fatalf("RecoverOrphanedJobs: %v", err)
	}

	procEntries, err := os.ReadDir(cfg.ProcessingDir)
	if err != nil {
		t.Fatalf("ReadDir processing: %v", err)
	}
	if len(procEntries) != 0 {
		t.Fatalf("expected processing/ empty after recovery, got %d items", len(procEntries))
	}

	rawMeta, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_input.yaml"))
	if err != nil {
		t.Fatalf("read recovered yaml: %v", err)
	}
	var recovered ProcessingYAML
	if err := yaml.Unmarshal(rawMeta, &recovered); err != nil {
		t.Fatalf("unmarshal recovered yaml: %v", err)
	}
	if recovered.Status != "failed" {
		t.Fatalf("recovered status = %q, want failed", recovered.Status)
	}

	logBytes, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_output.log"))
	if err != nil {
		t.Fatalf("read recovered log: %v", err)
	}
	if !strings.Contains(string(logBytes), scriptName+" failed (interrupted by daemon restart)") {
		t.Fatalf("recovered log missing restart failure footer:\n%s", string(logBytes))
	}
}

func TestRetryFileOp(t *testing.T) {
	attempts := 0
	err := RetryFileOp(3, 5*time.Millisecond, func() error {
		attempts++
		if attempts < 3 {
			return errors.New("transient sharing violation")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected RetryFileOp to succeed, got %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}

	failAttempts := 0
	err = RetryFileOp(2, 5*time.Millisecond, func() error {
		failAttempts++
		return errors.New("persistent error")
	})
	if err == nil {
		t.Fatal("expected error after exhausting retries")
	}
	if failAttempts != 3 {
		t.Fatalf("failAttempts = %d, want 3 (1 initial + 2 retries)", failAttempts)
	}
}

type recordingRemoteSync struct {
	mu        sync.Mutex
	events    []string
	completed []string
	artifacts []string
}

func (r *recordingRemoteSync) OnProcessingFile(_ context.Context, jobID, localPath string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "proc:"+filepath.Base(localPath))
}

func (r *recordingRemoteSync) OnJobCompleted(_ context.Context, jobID string, completedFiles, artifactFiles []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "done:"+jobID)
	for _, p := range completedFiles {
		r.completed = append(r.completed, filepath.Base(p))
	}
	for _, p := range artifactFiles {
		r.artifacts = append(r.artifacts, filepath.Base(p))
	}
}

func TestRunnerRemoteSyncHookOrdering(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific RemoteSync hook test")
	}

	cfg := newTestConfig(t, "bat")
	cfg.LogRotationInterval = 200 * time.Millisecond
	cfg.LogFlushInterval = 50 * time.Millisecond

	idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
	runner := NewRunner(cfg, idGen, discardLogger())
	rec := &recordingRemoteSync{}
	runner.SetRemoteSync(rec)

	jobID := idGen.Next()
	origName := "sync_hooks.yaml"
	archivedPath := filepath.Join(cfg.ArchiveDir, jobID+"_"+origName)
	inputContent := "shell: bat\ncommand: |\n  echo first\n  powershell -NoProfile -Command \"Start-Sleep -Milliseconds 500\"\n  echo second\n"
	if err := os.WriteFile(archivedPath, []byte(inputContent), 0o600); err != nil {
		t.Fatalf("write input: %v", err)
	}

	runner.ExecuteClaimedFile(context.Background(), jobID, origName, archivedPath)

	rec.mu.Lock()
	defer rec.mu.Unlock()

	if len(rec.events) < 4 {
		t.Fatalf("expected at least 4 sync events (yaml, script, part1, done), got %v", rec.events)
	}
	if rec.events[0] != "proc:"+jobID+"_input.yaml" {
		t.Fatalf("first event = %q, want proc yaml", rec.events[0])
	}
	if rec.events[1] != "proc:"+jobID+"_input.bat" {
		t.Fatalf("second event = %q, want proc script", rec.events[1])
	}
	sawPart1 := false
	for _, ev := range rec.events {
		if ev == "proc:"+jobID+"_output_part1.log" {
			sawPart1 = true
		}
	}
	if !sawPart1 {
		t.Fatalf("expected rotated part1 event in %v", rec.events)
	}
	if rec.events[len(rec.events)-1] != "done:"+jobID {
		t.Fatalf("last event = %q, want done:%s", rec.events[len(rec.events)-1], jobID)
	}
	if len(rec.completed) != 3 {
		t.Fatalf("expected 3 completed files, got %v", rec.completed)
	}
}

type slowHandleHoldingSync struct {
	wg sync.WaitGroup
}

func (s *slowHandleHoldingSync) OnProcessingFile(_ context.Context, _ string, localPath string) {
	if !strings.HasSuffix(localPath, "_input.yaml") {
		return
	}
	f, err := os.Open(localPath)
	if err != nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		time.Sleep(300 * time.Millisecond)
		_ = f.Close()
	}()
}

func (s *slowHandleHoldingSync) OnJobCompleted(context.Context, string, []string, []string) {}

func TestRunnerSlowRemoteSyncOpenHandleDoesNotLeaveStaleStatus(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific open-handle race regression test")
	}

	cfg := newTestConfig(t, "bat")
	cfg.FileOpMaxRetries = 6
	cfg.FileOpRetryBackoff = 100 * time.Millisecond

	idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
	runner := NewRunner(cfg, idGen, discardLogger())
	slowSync := &slowHandleHoldingSync{}
	runner.SetRemoteSync(slowSync)

	jobID := idGen.Next()
	origName := "fast_race.yaml"
	archivedPath := filepath.Join(cfg.ArchiveDir, jobID+"_"+origName)
	if err := os.WriteFile(archivedPath, []byte("shell: bat\ncommand: echo fast race\n"), 0o600); err != nil {
		t.Fatalf("write input: %v", err)
	}

	runner.ExecuteClaimedFile(context.Background(), jobID, origName, archivedPath)
	slowSync.wg.Wait()

	rawMeta, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_input.yaml"))
	if err != nil {
		t.Fatalf("read completed yaml: %v", err)
	}
	var meta ProcessingYAML
	if err := yaml.Unmarshal(rawMeta, &meta); err != nil {
		t.Fatalf("unmarshal completed yaml: %v", err)
	}
	if meta.Status != "succeeded" {
		t.Fatalf("status = %q, want succeeded", meta.Status)
	}
	if meta.ExitCode == nil || *meta.ExitCode != 0 {
		t.Fatalf("exit_code = %v, want 0", meta.ExitCode)
	}
	if meta.FinishedUTC == "" || meta.ConsolidatedLog == "" {
		t.Fatalf("missing final metadata fields: %+v", meta)
	}

	procEntries, err := os.ReadDir(cfg.ProcessingDir)
	if err != nil {
		t.Fatalf("ReadDir processing: %v", err)
	}
	if len(procEntries) != 0 {
		t.Fatalf("expected processing/ empty, got %d items", len(procEntries))
	}
}

func TestRunnerCollectsJobArtifacts(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific artifact collection test")
	}

	cfg := newTestConfig(t, "ps1")
	idGen := NewIDGenerator(cfg.ProcessingDir, cfg.CompletedDir, cfg.ArchiveDir)
	runner := NewRunner(cfg, idGen, discardLogger())
	rec := &recordingRemoteSync{}
	runner.SetRemoteSync(rec)

	jobID := idGen.Next()
	origName := "with_artifact.yaml"
	archivedPath := filepath.Join(cfg.ArchiveDir, jobID+"_"+origName)
	inputContent := "command: |\n  Set-Content -Path (Join-Path $env:RC_ARTIFACTS_DIR 'evidence.txt') -Value 'proof'\n  Write-Output 'done'\n"
	if err := os.WriteFile(archivedPath, []byte(inputContent), 0o600); err != nil {
		t.Fatalf("write input: %v", err)
	}

	runner.ExecuteClaimedFile(context.Background(), jobID, origName, archivedPath)

	wantArtifact := jobID + "_evidence.txt"
	artifactBytes, err := os.ReadFile(filepath.Join(cfg.ArtifactsDir, wantArtifact))
	if err != nil {
		t.Fatalf("expected artifact %q in artifacts/: %v", wantArtifact, err)
	}
	if !strings.Contains(string(artifactBytes), "proof") {
		t.Fatalf("unexpected artifact content: %q", string(artifactBytes))
	}

	rawMeta, err := os.ReadFile(filepath.Join(cfg.CompletedDir, jobID+"_input.yaml"))
	if err != nil {
		t.Fatalf("read completed yaml: %v", err)
	}
	var meta ProcessingYAML
	if err := yaml.Unmarshal(rawMeta, &meta); err != nil {
		t.Fatalf("unmarshal yaml: %v", err)
	}
	if len(meta.Artifacts) != 1 || meta.Artifacts[0] != wantArtifact {
		t.Fatalf("meta.Artifacts = %v, want [%s]", meta.Artifacts, wantArtifact)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.artifacts) != 1 || rec.artifacts[0] != wantArtifact {
		t.Fatalf("RemoteSync artifacts = %v, want [%s]", rec.artifacts, wantArtifact)
	}

	if procEntries, _ := os.ReadDir(cfg.ProcessingDir); len(procEntries) != 0 {
		t.Fatalf("expected processing/ empty after artifact cleanup, got %d items", len(procEntries))
	}
}
