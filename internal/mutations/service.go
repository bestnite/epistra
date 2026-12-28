// Package mutations owns the durable queue and shared provider execution path
// for message flag, membership and label operations.
package mutations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/mail/factory"
	"mail/internal/mailauth"
	"mail/internal/settings"
)

const (
	maxInputIDs  = 200
	maxFieldLen  = 512
	defaultTick  = time.Second
	retentionTTL = 7 * 24 * time.Hour
)

// ProviderSource constructs a provider adapter for one mailbox. It is
// satisfied by *factory.Factory and small test doubles.
type ProviderSource interface {
	ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error)
}

// Settings is the effective settings subset used for provider timeouts and
// retry budgets.
type Settings interface {
	Int(ctx context.Context, mailboxID, key string) (int, error)
	Bool(ctx context.Context, mailboxID, key string) (bool, error)
}

// Limiter is the app-wide provider request limiter subset.
type Limiter interface {
	Acquire(ctx context.Context, host string) error
	Release(host string)
}

// Options configures the mutation queue service.
type Options struct {
	Store        domain.Store
	Settings     Settings
	Providers    ProviderSource
	Limiter      Limiter
	Events       *events.Broker
	AuthFailures mailauth.Marker
	Paused       func() bool
	Now          func() time.Time
	Tick         time.Duration
}

// Service coordinates durable mutation jobs and the shared executor.
type Service struct {
	opts Options
	now  func() time.Time
	wake chan struct{}
	sem  chan struct{}

	pruneMu   sync.Mutex
	lastPrune time.Time

	lockMu   sync.Mutex
	msgLocks map[string]*sync.Mutex
}

// New builds a mutation queue service.
func New(opts Options) *Service {
	s := &Service{
		opts:     opts,
		now:      time.Now,
		wake:     make(chan struct{}, 1),
		sem:      make(chan struct{}, 4),
		msgLocks: map[string]*sync.Mutex{},
	}
	if opts.Now != nil {
		s.now = opts.Now
	}
	if opts.Tick <= 0 {
		s.opts.Tick = defaultTick
	}
	return s
}

// Store returns the service store (used by API wrappers and tests).
func (s *Service) Store() domain.Store {
	if s == nil {
		return nil
	}
	return s.opts.Store
}

// Queue returns the durable repository when the store supports it.
func (s *Service) Queue() domain.MutationQueueRepo {
	if s == nil || s.opts.Store == nil {
		return nil
	}
	if qs, ok := s.opts.Store.(domain.MutationQueueStore); ok {
		return qs.MutationJobs()
	}
	return nil
}

// lockMessages serializes provider execution and cache settlement for the
// same mailbox message across the worker and synchronous callers. Keys are
// locked in sorted order to avoid deadlocks.
func (s *Service) lockMessages(mailboxID string, providerIDs []string) func() {
	if s == nil || len(providerIDs) == 0 {
		return func() {}
	}
	keys := make([]string, 0, len(providerIDs))
	seen := make(map[string]bool, len(providerIDs))
	for _, id := range providerIDs {
		if id == "" {
			continue
		}
		key := mailboxID + "\x00" + id
		if seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
	}
	sort.Strings(keys)
	locks := make([]*sync.Mutex, 0, len(keys))
	s.lockMu.Lock()
	if s.msgLocks == nil {
		s.msgLocks = map[string]*sync.Mutex{}
	}
	for _, key := range keys {
		l := s.msgLocks[key]
		if l == nil {
			l = &sync.Mutex{}
			s.msgLocks[key] = l
		}
		locks = append(locks, l)
	}
	s.lockMu.Unlock()
	for _, l := range locks {
		l.Lock()
	}
	return func() {
		for i := len(locks) - 1; i >= 0; i-- {
			locks[i].Unlock()
		}
	}
}

// Wake nudges the background worker without blocking.
func (s *Service) Wake() {
	if s == nil || s.wake == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) paused() bool {
	return s != nil && s.opts.Paused != nil && s.opts.Paused()
}

func (s *Service) providerOpContext(ctx context.Context, mailboxID string) (context.Context, context.CancelFunc) {
	timeout := 20
	if s != nil && s.opts.Settings != nil {
		if v, err := s.opts.Settings.Int(ctx, mailboxID, settings.KeyRequestTimeout); err == nil && v > 0 {
			timeout = v
		}
	}
	if timeout < 1 {
		timeout = 1
	}
	if timeout > 120 {
		timeout = 120
	}
	return context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
}

func (s *Service) retryBudget(ctx context.Context, mailboxID string) int {
	budget := 3
	if s != nil && s.opts.Settings != nil {
		if v, err := s.opts.Settings.Int(ctx, mailboxID, settings.KeyRetryBudget); err == nil {
			budget = v
		}
	}
	if budget < 0 {
		budget = 0
	}
	if budget > 10 {
		budget = 10
	}
	return budget
}

func (s *Service) maxConcurrent(ctx context.Context) int {
	n := 4
	if s != nil && s.opts.Settings != nil {
		if v, err := s.opts.Settings.Int(ctx, "", settings.KeyMaxConcurrent); err == nil && v > 0 {
			n = v
		}
	}
	if n < 1 {
		n = 1
	}
	if n > 16 {
		n = 16
	}
	return n
}

// ValidOp reports whether op is a supported mutation operation.
func ValidOp(op string) bool {
	switch op {
	case "read", "unread", "flag", "unflag", "archive", "trash", "junk", "not_junk", "move", "add_label", "remove_label":
		return true
	}
	return false
}

