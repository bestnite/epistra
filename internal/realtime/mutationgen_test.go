package realtime

import (
	"context"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/mutationgen"
	"mail/internal/store"
)

type staticRealtimeProviders struct{ p domain.Provider }

func (s staticRealtimeProviders) ForMailbox(context.Context, *domain.Mailbox) (domain.Provider, error) {
	return s.p, nil
}

type hookedFlagProvider struct {
	*flagTestProvider
	fetchHook func()
}

func (p *hookedFlagProvider) FetchMessageFlagState(ctx context.Context, providerID string) (domain.MessageFlagState, bool, error) {
	if p.fetchHook != nil {
		p.fetchHook()
	}
	return p.flagTestProvider.FetchMessageFlagState(ctx, providerID)
}

type hookedCountFlagProvider struct {
	*hookedFlagProvider
	countsHook func()
	folders    []domain.Folder
}

func (p *hookedCountFlagProvider) FolderCounts(context.Context) ([]domain.Folder, error) {
	if p.countsHook != nil {
		p.countsHook()
	}
	return p.folders, nil
}

func seedGraphMessageStore(t *testing.T, now time.Time) (*store.Store, *domain.Mailbox) {
	t.Helper()
	st := openRealtimeTestStore(t)
	ctx := context.Background()
	mb := &domain.Mailbox{ID: "mbg", Name: "Graph", Provider: domain.ProviderGraph, Email: "g@example.test", State: domain.MailboxActive, CreatedAt: now}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	if err := st.Folders().ReplaceFolders(ctx, mb.ID, []domain.Folder{
		{ID: "f1", MailboxID: mb.ID, ProviderID: "F1", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true, TotalCount: 2, UnreadCount: 1},
	}); err != nil {
		t.Fatalf("ReplaceFolders: %v", err)
	}
	if err := st.Messages().UpsertMessage(ctx, &domain.MessageMeta{
		ID: "m1", MailboxID: mb.ID, ProviderID: "gmsg1", FolderIDs: []string{"F1"},
		Subject: "hello", ReceivedAt: now, CachedAt: now, Unread: true,
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	return st, mb
}

func TestRefreshGraphMessageFlagsSkipsStaleFetchAndHintsInbox(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	st, mb := seedGraphMessageStore(t, now)
	base := &flagTestProvider{
		flagState: domain.MessageFlagState{ProviderID: "gmsg1", FolderID: "F1", Unread: false, Flagged: true},
		flagFound: true,
	}
	prov := &hookedFlagProvider{flagTestProvider: base}
	hints := make(chan string, 4)
	broker := events.New()
	evCh, stop := broker.Subscribe()
	defer stop()
	svc := New(Options{
		Store: st, Providers: staticRealtimeProviders{p: prov}, Events: broker, Now: func() time.Time { return now },
		HintInbox: func(mailboxID string) { hints <- mailboxID },
	})
	prov.fetchHook = func() {
		if err := mutationgen.Bump(ctx, st, mb.ID); err != nil {
			t.Fatalf("Bump: %v", err)
		}
	}
	svc.refreshGraphMessageFlags(ctx, mb.ID, "gmsg1")
	got, err := st.Messages().GetMessage(ctx, "m1")
	if err != nil || !got.Unread || got.Flagged {
		t.Fatalf("stale fetch overwrote message: %+v err=%v", got, err)
	}
	select {
	case id := <-hints:
		if id != mb.ID {
			t.Fatalf("hinted mailbox = %q, want %q", id, mb.ID)
		}
	default:
		t.Fatal("stale fetch did not hint inbox recalibration")
	}
	select {
	case ev := <-evCh:
		if ev.Kind == "mailbox-changed" {
			t.Fatalf("stale fetch emitted change: %+v", ev)
		}
	default:
	}

	prov.fetchHook = nil
	svc.refreshGraphMessageFlags(ctx, mb.ID, "gmsg1")
	got, err = st.Messages().GetMessage(ctx, "m1")
	if err != nil || got.Unread || !got.Flagged {
		t.Fatalf("fresh fetch not applied: %+v err=%v", got, err)
	}
	select {
	case ev := <-evCh:
		if ev.Kind != "mailbox-changed" || ev.Data["reason"] != "messages-changed" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	default:
		t.Fatal("fresh fetch did not emit messages-changed")
	}
}

func TestRefreshGraphMessageFlagsSkipsStaleFolderCounts(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	st, mb := seedGraphMessageStore(t, now)
	base := &flagTestProvider{
		flagState: domain.MessageFlagState{ProviderID: "gmsg1", FolderID: "F1", Unread: false, Flagged: true},
		flagFound: true,
	}
	prov := &hookedCountFlagProvider{
		hookedFlagProvider: &hookedFlagProvider{flagTestProvider: base},
		folders:            []domain.Folder{{ProviderID: "F1", CountsKnown: true, TotalCount: 9, UnreadCount: 7}},
	}
	hints := make(chan string, 4)
	broker := events.New()
	svc := New(Options{
		Store: st, Providers: staticRealtimeProviders{p: prov}, Events: broker, Now: func() time.Time { return now },
		HintInbox: func(mailboxID string) { hints <- mailboxID },
	})
	prov.countsHook = func() {
		if err := mutationgen.Bump(ctx, st, mb.ID); err != nil {
			t.Fatalf("Bump: %v", err)
		}
	}
	svc.refreshGraphMessageFlags(ctx, mb.ID, "gmsg1")
	got, err := st.Messages().GetMessage(ctx, "m1")
	if err != nil || got.Unread {
		t.Fatalf("fresh flag state not applied: %+v err=%v", got, err)
	}
	folder, _ := st.Folders().GetFolder(ctx, mb.ID, "F1")
	if folder.TotalCount != 2 || folder.UnreadCount != 1 {
		t.Fatalf("stale folder counts overwrote local folder: %+v", folder)
	}
	select {
	case id := <-hints:
		if id != mb.ID {
			t.Fatalf("hinted mailbox = %q, want %q", id, mb.ID)
		}
	default:
		t.Fatal("stale folder counts did not hint inbox recalibration")
	}
}
