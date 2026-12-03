package gdrive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/api/drive/v3"
	"google.golang.org/api/googleapi"
	"gopkg.in/yaml.v3"

	"remote-control-daemon/internal/buildinfo"
	"remote-control-daemon/internal/config"
	"remote-control-daemon/internal/daemon"
	"remote-control-daemon/internal/job"
)

const (
	driveFolderMime = "application/vnd.google-apps.folder"
	googleDocMime   = "application/vnd.google-apps.document"
)

// RemoteFile represents a file or folder entry on Google Drive.
type RemoteFile struct {
	ID           string
	Name         string
	MimeType     string
	ModifiedTime string
}

// FolderIDs holds the resolved Google Drive IDs for the messaging hierarchy.
type FolderIDs struct {
	Root       string
	Host       string
	Inbox      string
	Processing string
	Completed  string
	Archive    string
	Scratchpad string
	Artifacts  string
}

// HostFolderInfo describes the Drive folder IDs in host_info.yaml.
type HostFolderInfo struct {
	RootName     string `yaml:"root_name"`
	RootID       string `yaml:"root_id"`
	HostID       string `yaml:"host_id"`
	InboxID      string `yaml:"inbox_id"`
	ProcessingID string `yaml:"processing_id"`
	CompletedID  string `yaml:"completed_id"`
	ArchiveID    string `yaml:"archive_id"`
	ScratchpadID string `yaml:"scratchpad_id"`
	ArtifactsID  string `yaml:"artifacts_id"`
}

// HostInfo is published to <root>/<computer_name>/host_info.yaml so remote agents
// (such as Gemini) can dynamically discover machines, capabilities, and folder IDs.
type HostInfo struct {
	ComputerName        string         `yaml:"computer_name"`
	OS                  string         `yaml:"os"`
	Arch                string         `yaml:"arch"`
	DefaultShell        string         `yaml:"default_shell"`
	SupportedShells     []string       `yaml:"supported_shells"`
	DefaultPersona      string         `yaml:"default_persona,omitempty"`
	ForceRunAsUser      bool           `yaml:"force_run_as_user,omitempty"`
	PollInterval        string         `yaml:"poll_interval"`
	LogRotationInterval string         `yaml:"log_rotation_interval"`
	MaxConcurrentJobs   int            `yaml:"max_concurrent_jobs"`
	DaemonStartedUTC    string         `yaml:"daemon_started_utc"`
	DaemonVersion       string         `yaml:"daemon_version"`
	Folders             HostFolderInfo `yaml:"folders"`
}

type driveAPI interface {
	FindFolders(ctx context.Context, parentID, name string) ([]RemoteFile, error)
	CreateFolder(ctx context.Context, parentID, name string) (string, error)
	GetFolder(ctx context.Context, folderID string) (RemoteFile, error)
	ListFiles(ctx context.Context, folderID string) ([]RemoteFile, error)
	DownloadFile(ctx context.Context, fileID string) ([]byte, error)
	ExportGoogleDoc(ctx context.Context, fileID string) ([]byte, error)
	MoveAndRenameFile(ctx context.Context, fileID, oldParentID, newParentID, newName string) error
	UpsertFile(ctx context.Context, parentID, name string, r io.Reader) (string, error)
	DeleteFile(ctx context.Context, fileID string) error
}

// Syncer implements directional Google Drive synchronization:
// - polls Drive inbox/, downloads YAML, and moves it to Drive archive/
// - uploads local processing/ files and closed part logs to Drive processing/
// - uploads final completed/ files to Drive completed/ and cleans Drive processing/
type Syncer struct {
	api          driveAPI
	cfg          *config.Config
	logger       *log.Logger
	pollInterval time.Duration
	folders      FolderIDs

	mu         sync.Mutex
	closed     bool
	tasks      chan func()
	workerDone chan struct{}
	closeOnce  sync.Once

	blankMu   sync.Mutex
	blankSeen map[string]string

	stopHandlerMu sync.RWMutex
	stopHandler   func(active bool)
}

