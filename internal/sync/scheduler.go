// Package sync implements background mailbox scheduling, provider checkpoint
// replay, silent baseline/rebuild handling, arrival candidate detection, cache
// retention and quota-aware concurrency. It delegates arrival decisions and job
// creation to internal/notifications inside the same short transaction.
package sync

import (
	"context"
	"errors"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/notifications"
	"mail/internal/settings"
)

// Store is the narrow persistence subset required by the scheduler. Both
// *domain.Store and a transaction-scoped domain.Store satisfy it.
type Store interface {
	InTx(ctx context.Context, fn func(domain.Store) error) error
	Meta() domain.MetaRepo
	Mailboxes() domain.MailboxRepo
	Folders() domain.FolderRepo
	Messages() domain.MessageRepo
	SyncStates() domain.SyncStateRepo
}

// Settings is the effective-settings reader subset satisfied by
// *settings.Service.
type Settings interface {
	Int(ctx context.Context, mailboxID, key string) (int, error)
	Bool(ctx context.Context, mailboxID, key string) (bool, error)
	String(ctx context.Context, mailboxID, key string) (string, error)
	Strings(ctx context.Context, mailboxID, key string) ([]string, error)
}

// Providers constructs a provider for one mailbox. It is satisfied by the mail
// adapter factory.
type Providers interface {
	ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error)
}

// ArrivalProcessor is the notification engine hook called atomically inside the
// sync transaction. *notifications.Engine satisfies it.
type ArrivalProcessor interface {
	ProcessArrival(ctx context.Context, st notifications.Store, mailbox *domain.Mailbox, msg *domain.MessageMeta, opts notifications.ArrivalOptions) (*domain.ArrivalRecord, error)
}

// ContentEnqueuer schedules durable display-body prefetch work inside the
// sync transaction. *offline.Service satisfies it.
type ContentEnqueuer interface {
	EnqueueArrival(ctx context.Context, st domain.Store, mb *domain.Mailbox, m *domain.MessageMeta) error
}

// Options configures a Scheduler.
type Options struct {
	Store         Store
	Settings      Settings
	Providers     Providers
	Notifications ArrivalProcessor
	Prefetcher    ContentEnqueuer
	Events        *events.Broker
	Clock         func() time.Time
	// Jitter adjusts a computed retry delay; nil adds up to 20% random jitter.
	Jitter func(delay time.Duration) time.Duration
	// Paused is consulted by background runs and manual triggers. Maintenance
	// pause is surfaced as a skipped result rather than a failure.
	Paused            func() bool
	PollInterval      time.Duration
	RetentionInterval time.Duration
	Stagger           time.Duration
}

// Scheduler owns background polling and exposes synchronously testable entry
// points. It enforces one run per mailbox and the shared global/per-host caps.
type Scheduler struct {
	opts              Options
	store             Store
	clock             func() time.Time
	jitter            func(time.Duration) time.Duration
	pollInterval      time.Duration
	retentionInterval time.Duration
	stagger           time.Duration
	throttle          *Throttle
	started           atomic.Bool

	runsMu sync.Mutex
	runs   map[string]*runState
	// rebuilds holds mailboxes with a manual rebuild queued or running, so
	// repeated requests coalesce instead of queueing duplicate baselines.
	rebuilds map[string]struct{}
}

type runState struct {
	done     chan struct{}
	err      error
	waiters  int
	progress *domain.SyncProgress
	rebuild  bool
}

// Progress phases reported while a mailbox run is in flight.
const (
	ProgressPreparing   = "preparing"
	ProgressBaseline    = "baseline"
	ProgressIncremental = "incremental"
	ProgressRebuild     = "rebuild"
)

// New builds a Scheduler. Store, Settings, Providers and Notifications are
// required.
func New(opts Options) (*Scheduler, error) {
	if opts.Store == nil {
		return nil, errors.New("sync: store is required")
	}
	if opts.Settings == nil {
		return nil, errors.New("sync: settings is required")
	}
	if opts.Providers == nil {
		return nil, errors.New("sync: providers are required")
	}
	if opts.Notifications == nil {
		return nil, errors.New("sync: notifications processor is required")
	}
	s := &Scheduler{
		opts:              opts,
		store:             opts.Store,
		clock:             opts.Clock,
		jitter:            opts.Jitter,
		pollInterval:      opts.PollInterval,
		retentionInterval: opts.RetentionInterval,
		stagger:           opts.Stagger,
		throttle:          NewThrottle(4, 2),
		runs:              map[string]*runState{},
		rebuilds:          map[string]struct{}{},
	}
	if s.clock == nil {
		s.clock = time.Now
	}
	if s.jitter == nil {
		s.jitter = defaultSyncJitter
	}
	if s.pollInterval <= 0 {
		s.pollInterval = time.Second
	}
	if s.retentionInterval <= 0 {
		s.retentionInterval = time.Hour
	}
	if s.stagger <= 0 {
		s.stagger = 2 * time.Second
	}
	return s, nil
}

