package domain

import (
	"context"
	"time"
)

// Store is the single persistence contract used by every service. The
// pure-Go SQLite implementation satisfies it and is exercised by the shared
// behavioral tests.
//
// InTx runs fn inside one transaction and hands it a tx-scoped Store. If the
// Store is already tx-scoped, fn runs inside the existing transaction. Provider
// or network calls must never happen inside fn.
type Store interface {
	Ping(ctx context.Context) error
	Migrate(ctx context.Context) error
	Close() error
	InTx(ctx context.Context, fn func(Store) error) error
	Meta() MetaRepo
	Mailboxes() MailboxRepo
	Folders() FolderRepo
	Messages() MessageRepo
	SyncStates() SyncStateRepo
	Arrivals() ArrivalRepo
	Settings() SettingRepo
	Drafts() DraftRepo
	Uploads() UploadRepo
	Attempts() AttemptRepo
	Destinations() DestinationRepo
	Rules() RuleRepo
	Jobs() JobRepo
	Links() LinkRepo
	Sessions() SessionRepo
	OAuthStates() OAuthStateRepo
	Unsubscribes() UnsubscribeRepo
	Receipts() ReceiptRepo
	Stats() StatsRepo
	MCPTokens() MCPTokenRepo
	AISummaries() AISummaryRepo
	AIConfig() AIConfigRepo
}

// MailboxBatchReader is an optional store capability that loads mailbox view
// inputs in bulk so list endpoints avoid one query per mailbox. Callers fall
// back to per-mailbox reads when a store does not implement it.
type MailboxBatchReader interface {
	// CredentialMailboxIDs reports which mailboxes have a stored credential
	// without reading or decrypting ciphertext.
	CredentialMailboxIDs(ctx context.Context, mailboxIDs []string) (map[string]bool, error)
	// ListFoldersByMailbox returns folders for each requested mailbox in the
	// same order as ListFolders.
	ListFoldersByMailbox(ctx context.Context, mailboxIDs []string) (map[string][]Folder, error)
}

// MetaKeyReader is an optional store capability for batch-checking meta keys
// by prefix. Status polling uses it to skip per-mailbox progress probes when
// no durable state exists.
type MetaKeyReader interface {
	// MetaKeysByPrefix returns the set of stored meta keys that start with any
	// of the given prefixes.
	MetaKeysByPrefix(ctx context.Context, prefixes []string) (map[string]bool, error)
}

type MetaRepo interface {
	Get(ctx context.Context, key string) (string, error)
	Set(ctx context.Context, key, value string) error
	Delete(ctx context.Context, key string) error
}

type MailboxRepo interface {
	CreateMailbox(ctx context.Context, m *Mailbox) error
	UpdateMailbox(ctx context.Context, m *Mailbox) error
	GetMailbox(ctx context.Context, id string) (*Mailbox, error)
	ListMailboxes(ctx context.Context) ([]Mailbox, error)
	DeleteMailbox(ctx context.Context, id string) error
	GetCredential(ctx context.Context, mailboxID string) (*MailboxCredential, error)
	PutCredential(ctx context.Context, c *MailboxCredential) error
	DeleteCredential(ctx context.Context, mailboxID string) error
}

type FolderRepo interface {
	// ReplaceFolders upserts the given folders and removes rows for the same
	// mailbox that are absent from the list.
	ReplaceFolders(ctx context.Context, mailboxID string, folders []Folder) error
	ListFolders(ctx context.Context, mailboxID string) ([]Folder, error)
	GetFolder(ctx context.Context, mailboxID, providerID string) (*Folder, error)
	// UpdateFolderCounts changes only the provider-reported counts for one
	// folder, leaving names, roles and other folders untouched.
	UpdateFolderCounts(ctx context.Context, mailboxID, providerID string, total, unread int, countsKnown bool, updatedAt time.Time) error
	// AdjustFolderUnread shifts one folder's unread count by delta without
	// touching totals or other folders. Unknown counts stay untouched and the
	// result never drops below zero. A later flagsync snapshot remains the
	// authoritative value.
	AdjustFolderUnread(ctx context.Context, mailboxID, providerID string, delta int, updatedAt time.Time) error
	// AdjustFolderCounts shifts one folder's unread and total counts by the
	// given deltas without touching other folders. Unknown counts stay
	// untouched and neither result drops below zero. A later flagsync
	// snapshot remains the authoritative value.
	AdjustFolderCounts(ctx context.Context, mailboxID, providerID string, unreadDelta, totalDelta int, updatedAt time.Time) error
	DeleteFolders(ctx context.Context, mailboxID string) error
}

