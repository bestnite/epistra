package domain

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// CapabilitySet is the per-provider summary shown by the reader and the
// connection settings. Boolean capabilities describe what the adapter can
// actually do for this mailbox; the reader must disable or hide unsupported
// actions instead of substituting another operation.
type CapabilitySet struct {
	Provider            string `json:"provider"`
	Labels              bool   `json:"labels"`
	Move                bool   `json:"move"`
	Archive             bool   `json:"archive"`
	Trash               bool   `json:"trash"`
	Junk                bool   `json:"junk"`
	Flags               bool   `json:"flags"`
	Search              bool   `json:"search"`
	BodySearch          bool   `json:"bodySearch"`
	OneClickUnsubscribe bool   `json:"oneClickUnsubscribe"`
	OneClickReason      string `json:"oneClickReason,omitempty"`
	ReadReceipts        bool   `json:"readReceipts"`
	RawDownload         bool   `json:"rawDownload"`
	MaxSendBytes        int64  `json:"maxSendBytes"`
}

// SearchCondition is one row in an advanced search expression. Fields and
// operators are validated by the API so provider adapters can translate or
// report them without guessing.
type SearchCondition struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value string `json:"value,omitempty"`
}

const (
	SearchFieldFrom       = "from"
	SearchFieldTo         = "to"
	SearchFieldCc         = "cc"
	SearchFieldSubject    = "subject"
	SearchFieldBody       = "body"
	SearchFieldDate       = "date"
	SearchFieldSize       = "size"
	SearchFieldUnread     = "unread"
	SearchFieldFlagged    = "flagged"
	SearchFieldAttachment = "attachment"

	SearchOpContains    = "contains"
	SearchOpNotContains = "not_contains"
	SearchOpEquals      = "equals"
	SearchOpNotEquals   = "not_equals"
	SearchOpBeginsWith  = "begins_with"
	SearchOpEndsWith    = "ends_with"
	SearchOpBefore      = "before"
	SearchOpAfter       = "after"
	SearchOpLarger      = "larger"
	SearchOpSmaller     = "smaller"
	SearchOpIs          = "is"
	SearchOpIsNot       = "is_not"
)

// SearchConditionDay parses a condition date as a UTC calendar day.
func SearchConditionDay(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		t = t.UTC()
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// SearchConditionBytes parses a positive byte size condition value.
func SearchConditionBytes(raw string) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 {
		return 0, strconv.ErrSyntax
	}
	return n, nil
}

// SearchQuery is a provider-side structured search. Unsupported filters must
// be reported in SearchPage.Unsupported rather than silently dropped.
type SearchQuery struct {
	MailboxID     string            `json:"mailboxId"`
	FolderIDs     []string          `json:"folderIds,omitempty"`
	From          string            `json:"from,omitempty"`
	To            string            `json:"to,omitempty"`
	Cc            string            `json:"cc,omitempty"`
	Subject       string            `json:"subject,omitempty"`
	Text          string            `json:"text,omitempty"`
	Body          bool              `json:"body,omitempty"`
	HasAttachment bool              `json:"hasAttachment,omitempty"`
	MatchAny      bool              `json:"matchAny,omitempty"`
	Since         time.Time         `json:"since,omitempty"`
	Before        time.Time         `json:"before,omitempty"`
	UnreadOnly    bool              `json:"unreadOnly,omitempty"`
	FlaggedOnly   bool              `json:"flaggedOnly,omitempty"`
	Conditions    []SearchCondition `json:"conditions,omitempty"`
	Limit         int               `json:"limit,omitempty"`
	PageToken     string            `json:"pageToken,omitempty"`
}

type SearchPage struct {
	Messages      []MessageMeta `json:"messages"`
	NextPageToken string        `json:"nextPageToken,omitempty"`
	Unsupported   []string      `json:"unsupported,omitempty"`
	Partial       bool          `json:"partial,omitempty"`
	Warning       string        `json:"warning,omitempty"`
}

type MessagePage struct {
	Messages      []MessageMeta `json:"messages"`
	NextPageToken string        `json:"nextPageToken,omitempty"`
	TotalCount    int           `json:"totalCount,omitempty"`
	UnreadCount   int           `json:"unreadCount,omitempty"`
	CountsKnown   bool          `json:"countsKnown"`
	Partial       bool          `json:"partial,omitempty"`
	Warning       string        `json:"warning,omitempty"`
}

// MessageFlagRow is the local flag state used to diff a provider snapshot.
type MessageFlagRow struct {
	ID         string
	ProviderID string
	Unread     bool
	Flagged    bool
}

