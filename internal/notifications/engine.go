// Package notifications evaluates notification routing rules, freezes
// privacy-filtered jobs and delivers them to owner-configured ntfy topics and
// webhooks. It never logs message content, addresses, subjects, endpoints or
// secrets.
package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

// Destination kinds supported by the notification engine.
const (
	KindNtfy     = "ntfy"
	KindWebhook  = "webhook"
	KindWebPush  = "webpush"
	KindTelegram = "telegram"
)

// Notification event types stored in frozen job payloads.
const (
	EventTypeNewMail           = "new_mail"
	EventTypeMailboxAuthFailed = "mailbox_auth_failed"
)

// NoticeNtfyTopicNotAccessControl is the metadata notice key for ntfy
// destinations: a topic name is shared knowledge, not access control.
const NoticeNtfyTopicNotAccessControl = "ntfy_topic_not_access_control"

// DestinationNotices returns metadata notice keys the API/UI should surface for
// a destination kind so configured routing warns about its privacy caveats.
func DestinationNotices(kind string) []string {
	if strings.TrimSpace(kind) == KindNtfy {
		return []string{NoticeNtfyTopicNotAccessControl}
	}
	return nil
}

var _ Store = (domain.Store)(nil)

// Store is the narrow persistence subset this package needs. Both
// *domain.Store and a transaction-scoped domain.Store satisfy it.
type Store interface {
	Destinations() domain.DestinationRepo
	Rules() domain.RuleRepo
	Jobs() domain.JobRepo
	Arrivals() domain.ArrivalRepo
	Links() domain.LinkRepo
	Mailboxes() domain.MailboxRepo
}

// Settings is the effective-settings reader subset satisfied by
// *settings.Service.
type Settings interface {
	Int(ctx context.Context, mailboxID, key string) (int, error)
	Bool(ctx context.Context, mailboxID, key string) (bool, error)
	String(ctx context.Context, mailboxID, key string) (string, error)
	Strings(ctx context.Context, mailboxID, key string) ([]string, error)
}

// Options configures an Engine.
type Options struct {
	Store    Store
	Settings Settings
	// DecryptSecret opens domain.Destination.SecretCiphertext. The associated
	// data is SecretAAD(destinationID) ("destination:" + destination id).
	DecryptSecret func(ciphertext string) (string, error)
	// DecryptSecretFor is the preferred form: it receives the destination id so
	// the caller can bind SecretAAD(destinationID) as AEAD associated data.
	// When set it is used instead of DecryptSecret.
	DecryptSecretFor func(destinationID, ciphertext string) (string, error)
	// ClientFor returns an HTTP client bound to the outbound policy for the
	// service ("ntfy" or "webhook") and per-attempt timeout. Redirects must be
	// disabled by the injected client.
	ClientFor func(service string, timeout time.Duration) *http.Client
	// ValidateEndpoint optionally validates a destination endpoint against the
	// outbound policy (including private allowlists). When nil, HTTPS is
	// required.
	ValidateEndpoint func(ctx context.Context, service, endpoint string) error
	Clock            func() time.Time
	// Jitter adjusts a computed retry delay; nil adds up to 20% random jitter.
	Jitter func(delay time.Duration) time.Duration
	// PublicBaseURL returns the installation's public base URL used to build
	// opaque notification deep links. Empty disables links.
	PublicBaseURL func() string
	// VAPIDKeys returns the installation Web Push VAPID key pair (base64url
	// raw private and public keys). A nil callback disables Web Push.
	VAPIDKeys func(ctx context.Context) (privateKey, publicKey string, err error)
	// BodyExcerpt returns the plain-text display body of one message for the
	// full disclosure level. It runs in the delivery worker, never inside the
	// sync transaction. A nil callback or an error omits the excerpt.
	BodyExcerpt func(ctx context.Context, mailboxID, messageID string) (string, error)
	// BodyExcerptHTML returns the message's HTML source for rich Telegram
	// summaries. It is sanitized into a Telegram-supported subset before
	// delivery; a nil callback or an error falls back to escaped plain text.
	BodyExcerptHTML func(ctx context.Context, mailboxID, messageID string) (string, error)
	// EnqueueMutation accepts one message operation from a Telegram inline
	// action callback into the durable mutation queue.
	EnqueueMutation func(ctx context.Context, in TelegramMutationRequest) (*TelegramMutationOutput, error)
	// Paused gates background delivery; explicit test and replay actions are
	// allowed while paused.
	Paused       func() bool
	PollInterval time.Duration
}

