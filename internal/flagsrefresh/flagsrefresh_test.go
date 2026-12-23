package flagsrefresh

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/store"
)

func openRefreshStore(t *testing.T) domain.Store {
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
	return st
}

func seedRefreshMailbox(t *testing.T) (domain.Store, *domain.Mailbox) {
	t.Helper()
	ctx := context.Background()
	st := openRefreshStore(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb1", Name: "M1", Provider: domain.ProviderIMAP, Email: "m@example.test", State: domain.MailboxActive, CreatedAt: now}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	if err := st.Folders().ReplaceFolders(ctx, mb.ID, []domain.Folder{
		{ID: "f_inbox", MailboxID: mb.ID, ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true, TotalCount: 1, UnreadCount: 1},
		{ID: "f_sent", MailboxID: mb.ID, ProviderID: "Sent", Name: "Sent", Role: domain.FolderSent, CountsKnown: true, TotalCount: 5, UnreadCount: 2},
	}); err != nil {
		t.Fatalf("ReplaceFolders: %v", err)
	}
	for _, m := range []*domain.MessageMeta{
		{ID: "m1", MailboxID: mb.ID, ProviderID: "p1", FolderIDs: []string{"INBOX"}, Subject: "one", ReceivedAt: now, CachedAt: now, Unread: true},
		{ID: "m2", MailboxID: mb.ID, ProviderID: "p2", FolderIDs: []string{"INBOX"}, Subject: "two", ReceivedAt: now, CachedAt: now, Unread: false},
	} {
		if err := st.Messages().UpsertMessage(ctx, m); err != nil {
			t.Fatalf("UpsertMessage: %v", err)
		}
	}
	return st, mb
}

func changedSnapshot() domain.FolderFlagSnapshot {
	return domain.FolderFlagSnapshot{
		Flags: []domain.MessageFlagState{
			{ProviderID: "p1", Unread: false, Flagged: true},
			{ProviderID: "p2", Unread: true, Flagged: false},
		},
		TotalCount: 2, UnreadCount: 1, CountsKnown: true,
	}
}

func staleSnapshot() domain.FolderFlagSnapshot {
	return domain.FolderFlagSnapshot{
		Flags: []domain.MessageFlagState{
			{ProviderID: "p1", Unread: true, Flagged: false},
			{ProviderID: "p2", Unread: false, Flagged: false},
		},
		TotalCount: 1, UnreadCount: 1, CountsKnown: true,
	}
}

func wantVersionKey(mailboxID, folderID string) string {
	sum := sha256.Sum256([]byte(folderID))
	return "flags.version." + mailboxID + "." + hex.EncodeToString(sum[:16])
}

type fakeProviderBase struct {
	kind   string
	closed atomic.Int64
}

func (p *fakeProviderBase) Kind() string { return p.kind }
func (p *fakeProviderBase) Capabilities(context.Context) (domain.CapabilitySet, error) {
	return domain.CapabilitySet{Provider: p.kind}, nil
}
func (p *fakeProviderBase) ListFolders(context.Context) ([]domain.Folder, error) { return nil, nil }
func (p *fakeProviderBase) CaptureBoundary(context.Context, string) (json.RawMessage, error) {
	return nil, nil
}
func (p *fakeProviderBase) SyncPage(context.Context, domain.SyncPageRequest) (domain.SyncPageResult, error) {
	return domain.SyncPageResult{}, nil
}
func (p *fakeProviderBase) ListFolderPage(context.Context, string, string, int) (domain.MessagePage, error) {
	return domain.MessagePage{}, nil
}
func (p *fakeProviderBase) ListOlder(context.Context, domain.ListOlderQuery) (domain.OlderPage, error) {
	return domain.OlderPage{}, nil
}
func (p *fakeProviderBase) Search(context.Context, domain.SearchQuery) (domain.SearchPage, error) {
	return domain.SearchPage{}, nil
}
func (p *fakeProviderBase) FetchRaw(context.Context, string) ([]byte, error) { return nil, nil }
func (p *fakeProviderBase) FetchAttachment(context.Context, string, string) ([]byte, string, error) {
	return nil, "", nil
}
func (p *fakeProviderBase) Mutate(context.Context, string, domain.Mutation) error { return nil }
func (p *fakeProviderBase) Send(context.Context, domain.OutgoingMessage) (domain.SendResult, error) {
	return domain.SendResult{}, nil
}
func (p *fakeProviderBase) Close() error {
	p.closed.Add(1)
	return nil
}

