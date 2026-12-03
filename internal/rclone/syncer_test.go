package rclone

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"remote-control-daemon/internal/config"
)

type fakeRcloneRunner struct {
	mu      sync.Mutex
	dirs    map[string]bool
	files   map[string][]byte // key: remote path e.g. gdrive:RemoteControlMessaging/inbox/job1.yaml
	history [][]string
}

func newFakeRcloneRunner() *fakeRcloneRunner {
	return &fakeRcloneRunner{
		dirs:  make(map[string]bool),
		files: make(map[string][]byte),
	}
}

func (f *fakeRcloneRunner) Run(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.history = append(f.history, append([]string(nil), args...))

	if len(args) == 0 {
		return nil, fmt.Errorf("missing rclone subcommand")
	}

	switch args[0] {
	case "mkdir":
		f.dirs[strings.TrimRight(args[1], "/")] = true
		return nil, nil

	case "lsf":
		dir := strings.TrimRight(args[len(args)-1], "/")
		prefix := dir + "/"
		dirsOnly := false
		for _, a := range args {
			if a == "--dirs-only" {
				dirsOnly = true
				break
			}
		}
		var names []string
		if dirsOnly {
			for k := range f.dirs {
				if strings.HasPrefix(k, prefix) {
					rest := strings.TrimPrefix(k, prefix)
					if rest != "" && !strings.Contains(rest, "/") {
						names = append(names, rest+"/")
					}
				}
			}
		} else {
			for k := range f.files {
				if strings.HasPrefix(k, prefix) {
					rest := strings.TrimPrefix(k, prefix)
					if !strings.Contains(rest, "/") {
						names = append(names, rest)
					}
				}
			}
		}
		sort.Strings(names)
		if len(names) == 0 {
			return nil, nil
		}
		return []byte(strings.Join(names, "\n") + "\n"), nil

	case "cat":
		data, ok := f.files[args[1]]
		if !ok {
			return nil, fmt.Errorf("remote file %q not found", args[1])
		}
		cp := make([]byte, len(data))
		copy(cp, data)
		return cp, nil

	case "moveto":
		src, dst := args[1], args[2]
		data, ok := f.files[src]
		if !ok {
			return nil, fmt.Errorf("moveto source %q not found", src)
		}
		f.files[dst] = data
		delete(f.files, src)
		return nil, nil

	case "copyto":
		srcLocal, dstRemote := args[1], args[2]
		data, err := os.ReadFile(srcLocal)
		if err != nil {
			return nil, fmt.Errorf("read local %q: %w", srcLocal, err)
		}
		f.files[dstRemote] = data
		return nil, nil

	case "deletefile":
		target := args[1]
		if _, ok := f.files[target]; !ok {
			return nil, fmt.Errorf("deletefile target %q not found", target)
		}
		delete(f.files, target)
		return nil, nil

	default:
		return nil, fmt.Errorf("unsupported fake rclone command %q", args[0])
	}
}

func newTestRcloneConfig(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		ComputerName:       "win-workstation",
		RcloneEnabled:      true,
		RcloneRemote:       "gdrive:RemoteControlMessaging",
		RclonePollInterval: 50 * time.Millisecond,
	}
}

func TestRemoteJoin(t *testing.T) {
	cases := []struct {
		base string
		sub  string
		want string
	}{
		{"gdrive:", "inbox", "gdrive:inbox"},
		{"gdrive:RemoteControlMessaging", "inbox", "gdrive:RemoteControlMessaging/inbox"},
		{"gdrive:RemoteControlMessaging/", "/completed", "gdrive:RemoteControlMessaging/completed"},
	}
	for _, tc := range cases {
		if got := remoteJoin(tc.base, tc.sub); got != tc.want {
			t.Fatalf("remoteJoin(%q, %q) = %q, want %q", tc.base, tc.sub, got, tc.want)
		}
	}
}

