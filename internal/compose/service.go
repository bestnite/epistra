// Package compose owns server-side composition for the single-owner webmail:
// versioned drafts, private upload validation, reply/forward prefill, HTML
// sanitization for outgoing mail, MIME construction and send attempts.
//
// The package takes narrow consumer-side interfaces so *domain.Store,
// *settings.Service and the provider factory satisfy it structurally.
package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"mail/internal/domain"
	"mail/internal/files"
	"mail/internal/settings"
)

// Store is the subset of domain repositories compose needs. *domain.Store
// satisfies it.
type Store interface {
	Mailboxes() domain.MailboxRepo
	Drafts() domain.DraftRepo
	Uploads() domain.UploadRepo
	Attempts() domain.AttemptRepo
}

// Settings is the resolved settings reader. *settings.Service satisfies it.
type Settings interface {
	Int(ctx context.Context, mailboxID, key string) (int, error)
	String(ctx context.Context, mailboxID, key string) (string, error)
	Bool(ctx context.Context, mailboxID, key string) (bool, error)
	Effective(ctx context.Context, mailboxID, key string) (json.RawMessage, error)
}

// Providers creates a provider adapter for one mailbox. The provider factory
// satisfies it.
type Providers interface {
	ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error)
}

// MessageContentCache returns raw MIME bytes already cached for display.
// partial reports that the bytes contain only display content without
// ordinary attachment payloads. ok is false on a cache miss.
type MessageContentCache interface {
	CachedRaw(ctx context.Context, messageID string) (raw []byte, partial bool, ok bool, err error)
}

// Draft modes, draft states, prefill actions and mailbox/scope names.
const (
	ModeRich  = "rich"
	ModePlain = "plain"

	StatusDraft     = "draft"
	StatusSent      = "sent"
	StatusDiscarded = "discarded"

	ActionNew      = "new"
	ActionReply    = "reply"
	ActionReplyAll = "reply_all"
	ActionForward  = "forward"

	// GlobalMailbox is the owner scope for global signature assets.
	GlobalMailbox = "global"

	// Attempt statuses mirror domain send attempt states.
	AttemptPending  = "pending"
	AttemptAccepted = "accepted"
	AttemptPartial  = "partial"
	AttemptRejected = "rejected"
	AttemptUnknown  = "unknown"
)

// Inline raster limits. Inline uploads must decode within these bounds.
const (
	MaxInlineWidth  = 8192
	MaxInlineHeight = 8192
	MaxInlinePixels = 40_000_000
)

// WarningDuplicatePossible is set on retries that confirm an unknown outcome.
const WarningDuplicatePossible = "Retry of an unknown send: a duplicate message may be delivered."

// Default limits used when Settings is nil (useful for isolated tests) or a
// key has no stored value.
const (
	defaultUploadBudgetMB = 25
	defaultComposeMode    = ModeRich
	defaultQuoteReplies   = true

	maxConcurrentUploads = 4
)

// Service implements composition, upload and send operations.
type Service struct {
	store     Store
	settings  Settings
	providers Providers
	files     *files.Store
	now       func() time.Time
	content   MessageContentCache
	uploadSem chan struct{}
}

// NewService wires compose to its collaborators. settings and providers may be
// nil for operations that do not need them; files must be non-nil for upload
// and MIME operations.
func NewService(st Store, stg Settings, providers Providers, fs *files.Store) *Service {
	return &Service{
		store:     st,
		settings:  stg,
		providers: providers,
		files:     fs,
		now:       time.Now,
		uploadSem: make(chan struct{}, maxConcurrentUploads),
	}
}

func (s *Service) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

// SetContentCache wires the reader body cache used to answer reply prefills
// without contacting the provider again. Call before serving requests.
func (s *Service) SetContentCache(cache MessageContentCache) {
	if s != nil {
		s.content = cache
	}
}

// settingInt resolves an integer preference with a fallback for nil Settings
// or an empty stored value. Real *settings.Service always resolves a default,
// so errors are propagated.
func (s *Service) settingInt(ctx context.Context, mailboxID, key string, def int) (int, error) {
	if s.settings == nil {
		return def, nil
	}
	v, err := s.settings.Int(ctx, mailboxID, key)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return def, nil
		}
		return 0, err
	}
	return v, nil
}