type plainFakeProvider struct {
	*fakeProviderBase
}

type conditionalFakeProvider struct {
	*fakeProviderBase
	mu     sync.Mutex
	calls  int
	sinces []string
	forces []bool
	hook   func(ctx context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error)
}

func newConditionalFakeProvider() *conditionalFakeProvider {
	return &conditionalFakeProvider{fakeProviderBase: &fakeProviderBase{kind: string(domain.ProviderIMAP)}}
}

func (p *conditionalFakeProvider) FolderFlagSnapshotIfChanged(ctx context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error) {
	p.mu.Lock()
	p.calls++
	p.sinces = append(p.sinces, since)
	p.forces = append(p.forces, force)
	hook := p.hook
	p.mu.Unlock()
	if hook != nil {
		return hook(ctx, folderID, since, force)
	}
	return domain.FolderFlagSnapshot{}, "", false, nil
}

func (p *conditionalFakeProvider) setHook(fn func(ctx context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error)) {
	p.mu.Lock()
	p.hook = fn
	p.mu.Unlock()
}

func (p *conditionalFakeProvider) stats() (int, []string, []bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, append([]string(nil), p.sinces...), append([]bool(nil), p.forces...)
}

type fullFakeProvider struct {
	*fakeProviderBase
	mu    sync.Mutex
	calls int
	hook  func(ctx context.Context, folderID string) (domain.FolderFlagSnapshot, error)
}

func (p *fullFakeProvider) FolderFlagSnapshot(ctx context.Context, folderID string) (domain.FolderFlagSnapshot, error) {
	p.mu.Lock()
	p.calls++
	hook := p.hook
	p.mu.Unlock()
	if hook != nil {
		return hook(ctx, folderID)
	}
	return domain.FolderFlagSnapshot{}, nil
}

func (p *fullFakeProvider) stats() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type bothFakeProvider struct {
	*conditionalFakeProvider
	fullCalls atomic.Int64
}

func (p *bothFakeProvider) FolderFlagSnapshot(context.Context, string) (domain.FolderFlagSnapshot, error) {
	p.fullCalls.Add(1)
	return domain.FolderFlagSnapshot{}, nil
}

type testProviders struct {
	mu        sync.Mutex
	byMailbox map[string]domain.Provider
	opened    int
	err       error
}

func newTestProviders() *testProviders {
	return &testProviders{byMailbox: map[string]domain.Provider{}}
}

func (p *testProviders) set(mailboxID string, prov domain.Provider) {
	p.mu.Lock()
	p.byMailbox[mailboxID] = prov
	p.mu.Unlock()
}

func (p *testProviders) ForMailbox(_ context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opened++
	if p.err != nil {
		return nil, p.err
	}
	prov, ok := p.byMailbox[mb.ID]
	if !ok {
		return nil, errors.New("no fake provider for " + mb.ID)
	}
	return prov, nil
}

func (p *testProviders) openedCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opened
}