func TestSyncerEnsureFoldersAndPollAndSync(t *testing.T) {
	runner := newFakeRcloneRunner()
	cfg := newTestRcloneConfig(t)

	s, err := NewSyncerWithRunner(context.Background(), cfg, runner, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithRunner: %v", err)
	}

	if s.HostRemote() != "gdrive:RemoteControlMessaging/win-workstation" {
		t.Fatalf("HostRemote = %q, want gdrive:RemoteControlMessaging/win-workstation", s.HostRemote())
	}

	for _, sub := range []string{"inbox", "processing", "completed", "archive", "scratchpad", "artifacts"} {
		full := remoteJoin("gdrive:RemoteControlMessaging/win-workstation", sub)
		if !runner.dirs[full] {
			t.Fatalf("expected directory %q to be created", full)
		}
	}

	runner.mu.Lock()
	hostInfoData, hasHostInfo := runner.files[remoteJoin(s.hostRemote, "host_info.yaml")]
	runner.mu.Unlock()
	if !hasHostInfo || !strings.Contains(string(hostInfoData), "computer_name: win-workstation") {
		t.Fatalf("expected host_info.yaml uploaded with computer_name, got %q", string(hostInfoData))
	}

	// Seed remote inbox with an ignored .txt file and a valid .yaml file.
	runner.mu.Lock()
	runner.files[remoteJoin(s.inboxRemote, "notes.txt")] = []byte("ignore")
	runner.files[remoteJoin(s.inboxRemote, "job1.yaml")] = []byte("command: echo rclone\n")
	// Seed an unrelated concurrent job file in processing/ that must NOT be deleted.
	runner.files[remoteJoin(s.processingRemote, "20261130T000000Z_input.yaml")] = []byte("other job\n")
	runner.mu.Unlock()

	var claimedID string
	var gotData []byte
	s.pollOnce(context.Background(), func(originalName string, fetchAndArchive func(jobID string) ([]byte, error)) (bool, error) {
		if originalName != "job1.yaml" {
			t.Fatalf("unexpected claimed filename %q", originalName)
		}
		claimedID = "20261130T195500Z"
		d, err := fetchAndArchive(claimedID)
		gotData = d
		return true, err
	})

	if string(gotData) != "command: echo rclone\n" {
		t.Fatalf("downloaded data = %q", string(gotData))
	}

	runner.mu.Lock()
	if _, stillInInbox := runner.files[remoteJoin(s.inboxRemote, "job1.yaml")]; stillInInbox {
		runner.mu.Unlock()
		t.Fatal("expected job1.yaml removed from remote inbox")
	}
	if _, inInboxTxt := runner.files[remoteJoin(s.inboxRemote, "notes.txt")]; !inInboxTxt {
		runner.mu.Unlock()
		t.Fatal("expected notes.txt untouched in remote inbox")
	}
	if _, inArchive := runner.files[remoteJoin(s.archiveRemote, claimedID+"_job1.yaml")]; !inArchive {
		runner.mu.Unlock()
		t.Fatal("expected archived YAML in remote archive/")
	}
	runner.mu.Unlock()

	// Simulate processing uploads and completion cleanup.
	tmp := t.TempDir()
	procYAML := filepath.Join(tmp, claimedID+"_input.yaml")
	part1 := filepath.Join(tmp, claimedID+"_output_part1.log")
	compLog := filepath.Join(tmp, claimedID+"_output.log")
	artFile := filepath.Join(tmp, claimedID+"_report.txt")
	_ = os.WriteFile(procYAML, []byte("status: running\n"), 0o600)
	_ = os.WriteFile(part1, []byte("part1\n"), 0o600)
	_ = os.WriteFile(compLog, []byte("done\n"), 0o600)
	_ = os.WriteFile(artFile, []byte("artifact\n"), 0o600)

	s.OnProcessingFile(context.Background(), claimedID, procYAML)
	s.OnProcessingFile(context.Background(), claimedID, part1)
	s.OnJobCompleted(context.Background(), claimedID, []string{compLog, procYAML}, []string{artFile})
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	runner.mu.Lock()
	defer runner.mu.Unlock()
	if _, exists := runner.files[remoteJoin(s.processingRemote, claimedID+"_input.yaml")]; exists {
		t.Fatal("expected job1 processing yaml deleted after completion")
	}
	if _, exists := runner.files[remoteJoin(s.processingRemote, claimedID+"_output_part1.log")]; exists {
		t.Fatal("expected job1 processing part1 deleted after completion")
	}
	if _, exists := runner.files[remoteJoin(s.processingRemote, "20261130T000000Z_input.yaml")]; !exists {
		t.Fatal("expected concurrent job file in processing/ to remain untouched")
	}
	if _, exists := runner.files[remoteJoin(s.completedRemote, claimedID+"_output.log")]; !exists {
		t.Fatal("expected consolidated log uploaded to remote completed/")
	}
	if _, exists := runner.files[remoteJoin(s.completedRemote, claimedID+"_input.yaml")]; !exists {
		t.Fatal("expected input yaml uploaded to remote completed/")
	}
	if _, exists := runner.files[remoteJoin(s.artifactsRemote, claimedID+"_report.txt")]; !exists {
		t.Fatal("expected artifact uploaded to remote artifacts/")
	}
}