// MessageFlagState is the provider's current state for one message.
type MessageFlagState struct {
	ProviderID string
	FolderID   string
	Unread     bool
	Flagged    bool
}

// FolderFlagSnapshot is a complete provider flag snapshot for one folder.
// Counts are authoritative only when CountsKnown is true.
type FolderFlagSnapshot struct {
	Flags       []MessageFlagState
	TotalCount  int
	UnreadCount int
	CountsKnown bool
}

// FolderFlagSnapshotter is implemented by providers that can cheaply read all
// current UID/FLAGS for one folder without fetching headers or bodies.
type FolderFlagSnapshotter interface {
	FolderFlagSnapshot(ctx context.Context, folderID string) (FolderFlagSnapshot, error)
}

// FolderCountReader is an optional capability for providers whose cheap
// folder-count source is independent from full message sync (Gmail labels and
// Graph mail folders).
type FolderCountReader interface {
	FolderCounts(ctx context.Context) ([]Folder, error)
}

// ListOlderQuery selects the newest messages in one provider folder at or
// before a received-time boundary. A zero Before starts at the newest message.
// Flags narrow the provider query and Limit caps the returned messages.
type ListOlderQuery struct {
	FolderID    string
	Before      time.Time
	UnreadOnly  bool
	FlaggedOnly bool
	Limit       int
}

// OlderPage is one on-demand older listing. HasMore reports whether older
// matching messages may exist beyond the returned page.
type OlderPage struct {
	Messages []MessageMeta
	HasMore  bool
}

// SyncPageRequest is one page request in a sync stream. State is the adapter's
// opaque durable cursor for the stream. Baseline=true runs the initial recent
// snapshot whose events never alert; the engine persists Boundary immediately
// before the snapshot so changes arriving during the snapshot are replayed on
// the next incremental run.
type SyncPageRequest struct {
	Scope     string          `json:"scope"`    // "inbox", "folder" or "headers"
	FolderID  string          `json:"folderId"` // provider folder id; empty means the inbox
	Baseline  bool            `json:"baseline"`
	Reconcile bool            `json:"reconcile,omitempty"`
	State     json.RawMessage `json:"state,omitempty"`
	PageToken string          `json:"pageToken,omitempty"`
	Limit     int             `json:"limit,omitempty"`
	Now       time.Time       `json:"now"`
	Overlap   time.Duration   `json:"overlap,omitempty"`
}

// SyncScopeHeaders selects the durable all-folder header index stream.
const SyncScopeHeaders = "headers"

type SyncEventKind string

const (
	SyncEventBaseline SyncEventKind = "baseline"
	SyncEventArrival  SyncEventKind = "arrival"
	SyncEventUpdate   SyncEventKind = "update"
	SyncEventRemove   SyncEventKind = "remove"
)

// SyncEvent describes one change returned by an adapter page. For baseline and
// arrival events Message carries full list metadata. Update carries the new
// flags and folder membership; Remove carries the provider id to evict from
// the given memberships (or the whole cache row when FolderIDs is empty).
type SyncEvent struct {
	Kind       SyncEventKind `json:"kind"`
	Message    *MessageMeta  `json:"message,omitempty"`
	ProviderID string        `json:"providerId,omitempty"`
	FolderIDs  []string      `json:"folderIds,omitempty"`
	Reason     string        `json:"reason,omitempty"` // e.g. flags_only, label_added, label_removed, vanished
}

type SyncPageResult struct {
	Events          []SyncEvent     `json:"events"`
	NextPageToken   string          `json:"nextPageToken,omitempty"`
	Done            bool            `json:"done"`
	Boundary        json.RawMessage `json:"boundary,omitempty"`        // set by baseline request
	CompletedCursor json.RawMessage `json:"completedCursor,omitempty"` // set when Done
	NeedRebuild     bool            `json:"needRebuild,omitempty"`
	RebuildReason   string          `json:"rebuildReason,omitempty"`
	PossibleGap     bool            `json:"possibleGap,omitempty"`
}

// HeaderReconcileResult reports provider-side differences for a folder's
// cached header index. Events reuse the sync event shapes without arrival
// semantics: Update carries full metadata, Remove removes folder membership.
type HeaderReconcileResult struct {
	Events        []SyncEvent
	NeedRebuild   bool
	RebuildReason string
}