// Throttle exposes the app-wide limiter used for provider work.
func (s *Scheduler) Throttle() *Throttle { return s.throttle }

func defaultSyncJitter(delay time.Duration) time.Duration {
	if delay <= 0 {
		return delay
	}
	extra := int64(delay / 5)
	if extra <= 0 {
		return delay
	}
	return delay + time.Duration(rand.Int64N(extra+1))
}

func (s *Scheduler) isPaused() bool {
	return s.opts.Paused != nil && s.opts.Paused()
}

// Start launches the background scheduler loop once and returns immediately.
func (s *Scheduler) Start(ctx context.Context) {
	if !s.started.CompareAndSwap(false, true) {
		return
	}
	go s.Run(ctx)
}

// Run blocks running the scheduler loop until ctx is canceled. It performs an
// immediate tick, then one per PollInterval.
func (s *Scheduler) Run(ctx context.Context) {
	s.resumeInterrupted(ctx)
	lastRetention := time.Time{}
	s.backgroundTick(ctx, &lastRetention)
	timer := time.NewTimer(s.pollInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			s.backgroundTick(ctx, &lastRetention)
			timer.Reset(s.pollInterval)
		}
	}
}

// resumeInterrupted makes work that was interrupted by a previous process stop
// due immediately. A persisted running marker identifies a sync run that never
// reached a terminal outcome; an unfinished inbox baseline likewise continues
// on startup instead of waiting for an earlier failure backoff.
func (s *Scheduler) resumeInterrupted(ctx context.Context) {
	mailboxes, err := s.store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return
	}
	now := s.clock()
	for i := range mailboxes {
		mb := &mailboxes[i]
		_, marked, err := metaGet(ctx, s.store.Meta(), runningKey(mb.ID))
		if err != nil {
			continue
		}
		st, err := s.inboxState(ctx, mb.ID)
		if err != nil {
			continue
		}
		if st == nil {
			if marked {
				_ = metaSet(ctx, s.store.Meta(), initDueKey(mb.ID), strconv.FormatInt(now.UnixMilli(), 10))
			}
			continue
		}
		if !marked && (!isActive(mb) || st.BaselineDone) {
			continue
		}
		if !st.NextRunAt.After(now) {
			continue
		}
		st.NextRunAt = now
		st.UpdatedAt = now
		_ = s.store.SyncStates().PutSyncState(ctx, st)
	}
}

func (s *Scheduler) backgroundTick(ctx context.Context, lastRetention *time.Time) {
	if ctx.Err() != nil || s.isPaused() {
		return
	}
	now := s.clock()
	_, _ = s.RunDue(ctx)
	if lastRetention.IsZero() || now.Sub(*lastRetention) >= s.retentionInterval {
		if !s.isPaused() {
			_, _ = s.RunRetention(ctx, now)
		}
		*lastRetention = now
	}
}

// RunReport summarizes one due-mailbox pass.
type RunReport struct {
	Paused    bool             `json:"paused,omitempty"`
	Due       int              `json:"due"`
	Started   int              `json:"started"`
	Coalesced int              `json:"coalesced,omitempty"`
	Succeeded int              `json:"succeeded"`
	Failed    int              `json:"failed"`
	Canceled  int              `json:"canceled,omitempty"`
	Errors    []MailboxFailure `json:"errors,omitempty"`
}

// MailboxFailure carries a sanitized failure category for one mailbox run.
type MailboxFailure struct {
	MailboxID string `json:"mailboxId"`
	Category  string `json:"category"`
}

