package sync

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"mail/internal/domain"
	"mail/internal/flagsync"
	"mail/internal/mutationgen"
	"mail/internal/notifications"
	"mail/internal/settings"
)

var _ Store = (domain.Store)(nil)

const (
	inboxScope       = "inbox"
	maxSyncPages     = 1000
	maxBackfillPages = 50
	backfillPageSize = 100
	staleRetryDelay  = time.Second
)

type categoryError struct {
	category   string
	retryAfter time.Duration
	hasRetry   bool
}

func (e *categoryError) Error() string { return e.category }

func (e *categoryError) RetryAfter() time.Duration { return e.retryAfter }

// execMailboxRun executes one scheduled or manual Inbox run for a mailbox. It
// holds the caller's single-flight slot and acquires the shared throttle lease
// for the mailbox's upstream host around all provider calls.
func (s *Scheduler) execMailboxRun(ctx context.Context, mb *domain.Mailbox) (runErr error) {
	s.startProgress(mb.ID)
	now := s.clock()
	interval, err := s.interval(ctx, mb.ID)
	if err != nil {
		return err
	}
	if err := metaSet(ctx, s.store.Meta(), runningKey(mb.ID), strconv.FormatInt(now.UnixMilli(), 10)); err != nil {
		return err
	}
	// Keep the marker when shutdown cancels the run so the next startup
	// resumes this mailbox immediately. Terminal outcomes (success or a
	// persisted provider failure) clear it.
	defer func() {
		if ctx.Err() != nil {
			return
		}
		var se *SyncError
		if runErr == nil || errors.As(runErr, &se) {
			_ = metaDelete(context.Background(), s.store.Meta(), runningKey(mb.ID))
		}
	}()
	host := domain.UpstreamHost(mb)
	if err := s.throttle.Acquire(ctx, host); err != nil {
		return err
	}
	defer s.throttle.Release(host)

	callCtx, cancelFactory := s.withRequestTimeout(ctx)
	provider, err := s.opts.Providers.ForMailbox(callCtx, mb)
	cancelFactory()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cat, hint, has := classifyProviderError(err)
		return s.recordFailure(ctx, mb.ID, "", now, interval, cat, hint, has)
	}
	defer provider.Close()

	inbox, err := s.ensureInboxFolder(ctx, mb, provider, now)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cat, hint, has := classifyProviderError(err)
		return s.recordFailure(ctx, mb.ID, "", now, interval, cat, hint, has)
	}

	states, err := s.store.SyncStates().ListSyncStates(ctx, mb.ID)
	if err != nil {
		return err
	}
	state := findInboxState(states)
	if state != nil && state.FolderID != "" && state.FolderID != inbox.ProviderID {
		return s.runRebuild(ctx, mb, provider, inbox, interval, now, "inbox_changed", 0)
	}
	baselinePhase := ProgressBaseline
	if s.isRebuildRun(mb.ID) {
		baselinePhase = ProgressRebuild
	}
	if state == nil || state.Cursor == "" {
		s.beginProgress(mb.ID, baselinePhase, inboxTotal(inbox))
		return s.runBaseline(ctx, mb, provider, inbox, interval, now, state)
	}
	if !state.BaselineDone {
		// A boundary was persisted before an interrupted baseline listing.
		// Resume silently from that captured boundary without recapturing it.
		s.beginProgress(mb.ID, baselinePhase, inboxTotal(inbox))
		return s.runBaselinePages(ctx, mb, provider, inbox, interval, now, state, 0)
	}
	s.beginProgress(mb.ID, ProgressIncremental, 0)
	return s.runIncremental(ctx, mb, provider, inbox, interval, now, state)
}

// inboxTotal returns the provider-reported inbox size when it is known,
// otherwise zero so the API omits the progress denominator.
func inboxTotal(inbox *domain.Folder) int {
	if inbox == nil || !inbox.CountsKnown || inbox.TotalCount <= 0 {
		return 0
	}
	return inbox.TotalCount
}

func findInboxState(states []domain.SyncState) *domain.SyncState {
	for i := range states {
		if states[i].Scope == inboxScope {
			st := states[i]
			return &st
		}
	}
	return nil
}

// arrivalSettingsProvider is implemented by *notifications.Engine so the
// scheduler can resolve effective settings before entering a page transaction.
type arrivalSettingsProvider interface {
	ResolveArrivalSettings(ctx context.Context, mailboxID string) (notifications.ArrivalSettings, error)
}