func (s *Service) settingString(ctx context.Context, mailboxID, key, def string) (string, error) {
	if s.settings == nil {
		return def, nil
	}
	v, err := s.settings.String(ctx, mailboxID, key)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return def, nil
		}
		return "", err
	}
	if v == "" {
		return def, nil
	}
	return v, nil
}

func (s *Service) settingBool(ctx context.Context, mailboxID, key string, def bool) (bool, error) {
	if s.settings == nil {
		return def, nil
	}
	v, err := s.settings.Bool(ctx, mailboxID, key)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return def, nil
		}
		return false, err
	}
	return v, nil
}

func (s *Service) settingEffective(ctx context.Context, mailboxID, key string) (json.RawMessage, error) {
	if s.settings == nil {
		return nil, nil
	}
	v, err := s.settings.Effective(ctx, mailboxID, key)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return v, nil
}

// uploadBudgetMB resolves limits.uploadBudgetMB (global scope) and converts it
// to bytes. Global/signature uploads resolve the global scope (mailboxID "").
func (s *Service) uploadBudgetMB(ctx context.Context, mailboxID string) (int, error) {
	if mailboxID == GlobalMailbox {
		mailboxID = ""
	}
	mb, err := s.settingInt(ctx, mailboxID, settings.KeyUploadBudgetMB, defaultUploadBudgetMB)
	if err != nil {
		return 0, err
	}
	if mb <= 0 {
		mb = defaultUploadBudgetMB
	}
	return mb, nil
}

func (s *Service) uploadBudgetBytes(ctx context.Context, mailboxID string) (int64, int, error) {
	mb, err := s.uploadBudgetMB(ctx, mailboxID)
	if err != nil {
		return 0, 0, err
	}
	return int64(mb) * 1024 * 1024, mb, nil
}

// UploadBudget reports the effective max upload bytes and limit in MiB for a
// mailbox, honoring mailbox overrides exactly as UploadFile does.
func (s *Service) UploadBudget(ctx context.Context, mailboxID string) (int64, int, error) {
	if err := s.requireStore(); err != nil {
		return 0, 0, err
	}
	return s.uploadBudgetBytes(ctx, strings.TrimSpace(mailboxID))
}

func (s *Service) defaultMode(ctx context.Context, mailboxID string) (string, error) {
	mode, err := s.settingString(ctx, mailboxID, settings.KeyComposeMode, defaultComposeMode)
	if err != nil {
		return "", err
	}
	if mode != ModeRich && mode != ModePlain {
		mode = defaultComposeMode
	}
	return mode, nil
}

func (s *Service) requireStore() error {
	if s == nil || s.store == nil {
		return fmt.Errorf("compose store unavailable: %w", domain.ErrUnavailable)
	}
	return nil
}

func (s *Service) requireFiles() error {
	if s == nil || s.files == nil {
		return fmt.Errorf("compose file storage unavailable: %w", domain.ErrUnavailable)
	}
	return nil
}

// lookupMailbox loads a mailbox or returns a wrapped domain.ErrNotFound.
func (s *Service) lookupMailbox(ctx context.Context, id string) (*domain.Mailbox, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("mailbox id required: %w", domain.ErrNotFound)
	}
	mb, err := s.store.Mailboxes().GetMailbox(ctx, id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("mailbox: %w", domain.ErrNotFound)
		}
		return nil, err
	}
	return mb, nil
}

// fieldErrors accumulates validation failures into one domain.ValidationError.
type fieldErrors struct {
	fields []domain.FieldError
}

func (f *fieldErrors) add(field, message string) {
	f.fields = append(f.fields, domain.FieldError{Field: field, Message: message})
}

func (f *fieldErrors) len() int { return len(f.fields) }

func (f *fieldErrors) err() error {
	if len(f.fields) == 0 {
		return nil
	}
	return &domain.ValidationError{Fields: f.fields}
}

// hasHeaderControl reports whether s contains CR, LF, NUL or other C0/DEL
// controls (tab is allowed in structured headers only; callers reject it in
// subjects and addresses through this stricter helper).
func hasHeaderControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func validateHeaderValue(f *fieldErrors, field, value string) {
	if hasHeaderControl(value) {
		f.add(field, "must not contain control characters or line breaks")
	}
}
