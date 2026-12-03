package selfupdate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func okValidator(context.Context, string, string) (string, error) { return "v-test", nil }

func TestStageAndApply(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "rcdaemon.exe")
	cand := filepath.Join(dir, "build", "rcdaemon-new.exe")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Dir(cand), 0o755)
	if err := os.WriteFile(cand, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}

	if Pending(exe) {
		t.Fatal("expected no pending update initially")
	}
	ver, err := Stage(context.Background(), cand, exe, "", okValidator)
	if err != nil || ver != "v-test" {
		t.Fatalf("Stage = (%q, %v)", ver, err)
	}
	if !Pending(exe) {
		t.Fatal("expected pending update after Stage")
	}

	if err := Apply(exe); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new" {
		t.Fatalf("exe content = %q, want new", b)
	}
	if b, _ := os.ReadFile(BackupPath(exe)); string(b) != "old" {
		t.Fatalf("backup content = %q, want old", b)
	}
	if Pending(exe) {
		t.Fatal("expected no pending update after Apply")
	}
}

func TestStageRejectsBadCandidates(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "rcdaemon.exe")
	_ = os.WriteFile(exe, []byte("old"), 0o755)

	if _, err := Stage(context.Background(), exe, exe, "", okValidator); err == nil {
		t.Fatal("expected error staging the running executable itself")
	}
	if _, err := Stage(context.Background(), filepath.Join(dir, "missing.exe"), exe, "", okValidator); err == nil {
		t.Fatal("expected error for missing candidate")
	}

	cand := filepath.Join(dir, "bad.exe")
	_ = os.WriteFile(cand, []byte("bad"), 0o755)
	failing := func(context.Context, string, string) (string, error) { return "", errors.New("boom") }
	if _, err := Stage(context.Background(), cand, exe, "", failing); err == nil {
		t.Fatal("expected validation error")
	}
	if Pending(exe) {
		t.Fatal("failed validation must not leave a staged update")
	}
}

func TestApplyWithoutStagedUpdateFails(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "rcdaemon.exe")
	_ = os.WriteFile(exe, []byte("old"), 0o755)
	if err := Apply(exe); err == nil {
		t.Fatal("expected error applying with nothing staged")
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatal("exe must be untouched")
	}
}