func (s *Scheduler) arrivalSettingsSnapshot(ctx context.Context, mailboxID string) (*notifications.ArrivalSettings, error) {
	resolver, ok := s.opts.Notifications.(arrivalSettingsProvider)
	if !ok {
		return nil, nil
	}
	snap, err := resolver.ResolveArrivalSettings(ctx, mailboxID)
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// mutationGen reads the mailbox mutation generation used to reject provider
// snapshots that were requested before a confirmed local mutation completed.
func (s *Scheduler) mutationGen(ctx context.Context, mailboxID string) (int64, error) {
	ds, ok := s.store.(domain.Store)
	if !ok {
		return 0, nil
	}
	return mutationgen.Read(ctx, ds, mailboxID)
}

func (s *Scheduler) mutationStillCurrent(ctx context.Context, mailboxID string, expected int64) (bool, error) {
	ds, ok := s.store.(domain.Store)
	if !ok {
		return true, nil
	}
	return mutationgen.StillCurrent(ctx, ds, mailboxID, expected)
}

func (s *Scheduler) failStaleSnapshot(ctx context.Context, mailboxID, folderID string, now time.Time, interval time.Duration) error {
	return s.recordFailure(ctx, mailboxID, folderID, now, interval, "stale_generation", staleRetryDelay, true)
}

func (s *Scheduler) requestTimeout(ctx context.Context) time.Duration {
	secs, err := s.globalInt(ctx, settings.KeyRequestTimeout, 20, 1, 120)
	if err != nil {
		secs = 20
	}
	return time.Duration(secs) * time.Second
}

func (s *Scheduler) withRequestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.requestTimeout(ctx))
}

// ensureInboxFolder returns the cached Inbox folder, refreshing folders from
// the provider when the cache is empty, lacks an Inbox role, or its refresh
// marker is older than the reconciliation interval.
func (s *Scheduler) ensureInboxFolder(ctx context.Context, mb *domain.Mailbox, provider domain.Provider, now time.Time) (*domain.Folder, error) {
	folders, err := s.store.Folders().ListFolders(ctx, mb.ID)
	if err != nil {
		return nil, err
	}
	inbox := findInboxFolder(folders)
	needRefresh := inbox == nil || len(folders) == 0
	if !needRefresh {
		reconcileMin, ierr := s.globalInt(ctx, settings.KeyReconcileEvery, 60, 5, 1440)
		if ierr != nil {
			return nil, ierr
		}
		refreshMS := int64(0)
		if raw, ok, merr := metaGet(ctx, s.store.Meta(), foldersKey(mb.ID)); merr != nil {
			return nil, merr
		} else if ok {
			if v, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
				refreshMS = v
			}
		}
		needRefresh = refreshMS == 0 || now.UnixMilli()-refreshMS >= int64(reconcileMin)*60*1000
	}
	if needRefresh {
		callCtx, cancel := s.withRequestTimeout(ctx)
		listed, lerr := provider.ListFolders(callCtx)
		cancel()
		if lerr != nil {
			if inbox != nil {
				// Keep serving the cached Inbox when a periodic folder refresh fails.
				return inbox, nil
			}
			return nil, lerr
		}
		cleaned := make([]domain.Folder, 0, len(listed))
		for _, f := range listed {
			if strings.TrimSpace(f.ProviderID) == "" {
				continue
			}
			if f.ID == "" {
				f.ID = domain.NewID("fld")
			}
			f.MailboxID = mb.ID
			cleaned = append(cleaned, f)
		}
		err := s.store.InTx(ctx, func(st domain.Store) error {
			if err := st.Folders().ReplaceFolders(ctx, mb.ID, cleaned); err != nil {
				return err
			}
			return st.Meta().Set(ctx, foldersKey(mb.ID), strconv.FormatInt(now.UnixMilli(), 10))
		})
		if err != nil {
			return nil, err
		}
		folders = cleaned
		inbox = findInboxFolder(folders)
	}
	if inbox == nil {
		return nil, &categoryError{category: "inbox_missing"}
	}
	return inbox, nil
}

func findInboxFolder(folders []domain.Folder) *domain.Folder {
	for i := range folders {
		if folders[i].Role == domain.FolderInbox {
			f := folders[i]
			return &f
		}
	}
	for i := range folders {
		if strings.EqualFold(folders[i].ProviderID, "INBOX") {
			f := folders[i]
			return &f
		}
	}
	return nil
}

func classifyProviderError(err error) (category string, hint time.Duration, hasHint bool) {
	if err == nil {
		return "", 0, false
	}
	var ce *categoryError
	if errors.As(err, &ce) {
		return ce.category, ce.retryAfter, ce.hasRetry
	}
	var ra interface{ RetryAfter() time.Duration }
	if errors.As(err, &ra) {
		if d := ra.RetryAfter(); d > 0 {
			return categoryFor(err), d, true
		}
	}
	var ras interface{ RetryAfterSeconds() int }
	if errors.As(err, &ras) {
		if n := ras.RetryAfterSeconds(); n > 0 {
			return categoryFor(err), time.Duration(n) * time.Second, true
		}
	}
	return categoryFor(err), 0, false
}

func categoryFor(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, domain.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, domain.ErrUnavailable):
		return "unavailable"
	case errors.Is(err, domain.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, domain.ErrForbidden):
		return "forbidden"
	case errors.Is(err, domain.ErrTooLarge):
		return "too_large"
	case errors.Is(err, domain.ErrUnsupported):
		return "unsupported"
	case errors.Is(err, domain.ErrInvalid):
		return "invalid_response"
	default:
		return "provider_error"
	}
}