type MessageQuery struct {
	MailboxID   string
	ThreadKey   string // optional exact conversation key within MailboxID
	FolderID    string // provider folder id; requires MailboxID when set
	FolderRole  FolderRole
	UnreadOnly  bool
	FlaggedOnly bool
	Search      string // case-insensitive substring over subject/from/recipient/snippet
	BeforeTime  time.Time
	BeforeID    string
	Limit       int
}

type MessageRepo interface {
	UpsertMessage(ctx context.Context, m *MessageMeta) error
	UpsertMessages(ctx context.Context, msgs []MessageMeta) error
	GetMessage(ctx context.Context, id string) (*MessageMeta, error)
	GetMessageByProviderID(ctx context.Context, mailboxID, providerID string) (*MessageMeta, error)
	ListMessages(ctx context.Context, q MessageQuery) ([]MessageMeta, error)
	// ListMessageFlags returns only identity and flags for diffing a provider
	// snapshot. An empty folderID selects the whole mailbox.
	ListMessageFlags(ctx context.Context, mailboxID, folderID string) ([]MessageFlagRow, error)
	ListThreads(ctx context.Context, q MessageQuery) ([]MessageThread, error)
	UpdateFlags(ctx context.Context, id string, unread, flagged bool) error
	SetFolderMembership(ctx context.Context, id string, folderIDs []string) error
	RemoveFromFolder(ctx context.Context, mailboxID, folderID string, messageIDs []string) error
	DeleteMessage(ctx context.Context, id string) error
	DeleteMessagesByMailbox(ctx context.Context, mailboxID string) error
	PruneMessages(ctx context.Context, mailboxID string, cutoff time.Time) (int64, error)
	CountMessages(ctx context.Context, mailboxID string) (int64, error)
}

type SyncStateRepo interface {
	GetSyncState(ctx context.Context, mailboxID, scope, folderID string) (*SyncState, error)
	PutSyncState(ctx context.Context, st *SyncState) error
	ListSyncStates(ctx context.Context, mailboxID string) ([]SyncState, error)
	ListInboxStates(ctx context.Context) ([]SyncState, error)
	DeleteSyncStates(ctx context.Context, mailboxID string) error
}

type ArrivalRepo interface {
	// ClaimArrival inserts rec if (mailbox_id, provider_id) is new and returns
	// inserted=true. Otherwise it returns the existing ledger row untouched.
	ClaimArrival(ctx context.Context, rec *ArrivalRecord) (inserted bool, existing *ArrivalRecord, err error)
	InsertArrival(ctx context.Context, rec *ArrivalRecord) error
	GetArrivalByProviderID(ctx context.Context, mailboxID, providerID string) (*ArrivalRecord, error)
	SetArrivalJobs(ctx context.Context, id string, destIDs, jobIDs []string) error
	ListArrivals(ctx context.Context, mailboxID string, limit int) ([]ArrivalRecord, error)
	DeleteArrivals(ctx context.Context, mailboxID string) error
}

type SettingRepo interface {
	Get(ctx context.Context, scope, ownerID, key string) (*Setting, error)
	Put(ctx context.Context, s *Setting) error
	Delete(ctx context.Context, scope, ownerID, key string) error
	List(ctx context.Context, scope, ownerID string) ([]Setting, error)
	DeleteOwner(ctx context.Context, ownerID string) error
}

