package domain

import (
	"context"
	"time"
)

// Mutation job states. Pending and retry jobs are claimable; running jobs are
// held by one worker; succeeded/failed/unknown/superseded are terminal.
const (
	MutationJobPending    = "pending"
	MutationJobRunning    = "running"
	MutationJobRetry      = "retry"
	MutationJobSucceeded  = "succeeded"
	MutationJobFailed     = "failed"
	MutationJobUnknown    = "unknown"
	MutationJobSuperseded = "superseded"
)

// MutationJob is one durable provider mutation accepted from a client.
// The local confirmed cache is updated only after the provider confirms the
// operation or fails permanently.
type MutationJob struct {
	Seq         int64  `json:"-"`
	ID          string `json:"id"`
	RequestID   string `json:"requestId,omitempty"`
	RequestHash string `json:"-"`
	MailboxID   string `json:"mailboxId"`
	MessageID   string `json:"messageId"`
	ProviderID  string `json:"providerId"`
	Op          string `json:"op"`
	FolderID    string `json:"folderId,omitempty"`
	// FolderLabelID is the client-visible local folder id used for cache
	// membership adjustments when the worker settles a move/label job.
	FolderLabelID string    `json:"-"`
	State         string    `json:"state"`
	Attempts      int       `json:"attempts"`
	LastError     string    `json:"error,omitempty"`
	Unsupported   bool      `json:"unsupported,omitempty"`
	NextAttemptAt time.Time `json:"nextAttemptAt,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
	FinishedAt    time.Time `json:"finishedAt,omitempty"`
}

// MutationQueueQuery filters job queries.
type MutationQueueQuery struct {
	MailboxID       string
	IncludeTerminal bool
	Since           time.Time
	Limit           int
}

// MutationQueueRepo persists durable mail mutation jobs.
type MutationQueueRepo interface {
	EnqueueMutationJobs(ctx context.Context, jobs []MutationJob) error
	ListMutationJobsByRequest(ctx context.Context, requestID string) ([]MutationJob, error)
	GetMutationJob(ctx context.Context, id string) (*MutationJob, error)
	ListMutationJobs(ctx context.Context, query MutationQueueQuery) ([]MutationJob, error)
	ListRunningMutationJobs(ctx context.Context) ([]MutationJob, error)
	ClaimDueMutationJobs(ctx context.Context, now time.Time, limit int) ([]MutationJob, error)
	UpdateMutationJob(ctx context.Context, job *MutationJob) error
	ResolveFollowingMutationJobs(ctx context.Context, mailboxID, providerID string, seq int64, state, lastError string, now time.Time) (int64, error)
	DeleteMutationJobsByMailbox(ctx context.Context, mailboxID string) error
	PruneFinishedMutationJobs(ctx context.Context, before time.Time) error
}

// MutationQueueStore is implemented by stores that can persist mutation jobs.
// It is deliberately optional so test doubles of Store stay small.
type MutationQueueStore interface {
	MutationJobs() MutationQueueRepo
}