// failureDelay computes bounded exponential backoff from the effective
// interval, honoring a provider retry hint when present and applying injected
// jitter. It is bounded to one hour (or the interval when larger).
func (s *Scheduler) failureDelay(interval time.Duration, failureCount int, hint time.Duration, hasHint bool) time.Duration {
	capDelay := time.Hour
	if interval > capDelay {
		capDelay = interval
	}
	var delay time.Duration
	if hasHint && hint > 0 {
		delay = hint
		if delay > capDelay {
			delay = capDelay
		}
	} else {
		base := interval
		if base <= 0 {
			base = 5 * time.Minute
		}
		shift := failureCount - 1
		if shift < 0 {
			shift = 0
		}
		if shift > 8 {
			shift = 8
		}
		delay = base * time.Duration(1<<uint(shift))
		if delay <= 0 || delay > capDelay {
			delay = capDelay
		}
	}
	delay = s.jitter(delay)
	if delay > capDelay {
		delay = capDelay
	}
	if delay < time.Second {
		delay = time.Second
	}
	return delay
}

// recordFailure persists a sanitized failure category, increments the failure
// count, leaves the cursor/baseline untouched and schedules the next attempt
// with bounded backoff. It returns a sanitized SyncError.
func (s *Scheduler) recordFailure(ctx context.Context, mailboxID, folderID string, now time.Time, interval time.Duration, category string, hint time.Duration, hasHint bool) error {
	if category == "" {
		category = "provider_error"
	}
	bg := context.WithoutCancel(ctx)
	err := s.store.InTx(bg, func(st domain.Store) error {
		states, err := st.SyncStates().ListSyncStates(bg, mailboxID)
		if err != nil {
			return err
		}
		state := findInboxState(states)
		if state == nil {
			state = &domain.SyncState{MailboxID: mailboxID, Scope: inboxScope, FolderID: folderID}
			if note, ok, merr := metaGet(bg, st.Meta(), gapKey(mailboxID)); merr != nil {
				return merr
			} else if ok {
				state.PossibleGap = true
				state.GapNote = sanitizedReason(note, "possible_gap")
				if derr := metaDelete(bg, st.Meta(), gapKey(mailboxID)); derr != nil {
					return derr
				}
			}
		}
		if state.FolderID == "" && folderID != "" {
			state.FolderID = folderID
		}
		state.FailureCount++
		state.LastAttemptAt = now
		state.LastError = category
		state.NextRunAt = now.Add(s.failureDelay(interval, state.FailureCount, hint, hasHint))
		state.UpdatedAt = now
		return st.SyncStates().PutSyncState(bg, state)
	})
	if err != nil {
		return err
	}
	if category == "unauthorized" && s.opts.AuthFailures != nil {
		_, _ = s.opts.AuthFailures.MarkNeedsReauth(bg, mailboxID, now)
	}
	return newSyncError(category)
}

// runBaseline captures and persists the provider boundary before listing any
// baseline page, then lists recent Inbox metadata silently. The boundary stays
// the persisted cursor so a later incremental run replays changes after it.
func (s *Scheduler) runBaseline(ctx context.Context, mb *domain.Mailbox, provider domain.Provider, inbox *domain.Folder, interval time.Duration, now time.Time, prev *domain.SyncState) error {
	callCtx, cancel := s.withRequestTimeout(ctx)
	boundary, err := provider.CaptureBoundary(callCtx, inbox.ProviderID)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cat, hint, has := classifyProviderError(err)
		return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, cat, hint, has)
	}
	if len(boundary) == 0 || string(boundary) == "null" {
		return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "empty_boundary", 0, false)
	}
	var persisted *domain.SyncState
	err = s.store.InTx(ctx, func(st domain.Store) error {
		states, err := st.SyncStates().ListSyncStates(ctx, mb.ID)
		if err != nil {
			return err
		}
		cur := findInboxState(states)
		newState := cur == nil
		if cur == nil {
			if prev != nil {
				cp := *prev
				cur = &cp
			} else {
				cur = &domain.SyncState{MailboxID: mb.ID, Scope: inboxScope, FolderID: inbox.ProviderID}
			}
		}
		cur.MailboxID = mb.ID
		cur.Scope = inboxScope
		if newState && prev == nil {
			cur.FolderID = inbox.ProviderID
		}
		cur.Cursor = string(boundary)
		cur.BaselineDone = false
		cur.LastAttemptAt = now
		cur.UpdatedAt = now
		if cur.NextRunAt.IsZero() {
			cur.NextRunAt = now
		}
		if note, ok, merr := metaGet(ctx, st.Meta(), gapKey(mb.ID)); merr != nil {
			return merr
		} else if ok {
			cur.PossibleGap = true
			cur.GapNote = sanitizedReason(note, "possible_gap")
			if derr := metaDelete(ctx, st.Meta(), gapKey(mb.ID)); derr != nil {
				return derr
			}
		}
		persisted = cur
		return st.SyncStates().PutSyncState(ctx, cur)
	})
	if err != nil {
		return err
	}
	return s.runBaselinePages(ctx, mb, provider, inbox, interval, now, persisted, 0)
}