// RunDue starts at most one run per active mailbox whose NextRunAt is due,
// bounded by the shared concurrency caps. It waits for all started runs and
// returns their aggregate outcome. Provider failures are persisted in the
// mailbox SyncState rather than returned as an error.
func (s *Scheduler) RunDue(ctx context.Context) (RunReport, error) {
	report := RunReport{}
	if s.isPaused() {
		report.Paused = true
		return report, nil
	}
	if err := ctx.Err(); err != nil {
		return report, err
	}
	if err := s.refreshLimits(ctx); err != nil {
		return report, err
	}
	now := s.clock()
	mailboxes, err := s.store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return report, err
	}
	if err := s.ensureSchedule(ctx, mailboxes, now); err != nil {
		return report, err
	}
	due := make([]domain.Mailbox, 0)
	for i := range mailboxes {
		mb := mailboxes[i]
		if !isActive(&mb) {
			continue
		}
		st, err := s.inboxState(ctx, mb.ID)
		if err != nil {
			return report, err
		}
		if st != nil {
			if st.NextRunAt.IsZero() || !st.NextRunAt.After(now) {
				due = append(due, mb)
			}
			continue
		}
		raw, ok, err := metaGet(ctx, s.store.Meta(), initDueKey(mb.ID))
		if err != nil {
			return report, err
		}
		if !ok {
			due = append(due, mb)
			continue
		}
		if ms, perr := strconv.ParseInt(raw, 10, 64); perr == nil && ms <= now.UnixMilli() {
			due = append(due, mb)
		}
	}
	report.Due = len(due)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i := range due {
		mb := due[i]
		run, leader := s.beginRun(mb.ID)
		if !leader {
			report.Coalesced++
			continue
		}
		report.Started++
		wg.Add(1)
		go func(mb domain.Mailbox, run *runState) {
			defer wg.Done()
			err := s.execMailboxRun(ctx, &mb)
			s.finishRun(mb.ID, run, err)
			mu.Lock()
			switch {
			case err == nil:
				report.Succeeded++
			case errors.Is(err, context.Canceled) || ctx.Err() != nil:
				report.Canceled++
			default:
				report.Failed++
				report.Errors = append(report.Errors, MailboxFailure{MailboxID: mb.ID, Category: errorCategory(err)})
			}
			mu.Unlock()
		}(mb, run)
	}
	wg.Wait()
	return report, nil
}

func (s *Scheduler) ensureSchedule(ctx context.Context, mailboxes []domain.Mailbox, now time.Time) error {
	activeIndex := 0
	for i := range mailboxes {
		mb := mailboxes[i]
		if !isActive(&mb) {
			continue
		}
		idx := activeIndex
		activeIndex++
		existing, err := s.inboxState(ctx, mb.ID)
		if err != nil {
			return err
		}
		if existing != nil {
			continue
		}
		key := initDueKey(mb.ID)
		if _, ok, err := metaGet(ctx, s.store.Meta(), key); err != nil {
			return err
		} else if ok {
			continue
		}
		interval, err := s.interval(ctx, mb.ID)
		if err != nil {
			return err
		}
		offset := time.Duration(idx) * s.stagger
		if half := interval / 2; offset > half {
			offset = half
		}
		next := now.Add(offset)
		if err := metaSet(ctx, s.store.Meta(), key, strconv.FormatInt(next.UnixMilli(), 10)); err != nil {
			return err
		}
	}
	return nil
}

// TriggerResult reports whether a manual Inbox check started, coalesced with an
// in-flight run, or was skipped because the mailbox is not active.
type TriggerResult struct {
	MailboxID string `json:"mailboxId"`
	Started   bool   `json:"started"`
	Coalesced bool   `json:"coalesced"`
	Skipped   bool   `json:"skipped"`
	Reason    string `json:"reason,omitempty"`
}

