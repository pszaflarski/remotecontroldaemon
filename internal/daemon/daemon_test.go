package daemon

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"remote-control-daemon/internal/config"
	"remote-control-daemon/internal/job"
)

func newTestDaemonConfig(t *testing.T) *config.Config {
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
		ScriptType:          "bat",
		PollInterval:        50 * time.Millisecond,
		LogRotationInterval: 60 * time.Second,
		LogFlushInterval:    50 * time.Millisecond,
		MaxConcurrentJobs:   5,
		DefaultJobTimeout:   0,
		ShutdownGracePeriod: 5 * time.Second,
	}
	if runtime.GOOS != "windows" {
		cfg.ScriptType = "sh"
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
	return cfg
}

func TestDaemonConcurrentSlowAndFastJobs(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific concurrent bat test")
	}

	cfg := newTestDaemonConfig(t)
	d := New(cfg, log.New(io.Discard, "", 0))

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Run(ctx)
	}()
	defer func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("daemon Run returned error: %v", err)
		}
	}()

	slowYAML := "shell: bat\ncommand: |\n  echo slow start\n  powershell -NoProfile -Command \"Start-Sleep -Milliseconds 1500\"\n  echo slow done\n"
	fastYAML := "shell: bat\ncommand: |\n  echo fast done\n"

	if err := os.WriteFile(filepath.Join(cfg.InboxDir, "a_slow.yaml"), []byte(slowYAML), 0o600); err != nil {
		t.Fatalf("write slow yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfg.InboxDir, "b_fast.yaml"), []byte(fastYAML), 0o600); err != nil {
		t.Fatalf("write fast yaml: %v", err)
	}

	// Wait for fast job to appear in completed/ while slow job is still running in processing/.
	deadline := time.Now().Add(10 * time.Second)
	sawFastDoneWhileSlowActive := false
	for time.Now().Before(deadline) {
		completed := readCompletedMetas(t, cfg.CompletedDir)
		procEntries, _ := os.ReadDir(cfg.ProcessingDir)
		if len(completed) == 1 && completed[0].InputFileName == "b_fast.yaml" && len(procEntries) > 0 {
			sawFastDoneWhileSlowActive = true
			break
		}
		if len(completed) == 2 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	// Wait for both jobs to complete.
	var completed []job.ProcessingYAML
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		completed = readCompletedMetas(t, cfg.CompletedDir)
		if len(completed) == 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	if len(completed) != 2 {
		t.Fatalf("expected 2 completed jobs, got %d", len(completed))
	}
	if !sawFastDoneWhileSlowActive {
		t.Fatalf("expected fast job b_fast.yaml to finish while slow job a_slow.yaml was still in processing/")
	}

	for _, meta := range completed {
		if meta.Status != "succeeded" {
			t.Fatalf("job %s (%s) status = %q, want succeeded (err=%q)", meta.JobID, meta.InputFileName, meta.Status, meta.Error)
		}
	}

	// Ensure inbox and processing are empty and archive has 2 files.
	if inboxEntries, _ := os.ReadDir(cfg.InboxDir); len(inboxEntries) != 0 {
		t.Fatalf("expected inbox empty, got %d", len(inboxEntries))
	}
	if procEntries, _ := os.ReadDir(cfg.ProcessingDir); len(procEntries) != 0 {
		t.Fatalf("expected processing empty, got %d", len(procEntries))
	}
	if archEntries, _ := os.ReadDir(cfg.ArchiveDir); len(archEntries) != 2 {
		t.Fatalf("expected 2 archived files, got %d", len(archEntries))
	}
}

func TestDaemonMalformedYAMLInInbox(t *testing.T) {
	cfg := newTestDaemonConfig(t)
	d := New(cfg, log.New(io.Discard, "", 0))

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Run(ctx)
	}()
	defer func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("daemon Run returned error: %v", err)
		}
	}()

	if err := os.WriteFile(filepath.Join(cfg.InboxDir, "broken.yaml"), []byte(":::not valid yaml[[["), 0o600); err != nil {
		t.Fatalf("write malformed yaml: %v", err)
	}

	var completed []job.ProcessingYAML
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		completed = readCompletedMetas(t, cfg.CompletedDir)
		if len(completed) == 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	if len(completed) != 1 {
		t.Fatalf("expected 1 failed record in completed/, got %d", len(completed))
	}
	if completed[0].Status != "failed" {
		t.Fatalf("status = %q, want failed", completed[0].Status)
	}
	if completed[0].InputFileName != "broken.yaml" {
		t.Fatalf("input file name = %q, want broken.yaml", completed[0].InputFileName)
	}

	logBytes, err := os.ReadFile(filepath.Join(cfg.CompletedDir, completed[0].ConsolidatedLog))
	if err != nil {
		t.Fatalf("read failure log: %v", err)
	}
	if !strings.Contains(string(logBytes), "Input validation failed") {
		t.Fatalf("expected validation failure message in log:\n%s", string(logBytes))
	}

	if inboxEntries, _ := os.ReadDir(cfg.InboxDir); len(inboxEntries) != 0 {
		t.Fatalf("expected inbox empty, got %d", len(inboxEntries))
	}
	if archEntries, _ := os.ReadDir(cfg.ArchiveDir); len(archEntries) != 1 {
		t.Fatalf("expected 1 archived file, got %d", len(archEntries))
	}
}

