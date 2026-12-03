package gdrive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/googleapi"
	"gopkg.in/yaml.v3"

	"remote-control-daemon/internal/config"
)

type memNode struct {
	id           string
	name         string
	parentID     string
	mimeType     string
	modifiedTime string
	data         []byte
}

type fakeDriveAPI struct {
	mu             sync.Mutex
	nextID         int
	nodes          map[string]*memNode
	transientFails int
	exportCalls    int
}

func newFakeDriveAPI() *fakeDriveAPI {
	return &fakeDriveAPI{
		nodes: make(map[string]*memNode),
	}
}

func (f *fakeDriveAPI) genID(prefix string) string {
	f.nextID++
	return fmt.Sprintf("%s-%d", prefix, f.nextID)
}

func (f *fakeDriveAPI) FindFolders(_ context.Context, parentID, name string) ([]RemoteFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []RemoteFile
	for _, n := range f.nodes {
		if n.parentID == parentID && n.name == name && n.mimeType == driveFolderMime {
			out = append(out, RemoteFile{ID: n.id, Name: n.name, MimeType: n.mimeType})
		}
	}
	return out, nil
}

func (f *fakeDriveAPI) CreateFolder(_ context.Context, parentID, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.genID("fld")
	f.nodes[id] = &memNode{
		id:       id,
		name:     name,
		parentID: parentID,
		mimeType: driveFolderMime,
	}
	return id, nil
}

func (f *fakeDriveAPI) GetFolder(_ context.Context, folderID string) (RemoteFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.nodes[folderID]
	if !ok {
		return RemoteFile{}, &googleapi.Error{Code: http.StatusNotFound, Message: "not found"}
	}
	return RemoteFile{ID: n.id, Name: n.name, MimeType: n.mimeType}, nil
}

func (f *fakeDriveAPI) ListFiles(_ context.Context, folderID string) ([]RemoteFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.transientFails > 0 {
		f.transientFails--
		return nil, &googleapi.Error{Code: http.StatusTooManyRequests, Message: "rate limit"}
	}
	var out []RemoteFile
	for _, n := range f.nodes {
		if n.parentID == folderID {
			out = append(out, RemoteFile{
				ID:           n.id,
				Name:         n.name,
				MimeType:     n.mimeType,
				ModifiedTime: n.modifiedTime,
			})
		}
	}
	return out, nil
}

func (f *fakeDriveAPI) DownloadFile(_ context.Context, fileID string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.nodes[fileID]
	if !ok {
		return nil, errors.New("file not found")
	}
	if n.mimeType == googleDocMime {
		return nil, &googleapi.Error{Code: http.StatusForbidden, Message: "Only files with binary content can be downloaded"}
	}
	cp := make([]byte, len(n.data))
	copy(cp, n.data)
	return cp, nil
}

func (f *fakeDriveAPI) ExportGoogleDoc(_ context.Context, fileID string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exportCalls++
	n, ok := f.nodes[fileID]
	if !ok {
		return nil, errors.New("file not found")
	}
	if n.mimeType != googleDocMime {
		return nil, fmt.Errorf("file %q is not a Google Doc", fileID)
	}
	cp := make([]byte, len(n.data))
	copy(cp, n.data)
	return cp, nil
}

func (f *fakeDriveAPI) MoveAndRenameFile(_ context.Context, fileID, oldParentID, newParentID, newName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.nodes[fileID]
	if !ok {
		return errors.New("file not found")
	}
	if n.parentID != oldParentID {
		return fmt.Errorf("parent mismatch: %q != %q", n.parentID, oldParentID)
	}
	n.parentID = newParentID
	n.name = newName
	return nil
}

func (f *fakeDriveAPI) UpsertFile(_ context.Context, parentID, name string, r io.Reader) (string, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, n := range f.nodes {
		if n.parentID == parentID && n.name == name && n.mimeType != driveFolderMime {
			n.data = b
			return n.id, nil
		}
	}
	id := f.genID("fil")
	f.nodes[id] = &memNode{
		id:       id,
		name:     name,
		parentID: parentID,
		mimeType: "text/plain",
		data:     b,
	}
	return id, nil
}