// HeaderReconciler is implemented by providers that can cheaply reconcile
// cached folder flags and deletions against the server (IMAP UID/FLAGS scan).
type HeaderReconciler interface {
	ReconcileHeaderIndex(ctx context.Context, folderID string, known []MessageMeta) (HeaderReconcileResult, error)
}

// MessageHeaderReader exposes the persisted raw header block for a message.
// It is optional on stores because only maintenance and tests need it.
type MessageHeaderReader interface {
	GetMessageHeaders(ctx context.Context, messageID string) (raw []byte, truncated bool, err error)
}

// MessageHeaderUpdater fills missing or truncated raw headers from a complete
// message fetch without touching list metadata.
type MessageHeaderUpdater interface {
	UpdateMessageHeaders(ctx context.Context, messageID string, raw []byte) error
}

// Mutation is a single provider-side message operation. Supported Op values:
// read, unread, flag, unflag, archive, trash, junk, not_junk, move,
// add_label, remove_label.
type Mutation struct {
	Op       string `json:"op"`
	FolderID string `json:"folderId,omitempty"` // destination for move, label id for label ops
}

// OutgoingMessage is the frozen RFC 5322 bytes plus envelope metadata handed to
// a provider for submission. For Gmail and Graph the provider owns the Sent
// copy; for IMAP/SMTP the adapter applies the configured Sent policy.
type OutgoingMessage struct {
	MailboxID      string    `json:"-"`
	From           Address   `json:"from"`
	To             []Address `json:"to"`
	Cc             []Address `json:"cc,omitempty"`
	Bcc            []Address `json:"bcc,omitempty"`
	ReplyTo        string    `json:"replyTo,omitempty"`
	Subject        string    `json:"subject"`
	Raw            []byte    `json:"-"`
	MessageID      string    `json:"messageId,omitempty"`
	SentFolderHint string    `json:"sentFolderHint,omitempty"`
	// DirectTo overrides the visible recipient list for envelope submission
	// (used for RFC 8098 read receipts, which carry no ordinary To header).
	DirectTo []string `json:"directTo,omitempty"`
}

type SendStatus string

const (
	SendAccepted SendStatus = "accepted"
	SendPartial  SendStatus = "partial"
	SendRejected SendStatus = "rejected"
	SendUnknown  SendStatus = "unknown"
)

type SendResult struct {
	Status            SendStatus             `json:"status"`
	ProviderMessageID string                 `json:"providerMessageId,omitempty"`
	FailedRecipients  map[string]string      `json:"failedRecipients,omitempty"`
	RecipientOutcomes []SendRecipientOutcome `json:"recipientOutcomes,omitempty"`
	Warning           string                 `json:"warning,omitempty"`
	Error             string                 `json:"error,omitempty"`
}

// Provider is the mail adapter contract. One instance represents one
// authenticated mailbox; callers must Close it when done.
type Provider interface {
	Kind() string
	Capabilities(ctx context.Context) (CapabilitySet, error)
	ListFolders(ctx context.Context) ([]Folder, error)
	// CaptureBoundary returns the initial opaque cursor for a stream before any
	// listing or sync page is requested.
	CaptureBoundary(ctx context.Context, folderID string) (json.RawMessage, error)
	SyncPage(ctx context.Context, req SyncPageRequest) (SyncPageResult, error)
	ListFolderPage(ctx context.Context, folderID, pageToken string, limit int) (MessagePage, error)
	// ListOlder lists messages at or before a received-time boundary directly
	// from the provider, newest-first, without changing flags. It is used to
	// extend the local list cache on demand.
	ListOlder(ctx context.Context, q ListOlderQuery) (OlderPage, error)
	Search(ctx context.Context, q SearchQuery) (SearchPage, error)
	// FetchRaw returns the original RFC 5322 bytes, including original headers
	// needed for DKIM verification and .eml download.
	FetchRaw(ctx context.Context, providerID string) ([]byte, error)
	// FetchAttachment returns bytes and media type for a MIME part id within
	// the given message. Adapters that cannot address parts individually may
	// parse the raw message.
	FetchAttachment(ctx context.Context, providerID, partID string) ([]byte, string, error)
	Mutate(ctx context.Context, providerID string, m Mutation) error
	Send(ctx context.Context, msg OutgoingMessage) (SendResult, error)
	Close() error
}

// SessionProvider can reuse a connection across a short, sequential group of
// provider calls. The owner must release the session before closing the provider.
type SessionProvider interface {
	BeginSession(ctx context.Context) (release func(), err error)
}

