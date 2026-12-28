package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/store"
)

type pushProvider struct {
	domain.Provider
	domain.PushSubscriptionManager
	mu          sync.Mutex
	clientSt    string
	deleted     string
	deletedIDs  []string
	lifecycle   string
	createdURL  string
	createCalls int
	watchCalls  int
	watchErr    error
}

func (p *pushProvider) CreateInboxSubscription(ctx context.Context, notificationURL, lifecycleURL, clientState string, expiration time.Time) (domain.PushSubscription, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clientSt = clientState
	p.createdURL = notificationURL
	p.lifecycle = lifecycleURL
	p.createCalls++
	return domain.PushSubscription{ID: "sub-" + strconv.Itoa(p.createCalls), Expiration: expiration}, nil
}
func (p *pushProvider) RenewSubscription(ctx context.Context, id string, expiration time.Time) (time.Time, error) {
	return expiration, nil
}
func (p *pushProvider) DeleteSubscription(ctx context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deleted = id
	p.deletedIDs = append(p.deletedIDs, id)
	return nil
}
func (p *pushProvider) WatchInbox(ctx context.Context, notify func()) error {
	p.mu.Lock()
	p.watchCalls++
	err := p.watchErr
	p.mu.Unlock()
	if err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}
func (p *pushProvider) Kind() string { return "graph" }
func (p *pushProvider) Close() error { return nil }

type pushProviders struct{ p *pushProvider }

func (s pushProviders) ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	return s.p, nil
}