func collectEvents(ch <-chan events.Event) []events.Event {
	var out []events.Event
	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func assertChangedOnce(t *testing.T, st domain.Store, mailboxID string) {
	t.Helper()
	ctx := context.Background()
	m1, err := st.Messages().GetMessage(ctx, "m1")
	if err != nil || m1.Unread || !m1.Flagged {
		t.Fatalf("m1 = %+v err=%v, want read and flagged", m1, err)
	}
	m2, err := st.Messages().GetMessage(ctx, "m2")
	if err != nil || !m2.Unread || m2.Flagged {
		t.Fatalf("m2 = %+v err=%v, want unread and unflagged", m2, err)
	}
	inbox, err := st.Folders().GetFolder(ctx, mailboxID, "INBOX")
	if err != nil || !inbox.CountsKnown || inbox.TotalCount != 2 || inbox.UnreadCount != 1 {
		t.Fatalf("inbox = %+v err=%v, want counts 2/1", inbox, err)
	}
	sent, err := st.Folders().GetFolder(ctx, mailboxID, "Sent")
	if err != nil || sent.TotalCount != 5 || sent.UnreadCount != 2 {
		t.Fatalf("sent folder was clobbered: %+v err=%v", sent, err)
	}
}

func assertChangedEvent(t *testing.T, ev events.Event, mailboxID string) {
	t.Helper()
	if ev.Kind != "mailbox-changed" || ev.Data["mailboxId"] != mailboxID || ev.Data["reason"] != "messages-changed" {
		t.Fatalf("event = %+v, want mailbox-changed/messages-changed for %s", ev, mailboxID)
	}
}

func TestRefreshFolderAppliesChangedSnapshotAndEmitsOnce(t *testing.T) {
	ctx := context.Background()
	st, mb := seedRefreshMailbox(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	prov := newConditionalFakeProvider()
	prov.setHook(func(_ context.Context, folderID, _ string, _ bool) (domain.FolderFlagSnapshot, string, bool, error) {
		if folderID != "INBOX" {
			t.Fatalf("snapshot folder = %q, want INBOX", folderID)
		}
		return changedSnapshot(), "v1", true, nil
	})
	providers := newTestProviders()
	providers.set(mb.ID, prov)
	broker := events.New()
	changes, stop := broker.Subscribe()
	defer stop()
	svc := New(Options{Store: st, Providers: providers, Events: broker, Now: func() time.Time { return now }})

	res, err := svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
	if err != nil {
		t.Fatalf("RefreshFolder: %v", err)
	}
	if !res.Changed || res.Version != "v1" {
		t.Fatalf("result = %+v, want changed version v1", res)
	}
	calls, sinces, forces := prov.stats()
	if calls != 1 || len(sinces) != 1 || sinces[0] != "" || !forces[0] {
		t.Fatalf("conditional calls=%d sinces=%v forces=%v, want one full forceless-empty request", calls, sinces, forces)
	}
	if providers.openedCalls() != 1 || prov.closed.Load() != 1 {
		t.Fatalf("opened=%d closed=%d, want 1/1", providers.openedCalls(), prov.closed.Load())
	}
	assertChangedOnce(t, st, mb.ID)
	gotEvents := collectEvents(changes)
	if len(gotEvents) != 1 {
		t.Fatalf("events = %+v, want exactly one messages-changed", gotEvents)
	}
	assertChangedEvent(t, gotEvents[0], mb.ID)
	version, err := st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX"))
	if err != nil || version != "v1" {
		t.Fatalf("stored version = %q err=%v, want v1", version, err)
	}

	// The next call reports the same version without changes: the stale
	// snapshot must not be applied and no event may be emitted.
	prov.setHook(func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error) {
		return staleSnapshot(), "v1", false, nil
	})
	res, err = svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
	if err != nil {
		t.Fatalf("second RefreshFolder: %v", err)
	}
	if res.Changed || res.Version != "v1" {
		t.Fatalf("second result = %+v, want unchanged v1", res)
	}
	calls, sinces, forces = prov.stats()
	if calls != 2 || sinces[1] != "v1" || forces[1] {
		t.Fatalf("second call since=%v force=%v, want v1 and no force", sinces, forces)
	}
	assertChangedOnce(t, st, mb.ID)
	if gotEvents := collectEvents(changes); len(gotEvents) != 0 {
		t.Fatalf("unchanged refresh emitted events: %+v", gotEvents)
	}
	version, err = st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX"))
	if err != nil || version != "v1" {
		t.Fatalf("stored version after unchanged = %q err=%v", version, err)
	}
}

func TestRefreshFolderProviderErrorKeepsVersion(t *testing.T) {
	ctx := context.Background()
	st, mb := seedRefreshMailbox(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	prov := newConditionalFakeProvider()
	prov.setHook(func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error) {
		return changedSnapshot(), "v1", true, nil
	})
	providers := newTestProviders()
	providers.set(mb.ID, prov)
	broker := events.New()
	changes, stop := broker.Subscribe()
	defer stop()
	svc := New(Options{Store: st, Providers: providers, Events: broker, Now: func() time.Time { return now }})

	if _, err := svc.RefreshFolder(ctx, mb.ID, "INBOX", false); err != nil {
		t.Fatalf("initial RefreshFolder: %v", err)
	}
	// Reset local state so a second apply would be observable.
	if err := st.Messages().UpdateFlags(ctx, "m1", true, false); err != nil {
		t.Fatalf("UpdateFlags: %v", err)
	}
	collectEvents(changes)

	boom := errors.New("snapshot timeout")
	prov.setHook(func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error) {
		return changedSnapshot(), "v2", true, boom
	})
	res, err := svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
	if !errors.Is(err, boom) {
		t.Fatalf("RefreshFolder err = %v, want %v", err, boom)
	}
	if res != (Result{}) {
		t.Fatalf("failed result = %+v, want zero", res)
	}
	version, err := st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX"))
	if err != nil || version != "v1" {
		t.Fatalf("stored version after error = %q err=%v, want v1", version, err)
	}
	m1, err := st.Messages().GetMessage(ctx, "m1")
	if err != nil || !m1.Unread || m1.Flagged {
		t.Fatalf("failed provider call mutated flags: %+v err=%v", m1, err)
	}
	if gotEvents := collectEvents(changes); len(gotEvents) != 0 {
		t.Fatalf("failed refresh emitted events: %+v", gotEvents)
	}
}