// runBaselinePages lists baseline pages silently, applying cache changes and
// ledger "baseline" entries without notification jobs. CompletedCursor is
// ignored for baseline so the captured boundary remains the stream cursor.
func (s *Scheduler) runBaselinePages(ctx context.Context, mb *domain.Mailbox, provider domain.Provider, inbox *domain.Folder, interval time.Duration, now time.Time, state *domain.SyncState, rebuildDepth int) error {
	pageToken := ""
	visited := map[string]bool{}
	for pages := 0; ; pages++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if pages >= maxSyncPages {
			return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "page_limit", 0, false)
		}
		req := domain.SyncPageRequest{
			Scope:     inboxScope,
			FolderID:  inbox.ProviderID,
			Baseline:  true,
			State:     json.RawMessage(state.Cursor),
			PageToken: pageToken,
			Limit:     100,
			Now:       now,
		}
		gen, err := s.mutationGen(ctx, mb.ID)
		if err != nil {
			return err
		}
		callCtx, cancel := s.withRequestTimeout(ctx)
		res, err := provider.SyncPage(callCtx, req)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			cat, hint, has := classifyProviderError(err)
			return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, cat, hint, has)
		}
		current, err := s.mutationStillCurrent(ctx, mb.ID, gen)
		if err != nil {
			return err
		}
		if !current {
			return s.failStaleSnapshot(ctx, mb.ID, inbox.ProviderID, now, interval)
		}
		if res.NeedRebuild {
			if rebuildDepth >= 1 {
				return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "rebuild_loop", 0, false)
			}
			note := sanitizedReason(res.RebuildReason, "rebuild_requested")
			return s.runRebuild(ctx, mb, provider, inbox, interval, now, note, rebuildDepth)
		}
		if res.PossibleGap {
			state.PossibleGap = true
			state.GapNote = sanitizedReason(res.RebuildReason, "possible_gap")
		}
		if len(res.Events) > 0 {
			events := res.Events
			stale := false
			err := s.store.InTx(ctx, func(st domain.Store) error {
				ok, cerr := mutationgen.StillCurrent(ctx, st, mb.ID, gen)
				if cerr != nil {
					return cerr
				}
				if !ok {
					stale = true
					return nil
				}
				for i := range events {
					if err := s.applyBaselineEvent(ctx, st, mb, inbox, now, &events[i]); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if errors.Is(err, domain.ErrInvalid) {
					return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "invalid_event", 0, false)
				}
				return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "apply_failed", 0, false)
			}
			if stale {
				return s.failStaleSnapshot(ctx, mb.ID, inbox.ProviderID, now, interval)
			}
		}
		s.advanceProgress(mb.ID, len(res.Events), 1)
		if res.Done {
			break
		}
		next := res.NextPageToken
		if next == "" {
			return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "invalid_page_response", 0, false)
		}
		if visited[next] {
			return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "page_loop", 0, false)
		}
		visited[next] = true
		pageToken = next
	}

	successInterval := interval
	if curInterval, ierr := s.interval(ctx, mb.ID); ierr == nil {
		successInterval = curInterval
	}
	return s.store.InTx(ctx, func(st domain.Store) error {
		states, err := st.SyncStates().ListSyncStates(ctx, mb.ID)
		if err != nil {
			return err
		}
		cur := findInboxState(states)
		if cur == nil {
			cur = &domain.SyncState{MailboxID: mb.ID, Scope: inboxScope, FolderID: inbox.ProviderID, Cursor: state.Cursor}
		} else if cur.FolderID != "" {
			cur.FolderID = inbox.ProviderID
		}
		cur.Scope = inboxScope
		cur.Cursor = state.Cursor
		cur.BaselineDone = true
		cur.LastSuccessAt = now
		cur.LastAttemptAt = now
		cur.LastError = ""
		cur.FailureCount = 0
		cur.NextRunAt = now.Add(successInterval)
		cur.UpdatedAt = now
		if state.PossibleGap && !cur.PossibleGap {
			cur.PossibleGap = true
			cur.GapNote = state.GapNote
		}
		if err := metaDelete(ctx, st.Meta(), domain.SyncInitDueMetaKey(mb.ID)); err != nil {
			return err
		}
		return st.SyncStates().PutSyncState(ctx, cur)
	})
}

