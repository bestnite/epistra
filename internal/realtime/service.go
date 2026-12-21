// Package realtime maintains provider push channels (IMAP IDLE, Gmail IMAP
// IDLE and Microsoft Graph webhook subscriptions) and wakes the Inbox sync
// scheduler. Polling always remains the fallback.
package realtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
)

type ProviderSource interface {
	ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error)
}

type Options struct {
	Store         domain.Store
	Providers     ProviderSource
	Trigger       func(ctx context.Context, mailboxID string) error
	HintInbox     func(mailboxID string)
	Events        *events.Broker
	PublicBaseURL func() string
	Paused        func() bool
	Now           func() time.Time
	Tick          time.Duration
}

type Service struct {
	opts Options
	now  func() time.Time

	mu      sync.Mutex
	entries map[string]*watchEntry
	wg      sync.WaitGroup
	runCtx  context.Context
}

type watchEntry struct {
	running     bool
	cancel      context.CancelFunc
	state       string
	lastError   string
	attempts    int
	nextAttempt time.Time
}

func New(opts Options) *Service {
	s := &Service{opts: opts, now: time.Now, entries: map[string]*watchEntry{}}
	if opts.Now != nil {
		s.now = opts.Now
	}
	if opts.Tick <= 0 {
		s.opts.Tick = 5 * time.Second
	}
	return s
}

func (s *Service) paused() bool {
	return s.opts.Paused != nil && s.opts.Paused()
}

func (s *Service) emit(mailboxID, reason string) {
	if s.opts.Events == nil {
		return
	}
	s.opts.Events.Publish("mailbox-changed", map[string]any{"mailboxId": mailboxID, "reason": reason})
}

// Run reconciles watchers and Graph subscriptions until ctx is canceled.
func (s *Service) Run(ctx context.Context) {
	if s == nil || s.opts.Store == nil {
		return
	}
	s.mu.Lock()
	s.runCtx = ctx
	s.mu.Unlock()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			s.stopAll()
			s.wg.Wait()
			return
		case <-timer.C:
			if !s.paused() {
				s.reconcile(ctx)
			}
			timer.Reset(s.opts.Tick)
		}
	}
}

func (s *Service) stopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		if e.cancel != nil {
			e.cancel()
		}
	}
}

func (s *Service) reconcile(ctx context.Context) {
	mailboxes, err := s.opts.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return
	}
	active := map[string]bool{}
	for i := range mailboxes {
		mb := &mailboxes[i]
		if mb.State != domain.MailboxActive {
			continue
		}
		active[mb.ID] = true
		switch mb.Provider {
		case domain.ProviderIMAP, domain.ProviderGmail:
			s.ensureWatcher(ctx, mb)
		case domain.ProviderGraph:
			s.ensureGraphSubscription(ctx, mb)
		}
	}
	s.mu.Lock()
	for id, e := range s.entries {
		if active[id] {
			continue
		}
		if e.cancel != nil {
			e.cancel()
		}
		delete(s.entries, id)
	}
	s.mu.Unlock()
}

func (s *Service) ensureWatcher(ctx context.Context, mb *domain.Mailbox) {
	s.mu.Lock()
	e := s.entries[mb.ID]
	if e == nil {
		e = &watchEntry{}
		s.entries[mb.ID] = e
	}
	if e.running || s.now().Before(e.nextAttempt) {
		s.mu.Unlock()
		return
	}
	watchCtx, cancel := context.WithCancel(ctx)
	e.running = true
	e.cancel = cancel
	e.state = "connecting"
	e.lastError = ""
	s.mu.Unlock()
	mbCopy := *mb
	s.wg.Add(1)
	go s.runWatcher(watchCtx, &mbCopy)
}

func backoff(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return 5 * time.Second
	case attempts == 2:
		return 15 * time.Second
	case attempts == 3:
		return time.Minute
	default:
		return 5 * time.Minute
	}
}