// NewSyncer initializes an authenticated Syncer and resolves/creates the Drive
// messaging folder hierarchy.
func NewSyncer(ctx context.Context, cfg *config.Config, logger *log.Logger) (*Syncer, error) {
	srv, err := NewDriveService(ctx, cfg.GDriveCredentialsFile, cfg.GDriveTokenFile)
	if err != nil {
		return nil, err
	}
	return NewSyncerWithAPI(ctx, cfg, &googleDriveAPI{srv: srv}, logger)
}

// NewSyncerWithAPI initializes a Syncer with a custom driveAPI (useful for tests).
func NewSyncerWithAPI(ctx context.Context, cfg *config.Config, api driveAPI, logger *log.Logger) (*Syncer, error) {
	if logger == nil {
		logger = log.Default()
	}
	s := &Syncer{
		api:          api,
		cfg:          cfg,
		logger:       logger,
		pollInterval: cfg.GDrivePollInterval,
		tasks:        make(chan func(), 1024),
		workerDone:   make(chan struct{}),
		blankSeen:    make(map[string]string),
	}

	if err := s.EnsureFolders(ctx); err != nil {
		return nil, err
	}

	go s.runWorker()
	return s, nil
}

// FolderIDs returns the resolved Google Drive folder IDs.
func (s *Syncer) FolderIDs() FolderIDs {
	return s.folders
}

// SetStopHandler registers a callback invoked whenever pollOnce checks the remote STOP folder.
func (s *Syncer) SetStopHandler(fn func(active bool)) {
	s.stopHandlerMu.Lock()
	s.stopHandler = fn
	s.stopHandlerMu.Unlock()
}

func (s *Syncer) notifyStop(active bool) {
	s.stopHandlerMu.RLock()
	fn := s.stopHandler
	s.stopHandlerMu.RUnlock()
	if fn != nil {
		fn(active)
	}
}

func (s *Syncer) isRemoteStopped(ctx context.Context) (bool, error) {
	found, err := s.api.FindFolders(ctx, s.folders.Host, "STOP")
	if err != nil {
		return false, err
	}
	return len(found) > 0, nil
}

// EnsureFolders resolves the root messaging folder (by ID or name), resolves/creates
// the per-computer folder under it, and ensures inbox, processing, completed, and archive
// subfolders exist under that host folder.
func (s *Syncer) EnsureFolders(ctx context.Context) error {
	var rootID string
	if s.cfg.GDriveFolderID != "" {
		f, err := s.api.GetFolder(ctx, s.cfg.GDriveFolderID)
		if err != nil {
			return fmt.Errorf("verify GDRIVE_FOLDER_ID %q: %w", s.cfg.GDriveFolderID, err)
		}
		if f.MimeType != "" && f.MimeType != driveFolderMime {
			return fmt.Errorf("GDRIVE_FOLDER_ID %q is not a folder (mimeType=%s)", s.cfg.GDriveFolderID, f.MimeType)
		}
		rootID = f.ID
	} else {
		var err error
		rootID, err = s.ensureSubfolder(ctx, "root", s.cfg.GDriveFolderName)
		if err != nil {
			return fmt.Errorf("ensure root folder %q: %w", s.cfg.GDriveFolderName, err)
		}
	}

	hostName := strings.TrimSpace(s.cfg.ComputerName)
	if hostName == "" {
		hostName = "default"
	}
	hostID, err := s.ensureSubfolder(ctx, rootID, hostName)
	if err != nil {
		return fmt.Errorf("ensure host folder %q: %w", hostName, err)
	}

	inboxID, err := s.ensureSubfolder(ctx, hostID, "inbox")
	if err != nil {
		return fmt.Errorf("ensure inbox folder: %w", err)
	}
	processingID, err := s.ensureSubfolder(ctx, hostID, "processing")
	if err != nil {
		return fmt.Errorf("ensure processing folder: %w", err)
	}
	completedID, err := s.ensureSubfolder(ctx, hostID, "completed")
	if err != nil {
		return fmt.Errorf("ensure completed folder: %w", err)
	}
	archiveID, err := s.ensureSubfolder(ctx, hostID, "archive")
	if err != nil {
		return fmt.Errorf("ensure archive folder: %w", err)
	}
	scratchpadID, err := s.ensureSubfolder(ctx, hostID, "scratchpad")
	if err != nil {
		return fmt.Errorf("ensure scratchpad folder: %w", err)
	}
	artifactsID, err := s.ensureSubfolder(ctx, hostID, "artifacts")
	if err != nil {
		return fmt.Errorf("ensure artifacts folder: %w", err)
	}

	s.folders = FolderIDs{
		Root:       rootID,
		Host:       hostID,
		Inbox:      inboxID,
		Processing: processingID,
		Completed:  completedID,
		Archive:    archiveID,
		Scratchpad: scratchpadID,
		Artifacts:  artifactsID,
	}
	if err := s.PublishHostInfo(ctx); err != nil {
		return fmt.Errorf("publish host_info.yaml: %w", err)
	}
	return nil
}