func TestRefreshFolderFirstProviderErrorStoresNoVersion(t *testing.T) {
	ctx := context.Background()
	st, mb := seedRefreshMailbox(t)
	prov := newConditionalFakeProvider()
	boom := errors.New("imap connect failed")
	prov.setHook(func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error) {
		return domain.FolderFlagSnapshot{}, "v1", false, boom
	})
	providers := newTestProviders()
	providers.set(mb.ID, prov)
	svc := New(Options{Store: st, Providers: providers})

	_, err := svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
	if !errors.Is(err, boom) {
		t.Fatalf("RefreshFolder err = %v, want %v", err, boom)
	}
	if _, err := st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("version stored after error: err=%v", err)
	}
}

func TestRefreshFolderCoalescesConcurrentCalls(t *testing.T) {
	ctx := context.Background()
	st, mb := seedRefreshMailbox(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	prov := newConditionalFakeProvider()
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	prov.setHook(func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error) {
		once.Do(func() { close(entered) })
		<-release
		return changedSnapshot(), "v1", true, nil
	})
	providers := newTestProviders()
	providers.set(mb.ID, prov)
	broker := events.New()
	changes, stop := broker.Subscribe()
	defer stop()
	svc := New(Options{Store: st, Providers: providers, Events: broker, Now: func() time.Time { return now }})

	const callers = 5
	type outcome struct {
		res Result
		err error
	}
	results := make(chan outcome, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
			results <- outcome{res: res, err: err}
		}()
	}
	close(start)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("provider hook never started")
	}
	// Give the other callers time to join the in-flight call.
	time.Sleep(50 * time.Millisecond)
	if calls, _, _ := prov.stats(); calls != 1 {
		t.Fatalf("provider calls while one is blocked = %d, want 1", calls)
	}
	if got := providers.openedCalls(); got != 1 {
		t.Fatalf("provider opened %d times while one is blocked, want 1", got)
	}
	close(release)
	wg.Wait()
	close(results)
	for out := range results {
		if out.err != nil {
			t.Fatalf("coalesced caller error: %v", out.err)
		}
		if !out.res.Changed || out.res.Version != "v1" {
			t.Fatalf("coalesced caller result = %+v, want changed v1", out.res)
		}
	}
	if calls, _, _ := prov.stats(); calls != 1 {
		t.Fatalf("provider calls = %d, want 1", calls)
	}
	if got := providers.openedCalls(); got != 1 {
		t.Fatalf("provider opened %d times, want 1", got)
	}
	if prov.closed.Load() != 1 {
		t.Fatalf("provider closed %d times, want 1", prov.closed.Load())
	}
	assertChangedOnce(t, st, mb.ID)
	gotEvents := collectEvents(changes)
	if len(gotEvents) != 1 {
		t.Fatalf("events = %+v, want exactly one", gotEvents)
	}
	assertChangedEvent(t, gotEvents[0], mb.ID)
	if version, err := st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX")); err != nil || version != "v1" {
		t.Fatalf("stored version = %q err=%v, want v1", version, err)
	}
}