func TestGraphSubscriptionSecretsAndWebhookValidation(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "mail.db"), 1)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()
	if err := store.Migrate(ctx, st); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	mb := &domain.Mailbox{
		ID: "mbg", Name: "Graph", Email: "owner@example.com", Provider: domain.ProviderGraph,
		State: domain.MailboxActive, CreatedAt: time.Now().UTC(),
	}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	prov := &pushProvider{}
	triggers := make(chan string, 4)
	now := time.Now().UTC()
	svc := New(Options{
		Store: st, Providers: pushProviders{p: prov},
		PublicBaseURL: func() string { return "https://mail.example.test" },
		Trigger: func(ctx context.Context, mailboxID string) error {
			triggers <- mailboxID
			return nil
		},
		Now: func() time.Time { return now },
	})
	svc.ensureGraphSubscription(ctx, mb)
	prov.mu.Lock()
	clientState := prov.clientSt
	notificationURL := prov.createdURL
	lifecycleURL := prov.lifecycle
	prov.mu.Unlock()
	if clientState == "" || notificationURL != "https://mail.example.test/api/providers/graph/notifications" ||
		lifecycleURL != notificationURL {
		t.Fatalf("subscription args state=%q url=%q lifecycle=%q", clientState, notificationURL, lifecycleURL)
	}
	raw, err := st.Meta().Get(ctx, "realtime.graph.mbg")
	if err != nil {
		t.Fatalf("meta: %v", err)
	}
	if strings.Contains(raw, clientState) {
		t.Fatal("plaintext clientState was persisted")
	}
	var saved graphSubscriptionState
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatalf("meta json: %v", err)
	}
	if saved.SubscriptionID != "sub-1" || len(saved.ClientState) != 64 {
		t.Fatalf("saved subscription = %+v", saved)
	}
	// Wrong clientState and unknown subscription are ignored.
	svc.HandleGraphEvents(ctx, []GraphEvent{{SubscriptionID: "sub-1", ClientState: "wrong"}})
	svc.HandleGraphEvents(ctx, []GraphEvent{{SubscriptionID: "other", ClientState: clientState}})
	select {
	case id := <-triggers:
		t.Fatalf("invalid event triggered mailbox %s", id)
	default:
	}
	svc.HandleGraphEvents(ctx, []GraphEvent{{SubscriptionID: "sub-1", ClientState: clientState, ChangeType: "created"}})
	select {
	case id := <-triggers:
		if id != "mbg" {
			t.Fatalf("triggered %s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("valid notification did not trigger sync")
	}
	// Lifecycle events mark the subscription for re-creation.
	svc.HandleGraphEvents(ctx, []GraphEvent{{SubscriptionID: "sub-1", ClientState: clientState, LifecycleEvent: "subscriptionRemoved"}})
	raw, _ = st.Meta().Get(ctx, "realtime.graph.mbg")
	if err := json.Unmarshal([]byte(raw), &saved); err != nil || saved.Status != "resubscribe" {
		t.Fatalf("lifecycle state = %+v, %v", saved, err)
	}
	svc.RemoveMailbox(ctx, "mbg")
	prov.mu.Lock()
	deleted := prov.deleted
	prov.mu.Unlock()
	if deleted != "sub-1" {
		t.Fatalf("deleted subscription = %q", deleted)
	}
	if _, err := st.Meta().Get(ctx, "realtime.graph.mbg"); err == nil {
		t.Fatal("subscription meta survived mailbox removal")
	}
}

func TestGraphSubscriptionUpgradesLegacyAndRoutesUpdateHint(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "mail.db"), 1)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()
	if err := store.Migrate(ctx, st); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	mb := &domain.Mailbox{
		ID: "mbg", Name: "Graph", Email: "owner@example.com", Provider: domain.ProviderGraph,
		State: domain.MailboxActive, CreatedAt: time.Now().UTC(),
	}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	prov := &pushProvider{}
	now := time.Now().UTC()
	triggers := make(chan string, 4)
	hints := make(chan string, 4)
	svc := New(Options{
		Store: st, Providers: pushProviders{p: prov},
		PublicBaseURL: func() string { return "https://mail.example.test" },
		Trigger: func(ctx context.Context, mailboxID string) error {
			triggers <- mailboxID
			return nil
		},
		HintInbox: func(mailboxID string) { hints <- mailboxID },
		Now:       func() time.Time { return now },
	})
	// Seed a legacy (created-only) subscription record.
	legacyState := &graphSubscriptionState{
		SubscriptionID: "legacy-sub", ClientState: strings.Repeat("a", 64),
		Expiration: now.Add(48 * time.Hour), Status: "active",
	}
	raw, _ := json.Marshal(legacyState)
	if err := st.Meta().Set(ctx, svc.graphMetaKey("mbg"), string(raw)); err != nil {
		t.Fatalf("seed legacy meta: %v", err)
	}
	svc.ensureGraphSubscription(ctx, mb)
	prov.mu.Lock()
	createCalls := prov.createCalls
	newStateID := prov.deletedIDs
	prov.mu.Unlock()
	if createCalls != 1 {
		t.Fatalf("legacy subscription create calls = %d, want 1", createCalls)
	}
	if len(newStateID) != 1 || newStateID[0] != "legacy-sub" {
		t.Fatalf("old subscriptions deleted = %v", newStateID)
	}
	savedRaw, err := st.Meta().Get(ctx, svc.graphMetaKey("mbg"))
	if err != nil {
		t.Fatalf("load upgraded meta: %v", err)
	}
	var saved graphSubscriptionState
	if err := json.Unmarshal([]byte(savedRaw), &saved); err != nil {
		t.Fatalf("upgraded meta json: %v", err)
	}
	if saved.Version != graphSubscriptionVersion || saved.SubscriptionID != "sub-1" {
		t.Fatalf("upgraded state = %+v", saved)
	}
	// Derive the plaintext clientState used for the new subscription from the
	// fake provider and exercise a partial update notification.
	prov.mu.Lock()
	newClientState := prov.clientSt
	prov.mu.Unlock()
	svc.HandleGraphEvents(ctx, []GraphEvent{
		{SubscriptionID: "sub-1", ClientState: newClientState, ChangeType: "updated"},
	})
	select {
	case id := <-hints:
		if id != "mbg" {
			t.Fatalf("hinted mailbox = %q", id)
		}
	case <-time.After(time.Second):
		t.Fatal("updated notification did not hint header index")
	}
	select {
	case id := <-triggers:
		t.Fatalf("updated notification triggered full Inbox sync: %s", id)
	default:
	}
	// A second ensure is a no-op because the upgraded subscription is fresh.
	svc.ensureGraphSubscription(ctx, mb)
	prov.mu.Lock()
	createCalls = prov.createCalls
	prov.mu.Unlock()
	if createCalls != 1 {
		t.Fatalf("upgraded subscription recreated: %d calls", createCalls)
	}
}