// BatchMutator is an optional provider capability that applies the same
// mutation to several messages of one mailbox through provider batch calls.
// The returned slice is aligned with providerIDs: a nil entry means that
// message succeeded and a non-nil entry is that message's error. A non-nil
// error return means the batch could not produce aligned per-message results;
// callers may fall back to Mutate for the affected messages. Adapters that
// implement this capability must preserve the same per-message error
// classification as Mutate.
type BatchMutator interface {
	MutateBatch(ctx context.Context, providerIDs []string, m Mutation) ([]error, error)
}

// BeginProviderSession is a no-op for stateless providers.
func BeginProviderSession(ctx context.Context, prov Provider) (func(), error) {
	if p, ok := prov.(SessionProvider); ok {
		return p.BeginSession(ctx)
	}
	return func() {}, nil
}

// UpstreamHost returns the stable provider host key used by the app-wide
// global and per-host concurrency limiter.
func UpstreamHost(mb *Mailbox) string {
	if mb == nil {
		return "unknown"
	}
	switch mb.Provider {
	case ProviderGmail:
		return "gmail.googleapis.com"
	case ProviderGraph:
		return "graph.microsoft.com"
	case ProviderIMAP:
		if mb.Config.IMAP != nil {
			host := strings.ToLower(strings.TrimSpace(mb.Config.IMAP.Host))
			if host != "" {
				return host
			}
		}
		return "imap"
	default:
		p := strings.ToLower(strings.TrimSpace(string(mb.Provider)))
		if p == "" {
			return "unknown"
		}
		return p
	}
}

// AttachmentInfo describes a provider attachment without fetching its bytes.
// Ref is a provider-opaque retrieval identifier; it must never be exposed to
// clients directly.
type AttachmentInfo struct {
	Ref         string `json:"ref"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
	Inline      bool   `json:"inline"`
}

// BodyContent is the result of a body-only fetch. Raw is either the complete
// original RFC 5322 message (Complete=true) or a reduced MIME message that
// carries the display headers and body parts only (Complete=false). In the
// reduced form attachment bytes are omitted and Attachments carries their
// metadata for on-demand retrieval.
type BodyContent struct {
	Raw         []byte
	Attachments []AttachmentInfo
	Complete    bool
	// ForwardSafe permits forwarding a reconstructed body only when the
	// provider verified that no attachment or other relevant part was lost.
	// It never makes the bytes suitable for EML export or verification.
	ForwardSafe bool
}

// BodyFetcher is an optional provider capability that fetches display content
// without downloading ordinary attachment payloads.
type BodyFetcher interface {
	FetchBody(ctx context.Context, providerID string) (BodyContent, error)
}

// ArchivePageLister is an optional provider capability used by the
// full-history archive. Providers whose folder views overlap (Gmail labels)
// reuse metadata fetched for earlier pages of the same provider instance.
// A non-zero since limits listing to messages received at or after it.
type ArchivePageLister interface {
	ListArchivePage(ctx context.Context, folderID, pageToken string, limit int, since time.Time) (MessagePage, error)
}

// InboxWatcher is an optional provider capability that watches INBOX for
// server-side changes. notify is invoked when a change may have arrived; it
// must not block. WatchInbox blocks until ctx is canceled or the connection
// fails permanently, and returns a domain sentinel where possible.
type InboxWatcher interface {
	WatchInbox(ctx context.Context, notify func()) error
}

// FolderWatcher is an optional provider capability that watches one folder
// for mailbox and flag changes over a dedicated connection. notify must not
// block; WatchFolder blocks until ctx is canceled or the connection fails.
type FolderWatcher interface {
	WatchFolder(ctx context.Context, folderID string, notify func()) error
}

// MessageFlagFetcher is an optional provider capability for refreshing one
// message's flags from a push notification without running a folder delta.
// found is false when the provider no longer has the message.
type MessageFlagFetcher interface {
	FetchMessageFlagState(ctx context.Context, providerID string) (state MessageFlagState, found bool, err error)
}

// PushSubscription is one provider push subscription.
type PushSubscription struct {
	ID         string
	Expiration time.Time
}

// PushSubscriptionManager is implemented by providers that support webhook
// subscriptions (currently Microsoft Graph).
type PushSubscriptionManager interface {
	CreateInboxSubscription(ctx context.Context, notificationURL, lifecycleURL, clientState string, expiration time.Time) (PushSubscription, error)
	RenewSubscription(ctx context.Context, id string, expiration time.Time) (time.Time, error)
	DeleteSubscription(ctx context.Context, id string) error
}
