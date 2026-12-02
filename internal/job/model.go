package job

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

const jobIDTimeLayout = "20060102T150405Z"

// InputYAML represents the schema of a YAML job file dropped into inbox/.
type InputYAML struct {
	Command        string `yaml:"command"`
	Shell          string `yaml:"shell,omitempty"`
	WorkingDir     string `yaml:"working_dir,omitempty"`
	TimeoutSeconds int    `yaml:"timeout_seconds,omitempty"`
	RunAsUser      string `yaml:"run_as_user,omitempty"`
}

// ProcessingYAML represents the metadata file created in processing/ (and moved to completed/).
type ProcessingYAML struct {
	InputFileName   string   `yaml:"input file name"`
	CommandScript   string   `yaml:"command script"`
	JobID           string   `yaml:"job_id"`
	Shell           string   `yaml:"shell"`
	RunAsUser       string   `yaml:"run_as_user,omitempty"`
	RunAsMode       string   `yaml:"run_as_mode,omitempty"`
	Status          string   `yaml:"status"`
	PID             int      `yaml:"pid,omitempty"`
	StartedUTC      string   `yaml:"started_utc"`
	FinishedUTC     string   `yaml:"finished_utc,omitempty"`
	Duration        string   `yaml:"duration,omitempty"`
	ExitCode        *int     `yaml:"exit_code,omitempty"`
	ArchivedInput   string   `yaml:"archived_input,omitempty"`
	ConsolidatedLog string   `yaml:"consolidated_log,omitempty"`
	LogPartsCount   int      `yaml:"log_parts_count,omitempty"`
	Artifacts       []string `yaml:"artifacts,omitempty"`
	Error           string   `yaml:"error,omitempty"`
}

// IDGenerator produces collision-safe UTC timestamp job IDs.
type IDGenerator struct {
	mu        sync.Mutex
	lastBase  string
	seq       int
	checkDirs []string
	nowFunc   func() time.Time
}

// NewIDGenerator returns an IDGenerator that checks checkDirs for existing files
// with the same prefix before issuing a new job ID.
func NewIDGenerator(checkDirs ...string) *IDGenerator {
	return &IDGenerator{
		checkDirs: checkDirs,
		nowFunc:   func() time.Time { return time.Now().UTC() },
	}
}

// Next returns a unique UTC timestamp ID such as 20261130T180501Z (or _2, _3 on collision).
func (g *IDGenerator) Next() string {
	g.mu.Lock()
	defer g.mu.Unlock()

	base := g.nowFunc().UTC().Format(jobIDTimeLayout)
	if base == g.lastBase {
		g.seq++
	} else {
		g.lastBase = base
		g.seq = 1
	}

	for {
		candidate := base
		if g.seq > 1 {
			candidate = fmt.Sprintf("%s_%d", base, g.seq)
		}
		if !g.existsInDirs(candidate) {
			return candidate
		}
		g.seq++
	}
}

func (g *IDGenerator) existsInDirs(jobID string) bool {
	patternSuffix := jobID + "_*"
	for _, dir := range g.checkDirs {
		if dir == "" {
			continue
		}
		matches, err := filepath.Glob(filepath.Join(dir, patternSuffix))
		if err == nil && len(matches) > 0 {
			return true
		}
	}
	return false
}

// WriteYAMLAtomic serializes v as YAML to a temporary file and atomically renames it to path.
func WriteYAMLAtomic(path string, v any) error {
	data, err := yaml.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal yaml for %q: %w", path, err)
	}

	tmpPath := path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open temp yaml %q: %w", tmpPath, err)
	}

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp yaml %q: %w", tmpPath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp yaml %q: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp yaml %q: %w", tmpPath, err)
	}
	if err := RetryFileOp(5, 50*time.Millisecond, func() error {
		return os.Rename(tmpPath, path)
	}); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename temp yaml %q -> %q: %w", tmpPath, path, err)
	}
	return nil
}

// RetryFileOp executes op and retries transient failures up to maxRetries times
// using exponential backoff starting at initialBackoff and capped at 2s.
func RetryFileOp(maxRetries int, initialBackoff time.Duration, op func() error) error {
	if maxRetries < 0 {
		maxRetries = 0
	}
	if initialBackoff <= 0 {
		initialBackoff = 100 * time.Millisecond
	}

	backoff := initialBackoff
	var err error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		err = op()
		if err == nil {
			return nil
		}
		if attempt == maxRetries {
			break
		}
		time.Sleep(backoff)
		backoff *= 2
		if backoff > 2*time.Second {
			backoff = 2 * time.Second
		}
	}
	return err
}

// MoveFile moves src to dst with default retry settings.
func MoveFile(src, dst string) error {
	return MoveFileWithRetry(src, dst, 5, 100*time.Millisecond)
}

// MoveFileWithRetry moves src to dst, retrying transient failures (such as
// Windows sharing locks) with exponential backoff, and falling back to copy+remove
// across filesystems.
func MoveFileWithRetry(src, dst string, maxRetries int, initialBackoff time.Duration) error {
	return RetryFileOp(maxRetries, initialBackoff, func() error {
		return moveFileOnce(src, dst)
	})
}

// RemoveFileWithRetry removes path with exponential backoff, treating os.ErrNotExist as success.
func RemoveFileWithRetry(path string, maxRetries int, initialBackoff time.Duration) error {
	return RetryFileOp(maxRetries, initialBackoff, func() error {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
}

// moveFileOnce moves src to dst, falling back to copy+sync+remove if os.Rename fails
// (for example across different filesystems or mount points).
func moveFileOnce(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}

	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source %q for move: %w", src, err)
	}
	info, statErr := in.Stat()
	mode := os.FileMode(0o600)
	if statErr == nil {
		mode = info.Mode().Perm()
	}

	tmpDst := dst + ".tmp"
	out, err := os.OpenFile(tmpDst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		_ = in.Close()
		return fmt.Errorf("create temp dest %q for move: %w", tmpDst, err)
	}

	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = in.Close()
		_ = os.Remove(tmpDst)
		return fmt.Errorf("copy %q -> %q: %w", src, tmpDst, err)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = in.Close()
		_ = os.Remove(tmpDst)
		return fmt.Errorf("sync %q: %w", tmpDst, err)
	}
	if err := out.Close(); err != nil {
		_ = in.Close()
		_ = os.Remove(tmpDst)
		return fmt.Errorf("close %q: %w", tmpDst, err)
	}
	if err := in.Close(); err != nil {
		_ = os.Remove(tmpDst)
		return fmt.Errorf("close source %q: %w", src, err)
	}
	if err := os.Rename(tmpDst, dst); err != nil {
		_ = os.Remove(tmpDst)
		return fmt.Errorf("rename %q -> %q: %w", tmpDst, dst, err)
	}
	if err := os.Remove(src); err != nil {
		return fmt.Errorf("remove source %q after copy: %w", src, err)
	}
	return nil
}
