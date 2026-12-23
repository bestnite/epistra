package realtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/flagsrefresh"
	"mail/internal/store"
	"mail/internal/viewstate"
)

type flagTestProvider struct {
	domain.Provider
	mu            sync.Mutex
	watchCalls    map[string]int
	snapshotCalls int
	snapshot      domain.FolderFlagSnapshot
	version       string
	fetchCalls    int
	flagState     domain.MessageFlagState
	flagFound     bool
}

func (p *flagTestProvider) Kind() string { return "imap" }
func (p *flagTestProvider) Close() error { return nil }
func (p *flagTestProvider) WatchInbox(ctx context.Context, notify func()) error {
	return p.WatchFolder(ctx, "INBOX", notify)
}
func (p *flagTestProvider) WatchFolder(ctx context.Context, folder string, notify func()) error {
	p.mu.Lock()
	if p.watchCalls == nil {
		p.watchCalls = map[string]int{}
	}
	p.watchCalls[folder]++
	p.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}
func (p *flagTestProvider) FolderFlagSnapshotIfChanged(ctx context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.snapshotCalls++
	if !force && since != "" && since == p.version {
		return domain.FolderFlagSnapshot{}, p.version, false, nil
	}
	return p.snapshot, p.version, true, nil
}
func (p *flagTestProvider) FetchMessageFlagState(ctx context.Context, providerID string) (domain.MessageFlagState, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fetchCalls++
	return p.flagState, p.flagFound, nil
}
func (p *flagTestProvider) watchCount(folder string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.watchCalls[folder]
}
func (p *flagTestProvider) calls() (snapshots, fetches int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.snapshotCalls, p.fetchCalls
}

type flagProviders struct{ p *flagTestProvider }

func (s flagProviders) ForMailbox(context.Context, *domain.Mailbox) (domain.Provider, error) {
	return s.p, nil
}

