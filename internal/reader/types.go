// Package reader implements the read-only message viewer: offline MIME
// presentation, sanitization, remote-content policy, unsubscribe actions,
// read receipts and reader shortcuts. It performs no sender-controlled network
// requests while displaying a message.
package reader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"mail/internal/domain"
	"mail/internal/mimeparse"
)

// Store is the narrow persistence surface the reader needs. *domain.Store
// satisfies it.
type Store interface {
	Mailboxes() domain.MailboxRepo
	Folders() domain.FolderRepo
	Messages() domain.MessageRepo
	Unsubscribes() domain.UnsubscribeRepo
	Receipts() domain.ReceiptRepo
}

// Settings is the narrow preference surface the reader needs.
// *settings.Service satisfies it.
type Settings interface {
	String(ctx context.Context, mailboxID, key string) (string, error)
	Bool(ctx context.Context, mailboxID, key string) (bool, error)
	ResolveException(ctx context.Context, mailboxID, typ, value string) (decision, source string, ok bool)
}

// Providers resolves a provider adapter for one mailbox.
type Providers interface {
	ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error)
}

// RawSender submits one raw RFC 5322 message through the normal send-attempt
// path (planned by compose). It records the attempt before contacting the
// provider.
type RawSender interface {
	SendRaw(ctx context.Context, mailboxID string, msg domain.OutgoingMessage) (*domain.SendAttempt, error)
}

// DraftCreator creates a plain, unsigned unsubscribe draft from the receiving
// mailbox. compose supplies the implementation.
type DraftCreator interface {
	CreateUnsubscribeDraft(ctx context.Context, mailboxID, recipient, subject, body string) (draftID string, err error)
}

// OneClickPoster performs the verified RFC 8058 POST. The app supplies an
// implementation backed by outbound.PublicHTTPSClient: it must POST only
// List-Unsubscribe=One-Click as application/x-www-form-urlencoded to
// verifiedURL, without redirects, cookies, authorization, referrer or
// automatic retries, and return the HTTP status. A transport error returns
// err != nil.
type OneClickPoster interface {
	Post(ctx context.Context, verifiedURL string) (httpStatus int, retryable bool, err error)
}

// DKIMSignature is one DKIM verification result. Err is nil when the
// signature verified. Domain is the signing domain (d=) and HeaderKeys are the
// signed header field names from h=.
type DKIMSignature struct {
	Domain     string
	HeaderKeys []string
	Err        error
}

// DKIMVerifyFunc verifies all DKIM-Signature fields in raw. It is only invoked
// when sender authentication evidence is actually needed (sender-based allows
// or grants, one-click prepare/confirm).
type DKIMVerifyFunc func(ctx context.Context, raw []byte) ([]DKIMSignature, error)

// URLValidatorFunc validates a one-click destination and returns its host. The
// default is ValidatePublicHTTPSURL.
type URLValidatorFunc func(raw string) (host string, err error)

// Config configures a Service. Store, Settings and Providers are required.
// The remaining dependencies are optional until a method needs them.
type Config struct {
	Store     Store
	Settings  Settings
	Providers Providers

	RawSender      RawSender
	DraftCreator   DraftCreator
	OneClickPoster OneClickPoster

	DKIMVerify   DKIMVerifyFunc
	URLValidator URLValidatorFunc
	Now          func() time.Time

	ActionTTL            time.Duration
	MaxRawBytes          int64
	DispatchTimeout      time.Duration
	MaxInlineImageBytes  int64
	MaxInlineImagePixels int
	CacheFiles           ContentFileStore
	// ImageFiles stores privacy-permitted remote images fetched during body
	// prefetch. ImageClient must enforce the public-HTTPS network policy.
	ImageFiles    ContentFileStore
	ImageClient   *http.Client
	ImageMaxBytes int64
}

// ReasonError wraps a sentinel error with a stable machine-readable reason.
// Callers can match errors.Is(err, domain.ErrUnsupported) and read ReasonOf.
type ReasonError struct {
	Sentinel error
	Reason   string
	Message  string
}