func (f *fakeDriveAPI) DeleteFile(_ context.Context, fileID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.nodes, fileID)
	return nil
}

func newTestGDriveConfig(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		ComputerName:       "win-workstation",
		DefaultPersona:     "tech-support",
		ForceRunAsUser:     true,
		GDriveEnabled:      true,
		GDriveFolderName:   "RemoteControlMessaging",
		GDrivePollInterval: 50 * time.Millisecond,
	}
}

func TestSyncerEnsureFoldersCreateAndReuse(t *testing.T) {
	api := newFakeDriveAPI()
	cfg := newTestGDriveConfig(t)

	s1, err := NewSyncerWithAPI(context.Background(), cfg, api, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithAPI 1: %v", err)
	}
	ids1 := s1.FolderIDs()
	_ = s1.Close()

	// Second call must reuse the exact same folder IDs rather than creating duplicates.
	s2, err := NewSyncerWithAPI(context.Background(), cfg, api, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithAPI 2: %v", err)
	}
	ids2 := s2.FolderIDs()
	_ = s2.Close()

	if ids1 != ids2 {
		t.Fatalf("expected identical reused folder IDs, got %+v vs %+v", ids1, ids2)
	}
	if ids1.Host == "" || ids1.Host == ids1.Root {
		t.Fatalf("expected distinct Host folder ID under Root, got %+v", ids1)
	}

	// Verify host_info.yaml was published in the host folder with expected metadata.
	hostFiles, err := api.ListFiles(context.Background(), ids1.Host)
	if err != nil {
		t.Fatalf("ListFiles host: %v", err)
	}
	var hostInfoFileID string
	for _, f := range hostFiles {
		if f.Name == "host_info.yaml" {
			hostInfoFileID = f.ID
			break
		}
	}
	if hostInfoFileID == "" {
		t.Fatalf("expected host_info.yaml in host folder %q", ids1.Host)
	}
	rawInfo, err := api.DownloadFile(context.Background(), hostInfoFileID)
	if err != nil {
		t.Fatalf("DownloadFile host_info.yaml: %v", err)
	}
	var info HostInfo
	if err := yaml.Unmarshal(rawInfo, &info); err != nil {
		t.Fatalf("unmarshal host_info.yaml: %v", err)
	}
	if info.ComputerName != "win-workstation" || info.Folders.InboxID != ids1.Inbox || info.Folders.CompletedID != ids1.Completed || info.Folders.ScratchpadID != ids1.Scratchpad || info.Folders.ArtifactsID != ids1.Artifacts {
		t.Fatalf("unexpected host_info.yaml contents: %+v", info)
	}
	if ids1.Scratchpad == "" || ids1.Artifacts == "" {
		t.Fatalf("expected non-empty Scratchpad and Artifacts IDs: %+v", ids1)
	}
	if info.DefaultShell == "" || len(info.SupportedShells) == 0 {
		t.Fatalf("expected default/supported shells in host_info.yaml: %+v", info)
	}
	if info.DefaultPersona != "tech-support" {
		t.Fatalf("DefaultPersona = %q, want tech-support", info.DefaultPersona)
	}
	if !info.ForceRunAsUser {
		t.Fatal("expected ForceRunAsUser=true in host_info.yaml")
	}
}