// prepareTrigger validates the mailbox and pause state shared by the
// synchronous and fire-and-forget Inbox triggers.
func (s *Scheduler) prepareTrigger(ctx context.Context, mailboxID string) (*domain.Mailbox, TriggerResult, error) {
	res := TriggerResult{MailboxID: mailboxID}
	if strings.TrimSpace(mailboxID) == "" {
		return nil, res, domain.NewFieldError("mailboxId", "mailboxId is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, res, err
	}
	if s.isPaused() {
		res.Skipped = true
		res.Reason = "paused"
		return nil, res, nil
	}
	if err := s.refreshLimits(ctx); err != nil {
		return nil, res, err
	}
	mb, err := s.store.Mailboxes().GetMailbox(ctx, mailboxID)
	if err != nil {
		return nil, res, err
	}
	if !isActive(mb) {
		res.Skipped = true
		res.Reason = strings.ToLower(string(mb.State))
		if res.Reason == "" {
			res.Reason = "inactive"
		}
		return mb, res, nil
	}
	return mb, res, nil
}

// TriggerInbox runs an immediate Inbox check for one active mailbox. If a run
// (scheduled or manual) is already in flight for that mailbox, the call waits
// for it and reports coalesced instead of starting an overlapping check.
func (s *Scheduler) TriggerInbox(ctx context.Context, mailboxID string) (TriggerResult, error) {
	mb, res, err := s.prepareTrigger(ctx, mailboxID)
	if err != nil || res.Skipped {
		return res, err
	}
	run, leader := s.beginRun(mailboxID)
	if !leader {
		res.Coalesced = true
		s.runsMu.Lock()
		run.waiters++
		s.runsMu.Unlock()
		defer func() {
			s.runsMu.Lock()
			run.waiters--
			s.runsMu.Unlock()
		}()
		select {
		case <-run.done:
			if run.err != nil {
				return res, run.err
			}
			return res, nil
		case <-ctx.Done():
			return res, ctx.Err()
		}
	}
	res.Started = true
	s.startProgress(mailboxID)
	err = s.execMailboxRun(ctx, mb)
	s.finishRun(mailboxID, run, err)
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return res, ctx.Err()
		}
		return res, err
	}
	return res, nil
}

// StartInbox begins an immediate Inbox check without waiting for it to finish.
// The run keeps its own background context so closing the triggering page does
// not cancel a long baseline; other pages observe it through Progress and
// Status until finishRun clears the run.
func (s *Scheduler) StartInbox(ctx context.Context, mailboxID string) (TriggerResult, error) {
	mb, res, err := s.prepareTrigger(ctx, mailboxID)
	if err != nil || res.Skipped {
		return res, err
	}
	run, leader := s.beginRun(mailboxID)
	if !leader {
		res.Coalesced = true
		return res, nil
	}
	res.Started = true
	s.startProgress(mailboxID)
	mbCopy := *mb
	go func() {
		err := s.execMailboxRun(context.Background(), &mbCopy)
		s.finishRun(mailboxID, run, err)
	}()
	return res, nil
}

// RebuildStartResult reports whether a manual cache rebuild was queued.
type RebuildStartResult struct {
	MailboxID string `json:"mailboxId"`
	Started   bool   `json:"started"`
	Coalesced bool   `json:"coalesced"`
}