func (s *Service) runWatcher(ctx context.Context, mb *domain.Mailbox) {
	defer s.wg.Done()
	started := s.now()
	prov, err := s.opts.Providers.ForMailbox(ctx, mb)
	if err == nil && prov != nil {
		watcher, ok := prov.(domain.InboxWatcher)
		if !ok {
			_ = prov.Close()
			err = domain.Errorf(domain.ErrUnsupported, "provider does not support inbox watching")
		} else {
			hint := make(chan struct{}, 1)
			notify := func() {
				select {
				case hint <- struct{}{}:
				default:
				}
			}
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					select {
					case <-ctx.Done():
						return
					case <-stop:
						return
					case <-hint:
						if s.opts.Trigger != nil {
							s.mu.Lock()
							triggerCtx := s.runCtx
							s.mu.Unlock()
							if triggerCtx == nil {
								triggerCtx = context.Background()
							}
							_ = s.opts.Trigger(triggerCtx, mb.ID)
						}
						s.emit(mb.ID, "push")
					}
				}
			}()
			s.mu.Lock()
			if e := s.entries[mb.ID]; e != nil {
				e.state = "active"
				e.lastError = ""
			}
			s.mu.Unlock()
			err = watcher.WatchInbox(ctx, notify)
			close(stop)
			<-done
			_ = prov.Close()
		}
	} else if err == nil {
		err = domain.Errorf(domain.ErrUnavailable, "provider unavailable")
	}

	s.mu.Lock()
	e := s.entries[mb.ID]
	if e != nil {
		e.running = false
		e.cancel = nil
		if ctx.Err() != nil {
			e.state = "stopped"
		} else if err == nil {
			e.state = "disconnected"
			e.lastError = "disconnected"
			e.attempts++
			e.nextAttempt = s.now().Add(backoff(e.attempts))
		} else {
			e.lastError = realtimeError(err)
			switch {
			case errors.Is(err, domain.ErrUnsupported):
				e.state = "unsupported"
				e.attempts = 99
				e.nextAttempt = s.now().Add(time.Hour)
			case errors.Is(err, domain.ErrUnauthorized):
				e.state = "reauth_required"
				e.attempts++
				e.nextAttempt = s.now().Add(5 * time.Minute)
			default:
				e.state = "unavailable"
				e.attempts++
				e.nextAttempt = s.now().Add(backoff(e.attempts))
			}
		}
		if s.now().Sub(started) > time.Minute && e.attempts > 0 && e.state != "unsupported" {
			e.attempts = 0
		}
	}
	s.mu.Unlock()
}

func realtimeError(err error) string {
	switch {
	case errors.Is(err, domain.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, domain.ErrUnsupported):
		return "unsupported"
	case errors.Is(err, domain.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, domain.ErrUnavailable):
		return "unavailable"
	default:
		return "connection_failed"
	}
}

// Status reports the current push state for one mailbox.
func (s *Service) Status(mailboxID string) (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.entries[mailboxID]; e != nil {
		return e.state, e.lastError
	}
	return "", ""
}

type graphSubscriptionState struct {
	Version        int       `json:"version,omitempty"`
	SubscriptionID string    `json:"subscriptionId"`
	ClientState    string    `json:"clientStateHash"`
	Expiration     time.Time `json:"expiration"`
	Status         string    `json:"status,omitempty"`
	LastError      string    `json:"lastError,omitempty"`
	NextAttemptAt  time.Time `json:"nextAttemptAt,omitempty"`
	UpdatedAt      time.Time `json:"updatedAt,omitempty"`
}

const graphSubscriptionVersion = 2

func (s *Service) graphMetaKey(mailboxID string) string {
	return "realtime.graph." + mailboxID
}

func (s *Service) loadGraphState(ctx context.Context, mailboxID string) (*graphSubscriptionState, error) {
	raw, err := s.opts.Store.Meta().Get(ctx, s.graphMetaKey(mailboxID))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var st graphSubscriptionState
	if json.Unmarshal([]byte(raw), &st) != nil {
		return nil, nil
	}
	return &st, nil
}

func (s *Service) saveGraphState(ctx context.Context, mailboxID string, st *graphSubscriptionState) {
	if st == nil {
		return
	}
	st.UpdatedAt = s.now().UTC()
	raw, err := json.Marshal(st)
	if err == nil {
		_ = s.opts.Store.Meta().Set(ctx, s.graphMetaKey(mailboxID), string(raw))
	}
}