// PublishHostInfo writes or updates host_info.yaml inside the host's Drive folder.
func (s *Syncer) PublishHostInfo(ctx context.Context) error {
	defaultShell, err := s.cfg.ResolveScriptType("")
	if err != nil {
		defaultShell = s.cfg.ScriptType
	}
	supportedShells := []string{"sh"}
	if runtime.GOOS == "windows" {
		supportedShells = []string{"ps1", "bat"}
	}
	rootName := s.cfg.GDriveFolderName
	if f, err := s.api.GetFolder(ctx, s.folders.Root); err == nil && f.Name != "" {
		rootName = f.Name
	}

	info := HostInfo{
		ComputerName:        s.cfg.ComputerName,
		OS:                  runtime.GOOS,
		Arch:                runtime.GOARCH,
		DefaultShell:        defaultShell,
		SupportedShells:     supportedShells,
		DefaultPersona:      s.cfg.DefaultPersona,
		ForceRunAsUser:      s.cfg.ForceRunAsUser,
		PollInterval:        s.cfg.GDrivePollInterval.String(),
		LogRotationInterval: s.cfg.LogRotationInterval.String(),
		MaxConcurrentJobs:   s.cfg.MaxConcurrentJobs,
		DaemonStartedUTC:    time.Now().UTC().Format(time.RFC3339),
		DaemonVersion:       buildinfo.String(),
		Folders: HostFolderInfo{
			RootName:     rootName,
			RootID:       s.folders.Root,
			HostID:       s.folders.Host,
			InboxID:      s.folders.Inbox,
			ProcessingID: s.folders.Processing,
			CompletedID:  s.folders.Completed,
			ArchiveID:    s.folders.Archive,
			ScratchpadID: s.folders.Scratchpad,
			ArtifactsID:  s.folders.Artifacts,
		},
	}

	data, err := yaml.Marshal(&info)
	if err != nil {
		return fmt.Errorf("marshal host_info.yaml: %w", err)
	}
	_, err = s.api.UpsertFile(ctx, s.folders.Host, "host_info.yaml", bytes.NewReader(data))
	return err
}

func (s *Syncer) ensureSubfolder(ctx context.Context, parentID, name string) (string, error) {
	found, err := s.api.FindFolders(ctx, parentID, name)
	if err != nil {
		return "", err
	}
	if len(found) > 0 {
		return found[0].ID, nil
	}
	return s.api.CreateFolder(ctx, parentID, name)
}

// Run polls Drive inbox/ on pollInterval until ctx is canceled.
func (s *Syncer) Run(ctx context.Context, submit daemon.RemoteSubmitFunc) error {
	s.logger.Printf("google drive poller started (root=%s, host=%s [%s], inbox=%s, poll=%s)",
		s.folders.Root, s.cfg.ComputerName, s.folders.Host, s.folders.Inbox, s.pollInterval)

	s.pollOnce(ctx, submit)

	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			s.pollOnce(ctx, submit)
		}
	}
}