func TestDaemonInboxSettleDelay(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific settle delay test")
	}

	cfg := newTestDaemonConfig(t)
	cfg.PollInterval = 40 * time.Millisecond
	cfg.InboxSettleDelay = 250 * time.Millisecond
	d := New(cfg, log.New(io.Discard, "", 0))

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Run(ctx)
	}()
	defer func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("daemon Run returned error: %v", err)
		}
	}()

	inboxFile := filepath.Join(cfg.InboxDir, "settled.yaml")
	if err := os.WriteFile(inboxFile, []byte("shell: bat\ncommand: echo settled ok\n"), 0o600); err != nil {
		t.Fatalf("write inbox file: %v", err)
	}

	// Must still be in inbox immediately after creation (before settle delay).
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(inboxFile); err != nil {
		t.Fatalf("expected file to remain in inbox during settle delay, got %v", err)
	}

	// Should be claimed and completed after settle delay passes.
	var completed []job.ProcessingYAML
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		completed = readCompletedMetas(t, cfg.CompletedDir)
		if len(completed) == 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(completed) != 1 || completed[0].Status != "succeeded" {
		t.Fatalf("expected 1 succeeded job after settle delay, got %+v", completed)
	}
}

func TestDaemonSubmitRemoteJob(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific remote submit test")
	}

	cfg := newTestDaemonConfig(t)
	d := New(cfg, log.New(io.Discard, "", 0))

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Run(ctx)
	}()
	defer func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("daemon Run returned error: %v", err)
		}
	}()

	// Allow Run() to initialize jobsCtx.
	time.Sleep(50 * time.Millisecond)

	var assignedID string
	claimed, err := d.SubmitRemoteJob("remote_task.yaml", func(jobID string) ([]byte, error) {
		assignedID = jobID
		return []byte("shell: bat\ncommand: echo remote ok\n"), nil
	})
	if err != nil || !claimed {
		t.Fatalf("SubmitRemoteJob = (%v, %v), want (true, nil)", claimed, err)
	}

	var completed []job.ProcessingYAML
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		completed = readCompletedMetas(t, cfg.CompletedDir)
		if len(completed) == 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(completed) != 1 {
		t.Fatalf("expected 1 completed remote job, got %d", len(completed))
	}
	if completed[0].JobID != assignedID || completed[0].Status != "succeeded" {
		t.Fatalf("unexpected completed remote job: %+v", completed[0])
	}
	if _, err := os.Stat(filepath.Join(cfg.ArchiveDir, assignedID+"_remote_task.yaml")); err != nil {
		t.Fatalf("expected archived remote yaml: %v", err)
	}
}

