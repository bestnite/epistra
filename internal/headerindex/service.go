// Package headerindex maintains a durable, complete local index of every
// message header for each mailbox folder. It is independent from Inbox
// arrival processing: it never creates arrival records, notifications or body
// download jobs.
package headerindex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/flagsync"
	"mail/internal/mailauth"
	"mail/internal/mutationgen"
	"mail/internal/settings"
)

var errStaleMutationGeneration = errors.New("headerindex: stale mutation generation")

const (
	reconcilePeriod = 12 * time.Hour
	defaultInterval = 30 * time.Minute
	requestTimeout  = 30 * time.Second
	staleRetryDelay = time.Second
	pageLimit       = 25
)

// ProviderSource opens one provider for a mailbox.
type ProviderSource interface {
	ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error)
}

// Limiter is the shared app-wide provider limiter.
type Limiter interface {
	Acquire(ctx context.Context, host string) error
	Release(host string)
}

// Settings resolves typed effective settings for a mailbox.
type Settings interface {
	Int(ctx context.Context, mailboxID, key string) (int, error)
}

type Options struct {
	Store        domain.Store
	Providers    ProviderSource
	Settings     Settings
	Limiter      Limiter
	Events       *events.Broker
	AuthFailures mailauth.Marker
	Paused       func() bool
	Now          func() time.Time
	Tick         time.Duration
}

type folderState struct {
	FolderID          string            `json:"folderId"`
	Name              string            `json:"name,omitempty"`
	Role              domain.FolderRole `json:"role,omitempty"`
	Status            string            `json:"status"` // pending, indexing, complete, failed
	Cursor            string            `json:"cursor,omitempty"`
	PageToken         string            `json:"pageToken,omitempty"`
	BaselineDone      bool              `json:"baselineDone"`
	Total             int               `json:"total,omitempty"`
	Processed         int               `json:"processed,omitempty"`
	LastError         string            `json:"lastError,omitempty"`
	RetryCount        int               `json:"retryCount,omitempty"`
	LastSuccess       time.Time         `json:"lastSuccessAt,omitempty"`
	NextCheckAt       time.Time         `json:"nextCheckAt,omitempty"`
	ReconcileAt       time.Time         `json:"reconcileAt,omitempty"`
	BaselineStartedAt time.Time         `json:"baselineStartedAt,omitempty"`
	FlagVersion       string            `json:"flagVersion,omitempty"`
	UpdatedAt         time.Time         `json:"updatedAt,omitempty"`
}

type indexState struct {
	Status           string        `json:"status"` // indexing, complete, failed
	Paused           bool          `json:"paused,omitempty"`
	Initialized      bool          `json:"initialized"`
	MailboxWide      bool          `json:"mailboxWide,omitempty"`
	Folders          []folderState `json:"folders"`
	FoldersCheckedAt time.Time     `json:"foldersCheckedAt,omitempty"`
	StartedAt        time.Time     `json:"startedAt,omitempty"`
	NextAttemptAt    time.Time     `json:"nextAttemptAt,omitempty"`
	UpdatedAt        time.Time     `json:"updatedAt,omitempty"`
	FinishedAt       time.Time     `json:"finishedAt,omitempty"`
	LastError        string        `json:"lastError,omitempty"`
}

// Service owns the per-mailbox header index state and background worker.
type Service struct {
	opts Options
	now  func() time.Time

	mu     sync.Mutex
	hintMu sync.Mutex
	hints  map[string]time.Time
	wake   chan struct{}
}

func New(opts Options) *Service {
	s := &Service{opts: opts, hints: map[string]time.Time{}, wake: make(chan struct{}, 1)}
	s.now = time.Now
	if opts.Now != nil {
		s.now = opts.Now
	}
	if s.opts.Tick <= 0 {
		s.opts.Tick = time.Second
	}
	return s
}

func (s *Service) metaKey(mailboxID string) string { return domain.HeaderIndexStateMetaKey(mailboxID) }

func (s *Service) paused() bool {
	return s.opts.Paused != nil && s.opts.Paused()
}

func (s *Service) emit(mailboxID, reason string) {
	if s.opts.Events != nil {
		s.opts.Events.Publish("mailbox-changed", map[string]any{"mailboxId": mailboxID, "reason": reason})
	}
}

func (s *Service) wakeUp() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) loadState(ctx context.Context, mailboxID string) (*indexState, error) {
	raw, err := s.opts.Store.Meta().Get(ctx, s.metaKey(mailboxID))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var st indexState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil, nil
	}
	return &st, nil
}

func (s *Service) saveState(ctx context.Context, mailboxID string, st *indexState) error {
	st.UpdatedAt = s.now().UTC()
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return s.opts.Store.Meta().Set(ctx, s.metaKey(mailboxID), string(raw))
}

// Run drives the background header index until ctx is canceled.
func (s *Service) Run(ctx context.Context) {
	if s == nil || s.opts.Store == nil {
		return
	}
	delay := time.Duration(0)
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
		busy := s.tick(ctx)
		if busy {
			delay = 10 * time.Millisecond
		} else {
			delay = s.opts.Tick
		}
	}
}

func (s *Service) tick(ctx context.Context) bool {
	if s.paused() || ctx.Err() != nil {
		return false
	}
	mailboxes, err := s.opts.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return false
	}
	busy := false
	for i := range mailboxes {
		mb := &mailboxes[i]
		if mb.State != domain.MailboxActive {
			continue
		}
		if s.stepMailbox(ctx, mb) {
			busy = true
		}
	}
	return busy
}

func (s *Service) interval(ctx context.Context, mailboxID string) time.Duration {
	if s.opts.Settings != nil {
		if v, err := s.opts.Settings.Int(ctx, mailboxID, settings.KeyHeaderIndex); err == nil {
			if v < 5 {
				v = 5
			}
			if v > 1440 {
				v = 1440
			}
			return time.Duration(v) * time.Minute
		}
	}
	return defaultInterval
}