// Engine evaluates arrivals, manages frozen notification jobs and delivers
// them. It is safe for concurrent API calls and the background worker.
type Engine struct {
	store            Store
	settings         Settings
	decryptSecret    func(string) (string, error)
	decryptSecretFor func(string, string) (string, error)
	clientFor        func(string, time.Duration) *http.Client
	validateEndpoint func(context.Context, string, string) error
	clock            func() time.Time
	jitter           func(time.Duration) time.Duration
	publicBaseURL    func() string
	vapidKeys        func(context.Context) (string, string, error)
	bodyExcerpt      func(context.Context, string, string) (string, error)
	bodyExcerptHTML  func(context.Context, string, string) (string, error)
	enqueueMutation  func(context.Context, TelegramMutationRequest) (*TelegramMutationOutput, error)
	paused           func() bool
	pollInterval     time.Duration
	deliverMu        chan struct{}
	wakeTelegram     chan struct{}
}

// ErrConfirmationRequired is returned by ReplayJob when confirm is false.
var ErrConfirmationRequired = errors.New("confirmation required")

// New builds a notification engine. Store and Settings are required.
func New(opts Options) (*Engine, error) {
	if opts.Store == nil {
		return nil, errors.New("notifications: store is required")
	}
	if opts.Settings == nil {
		return nil, errors.New("notifications: settings are required")
	}
	e := &Engine{
		store:            opts.Store,
		settings:         opts.Settings,
		decryptSecret:    opts.DecryptSecret,
		decryptSecretFor: opts.DecryptSecretFor,
		clientFor:        opts.ClientFor,
		validateEndpoint: opts.ValidateEndpoint,
		clock:            opts.Clock,
		jitter:           opts.Jitter,
		publicBaseURL:    opts.PublicBaseURL,
		vapidKeys:        opts.VAPIDKeys,
		bodyExcerpt:      opts.BodyExcerpt,
		bodyExcerptHTML:  opts.BodyExcerptHTML,
		enqueueMutation:  opts.EnqueueMutation,
		paused:           opts.Paused,
		pollInterval:     opts.PollInterval,
		deliverMu:        make(chan struct{}, 1),
		wakeTelegram:     make(chan struct{}, 1),
	}
	if e.clock == nil {
		e.clock = time.Now
	}
	if e.jitter == nil {
		e.jitter = defaultJitter
	}
	if e.pollInterval <= 0 {
		e.pollInterval = 2 * time.Second
	}
	return e, nil
}

func defaultJitter(delay time.Duration) time.Duration {
	if delay <= 0 {
		return delay
	}
	extra := int64(delay / 5)
	if extra <= 0 {
		return delay
	}
	return delay + time.Duration(rand.Int64N(extra+1))
}

func (e *Engine) now(at time.Time) time.Time {
	if !at.IsZero() {
		return at
	}
	return e.clock()
}

func (e *Engine) lockDelivery(ctx context.Context) error {
	select {
	case e.deliverMu <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *Engine) unlockDelivery() {
	<-e.deliverMu
}

func (e *Engine) requestTimeout(ctx context.Context) time.Duration {
	secs, err := e.settings.Int(ctx, "", settings.KeyRequestTimeout)
	if err != nil || secs <= 0 || secs > 120 {
		secs = 20
	}
	return time.Duration(secs) * time.Second
}

func (e *Engine) retryBudget(ctx context.Context) (int, error) {
	n, err := e.settings.Int(ctx, "", settings.KeyRetryBudget)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		n = 0
	}
	if n > 10 {
		n = 10
	}
	return n, nil
}

