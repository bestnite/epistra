package domain

import (
	"context"
	"time"
)

// Content job sources.
const (
	ContentSourceArrival = "arrival"
	ContentSourceArchive = "archive"
)

// Content job states.
const (
	ContentJobPending = "pending"
	ContentJobRunning = "running"
	ContentJobDone    = "done"
	ContentJobFailed  = "failed"
)

// ContentJob is one durable body-prefetch task for a message. Arrival jobs are
// created when a new message is detected; archive jobs are created by the
// full-history archive and double as the durable archive-membership marker.
type ContentJob struct {
	ID            string    `json:"id"`
	MailboxID     string    `json:"mailboxId"`
	MessageID     string    `json:"messageId"`
	ProviderID    string    `json:"providerId"`
	FolderID      string    `json:"folderId,omitempty"`
	Source        string    `json:"source"`
	State         string    `json:"state"`
	Attempts      int       `json:"attempts"`
	Bytes         int64     `json:"bytes"`
	LastError     string    `json:"lastError,omitempty"`
	NextAttemptAt time.Time `json:"nextAttemptAt,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
	FinishedAt    time.Time `json:"finishedAt,omitempty"`
}

// ContentJobCounts aggregates content jobs for one mailbox and source.
type ContentJobCounts struct {
	Total   int64 `json:"total"`
	Done    int64 `json:"done"`
	Failed  int64 `json:"failed"`
	Pending int64 `json:"pending"`
	Bytes   int64 `json:"bytes"`
}

// ContentQueueRepo persists durable content-prefetch jobs.
type ContentQueueRepo interface {
	EnqueueContentJob(ctx context.Context, job *ContentJob) (inserted bool, err error)
	ResetRunningContentJobs(ctx context.Context) error
	ListDueContentJobs(ctx context.Context, mailboxID string, now time.Time, limit int) ([]ContentJob, error)
	FinishContentJob(ctx context.Context, id, state string, attempts int, bytes int64, lastError string, nextAttemptAt time.Time) error
	CountContentJobs(ctx context.Context, mailboxID, source string) (ContentJobCounts, error)
	HasPendingContentJobs(ctx context.Context, mailboxID, source string) (bool, error)
	ArchiveFolderCounts(ctx context.Context, mailboxID, source string) ([]ArchiveFolderProgress, error)
	ListFailedContentJobs(ctx context.Context, mailboxID, source string, limit int) ([]ContentJob, error)
	RetryFailedContentJobs(ctx context.Context, mailboxID, source string) (int64, error)
	DeleteContentJobsByMailbox(ctx context.Context, mailboxID string) error
}

// ContentQueueStore is implemented by stores that can persist content jobs.
// It is deliberately separate from Store so optional features do not change
// every test double of the core persistence contract.
type ContentQueueStore interface {
	ContentJobs() ContentQueueRepo
}

// ArchiveStates are persisted in meta JSON by the archive worker.
const (
	ArchiveEnumerating = "enumerating"
	ArchiveRunning     = "running"
	ArchivePaused      = "paused"
	ArchiveDone        = "done"
	ArchiveFailed      = "failed"
)

// ArchiveState is the persisted control state for one mailbox's initial
// archive. Counts are derived from content_jobs so they survive restarts.
type ArchiveState struct {
	Status          string    `json:"status"`
	EnumerationDone bool      `json:"enumerationDone,omitempty"`
	Since           time.Time `json:"since,omitempty"`
	LastError       string    `json:"lastError,omitempty"`
	NextAttemptAt   time.Time `json:"nextAttemptAt,omitempty"`
	StartedAt       time.Time `json:"startedAt,omitempty"`
	UpdatedAt       time.Time `json:"updatedAt,omitempty"`
	FinishedAt      time.Time `json:"finishedAt,omitempty"`
}

// ArchiveProgress is the API-facing progress snapshot for one mailbox.
type ArchiveProgress struct {
	Status          string                  `json:"status"`
	EnumerationDone bool                    `json:"enumerationDone"`
	Since           *time.Time              `json:"since,omitempty"`
	Total           int64                   `json:"total"`
	Processed       int64                   `json:"processed"`
	Failed          int64                   `json:"failed"`
	Pending         int64                   `json:"pending"`
	Bytes           int64                   `json:"bytes"`
	LastError       string                  `json:"lastError,omitempty"`
	StartedAt       time.Time               `json:"startedAt,omitempty"`
	UpdatedAt       time.Time               `json:"updatedAt,omitempty"`
	FinishedAt      time.Time               `json:"finishedAt,omitempty"`
	Folders         []ArchiveFolderProgress `json:"folders,omitempty"`
	Failures        []ArchiveFailure        `json:"failures,omitempty"`
}

// ArchiveFolderProgress is the per-folder slice of an archive.
type ArchiveFolderProgress struct {
	FolderID  string `json:"folderId,omitempty"`
	Name      string `json:"name,omitempty"`
	Total     int64  `json:"total"`
	Processed int64  `json:"processed"`
	Failed    int64  `json:"failed"`
	Pending   int64  `json:"pending"`
	Bytes     int64  `json:"bytes"`
}

// ArchiveFailure is one failed job surfaced in the progress detail panel.
type ArchiveFailure struct {
	MessageID string `json:"messageId"`
	FolderID  string `json:"folderId,omitempty"`
	Error     string `json:"error"`
}