func (s *Syncer) pollOnce(ctx context.Context, submit daemon.RemoteSubmitFunc) {
	if ctx.Err() != nil {
		return
	}
	stopped, err := s.isRemoteStopped(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("gdrive STOP folder check error: %v", err)
		}
		return
	}
	s.notifyStop(stopped)
	if stopped {
		return
	}

	files, err := s.api.ListFiles(ctx, s.folders.Inbox)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("gdrive poll error: %v", err)
		}
		return
	}

	present := make(map[string]struct{}, len(files))
	for _, f := range files {
		present[f.ID] = struct{}{}
	}
	s.pruneBlankSeen(present)

	sort.Slice(files, func(i, j int) bool {
		return files[i].Name < files[j].Name
	})

	for _, f := range files {
		if ctx.Err() != nil {
			return
		}
		submitName, isDoc, ok := classifyInboxEntry(f)
		if !ok {
			continue
		}
		if s.isBlankCached(f.ID, f.ModifiedTime) {
			continue
		}

		file := f
		var data []byte
		var dlErr error
		if isDoc {
			data, dlErr = s.api.ExportGoogleDoc(ctx, file.ID)
			if dlErr == nil {
				data = normalizeExportedGoogleDoc(data)
			}
		} else {
			data, dlErr = s.api.DownloadFile(ctx, file.ID)
		}
		if dlErr != nil {
			s.logger.Printf("gdrive claim failed for %s (%s): %v", file.Name, file.ID, dlErr)
			continue
		}
		if len(bytes.TrimSpace(data)) == 0 {
			s.markBlank(file.ID, file.ModifiedTime)
			continue
		}
		s.clearBlank(file.ID)

		claimed, err := submit(submitName, func(jobID string) ([]byte, error) {
			archivedName := fmt.Sprintf("%s_%s", jobID, submitName)
			if mvErr := s.api.MoveAndRenameFile(ctx, file.ID, s.folders.Inbox, s.folders.Archive, archivedName); mvErr != nil {
				return nil, fmt.Errorf("move Drive file %q to archive/: %w", file.Name, mvErr)
			}
			return data, nil
		})
		if err != nil {
			if errors.Is(err, job.ErrEmergencyStop) {
				return
			}
			s.logger.Printf("gdrive claim failed for %s (%s): %v", file.Name, file.ID, err)
			continue
		}
		if !claimed {
			// Concurrency limit reached; leave remaining files in Drive inbox/.
			return
		}
	}
}

func (s *Syncer) isBlankCached(fileID, modifiedTime string) bool {
	if modifiedTime == "" {
		return false
	}
	s.blankMu.Lock()
	defer s.blankMu.Unlock()
	prev, ok := s.blankSeen[fileID]
	return ok && prev == modifiedTime
}

func (s *Syncer) markBlank(fileID, modifiedTime string) {
	if modifiedTime == "" {
		return
	}
	s.blankMu.Lock()
	defer s.blankMu.Unlock()
	s.blankSeen[fileID] = modifiedTime
}

func (s *Syncer) clearBlank(fileID string) {
	s.blankMu.Lock()
	defer s.blankMu.Unlock()
	delete(s.blankSeen, fileID)
}

func (s *Syncer) pruneBlankSeen(present map[string]struct{}) {
	s.blankMu.Lock()
	defer s.blankMu.Unlock()
	for id := range s.blankSeen {
		if _, ok := present[id]; !ok {
			delete(s.blankSeen, id)
		}
	}
}

