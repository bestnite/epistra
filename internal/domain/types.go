// Package domain holds the shared mail models and the contracts implemented by
// the storage, provider and service layers. It has no dependency on any other
// internal package.
package domain

import (
	"encoding/json"
	"time"
)

type ProviderKind string

const (
	ProviderGmail ProviderKind = "gmail"
	ProviderGraph ProviderKind = "graph"
	ProviderIMAP  ProviderKind = "imap"
)

func (p ProviderKind) Valid() bool {
	switch p {
	case ProviderGmail, ProviderGraph, ProviderIMAP:
		return true
	}
	return false
}

type FolderRole string

const (
	FolderInbox   FolderRole = "inbox"
	FolderSent    FolderRole = "sent"
	FolderDrafts  FolderRole = "drafts"
	FolderTrash   FolderRole = "trash"
	FolderJunk    FolderRole = "junk"
	FolderArchive FolderRole = "archive"
	FolderOther   FolderRole = "other"
)

type MailboxState string

const (
	MailboxActive      MailboxState = "active"
	MailboxPaused      MailboxState = "paused"
	MailboxNeedsReauth MailboxState = "needs_reauth"
	MailboxError       MailboxState = "error"
)

type Address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

// IMAPConfig describes a manually configured IMAP endpoint. Credentials are
// never stored here.
type IMAPConfig struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	TLSMode      string `json:"tlsMode"` // "tls" (implicit) or "starttls"
	Username     string `json:"username"`
	ReuseSMTP    bool   `json:"reuseSmtpCredentials"`
	SentPolicy   string `json:"sentPolicy"` // "server" or "append"
	SentFolderID string `json:"sentFolderId,omitempty"`
}

// SMTPConfig describes a manually configured SMTP endpoint. Credentials are
// never stored here.
type SMTPConfig struct {
	Host      string `json:"host"`
	Port      int    `json:"port"`
	TLSMode   string `json:"tlsMode"` // "tls" (implicit) or "starttls"
	Username  string `json:"username"`
	ReuseIMAP bool   `json:"reuseImapCredentials"`
}

// ProviderConfig is the non-secret provider configuration kept with a mailbox.
type ProviderConfig struct {
	IMAP          *IMAPConfig       `json:"imap,omitempty"`
	SMTP          *SMTPConfig       `json:"smtp,omitempty"`
	FolderMapping map[string]string `json:"folderMapping,omitempty"` // folder role -> provider folder id
	// DefaultSentPolicy is "provider" for OAuth providers.
	SentPolicy string `json:"sentPolicy,omitempty"` // "provider", "server", "append"
}

// Mailbox is one connected provider account. It is deliberately not a user:
// the installation has exactly one owner.
type Mailbox struct {
	ID                string         `json:"id"`
	Name              string         `json:"name"`
	Provider          ProviderKind   `json:"provider"`
	Email             string         `json:"email"`
	ProviderAccountID string         `json:"providerAccountId,omitempty"`
	DisplayName       string         `json:"displayName"`
	SortOrder         int            `json:"sortOrder"`
	Config            ProviderConfig `json:"config"`
	State             MailboxState   `json:"state"`
	StatusMessage     string         `json:"statusMessage,omitempty"`
	LastError         string         `json:"lastError,omitempty"`
	CreatedAt         time.Time      `json:"createdAt"`
	UpdatedAt         time.Time      `json:"updatedAt"`
}

// MailboxCredential is the encrypted credential envelope for one mailbox.
// Ciphertext is produced with the installation master key; the JSON secret
// layouts are OAuthSecret and IMAPSMTPSecret.
type MailboxCredential struct {
	MailboxID  string    `json:"mailboxId"`
	Kind       string    `json:"kind"` // "oauth" or "imap_smtp"
	Ciphertext string    `json:"-"`    // never returned by the API
	UpdatedAt  time.Time `json:"updatedAt"`
}

// OAuthSecret is encrypted as a MailboxCredential's plaintext.
type OAuthSecret struct {
	AccessToken  string    `json:"accessToken,omitempty"`
	RefreshToken string    `json:"refreshToken,omitempty"`
	TokenType    string    `json:"tokenType,omitempty"`
	ExpiresAt    time.Time `json:"expiresAt,omitempty"`
	Scopes       []string  `json:"scopes,omitempty"`
	AccountID    string    `json:"accountId,omitempty"`
	Email        string    `json:"email,omitempty"`
}

