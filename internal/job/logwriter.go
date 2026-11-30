package job

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// JobHeader captures metadata written at the start of part 1 of a job's log.
type JobHeader struct {
	JobID      string
	InputFile  string
	ScriptName string
	Shell      string
	StartedUTC time.Time
}

// PartLogWriter streams job output into time-sliced {jobID}_output_part{n}.log files,
// flushing periodically and recording explicit markers during silent intervals.
type PartLogWriter struct {
	dir           string
	jobID         string
	flushInterval time.Duration
	rotInterval   time.Duration

	mu                       sync.Mutex
	partNum                  int
	file                     *os.File
	bw                       *bufio.Writer
	wroteOutputInCurrentPart bool
	closed                   bool
	lastErr                  error
	onPartClosed             func(partPath string)

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

// SetOnPartClosed registers an optional callback invoked whenever a time-sliced
// part log file is closed during rotation.
func (w *PartLogWriter) SetOnPartClosed(fn func(partPath string)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onPartClosed = fn
}

// NewPartLogWriter creates a PartLogWriter starting at part 1 and launches its
// periodic flush and rotation loop.
func NewPartLogWriter(dir, jobID string, flushInterval, rotInterval time.Duration, header JobHeader) (*PartLogWriter, error) {
	w := &PartLogWriter{
		dir:           dir,
		jobID:         jobID,
		flushInterval: flushInterval,
		rotInterval:   rotInterval,
		partNum:       1,
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}

	if err := w.openPartLocked(1); err != nil {
		return nil, err
	}

	startHeader := fmt.Sprintf(
		"=== Job Start ===\nJob ID: %s\nInput File: %s\nScript: %s\nShell: %s\nStarted UTC: %s\n=================\n",
		header.JobID,
		header.InputFile,
		header.ScriptName,
		header.Shell,
		header.StartedUTC.UTC().Format(time.RFC3339),
	)
	if _, err := w.bw.WriteString(startHeader); err != nil {
		_ = w.file.Close()
		return nil, fmt.Errorf("write log header: %w", err)
	}
	if err := w.bw.Flush(); err != nil {
		_ = w.file.Close()
		return nil, fmt.Errorf("flush log header: %w", err)
	}

	go w.loop()
	return w, nil
}

func (w *PartLogWriter) openPartLocked(part int) error {
	path := PartLogPath(w.dir, w.jobID, part)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open log part %q: %w", path, err)
	}
	w.file = f
	w.bw = bufio.NewWriterSize(f, 32*1024)
	w.wroteOutputInCurrentPart = false
	return nil
}

// PartLogPath returns the path for part n of jobID inside dir.
func PartLogPath(dir, jobID string, part int) string {
	return filepath.Join(dir, fmt.Sprintf("%s_output_part%d.log", jobID, part))
}

func (w *PartLogWriter) loop() {
	defer close(w.doneCh)

	flushTicker := time.NewTicker(w.flushInterval)
	defer flushTicker.Stop()

	rotTicker := time.NewTicker(w.rotInterval)
	defer rotTicker.Stop()

	for {
		select {
		case <-w.stopCh:
			return
		case <-flushTicker.C:
			w.flush()
		case <-rotTicker.C:
			w.rotate()
		}
	}
}

func (w *PartLogWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.bw == nil {
		return
	}
	if err := w.bw.Flush(); err != nil && w.lastErr == nil {
		w.lastErr = err
	}
}

func (w *PartLogWriter) rotate() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}

	if !w.wroteOutputInCurrentPart {
		marker := fmt.Sprintf("[%s] [INFO] No output during this interval (part %d)\n", time.Now().UTC().Format(time.RFC3339), w.partNum)
		if _, err := w.bw.WriteString(marker); err != nil && w.lastErr == nil {
			w.lastErr = err
		}
	}

	closedPath := PartLogPath(w.dir, w.jobID, w.partNum)
	if err := w.closeCurrentLocked(); err != nil && w.lastErr == nil {
		w.lastErr = err
	}

	w.partNum++
	if err := w.openPartLocked(w.partNum); err != nil {
		if w.lastErr == nil {
			w.lastErr = err
		}
		w.closed = true
	}
	cb := w.onPartClosed
	w.mu.Unlock()

	if cb != nil {
		cb(closedPath)
	}
}

func (w *PartLogWriter) closeCurrentLocked() error {
	if w.bw != nil {
		if err := w.bw.Flush(); err != nil {
			_ = w.file.Close()
			w.bw = nil
			w.file = nil
			return err
		}
		w.bw = nil
	}
	if w.file != nil {
		_ = w.file.Sync()
		err := w.file.Close()
		w.file = nil
		return err
	}
	return nil
}