type DraftRepo interface {
	CreateDraft(ctx context.Context, d *Draft) error
	GetDraft(ctx context.Context, id string) (*Draft, error)
	ListDrafts(ctx context.Context, mailboxID string, limit, offset int) ([]Draft, error)
	// UpdateDraft applies the update only when the stored version equals
	// expectedVersion. On mismatch it returns ErrConflict.
	UpdateDraft(ctx context.Context, d *Draft, expectedVersion int64) error
	DeleteDraft(ctx context.Context, id string) error
	CountDraftsByMailbox(ctx context.Context, mailboxID string) (int, error)
	// CountEditableDrafts counts only status "draft" rows. An empty mailboxID
	// counts across every mailbox.
	CountEditableDrafts(ctx context.Context, mailboxID string) (int, error)
}

type UploadRepo interface {
	CreateUpload(ctx context.Context, u *Upload) error
	GetUpload(ctx context.Context, id string) (*Upload, error)
	ListUploads(ctx context.Context, draftID string) ([]Upload, error)
	UpdateUpload(ctx context.Context, u *Upload) error
	DeleteUpload(ctx context.Context, id string) error
	ListAllUploads(ctx context.Context) ([]Upload, error)
	SetUploadDraft(ctx context.Context, id, draftID string) error
}

type AttemptQuery struct {
	MailboxID      string
	DraftID        string
	Statuses       []string
	UnresolvedOnly bool
	Limit          int
}

type AttemptRepo interface {
	CreateAttempt(ctx context.Context, a *SendAttempt) error
	GetAttempt(ctx context.Context, id string) (*SendAttempt, error)
	GetAttemptByIdempotencyKey(ctx context.Context, draftID, key string) (*SendAttempt, error)
	GetPendingAttemptForRevision(ctx context.Context, draftID string, version int64) (*SendAttempt, error)
	ListAttempts(ctx context.Context, q AttemptQuery) ([]SendAttempt, error)
	UpdateAttempt(ctx context.Context, a *SendAttempt) error
	DeleteAttemptsByMailbox(ctx context.Context, mailboxID string) error
	CountUnresolvedByMailbox(ctx context.Context, mailboxID string) (int, error)
	// MarkPendingUnknown resolves attempts left pending by a restart as unknown.
	MarkPendingUnknown(ctx context.Context) (int64, error)
}

type DestinationRepo interface {
	CreateDestination(ctx context.Context, d *Destination) error
	UpdateDestination(ctx context.Context, d *Destination) error
	// UpdateDestinationIfUnchanged writes d only when the stored row still
	// matches expected, returning ErrConflict when another update won.
	UpdateDestinationIfUnchanged(ctx context.Context, d *Destination, expected *Destination) error
	GetDestination(ctx context.Context, id string) (*Destination, error)
	ListDestinations(ctx context.Context) ([]Destination, error)
	DeleteDestination(ctx context.Context, id string) error
}

type RuleRepo interface {
	CreateRule(ctx context.Context, r *Rule) error
	UpdateRule(ctx context.Context, r *Rule) error
	GetRule(ctx context.Context, id string) (*Rule, error)
	ListRules(ctx context.Context) ([]Rule, error) // ordered by position, id
	DeleteRule(ctx context.Context, id string) error
	ReorderRules(ctx context.Context, ids []string) error
}

type JobQuery struct {
	MailboxID     string
	DestinationID string
	Statuses      []string
	Limit         int
}

type JobRepo interface {
	// CreateJob inserts when (event_id, destination_id) is new and reports
	// inserted=false on a duplicate key without modifying the existing row.
	CreateJob(ctx context.Context, j *NotificationJob) (inserted bool, err error)
	GetJob(ctx context.Context, id string) (*NotificationJob, error)
	UpdateJob(ctx context.Context, j *NotificationJob) error
	ListJobs(ctx context.Context, q JobQuery) ([]NotificationJob, error)
	ListDueJobs(ctx context.Context, now time.Time, limit int) ([]NotificationJob, error)
	DeleteJobsByMailbox(ctx context.Context, mailboxID string) error
	CancelJobsByDestination(ctx context.Context, destinationID, reason string) (int64, error)
}

type LinkRepo interface {
	CreateLink(ctx context.Context, l *NotifyLink) error
	GetLink(ctx context.Context, tokenHash string) (*NotifyLink, error)
	DeleteExpiredLinks(ctx context.Context, before time.Time) (int64, error)
	DeleteLinksByMailbox(ctx context.Context, mailboxID string) error
}