// runRebuild clears retained metadata and checkpoints, flags a possible gap,
// captures a fresh boundary and rebuilds silently. The arrival ledger is kept
// so replaying old messages never produces alerts.
func (s *Scheduler) runRebuild(ctx context.Context, mb *domain.Mailbox, provider domain.Provider, inbox *domain.Folder, interval time.Duration, now time.Time, note string, depth int) error {
	s.beginProgress(mb.ID, ProgressRebuild, inboxTotal(inbox))
	note = sanitizedReason(note, "rebuild_requested")
	err := s.store.InTx(ctx, func(st domain.Store) error {
		if err := st.Messages().DeleteMessagesByMailbox(ctx, mb.ID); err != nil {
			return err
		}
		if err := st.SyncStates().DeleteSyncStates(ctx, mb.ID); err != nil {
			return err
		}
		// A rebuild clears cached messages and cursor state, so the stored
		// flag revision must not let the next incremental pass skip flags.
		if err := metaDelete(ctx, st.Meta(), inboxFlagVersionKey(mb.ID)); err != nil {
			return err
		}
		return st.Meta().Set(ctx, gapKey(mb.ID), note)
	})
	if err != nil {
		return err
	}
	callCtx, cancel := s.withRequestTimeout(ctx)
	boundary, err := provider.CaptureBoundary(callCtx, inbox.ProviderID)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cat, hint, has := classifyProviderError(err)
		return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, cat, hint, has)
	}
	if len(boundary) == 0 || string(boundary) == "null" {
		return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "empty_boundary", 0, false)
	}
	var fresh *domain.SyncState
	err = s.store.InTx(ctx, func(st domain.Store) error {
		if stored, ok, merr := metaGet(ctx, st.Meta(), gapKey(mb.ID)); merr != nil {
			return merr
		} else if ok {
			note = sanitizedReason(stored, note)
		}
		if derr := metaDelete(ctx, st.Meta(), gapKey(mb.ID)); derr != nil {
			return derr
		}
		fresh = &domain.SyncState{
			MailboxID:     mb.ID,
			Scope:         inboxScope,
			FolderID:      inbox.ProviderID,
			Cursor:        string(boundary),
			BaselineDone:  false,
			LastAttemptAt: now,
			NextRunAt:     now,
			PossibleGap:   true,
			GapNote:       note,
			UpdatedAt:     now,
		}
		return st.SyncStates().PutSyncState(ctx, fresh)
	})
	if err != nil {
		return err
	}
	return s.runBaselinePages(ctx, mb, provider, inbox, interval, now, fresh, depth+1)
}