func (s *Service) ensureGraphSubscription(ctx context.Context, mb *domain.Mailbox) {
	base := ""
	if s.opts.PublicBaseURL != nil {
		base = strings.TrimRight(strings.TrimSpace(s.opts.PublicBaseURL()), "/")
	}
	if !strings.HasPrefix(base, "https://") {
		s.setEntryState(mb.ID, "unavailable", "public_url_required")
		return
	}
	notificationURL := base + "/api/providers/graph/notifications"
	state, _ := s.loadGraphState(ctx, mb.ID)
	now := s.now().UTC()
	if state != nil && state.Status != "" && state.Status != "active" && state.NextAttemptAt.After(now) {
		s.setEntryState(mb.ID, state.Status, state.LastError)
		return
	}
	if state != nil && state.SubscriptionID != "" && state.Expiration.After(now.Add(24*time.Hour)) &&
		(state.Status == "" || state.Status == "active") &&
		state.Version >= graphSubscriptionVersion {
		if state.Status == "" {
			state.Status = "active"
		}
		s.setEntryState(mb.ID, state.Status, state.LastError)
		return
	}
	prov, err := s.opts.Providers.ForMailbox(ctx, mb)
	if err != nil || prov == nil {
		s.setEntryState(mb.ID, "unavailable", "provider_unavailable")
		return
	}
	defer prov.Close()
	manager, ok := prov.(domain.PushSubscriptionManager)
	if !ok {
		s.setEntryState(mb.ID, "unsupported", "graph_subscription_unsupported")
		return
	}
	expiration := now.Add(6 * 24 * time.Hour)
	if state != nil && state.SubscriptionID != "" && state.Expiration.After(now.Add(time.Hour)) &&
		state.Version >= graphSubscriptionVersion && (state.Status == "" || state.Status == "active") {
		exp, rerr := manager.RenewSubscription(ctx, state.SubscriptionID, expiration)
		if rerr == nil {
			state.Expiration = exp
			state.Status = "active"
			state.LastError = ""
			state.NextAttemptAt = time.Time{}
			s.saveGraphState(ctx, mb.ID, state)
			s.setEntryState(mb.ID, "active", "")
			return
		}
		if !errors.Is(rerr, domain.ErrNotFound) {
			state.Status = "unavailable"
			state.LastError = realtimeError(rerr)
			state.NextAttemptAt = now.Add(5 * time.Minute)
			s.saveGraphState(ctx, mb.ID, state)
			s.setEntryState(mb.ID, "unavailable", state.LastError)
			return
		}
	}
	clientState, err := randomState()
	if err != nil {
		s.setEntryState(mb.ID, "unavailable", "state_generation_failed")
		return
	}
	sub, err := manager.CreateInboxSubscription(ctx, notificationURL, notificationURL, clientState, expiration)
	if err != nil {
		cat := realtimeError(err)
		failed := &graphSubscriptionState{Status: "unavailable", LastError: cat, NextAttemptAt: now.Add(5 * time.Minute), UpdatedAt: now}
		if state != nil {
			failed.Version = state.Version
			failed.SubscriptionID = state.SubscriptionID
			failed.ClientState = state.ClientState
			failed.Expiration = state.Expiration
		}
		s.saveGraphState(ctx, mb.ID, failed)
		s.setEntryState(mb.ID, "unavailable", cat)
		return
	}
	sum := sha256.Sum256([]byte(clientState))
	previousID := ""
	if state != nil {
		previousID = state.SubscriptionID
	}
	state = &graphSubscriptionState{
		Version:        graphSubscriptionVersion,
		SubscriptionID: sub.ID, ClientState: hex.EncodeToString(sum[:]),
		Expiration: sub.Expiration, Status: "active", UpdatedAt: now,
		NextAttemptAt: time.Time{},
	}
	if state.Expiration.IsZero() {
		state.Expiration = expiration
	}
	s.saveGraphState(ctx, mb.ID, state)
	if previousID != "" && previousID != sub.ID {
		// The new subscription and its rotated clientState are durable before
		// the old one is removed. A failed delete only leaves an expiring
		// subscription behind and never blocks the upgraded stream.
		_ = manager.DeleteSubscription(ctx, previousID)
	}
	s.setEntryState(mb.ID, "active", "")
}

func randomState() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

func (s *Service) setEntryState(mailboxID, state, lastError string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[mailboxID]
	if e == nil {
		e = &watchEntry{}
		s.entries[mailboxID] = e
	}
	e.state = state
	e.lastError = lastError
}