func TestDaemonSkipsBlankLocalFileUntilPopulated(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific blank file skip test")
	}

	cfg := newTestDaemonConfig(t)
	cfg.PollInterval = 40 * time.Millisecond
	d := New(cfg, log.New(io.Discard, "", 0))

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Run(ctx)
	}()
	defer func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("daemon Run returned error: %v", err)
		}
	}()

	emptyFile := filepath.Join(cfg.InboxDir, "empty.yaml")
	wsFile := filepath.Join(cfg.InboxDir, "whitespace.yaml")
	if err := os.WriteFile(emptyFile, nil, 0o600); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	if err := os.WriteFile(wsFile, []byte("   \r\n\t \n"), 0o600); err != nil {
		t.Fatalf("write whitespace file: %v", err)
	}

	time.Sleep(250 * time.Millisecond)
	if _, err := os.Stat(emptyFile); err != nil {
		t.Fatalf("expected empty.yaml left untouched in inbox: %v", err)
	}
	if _, err := os.Stat(wsFile); err != nil {
		t.Fatalf("expected whitespace.yaml left untouched in inbox: %v", err)
	}
	if comp := readCompletedMetas(t, cfg.CompletedDir); len(comp) != 0 {
		t.Fatalf("expected 0 completed jobs while files are blank, got %d", len(comp))
	}

	// Now populate whitespace.yaml and confirm it is claimed and executed.
	if err := os.WriteFile(wsFile, []byte("shell: bat\ncommand: echo populated\n"), 0o600); err != nil {
		t.Fatalf("populate whitespace.yaml: %v", err)
	}

	var completed []job.ProcessingYAML
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		completed = readCompletedMetas(t, cfg.CompletedDir)
		if len(completed) == 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(completed) != 1 || completed[0].Status != "succeeded" || completed[0].InputFileName != "whitespace.yaml" {
		t.Fatalf("expected whitespace.yaml to succeed once populated, got %+v", completed)
	}
	// empty.yaml must still be untouched in inbox.
	if _, err := os.Stat(emptyFile); err != nil {
		t.Fatalf("expected empty.yaml still untouched in inbox: %v", err)
	}
}

func TestDaemonEmergencyStopLocalFolderKillsRunningJobAndResumes(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific emergency STOP test")
	}

	cfg := newTestDaemonConfig(t)
	cfg.PollInterval = 40 * time.Millisecond
	d := New(cfg, log.New(io.Discard, "", 0))

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Run(ctx)
	}()
	defer func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("daemon Run returned error: %v", err)
		}
	}()

	slowYAML := "shell: bat\ncommand: |\n  echo started\n  powershell -NoProfile -Command \"Start-Sleep -Seconds 30\"\n  echo should_not_finish\n"
	if err := os.WriteFile(filepath.Join(cfg.InboxDir, "slow.yaml"), []byte(slowYAML), 0o600); err != nil {
		t.Fatalf("write slow yaml: %v", err)
	}

	// Wait until slow job is actively running in processing/.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(cfg.ProcessingDir)
		if len(entries) > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Create local STOP folder in MessagingDir (root).
	stopDir := filepath.Join(cfg.MessagingDir, "STOP")
	if err := os.MkdirAll(stopDir, 0o755); err != nil {
		t.Fatalf("mkdir STOP: %v", err)
	}

	// Running job must terminate promptly with ErrEmergencyStop.
	var completed []job.ProcessingYAML
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		completed = readCompletedMetas(t, cfg.CompletedDir)
		if len(completed) == 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(completed) != 1 {
		t.Fatalf("expected 1 halted job in completed/, got %d", len(completed))
	}
	if completed[0].Status != "failed" || !strings.Contains(completed[0].Error, job.ErrEmergencyStop.Error()) {
		t.Fatalf("expected failed status with emergency STOP error, got %+v", completed[0])
	}
	if !d.IsEmergencyStopped() {
		t.Fatal("expected IsEmergencyStopped() == true while STOP folder exists")
	}

	// Drop a new job while STOP exists; it must NOT be claimed.
	queuedPath := filepath.Join(cfg.InboxDir, "after_stop.yaml")
	if err := os.WriteFile(queuedPath, []byte("shell: bat\ncommand: echo resumed\n"), 0o600); err != nil {
		t.Fatalf("write after_stop.yaml: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	if _, err := os.Stat(queuedPath); err != nil {
		t.Fatalf("expected after_stop.yaml to remain unclaimed in inbox while STOP exists: %v", err)
	}
	if len(readCompletedMetas(t, cfg.CompletedDir)) != 1 {
		t.Fatal("expected no new completed jobs while STOP exists")
	}

	// Remove STOP folder (simulating user action); queued job must now claim and succeed.
	if err := os.RemoveAll(stopDir); err != nil {
		t.Fatalf("remove STOP: %v", err)
	}

	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		completed = readCompletedMetas(t, cfg.CompletedDir)
		if len(completed) == 2 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(completed) != 2 {
		t.Fatalf("expected 2 completed jobs after removing STOP, got %d", len(completed))
	}
	foundResumed := false
	for _, m := range completed {
		if m.InputFileName == "after_stop.yaml" {
			foundResumed = true
			if m.Status != "succeeded" {
				t.Fatalf("expected after_stop.yaml to succeed, got %+v", m)
			}
		}
	}
	if !foundResumed {
		t.Fatal("after_stop.yaml not found in completed jobs")
	}
}