func (s *Service) stepMailbox(ctx context.Context, mb *domain.Mailbox) bool {
	s.mu.Lock()
	st, err := s.loadState(ctx, mb.ID)
	s.mu.Unlock()
	if err != nil {
		return false
	}
	now := s.now().UTC()
	if st == nil {
		st = &indexState{Status: "indexing", StartedAt: now, FoldersCheckedAt: now}
		if !s.initializeFolders(ctx, mb, st) {
			s.mu.Lock()
			failed := &indexState{
				Status:        "failed",
				LastError:     "unavailable",
				StartedAt:     now,
				NextAttemptAt: now.Add(5 * time.Minute),
			}
			_ = s.saveState(ctx, mb.ID, failed)
			s.mu.Unlock()
			s.emit(mb.ID, "header-index-progress")
			return true
		}
		st.Initialized = true
		s.mu.Lock()
		err = s.saveState(ctx, mb.ID, st)
		s.mu.Unlock()
		if err != nil {
			return false
		}
		s.emit(mb.ID, "header-index-started")
		return true
	}
	if st.Paused {
		return false
	}
	if !st.Initialized {
		if !st.NextAttemptAt.IsZero() && now.Before(st.NextAttemptAt) {
			return false
		}
		if !s.initializeFolders(ctx, mb, st) {
			s.mu.Lock()
			st.Status = "failed"
			st.LastError = "unavailable"
			st.NextAttemptAt = now.Add(5 * time.Minute)
			_ = s.saveState(ctx, mb.ID, st)
			s.mu.Unlock()
			return true
		}
		st.Initialized = true
		st.Status = "indexing"
		st.LastError = ""
		st.NextAttemptAt = time.Time{}
		s.mu.Lock()
		err = s.saveState(ctx, mb.ID, st)
		s.mu.Unlock()
		return err == nil
	}
	if !st.MailboxWide {
		if idx, ok := s.pickBaselineFolder(st, now); ok {
			return s.runBaselinePage(ctx, mb, st, idx)
		}
	}
	if st.MailboxWide && len(st.Folders) == 1 && !st.Folders[0].BaselineDone &&
		(st.Folders[0].Status != "failed" || baselineRetryDue(st.Folders[0], now)) {
		return s.runBaselinePage(ctx, mb, st, 0)
	}
	// All baseline pages are complete (or failed and waiting for retry).
	updated := s.recomputeStatus(st, now)
	if updated {
		s.mu.Lock()
		_ = s.saveState(ctx, mb.ID, st)
		s.mu.Unlock()
	}
	if st.Status == "indexing" {
		return false
	}
	// Merge newly created or removed folders occasionally.
	interval := s.interval(ctx, mb.ID)
	if !st.MailboxWide && (st.FoldersCheckedAt.IsZero() || now.Sub(st.FoldersCheckedAt) >= interval) {
		changed := s.reconcileFolderList(ctx, mb, st)
		st.FoldersCheckedAt = now
		s.mu.Lock()
		_ = s.saveState(ctx, mb.ID, st)
		s.mu.Unlock()
		if changed {
			return true
		}
	}
	// Mid-pass incremental folder first.
	if idx, ok := s.pickIncrementalFolder(st, now, true); ok {
		return s.runIncrementalPage(ctx, mb, st, idx, interval)
	}
	// Push hints let a Graph Inbox delta run ahead of its periodic check.
	if idx, ok := s.pickHintedInbox(st, mb.ID, now); ok {
		s.clearInboxHint(mb.ID)
		return s.runIncrementalPage(ctx, mb, st, idx, interval)
	}
	// IMAP flag/deletion reconcile when due.
	if mb.Provider == domain.ProviderIMAP {
		if idx, ok := s.pickReconcileFolder(st, now); ok {
			return s.runReconcile(ctx, mb, st, idx, interval)
		}
	}
	if idx, ok := s.pickIncrementalFolder(st, now, false); ok {
		return s.runIncrementalPage(ctx, mb, st, idx, interval)
	}
	return false
}

func (s *Service) pickBaselineFolder(st *indexState, now time.Time) (int, bool) {
	for i := range st.Folders {
		f := st.Folders[i]
		if !f.BaselineDone && (f.Status != "failed" || baselineRetryDue(f, now)) {
			return i, true
		}
	}
	return 0, false
}

func baselineBackoff(retries int) time.Duration {
	switch {
	case retries <= 1:
		return time.Minute
	case retries == 2:
		return 5 * time.Minute
	case retries == 3:
		return 15 * time.Minute
	default:
		return time.Hour
	}
}

func baselineRetryable(category string) bool {
	switch category {
	case "timeout", "rate_limited", "unavailable", "stale_generation":
		return true
	default:
		return false
	}
}

// baselineRetryDue treats legacy failed rows with no scheduled check as due
// now so an upgrade recovers directories that previously stopped forever.
func baselineRetryDue(f folderState, now time.Time) bool {
	if f.BaselineDone || f.Status != "failed" || !baselineRetryable(f.LastError) {
		return false
	}
	return f.NextCheckAt.IsZero() || !f.NextCheckAt.After(now)
}

// HintInbox schedules one immediate incremental pass for a mailbox's Inbox
// folder. It is used by Graph update notifications and is intentionally only
// an in-memory wake-up; the regular interval remains the fallback.
func (s *Service) HintInbox(mailboxID string) {
	if s == nil || strings.TrimSpace(mailboxID) == "" {
		return
	}
	s.hintMu.Lock()
	if s.hints == nil {
		s.hints = map[string]time.Time{}
	}
	s.hints[mailboxID] = s.now().UTC()
	s.hintMu.Unlock()
	s.wakeUp()
}

func (s *Service) hasInboxHint(mailboxID string) bool {
	s.hintMu.Lock()
	defer s.hintMu.Unlock()
	_, ok := s.hints[mailboxID]
	return ok
}

func (s *Service) clearInboxHint(mailboxID string) {
	s.hintMu.Lock()
	delete(s.hints, mailboxID)
	s.hintMu.Unlock()
}

func (s *Service) pickHintedInbox(st *indexState, mailboxID string, now time.Time) (int, bool) {
	if !s.hasInboxHint(mailboxID) {
		return 0, false
	}
	for i := range st.Folders {
		f := st.Folders[i]
		if f.Role != domain.FolderInbox && !strings.EqualFold(f.FolderID, "INBOX") {
			continue
		}
		if !f.BaselineDone || f.PageToken != "" {
			continue
		}
		// Do not bypass a recent incremental failure; the hint can wait for
		// the normal backoff without hammering the provider.
		if f.LastError != "" && f.NextCheckAt.After(now) {
			return 0, false
		}
		return i, true
	}
	return 0, false
}

func (s *Service) pickIncrementalFolder(st *indexState, now time.Time, midPass bool) (int, bool) {
	for i := range st.Folders {
		f := st.Folders[i]
		if !f.BaselineDone {
			continue
		}
		if midPass {
			if f.PageToken != "" {
				return i, true
			}
			continue
		}
		if f.PageToken == "" && (f.NextCheckAt.IsZero() || !f.NextCheckAt.After(now)) {
			return i, true
		}
	}
	return 0, false
}

func (s *Service) pickReconcileFolder(st *indexState, now time.Time) (int, bool) {
	for i := range st.Folders {
		f := st.Folders[i]
		if !f.BaselineDone || f.PageToken != "" {
			continue
		}
		if f.ReconcileAt.IsZero() || !f.ReconcileAt.After(now) {
			return i, true
		}
	}
	return 0, false
}

// initializeFolders loads eligible folders for a mailbox. Gmail is indexed as
// one mailbox-wide pseudo folder because every message response carries its
// complete label membership.
func (s *Service) initializeFolders(ctx context.Context, mb *domain.Mailbox, st *indexState) bool {
	st.MailboxWide = mb.Provider == domain.ProviderGmail
	if st.MailboxWide {
		// Make sure folder labels are cached so Junk/Trash can be filtered.
		_, _ = s.ensureStoreFolders(ctx, mb)
		st.Folders = []folderState{{FolderID: "", Name: "", Role: "", Status: "pending"}}
		return true
	}
	folders, err := s.ensureStoreFolders(ctx, mb)
	if err != nil {
		return false
	}
	out := make([]folderState, 0, len(folders))
	for i := range folders {
		f := folders[i]
		if f.Role == domain.FolderJunk || f.Role == domain.FolderTrash {
			continue
		}
		if strings.TrimSpace(f.ProviderID) == "" {
			continue
		}
		fs := folderState{FolderID: f.ProviderID, Name: f.Name, Role: f.Role, Status: "pending"}
		if f.CountsKnown && f.TotalCount > 0 {
			fs.Total = f.TotalCount
		}
		out = append(out, fs)
	}
	st.Folders = out
	return true
}