func TestSyncerPollRespectsConcurrencyBackpressure(t *testing.T) {
	runner := newFakeRcloneRunner()
	cfg := newTestRcloneConfig(t)
	s, err := NewSyncerWithRunner(context.Background(), cfg, runner, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithRunner: %v", err)
	}
	defer s.Close()

	runner.mu.Lock()
	runner.files[remoteJoin(s.inboxRemote, "a.yaml")] = []byte("command: echo a\n")
	runner.files[remoteJoin(s.inboxRemote, "b.yaml")] = []byte("command: echo b\n")
	runner.mu.Unlock()

	calls := 0
	s.pollOnce(context.Background(), func(_ string, _ func(string) ([]byte, error)) (bool, error) {
		calls++
		return false, nil
	})
	if calls != 1 {
		t.Fatalf("expected pollOnce to stop after first unclaimed file, got %d calls", calls)
	}

	runner.mu.Lock()
	defer runner.mu.Unlock()
	if _, ok := runner.files[remoteJoin(s.inboxRemote, "a.yaml")]; !ok {
		t.Fatal("expected a.yaml untouched in remote inbox")
	}
	if _, ok := runner.files[remoteJoin(s.inboxRemote, "b.yaml")]; !ok {
		t.Fatal("expected b.yaml untouched in remote inbox")
	}
}

func TestSyncerSkipsBlankFileUntilPopulated(t *testing.T) {
	runner := newFakeRcloneRunner()
	cfg := newTestRcloneConfig(t)
	s, err := NewSyncerWithRunner(context.Background(), cfg, runner, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithRunner: %v", err)
	}
	defer s.Close()

	runner.mu.Lock()
	runner.files[remoteJoin(s.inboxRemote, "blank.yaml")] = []byte("  \n\t ")
	runner.mu.Unlock()

	submits := 0
	s.pollOnce(context.Background(), func(_ string, _ func(string) ([]byte, error)) (bool, error) {
		submits++
		return true, nil
	})
	if submits != 0 {
		t.Fatalf("expected 0 submits for blank file, got %d", submits)
	}

	runner.mu.Lock()
	_, stillThere := runner.files[remoteJoin(s.inboxRemote, "blank.yaml")]
	runner.files[remoteJoin(s.inboxRemote, "blank.yaml")] = []byte("command: echo now ready\n")
	runner.mu.Unlock()
	if !stillThere {
		t.Fatal("expected blank.yaml untouched in remote inbox")
	}

	s.pollOnce(context.Background(), func(_ string, fetchAndArchive func(string) ([]byte, error)) (bool, error) {
		submits++
		_, err := fetchAndArchive("20261201T101010Z")
		return true, err
	})
	if submits != 1 {
		t.Fatalf("expected 1 submit after populating blank.yaml, got %d", submits)
	}
}

func TestSyncerEmergencyStopFolder(t *testing.T) {
	runner := newFakeRcloneRunner()
	cfg := newTestRcloneConfig(t)
	s, err := NewSyncerWithRunner(context.Background(), cfg, runner, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithRunner: %v", err)
	}
	defer s.Close()

	var stopStates []bool
	s.SetStopHandler(func(active bool) {
		stopStates = append(stopStates, active)
	})

	runner.mu.Lock()
	runner.dirs[remoteJoin(s.hostRemote, "STOP")] = true
	runner.files[remoteJoin(s.inboxRemote, "blocked.yaml")] = []byte("command: echo blocked\n")
	runner.mu.Unlock()

	submits := 0
	s.pollOnce(context.Background(), func(_ string, fetchAndArchive func(string) ([]byte, error)) (bool, error) {
		submits++
		_, err := fetchAndArchive("20261203T120000Z")
		return true, err
	})
	if submits != 0 {
		t.Fatalf("expected 0 submits while STOP dir exists, got %d", submits)
	}
	if len(stopStates) != 1 || !stopStates[0] {
		t.Fatalf("expected stopHandler(true), got %v", stopStates)
	}

	runner.mu.Lock()
	delete(runner.dirs, remoteJoin(s.hostRemote, "STOP"))
	runner.mu.Unlock()

	s.pollOnce(context.Background(), func(_ string, fetchAndArchive func(string) ([]byte, error)) (bool, error) {
		submits++
		_, err := fetchAndArchive("20261203T120001Z")
		return true, err
	})
	if submits != 1 {
		t.Fatalf("expected 1 submit after STOP dir removed, got %d", submits)
	}
	if len(stopStates) != 2 || stopStates[1] {
		t.Fatalf("expected stopHandler(false) on resume, got %v", stopStates)
	}
}