func TestSyncerMultiHostIsolation(t *testing.T) {
	api := newFakeDriveAPI()

	cfgWin := newTestGDriveConfig(t)
	cfgWin.ComputerName = "win-workstation"
	sWin, err := NewSyncerWithAPI(context.Background(), cfgWin, api, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithAPI win: %v", err)
	}
	defer sWin.Close()

	cfgLinux := newTestGDriveConfig(t)
	cfgLinux.ComputerName = "linux-box"
	sLinux, err := NewSyncerWithAPI(context.Background(), cfgLinux, api, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithAPI linux: %v", err)
	}
	defer sLinux.Close()

	winIDs := sWin.FolderIDs()
	linuxIDs := sLinux.FolderIDs()

	if winIDs.Root != linuxIDs.Root {
		t.Fatalf("expected shared Root folder ID, got %q vs %q", winIDs.Root, linuxIDs.Root)
	}
	if winIDs.Host == linuxIDs.Host || winIDs.Inbox == linuxIDs.Inbox || winIDs.Processing == linuxIDs.Processing || winIDs.Completed == linuxIDs.Completed || winIDs.Archive == linuxIDs.Archive {
		t.Fatalf("expected isolated per-host folders, got win=%+v linux=%+v", winIDs, linuxIDs)
	}
}

func TestSyncerPollAndDirectionalSync(t *testing.T) {
	api := newFakeDriveAPI()
	cfg := newTestGDriveConfig(t)
	s, err := NewSyncerWithAPI(context.Background(), cfg, api, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithAPI: %v", err)
	}

	ids := s.FolderIDs()
	// Seed Drive inbox/ with a job YAML and a non-YAML file that should be ignored.
	_, _ = api.UpsertFile(context.Background(), ids.Inbox, "readme.txt", io.NopCloser(stringsReader("ignore me")))
	_, _ = api.UpsertFile(context.Background(), ids.Inbox, "job1.yaml", io.NopCloser(stringsReader("command: echo hi\n")))

	var claimedJobID string
	var gotData []byte
	s.pollOnce(context.Background(), func(originalName string, fetchAndArchive func(jobID string) ([]byte, error)) (bool, error) {
		if originalName != "job1.yaml" {
			t.Fatalf("unexpected claimed filename %q", originalName)
		}
		claimedJobID = "20261130T190000Z"
		d, err := fetchAndArchive(claimedJobID)
		gotData = d
		return true, err
	})

	if string(gotData) != "command: echo hi\n" {
		t.Fatalf("downloaded data = %q", string(gotData))
	}

	// Verify job1.yaml moved to Drive archive/ as {jobID}_job1.yaml and readme.txt remains in inbox/.
	inboxFiles, _ := api.ListFiles(context.Background(), ids.Inbox)
	if len(inboxFiles) != 1 || inboxFiles[0].Name != "readme.txt" {
		t.Fatalf("unexpected Drive inbox contents: %+v", inboxFiles)
	}
	archiveFiles, _ := api.ListFiles(context.Background(), ids.Archive)
	if len(archiveFiles) != 1 || archiveFiles[0].Name != claimedJobID+"_job1.yaml" {
		t.Fatalf("unexpected Drive archive contents: %+v", archiveFiles)
	}

	// Create local files to simulate processing -> completed uploads.
	tmp := t.TempDir()
	procYAML := filepath.Join(tmp, claimedJobID+"_input.yaml")
	part1 := filepath.Join(tmp, claimedJobID+"_output_part1.log")
	compLog := filepath.Join(tmp, claimedJobID+"_output.log")
	artFile := filepath.Join(tmp, claimedJobID+"_screenshot.png")
	_ = os.WriteFile(procYAML, []byte("status: running\n"), 0o600)
	_ = os.WriteFile(part1, []byte("part1 line\n"), 0o600)
	_ = os.WriteFile(compLog, []byte("final log\n"), 0o600)
	_ = os.WriteFile(artFile, []byte("fake-png-bytes"), 0o600)

	s.OnProcessingFile(context.Background(), claimedJobID, procYAML)
	s.OnProcessingFile(context.Background(), claimedJobID, part1)

	// Upsert same filename again to verify no duplicate in Drive processing/.
	_ = os.WriteFile(procYAML, []byte("status: running\npid: 99\n"), 0o600)
	s.OnProcessingFile(context.Background(), claimedJobID, procYAML)

	// Trigger completion (uploads artifacts/, completed/, and deletes jobID_* from Drive processing/).
	s.OnJobCompleted(context.Background(), claimedJobID, []string{compLog, procYAML}, []string{artFile})
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	procFiles, _ := api.ListFiles(context.Background(), ids.Processing)
	if len(procFiles) != 0 {
		t.Fatalf("expected Drive processing/ cleaned up, got %+v", procFiles)
	}

	compFiles, _ := api.ListFiles(context.Background(), ids.Completed)
	if len(compFiles) != 2 {
		t.Fatalf("expected 2 files in Drive completed/, got %+v", compFiles)
	}

	artFiles, _ := api.ListFiles(context.Background(), ids.Artifacts)
	if len(artFiles) != 1 || artFiles[0].Name != claimedJobID+"_screenshot.png" {
		t.Fatalf("expected artifact in Drive artifacts/, got %+v", artFiles)
	}
}