func (e *ReasonError) Error() string {
	s := "reader"
	if e.Sentinel != nil {
		s = e.Sentinel.Error()
	}
	if e.Reason != "" {
		s += ": " + e.Reason
	}
	if e.Message != "" {
		s += " (" + e.Message + ")"
	}
	return s
}

func (e *ReasonError) Unwrap() error { return e.Sentinel }

// ReasonOf returns the stable reason code attached to err, if any.
func ReasonOf(err error) string {
	var re *ReasonError
	if errors.As(err, &re) {
		return re.Reason
	}
	return ""
}

func reasonErr(sentinel error, reason, message string) error {
	return &ReasonError{Sentinel: sentinel, Reason: reason, Message: message}
}

func unsupported(reason, message string) error {
	return &ReasonError{Sentinel: domain.ErrUnsupported, Reason: reason, Message: message}
}

func invalid(reason, message string) error {
	return &ReasonError{Sentinel: domain.ErrInvalid, Reason: reason, Message: message}
}

// --- Detail DTOs ---

// MessageInfo is the message metadata plus receiving-mailbox presentation.
type MessageInfo struct {
	domain.MessageMeta
	MailboxName  string `json:"mailboxName"`
	MailboxEmail string `json:"mailboxEmail"`
	Cached       bool   `json:"cached"`
}

// Detail is the complete read-only message view returned by Detail and
// GrantRemote.
type Detail struct {
	Message MessageInfo `json:"message"`
	Viewer  Viewer      `json:"viewer"`
}

// Viewer holds the sanitized views, remote policy, links, metadata and
// shortcuts.
type Viewer struct {
	SelectedMode                string               `json:"selectedMode"`
	Modes                       []string             `json:"modes"`
	HTML                        string               `json:"html"`
	SimplifiedHTML              string               `json:"simplifiedHtml"`
	PlainText                   string               `json:"plainText"`
	Remote                      RemoteView           `json:"remote"`
	Links                       []Link               `json:"links"`
	Attachments                 []Attachment         `json:"attachments"`
	Headers                     []mimeparse.Header   `json:"headers"`
	Shortcuts                   Shortcuts            `json:"shortcuts"`
	Capabilities                domain.CapabilitySet `json:"capabilities"`
	RemoteContentDisabledReason string               `json:"remoteContentDisabledReason,omitempty"`
	CanDownloadEML              bool                 `json:"canDownloadEml"`
}

// RemoteView is the evaluated remote-content policy state.
type RemoteView struct {
	Blocked       bool          `json:"blocked"`
	DefaultPolicy string        `json:"defaultPolicy"`
	Sites         []RemoteSite  `json:"sites"`
	Images        []RemoteImage `json:"images"`
}

// RemoteSite aggregates remote images by exact origin without exposing any
// path, query or token.
type RemoteSite struct {
	Origin         string   `json:"origin"`
	Host           string   `json:"host"`
	Count          int      `json:"count"`
	Eligible       bool     `json:"eligible"`
	Decision       string   `json:"decision"`
	Reasons        []string `json:"reasons"`
	OneTimeGranted bool     `json:"oneTimeGranted"`
}

// RemoteImage is one remote image occurrence. URL is populated only when the
// image is currently permitted to be fetched; blocked images never expose it.
type RemoteImage struct {
	ID      int    `json:"id"`
	Origin  string `json:"origin"`
	URL     string `json:"url,omitempty"`
	Blocked bool   `json:"blocked"`
	Reason  string `json:"reason,omitempty"`
	Alt     string `json:"alt,omitempty"`
	Cached  bool   `json:"cached,omitempty"`
}

// Link is one sanitized external link. The HTML carries only
// data-mail-link-id="N" with no href.
type Link struct {
	ID           int    `json:"id"`
	Href         string `json:"href"`
	Text         string `json:"text"`
	DisplayHost  string `json:"displayHost"`
	ActualHost   string `json:"actualHost"`
	HostMismatch bool   `json:"hostMismatch"`
	NumericHost  bool   `json:"numericHost"`
	Suspicious   bool   `json:"suspicious"`
	Scheme       string `json:"scheme"`
}