func openRealtimeTestStore(t *testing.T) *store.Store {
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

func TestActiveFolderViewRefreshesFlagsAndWatchesHotFolder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := openRealtimeTestStore(t)
	now := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb1", Name: "M1", Provider: domain.ProviderIMAP, Email: "m@example.test", State: domain.MailboxActive, CreatedAt: now}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	if err := st.Folders().ReplaceFolders(ctx, mb.ID, []domain.Folder{
		{ID: "f_inbox", MailboxID: mb.ID, ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox},
		{ID: "f_archive", MailboxID: mb.ID, ProviderID: "Archive", Name: "Archive", Role: domain.FolderArchive},
	}); err != nil {
		t.Fatalf("ReplaceFolders: %v", err)
	}
	if err := st.Messages().UpsertMessage(ctx, &domain.MessageMeta{
		ID: "m1", MailboxID: mb.ID, ProviderID: "p1", FolderIDs: []string{"Archive"},
		Subject: "hello", ReceivedAt: now, CachedAt: now, Unread: true,
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	prov := &flagTestProvider{
		snapshot: domain.FolderFlagSnapshot{
			Flags: []domain.MessageFlagState{{ProviderID: "p1", Unread: false, Flagged: false}},
		},
		version:   "v1",
		flagState: domain.MessageFlagState{ProviderID: "p1", FolderID: "Archive", Unread: false},
		flagFound: true,
	}
	broker := events.New()
	evCh, stop := broker.Subscribe()
	defer stop()
	views := viewstate.New(90*time.Second, nil)
	flags := flagsrefresh.New(flagsrefresh.Options{Store: st, Providers: flagProviders{p: prov}, Events: broker})
	svc := New(Options{
		Store:     st,
		Providers: flagProviders{p: prov},
		Events:    broker,
		Flags:     flags,
		Views:     views,
		Now:       func() time.Time { return now },
	})
	if err := views.Put("tab1", viewstate.ScopeFolder, mb.ID, "f_archive"); err != nil {
		t.Fatalf("view Put: %v", err)
	}
	svc.reconcile(ctx)

	select {
	case ev := <-evCh:
		if ev.Kind != "mailbox-changed" || ev.Data["reason"] != "messages-changed" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("active folder open did not emit messages-changed")
	}
	got, err := st.Messages().GetMessage(ctx, "m1")
	if err != nil || got == nil {
		t.Fatalf("GetMessage: %+v, %v", got, err)
	}
	if got.Unread {
		t.Fatal("archive message flag was not refreshed on view open")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && (prov.watchCount("INBOX") == 0 || prov.watchCount("Archive") == 0) {
		time.Sleep(5 * time.Millisecond)
	}
	if prov.watchCount("INBOX") != 1 || prov.watchCount("Archive") != 1 {
		t.Fatalf("watch calls inbox=%d archive=%d", prov.watchCount("INBOX"), prov.watchCount("Archive"))
	}
	// A heartbeat for the same view must not repeat the open refresh or start
	// another watcher.
	before, _ := prov.calls()
	svc.reconcile(ctx)
	time.Sleep(50 * time.Millisecond)
	after, _ := prov.calls()
	if after != before {
		t.Fatalf("heartbeat repeated open refresh: calls %d -> %d", before, after)
	}
	if prov.watchCount("Archive") != 1 {
		t.Fatalf("heartbeat started another archive watcher: %d", prov.watchCount("Archive"))
	}
	cancel()
	svc.wg.Wait()
}

func TestGraphUpdatedNotificationRefreshesSingleMessageFlags(t *testing.T) {
	ctx := context.Background()
	st := openRealtimeTestStore(t)
	now := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mbg", Name: "Graph", Provider: domain.ProviderGraph, Email: "g@example.test", State: domain.MailboxActive, CreatedAt: now}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	if err := st.Folders().ReplaceFolders(ctx, mb.ID, []domain.Folder{
		{ID: "f_inbox", MailboxID: mb.ID, ProviderID: "F1", Name: "Inbox", Role: domain.FolderInbox},
	}); err != nil {
		t.Fatalf("ReplaceFolders: %v", err)
	}
	if err := st.Messages().UpsertMessage(ctx, &domain.MessageMeta{
		ID: "m1", MailboxID: mb.ID, ProviderID: "gmsg1", FolderIDs: []string{"F1"},
		Subject: "hello", ReceivedAt: now, CachedAt: now, Unread: true,
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	prov := &flagTestProvider{
		flagState: domain.MessageFlagState{ProviderID: "gmsg1", FolderID: "F1", Unread: false, Flagged: true},
		flagFound: true,
	}
	broker := events.New()
	evCh, stop := broker.Subscribe()
	defer stop()
	clientState := "plain-client-state"
	sum := sha256.Sum256([]byte(clientState))
	state := graphSubscriptionState{
		Version: graphSubscriptionVersion, SubscriptionID: "sub1",
		ClientState: hex.EncodeToString(sum[:]), Expiration: now.Add(24 * time.Hour), Status: "active",
	}
	raw, _ := json.Marshal(state)
	if err := st.Meta().Set(ctx, "realtime.graph.mbg", string(raw)); err != nil {
		t.Fatalf("seed graph state: %v", err)
	}
	svc := New(Options{Store: st, Providers: flagProviders{p: prov}, Events: broker, Now: func() time.Time { return now }})
	svc.HandleGraphEvents(ctx, []GraphEvent{{
		SubscriptionID: "sub1", ClientState: clientState, ChangeType: "updated",
		Resource: "Users/u-1/Messages/gmsg1",
	}})
	select {
	case ev := <-evCh:
		if ev.Kind != "mailbox-changed" || ev.Data["reason"] != "messages-changed" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("graph updated event did not emit messages-changed")
	}
	got, err := st.Messages().GetMessage(ctx, "m1")
	if err != nil || got == nil {
		t.Fatalf("GetMessage: %+v, %v", got, err)
	}
	if got.Unread || !got.Flagged {
		t.Fatalf("graph message flags = unread=%v flagged=%v, want false,true", got.Unread, got.Flagged)
	}
	if _, fetches := prov.calls(); fetches != 1 {
		t.Fatalf("FetchMessageFlagState calls = %d, want 1", fetches)
	}
}

func TestUnifiedInboxViewRefreshesEveryImapInbox(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := openRealtimeTestStore(t)
	now := time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC)
	for _, mb := range []*domain.Mailbox{
		{ID: "mb1", Name: "M1", Provider: domain.ProviderIMAP, Email: "m1@example.test", State: domain.MailboxActive, CreatedAt: now},
		{ID: "mb2", Name: "M2", Provider: domain.ProviderIMAP, Email: "m2@example.test", State: domain.MailboxActive, CreatedAt: now},
	} {
		if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
			t.Fatalf("CreateMailbox: %v", err)
		}
		if err := st.Folders().ReplaceFolders(ctx, mb.ID, []domain.Folder{
			{ID: "f_inbox_" + mb.ID, MailboxID: mb.ID, ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox},
		}); err != nil {
			t.Fatalf("ReplaceFolders: %v", err)
		}
		if err := st.Messages().UpsertMessage(ctx, &domain.MessageMeta{
			ID: "m_" + mb.ID, MailboxID: mb.ID, ProviderID: "p_" + mb.ID, FolderIDs: []string{"INBOX"},
			Subject: "hello", ReceivedAt: now, CachedAt: now, Unread: true,
		}); err != nil {
			t.Fatalf("UpsertMessage: %v", err)
		}
	}
	prov := &flagTestProvider{
		snapshot: domain.FolderFlagSnapshot{
			Flags: []domain.MessageFlagState{
				{ProviderID: "p_mb1", Unread: false},
				{ProviderID: "p_mb2", Unread: false},
			},
		},
		version: "v1",
	}
	broker := events.New()
	evCh, stop := broker.Subscribe()
	defer stop()
	views := viewstate.New(90*time.Second, nil)
	flags := flagsrefresh.New(flagsrefresh.Options{Store: st, Providers: flagProviders{p: prov}, Events: broker})
	svc := New(Options{
		Store: st, Providers: flagProviders{p: prov}, Events: broker, Flags: flags, Views: views,
		Now: func() time.Time { return now },
	})
	if err := views.Put("tab-unified", viewstate.ScopeUnifiedInbox, "", ""); err != nil {
		t.Fatalf("view Put: %v", err)
	}
	svc.reconcile(ctx)
	deadline := time.After(2 * time.Second)
	seen := map[string]bool{}
	// Each mailbox refresh emits once for its own mailbox.
	for len(seen) < 2 {
		select {
		case ev := <-evCh:
			if ev.Kind == "mailbox-changed" && ev.Data["reason"] == "messages-changed" {
				if id, ok := ev.Data["mailboxId"].(string); ok {
					seen[id] = true
				}
			}
		case <-deadline:
			t.Fatalf("unified inbox refresh events = %v, want both mailboxes", seen)
		}
	}
	if !seen["mb1"] || !seen["mb2"] {
		t.Fatalf("unified inbox refresh events = %v, want mb1 and mb2", seen)
	}
	for _, id := range []string{"m_mb1", "m_mb2"} {
		got, err := st.Messages().GetMessage(ctx, id)
		if err != nil || got == nil || got.Unread {
			t.Fatalf("message %s not refreshed: %+v, %v", id, got, err)
		}
	}
	// Unified inbox must not create a separate hot-folder watcher beyond the
	// always-on INBOX watchers.
	deadlineWait := time.Now().Add(time.Second)
	for time.Now().Before(deadlineWait) && (prov.watchCount("INBOX") < 2) {
		time.Sleep(5 * time.Millisecond)
	}
	if prov.watchCount("INBOX") != 2 {
		t.Fatalf("INBOX watcher calls = %d, want 2", prov.watchCount("INBOX"))
	}
	cancel()
	svc.wg.Wait()
}

func TestGraphMessageIDFromResource(t *testing.T) {
	cases := map[string]string{
		"Users/u-1/Messages/gmsg1":                        "gmsg1",
		"users/u-1/mailFolders('inbox')/messages/AAMk%3D": "AAMk=",
		"": "",
		"Users/u-1/MailFolders('inbox')/Messages/gmsg1/foo": "gmsg1",
	}
	for in, want := range cases {
		if got := graphMessageIDFromResource(in); got != want {
			t.Errorf("graphMessageIDFromResource(%q) = %q, want %q", in, got, want)
		}
	}
}