// IMAPSMTPSecret is encrypted as a MailboxCredential's plaintext. When the
// reuse switch is enabled the SMTP password mirrors the IMAP password.
type IMAPSMTPSecret struct {
	IMAPPassword string `json:"imapPassword,omitempty"`
	SMTPPassword string `json:"smtpPassword,omitempty"`
}

type Folder struct {
	ID          string     `json:"id"`
	MailboxID   string     `json:"mailboxId"`
	ProviderID  string     `json:"providerId"`
	Name        string     `json:"name"`
	ParentID    string     `json:"parentId,omitempty"`
	Role        FolderRole `json:"role"`
	UnreadCount int        `json:"unreadCount"`
	TotalCount  int        `json:"totalCount"`
	CountsKnown bool       `json:"countsKnown"`
	SortOrder   int        `json:"sortOrder"`
	UpdatedAt   time.Time  `json:"updatedAt"`
}

// MessageMeta is the metadata retained in the local recent-list cache. Bodies
// are never stored here.
type MessageMeta struct {
	ID         string `json:"id"`
	MailboxID  string `json:"mailboxId"`
	ProviderID string `json:"providerId"`
	ThreadID   string `json:"threadId,omitempty"`
	ThreadKey  string `json:"threadKey,omitempty"`
	// MessageIDHeader, InReplyToHeader and ReferencesHeader carry the raw RFC
	// 5322 threading headers used to compute ThreadKey for messages whose
	// provider has no thread identifier (IMAP). They are not persisted raw.
	MessageIDHeader  string    `json:"-"`
	InReplyToHeader  string    `json:"-"`
	ReferencesHeader string    `json:"-"`
	FolderIDs        []string  `json:"folderIds"`
	Subject          string    `json:"subject"`
	FromName         string    `json:"fromName,omitempty"`
	FromAddress      string    `json:"fromAddress"`
	ReplyTo          string    `json:"replyTo,omitempty"`
	To               []Address `json:"to,omitempty"`
	Cc               []Address `json:"cc,omitempty"`
	ListID           string    `json:"listId,omitempty"`
	Snippet          string    `json:"snippet,omitempty"`
	ReceivedAt       time.Time `json:"receivedAt"`
	DateHeader       time.Time `json:"dateHeader,omitempty"`
	Unread           bool      `json:"unread"`
	Flagged          bool      `json:"flagged"`
	Junk             bool      `json:"junk,omitempty"`
	Phishing         bool      `json:"phishing,omitempty"`
	HasAttachments   bool      `json:"hasAttachments,omitempty"`
	Size             int64     `json:"size,omitempty"`
	CachedAt         time.Time `json:"cachedAt"`
	// RawHeaders carries the complete RFC 5322 header block for persistence.
	// It is never serialized to API responses.
	RawHeaders []byte `json:"-"`
}

// MessageThread groups cached messages of one conversation inside a single
// mailbox. Messages are ordered oldest to newest; LatestID and LatestAt
// identify the newest message that matched the query filter and determine the
// thread's list order and pagination cursor.
type MessageThread struct {
	MailboxID string
	ThreadKey string
	LatestID  string
	LatestAt  time.Time
	Messages  []MessageMeta
}