// GraphEvent is one Microsoft Graph notification entry.
type GraphEvent struct {
	SubscriptionID string `json:"subscriptionId"`
	ClientState    string `json:"clientState"`
	ChangeType     string `json:"changeType"`
	LifecycleEvent string `json:"lifecycleEvent"`
	Resource       string `json:"resource"`
}

// HandleGraphEvents validates subscription ids and clientState secrets, then
// wakes the affected mailbox. Unknown or tampered events are ignored.
func (s *Service) HandleGraphEvents(ctx context.Context, events []GraphEvent) {
	if s == nil || len(events) == 0 {
		return
	}
	mailboxes, err := s.opts.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return
	}
	for i := range events {
		ev := events[i]
		if strings.TrimSpace(ev.SubscriptionID) == "" || ev.ClientState == "" {
			continue
		}
		sum := sha256.Sum256([]byte(ev.ClientState))
		got := hex.EncodeToString(sum[:])
		for j := range mailboxes {
			mb := &mailboxes[j]
			if mb.Provider != domain.ProviderGraph {
				continue
			}
			st, _ := s.loadGraphState(ctx, mb.ID)
			if st == nil || subtle.ConstantTimeCompare([]byte(st.SubscriptionID), []byte(ev.SubscriptionID)) != 1 {
				continue
			}
			if subtle.ConstantTimeCompare([]byte(st.ClientState), []byte(got)) != 1 {
				continue
			}
			if ev.LifecycleEvent != "" {
				switch ev.LifecycleEvent {
				case "subscriptionRemoved", "missed":
					st.Status = "resubscribe"
					st.Expiration = time.Time{}
					st.LastError = ev.LifecycleEvent
					s.saveGraphState(ctx, mb.ID, st)
					s.setEntryState(mb.ID, st.Status, st.LastError)
					s.triggerInbox(mb.ID)
					s.hintInbox(mb.ID)
				case "reauthorizationRequired":
					st.Status = "reauth_required"
					st.LastError = ev.LifecycleEvent
					s.saveGraphState(ctx, mb.ID, st)
					s.setEntryState(mb.ID, st.Status, st.LastError)
				}
				break
			}
			switch strings.ToLower(strings.TrimSpace(ev.ChangeType)) {
			case "updated":
				s.hintInbox(mb.ID)
			default:
				// A created notification wakes the Inbox sync for arrivals and
				// the header-index delta for counts/full headers.
				s.hintInbox(mb.ID)
				s.triggerInbox(mb.ID)
				s.emit(mb.ID, "push")
			}
			break
		}
	}
}

func (s *Service) triggerInbox(mailboxID string) {
	if s.opts.Trigger != nil {
		// Webhook handlers must acknowledge Graph immediately. The scheduler
		// coalesces overlapping triggers, so a background call is safe.
		go func() {
			_ = s.opts.Trigger(context.Background(), mailboxID)
		}()
	}
}

func (s *Service) hintInbox(mailboxID string) {
	if s.opts.HintInbox != nil {
		s.opts.HintInbox(mailboxID)
	}
}

// RemoveMailbox deletes a Graph subscription when its mailbox is removed.
func (s *Service) RemoveMailbox(ctx context.Context, mailboxID string) {
	mb, err := s.opts.Store.Mailboxes().GetMailbox(ctx, mailboxID)
	if err == nil && mb != nil && mb.Provider == domain.ProviderGraph {
		if st, _ := s.loadGraphState(ctx, mailboxID); st != nil && st.SubscriptionID != "" {
			if prov, perr := s.opts.Providers.ForMailbox(ctx, mb); perr == nil && prov != nil {
				if mgr, ok := prov.(domain.PushSubscriptionManager); ok {
					_ = mgr.DeleteSubscription(ctx, st.SubscriptionID)
				}
				_ = prov.Close()
			}
		}
	}
	_ = s.opts.Store.Meta().Delete(ctx, s.graphMetaKey(mailboxID))
	s.mu.Lock()
	if e := s.entries[mailboxID]; e != nil && e.cancel != nil {
		e.cancel()
	}
	delete(s.entries, mailboxID)
	s.mu.Unlock()
}