// runIncremental replays changes after the persisted boundary until Done. Each
// page's cache updates, arrival ledger rows and notification jobs commit in one
// short transaction; the new cursor is committed only when the stream is done.
func (s *Scheduler) runIncremental(ctx context.Context, mb *domain.Mailbox, provider domain.Provider, inbox *domain.Folder, interval time.Duration, now time.Time, state *domain.SyncState) error {
	overlapMin, err := s.globalInt(ctx, settings.KeyScanOverlap, 5, 0, 60)
	if err != nil {
		return err
	}
	overlap := time.Duration(overlapMin) * time.Minute
	reconcileMin, err := s.globalInt(ctx, settings.KeyReconcileEvery, 60, 5, 1440)
	if err != nil {
		return err
	}
	reconcileDue := false
	if raw, ok, merr := metaGet(ctx, s.store.Meta(), reconcileKey(mb.ID)); merr != nil {
		return merr
	} else if !ok {
		reconcileDue = true
	} else if ms, perr := strconv.ParseInt(raw, 10, 64); perr != nil || now.UnixMilli()-ms >= int64(reconcileMin)*60*1000 {
		reconcileDue = true
	}
	pageToken := ""
	visited := map[string]bool{}
	for pages := 0; ; pages++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if pages >= maxSyncPages {
			return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "page_limit", 0, false)
		}
		req := domain.SyncPageRequest{
			Scope:     inboxScope,
			FolderID:  inbox.ProviderID,
			Baseline:  false,
			Reconcile: reconcileDue,
			State:     json.RawMessage(state.Cursor),
			PageToken: pageToken,
			Limit:     100,
			Now:       now,
			Overlap:   overlap,
		}
		gen, err := s.mutationGen(ctx, mb.ID)
		if err != nil {
			return err
		}
		callCtx, cancel := s.withRequestTimeout(ctx)
		res, err := provider.SyncPage(callCtx, req)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			cat, hint, has := classifyProviderError(err)
			return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, cat, hint, has)
		}
		// A confirmed local mutation may have landed while the provider page
		// was in flight. Replaying this stale page would overwrite the newer
		// local state, so keep the old cursor and retry after a short delay.
		// The arrival ledger dedupes notifications when a message is fetched
		// again from the same cursor.
		current, err := s.mutationStillCurrent(ctx, mb.ID, gen)
		if err != nil {
			return err
		}
		if !current {
			return s.failStaleSnapshot(ctx, mb.ID, inbox.ProviderID, now, interval)
		}
		if res.NeedRebuild {
			note := sanitizedReason(res.RebuildReason, "rebuild_requested")
			return s.runRebuild(ctx, mb, provider, inbox, interval, now, note, 0)
		}
		if res.PossibleGap {
			state.PossibleGap = true
			state.GapNote = sanitizedReason(res.RebuildReason, "possible_gap")
		}
		if len(res.Events) > 0 {
			events := res.Events
			previousSuccess := state.LastSuccessAt
			settingsSnap, serr := s.arrivalSettingsSnapshot(ctx, mb.ID)
			if serr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "settings_unavailable", 0, false)
			}
			prefetchBodies := false
			if s.opts.Prefetcher != nil {
				if v, perr := s.opts.Settings.Bool(ctx, mb.ID, settings.KeyPrefetchNewBodies); perr == nil {
					prefetchBodies = v
				}
			}
			stale := false
			err := s.store.InTx(ctx, func(st domain.Store) error {
				ok, cerr := mutationgen.StillCurrent(ctx, st, mb.ID, gen)
				if cerr != nil {
					return cerr
				}
				if !ok {
					stale = true
					return nil
				}
				for i := range events {
					if err := s.applyIncrementalEvent(ctx, st, mb, inbox, now, overlap, previousSuccess, settingsSnap, prefetchBodies, &events[i]); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if errors.Is(err, domain.ErrInvalid) {
					return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "invalid_event", 0, false)
				}
				return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "apply_failed", 0, false)
			}
			if stale {
				return s.failStaleSnapshot(ctx, mb.ID, inbox.ProviderID, now, interval)
			}
			if hasIncrementalUpdate(events) {
				s.refreshFolderCounts(ctx, mb, provider, now)
			}
		}
		s.advanceProgress(mb.ID, len(res.Events), 1)
		if !res.Done {
			next := res.NextPageToken
			if next == "" {
				return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "invalid_page_response", 0, false)
			}
			if visited[next] {
				return s.recordFailure(ctx, mb.ID, inbox.ProviderID, now, interval, "page_loop", 0, false)
			}
			visited[next] = true
			pageToken = next
			continue
		}
		newCursor := state.Cursor
		if len(res.CompletedCursor) > 0 && string(res.CompletedCursor) != "null" {
			newCursor = string(res.CompletedCursor)
		}
		successInterval := interval
		if curInterval, ierr := s.interval(ctx, mb.ID); ierr == nil {
			successInterval = curInterval
		}
		stale := false
		err = s.store.InTx(ctx, func(st domain.Store) error {
			ok, cerr := mutationgen.StillCurrent(ctx, st, mb.ID, gen)
			if cerr != nil {
				return cerr
			}
			if !ok {
				stale = true
				return nil
			}
			states, err := st.SyncStates().ListSyncStates(ctx, mb.ID)
			if err != nil {
				return err
			}
			cur := findInboxState(states)
			if cur == nil {
				cur = &domain.SyncState{MailboxID: mb.ID, Scope: inboxScope, FolderID: inbox.ProviderID, Cursor: state.Cursor}
			} else if cur.FolderID != "" {
				cur.FolderID = inbox.ProviderID
			}
			cur.Scope = inboxScope
			cur.Cursor = newCursor
			cur.BaselineDone = true
			cur.LastSuccessAt = now
			cur.LastAttemptAt = now
			cur.LastError = ""
			cur.FailureCount = 0
			cur.NextRunAt = now.Add(successInterval)
			cur.UpdatedAt = now
			if state.PossibleGap && !cur.PossibleGap {
				cur.PossibleGap = true
				cur.GapNote = state.GapNote
			}
			return st.SyncStates().PutSyncState(ctx, cur)
		})
		if err != nil {
			return err
		}
		if stale {
			return s.failStaleSnapshot(ctx, mb.ID, inbox.ProviderID, now, interval)
		}
		if reconcileDue {
			if err := metaSet(ctx, s.store.Meta(), reconcileKey(mb.ID), strconv.FormatInt(now.UnixMilli(), 10)); err != nil {
				return err
			}
		}
		s.syncInboxFlags(ctx, mb, inbox, provider, reconcileDue)
		return nil
	}
}

// conditionalFlagSnapshotter is optionally implemented by providers that can
// skip a full flag scan when a folder's lightweight flag version is unchanged.
type conditionalFlagSnapshotter interface {
	FolderFlagSnapshotIfChanged(ctx context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error)
}

func inboxFlagVersionKey(mailboxID string) string { return "sync.flagversion." + mailboxID }

