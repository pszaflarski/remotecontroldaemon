package daemon

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestDaemonStagedUpdateWaitsForActiveJobsThenRequestsRestart(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific bat test")
	}

	cfg := newTestDaemonConfig(t)
	cfg.PollInterval = 40 * time.Millisecond
	d := New(cfg, log.New(io.Discard, "", 0))

	var staged atomic.Bool
	d.SetUpdateCheck(staged.Load)

	errCh := make(chan error, 1)
	go func() { errCh <- d.Run(context.Background()) }()

	slowYAML := "shell: bat\ncommand: |\n  powershell -NoProfile -Command \"Start-Sleep -Milliseconds 1500\"\n  echo slow done\n"
	if err := os.WriteFile(filepath.Join(cfg.InboxDir, "slow.yaml"), []byte(slowYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && d.activeJobs.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if d.activeJobs.Load() == 0 {
		t.Fatal("slow job never started")
	}

	// Stage an update while the slow job runs, then queue another job.
	staged.Store(true)
	time.Sleep(100 * time.Millisecond)
	queued := filepath.Join(cfg.InboxDir, "queued.yaml")
	if err := os.WriteFile(queued, []byte("shell: bat\ncommand: echo queued\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Remote submissions are deferred (not errors) while the update is pending.
	claimed, err := d.SubmitRemoteJob("remote.yaml", func(string) ([]byte, error) {
		t.Fatal("fetch must not be called while update is pending")
		return nil, nil
	})
	if claimed || err != nil {
		t.Fatalf("SubmitRemoteJob while update pending = (%v, %v), want (false, nil)", claimed, err)
	}

	select {
	case err := <-errCh:
		t.Fatalf("Run returned early (%v) while a job was still running", err)
	case <-time.After(500 * time.Millisecond):
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, ErrRestartRequested) {
			t.Fatalf("Run returned %v, want ErrRestartRequested", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not request restart after active jobs finished")
	}

	completed := readCompletedMetas(t, cfg.CompletedDir)
	if len(completed) != 1 || completed[0].InputFileName != "slow.yaml" || completed[0].Status != "succeeded" {
		t.Fatalf("expected only slow.yaml to complete successfully, got %+v", completed)
	}
	if _, err := os.Stat(queued); err != nil {
		t.Fatalf("queued.yaml should remain in inbox for after the restart: %v", err)
	}
}