func TestRefreshFolderWaiterCancelDoesNotBreakRunningCall(t *testing.T) {
	ctx := context.Background()
	st, mb := seedRefreshMailbox(t)
	prov := newConditionalFakeProvider()
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	prov.setHook(func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error) {
		once.Do(func() { close(entered) })
		<-release
		return changedSnapshot(), "v1", true, nil
	})
	providers := newTestProviders()
	providers.set(mb.ID, prov)
	svc := New(Options{Store: st, Providers: providers})

	leaderDone := make(chan error, 1)
	go func() {
		res, err := svc.RefreshFolder(context.Background(), mb.ID, "INBOX", false)
		if err == nil && (!res.Changed || res.Version != "v1") {
			err = errors.New("unexpected leader result")
		}
		leaderDone <- err
	}()
	<-entered

	waiterCtx, cancel := context.WithCancel(context.Background())
	waiterDone := make(chan error, 1)
	go func() {
		_, err := svc.RefreshFolder(waiterCtx, mb.ID, "INBOX", false)
		waiterDone <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-waiterDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled waiter did not return")
	}
	if calls, _, _ := prov.stats(); calls != 1 {
		t.Fatalf("provider calls after waiter cancel = %d, want 1", calls)
	}
	close(release)
	select {
	case err := <-leaderDone:
		if err != nil {
			t.Fatalf("leader failed after waiter cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not finish")
	}
	assertChangedOnce(t, st, mb.ID)
	if version, err := st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX")); err != nil || version != "v1" {
		t.Fatalf("stored version = %q err=%v, want v1", version, err)
	}
}

func TestRefreshFolderUnsupportedProviderReturnsZero(t *testing.T) {
	ctx := context.Background()
	st, mb := seedRefreshMailbox(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	prov := &plainFakeProvider{fakeProviderBase: &fakeProviderBase{kind: string(domain.ProviderIMAP)}}
	providers := newTestProviders()
	providers.set(mb.ID, prov)
	broker := events.New()
	changes, stop := broker.Subscribe()
	defer stop()
	svc := New(Options{Store: st, Providers: providers, Events: broker, Now: func() time.Time { return now }})

	res, err := svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
	if err != nil {
		t.Fatalf("RefreshFolder unsupported err = %v, want nil", err)
	}
	if res != (Result{}) {
		t.Fatalf("unsupported result = %+v, want zero", res)
	}
	if gotEvents := collectEvents(changes); len(gotEvents) != 0 {
		t.Fatalf("unsupported provider emitted events: %+v", gotEvents)
	}
	if _, err := st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unsupported provider stored version: err=%v", err)
	}
	m1, err := st.Messages().GetMessage(ctx, "m1")
	if err != nil || !m1.Unread || m1.Flagged {
		t.Fatalf("unsupported provider mutated flags: %+v err=%v", m1, err)
	}
	if prov.closed.Load() != 1 {
		t.Fatalf("provider closed %d times, want 1", prov.closed.Load())
	}
}