// WriteLine writes a single line from stream ("OUT", "ERR", or "INFO") with a UTC timestamp.
func (w *PartLogWriter) WriteLine(stream, line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.bw == nil {
		return
	}
	ts := time.Now().UTC().Format(time.RFC3339)
	if _, err := fmt.Fprintf(w.bw, "[%s] [%s] %s\n", ts, stream, line); err != nil && w.lastErr == nil {
		w.lastErr = err
	}
	w.wroteOutputInCurrentPart = true
}

// Finish stops background tickers, writes an empty-interval marker if needed,
// appends the job footer and status line, and closes the active file.
func (w *PartLogWriter) Finish(scriptFileName string, exitCode int, duration time.Duration, runErr error) (int, error) {
	w.stopOnce.Do(func() {
		close(w.stopCh)
	})
	<-w.doneCh

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return w.partNum, w.lastErr
	}

	if !w.wroteOutputInCurrentPart {
		marker := fmt.Sprintf("[%s] [INFO] No output during this interval (part %d)\n", time.Now().UTC().Format(time.RFC3339), w.partNum)
		if _, err := w.bw.WriteString(marker); err != nil && w.lastErr == nil {
			w.lastErr = err
		}
	}

	statusLine := fmt.Sprintf("%s failed", scriptFileName)
	if exitCode == 0 && runErr == nil {
		statusLine = fmt.Sprintf("%s ended successfully", scriptFileName)
	}

	var footer strings.Builder
	footer.WriteString("\n=== Job End ===\n")
	footer.WriteString(fmt.Sprintf("Finished UTC: %s\n", time.Now().UTC().Format(time.RFC3339)))
	footer.WriteString(fmt.Sprintf("Duration: %s\n", duration.Round(time.Millisecond)))
	footer.WriteString(fmt.Sprintf("Exit Code: %d\n", exitCode))
	if runErr != nil {
		footer.WriteString(fmt.Sprintf("Error: %v\n", runErr))
	}
	footer.WriteString(statusLine)
	footer.WriteString("\n")

	if _, err := w.bw.WriteString(footer.String()); err != nil && w.lastErr == nil {
		w.lastErr = err
	}
	if err := w.closeCurrentLocked(); err != nil && w.lastErr == nil {
		w.lastErr = err
	}
	w.closed = true
	return w.partNum, w.lastErr
}

type logPart struct {
	num  int
	name string
	path string
}

// FindLogParts returns all {jobID}_output_part{n}.log files in dir sorted numerically ascending.
func FindLogParts(dir, jobID string) ([]logPart, error) {
	prefix := jobID + "_output_part"
	suffix := ".log"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read dir %q for log parts: %w", dir, err)
	}

	var parts []logPart
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		numStr := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
		n, err := strconv.Atoi(numStr)
		if err != nil {
			continue
		}
		parts = append(parts, logPart{
			num:  n,
			name: name,
			path: filepath.Join(dir, name),
		})
	}

	sort.Slice(parts, func(i, j int) bool {
		return parts[i].num < parts[j].num
	})
	return parts, nil
}

// ConsolidateLogs merges all {jobID}_output_part*.log files from processingDir in
// numeric order into destPath atomically, returning the source part paths.
func ConsolidateLogs(processingDir, jobID, destPath string) ([]string, error) {
	parts, err := FindLogParts(processingDir, jobID)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("no log part files found for job %s in %q", jobID, processingDir)
	}

	tmpPath := destPath + ".tmp"
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open consolidated log %q: %w", tmpPath, err)
	}

	bw := bufio.NewWriterSize(out, 64*1024)
	srcPaths := make([]string, 0, len(parts))
	multiPart := len(parts) > 1

	for i, p := range parts {
		srcPaths = append(srcPaths, p.path)
		if multiPart {
			sep := fmt.Sprintf("--- [part %d: %s] ---\n", p.num, p.name)
			if i > 0 {
				sep = "\n" + sep
			}
			if _, err := bw.WriteString(sep); err != nil {
				_ = out.Close()
				_ = os.Remove(tmpPath)
				return nil, fmt.Errorf("write separator to %q: %w", tmpPath, err)
			}
		}

		in, err := os.Open(p.path)
		if err != nil {
			_ = out.Close()
			_ = os.Remove(tmpPath)
			return nil, fmt.Errorf("open log part %q: %w", p.path, err)
		}
		if _, err := io.Copy(bw, in); err != nil {
			_ = in.Close()
			_ = out.Close()
			_ = os.Remove(tmpPath)
			return nil, fmt.Errorf("copy log part %q: %w", p.path, err)
		}
		_ = in.Close()
	}

	if err := bw.Flush(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("flush consolidated log %q: %w", tmpPath, err)
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("sync consolidated log %q: %w", tmpPath, err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("close consolidated log %q: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("rename consolidated log %q -> %q: %w", tmpPath, destPath, err)
	}

	return srcPaths, nil
}