// ListScratchpadFiles lists non-folder files in the host's Drive scratchpad/ folder.
func (s *Syncer) ListScratchpadFiles(ctx context.Context) ([]RemoteFile, error) {
	files, err := s.api.ListFiles(ctx, s.folders.Scratchpad)
	if err != nil {
		return nil, err
	}
	out := make([]RemoteFile, 0, len(files))
	for _, f := range files {
		if f.MimeType != driveFolderMime {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// DownloadScratchpadFile downloads a file (or exports a Google Doc as text/plain)
// from Drive scratchpad/ and writes it atomically to destPath.
func (s *Syncer) DownloadScratchpadFile(ctx context.Context, name, destPath string) error {
	files, err := s.ListScratchpadFiles(ctx)
	if err != nil {
		return err
	}
	var target *RemoteFile
	for i := range files {
		if files[i].Name == name {
			target = &files[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("scratchpad file %q not found", name)
	}

	var data []byte
	if target.MimeType == googleDocMime {
		data, err = s.api.ExportGoogleDoc(ctx, target.ID)
		if err == nil {
			data = normalizeExportedGoogleDoc(data)
		}
	} else {
		data, err = s.api.DownloadFile(ctx, target.ID)
	}
	if err != nil {
		return fmt.Errorf("download scratchpad file %q: %w", name, err)
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return fmt.Errorf("create dir for %q: %w", destPath, err)
	}
	tmp := destPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open temp %q: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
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
	if err := os.Rename(tmp, destPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// OnProcessingFile queues an upload of localPath to Drive processing/.
func (s *Syncer) OnProcessingFile(_ context.Context, jobID, localPath string) {
	s.enqueue(func() {
		uploadCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := s.uploadLocalFile(uploadCtx, s.folders.Processing, localPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return
			}
			s.logger.Printf("gdrive upload processing file %q (job %s) failed: %v", localPath, jobID, err)
		}
	})
}

// OnJobCompleted queues uploading artifactFiles to Drive artifacts/, uploading
// completedFiles to Drive completed/, and deleting {jobID}_* from Drive processing/.
func (s *Syncer) OnJobCompleted(_ context.Context, jobID string, completedFiles, artifactFiles []string) {
	completedCopy := append([]string(nil), completedFiles...)
	artifactsCopy := append([]string(nil), artifactFiles...)
	s.enqueue(func() {
		opCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		for _, localPath := range artifactsCopy {
			if err := s.uploadLocalFile(opCtx, s.folders.Artifacts, localPath); err != nil {
				s.logger.Printf("gdrive upload artifact file %q (job %s) failed: %v", localPath, jobID, err)
			}
		}

		for _, localPath := range completedCopy {
			if err := s.uploadLocalFile(opCtx, s.folders.Completed, localPath); err != nil {
				s.logger.Printf("gdrive upload completed file %q (job %s) failed: %v", localPath, jobID, err)
			}
		}

		procFiles, err := s.api.ListFiles(opCtx, s.folders.Processing)
		if err != nil {
			s.logger.Printf("gdrive list processing/ for cleanup (job %s) failed: %v", jobID, err)
			return
		}
		prefix := jobID + "_"
		for _, f := range procFiles {
			if strings.HasPrefix(f.Name, prefix) {
				if delErr := s.api.DeleteFile(opCtx, f.ID); delErr != nil {
					s.logger.Printf("gdrive delete processing file %q (%s) failed: %v", f.Name, f.ID, delErr)
				}
			}
		}
	})
}

const maxBufferedUploadBytes = 4 * 1024 * 1024

func (s *Syncer) uploadLocalFile(ctx context.Context, parentID, localPath string) error {
	info, err := os.Stat(localPath)
	if err != nil {
		return fmt.Errorf("stat %q: %w", localPath, err)
	}

	if info.Size() <= maxBufferedUploadBytes {
		data, err := os.ReadFile(localPath)
		if err != nil {
			return fmt.Errorf("read %q: %w", localPath, err)
		}
		_, err = s.api.UpsertFile(ctx, parentID, filepath.Base(localPath), bytes.NewReader(data))
		return err
	}

	f, err := os.Open(localPath)
	if err != nil {
		return fmt.Errorf("open %q: %w", localPath, err)
	}
	defer f.Close()

	_, err = s.api.UpsertFile(ctx, parentID, filepath.Base(localPath), f)
	return err
}

func (s *Syncer) enqueue(fn func()) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.tasks <- fn
	s.mu.Unlock()
}

func (s *Syncer) runWorker() {
	defer close(s.workerDone)
	for fn := range s.tasks {
		fn()
	}
}

// Close stops accepting new upload tasks and waits for queued tasks to finish.
func (s *Syncer) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		close(s.tasks)
		s.mu.Unlock()
	})
	<-s.workerDone
	return nil
}

func classifyInboxEntry(f RemoteFile) (submitName string, isDoc bool, ok bool) {
	if f.MimeType == driveFolderMime || isHiddenOrTempName(f.Name) {
		return "", false, false
	}
	base := filepath.Base(f.Name)
	if f.MimeType == googleDocMime {
		ext := strings.ToLower(filepath.Ext(base))
		if ext != ".yaml" && ext != ".yml" {
			base += ".yaml"
		}
		return base, true, true
	}
	if isClaimableYAMLName(base) {
		return base, false, true
	}
	return "", false, false
}

func isHiddenOrTempName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") {
		return true
	}
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".tmp") || strings.HasSuffix(lower, ".part")
}