func (s *Service) ensureStoreFolders(ctx context.Context, mb *domain.Mailbox) ([]domain.Folder, error) {
	folders, err := s.opts.Store.Folders().ListFolders(ctx, mb.ID)
	if err != nil {
		return nil, err
	}
	if len(folders) > 0 {
		return folders, nil
	}
	prov, release, ok := s.providerForStep(ctx, mb)
	if !ok {
		return nil, errors.New("provider unavailable")
	}
	defer func() {
		_ = prov.Close()
		release()
	}()
	callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	listed, err := prov.ListFolders(callCtx)
	if err != nil {
		return nil, err
	}
	cleaned := make([]domain.Folder, 0, len(listed))
	now := s.now().UTC()
	for i := range listed {
		f := listed[i]
		if strings.TrimSpace(f.ProviderID) == "" {
			continue
		}
		if f.ID == "" {
			f.ID = domain.NewID("fld")
		}
		f.MailboxID = mb.ID
		if f.UpdatedAt.IsZero() {
			f.UpdatedAt = now
		}
		cleaned = append(cleaned, f)
	}
	if err := s.opts.Store.Folders().ReplaceFolders(ctx, mb.ID, cleaned); err != nil {
		return nil, err
	}
	return cleaned, nil
}

func (s *Service) reconcileFolderList(ctx context.Context, mb *domain.Mailbox, st *indexState) bool {
	folders, err := s.opts.Store.Folders().ListFolders(ctx, mb.ID)
	if err != nil {
		return false
	}
	eligible := map[string]domain.Folder{}
	for i := range folders {
		f := folders[i]
		if f.Role == domain.FolderJunk || f.Role == domain.FolderTrash || strings.TrimSpace(f.ProviderID) == "" {
			continue
		}
		eligible[f.ProviderID] = f
	}
	seen := map[string]bool{}
	changed := false
	kept := st.Folders[:0]
	for i := range st.Folders {
		fs := st.Folders[i]
		if _, ok := eligible[fs.FolderID]; !ok {
			changed = true
			continue
		}
		seen[fs.FolderID] = true
		kept = append(kept, fs)
	}
	st.Folders = kept
	for providerID, f := range eligible {
		if seen[providerID] {
			continue
		}
		fs := folderState{FolderID: providerID, Name: f.Name, Role: f.Role, Status: "pending"}
		if f.CountsKnown && f.TotalCount > 0 {
			fs.Total = f.TotalCount
		}
		st.Folders = append(st.Folders, fs)
		changed = true
	}
	if changed && st.Status == "complete" {
		st.Status = "indexing"
		st.FinishedAt = time.Time{}
	}
	return changed
}

// providerForStep opens a provider with the shared limiter held by the
// returned release function for the duration of one provider operation.
func (s *Service) providerForStep(ctx context.Context, mb *domain.Mailbox) (domain.Provider, func(), bool) {
	if s.opts.Providers == nil {
		return nil, func() {}, false
	}
	release := func() {}
	if s.opts.Limiter != nil {
		host := domain.UpstreamHost(mb)
		if err := s.opts.Limiter.Acquire(ctx, host); err != nil {
			return nil, func() {}, false
		}
		release = func() { s.opts.Limiter.Release(host) }
	}
	callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	prov, err := s.opts.Providers.ForMailbox(callCtx, mb)
	cancel()
	if err != nil || prov == nil {
		if errors.Is(err, domain.ErrUnauthorized) {
			s.markAuthFailure(mb.ID)
		}
		release()
		return nil, func() {}, false
	}
	return prov, release, true
}

func (s *Service) runBaselinePage(ctx context.Context, mb *domain.Mailbox, snapshot *indexState, idx int) bool {
	fs := snapshot.Folders[idx]
	now := s.now().UTC()
	prov, release, ok := s.providerForStep(ctx, mb)
	if !ok {
		s.recordBaselineFailure(ctx, mb.ID, idx, fs, "unavailable")
		return true
	}
	defer func() {
		_ = prov.Close()
		release()
	}()
	folder := fs
	expectedCursor := fs.Cursor
	if folder.Cursor == "" && folder.PageToken == "" {
		capCtx, capCancel := context.WithTimeout(ctx, requestTimeout)
		boundary, err := prov.CaptureBoundary(capCtx, folder.FolderID)
		capCancel()
		if err != nil {
			s.recordBaselineFailure(ctx, mb.ID, idx, fs, errorCategory(err))
			return true
		}
		folder.Cursor = string(boundary)
		folder.BaselineStartedAt = now
		s.updateFolderState(ctx, mb.ID, idx, fs.Cursor, fs.PageToken, func(f *folderState, st *indexState) {
			f.Cursor = folder.Cursor
			f.BaselineStartedAt = now
			f.Status = "indexing"
			f.UpdatedAt = s.now().UTC()
		})
		expectedCursor = folder.Cursor
	}
	gen, genErr := mutationgen.Read(ctx, s.opts.Store, mb.ID)
	if genErr != nil {
		s.recordBaselineFailureExpected(ctx, mb.ID, idx, expectedCursor, fs.PageToken, "prune_failed")
		return true
	}
	callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	res, err := prov.SyncPage(callCtx, domain.SyncPageRequest{
		Scope:     domain.SyncScopeHeaders,
		FolderID:  folder.FolderID,
		Baseline:  true,
		State:     json.RawMessage(folder.Cursor),
		PageToken: folder.PageToken,
		Limit:     pageLimit,
		Now:       now,
	})
	if err != nil {
		s.recordBaselineFailureExpected(ctx, mb.ID, idx, expectedCursor, fs.PageToken, errorCategory(err))
		return true
	}
	current, err := mutationgen.StillCurrent(ctx, s.opts.Store, mb.ID, gen)
	if err != nil {
		s.recordBaselineFailureExpected(ctx, mb.ID, idx, expectedCursor, fs.PageToken, "apply_failed")
		return true
	}
	if !current {
		s.recordBaselineFailureExpected(ctx, mb.ID, idx, expectedCursor, fs.PageToken, "stale_generation")
		return true
	}
	if res.NeedRebuild {
		s.updateFolderStateRaw(ctx, mb.ID, idx, expectedCursor, fs.PageToken, func(f *folderState, st *indexState) {
			f.Status = "failed"
			f.LastError = sanitizeReason(res.RebuildReason, "rebuild_required")
			f.Cursor = ""
			f.PageToken = ""
			f.BaselineStartedAt = time.Time{}
			f.FlagVersion = ""
			f.UpdatedAt = s.now().UTC()
			s.recomputeStatus(st, s.now().UTC())
		})
		s.emit(mb.ID, "header-index-progress")
		return true
	}
	processed, _, err := s.applyEventsIfCurrent(ctx, mb, snapshot, gen, res.Events)
	if err != nil {
		if errors.Is(err, errStaleMutationGeneration) {
			s.recordBaselineFailureExpected(ctx, mb.ID, idx, expectedCursor, fs.PageToken, "stale_generation")
			return true
		}
		s.recordBaselineFailureExpected(ctx, mb.ID, idx, expectedCursor, fs.PageToken, "apply_failed")
		return true
	}
	// A baseline is complete only when the provider enumerated the whole
	// folder and returned the cursor that resumes from that completed
	// enumeration. A truncated recent-window baseline has Done set for its
	// own stream but no completed cursor; it must never prune cached rows or
	// be reported as complete.
	complete := res.Done && hasCompletedCursor(res.CompletedCursor)
	if complete {
		pruned, err := s.pruneStaleBaseline(ctx, mb, snapshot, folder, gen)
		if err != nil {
			if errors.Is(err, errStaleMutationGeneration) {
				s.recordBaselineFailureExpected(ctx, mb.ID, idx, expectedCursor, fs.PageToken, "stale_generation")
				return true
			}
			s.recordBaselineFailureExpected(ctx, mb.ID, idx, expectedCursor, fs.PageToken, "prune_failed")
			return true
		}
		if pruned {
			s.emitMessagesChanged(mb.ID)
		}
	}
	s.updateFolderState(ctx, mb.ID, idx, expectedCursor, fs.PageToken, func(f *folderState, st *indexState) {
		f.Cursor = folder.Cursor
		f.Processed += processed
		if complete {
			f.BaselineDone = true
			f.Status = "complete"
			f.PageToken = ""
			f.Cursor = string(res.CompletedCursor)
			f.LastSuccess = now
			f.LastError = ""
			f.RetryCount = 0
			f.BaselineStartedAt = time.Time{}
			f.FlagVersion = ""
			f.UpdatedAt = now
			f.NextCheckAt = now.Add(s.interval(ctx, mb.ID))
			if mb.Provider == domain.ProviderIMAP {
				f.ReconcileAt = now.Add(reconcilePeriod)
			}
		} else if res.Done {
			f.BaselineDone = false
			f.Status = "failed"
			f.PageToken = ""
			f.LastError = "incomplete_baseline"
			f.UpdatedAt = now
		} else if res.NextPageToken == "" {
			f.Status = "failed"
			f.LastError = "invalid_page_response"
			f.UpdatedAt = now
		} else {
			f.Status = "indexing"
			f.PageToken = res.NextPageToken
			f.LastError = ""
			f.UpdatedAt = now
		}
		s.recomputeStatus(st, now)
	})
	return true
}