func TestRefreshFolderFallsBackToFullSnapshot(t *testing.T) {
	ctx := context.Background()
	st, mb := seedRefreshMailbox(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	prov := &fullFakeProvider{
		fakeProviderBase: &fakeProviderBase{kind: string(domain.ProviderIMAP)},
		hook: func(context.Context, string) (domain.FolderFlagSnapshot, error) {
			return changedSnapshot(), nil
		},
	}
	providers := newTestProviders()
	providers.set(mb.ID, prov)
	broker := events.New()
	changes, stop := broker.Subscribe()
	defer stop()
	svc := New(Options{Store: st, Providers: providers, Events: broker, Now: func() time.Time { return now }})

	res, err := svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
	if err != nil {
		t.Fatalf("RefreshFolder: %v", err)
	}
	if !res.Changed || res.Version != "" {
		t.Fatalf("full snapshot result = %+v, want changed without version", res)
	}
	if prov.stats() != 1 {
		t.Fatalf("full snapshot calls = %d, want 1", prov.stats())
	}
	assertChangedOnce(t, st, mb.ID)
	gotEvents := collectEvents(changes)
	if len(gotEvents) != 1 {
		t.Fatalf("events = %+v, want one", gotEvents)
	}
	assertChangedEvent(t, gotEvents[0], mb.ID)
	if _, err := st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("full snapshotter stored a version: err=%v", err)
	}

	// Reapplying the identical full snapshot is a no-op without an event.
	res, err = svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
	if err != nil {
		t.Fatalf("second RefreshFolder: %v", err)
	}
	if res.Changed || res.Version != "" {
		t.Fatalf("second full snapshot result = %+v, want unchanged", res)
	}
	if prov.stats() != 2 {
		t.Fatalf("full snapshot calls = %d, want 2", prov.stats())
	}
	if gotEvents := collectEvents(changes); len(gotEvents) != 0 {
		t.Fatalf("unchanged full snapshot emitted events: %+v", gotEvents)
	}
}

func TestRefreshFolderPrefersConditionalOverFullSnapshot(t *testing.T) {
	ctx := context.Background()
	st, mb := seedRefreshMailbox(t)
	prov := &bothFakeProvider{conditionalFakeProvider: newConditionalFakeProvider()}
	prov.setHook(func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error) {
		return changedSnapshot(), "v1", true, nil
	})
	providers := newTestProviders()
	providers.set(mb.ID, prov)
	svc := New(Options{Store: st, Providers: providers})

	res, err := svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
	if err != nil {
		t.Fatalf("RefreshFolder: %v", err)
	}
	if !res.Changed || res.Version != "v1" {
		t.Fatalf("result = %+v, want changed v1", res)
	}
	if calls, _, _ := prov.stats(); calls != 1 {
		t.Fatalf("conditional calls = %d, want 1", calls)
	}
	if got := prov.fullCalls.Load(); got != 0 {
		t.Fatalf("full snapshot calls = %d, want 0 when conditional is supported", got)
	}
}

func TestRefreshFolderWithProviderUsesCallerOwnedProvider(t *testing.T) {
	ctx := context.Background()
	st, mb := seedRefreshMailbox(t)
	prov := newConditionalFakeProvider()
	prov.setHook(func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error) {
		return changedSnapshot(), "v1", true, nil
	})
	broker := events.New()
	changes, stop := broker.Subscribe()
	defer stop()
	svc := New(Options{Store: st, Events: broker})

	res, err := svc.RefreshFolderWithProvider(ctx, mb, prov, "INBOX", false)
	if err != nil {
		t.Fatalf("RefreshFolderWithProvider: %v", err)
	}
	if !res.Changed || res.Version != "v1" {
		t.Fatalf("result = %+v, want changed v1", res)
	}
	if prov.closed.Load() != 0 {
		t.Fatalf("caller-owned provider was closed by service")
	}
	if version, err := st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX")); err != nil || version != "v1" {
		t.Fatalf("stored version = %q err=%v, want v1", version, err)
	}
	_ = prov.Close()
	if prov.closed.Load() != 1 {
		t.Fatalf("caller close count = %d, want 1", prov.closed.Load())
	}
	gotEvents := collectEvents(changes)
	if len(gotEvents) != 1 {
		t.Fatalf("events = %+v, want one", gotEvents)
	}
	assertChangedEvent(t, gotEvents[0], mb.ID)

	if _, err := svc.RefreshFolderWithProvider(ctx, nil, prov, "INBOX", false); err == nil {
		t.Fatal("nil mailbox accepted")
	}
}