func TestSyncerPollExportsGoogleDocAndNormalizes(t *testing.T) {
	api := newFakeDriveAPI()
	cfg := newTestGDriveConfig(t)
	s, err := NewSyncerWithAPI(context.Background(), cfg, api, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithAPI: %v", err)
	}
	defer s.Close()

	ids := s.FolderIDs()
	docBody := "\xEF\xBB\xBF```yaml\r\ncommand: |\r\n  Write-Output \u201cRemoteControlDaemon test OK\u201d\r\nshell: ps1\r\ntimeout_seconds: 30\r\n```\r\n"

	api.mu.Lock()
	api.nodes["doc-1"] = &memNode{
		id:       "doc-1",
		name:     "test_ping_20261130_164600.yaml",
		parentID: ids.Inbox,
		mimeType: googleDocMime,
		data:     []byte(docBody),
	}
	api.nodes["doc-2"] = &memNode{
		id:       "doc-2",
		name:     "ping_no_ext",
		parentID: ids.Inbox,
		mimeType: googleDocMime,
		data:     []byte("command: echo ok\n"),
	}
	api.mu.Unlock()

	claimed := map[string][]byte{}
	seq := 0
	s.pollOnce(context.Background(), func(originalName string, fetchAndArchive func(jobID string) ([]byte, error)) (bool, error) {
		seq++
		jobID := fmt.Sprintf("20261130T21500%dZ", seq)
		d, err := fetchAndArchive(jobID)
		if err != nil {
			return false, err
		}
		claimed[originalName] = d
		return true, nil
	})

	if len(claimed) != 2 {
		t.Fatalf("expected 2 claimed docs, got %d (%v)", len(claimed), claimed)
	}

	rawDoc1, ok := claimed["test_ping_20261130_164600.yaml"]
	if !ok {
		t.Fatalf("missing test_ping_20261130_164600.yaml in claimed map")
	}
	var parsed struct {
		Command        string `yaml:"command"`
		Shell          string `yaml:"shell"`
		TimeoutSeconds int    `yaml:"timeout_seconds"`
	}
	if err := yaml.Unmarshal(rawDoc1, &parsed); err != nil {
		t.Fatalf("yaml.Unmarshal normalized doc failed: %v\ncontent:\n%s", err, string(rawDoc1))
	}
	if parsed.Shell != "ps1" || parsed.TimeoutSeconds != 30 {
		t.Fatalf("unexpected parsed fields: %+v", parsed)
	}
	if got := parsed.Command; got != "Write-Output \"RemoteControlDaemon test OK\"\n" && got != "Write-Output \"RemoteControlDaemon test OK\"" {
		t.Fatalf("unexpected normalized command: %q", got)
	}

	if _, ok := claimed["ping_no_ext.yaml"]; !ok {
		t.Fatalf("expected ping_no_ext Google Doc to be submitted as ping_no_ext.yaml, got keys: %v", claimed)
	}

	inboxFiles, _ := api.ListFiles(context.Background(), ids.Inbox)
	if len(inboxFiles) != 0 {
		t.Fatalf("expected Drive inbox empty after claiming docs, got %+v", inboxFiles)
	}
	archiveFiles, _ := api.ListFiles(context.Background(), ids.Archive)
	if len(archiveFiles) != 2 {
		t.Fatalf("expected 2 docs in Drive archive/, got %+v", archiveFiles)
	}
}