func hasCompletedCursor(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func (s *Service) recordBaselineFailure(ctx context.Context, mailboxID string, idx int, fs folderState, category string) {
	s.recordBaselineFailureExpected(ctx, mailboxID, idx, fs.Cursor, fs.PageToken, category)
}

func (s *Service) recordBaselineFailureExpected(ctx context.Context, mailboxID string, idx int, cursor, pageToken, category string) {
	s.updateFolderStateRaw(ctx, mailboxID, idx, cursor, pageToken, func(f *folderState, st *indexState) {
		now := s.now().UTC()
		f.Status = "failed"
		f.LastError = category
		f.UpdatedAt = now
		if baselineRetryable(category) {
			f.RetryCount++
			f.NextCheckAt = now.Add(baselineBackoff(f.RetryCount))
		} else {
			f.NextCheckAt = time.Time{}
		}
		s.recomputeStatus(st, now)
	})
	if category == "unauthorized" {
		s.markAuthFailure(mailboxID)
	}
	s.emit(mailboxID, "header-index-progress")
}

func (s *Service) runIncrementalPage(ctx context.Context, mb *domain.Mailbox, snapshot *indexState, idx int, interval time.Duration) bool {
	fs := snapshot.Folders[idx]
	now := s.now().UTC()
	prov, release, ok := s.providerForStep(ctx, mb)
	if !ok {
		s.recordIncrementalFailure(ctx, mb.ID, idx, fs, "unavailable", interval)
		return true
	}
	defer func() {
		_ = prov.Close()
		release()
	}()
	gen, genErr := mutationgen.Read(ctx, s.opts.Store, mb.ID)
	if genErr != nil {
		s.recordIncrementalFailure(ctx, mb.ID, idx, fs, "apply_failed", interval)
		return true
	}
	callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	res, err := prov.SyncPage(callCtx, domain.SyncPageRequest{
		Scope:     domain.SyncScopeHeaders,
		FolderID:  fs.FolderID,
		Baseline:  false,
		State:     json.RawMessage(fs.Cursor),
		PageToken: fs.PageToken,
		Limit:     100,
		Now:       now,
	})
	cancel()
	if err != nil {
		s.recordIncrementalFailure(ctx, mb.ID, idx, fs, errorCategory(err), interval)
		return true
	}
	current, err := mutationgen.StillCurrent(ctx, s.opts.Store, mb.ID, gen)
	if err != nil {
		s.recordIncrementalFailure(ctx, mb.ID, idx, fs, "apply_failed", interval)
		return true
	}
	if !current {
		// A local mutation completed while the provider page was in flight;
		// discard the stale page and retry without advancing cursor or
		// FlagVersion.
		s.recordIncrementalFailure(ctx, mb.ID, idx, fs, "stale_generation", staleRetryDelay)
		return true
	}
	if res.NeedRebuild {
		s.updateFolderStateRaw(ctx, mb.ID, idx, fs.Cursor, fs.PageToken, func(f *folderState, st *indexState) {
			f.BaselineDone = false
			f.Status = "pending"
			f.Cursor = ""
			f.PageToken = ""
			f.Processed = 0
			f.BaselineStartedAt = time.Time{}
			f.FlagVersion = ""
			f.LastError = sanitizeReason(res.RebuildReason, "rebuild_requested")
			f.UpdatedAt = now
			s.recomputeStatus(st, now)
		})
		s.emit(mb.ID, "header-index-progress")
		return true
	}
	_, changed, err := s.applyEventsIfCurrent(ctx, mb, snapshot, gen, res.Events)
	if err != nil {
		if errors.Is(err, errStaleMutationGeneration) {
			s.recordIncrementalFailure(ctx, mb.ID, idx, fs, "stale_generation", staleRetryDelay)
			return true
		}
		s.recordIncrementalFailure(ctx, mb.ID, idx, fs, "apply_failed", interval)
		return true
	}
	nextFlagVersion := fs.FlagVersion
	flagSynced := false
	if res.Done {
		flagsChanged, version, snapErr := s.syncFolderFlags(ctx, mb, prov, fs.FolderID, fs.FlagVersion, now)
		if snapErr != nil {
			// Flag work is independent from the new-UID cursor: new mail and
			// membership updates still commit, and the next pass retries flags.
			if ctx.Err() == nil {
				log.Printf("headerindex: mailbox %s folder %s flag snapshot failed: %v", mb.ID, fs.FolderID, snapErr)
			}
		} else {
			flagSynced = true
			nextFlagVersion = version
		}
		if flagsChanged {
			changed = true
		}
		if changed {
			if countsChanged := s.refreshFolderCounts(ctx, mb, prov, now); countsChanged {
				changed = true
			}
			s.emitMessagesChanged(mb.ID)
		}
	}
	if current, cerr := mutationgen.StillCurrent(ctx, s.opts.Store, mb.ID, gen); cerr != nil || !current {
		// Do not advance cursor or FlagVersion from a page that became stale.
		s.recordIncrementalFailure(ctx, mb.ID, idx, fs, "stale_generation", staleRetryDelay)
		return true
	}
	s.updateFolderStateRaw(ctx, mb.ID, idx, fs.Cursor, fs.PageToken, func(f *folderState, st *indexState) {
		if res.Done {
			f.PageToken = ""
			if len(res.CompletedCursor) > 0 && string(res.CompletedCursor) != "null" {
				f.Cursor = string(res.CompletedCursor)
			}
			if flagSynced {
				f.FlagVersion = nextFlagVersion
			}
			f.LastSuccess = now
			f.LastError = ""
			f.RetryCount = 0
			f.NextCheckAt = now.Add(interval)
			if mb.Provider == domain.ProviderIMAP && f.ReconcileAt.IsZero() {
				f.ReconcileAt = now.Add(reconcilePeriod)
			}
		} else if res.NextPageToken != "" {
			f.PageToken = res.NextPageToken
			f.LastError = ""
		} else {
			f.PageToken = ""
			f.LastError = "invalid_page_response"
			f.NextCheckAt = now.Add(interval)
		}
		f.UpdatedAt = now
	})
	return true
}

// conditionalFlagSnapshotter mirrors the IMAP adapter's lightweight flag
// version capability without coupling the header index to a concrete provider.
type conditionalFlagSnapshotter interface {
	FolderFlagSnapshotIfChanged(ctx context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error)
}

// syncFolderFlags applies a lightweight UID/FLAGS snapshot for IMAP folders
// without fetching headers. Other providers already carry flag changes in
// their incremental streams. When the provider supports a cheap flag version,
// an unchanged version skips the full flag scan.
func (s *Service) syncFolderFlags(ctx context.Context, mb *domain.Mailbox, prov domain.Provider, folderID, version string, now time.Time) (bool, string, error) {
	gen, err := mutationgen.Read(ctx, s.opts.Store, mb.ID)
	if err != nil {
		return false, version, err
	}
	if conditional, ok := prov.(conditionalFlagSnapshotter); ok {
		callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
		snapshot, nextVersion, changed, err := conditional.FolderFlagSnapshotIfChanged(callCtx, folderID, version, false)
		cancel()
		if err != nil {
			return false, "", err
		}
		current, err := mutationgen.StillCurrent(ctx, s.opts.Store, mb.ID, gen)
		if err != nil {
			return false, version, err
		}
		if !current {
			return false, version, nil
		}
		if !changed {
			return false, nextVersion, nil
		}
		res, current, err := (flagsync.Applier{Store: s.opts.Store, Now: s.now}).ApplyIfCurrent(ctx, mb.ID, folderID, snapshot, gen)
		if err != nil {
			return false, "", err
		}
		if !current {
			return false, version, nil
		}
		return res.Changed, nextVersion, nil
	}
	snapshotter, ok := prov.(domain.FolderFlagSnapshotter)
	if !ok {
		return false, "", nil
	}
	callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	snapshot, err := snapshotter.FolderFlagSnapshot(callCtx, folderID)
	cancel()
	if err != nil {
		return false, "", err
	}
	current, err := mutationgen.StillCurrent(ctx, s.opts.Store, mb.ID, gen)
	if err != nil {
		return false, version, err
	}
	if !current {
		return false, version, nil
	}
	res, current, err := (flagsync.Applier{Store: s.opts.Store, Now: s.now}).ApplyIfCurrent(ctx, mb.ID, folderID, snapshot, gen)
	if err != nil {
		return false, "", err
	}
	if !current {
		return false, version, nil
	}
	return res.Changed, "", nil
}

// refreshFolderCounts asks providers with a dedicated count source for
// authoritative folder totals after a change. It is best effort and never
// advances or blocks the incremental cursor.
func (s *Service) refreshFolderCounts(ctx context.Context, mb *domain.Mailbox, prov domain.Provider, now time.Time) bool {
	reader, ok := prov.(domain.FolderCountReader)
	if !ok {
		return false
	}
	gen, err := mutationgen.Read(ctx, s.opts.Store, mb.ID)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("headerindex: mailbox %s folder count generation unavailable: %v", mb.ID, err)
		}
		return false
	}
	callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	folders, err := reader.FolderCounts(callCtx)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("headerindex: mailbox %s folder counts failed: %v", mb.ID, err)
		}
		return false
	}
	changed, current, err := flagsync.SyncFolderCountsIfCurrent(ctx, s.opts.Store, folders, mb.ID, gen, now)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("headerindex: mailbox %s apply folder counts failed: %v", mb.ID, err)
		}
		return false
	}
	if !current {
		return false
	}
	return changed
}