func isClaimableYAMLName(name string) bool {
	if isHiddenOrTempName(name) {
		return false
	}
	ext := filepath.Ext(strings.ToLower(name))
	return ext == ".yaml" || ext == ".yml"
}

func normalizeExportedGoogleDoc(raw []byte) []byte {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	text := string(raw)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	replacer := strings.NewReplacer(
		"\u201c", `"`,
		"\u201d", `"`,
		"\u2018", `'`,
		"\u2019", `'`,
		"\u00a0", " ",
	)
	text = replacer.Replace(text)

	trimmed := strings.TrimSpace(text)
	lines := strings.Split(trimmed, "\n")
	if len(lines) >= 2 &&
		strings.HasPrefix(strings.TrimSpace(lines[0]), "```") &&
		strings.TrimSpace(lines[len(lines)-1]) == "```" {
		inner := strings.Join(lines[1:len(lines)-1], "\n")
		return []byte(inner + "\n")
	}
	return []byte(text)
}

type googleDriveAPI struct {
	srv *drive.Service
}

func (g *googleDriveAPI) FindFolders(ctx context.Context, parentID, name string) ([]RemoteFile, error) {
	q := fmt.Sprintf("'%s' in parents and name = '%s' and mimeType = '%s' and trashed = false",
		escapeDriveQuery(parentID), escapeDriveQuery(name), driveFolderMime)
	return g.listByQuery(ctx, q)
}

func (g *googleDriveAPI) CreateFolder(ctx context.Context, parentID, name string) (string, error) {
	var createdID string
	err := retryAPI(ctx, 4, 250*time.Millisecond, func() error {
		f, err := g.srv.Files.Create(&drive.File{
			Name:     name,
			MimeType: driveFolderMime,
			Parents:  []string{parentID},
		}).Fields("id").Context(ctx).Do()
		if err != nil {
			return err
		}
		createdID = f.Id
		return nil
	})
	return createdID, err
}

func (g *googleDriveAPI) GetFolder(ctx context.Context, folderID string) (RemoteFile, error) {
	var out RemoteFile
	err := retryAPI(ctx, 4, 250*time.Millisecond, func() error {
		f, err := g.srv.Files.Get(folderID).Fields("id, name, mimeType, trashed").Context(ctx).Do()
		if err != nil {
			return err
		}
		if f.Trashed {
			return fmt.Errorf("folder %q is in trash", folderID)
		}
		out = RemoteFile{ID: f.Id, Name: f.Name, MimeType: f.MimeType}
		return nil
	})
	return out, err
}

func (g *googleDriveAPI) ListFiles(ctx context.Context, folderID string) ([]RemoteFile, error) {
	q := fmt.Sprintf("'%s' in parents and trashed = false", escapeDriveQuery(folderID))
	return g.listByQuery(ctx, q)
}

func (g *googleDriveAPI) listByQuery(ctx context.Context, q string) ([]RemoteFile, error) {
	var out []RemoteFile
	err := retryAPI(ctx, 4, 250*time.Millisecond, func() error {
		out = nil
		pageToken := ""
		for {
			call := g.srv.Files.List().
				Q(q).
				Fields("nextPageToken, files(id, name, mimeType, modifiedTime)").
				PageSize(1000).
				Context(ctx)
			if pageToken != "" {
				call = call.PageToken(pageToken)
			}
			resp, err := call.Do()
			if err != nil {
				return err
			}
			for _, f := range resp.Files {
				out = append(out, RemoteFile{
					ID:           f.Id,
					Name:         f.Name,
					MimeType:     f.MimeType,
					ModifiedTime: f.ModifiedTime,
				})
			}
			if resp.NextPageToken == "" {
				break
			}
			pageToken = resp.NextPageToken
		}
		return nil
	})
	return out, err
}