// Attachment is the inert attachment/inline-part metadata for download.
type Attachment struct {
	PartID      string `json:"partId"`
	Filename    string `json:"filename"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
	Inline      bool   `json:"inline"`
}

// Shortcuts groups the reader's contextual actions.
type Shortcuts struct {
	Unsubscribe   UnsubscribeShortcut   `json:"unsubscribe"`
	CopyCode      CopyCodeShortcut      `json:"copyCode"`
	Receipt       ReceiptShortcut       `json:"receipt"`
	SenderActions SenderActionsShortcut `json:"senderActions"`
	Related       RelatedShortcut       `json:"related"`
	MuteOrRoute   MuteOrRouteShortcut   `json:"muteOrRoute"`
}

// RelatedShortcut describes the scoped "Find related mail" search inputs:
// exact parsed sender or exact List-ID, in this mailbox, with an explicit
// option to widen scope. It never selects history automatically.
type RelatedShortcut struct {
	MailboxID         string `json:"mailboxId"`
	SenderAddress     string `json:"senderAddress,omitempty"`
	SenderDomain      string `json:"senderDomain,omitempty"`
	ListID            string `json:"listId,omitempty"`
	CanSearchLocal    bool   `json:"canSearchLocal"`
	CanSearchProvider bool   `json:"canSearchProvider"`
	ScopeHint         string `json:"scopeHint,omitempty"` // "list" or "sender"
}

// MuteOrRouteShortcut describes the prefilled local notification rule for
// this mailbox and list (or exact sender when no List-ID exists). It never
// contacts the sender and muting affects future alerts only.
type MuteOrRouteShortcut struct {
	Available         bool   `json:"available"`
	MailboxID         string `json:"mailboxId"`
	ListID            string `json:"listId,omitempty"`
	SenderAddress     string `json:"senderAddress,omitempty"`
	SenderDomain      string `json:"senderDomain,omitempty"`
	RuleKind          string `json:"ruleKind,omitempty"` // "list" or "sender"
	Action            string `json:"action"`             // "mute"
	ShowSenderActions bool   `json:"showSenderActions"`
}

// UnsubscribeShortcut describes the advertised list commands and local
// alternatives. Options preserve the List-Unsubscribe header order.
type UnsubscribeShortcut struct {
	Visible         bool                        `json:"visible"`
	ListID          string                      `json:"listId,omitempty"`
	Options         []UnsubscribeOption         `json:"options"`
	BlockedReason   string                      `json:"blockedReason,omitempty"`
	OneClickReason  string                      `json:"oneClickReason,omitempty"`
	Warning         string                      `json:"warning,omitempty"`
	BodyHintLinkIDs []int                       `json:"bodyHintLinkIds,omitempty"`
	Attempts        []domain.UnsubscribeAttempt `json:"attempts,omitempty"`
}

// UnsubscribeOption is one offered list command. URIIndex addresses the entry
// in the original List-Unsubscribe header (passed to PrepareUnsubscribe).
type UnsubscribeOption struct {
	Method   string `json:"method"`
	Label    string `json:"label"`
	Host     string `json:"host,omitempty"`
	Address  string `json:"address,omitempty"`
	URIIndex int    `json:"uriIndex"`
	Eligible bool   `json:"eligible"`
	Reason   string `json:"reason,omitempty"`
}

// CopyCodeShortcut exposes a locally detected verification code only on
// explicit click; it is never logged or persisted.
type CopyCodeShortcut struct {
	Available bool   `json:"available"`
	Code      string `json:"code,omitempty"`
	Source    string `json:"source,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// ReceiptShortcut describes an RFC 8098 read-receipt request.
type ReceiptShortcut struct {
	Requested        bool   `json:"requested"`
	Target           string `json:"target,omitempty"`
	Policy           string `json:"policy"`
	AlreadySent      bool   `json:"alreadySent"`
	SuppressedReason string `json:"suppressedReason,omitempty"`
	CanSend          bool   `json:"canSend"`
	Limitation       string `json:"limitation,omitempty"`
}

// SenderActionsShortcut lists local shortcuts that never contact the sender.
type SenderActionsShortcut struct {
	Visible        bool `json:"visible"`
	SearchSender   bool `json:"searchSender"`
	MuteSender     bool `json:"muteSender"`
	MuteList       bool `json:"muteList"`
	RouteSender    bool `json:"routeSender"`
	MoveToJunk     bool `json:"moveToJunk"`
	CopySender     bool `json:"copySender"`
	CopyMessageID  bool `json:"copyMessageId"`
	InspectHeaders bool `json:"inspectHeaders"`
}

// PrepareResult is the union result of PrepareUnsubscribe:
//   - one_click: Kind "confirmation" with ActionID, TargetHost, ExpiresAt
//   - https:     Kind "open" with URL and Host (never fetched server-side)
//   - mailto:    Kind "draft" with DraftID
type PrepareResult struct {
	Kind       string     `json:"kind"`
	ActionID   string     `json:"actionId,omitempty"`
	Method     string     `json:"method"`
	TargetHost string     `json:"targetHost,omitempty"`
	ListID     string     `json:"listId,omitempty"`
	Warning    string     `json:"warning,omitempty"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
	URL        string     `json:"url,omitempty"`
	Host       string     `json:"host,omitempty"`
	DraftID    string     `json:"draftId,omitempty"`
	Recipient  string     `json:"recipient,omitempty"`
}

// ConfirmResult is the recorded attempt after ConfirmUnsubscribe. Coalesced is
// true when an existing attempt was returned instead of dispatching again.
type ConfirmResult struct {
	Attempt   domain.UnsubscribeAttempt `json:"attempt"`
	Coalesced bool                      `json:"coalesced"`
}

// ReceiptResult is the outcome of SendReceipt. Status is one of sent,
// declined, suppressed, failed, unknown or already_sent.
type ReceiptResult struct {
	Status    string `json:"status"`
	Detail    string `json:"detail,omitempty"`
	AttemptID string `json:"attemptId,omitempty"`
}

// RemoteGrantTarget is a one-time remote-content grant target. The JSON form
// accepts either {"type":"origin","origin":"https://host"} (or sender/email,
// sender_domain/domain) as used by the HTTP API, or a generic value field.
type RemoteGrantTarget struct {
	Type   string `json:"type"`
	Value  string `json:"value,omitempty"`
	Origin string `json:"origin,omitempty"`
	Email  string `json:"email,omitempty"`
	Domain string `json:"domain,omitempty"`
}

// UnmarshalJSON accepts the typed HTTP fields as well as a generic value.
func (t *RemoteGrantTarget) UnmarshalJSON(data []byte) error {
	type alias RemoteGrantTarget
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*t = RemoteGrantTarget(a)
	if t.Value == "" {
		switch t.Type {
		case "origin":
			t.Value = t.Origin
		case "sender":
			t.Value = t.Email
		case "sender_domain":
			t.Value = t.Domain
		}
	}
	return nil
}

func (t RemoteGrantTarget) resolvedValue() string {
	if t.Value != "" {
		return t.Value
	}
	switch t.Type {
	case "origin":
		return t.Origin
	case "sender":
		return t.Email
	case "sender_domain":
		return t.Domain
	}
	return ""
}

// PostOneClick is a helper for wiring a OneClickPoster on top of a configured
// *http.Client (the app's outbound.PublicHTTPSClient). It sends exactly the
// RFC 8058 POST with no redirects, cookies, authorization or referrer and
// discards the response body without rendering it.
func PostOneClick(ctx context.Context, client *http.Client, verifiedURL string) (status int, retryable bool, err error) {
	if client == nil {
		return 0, false, domain.Errorf(domain.ErrUnavailable, "http client unavailable")
	}
	c := *client
	c.Jar = nil
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, verifiedURL, bytes.NewReader([]byte("List-Unsubscribe=One-Click")))
	if err != nil {
		return 0, false, err
	}
	req.Header = make(http.Header)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		return 0, true, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, false, nil
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return resp.StatusCode, true, nil
	}
	return resp.StatusCode, false, nil
}