func (e *Engine) loadSecret(dest *domain.Destination) (*domain.DestinationSecret, error) {
	if dest == nil || dest.SecretCiphertext == "" {
		return &domain.DestinationSecret{}, nil
	}
	if e.decryptSecretFor == nil && e.decryptSecret == nil {
		return nil, errors.New("secret_unavailable")
	}
	var plain string
	var err error
	if e.decryptSecretFor != nil {
		plain, err = e.decryptSecretFor(dest.ID, dest.SecretCiphertext)
	} else {
		plain, err = e.decryptSecret(dest.SecretCiphertext)
	}
	if err != nil {
		return nil, errors.New("secret_unavailable")
	}
	var sec domain.DestinationSecret
	if err := json.Unmarshal([]byte(plain), &sec); err != nil {
		return nil, errors.New("secret_unavailable")
	}
	if strings.ContainsAny(sec.Token, "\r\n") || len(sec.Token) > 4096 {
		return nil, errors.New("secret_invalid")
	}
	if sec.Header != "" && !validHeaderName(sec.Header) {
		return nil, errors.New("secret_invalid")
	}
	if strings.TrimSpace(dest.Kind) == KindWebPush {
		if strings.TrimSpace(sec.P256DH) == "" || strings.TrimSpace(sec.Auth) == "" {
			return nil, errors.New("secret_invalid")
		}
		if ValidateWebPushKeys(sec.P256DH, sec.Auth) != nil {
			return nil, errors.New("secret_invalid")
		}
	}
	if strings.TrimSpace(dest.Kind) == KindTelegram {
		if !ValidTelegramToken(sec.Token) {
			return nil, errors.New("secret_invalid")
		}
	}
	return &sec, nil
}

// ArrivalSettings is an effective mailbox settings snapshot resolved outside a
// sync transaction. Passing it in ArrivalOptions avoids consulting the settings
// service (and its database connection) while a transaction is open.
type ArrivalSettings struct {
	Enabled                bool
	UnreadOnly             bool
	CatchUpHours           int
	FallbackDestinationIDs []string
	RetryBudget            int
}

// ResolveArrivalSettings reads the effective notification settings for one
// mailbox outside any transaction. The sync engine calls this before opening
// the short page transaction that invokes ProcessArrival.
func (e *Engine) ResolveArrivalSettings(ctx context.Context, mailboxID string) (ArrivalSettings, error) {
	var out ArrivalSettings
	var err error
	if out.Enabled, err = e.settings.Bool(ctx, mailboxID, settings.KeyNotifyEnabled); err != nil {
		return out, err
	}
	if out.UnreadOnly, err = e.settings.Bool(ctx, mailboxID, settings.KeyNotifyUnreadOnly); err != nil {
		return out, err
	}
	if out.CatchUpHours, err = e.settings.Int(ctx, mailboxID, settings.KeyNotifyCatchUp); err != nil {
		return out, err
	}
	if out.FallbackDestinationIDs, err = e.settings.Strings(ctx, mailboxID, settings.KeyNotifyFallback); err != nil {
		return out, err
	}
	if out.RetryBudget, err = e.settings.Int(ctx, "", settings.KeyRetryBudget); err != nil {
		return out, err
	}
	if out.RetryBudget < 0 {
		out.RetryBudget = 0
	}
	if out.RetryBudget > 10 {
		out.RetryBudget = 10
	}
	return out, nil
}

// ArrivalOptions controls how one observed message is recorded. Kind is
// "arrival" (default), "baseline", "old" or "rebuild". Baseline/old/rebuild are
// recorded silently without rule evaluation or jobs. Since and Overlap let the
// sync engine exclude messages received before its previous successful boundary
// minus overlap as identifiable old mail moved back into Inbox. Settings, when
// non-nil, is an effective settings snapshot resolved outside the transaction.
type ArrivalOptions struct {
	Kind     string
	Reason   string
	Now      time.Time
	Since    time.Time
	Overlap  time.Duration
	Settings *ArrivalSettings
}