// StartRebuild queues a manual cache rebuild without waiting for an in-flight
// sync or for the rebuild itself. At most one rebuild per mailbox can be
// queued or running; repeated requests coalesce. The run keeps its own
// background context and stays visible through Progress until it finishes.
func (s *Scheduler) StartRebuild(ctx context.Context, mailboxID string) (RebuildStartResult, error) {
	res := RebuildStartResult{MailboxID: mailboxID}
	if strings.TrimSpace(mailboxID) == "" {
		return res, domain.NewFieldError("mailboxId", "mailboxId is required")
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if s.isPaused() {
		return res, newSyncError("paused")
	}
	if _, err := s.store.Mailboxes().GetMailbox(ctx, mailboxID); err != nil {
		return res, err
	}
	s.runsMu.Lock()
	if _, ok := s.rebuilds[mailboxID]; ok {
		s.runsMu.Unlock()
		res.Coalesced = true
		return res, nil
	}
	s.rebuilds[mailboxID] = struct{}{}
	s.runsMu.Unlock()
	res.Started = true
	go func() {
		defer func() {
			s.runsMu.Lock()
			delete(s.rebuilds, mailboxID)
			s.runsMu.Unlock()
		}()
		_ = s.RebuildCache(context.Background(), mailboxID)
	}()
	return res, nil
}

func (s *Scheduler) beginRun(mailboxID string) (*runState, bool) {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	if st, ok := s.runs[mailboxID]; ok {
		return st, false
	}
	st := &runState{done: make(chan struct{})}
	s.runs[mailboxID] = st
	return st, true
}

func (s *Scheduler) finishRun(mailboxID string, st *runState, err error) {
	s.runsMu.Lock()
	st.err = err
	if cur, ok := s.runs[mailboxID]; ok && cur == st {
		delete(s.runs, mailboxID)
	}
	s.runsMu.Unlock()
	if s.opts.Events != nil {
		s.opts.Events.Publish("mailbox-changed", map[string]any{"mailboxId": mailboxID, "reason": "sync-finished"})
	}
	close(st.done)
}

func (s *Scheduler) beginExclusive(ctx context.Context, mailboxID string) (*runState, error) {
	for {
		st, leader := s.beginRun(mailboxID)
		if leader {
			return st, nil
		}
		select {
		case <-st.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *Scheduler) coalescedWaiters(mailboxID string) int {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	if st, ok := s.runs[mailboxID]; ok {
		return st.waiters
	}
	return 0
}

func (s *Scheduler) isRunning(mailboxID string) bool {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	_, ok := s.runs[mailboxID]
	return ok
}

// Running reports whether any scheduler operation currently holds the
// mailbox's single-flight slot, or a manual rebuild is queued behind it.
func (s *Scheduler) Running(mailboxID string) bool {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	if _, ok := s.runs[mailboxID]; ok {
		return true
	}
	_, ok := s.rebuilds[mailboxID]
	return ok
}

// markRebuildRun flags the current slot owner as a manual cache rebuild so
// the baseline pages it performs are reported with the rebuild phase.
func (s *Scheduler) markRebuildRun(mailboxID string) {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	if run, ok := s.runs[mailboxID]; ok {
		run.rebuild = true
	}
}

func (s *Scheduler) isRebuildRun(mailboxID string) bool {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	run, ok := s.runs[mailboxID]
	return ok && run.rebuild
}

// startProgress marks the mailbox's single-flight slot as an actual sync run.
// It is idempotent so callers can record the preparing phase before launching
// a goroutine and execMailboxRun can keep that start timestamp.
func (s *Scheduler) startProgress(mailboxID string) {
	now := s.clock()
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	run, ok := s.runs[mailboxID]
	if !ok || run.progress != nil {
		return
	}
	run.progress = &domain.SyncProgress{
		Phase:     ProgressPreparing,
		StartedAt: now,
		UpdatedAt: now,
	}
}

// beginProgress switches the in-flight run to a phase with a fresh counter.
func (s *Scheduler) beginProgress(mailboxID, phase string, total int) {
	now := s.clock()
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	run, ok := s.runs[mailboxID]
	if !ok || run.progress == nil {
		return
	}
	run.progress.Phase = phase
	run.progress.Processed = 0
	run.progress.Pages = 0
	run.progress.Total = total
	run.progress.UpdatedAt = now
}

// advanceProgress adds one completed page to the in-flight run's counters.
func (s *Scheduler) advanceProgress(mailboxID string, processed, pages int) {
	now := s.clock()
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	run, ok := s.runs[mailboxID]
	if !ok || run.progress == nil {
		return
	}
	run.progress.Processed += processed
	run.progress.Pages += pages
	run.progress.UpdatedAt = now
}

// Progress returns a copy of the in-flight sync progress for one mailbox, or
// nil when no sync run is active.
func (s *Scheduler) Progress(mailboxID string) *domain.SyncProgress {
	s.runsMu.Lock()
	defer s.runsMu.Unlock()
	run, ok := s.runs[mailboxID]
	if !ok || run.progress == nil {
		return nil
	}
	cp := *run.progress
	return &cp
}

// MailboxStatus is a sanitized view of one mailbox's scheduling state. Cursors
// and provider identifiers are deliberately omitted.
type MailboxStatus struct {
	MailboxID                string               `json:"mailboxId"`
	State                    string               `json:"state"`
	Running                  bool                 `json:"running"`
	EffectiveIntervalSeconds int                  `json:"effectiveIntervalSeconds"`
	NextRunAt                time.Time            `json:"nextRunAt,omitempty"`
	LastSuccessAt            time.Time            `json:"lastSuccessAt,omitempty"`
	LastAttemptAt            time.Time            `json:"lastAttemptAt,omitempty"`
	FailureCount             int                  `json:"failureCount"`
	LastError                string               `json:"lastError,omitempty"`
	BaselineDone             bool                 `json:"baselineDone"`
	PossibleGap              bool                 `json:"possibleGap,omitempty"`
	GapNote                  string               `json:"gapNote,omitempty"`
	Progress                 *domain.SyncProgress `json:"progress,omitempty"`
}

// Status reports effective intervals, due times and sanitized failure info for
// every mailbox.
func (s *Scheduler) Status(ctx context.Context) ([]MailboxStatus, error) {
	mailboxes, err := s.store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]MailboxStatus, 0, len(mailboxes))
	for i := range mailboxes {
		mb := mailboxes[i]
		interval, err := s.interval(ctx, mb.ID)
		if err != nil {
			return nil, err
		}
		st, err := s.inboxState(ctx, mb.ID)
		if err != nil {
			return nil, err
		}
		ms := MailboxStatus{
			MailboxID:                mb.ID,
			State:                    string(mb.State),
			Running:                  s.Running(mb.ID),
			EffectiveIntervalSeconds: int(interval / time.Second),
			Progress:                 s.Progress(mb.ID),
		}
		if st != nil {
			ms.NextRunAt = st.NextRunAt
			ms.LastSuccessAt = st.LastSuccessAt
			ms.LastAttemptAt = st.LastAttemptAt
			ms.FailureCount = st.FailureCount
			ms.LastError = st.LastError
			ms.BaselineDone = st.BaselineDone
			ms.PossibleGap = st.PossibleGap
			ms.GapNote = st.GapNote
		} else if raw, ok, err := metaGet(ctx, s.store.Meta(), initDueKey(mb.ID)); err != nil {
			return nil, err
		} else if ok {
			if v, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
				ms.NextRunAt = time.UnixMilli(v).UTC()
			}
		}
		out = append(out, ms)
	}
	return out, nil
}