func TestSyncerSkipsBlankInboxDocUntilPopulated(t *testing.T) {
	api := newFakeDriveAPI()
	cfg := newTestGDriveConfig(t)
	s, err := NewSyncerWithAPI(context.Background(), cfg, api, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithAPI: %v", err)
	}
	defer s.Close()

	ids := s.FolderIDs()
	api.mu.Lock()
	api.nodes["blank-doc"] = &memNode{
		id:           "blank-doc",
		name:         "draft_job.yaml",
		parentID:     ids.Inbox,
		mimeType:     googleDocMime,
		modifiedTime: "2026-12-01T10:00:00Z",
		data:         []byte("\xEF\xBB\xBF   \r\n "),
	}
	api.mu.Unlock()

	submitCount := 0
	submitFn := func(originalName string, fetchAndArchive func(jobID string) ([]byte, error)) (bool, error) {
		submitCount++
		d, err := fetchAndArchive("20261201T100001Z")
		if err != nil {
			return false, err
		}
		if string(d) != "command: echo ready\n" {
			t.Fatalf("unexpected payload %q", string(d))
		}
		return true, nil
	}

	// First and second polls while blank + unchanged modifiedTime: must not submit, and second poll must skip ExportGoogleDoc.
	s.pollOnce(context.Background(), submitFn)
	s.pollOnce(context.Background(), submitFn)

	if submitCount != 0 {
		t.Fatalf("expected 0 submissions while doc is blank, got %d", submitCount)
	}
	api.mu.Lock()
	exports := api.exportCalls
	api.mu.Unlock()
	if exports != 1 {
		t.Fatalf("expected blank-doc cache to limit ExportGoogleDoc to 1 call, got %d", exports)
	}

	// Now populate content and advance modifiedTime; next poll must claim and move to archive/.
	api.mu.Lock()
	api.nodes["blank-doc"].data = []byte("command: echo ready\n")
	api.nodes["blank-doc"].modifiedTime = "2026-12-01T10:00:05Z"
	api.mu.Unlock()

	s.pollOnce(context.Background(), submitFn)
	if submitCount != 1 {
		t.Fatalf("expected 1 submission after populating doc, got %d", submitCount)
	}
	inboxFiles, _ := api.ListFiles(context.Background(), ids.Inbox)
	if len(inboxFiles) != 0 {
		t.Fatalf("expected Drive inbox empty after claiming populated doc, got %+v", inboxFiles)
	}
}

func TestSyncerScratchpadDownload(t *testing.T) {
	api := newFakeDriveAPI()
	cfg := newTestGDriveConfig(t)
	s, err := NewSyncerWithAPI(context.Background(), cfg, api, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithAPI: %v", err)
	}
	defer s.Close()

	ids := s.FolderIDs()
	api.mu.Lock()
	api.nodes["sp-bin"] = &memNode{
		id:       "sp-bin",
		name:     "helper.ps1",
		parentID: ids.Scratchpad,
		mimeType: "text/plain",
		data:     []byte("Write-Output 'from binary'\n"),
	}
	api.nodes["sp-doc"] = &memNode{
		id:       "sp-doc",
		name:     "notes",
		parentID: ids.Scratchpad,
		mimeType: googleDocMime,
		data:     []byte("\xEF\xBB\xBFhello from doc\n"),
	}
	api.mu.Unlock()

	list, err := s.ListScratchpadFiles(context.Background())
	if err != nil || len(list) != 2 {
		t.Fatalf("ListScratchpadFiles = (%v, %v), want 2 items", list, err)
	}

	tmp := t.TempDir()
	dstBin := filepath.Join(tmp, "helper.ps1")
	dstDoc := filepath.Join(tmp, "notes.txt")
	if err := s.DownloadScratchpadFile(context.Background(), "helper.ps1", dstBin); err != nil {
		t.Fatalf("DownloadScratchpadFile bin: %v", err)
	}
	if err := s.DownloadScratchpadFile(context.Background(), "notes", dstDoc); err != nil {
		t.Fatalf("DownloadScratchpadFile doc: %v", err)
	}

	b1, _ := os.ReadFile(dstBin)
	b2, _ := os.ReadFile(dstDoc)
	if string(b1) != "Write-Output 'from binary'\n" || string(b2) != "hello from doc\n" {
		t.Fatalf("unexpected scratchpad downloads: %q / %q", string(b1), string(b2))
	}
}