// NeedsFolder reports whether op requires a target folder id.
func NeedsFolder(op string) bool {
	return op == "move" || op == "add_label" || op == "remove_label"
}

// Supported reports whether provider capabilities allow op.
func Supported(caps domain.CapabilitySet, op string) bool {
	switch op {
	case "read", "unread", "flag", "unflag":
		return caps.Flags
	case "archive":
		return caps.Archive
	case "trash":
		return caps.Trash
	case "junk", "not_junk":
		return caps.Junk
	case "move":
		return caps.Move
	case "add_label", "remove_label":
		return caps.Labels
	}
	return false
}

func hasControl(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// Input is the shared mutation request shape.
type Input struct {
	RequestID string
	IDs       []string
	ID        string
	Op        string
	FolderID  string
}

type normalizedInput struct {
	Op       string
	FolderID string
	IDs      []string
}

func normalizeInput(in Input) (normalizedInput, []domain.FieldError) {
	op := strings.ToLower(strings.TrimSpace(in.Op))
	folderID := strings.TrimSpace(in.FolderID)
	var fields []domain.FieldError
	if !ValidOp(op) {
		fields = append(fields, domain.FieldError{Field: "op", Message: "op is not supported"})
	}
	if NeedsFolder(op) {
		if folderID == "" {
			fields = append(fields, domain.FieldError{Field: "folderId", Message: "folderId is required for this operation"})
		} else if len(folderID) > maxFieldLen || hasControl(folderID) {
			fields = append(fields, domain.FieldError{Field: "folderId", Message: "folderId is invalid"})
		}
	}
	rawIDs := append([]string(nil), in.IDs...)
	if single := strings.TrimSpace(in.ID); single != "" {
		found := false
		for _, id := range rawIDs {
			if strings.TrimSpace(id) == single {
				found = true
				break
			}
		}
		if !found {
			rawIDs = append(rawIDs, single)
		}
	}
	ids := make([]string, 0, len(rawIDs))
	seen := make(map[string]bool, len(rawIDs))
	for _, id := range rawIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			fields = append(fields, domain.FieldError{Field: "ids", Message: "message ids must not be empty"})
			continue
		}
		if len(id) > 1024 || hasControl(id) {
			fields = append(fields, domain.FieldError{Field: "ids", Message: "message id is invalid"})
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		fields = append(fields, domain.FieldError{Field: "ids", Message: "at least one message id is required"})
	}
	if len(ids) > maxInputIDs {
		fields = append(fields, domain.FieldError{Field: "ids", Message: "at most 200 message ids are allowed"})
	}
	if len(fields) > 0 {
		return normalizedInput{}, fields
	}
	return normalizedInput{Op: op, FolderID: folderID, IDs: ids}, nil
}

func requestHash(op, folderID string, ids []string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(op))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(folderID))
	_, _ = h.Write([]byte{0})
	for _, id := range ids {
		_, _ = h.Write([]byte(id))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ResolveProviderFolderID maps a local folder id to its provider folder id.
// Unknown values are passed through as provider folder ids, matching the
// existing mutation endpoint behavior for folders not yet cached locally.
func ResolveProviderFolderID(folders []domain.Folder, folderID string) string {
	id := strings.TrimSpace(folderID)
	if id == "" {
		return ""
	}
	for _, f := range folders {
		if f.ID == id {
			if pid := strings.TrimSpace(f.ProviderID); pid != "" {
				return pid
			}
			return id
		}
	}
	return id
}

// FolderExists reports whether folderID matches a cached local id or provider
// id. Unknown ids are accepted as provider ids for compatibility.
func FolderExists(folders []domain.Folder, folderID string) bool {
	id := strings.TrimSpace(folderID)
	if id == "" {
		return false
	}
	for _, f := range folders {
		if f.ID == id || strings.TrimSpace(f.ProviderID) == id {
			return true
		}
	}
	return false
}

func providerHost(mb *domain.Mailbox) string {
	if mb == nil {
		return ""
	}
	if mb.Config.IMAP != nil && strings.TrimSpace(mb.Config.IMAP.Host) != "" {
		return strings.TrimSpace(mb.Config.IMAP.Host)
	}
	switch mb.Provider {
	case domain.ProviderGmail:
		return "gmail.googleapis.com"
	case domain.ProviderGraph:
		return "graph.microsoft.com"
	case domain.ProviderIMAP:
		return "imap"
	default:
		return string(mb.Provider)
	}
}

// ProviderErrorCategory returns a safe machine token for provider errors.
func ProviderErrorCategory(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, factory.ErrReauthorizationRequired):
		return "reauthorization_required"
	case errors.Is(err, domain.ErrUnauthorized):
		return "reauthorization_required"
	case errors.Is(err, domain.ErrForbidden):
		return "forbidden"
	case errors.Is(err, domain.ErrNotFound):
		return "not_found"
	case errors.Is(err, domain.ErrUnsupported):
		return "unsupported"
	case errors.Is(err, domain.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, domain.ErrTooLarge):
		return "too_large"
	case errors.Is(err, domain.ErrConflict):
		return "conflict"
	case errors.Is(err, domain.ErrDisabled):
		return "disabled"
	case errors.Is(err, domain.ErrUnavailable):
		return "unavailable"
	case errors.Is(err, domain.ErrInvalid):
		return "invalid_request"
	}
	return "provider_error"
}