// ProcessArrival records one arrival candidate or silent ledger entry and, when
// eligible, atomically creates frozen notification jobs for the selected
// destinations. It must be given the transaction-scoped store when called by
// the sync engine so cache, ledger and jobs commit together. Duplicate
// (mailbox, provider) arrivals return the existing ledger row without creating
// jobs.
func (e *Engine) ProcessArrival(ctx context.Context, st Store, mailbox *domain.Mailbox, msg *domain.MessageMeta, opts ArrivalOptions) (*domain.ArrivalRecord, error) {
	if st == nil || mailbox == nil || msg == nil || strings.TrimSpace(msg.ProviderID) == "" {
		return nil, domain.ErrInvalid
	}
	now := e.now(opts.Now)
	m := *msg
	m.MailboxID = mailbox.ID
	m.ID = domain.MessageID(mailbox.ID, m.ProviderID)
	// The durable arrival ledger is the source of truth: an existing row ends
	// processing before any settings, rules or cache state are consulted.
	if existing, err := st.Arrivals().GetArrivalByProviderID(ctx, mailbox.ID, m.ProviderID); err == nil && existing != nil {
		return existing, nil
	} else if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(opts.Kind))
	if kind == "" {
		kind = "arrival"
	}
	switch kind {
	case "baseline", "old", "rebuild":
		return e.claimSilent(ctx, st, mailbox, &m, kind, kind, now)
	case "arrival":
	default:
		return nil, domain.ErrInvalid
	}

	if reasonExcludesArrival(opts.Reason) {
		return e.claimSilent(ctx, st, mailbox, &m, "old", DecisionOld, now)
	}
	if staleByBoundary(&m, opts) {
		return e.claimSilent(ctx, st, mailbox, &m, "old", DecisionOld, now)
	}

	snap := opts.Settings
	var enabled, unreadOnly bool
	var catchUpHours, snapRetryBudget int
	var fallbackIDs []string
	if snap != nil {
		enabled = snap.Enabled
		unreadOnly = snap.UnreadOnly
		catchUpHours = snap.CatchUpHours
		fallbackIDs = snap.FallbackDestinationIDs
		snapRetryBudget = snap.RetryBudget
	} else {
		var err error
		if enabled, err = e.settings.Bool(ctx, mailbox.ID, settings.KeyNotifyEnabled); err != nil {
			return nil, err
		}
		if unreadOnly, err = e.settings.Bool(ctx, mailbox.ID, settings.KeyNotifyUnreadOnly); err != nil {
			return nil, err
		}
		if catchUpHours, err = e.settings.Int(ctx, mailbox.ID, settings.KeyNotifyCatchUp); err != nil {
			return nil, err
		}
	}
	decision := ""
	ruleID := ""
	var selected []RoutingTarget
	var skipped []SkippedDestination
	if !enabled {
		decision = DecisionDisabled
	} else {
		if catchUpHours <= 0 {
			catchUpHours = 24
		}
		cutoff := now.Add(-time.Duration(catchUpHours) * time.Hour)
		if m.ReceivedAt.IsZero() || m.ReceivedAt.Before(cutoff) {
			return e.claimSilent(ctx, st, mailbox, &m, "old", DecisionOld, now)
		}
		if unreadOnly && !m.Unread {
			decision = DecisionRead
		} else {
			outcome, err := e.evaluateRouting(ctx, st, mailbox, &m, fallbackIDs, snap != nil)
			if err != nil {
				return nil, err
			}
			decision = outcome.decision
			ruleID = outcome.ruleID
			selected = outcome.destinations
			skipped = outcome.skipped
		}
	}
	_ = skipped

	rec := &domain.ArrivalRecord{
		ID:         domain.NewID("arr"),
		MailboxID:  mailbox.ID,
		MessageID:  m.ID,
		ProviderID: m.ProviderID,
		Kind:       "arrival",
		Decision:   decision,
		RuleID:     ruleID,
		ReceivedAt: m.ReceivedAt,
		RecordedAt: now,
	}
	inserted, existing, err := st.Arrivals().ClaimArrival(ctx, rec)
	if err != nil {
		return nil, err
	}
	if !inserted {
		return existing, nil
	}
	if len(selected) == 0 {
		return rec, nil
	}

	var retryBudget int
	if snap != nil {
		retryBudget = snapRetryBudget
		if retryBudget < 0 {
			retryBudget = 0
		}
		if retryBudget > 10 {
			retryBudget = 10
		}
	} else {
		var err error
		if retryBudget, err = e.retryBudget(ctx); err != nil {
			return nil, err
		}
	}
	maxAttempts := retryBudget + 1
	eventID := EventID(mailbox.ID, m.ProviderID)
	fields, _ := buildAvailableFields(mailbox, &m)
	destIDs := make([]string, 0, len(selected))
	jobIDs := make([]string, 0, len(selected))
	for _, target := range selected {
		dest := target.Destination
		allowed, level, raw, err := freezeJobPayload(eventID, "new_mail", mailbox, &m, target, fields, now)
		if err != nil {
			return nil, err
		}
		job := &domain.NotificationJob{
			ID:            domain.NewID("job"),
			EventID:       eventID,
			DestinationID: dest.ID,
			MailboxID:     mailbox.ID,
			MessageID:     m.ID,
			Status:        "pending",
			Attempts:      0,
			MaxAttempts:   maxAttempts,
			NextAttemptAt: now,
			AllowedFields: allowed,
			PrivacyLevel:  level,
			Delivery: &domain.DeliveryParams{
				Priority:    target.Priority,
				TitleFormat: target.TitleFormat,
				ClickLink:   target.ClickLink,
			},
			Payload:      raw,
			EndpointHash: Fingerprint(dest),
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		insertedJob, err := st.Jobs().CreateJob(ctx, job)
		if err != nil {
			return nil, err
		}
		if insertedJob {
			destIDs = append(destIDs, dest.ID)
			jobIDs = append(jobIDs, job.ID)
		}
	}
	if len(jobIDs) > 0 {
		if err := st.Arrivals().SetArrivalJobs(ctx, rec.ID, destIDs, jobIDs); err != nil {
			return nil, err
		}
		rec.DestinationIDs = destIDs
		rec.NotificationJobIDs = jobIDs
	}
	return rec, nil
}