type SessionRepo interface {
	CreateSession(ctx context.Context, s *Session) error
	GetSession(ctx context.Context, id string) (*Session, error)
	GetSessionByTokenHash(ctx context.Context, hash string) (*Session, error)
	UpdateSession(ctx context.Context, s *Session) error
	ListSessions(ctx context.Context) ([]Session, error)
	DeleteSession(ctx context.Context, id string) error
	DeleteSessionsByKind(ctx context.Context, kind string) error
	DeleteExpiredSessions(ctx context.Context, before time.Time) (int64, error)
}

type OAuthStateRepo interface {
	PutOAuthState(ctx context.Context, s *OAuthState) error
	// ConsumeOAuthState atomically deletes and returns the row, or ErrNotFound.
	ConsumeOAuthState(ctx context.Context, stateHash string) (*OAuthState, error)
	DeleteExpiredOAuthStates(ctx context.Context, before time.Time) (int64, error)
}

type UnsubscribeRepo interface {
	CreateUnsubscribeAttempt(ctx context.Context, a *UnsubscribeAttempt) error
	UpdateUnsubscribeAttempt(ctx context.Context, a *UnsubscribeAttempt) error
	GetUnsubscribeAttempt(ctx context.Context, id string) (*UnsubscribeAttempt, error)
	LatestUnsubscribeAttempt(ctx context.Context, mailboxID, messageID, method, targetHost string) (*UnsubscribeAttempt, error)
	ListUnsubscribeAttempts(ctx context.Context, mailboxID, messageID string, limit int) ([]UnsubscribeAttempt, error)
	DeleteUnsubscribeAttemptsByMailbox(ctx context.Context, mailboxID string) error
	MarkPendingUnsubscribeUnknown(ctx context.Context) (int64, error)
}

type ReceiptRepo interface {
	// ClaimReceipt inserts when (mailbox_id, message_id, recipient) is new.
	ClaimReceipt(ctx context.Context, r *ReceiptRecord) (inserted bool, existing *ReceiptRecord, err error)
	UpdateReceipt(ctx context.Context, r *ReceiptRecord) error
	ListReceiptsForMessage(ctx context.Context, mailboxID, messageID string) ([]ReceiptRecord, error)
	DeleteReceiptsByMailbox(ctx context.Context, mailboxID string) error
}

type StatsRepo interface {
	CacheStats(ctx context.Context) (CacheStats, error)
}

// MCPTokenRepo stores hashed bearer-token credentials for the built-in MCP
// endpoint. Raw tokens are never persisted; TokenPrefix is only a short,
// non-secret display hint and TokenHash is the lookup key.
type MCPTokenRepo interface {
	CreateToken(ctx context.Context, t *MCPToken) error
	ListTokens(ctx context.Context) ([]MCPToken, error)
	GetTokenByHash(ctx context.Context, hash string) (*MCPToken, error)
	TouchToken(ctx context.Context, id string, at time.Time) error
	DeleteToken(ctx context.Context, id string) error
}

// HistoryRetentionRepo is an optional store capability used by the background
// maintenance worker. It removes terminal action history older than cutoff
// while preserving unresolved or replayable records. It is separate from the
// required Store contract so minimal test doubles need not implement cleanup.
type HistoryRetentionRepo interface {
	// DeleteFinishedAttemptsBefore removes accepted and rejected attempts only.
	// Pending, unknown and partial attempts remain actionable.
	DeleteFinishedAttemptsBefore(ctx context.Context, cutoff time.Time) (int64, error)
	// DeleteFinishedNotificationJobsBefore removes sent and canceled jobs only.
	// Pending/sending jobs are still in flight and failed jobs remain replayable.
	DeleteFinishedNotificationJobsBefore(ctx context.Context, cutoff time.Time) (int64, error)
	// DeleteFinishedUnsubscribeAttemptsBefore removes accepted and rejected
	// attempts only. Pending and unknown outcomes remain recoverable history.
	DeleteFinishedUnsubscribeAttemptsBefore(ctx context.Context, cutoff time.Time) (int64, error)
}