// Draft is the editable server-side composition state. BodyHTML and BodyText
// carry the content exactly as shown (including any inserted signature and
// quote). InlineUploadIDs and AttachmentIDs reference private Upload records.
type Draft struct {
	ID               string    `json:"id"`
	MailboxID        string    `json:"mailboxId"`
	Version          int64     `json:"version"`
	Mode             string    `json:"mode"` // "rich" or "plain"
	Subject          string    `json:"subject"`
	To               []Address `json:"to"`
	Cc               []Address `json:"cc"`
	Bcc              []Address `json:"bcc"`
	FromName         string    `json:"fromName,omitempty"`
	FromEmail        string    `json:"fromEmail,omitempty"`
	ReplyTo          string    `json:"replyTo,omitempty"`
	Priority         string    `json:"priority,omitempty"`
	RequestReceipt   bool      `json:"requestReceipt,omitempty"`
	InReplyTo        string    `json:"inReplyTo,omitempty"`
	References       string    `json:"references,omitempty"`
	BodyHTML         string    `json:"bodyHtml,omitempty"`
	BodyText         string    `json:"bodyText,omitempty"`
	QuoteHTML        string    `json:"quoteHtml,omitempty"`
	QuoteText        string    `json:"quoteText,omitempty"`
	InlineUploadIDs  []string  `json:"inlineUploadIds,omitempty"`
	AttachmentIDs    []string  `json:"attachmentIds,omitempty"`
	Status           string    `json:"status"` // "draft", "sent", "discarded"
	SignatureAuto    bool      `json:"signatureAuto,omitempty"`
	UnsubscribeDraft bool      `json:"unsubscribeDraft,omitempty"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
	// Preview is a bounded plain-text excerpt returned by summary listings.
	// Full draft reads leave it empty.
	Preview string `json:"preview,omitempty"`
}

// Upload is a private file belonging to the owner. StorageKey is internal and
// never exposed in API responses.
type Upload struct {
	ID          string    `json:"id"`
	MailboxID   string    `json:"mailboxId"`
	DraftID     string    `json:"draftId,omitempty"`
	Filename    string    `json:"filename"`
	ContentType string    `json:"contentType"`
	Size        int64     `json:"size"`
	Inline      bool      `json:"inline"`
	SHA256      string    `json:"sha256"`
	StorageKey  string    `json:"-"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// SendAttempt freezes one draft revision for submission. It is recorded before
// the provider is contacted so that an interrupted send can always be found.
type SendAttempt struct {
	ID                string                 `json:"id"`
	MailboxID         string                 `json:"mailboxId"`
	DraftID           string                 `json:"draftId"`
	DraftVersion      int64                  `json:"draftVersion"`
	IdempotencyKey    string                 `json:"idempotencyKey"`
	RetryOf           string                 `json:"retryOf,omitempty"`
	Status            string                 `json:"status"` // pending, accepted, partial, rejected, unknown
	Frozen            json.RawMessage        `json:"frozen,omitempty"`
	FrozenUploadIDs   []string               `json:"frozenUploadIds,omitempty"`
	ProviderMessageID string                 `json:"providerMessageId,omitempty"`
	FailedRecipients  map[string]string      `json:"failedRecipients,omitempty"`
	Warning           string                 `json:"warning,omitempty"`
	Error             string                 `json:"error,omitempty"`
	Recipients        []SendRecipientOutcome `json:"recipientOutcomes,omitempty"`
	CreatedAt         time.Time              `json:"createdAt"`
	UpdatedAt         time.Time              `json:"updatedAt"`
}

type SendRecipientOutcome struct {
	Address string `json:"address"`
	Status  string `json:"status"` // accepted, rejected, unknown
	Reason  string `json:"reason,omitempty"`
}

// Destination is a notification target configured by the owner. Secret fields
// live in SecretCiphertext and are write-only through the API. Web Push
// destinations also keep the browser-generated endpoint in Endpoint and a
// stable ClientID identifying one browser installation.
type Destination struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	Kind             string    `json:"kind"` // "ntfy", "webhook", "webpush" or "telegram"
	Enabled          bool      `json:"enabled"`
	PrivacyMax       string    `json:"privacyMax"` // "generic", "mailbox", "sender", "subject", "full"
	Endpoint         string    `json:"endpoint,omitempty"`
	Topic            string    `json:"topic,omitempty"`
	ClientID         string    `json:"clientId,omitempty"` // browser installation id for webpush
	Priority         int       `json:"priority,omitempty"`
	TitleFormat      string    `json:"titleFormat,omitempty"`
	ClickLink        bool      `json:"clickLink,omitempty"`
	ChatID           string    `json:"chatId,omitempty"`          // telegram destination chat id
	MessageThreadID  int64     `json:"messageThreadId,omitempty"` // optional telegram forum topic id
	Format           string    `json:"format,omitempty"`          // telegram message format: "html" (default) or "plain"
	Silent           bool      `json:"silent,omitempty"`          // telegram: deliver without notification sound
	HasToken         bool      `json:"hasToken,omitempty"`
	HasSecret        bool      `json:"hasSecret,omitempty"`
	SecretCiphertext string    `json:"-"`
	Fingerprint      string    `json:"-"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

// DestinationSecret is the encrypted JSON stored in SecretCiphertext.
type DestinationSecret struct {
	Token  string `json:"token,omitempty"`  // ntfy access token / webhook bearer secret / telegram bot token
	Header string `json:"header,omitempty"` // optional bearer header name
	P256DH string `json:"p256dh,omitempty"` // webpush subscription public key (base64url)
	Auth   string `json:"auth,omitempty"`   // webpush subscription auth secret (base64url)
}

// RuleTarget is one destination reference carried by a notification rule.
// Pointer fields distinguish "inherit" from an explicit override. Priority and
// TitleFormat are presentation overrides; PrivacyMax can only tighten the
// destination's cap; DisableLink can only turn a link off; Suppress is valid
// only on an adjust rule and removes an already selected target.
type RuleTarget struct {
	DestinationID string  `json:"destinationId"`
	Priority      *int    `json:"priority,omitempty"`
	PrivacyMax    *string `json:"privacyMax,omitempty"`
	TitleFormat   *string `json:"titleFormat,omitempty"`
	DisableLink   bool    `json:"disableLink,omitempty"`
	Suppress      bool    `json:"suppress,omitempty"`
}

// Rule is an ordered notification rule. Routing rules (mute/notify) are
// evaluated top to bottom and the first match decides. Adjust rules are all
// evaluated after routing and may only modify or suppress already selected
// targets. Empty Match slices are unconstrained; every non-empty field must
// match, and values inside one field are OR alternatives.
type Rule struct {
	ID                 string       `json:"id"`
	Position           int          `json:"position"`
	Enabled            bool         `json:"enabled"`
	MailboxID          string       `json:"mailboxId,omitempty"`
	MatchFromAddresses []string     `json:"matchFromAddresses,omitempty"`
	MatchFromDomains   []string     `json:"matchFromDomains,omitempty"`
	MatchListIDs       []string     `json:"matchListIds,omitempty"`
	MatchSubject       []string     `json:"matchSubjectContains,omitempty"`
	Action             string       `json:"action"` // "mute", "notify" or "adjust"
	Targets            []RuleTarget `json:"targets,omitempty"`
	CreatedAt          time.Time    `json:"createdAt"`
	UpdatedAt          time.Time    `json:"updatedAt"`
}

// RuleTargetsFromIDs converts a legacy destination-id list into targets with
// no overrides.
func RuleTargetsFromIDs(ids []string) []RuleTarget {
	if len(ids) == 0 {
		return nil
	}
	out := make([]RuleTarget, 0, len(ids))
	for _, id := range ids {
		out = append(out, RuleTarget{DestinationID: id})
	}
	return out
}

// RuleTargetIDs returns the destination ids of targets in their stored order.
func RuleTargetIDs(targets []RuleTarget) []string {
	if len(targets) == 0 {
		return nil
	}
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		out = append(out, t.DestinationID)
	}
	return out
}

// UnmarshalJSON accepts the legacy destinationIds field used by older exports
// and API payloads. Stored and newly exported rules use targets only.
func (r *Rule) UnmarshalJSON(data []byte) error {
	type ruleAlias Rule
	aux := struct {
		*ruleAlias
		DestinationIDs []string `json:"destinationIds,omitempty"`
	}{ruleAlias: (*ruleAlias)(r)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if len(r.Targets) == 0 && len(aux.DestinationIDs) > 0 {
		r.Targets = RuleTargetsFromIDs(aux.DestinationIDs)
	}
	return nil
}

// DeliveryParams is the frozen presentation state of one notification job.
// Nil on an older job means delivery falls back to the destination's current
// values, preserving the old retry behavior.
type DeliveryParams struct {
	Priority    int    `json:"priority,omitempty"`
	TitleFormat string `json:"titleFormat,omitempty"`
	ClickLink   bool   `json:"clickLink,omitempty"`
}

type NotificationJob struct {
	ID             string          `json:"id"`
	EventID        string          `json:"eventId"`
	DestinationID  string          `json:"destinationId"`
	MailboxID      string          `json:"mailboxId"`
	MessageID      string          `json:"messageId"`
	Status         string          `json:"status"` // pending, sending, sent, failed, canceled
	Attempts       int             `json:"attempts"`
	MaxAttempts    int             `json:"maxAttempts"`
	NextAttemptAt  time.Time       `json:"nextAttemptAt"`
	AllowedFields  []string        `json:"allowedFields,omitempty"` // subset of mailbox_label, from, to, subject, body_excerpt
	PrivacyLevel   string          `json:"privacyLevel"`
	Delivery       *DeliveryParams `json:"delivery,omitempty"`
	Payload        json.RawMessage `json:"payload,omitempty"` // frozen after privacy filtering
	EndpointHash   string          `json:"endpointHash,omitempty"`
	LastError      string          `json:"lastError,omitempty"`
	LastHTTPStatus int             `json:"lastHttpStatus,omitempty"`
	CreatedAt      time.Time       `json:"createdAt"`
	UpdatedAt      time.Time       `json:"updatedAt"`
	FinishedAt     time.Time       `json:"finishedAt,omitempty"`
}

type DestinationField string

const (
	FieldMailboxLabel DestinationField = "mailbox_label"
	FieldFrom         DestinationField = "from"
	FieldTo           DestinationField = "to"
	FieldSubject      DestinationField = "subject"
	FieldBodyExcerpt  DestinationField = "body_excerpt"
)

// ArrivalRecord is the durable arrival ledger. There is at most one row per
// (mailbox, provider message id); the ledger is independent of cache eviction.
type ArrivalRecord struct {
	ID                 string    `json:"id"`
	MailboxID          string    `json:"mailboxId"`
	MessageID          string    `json:"messageId"`
	ProviderID         string    `json:"providerId"`
	Kind               string    `json:"kind"`     // "baseline", "arrival", "old", "rebuild"
	Decision           string    `json:"decision"` // baseline, notified, muted, disabled, read, old, no_destination
	RuleID             string    `json:"ruleId,omitempty"`
	DestinationIDs     []string  `json:"destinationIds,omitempty"`
	NotificationJobIDs []string  `json:"notificationJobIds,omitempty"`
	ReceivedAt         time.Time `json:"receivedAt"`
	RecordedAt         time.Time `json:"recordedAt"`
}

// SyncState is the durable checkpoint for one mailbox/folder sync stream.
// Cursor is opaque JSON interpreted by the matching provider adapter.
type SyncState struct {
	MailboxID     string    `json:"mailboxId"`
	Scope         string    `json:"scope"`    // "inbox" or "folder"
	FolderID      string    `json:"folderId"` // provider folder id
	Cursor        string    `json:"cursor,omitempty"`
	BaselineDone  bool      `json:"baselineDone"`
	LastSuccessAt time.Time `json:"lastSuccessAt"`
	LastAttemptAt time.Time `json:"lastAttemptAt"`
	LastError     string    `json:"lastError,omitempty"`
	FailureCount  int       `json:"failureCount"`
	NextRunAt     time.Time `json:"nextRunAt"`
	PossibleGap   bool      `json:"possibleGap,omitempty"`
	GapNote       string    `json:"gapNote,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// SyncProgress is the transient progress of one in-flight sync run. It is
// exposed while a run is active and disappears once the run finishes.
// Processed and Pages count the current run; Total is the provider-reported
// inbox size when known and zero otherwise.
type SyncProgress struct {
	Phase     string    `json:"phase"` // preparing, baseline, incremental, rebuild
	Processed int       `json:"processed"`
	Pages     int       `json:"pages"`
	Total     int       `json:"total,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// HeaderIndexProgress is the persisted progress snapshot for one mailbox's
// full-folder header index.
type HeaderIndexProgress struct {
	// Status is one of not_started, indexing, paused, complete or failed.
	Status            string     `json:"status"`
	FoldersTotal      int        `json:"foldersTotal"`
	FoldersDone       int        `json:"foldersDone"`
	FailedFolders     int        `json:"failedFolders,omitempty"`
	MessagesIndexed   int        `json:"messagesIndexed"`
	MessagesTotal     int        `json:"messagesTotal,omitempty"`
	MessagesProcessed int        `json:"messagesProcessed,omitempty"`
	CurrentFolder     string     `json:"currentFolder,omitempty"`
	LastError         string     `json:"lastError,omitempty"`
	StartedAt         *time.Time `json:"startedAt,omitempty"`
	UpdatedAt         *time.Time `json:"updatedAt,omitempty"`
	FinishedAt        *time.Time `json:"finishedAt,omitempty"`
}

// Setting is one row of the versioned preference store. Scope is "global" or
// "mailbox"; OwnerID is "global" or a mailbox id.
type Setting struct {
	Scope     string    `json:"scope"`
	OwnerID   string    `json:"ownerId"`
	Key       string    `json:"key"`
	Value     string    `json:"value"` // JSON
	UpdatedAt time.Time `json:"updatedAt"`
}

// PrivacyException is one keyed remote-content decision. Type is "sender",
// "sender_domain" or "resource_origin".
type PrivacyException struct {
	Type     string `json:"type"`
	Value    string `json:"value"`
	Decision string `json:"decision"` // "allow" or "block"
}

// PrivacyExceptions is stored under the privacy.exceptions setting.
type PrivacyExceptions struct {
	Global    []PrivacyException            `json:"global"`
	ByMailbox map[string][]PrivacyException `json:"byMailbox,omitempty"`
}

// Session is one browser sign-in. Only a hash of the session cookie token is
// persisted. CSRF is the per-session synchronizer token.
type Session struct {
	ID         string    `json:"id"`
	TokenHash  string    `json:"-"`
	CSRF       string    `json:"-"`
	Kind       string    `json:"kind"` // "web", "setup", "recovery"
	UserAgent  string    `json:"userAgent,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	LastSeenAt time.Time `json:"lastSeenAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	FreshUntil time.Time `json:"freshUntil,omitempty"`
	RevokedAt  time.Time `json:"revokedAt,omitempty"`
}

// OAuthState is a single-use PKCE/state record bound to a session and provider.
type OAuthState struct {
	StateHash       string    `json:"-"`
	SessionID       string    `json:"sessionId"`
	Provider        string    `json:"provider"`
	MailboxID       string    `json:"mailboxId,omitempty"`
	CodeVerifierEnc string    `json:"-"`
	RedirectURI     string    `json:"redirectUri"`
	CreatedAt       time.Time `json:"createdAt"`
	ExpiresAt       time.Time `json:"expiresAt"`
}

// UnsubscribeAttempt is the redacted attempt history. Destinations and tokens
// submitted to are never stored here; only host, method and outcome.
type UnsubscribeAttempt struct {
	ID         string    `json:"id"`
	MailboxID  string    `json:"mailboxId"`
	MessageID  string    `json:"messageId"`
	Method     string    `json:"method"`     // "one_click", "https", "mailto"
	TargetHost string    `json:"targetHost"` // host only, no path, query or credentials
	Status     string    `json:"status"`     // pending, accepted, rejected, unknown
	HTTPStatus int       `json:"httpStatus,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

// ReceiptRecord records an RFC 8098 read receipt once per message and target.
type ReceiptRecord struct {
	ID        string    `json:"id"`
	MailboxID string    `json:"mailboxId"`
	MessageID string    `json:"messageId"`
	Recipient string    `json:"recipient"`
	Status    string    `json:"status"` // pending, sent, failed, unknown
	AttemptID string    `json:"attemptId,omitempty"`
	Detail    string    `json:"detail,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// NotifyLink resolves an opaque notification deep link to a cached or
// provider-fetchable message. TokenHash is the lookup key; the raw token only
// exists in the delivered notification.
type NotifyLink struct {
	TokenHash  string    `json:"-"`
	MailboxID  string    `json:"mailboxId"`
	MessageID  string    `json:"messageId"`
	ProviderID string    `json:"providerId"`
	CreatedAt  time.Time `json:"createdAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// CacheStats is shown in status and maintenance views.
type CacheStats struct {
	Messages          int64 `json:"messages"`
	MessageBytes      int64 `json:"messageBytes"`
	MessageBodies     int64 `json:"messageBodies"`
	MessageBodyBytes  int64 `json:"messageBodyBytes"`
	MessageImages     int64 `json:"messageImages"`
	MessageImageBytes int64 `json:"messageImageBytes"`
	Mailboxes         int64 `json:"mailboxes"`
	Drafts            int64 `json:"drafts"`
	Uploads           int64 `json:"uploads"`
	UploadBytes       int64 `json:"uploadBytes"`
	PendingJobs       int64 `json:"pendingJobs"`
	FailedJobs        int64 `json:"failedJobs"`
	UnresolvedAug     int64 `json:"unresolvedAttempts"`
}

// MCPToken is an independently authenticated bearer credential for the MCP
// endpoint. Its raw value is shown once at creation and only TokenHash is
// stored. Scopes are normalized lowercase values from the MCP scope set.
type MCPToken struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	TokenPrefix string     `json:"tokenPrefix"`
	TokenHash   string     `json:"-"`
	Scopes      []string   `json:"scopes"`
	CreatedAt   time.Time  `json:"createdAt"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
}