// MailboxAuthFailureOptions controls system notification enqueueing for one
// mailbox authorization failure. Enabled and RetryBudget are resolved by the
// caller before opening the transaction so no settings query runs inside it.
type MailboxAuthFailureOptions struct {
	Enabled     bool
	RetryBudget int
	Now         time.Time
}

// ProcessMailboxAuthFailure freezes one system notification for every enabled
// destination when a mailbox enters needs_reauth. It must be called with the
// transaction-scoped store used to update the mailbox so the state change and
// alert jobs commit together. No arrival ledger row or message link is created.
func (e *Engine) ProcessMailboxAuthFailure(ctx context.Context, st Store, mailbox *domain.Mailbox, opts MailboxAuthFailureOptions) (int, error) {
	if st == nil || mailbox == nil || strings.TrimSpace(mailbox.ID) == "" {
		return 0, domain.ErrInvalid
	}
	if !opts.Enabled {
		return 0, nil
	}
	now := e.now(opts.Now)
	destinations, err := st.Destinations().ListDestinations(ctx)
	if err != nil {
		return 0, err
	}
	budget := opts.RetryBudget
	if budget < 0 {
		budget = 0
	}
	if budget > 10 {
		budget = 10
	}
	maxAttempts := budget + 1
	eventID := AuthFailureEventID(mailbox.ID, now)
	fields, _ := buildAvailableFields(mailbox, &domain.MessageMeta{})
	if fields["mailbox_label"] == "" {
		if email := sanitizeText(mailbox.Email); email != "" {
			fields["mailbox_label"] = truncateRunes(email, 256)
		}
	}
	created := 0
	for i := range destinations {
		dest := destinations[i]
		if !dest.Enabled {
			continue
		}
		target := RoutingTarget{
			Destination: &dest,
			PrivacyMax:  canonicalPrivacy(dest.PrivacyMax),
			Priority:    dest.Priority,
			TitleFormat: dest.TitleFormat,
			ClickLink:   defaultClickLink(&dest),
		}
		allowed, level, raw, err := freezeAuthFailurePayload(eventID, mailbox, target, fields, now)
		if err != nil {
			return 0, err
		}
		job := &domain.NotificationJob{
			ID:            domain.NewID("job"),
			EventID:       eventID,
			DestinationID: dest.ID,
			MailboxID:     mailbox.ID,
			Status:        "pending",
			Attempts:      0,
			MaxAttempts:   maxAttempts,
			NextAttemptAt: now,
			AllowedFields: allowed,
			PrivacyLevel:  level,
			Delivery: &domain.DeliveryParams{
				Priority:    target.Priority,
				TitleFormat: target.TitleFormat,
				ClickLink:   target.ClickLink,
			},
			Payload:      raw,
			EndpointHash: Fingerprint(&dest),
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		inserted, err := st.Jobs().CreateJob(ctx, job)
		if err != nil {
			return 0, err
		}
		if inserted {
			created++
		}
	}
	return created, nil
}

func (e *Engine) claimSilent(ctx context.Context, st Store, mailbox *domain.Mailbox, msg *domain.MessageMeta, kind, decision string, now time.Time) (*domain.ArrivalRecord, error) {
	rec := &domain.ArrivalRecord{
		ID:         domain.NewID("arr"),
		MailboxID:  mailbox.ID,
		MessageID:  msg.ID,
		ProviderID: msg.ProviderID,
		Kind:       kind,
		Decision:   decision,
		ReceivedAt: msg.ReceivedAt,
		RecordedAt: now,
	}
	inserted, existing, err := st.Arrivals().ClaimArrival(ctx, rec)
	if err != nil {
		return nil, err
	}
	if !inserted {
		return existing, nil
	}
	return rec, nil
}

func staleByBoundary(msg *domain.MessageMeta, opts ArrivalOptions) bool {
	if opts.Since.IsZero() || msg.ReceivedAt.IsZero() {
		return false
	}
	overlap := opts.Overlap
	if overlap < 0 {
		overlap = 0
	}
	return msg.ReceivedAt.Before(opts.Since.Add(-overlap))
}

// SkippedDestination reports a configured destination that was not selected
// because it is disabled or missing from the store.
type SkippedDestination struct {
	DestinationID string `json:"destinationId"`
	Name          string `json:"name,omitempty"`
	Reason        string `json:"reason"` // "disabled" or "missing"
}

// PreviewRequest describes a candidate message for dry-run routing. It never
// writes to the store.
type PreviewRequest struct {
	MailboxID   string    `json:"mailboxId"`
	FromAddress string    `json:"fromAddress"`
	FromName    string    `json:"fromName,omitempty"`
	ListID      string    `json:"listId,omitempty"`
	Subject     string    `json:"subject"`
	ReceivedAt  time.Time `json:"receivedAt"`
	Unread      bool      `json:"unread"`
	Now         time.Time `json:"-"`
}

// PreviewDestination is a redacted description of one channel's payload. It
// never contains secrets, link tokens or body content.
type PreviewDestination struct {
	DestinationID string         `json:"destinationId"`
	Name          string         `json:"name"`
	Kind          string         `json:"kind"`
	PrivacyLevel  string         `json:"privacyLevel"`
	Priority      int            `json:"priority,omitempty"`
	TitleFormat   string         `json:"titleFormat,omitempty"`
	ClickLink     bool           `json:"clickLink,omitempty"`
	AllowedFields []string       `json:"allowedFields"`
	Title         string         `json:"title,omitempty"`
	Body          string         `json:"body,omitempty"`
	Payload       map[string]any `json:"payload,omitempty"`
}

// PreviewResult is the dry-run routing decision and redacted payloads.
type PreviewResult struct {
	Decision          string `json:"decision"`
	RuleID            string `json:"ruleId,omitempty"`
	SubjectSuppressed bool   `json:"subjectSuppressed"`
	// ListIDUnavailable is true when an enabled rule matches on List-ID but the
	// candidate message has no parseable List-ID metadata. Such rules never
	// match and are never broadened to the sender.
	ListIDUnavailable bool                 `json:"listIdUnavailable,omitempty"`
	Destinations      []PreviewDestination `json:"destinations"`
	Skipped           []SkippedDestination `json:"skipped"`
}

// Preview evaluates current settings, rules and destinations for a candidate
// message without queueing jobs, creating links or writing the arrival ledger.
func (e *Engine) Preview(ctx context.Context, req PreviewRequest) (*PreviewResult, error) {
	if strings.TrimSpace(req.MailboxID) == "" {
		return nil, domain.NewFieldError("mailboxId", "mailboxId is required")
	}
	mailbox, err := e.store.Mailboxes().GetMailbox(ctx, req.MailboxID)
	if err != nil {
		return nil, err
	}
	now := e.now(req.Now)
	received := req.ReceivedAt
	if received.IsZero() {
		received = now
	}
	msg := &domain.MessageMeta{
		ID:          domain.MessageID(mailbox.ID, "preview"),
		MailboxID:   mailbox.ID,
		ProviderID:  "preview",
		Subject:     req.Subject,
		FromName:    req.FromName,
		FromAddress: req.FromAddress,
		ListID:      req.ListID,
		ReceivedAt:  received,
		Unread:      req.Unread,
		CachedAt:    now,
	}
	fields, suppressed := buildAvailableFields(mailbox, msg)
	result := &PreviewResult{
		SubjectSuppressed: suppressed,
		Destinations:      []PreviewDestination{},
		Skipped:           []SkippedDestination{},
	}
	enabled, err := e.settings.Bool(ctx, mailbox.ID, settings.KeyNotifyEnabled)
	if err != nil {
		return nil, err
	}
	if !enabled {
		result.Decision = DecisionDisabled
		return result, nil
	}
	catchUpHours, err := e.settings.Int(ctx, mailbox.ID, settings.KeyNotifyCatchUp)
	if err != nil {
		return nil, err
	}
	if catchUpHours <= 0 {
		catchUpHours = 24
	}
	cutoff := now.Add(-time.Duration(catchUpHours) * time.Hour)
	if received.Before(cutoff) {
		result.Decision = DecisionOld
		return result, nil
	}
	unreadOnly, err := e.settings.Bool(ctx, mailbox.ID, settings.KeyNotifyUnreadOnly)
	if err != nil {
		return nil, err
	}
	if unreadOnly && !req.Unread {
		result.Decision = DecisionRead
		return result, nil
	}
	outcome, err := e.evaluateRouting(ctx, e.store, mailbox, msg, nil, false)
	if err != nil {
		return nil, err
	}
	result.Decision = outcome.decision
	result.RuleID = outcome.ruleID
	result.ListIDUnavailable = outcome.hasListRules && ParseListID(msg.ListID) == ""
	result.Skipped = append(result.Skipped, outcome.skipped...)
	eventID := EventID(mailbox.ID, "preview")
	for _, target := range outcome.destinations {
		dest := target.Destination
		level := canonicalPrivacy(target.PrivacyMax)
		frozen := &frozenPayload{
			MailboxLabel: fields["mailbox_label"],
			From:         fields["from"],
			To:           fields["to"],
			Subject:      fields["subject"],
		}
		effective, allowed := effectiveDeliveryFields(fieldOrder, level, frozen)
		if allowed == nil {
			allowed = []string{}
		}
		pd := PreviewDestination{
			DestinationID: dest.ID,
			Name:          dest.Name,
			Kind:          dest.Kind,
			PrivacyLevel:  level,
			Priority:      target.Priority,
			TitleFormat:   target.TitleFormat,
			ClickLink:     target.ClickLink,
			AllowedFields: allowed,
		}
		switch strings.TrimSpace(dest.Kind) {
		case KindNtfy:
			pd.Title = renderTitle(level, target.TitleFormat, effective)
			pd.Body = buildNtfyBody(level, effective)
		case KindWebhook:
			pd.Payload = previewWebhookMap(eventID, "new_mail", received, effective)
		case KindWebPush:
			pd.Title = renderTitle(level, target.TitleFormat, effective)
			pd.Body = buildWebPushBody(level, effective)
		case KindTelegram:
			locale := e.telegramLocale(ctx, mailbox.ID)
			pd.Title = renderTelegramTitle(EventTypeNewMail, level, target.TitleFormat, effective, locale)
			pd.Body = buildTelegramPreviewBody(level, effective, locale)
		}
		result.Destinations = append(result.Destinations, pd)
	}
	return result, nil
}

// TestResult is the outcome of one explicit synthetic destination test.
type TestResult struct {
	OK         bool   `json:"ok"`
	EventID    string `json:"eventId"`
	HTTPStatus int    `json:"httpStatus,omitempty"`
	Error      string `json:"error,omitempty"`
}

// ValidateDestination validates fields and asks the injected outbound policy
// whether the endpoint is permitted. API save handlers call this before
// persisting a destination.
func (e *Engine) ValidateDestination(ctx context.Context, d *domain.Destination) error {
	if strings.TrimSpace(d.Kind) == KindTelegram {
		// Telegram always uses the fixed api.telegram.org endpoint; there is
		// no owner-supplied endpoint to run through the outbound allowlist.
		return ValidateDestinationConfig(d)
	}
	if e.validateEndpoint == nil {
		return ValidateDestinationConfig(d)
	}
	if err := validateDestinationConfig(d, true); err != nil {
		return err
	}
	service := "webhook"
	if strings.TrimSpace(d.Kind) == KindNtfy {
		service = "ntfy"
	} else if strings.TrimSpace(d.Kind) == KindWebPush {
		service = KindWebPush
	}
	if err := e.validateEndpoint(ctx, service, d.Endpoint); err != nil {
		return domain.NewFieldError("endpoint", "endpoint is not allowed by the outbound policy")
	}
	return nil
}

// TestDestination sends one explicit synthetic notification to an existing
// destination without recording an arrival, job or message link. It is allowed
// while the background worker is paused and even while the destination is
// disabled so the owner can verify configuration before enabling it.
func (e *Engine) TestDestination(ctx context.Context, destinationID string) (TestResult, error) {
	dest, err := e.store.Destinations().GetDestination(ctx, destinationID)
	if err != nil {
		return TestResult{}, err
	}
	if err := e.ValidateDestination(ctx, dest); err != nil {
		return TestResult{}, err
	}
	secret, err := e.loadSecret(dest)
	if err != nil {
		category := "secret_unavailable"
		if err.Error() == "secret_invalid" {
			category = "secret_invalid"
		}
		return TestResult{OK: false, Error: category}, nil
	}
	now := e.clock()
	eventID := domain.NewID("test")
	opt := testDeliveryOptions(dest)
	opt.locale = e.telegramLocale(ctx, "")
	if strings.TrimSpace(dest.Kind) == KindWebPush {
		outcome := e.sendWebPush(ctx, dest, secret, opt, eventID, "test", now, map[string]string{}, "", true)
		return TestResult{
			OK:         outcome.errCategory == "",
			EventID:    eventID,
			HTTPStatus: outcome.status,
			Error:      outcome.errCategory,
		}, nil
	}
	outcome := e.doHTTP(ctx, dest.Kind, func(attemptCtx context.Context) (*http.Request, error) {
		return buildDeliveryRequest(attemptCtx, dest, secret, eventID, "test", now, map[string]string{}, "", true, opt)
	})
	return TestResult{
		OK:         outcome.errCategory == "",
		EventID:    eventID,
		HTTPStatus: outcome.status,
		Error:      outcome.errCategory,
	}, nil
}