func TestDaemonRemoteEmergencyStop(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific remote emergency STOP test")
	}

	cfg := newTestDaemonConfig(t)
	d := New(cfg, log.New(io.Discard, "", 0))

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Run(ctx)
	}()
	defer func() {
		cancel()
		if err := <-errCh; err != nil {
			t.Errorf("daemon Run returned error: %v", err)
		}
	}()

	time.Sleep(50 * time.Millisecond)

	claimed, err := d.SubmitRemoteJob("slow_remote.yaml", func(jobID string) ([]byte, error) {
		return []byte("shell: bat\ncommand: |\n  powershell -NoProfile -Command \"Start-Sleep -Seconds 30\"\n"), nil
	})
	if err != nil || !claimed {
		t.Fatalf("SubmitRemoteJob = (%v, %v), want (true, nil)", claimed, err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(cfg.ProcessingDir)
		if len(entries) > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	d.SetRemoteEmergencyStop(true)

	// New remote submissions must be rejected with ErrEmergencyStop.
	fetchCalled := false
	claimed, err = d.SubmitRemoteJob("blocked_remote.yaml", func(jobID string) ([]byte, error) {
		fetchCalled = true
		return []byte("shell: bat\ncommand: echo blocked\n"), nil
	})
	if claimed || !errors.Is(err, job.ErrEmergencyStop) {
		t.Fatalf("SubmitRemoteJob while stopped = (%v, %v), want (false, ErrEmergencyStop)", claimed, err)
	}
	if fetchCalled {
		t.Fatal("fetchAndArchiveRemote should not be called when emergency STOP is active")
	}

	// Wait for running remote job to terminate.
	var completed []job.ProcessingYAML
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		completed = readCompletedMetas(t, cfg.CompletedDir)
		if len(completed) == 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(completed) != 1 || completed[0].Status != "failed" || !strings.Contains(completed[0].Error, job.ErrEmergencyStop.Error()) {
		t.Fatalf("expected halted remote job in completed/, got %+v", completed)
	}

	// Clear remote STOP and verify new remote jobs can run again.
	d.SetRemoteEmergencyStop(false)
	claimed, err = d.SubmitRemoteJob("resumed_remote.yaml", func(jobID string) ([]byte, error) {
		return []byte("shell: bat\ncommand: echo ok\n"), nil
	})
	if err != nil || !claimed {
		t.Fatalf("SubmitRemoteJob after clear = (%v, %v), want (true, nil)", claimed, err)
	}

	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		completed = readCompletedMetas(t, cfg.CompletedDir)
		if len(completed) == 2 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if len(completed) != 2 {
		t.Fatalf("expected 2 completed jobs after remote resume, got %d", len(completed))
	}
}

func readCompletedMetas(t *testing.T, completedDir string) []job.ProcessingYAML {
	t.Helper()
	entries, err := os.ReadDir(completedDir)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", completedDir, err)
	}
	var out []job.ProcessingYAML
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "_input.yaml") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(completedDir, e.Name()))
		if err != nil {
			continue
		}
		var m job.ProcessingYAML
		if err := yaml.Unmarshal(raw, &m); err != nil {
			continue
		}
		out = append(out, m)
	}
	return out
}
