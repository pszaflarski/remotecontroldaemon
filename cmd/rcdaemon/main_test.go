package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"remote-control-daemon/internal/daemon"
)

type stubRemoteBackend struct{}

func (stubRemoteBackend) OnProcessingFile(context.Context, string, string)           {}
func (stubRemoteBackend) OnJobCompleted(context.Context, string, []string, []string) {}
func (stubRemoteBackend) Run(context.Context, daemon.RemoteSubmitFunc) error         { return nil }
func (stubRemoteBackend) Close() error                                               { return nil }

func TestInitRemoteWithRetry_SucceedsAfterTransientFailures(t *testing.T) {
	var logBuf bytes.Buffer
	logger := log.New(&logBuf, "", 0)

	attempts := 0
	backend, err := initRemoteWithRetry(
		context.Background(),
		"Google Drive",
		logger,
		5*time.Millisecond,
		20*time.Millisecond,
		func(context.Context) (remoteBackend, error) {
			attempts++
			if attempts < 3 {
				return nil, errors.New("dial tcp: lookup www.googleapis.com: no such host")
			}
			return stubRemoteBackend{}, nil
		},
	)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if backend == nil {
		t.Fatal("expected non-nil backend")
	}
	if attempts != 3 {
		t.Fatalf("expected 3 attempts, got %d", attempts)
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "attempt 1") || !strings.Contains(logs, "attempt 2") {
		t.Fatalf("expected failure attempt logs, got %q", logs)
	}
	if !strings.Contains(logs, "initialized Google Drive sync after 3 attempts") {
		t.Fatalf("expected recovery log line, got %q", logs)
	}
}

func TestInitRemoteWithRetry_RespectsContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := initRemoteWithRetry(
		ctx,
		"Google Drive",
		log.New(&bytes.Buffer{}, "", 0),
		5*time.Second,
		30*time.Second,
		func(context.Context) (remoteBackend, error) {
			return nil, errors.New("network unreachable")
		},
	)
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed >= time.Second {
		t.Fatalf("expected prompt cancellation under 1s, took %s", elapsed)
	}
}