// syncInboxFlags applies a lightweight folder-wide flag snapshot after a
// successful incremental pass. Failures never change the incremental cursor
// or mark the mailbox run as failed; the next pass retries. Providers that
// advertise a cheap flag version skip the full scan when nothing changed, and
// periodic reconcile passes force a full scan.
func (s *Scheduler) syncInboxFlags(ctx context.Context, mb *domain.Mailbox, inbox *domain.Folder, provider domain.Provider, force bool) {
	gen, err := s.mutationGen(ctx, mb.ID)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("sync: mailbox %s flag generation unavailable: %v", mb.ID, err)
		}
		return
	}
	if conditional, ok := provider.(conditionalFlagSnapshotter); ok {
		versionKey := inboxFlagVersionKey(mb.ID)
		stored, _, err := metaGet(ctx, s.store.Meta(), versionKey)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("sync: mailbox %s flag version unavailable: %v", mb.ID, err)
			}
			return
		}
		callCtx, cancel := s.withRequestTimeout(ctx)
		snapshot, nextVersion, changed, err := conditional.FolderFlagSnapshotIfChanged(callCtx, inbox.ProviderID, stored, force)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("sync: mailbox %s flag snapshot failed: %v", mb.ID, err)
			}
			return
		}
		// Do not apply a snapshot or advance the stored flag version when a
		// confirmed local mutation completed while the request was in flight.
		current, err := s.mutationStillCurrent(ctx, mb.ID, gen)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("sync: mailbox %s flag generation check failed: %v", mb.ID, err)
			}
			return
		}
		if !current {
			return
		}
		if !changed {
			if nextVersion != "" && nextVersion != stored {
				if cur, cerr := s.mutationStillCurrent(ctx, mb.ID, gen); cerr == nil && cur {
					if err := metaSet(ctx, s.store.Meta(), versionKey, nextVersion); err != nil && ctx.Err() == nil {
						log.Printf("sync: mailbox %s flag version store failed: %v", mb.ID, err)
					}
				}
			}
			return
		}
		applier := flagsync.Applier{Store: s.store, Now: s.clock}
		res, current, err := applier.ApplyIfCurrent(ctx, mb.ID, inbox.ProviderID, snapshot, gen)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("sync: mailbox %s apply flag snapshot failed: %v", mb.ID, err)
			}
			return
		}
		if !current {
			return
		}
		if res.Changed && s.opts.Events != nil {
			s.opts.Events.Publish("mailbox-changed", map[string]any{
				"mailboxId": mb.ID,
				"reason":    "messages-changed",
			})
		}
		if cur, cerr := s.mutationStillCurrent(ctx, mb.ID, gen); cerr != nil || !cur {
			// The snapshot was applied before a later mutation; keep the old
			// version so the next pass re-reads authoritative provider state.
			return
		}
		if nextVersion != "" {
			if err := metaSet(ctx, s.store.Meta(), versionKey, nextVersion); err != nil {
				if ctx.Err() == nil {
					log.Printf("sync: mailbox %s flag version store failed: %v", mb.ID, err)
				}
			}
		} else if err := metaDelete(ctx, s.store.Meta(), versionKey); err != nil && ctx.Err() == nil {
			log.Printf("sync: mailbox %s flag version reset failed: %v", mb.ID, err)
		}
		return
	}
	snapshotter, ok := provider.(domain.FolderFlagSnapshotter)
	if !ok {
		return
	}
	callCtx, cancel := s.withRequestTimeout(ctx)
	snapshot, err := snapshotter.FolderFlagSnapshot(callCtx, inbox.ProviderID)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("sync: mailbox %s flag snapshot failed: %v", mb.ID, err)
		}
		return
	}
	current, err := s.mutationStillCurrent(ctx, mb.ID, gen)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("sync: mailbox %s flag generation check failed: %v", mb.ID, err)
		}
		return
	}
	if !current {
		return
	}
	applier := flagsync.Applier{Store: s.store, Now: s.clock}
	res, current, err := applier.ApplyIfCurrent(ctx, mb.ID, inbox.ProviderID, snapshot, gen)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("sync: mailbox %s apply flag snapshot failed: %v", mb.ID, err)
		}
		return
	}
	if !current {
		return
	}
	if res.Changed && s.opts.Events != nil {
		s.opts.Events.Publish("mailbox-changed", map[string]any{
			"mailboxId": mb.ID,
			"reason":    "messages-changed",
		})
	}
}

func hasIncrementalUpdate(events []domain.SyncEvent) bool {
	for i := range events {
		if events[i].Kind == domain.SyncEventUpdate {
			return true
		}
	}
	return false
}

// refreshFolderCounts updates provider-reported folder counts after a history
// or delta event changed an existing message. It is best effort and never
// changes the sync cursor.
func (s *Scheduler) refreshFolderCounts(ctx context.Context, mb *domain.Mailbox, provider domain.Provider, now time.Time) {
	reader, ok := provider.(domain.FolderCountReader)
	if !ok {
		return
	}
	gen, err := s.mutationGen(ctx, mb.ID)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("sync: mailbox %s folder count generation unavailable: %v", mb.ID, err)
		}
		return
	}
	callCtx, cancel := s.withRequestTimeout(ctx)
	folders, err := reader.FolderCounts(callCtx)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("sync: mailbox %s folder counts failed: %v", mb.ID, err)
		}
		return
	}
	changed, current, err := flagsync.SyncFolderCountsIfCurrent(ctx, s.store, folders, mb.ID, gen, now)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("sync: mailbox %s apply folder counts failed: %v", mb.ID, err)
		}
		return
	}
	_ = changed
	if !current && ctx.Err() == nil {
		// Stale counts are skipped; the next incremental update retries.
		log.Printf("sync: mailbox %s skipped stale folder counts", mb.ID)
	}
}

func normalizeMessage(mb *domain.Mailbox, inbox *domain.Folder, src *domain.MessageMeta, now time.Time) *domain.MessageMeta {
	if src == nil || strings.TrimSpace(src.ProviderID) == "" {
		return nil
	}
	m := *src
	m.MailboxID = mb.ID
	m.ID = domain.MessageID(mb.ID, m.ProviderID)
	m.FolderIDs = dedupeStrings(m.FolderIDs)
	if len(m.FolderIDs) == 0 && inbox != nil && inbox.ProviderID != "" {
		m.FolderIDs = []string{inbox.ProviderID}
	}
	m.CachedAt = now
	return &m
}

func dedupeStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func (s *Scheduler) applyBaselineEvent(ctx context.Context, st domain.Store, mb *domain.Mailbox, inbox *domain.Folder, now time.Time, ev *domain.SyncEvent) error {
	switch ev.Kind {
	case domain.SyncEventBaseline, domain.SyncEventArrival:
		m := normalizeMessage(mb, inbox, ev.Message, now)
		if m == nil {
			return nil
		}
		if len(ev.FolderIDs) > 0 {
			m.FolderIDs = dedupeStrings(ev.FolderIDs)
		}
		if err := st.Messages().UpsertMessage(ctx, m); err != nil {
			return err
		}
		// Baseline/listing events never alert, even for unread recent mail or
		// adapters that report them as arrival events during the snapshot.
		_, err := s.opts.Notifications.ProcessArrival(ctx, st, mb, m, notifications.ArrivalOptions{Kind: "baseline", Now: now})
		return err
	default:
		return s.applyCacheOnlyEvent(ctx, st, mb, inbox, now, ev)
	}
}

func (s *Scheduler) applyIncrementalEvent(ctx context.Context, st domain.Store, mb *domain.Mailbox, inbox *domain.Folder, now time.Time, overlap time.Duration, previousSuccess time.Time, settingsSnap *notifications.ArrivalSettings, prefetchBodies bool, ev *domain.SyncEvent) error {
	switch ev.Kind {
	case domain.SyncEventBaseline:
		return s.applyBaselineEvent(ctx, st, mb, inbox, now, ev)
	case domain.SyncEventArrival:
		m := normalizeMessage(mb, inbox, ev.Message, now)
		if m == nil {
			return nil
		}
		if len(ev.FolderIDs) > 0 {
			m.FolderIDs = dedupeStrings(ev.FolderIDs)
		}
		if err := st.Messages().UpsertMessage(ctx, m); err != nil {
			return err
		}
		rec, err := s.opts.Notifications.ProcessArrival(ctx, st, mb, m, notifications.ArrivalOptions{
			Kind:     "arrival",
			Reason:   ev.Reason,
			Now:      now,
			Since:    previousSuccess,
			Overlap:  overlap,
			Settings: settingsSnap,
		})
		if err != nil {
			return err
		}
		if rec != nil && rec.Kind == "arrival" && s.opts.Prefetcher != nil && prefetchBodies {
			if eerr := s.opts.Prefetcher.EnqueueArrival(ctx, st, mb, m); eerr != nil {
				return eerr
			}
		}
		return nil
	default:
		return s.applyCacheOnlyEvent(ctx, st, mb, inbox, now, ev)
	}
}

// applyCacheOnlyEvent applies flag/membership updates and removals without
// touching the arrival ledger or creating notifications.
func (s *Scheduler) applyCacheOnlyEvent(ctx context.Context, st domain.Store, mb *domain.Mailbox, inbox *domain.Folder, now time.Time, ev *domain.SyncEvent) error {
	switch ev.Kind {
	case domain.SyncEventUpdate:
		if ev.Message != nil {
			m := normalizeMessage(mb, inbox, ev.Message, now)
			if m == nil {
				return nil
			}
			if len(ev.FolderIDs) > 0 {
				m.FolderIDs = dedupeStrings(ev.FolderIDs)
			}
			return st.Messages().UpsertMessage(ctx, m)
		}
		if ev.ProviderID == "" || len(ev.FolderIDs) == 0 {
			return nil
		}
		existing, err := st.Messages().GetMessageByProviderID(ctx, mb.ID, ev.ProviderID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil
			}
			return err
		}
		return st.Messages().SetFolderMembership(ctx, existing.ID, dedupeStrings(ev.FolderIDs))
	case domain.SyncEventRemove:
		providerID := ev.ProviderID
		if providerID == "" && ev.Message != nil {
			providerID = ev.Message.ProviderID
		}
		if providerID == "" {
			return nil
		}
		existing, err := st.Messages().GetMessageByProviderID(ctx, mb.ID, providerID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil
			}
			return err
		}
		if len(ev.FolderIDs) == 0 {
			return st.Messages().DeleteMessage(ctx, existing.ID)
		}
		removed := make(map[string]bool, len(ev.FolderIDs))
		for _, f := range ev.FolderIDs {
			removed[f] = true
		}
		remaining := make([]string, 0, len(existing.FolderIDs))
		for _, f := range existing.FolderIDs {
			if !removed[f] {
				remaining = append(remaining, f)
			}
		}
		if len(remaining) == 0 {
			return st.Messages().DeleteMessage(ctx, existing.ID)
		}
		return st.Messages().SetFolderMembership(ctx, existing.ID, remaining)
	default:
		return nil
	}
}