func (g *googleDriveAPI) DownloadFile(ctx context.Context, fileID string) ([]byte, error) {
	var data []byte
	err := retryAPI(ctx, 4, 250*time.Millisecond, func() error {
		resp, err := g.srv.Files.Get(fileID).Context(ctx).Download()
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		data = b
		return nil
	})
	return data, err
}

func (g *googleDriveAPI) ExportGoogleDoc(ctx context.Context, fileID string) ([]byte, error) {
	var data []byte
	err := retryAPI(ctx, 4, 250*time.Millisecond, func() error {
		resp, err := g.srv.Files.Export(fileID, "text/plain").Context(ctx).Download()
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		data = b
		return nil
	})
	return data, err
}

func (g *googleDriveAPI) MoveAndRenameFile(ctx context.Context, fileID, oldParentID, newParentID, newName string) error {
	return retryAPI(ctx, 4, 250*time.Millisecond, func() error {
		_, err := g.srv.Files.Update(fileID, &drive.File{Name: newName}).
			AddParents(newParentID).
			RemoveParents(oldParentID).
			Fields("id, name, parents").
			Context(ctx).
			Do()
		return err
	})
}

func (g *googleDriveAPI) UpsertFile(ctx context.Context, parentID, name string, r io.Reader) (string, error) {
	q := fmt.Sprintf("'%s' in parents and name = '%s' and trashed = false",
		escapeDriveQuery(parentID), escapeDriveQuery(name))
	existing, err := g.listByQuery(ctx, q)
	if err != nil {
		return "", err
	}

	var fileID string
	err = retryAPI(ctx, 4, 250*time.Millisecond, func() error {
		if seeker, ok := r.(io.Seeker); ok {
			if _, sErr := seeker.Seek(0, io.SeekStart); sErr != nil {
				return sErr
			}
		}
		if len(existing) > 0 {
			f, uErr := g.srv.Files.Update(existing[0].ID, &drive.File{}).
				Media(r).
				Fields("id").
				Context(ctx).
				Do()
			if uErr != nil {
				return uErr
			}
			fileID = f.Id
			return nil
		}
		f, cErr := g.srv.Files.Create(&drive.File{
			Name:    name,
			Parents: []string{parentID},
		}).Media(r).Fields("id").Context(ctx).Do()
		if cErr != nil {
			return cErr
		}
		fileID = f.Id
		return nil
	})
	return fileID, err
}

func (g *googleDriveAPI) DeleteFile(ctx context.Context, fileID string) error {
	return retryAPI(ctx, 4, 250*time.Millisecond, func() error {
		err := g.srv.Files.Delete(fileID).Context(ctx).Do()
		if err != nil {
			var gErr *googleapi.Error
			if errors.As(err, &gErr) && gErr.Code == 404 {
				return nil
			}
		}
		return err
	})
}

func escapeDriveQuery(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `'`, `\'`)
}

func retryAPI(ctx context.Context, maxRetries int, initialBackoff time.Duration, op func() error) error {
	backoff := initialBackoff
	var err error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = op()
		if err == nil {
			return nil
		}
		if attempt == maxRetries || !isRetryableGoogleErr(err) {
			break
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff > 5*time.Second {
			backoff = 5 * time.Second
		}
	}
	return err
}

func isRetryableGoogleErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var gErr *googleapi.Error
	if errors.As(err, &gErr) {
		if gErr.Code == 429 || gErr.Code >= 500 {
			return true
		}
		if gErr.Code == 403 {
			msg := strings.ToLower(gErr.Message)
			if strings.Contains(msg, "ratelimit") || strings.Contains(msg, "rate limit") || strings.Contains(msg, "backend") {
				return true
			}
		}
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, io.ErrUnexpectedEOF)
}