func (s *Service) markAuthFailure(mailboxID string) {
	if s.opts.AuthFailures == nil || strings.TrimSpace(mailboxID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = s.opts.AuthFailures.MarkNeedsReauth(ctx, mailboxID, s.now())
}

// emitMessagesChanged tells open pages to refresh lists and mailbox counts
// after an index transaction committed a real row, flag or membership change.
func (s *Service) emitMessagesChanged(mailboxID string) {
	if s.opts.Events == nil {
		return
	}
	s.opts.Events.Publish("mailbox-changed", map[string]any{
		"mailboxId": mailboxID,
		"reason":    "messages-changed",
	})
}

func (s *Service) recordIncrementalFailure(ctx context.Context, mailboxID string, idx int, fs folderState, category string, interval time.Duration) {
	now := s.now().UTC()
	s.updateFolderStateRaw(ctx, mailboxID, idx, fs.Cursor, fs.PageToken, func(f *folderState, st *indexState) {
		f.PageToken = ""
		f.LastError = category
		f.NextCheckAt = now.Add(interval)
		f.UpdatedAt = now
	})
	if category == "unauthorized" {
		s.markAuthFailure(mailboxID)
	}
	s.emit(mailboxID, "header-index-progress")
}

func (s *Service) runReconcile(ctx context.Context, mb *domain.Mailbox, snapshot *indexState, idx int, interval time.Duration) bool {
	fs := snapshot.Folders[idx]
	now := s.now().UTC()
	known, err := s.folderMessages(ctx, mb.ID, fs.FolderID)
	if err != nil {
		s.recordReconcileFailure(ctx, mb.ID, idx, fs, "cache_unavailable", interval)
		return true
	}
	prov, release, ok := s.providerForStep(ctx, mb)
	if !ok {
		s.recordReconcileFailure(ctx, mb.ID, idx, fs, "unavailable", interval)
		return true
	}
	defer func() {
		_ = prov.Close()
		release()
	}()
	reconciler, ok := prov.(domain.HeaderReconciler)
	if !ok {
		s.updateFolderStateRaw(ctx, mb.ID, idx, fs.Cursor, fs.PageToken, func(f *folderState, st *indexState) {
			f.ReconcileAt = now.Add(reconcilePeriod)
			f.UpdatedAt = now
		})
		return false
	}
	gen, genErr := mutationgen.Read(ctx, s.opts.Store, mb.ID)
	if genErr != nil {
		s.recordReconcileFailure(ctx, mb.ID, idx, fs, "cache_unavailable", interval)
		return true
	}
	callCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	res, err := reconciler.ReconcileHeaderIndex(callCtx, fs.FolderID, known)
	if err != nil {
		s.recordReconcileFailure(ctx, mb.ID, idx, fs, errorCategory(err), interval)
		return true
	}
	current, err := mutationgen.StillCurrent(ctx, s.opts.Store, mb.ID, gen)
	if err != nil {
		s.recordReconcileFailure(ctx, mb.ID, idx, fs, "cache_unavailable", interval)
		return true
	}
	if !current {
		s.recordReconcileFailure(ctx, mb.ID, idx, fs, "stale_generation", staleRetryDelay)
		return true
	}
	if res.NeedRebuild {
		s.updateFolderStateRaw(ctx, mb.ID, idx, fs.Cursor, fs.PageToken, func(f *folderState, st *indexState) {
			f.BaselineDone = false
			f.Status = "pending"
			f.Cursor = ""
			f.PageToken = ""
			f.Processed = 0
			f.BaselineStartedAt = time.Time{}
			f.FlagVersion = ""
			f.LastError = sanitizeReason(res.RebuildReason, "rebuild_requested")
			f.UpdatedAt = now
			s.recomputeStatus(st, now)
		})
		s.emit(mb.ID, "header-index-progress")
		return true
	}
	_, changed, err := s.applyEventsIfCurrent(ctx, mb, snapshot, gen, res.Events)
	if err != nil {
		if errors.Is(err, errStaleMutationGeneration) {
			s.recordReconcileFailure(ctx, mb.ID, idx, fs, "stale_generation", staleRetryDelay)
			return true
		}
		s.recordReconcileFailure(ctx, mb.ID, idx, fs, "apply_failed", interval)
		return true
	}
	if changed {
		s.emitMessagesChanged(mb.ID)
	}
	if current, cerr := mutationgen.StillCurrent(ctx, s.opts.Store, mb.ID, gen); cerr != nil || !current {
		s.recordReconcileFailure(ctx, mb.ID, idx, fs, "stale_generation", staleRetryDelay)
		return true
	}
	s.updateFolderStateRaw(ctx, mb.ID, idx, fs.Cursor, fs.PageToken, func(f *folderState, st *indexState) {
		f.ReconcileAt = now.Add(reconcilePeriod)
		f.LastError = ""
		f.UpdatedAt = now
	})
	return true
}

func (s *Service) recordReconcileFailure(ctx context.Context, mailboxID string, idx int, fs folderState, category string, interval time.Duration) {
	now := s.now().UTC()
	s.updateFolderStateRaw(ctx, mailboxID, idx, fs.Cursor, fs.PageToken, func(f *folderState, st *indexState) {
		f.LastError = category
		f.ReconcileAt = now.Add(interval)
		f.UpdatedAt = now
	})
	if category == "unauthorized" {
		s.markAuthFailure(mailboxID)
	}
}

func (s *Service) folderMessages(ctx context.Context, mailboxID, folderID string) ([]domain.MessageMeta, error) {
	out := make([]domain.MessageMeta, 0)
	var beforeTime time.Time
	beforeID := ""
	for pages := 0; pages < 1000; pages++ {
		rows, err := s.opts.Store.Messages().ListMessages(ctx, domain.MessageQuery{
			MailboxID:  mailboxID,
			FolderID:   folderID,
			BeforeTime: beforeTime,
			BeforeID:   beforeID,
			Limit:      500,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
		if len(rows) < 500 {
			break
		}
		last := rows[len(rows)-1]
		beforeTime = last.ReceivedAt
		beforeID = last.ID
	}
	return out, nil
}

// applyEvents upserts headers and removes stale memberships without ever
// touching arrival records, notifications or body jobs. The changed result is
// true only when a local row, membership or deletion actually changed.
func (s *Service) applyEvents(ctx context.Context, mb *domain.Mailbox, st *indexState, evs []domain.SyncEvent) (int, bool, error) {
	return s.applyEventsGuarded(ctx, mb, st, evs, 0, false)
}

// applyEventsIfCurrent applies one provider page of header events only when
// the mailbox mutation generation captured before the provider request is
// still current inside the apply transaction.
func (s *Service) applyEventsIfCurrent(ctx context.Context, mb *domain.Mailbox, st *indexState, expectedGen int64, evs []domain.SyncEvent) (int, bool, error) {
	return s.applyEventsGuarded(ctx, mb, st, evs, expectedGen, true)
}

func (s *Service) applyEventsGuarded(ctx context.Context, mb *domain.Mailbox, st *indexState, evs []domain.SyncEvent, expectedGen int64, guard bool) (int, bool, error) {
	if len(evs) == 0 {
		return 0, false, nil
	}
	var excluded map[string]bool
	if st.MailboxWide {
		excluded = s.excludedFolderIDs(ctx, mb.ID)
	}
	now := s.now().UTC()
	processed := 0
	changed := false
	err := s.opts.Store.InTx(ctx, func(tx domain.Store) error {
		if guard {
			ok, err := mutationgen.StillCurrent(ctx, tx, mb.ID, expectedGen)
			if err != nil {
				return err
			}
			if !ok {
				return errStaleMutationGeneration
			}
		}
		for i := range evs {
			ev := evs[i]
			switch ev.Kind {
			case domain.SyncEventBaseline, domain.SyncEventArrival, domain.SyncEventUpdate:
				if ev.Message != nil {
					processed++
					m := *ev.Message
					m.MailboxID = mb.ID
					if m.ID == "" && m.ProviderID != "" {
						m.ID = domain.MessageID(mb.ID, m.ProviderID)
					}
					if m.CachedAt.IsZero() {
						m.CachedAt = now
					}
					if ev.Kind == domain.SyncEventBaseline {
						m.CachedAt = now
					}
					if excluded != nil {
						kept := make([]string, 0, len(m.FolderIDs))
						for _, fid := range m.FolderIDs {
							if !excluded[fid] {
								kept = append(kept, fid)
							}
						}
						if len(kept) == 0 {
							if ev.Kind == domain.SyncEventUpdate && strings.TrimSpace(m.ProviderID) != "" {
								existing, gerr := tx.Messages().GetMessageByProviderID(ctx, mb.ID, m.ProviderID)
								if gerr == nil {
									if derr := tx.Messages().DeleteMessage(ctx, existing.ID); derr != nil {
										return derr
									}
									changed = true
								} else if !errors.Is(gerr, domain.ErrNotFound) {
									return gerr
								}
							}
							continue
						}
						m.FolderIDs = kept
					}
					if err := tx.Messages().UpsertMessage(ctx, &m); err != nil {
						return err
					}
					changed = true
					continue
				}
				if ev.ProviderID == "" || len(ev.FolderIDs) == 0 {
					continue
				}
				existing, err := tx.Messages().GetMessageByProviderID(ctx, mb.ID, ev.ProviderID)
				if err != nil {
					if errors.Is(err, domain.ErrNotFound) {
						continue
					}
					return err
				}
				merged := existing.FolderIDs
				for _, fid := range ev.FolderIDs {
					merged = appendUnique(merged, fid)
				}
				if len(merged) == len(existing.FolderIDs) {
					continue
				}
				if err := tx.Messages().SetFolderMembership(ctx, existing.ID, merged); err != nil {
					return err
				}
				changed = true
			case domain.SyncEventRemove:
				providerID := strings.TrimSpace(ev.ProviderID)
				if providerID == "" && ev.Message != nil {
					providerID = ev.Message.ProviderID
				}
				if providerID == "" {
					continue
				}
				existing, err := tx.Messages().GetMessageByProviderID(ctx, mb.ID, providerID)
				if err != nil {
					if errors.Is(err, domain.ErrNotFound) {
						continue
					}
					return err
				}
				if len(ev.FolderIDs) == 0 {
					if err := tx.Messages().DeleteMessage(ctx, existing.ID); err != nil {
						return err
					}
					changed = true
					continue
				}
				drop := make(map[string]bool, len(ev.FolderIDs))
				for _, fid := range ev.FolderIDs {
					drop[fid] = true
				}
				remaining := make([]string, 0, len(existing.FolderIDs))
				for _, fid := range existing.FolderIDs {
					if !drop[fid] {
						remaining = append(remaining, fid)
					}
				}
				if len(remaining) == 0 {
					if err := tx.Messages().DeleteMessage(ctx, existing.ID); err != nil {
						return err
					}
					changed = true
					continue
				}
				if len(remaining) == len(existing.FolderIDs) {
					continue
				}
				if err := tx.Messages().SetFolderMembership(ctx, existing.ID, remaining); err != nil {
					return err
				}
				changed = true
			}
		}
		return nil
	})
	return processed, changed, err
}

// pruneStaleBaseline removes messages that were not returned by a completed
// baseline. For Gmail's mailbox-wide stream the whole row is stale; for a
// folder-scoped stream only that folder membership is dropped so a message
// still present in another folder survives.
func (s *Service) pruneStaleBaseline(ctx context.Context, mb *domain.Mailbox, st *indexState, folder folderState, expectedGen int64) (bool, error) {
	if folder.BaselineStartedAt.IsZero() {
		return false, nil
	}
	changed := false
	err := s.opts.Store.InTx(ctx, func(tx domain.Store) error {
		ok, err := mutationgen.StillCurrent(ctx, tx, mb.ID, expectedGen)
		if err != nil {
			return err
		}
		if !ok {
			return errStaleMutationGeneration
		}
		var beforeTime time.Time
		beforeID := ""
		for pages := 0; pages < 10000; pages++ {
			q := domain.MessageQuery{
				MailboxID:  mb.ID,
				BeforeTime: beforeTime,
				BeforeID:   beforeID,
				Limit:      500,
			}
			if !st.MailboxWide {
				q.FolderID = folder.FolderID
			}
			rows, err := tx.Messages().ListMessages(ctx, q)
			if err != nil {
				return err
			}
			for i := range rows {
				m := rows[i]
				if !m.CachedAt.Before(folder.BaselineStartedAt) {
					continue
				}
				if st.MailboxWide {
					if err := tx.Messages().DeleteMessage(ctx, m.ID); err != nil {
						return err
					}
					changed = true
					continue
				}
				remaining := make([]string, 0, len(m.FolderIDs))
				for _, fid := range m.FolderIDs {
					if fid != folder.FolderID {
						remaining = append(remaining, fid)
					}
				}
				if len(remaining) == 0 {
					if err := tx.Messages().DeleteMessage(ctx, m.ID); err != nil {
						return err
					}
					changed = true
					continue
				}
				if len(remaining) != len(m.FolderIDs) {
					if err := tx.Messages().SetFolderMembership(ctx, m.ID, remaining); err != nil {
						return err
					}
					changed = true
				}
			}
			if len(rows) < 500 {
				break
			}
			last := rows[len(rows)-1]
			beforeTime = last.ReceivedAt
			beforeID = last.ID
		}
		return nil
	})
	return changed, err
}

func (s *Service) excludedFolderIDs(ctx context.Context, mailboxID string) map[string]bool {
	folders, err := s.opts.Store.Folders().ListFolders(ctx, mailboxID)
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for i := range folders {
		if folders[i].Role == domain.FolderJunk || folders[i].Role == domain.FolderTrash {
			out[folders[i].ProviderID] = true
		}
	}
	return out
}

func appendUnique(list []string, values ...string) []string {
	seen := make(map[string]bool, len(list))
	for _, v := range list {
		seen[v] = true
	}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		list = append(list, v)
	}
	return list
}

// updateFolderState applies fn only when the folder still matches the snapshot
// cursor/page token. It prevents an in-flight provider page from overwriting a
// manual pause or reindex request.
func (s *Service) updateFolderState(ctx context.Context, mailboxID string, idx int, cursor, pageToken string, fn func(*folderState, *indexState)) {
	s.updateFolderStateRaw(ctx, mailboxID, idx, cursor, pageToken, fn)
	s.emit(mailboxID, "header-index-progress")
}

func (s *Service) updateFolderStateRaw(ctx context.Context, mailboxID string, idx int, cursor, pageToken string, fn func(*folderState, *indexState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.loadState(ctx, mailboxID)
	if err != nil || st == nil || idx < 0 || idx >= len(st.Folders) {
		return
	}
	f := &st.Folders[idx]
	if f.Cursor != cursor || f.PageToken != pageToken {
		return
	}
	fn(f, st)
	_ = s.saveState(ctx, mailboxID, st)
}

// recomputeStatus derives the mailbox-level baseline status from folder
// states and reports whether anything changed.
func (s *Service) recomputeStatus(st *indexState, now time.Time) bool {
	prev := st.Status
	prevFinished := st.FinishedAt
	pending := false
	failed := false
	firstErr := ""
	for i := range st.Folders {
		f := st.Folders[i]
		if f.BaselineDone {
			continue
		}
		if f.Status == "failed" {
			failed = true
			if firstErr == "" {
				firstErr = f.LastError
			}
		} else {
			pending = true
		}
	}
	switch {
	case pending:
		st.Status = "indexing"
		st.FinishedAt = time.Time{}
		st.LastError = ""
	case failed:
		st.Status = "failed"
		st.FinishedAt = time.Time{}
		st.LastError = firstErr
	default:
		st.Status = "complete"
		st.LastError = ""
		if st.FinishedAt.IsZero() {
			st.FinishedAt = now
		}
	}
	return prev != st.Status || !prevFinished.Equal(st.FinishedAt)
}

func sanitizeReason(reason, fallback string) string {
	reason = strings.ToLower(strings.TrimSpace(reason))
	if reason == "" {
		return fallback
	}
	var b strings.Builder
	for _, r := range reason {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	if b.Len() == 0 {
		return fallback
	}
	return b.String()
}

func errorCategory(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, domain.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, domain.ErrForbidden):
		return "forbidden"
	case errors.Is(err, domain.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, domain.ErrTooLarge):
		return "too_large"
	case errors.Is(err, domain.ErrInvalid):
		return "invalid"
	case errors.Is(err, domain.ErrUnsupported):
		return "unsupported"
	case errors.Is(err, domain.ErrNotFound):
		return "not_found"
	default:
		return "unavailable"
	}
}

// Progress returns the current dashboard snapshot for one mailbox.
func (s *Service) Progress(ctx context.Context, mailboxID string) (*domain.HeaderIndexProgress, error) {
	s.mu.Lock()
	st, err := s.loadState(ctx, mailboxID)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if st == nil {
		return &domain.HeaderIndexProgress{Status: "not_started"}, nil
	}
	p := &domain.HeaderIndexProgress{
		Status:       st.Status,
		FoldersTotal: len(st.Folders),
		LastError:    st.LastError,
	}
	if st.Paused {
		p.Status = "paused"
	}
	for i := range st.Folders {
		f := st.Folders[i]
		if f.BaselineDone {
			p.FoldersDone++
		} else if f.Status == "failed" {
			p.FailedFolders++
		}
		if f.Status == "indexing" && !f.BaselineDone {
			name := f.Name
			if name == "" {
				name = "INBOX"
			}
			p.CurrentFolder = name
		}
		if f.Total > 0 {
			p.MessagesTotal += f.Total
		}
		p.MessagesProcessed += f.Processed
	}
	if count, cerr := s.opts.Store.Messages().CountMessages(ctx, mailboxID); cerr == nil {
		p.MessagesIndexed = int(count)
	}
	if !st.StartedAt.IsZero() {
		v := st.StartedAt
		p.StartedAt = &v
	}
	if !st.UpdatedAt.IsZero() {
		v := st.UpdatedAt
		p.UpdatedAt = &v
	}
	if !st.FinishedAt.IsZero() {
		v := st.FinishedAt
		p.FinishedAt = &v
	}
	return p, nil
}

// FolderComplete reports whether a folder's full header baseline has been
// indexed. Gmail's mailbox-wide index covers every folder once complete.
func (s *Service) FolderComplete(ctx context.Context, mailboxID, providerFolderID string) bool {
	s.mu.Lock()
	st, err := s.loadState(ctx, mailboxID)
	s.mu.Unlock()
	if err != nil || st == nil || !st.Initialized {
		return false
	}
	if st.MailboxWide {
		if len(st.Folders) == 0 {
			return false
		}
		return st.Folders[0].BaselineDone
	}
	for i := range st.Folders {
		if st.Folders[i].FolderID == providerFolderID {
			return st.Folders[i].BaselineDone
		}
	}
	return false
}

// Start begins, resumes or restarts the header index for one mailbox. With
// full=true every folder is re-enumerated; otherwise only missing/failed
// baseline folders and halted incremental checks are reactivated.
func (s *Service) Start(ctx context.Context, mailboxID string, full bool) error {
	mb, err := s.opts.Store.Mailboxes().GetMailbox(ctx, mailboxID)
	if err != nil {
		return err
	}
	if mb.State != domain.MailboxActive {
		return domain.Errorf(domain.ErrConflict, "mailbox is not active")
	}
	now := s.now().UTC()
	s.mu.Lock()
	st, err := s.loadState(ctx, mailboxID)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if st == nil {
		st = &indexState{Status: "indexing", StartedAt: now, FoldersCheckedAt: now}
		if !s.initializeFolders(ctx, mb, st) {
			s.mu.Unlock()
			return domain.Errorf(domain.ErrUnavailable, "provider is unavailable")
		}
		st.Initialized = true
	} else if !st.Initialized || full {
		st.Paused = false
		st.Status = "indexing"
		st.StartedAt = now
		st.FinishedAt = time.Time{}
		st.NextAttemptAt = time.Time{}
		st.LastError = ""
		st.FoldersCheckedAt = now
		if !s.initializeFolders(ctx, mb, st) {
			s.mu.Unlock()
			return domain.Errorf(domain.ErrUnavailable, "provider is unavailable")
		}
		st.Initialized = true
	} else {
		st.Paused = false
		if !st.MailboxWide {
			s.reconcileFolderList(ctx, mb, st)
		}
		for i := range st.Folders {
			f := &st.Folders[i]
			if !f.BaselineDone && f.Status == "failed" {
				f.Status = "pending"
				f.LastError = ""
				f.NextCheckAt = time.Time{}
				f.RetryCount = 0
				f.UpdatedAt = now
			}
			if f.BaselineDone && f.LastError != "" {
				f.LastError = ""
				f.NextCheckAt = now
				f.ReconcileAt = now
			}
		}
		if len(st.Folders) == 0 {
			st.Status = "complete"
		} else if st.Status == "failed" {
			st.Status = "indexing"
			st.LastError = ""
		}
	}
	s.recomputeStatus(st, now)
	err = s.saveState(ctx, mailboxID, st)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.emit(mailboxID, "header-index-started")
	s.wakeUp()
	return nil
}

// Pause stops background header indexing for one mailbox without discarding
// its cursors.
func (s *Service) Pause(ctx context.Context, mailboxID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.loadState(ctx, mailboxID)
	if err != nil {
		return err
	}
	if st == nil {
		return domain.Errorf(domain.ErrNotFound, "header index not found")
	}
	st.Paused = true
	return s.saveState(ctx, mailboxID, st)
}

// Resume continues a paused header index.
func (s *Service) Resume(ctx context.Context, mailboxID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.loadState(ctx, mailboxID)
	if err != nil {
		return err
	}
	if st == nil {
		return domain.Errorf(domain.ErrNotFound, "header index not found")
	}
	st.Paused = false
	if err := s.saveState(ctx, mailboxID, st); err != nil {
		return err
	}
	s.wakeUp()
	return nil
}

// OnMailboxRemoved deletes persisted header-index state for a removed mailbox.
func (s *Service) OnMailboxRemoved(ctx context.Context, mailboxID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearInboxHint(mailboxID)
	_ = s.opts.Store.Meta().Delete(ctx, s.metaKey(mailboxID))
}

// OnCacheCleared drops the persisted index state after cached messages and
// folders are removed so the worker rebuilds from a fresh baseline.
func (s *Service) OnCacheCleared(ctx context.Context, mailboxID string) {
	s.mu.Lock()
	_ = s.opts.Store.Meta().Delete(ctx, s.metaKey(mailboxID))
	s.mu.Unlock()
	s.clearInboxHint(mailboxID)
	s.wakeUp()
}