type reconnectProvider struct {
	domain.Provider
	mu         sync.Mutex
	watchCalls int
}

func (p *reconnectProvider) WatchInbox(ctx context.Context, notify func()) error {
	p.mu.Lock()
	p.watchCalls++
	p.mu.Unlock()
	return errors.New("connection dropped")
}
func (p *reconnectProvider) Close() error { return nil }
func (p *reconnectProvider) WatchCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.watchCalls
}

type reconnectProviders struct {
	p     *reconnectProvider
	wraps *pushProvider
}

func (p reconnectProviders) ForMailbox(context.Context, *domain.Mailbox) (domain.Provider, error) {
	return p.p, nil
}

func TestWatcherReturnsAfterConnectionFailureAndReconnects(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Now().UTC()
	var nowMu sync.Mutex
	current := now
	p := &reconnectProvider{}
	svc := New(Options{
		Store:     newTestRealtimeStore(t),
		Providers: reconnectProviders{p: p},
		Now:       func() time.Time { nowMu.Lock(); defer nowMu.Unlock(); return current },
	})
	mb := &domain.Mailbox{ID: "mbw", Name: "IMAP", Email: "owner@example.com", Provider: domain.ProviderIMAP, State: domain.MailboxActive}
	if err := svc.opts.Store.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	svc.ensureWatcher(ctx, mb)
	deadline := time.Now().Add(time.Second)
	for p.WatchCount() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if p.WatchCount() != 1 {
		t.Fatalf("first watcher did not start")
	}
	// Wait for the failed watcher to finish and record its backoff.
	var state string
	for time.Now().Before(deadline) {
		if state, _ = svc.Status("mbw"); state != "" && state != "connecting" && state != "active" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if state == "" || state == "connecting" || state == "active" {
		t.Fatal("failed watcher did not return (still blocked)")
	}
	// Backoff is five seconds for the first failure.
	nowMu.Lock()
	current = current.Add(6 * time.Second)
	nowMu.Unlock()
	svc.ensureWatcher(ctx, mb)
	for time.Now().Before(deadline) && p.WatchCount() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	if p.WatchCount() != 2 {
		t.Fatalf("watcher reconnect attempts = %d, want 2", p.WatchCount())
	}
	cancel()
	svc.wg.Wait()
}

func newTestRealtimeStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "mail.db"), 1)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	if err := store.Migrate(ctx, st); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st.(*store.Store)
}

type realtimeAuthMarker struct {
	mu    sync.Mutex
	calls []string
}

func (m *realtimeAuthMarker) MarkNeedsReauth(ctx context.Context, mailboxID string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, mailboxID)
	return true, nil
}

func (m *realtimeAuthMarker) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func TestWatcherUnauthorizedMarksMailboxReauth(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "mail.db"), 1)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()
	if err := store.Migrate(ctx, st); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	now := time.Now().UTC()
	mb := &domain.Mailbox{
		ID: "mbw", Name: "Realtime", Email: "owner@example.com", Provider: domain.ProviderGraph,
		State: domain.MailboxActive, CreatedAt: now, UpdatedAt: now,
	}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	prov := &pushProvider{watchErr: domain.Errorf(domain.ErrUnauthorized, "expired")}
	marker := &realtimeAuthMarker{}
	svc := New(Options{
		Store: st, Providers: pushProviders{p: prov}, AuthFailures: marker,
		Now: func() time.Time { return now },
	})
	svc.entries["mbw"] = &watchEntry{running: true}
	ctxWatch, cancel := context.WithCancel(ctx)
	svc.wg.Add(1)
	svc.runWatcher(ctxWatch, mb)
	cancel()
	if state, _ := svc.Status("mbw"); state != "reauth_required" {
		t.Fatalf("watcher state = %q, want reauth_required", state)
	}
	if marker.count() != 1 || marker.calls[0] != "mbw" {
		t.Fatalf("auth marker calls = %+v, want [mbw]", marker.calls)
	}
}
