// Package viewstate tracks which list view each open client tab is currently
// displaying. Views are ephemeral and expire unless the client keeps sending
// heartbeats, so the store is intentionally in-memory only.
package viewstate

import (
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Scope identifies the kind of list view a client is displaying.
type Scope string

const (
	// ScopeUnifiedInbox is the cross-mailbox unified inbox view.
	ScopeUnifiedInbox Scope = "unified-inbox"
	// ScopeFolder is one folder inside one mailbox.
	ScopeFolder Scope = "folder"
)

// DefaultTTL is used when New receives a non-positive ttl.
const DefaultTTL = 90 * time.Second

const (
	maxIDLength = 128
)

var (
	// ErrInvalidID reports a view id that is empty, too long or contains
	// control characters.
	ErrInvalidID = errors.New("invalid view id")
	// ErrInvalidScope reports a scope other than unified-inbox or folder.
	ErrInvalidScope = errors.New("invalid view scope")
	// ErrInvalidTarget reports a mailbox/folder id that is missing, too long,
	// contains control characters or is inconsistent with the scope.
	ErrInvalidTarget = errors.New("invalid view target")
)

// View is one active client view registration.
type View struct {
	ID        string
	Scope     Scope
	MailboxID string
	FolderID  string
	ExpiresAt time.Time
}

// Service is a concurrency-safe in-memory view store.
type Service struct {
	ttl   time.Duration
	now   func() time.Time
	mu    sync.Mutex
	views map[string]View
}

// New creates an in-memory store; view expires after ttl since last Put.
// Default ttl 90s if <=0.
func New(ttl time.Duration, now func() time.Time) *Service {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if now == nil {
		now = time.Now
	}
	return &Service{
		ttl:   ttl,
		now:   now,
		views: make(map[string]View),
	}
}

// Put upserts one view for a client-generated viewID and refreshes expiry.
func (s *Service) Put(id string, scope Scope, mailboxID, folderID string) error {
	if s == nil {
		return errors.New("view state service is unavailable")
	}
	if !validViewID(id) {
		return ErrInvalidID
	}
	switch scope {
	case ScopeUnifiedInbox:
		if mailboxID != "" || folderID != "" {
			return ErrInvalidTarget
		}
	case ScopeFolder:
		if !validViewID(mailboxID) || !validViewID(folderID) {
			return ErrInvalidTarget
		}
	default:
		return ErrInvalidScope
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.views == nil {
		s.views = make(map[string]View)
	}
	s.views[id] = View{
		ID:        id,
		Scope:     scope,
		MailboxID: mailboxID,
		FolderID:  folderID,
		ExpiresAt: now.Add(s.ttl),
	}
	return nil
}

// Delete removes one view.
func (s *Service) Delete(id string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.views, id)
}

// Active returns non-expired views sorted deterministically by ID and prunes
// expired entries.
func (s *Service) Active() []View {
	if s == nil {
		return nil
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]View, 0, len(s.views))
	for id, v := range s.views {
		if !v.ExpiresAt.After(now) {
			delete(s.views, id)
			continue
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func validViewID(s string) bool {
	if s == "" || len(s) > maxIDLength*utf8.UTFMax {
		return false
	}
	if !utf8.ValidString(s) {
		return false
	}
	if utf8.RuneCountInString(s) > maxIDLength {
		return false
	}
	if strings.TrimSpace(s) == "" {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
