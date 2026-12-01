package job

import "context"

// RemoteSync receives job lifecycle events so an external store (such as Google Drive)
// can mirror processing/ artifacts, completed/ outputs, and supplementary job artifacts
// without blocking execution.
type RemoteSync interface {
	OnProcessingFile(ctx context.Context, jobID, localPath string)
	OnJobCompleted(ctx context.Context, jobID string, completedFiles, artifactFiles []string)
}

// NoopSync is the default RemoteSync when no remote sync backend is enabled.
type NoopSync struct{}

func (NoopSync) OnProcessingFile(context.Context, string, string)             {}
func (NoopSync) OnJobCompleted(context.Context, string, []string, []string) {}