func TestRetryAPITransientErrors(t *testing.T) {
	attempts := 0
	err := retryAPI(context.Background(), 3, 5*time.Millisecond, func() error {
		attempts++
		if attempts < 3 {
			return &googleapi.Error{Code: http.StatusTooManyRequests, Message: "rate limit"}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected retryAPI to succeed, got %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}

	nonRetryAttempts := 0
	err = retryAPI(context.Background(), 3, 5*time.Millisecond, func() error {
		nonRetryAttempts++
		return &googleapi.Error{Code: http.StatusNotFound, Message: "not found"}
	})
	if err == nil || nonRetryAttempts != 1 {
		t.Fatalf("expected non-retryable 404 to fail after 1 attempt, got attempts=%d err=%v", nonRetryAttempts, err)
	}
}

func TestSyncerEmergencyStopFolder(t *testing.T) {
	api := newFakeDriveAPI()
	cfg := newTestGDriveConfig(t)
	s, err := NewSyncerWithAPI(context.Background(), cfg, api, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewSyncerWithAPI: %v", err)
	}
	defer s.Close()

	var stopStates []bool
	s.SetStopHandler(func(active bool) {
		stopStates = append(stopStates, active)
	})

	ids := s.FolderIDs()
	stopID, err := api.CreateFolder(context.Background(), ids.Host, "STOP")
	if err != nil {
		t.Fatalf("CreateFolder STOP: %v", err)
	}

	api.mu.Lock()
	api.nodes["job-1"] = &memNode{
		id:       "job-1",
		name:     "test.yaml",
		parentID: ids.Inbox,
		mimeType: "text/yaml",
		data:     []byte("command: echo blocked\n"),
	}
	api.mu.Unlock()

	submits := 0
	s.pollOnce(context.Background(), func(_ string, fetchAndArchive func(string) ([]byte, error)) (bool, error) {
		submits++
		_, err := fetchAndArchive("20261203T120000Z")
		return true, err
	})
	if submits != 0 {
		t.Fatalf("expected 0 submits while STOP folder exists, got %d", submits)
	}
	if len(stopStates) != 1 || !stopStates[0] {
		t.Fatalf("expected stopHandler(true), got %v", stopStates)
	}
	inboxFiles, _ := api.ListFiles(context.Background(), ids.Inbox)
	if len(inboxFiles) != 1 {
		t.Fatalf("expected job-1 to remain in inbox while STOP exists, got %+v", inboxFiles)
	}

	// Remove STOP folder and verify polling clears stop state and claims the job.
	if err := api.DeleteFile(context.Background(), stopID); err != nil {
		t.Fatalf("DeleteFile STOP: %v", err)
	}
	s.pollOnce(context.Background(), func(_ string, fetchAndArchive func(string) ([]byte, error)) (bool, error) {
		submits++
		_, err := fetchAndArchive("20261203T120001Z")
		return true, err
	})
	if submits != 1 {
		t.Fatalf("expected 1 submit after STOP removed, got %d", submits)
	}
	if len(stopStates) != 2 || stopStates[1] {
		t.Fatalf("expected stopHandler(false) on resume, got %v", stopStates)
	}
}

func stringsReader(s string) io.Reader {
	return &sliceReader{b: []byte(s)}
}

type sliceReader struct {
	b []byte
	i int
}

func (r *sliceReader) Read(p []byte) (int, error) {
	if r.i >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.i:])
	r.i += n
	return n, nil
}