// SettingsChanged recomputes persisted due times for non-failing inbox sync
// states under the current effective intervals and updates concurrency caps.
// It never launches a check or restarts the scheduler.
func (s *Scheduler) SettingsChanged(ctx context.Context) error {
	if err := s.refreshLimits(ctx); err != nil {
		return err
	}
	now := s.clock()
	mailboxes, err := s.store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return err
	}
	for i := range mailboxes {
		mb := mailboxes[i]
		if !isActive(&mb) {
			continue
		}
		interval, err := s.interval(ctx, mb.ID)
		if err != nil {
			return err
		}
		err = s.store.InTx(ctx, func(st domain.Store) error {
			states, err := st.SyncStates().ListSyncStates(ctx, mb.ID)
			if err != nil {
				return err
			}
			for j := range states {
				state := states[j]
				if state.Scope != "inbox" {
					continue
				}
				if state.FailureCount != 0 {
					return nil
				}
				anchor := state.LastSuccessAt
				if anchor.IsZero() {
					anchor = state.LastAttemptAt
				}
				next := state.NextRunAt
				if anchor.IsZero() {
					if next.IsZero() {
						next = now
					}
				} else {
					next = anchor.Add(interval)
				}
				if !next.Equal(state.NextRunAt) {
					state.NextRunAt = next
					state.UpdatedAt = now
					if err := st.SyncStates().PutSyncState(ctx, &state); err != nil {
						return err
					}
				}
				return nil
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// AcknowledgeGap clears the possible-gap marker on the mailbox's inbox state.
func (s *Scheduler) AcknowledgeGap(ctx context.Context, mailboxID string) error {
	now := s.clock()
	return s.store.InTx(ctx, func(st domain.Store) error {
		states, err := st.SyncStates().ListSyncStates(ctx, mailboxID)
		if err != nil {
			return err
		}
		for i := range states {
			if states[i].Scope == "inbox" && states[i].PossibleGap {
				states[i].PossibleGap = false
				states[i].GapNote = ""
				states[i].UpdatedAt = now
				if err := st.SyncStates().PutSyncState(ctx, &states[i]); err != nil {
					return err
				}
			}
		}
		return metaDelete(ctx, st.Meta(), gapKey(mailboxID))
	})
}

// OnMailboxRemoved clears scheduler metadata keys for a removed mailbox.
func (s *Scheduler) OnMailboxRemoved(ctx context.Context, mailboxID string) error {
	keys := []string{
		gapKey(mailboxID),
		retentionKey(mailboxID),
		backfillKey(mailboxID),
		reconcileKey(mailboxID),
		foldersKey(mailboxID),
		initDueKey(mailboxID),
	}
	return s.store.InTx(ctx, func(st domain.Store) error {
		for _, k := range keys {
			if err := metaDelete(ctx, st.Meta(), k); err != nil {
				return err
			}
		}
		return nil
	})
}

func isActive(mb *domain.Mailbox) bool {
	return mb != nil && mb.State == domain.MailboxActive
}

func mailboxHost(mb *domain.Mailbox) string {
	if mb == nil {
		return "unknown"
	}
	switch mb.Provider {
	case domain.ProviderGmail:
		return "gmail.googleapis.com"
	case domain.ProviderGraph:
		return "graph.microsoft.com"
	case domain.ProviderIMAP:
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

func (s *Scheduler) interval(ctx context.Context, mailboxID string) (time.Duration, error) {
	minutes, err := s.settingsInt(ctx, mailboxID, settings.KeySyncInterval, 5, 1, 1440)
	if err != nil {
		return 0, err
	}
	return time.Duration(minutes) * time.Minute, nil
}

func (s *Scheduler) settingsInt(ctx context.Context, mailboxID, key string, def, min, max int) (int, error) {
	v, err := s.opts.Settings.Int(ctx, mailboxID, key)
	if err != nil {
		return 0, err
	}
	if v < min {
		v = def
	}
	if max > 0 && v > max {
		v = max
	}
	return v, nil
}

func (s *Scheduler) globalInt(ctx context.Context, key string, def, min, max int) (int, error) {
	return s.settingsInt(ctx, "", key, def, min, max)
}

func (s *Scheduler) refreshLimits(ctx context.Context) error {
	total, err := s.globalInt(ctx, settings.KeyMaxConcurrent, 4, 1, 64)
	if err != nil {
		return err
	}
	perHost, err := s.globalInt(ctx, settings.KeyMaxPerHost, 2, 1, 16)
	if err != nil {
		return err
	}
	s.throttle.SetLimits(total, perHost)
	return nil
}

func (s *Scheduler) inboxState(ctx context.Context, mailboxID string) (*domain.SyncState, error) {
	states, err := s.store.SyncStates().ListSyncStates(ctx, mailboxID)
	if err != nil {
		return nil, err
	}
	for i := range states {
		if states[i].Scope == "inbox" {
			st := states[i]
			return &st, nil
		}
	}
	return nil, nil
}

func gapKey(mailboxID string) string       { return "sync.gap." + mailboxID }
func retentionKey(mailboxID string) string { return "sync.retention." + mailboxID }
func backfillKey(mailboxID string) string  { return "sync.backfill." + mailboxID }
func reconcileKey(mailboxID string) string { return "sync.reconcile." + mailboxID }
func foldersKey(mailboxID string) string   { return "sync.folders." + mailboxID }
func initDueKey(mailboxID string) string   { return "sync.initdue." + mailboxID }
func runningKey(mailboxID string) string   { return "sync.running." + mailboxID }

// SyncError carries only a sanitized category and unwraps to
// domain.ErrUnavailable so API handlers can return a retryable failure without
// leaking provider details.
type SyncError struct {
	Category string
}

func (e *SyncError) Error() string { return "sync failed: " + e.Category }
func (e *SyncError) Unwrap() error { return domain.ErrUnavailable }

func newSyncError(category string) error {
	if category == "" {
		category = "provider_error"
	}
	return &SyncError{Category: category}
}

func errorCategory(err error) string {
	if err == nil {
		return ""
	}
	var se *SyncError
	if errors.As(err, &se) {
		return se.Category
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return "internal"
}

func metaGet(ctx context.Context, meta domain.MetaRepo, key string) (string, bool, error) {
	v, err := meta.Get(ctx, key)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	if v == "" {
		return "", false, nil
	}
	return v, true, nil
}

func metaSet(ctx context.Context, meta domain.MetaRepo, key, value string) error {
	return meta.Set(ctx, key, value)
}

func metaDelete(ctx context.Context, meta domain.MetaRepo, key string) error {
	err := meta.Delete(ctx, key)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	return nil
}

// sanitizedReason maps an adapter-provided rebuild reason to a short
// underscore token safe to persist and display.
func sanitizedReason(reason, fallback string) string {
	var b strings.Builder
	lastUnderscore := false
	for _, r := range strings.ToLower(strings.TrimSpace(reason)) {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == ' '
		if ok {
			if r == ' ' || r == '-' {
				r = '_'
			}
			if r == '_' && lastUnderscore {
				continue
			}
			lastUnderscore = r == '_'
			b.WriteRune(r)
		}
		if b.Len() >= 64 {
			break
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		out = fallback
	}
	if out == "" {
		out = "unknown"
	}
	return out
}
