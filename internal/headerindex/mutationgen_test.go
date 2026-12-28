package headerindex

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/mutationgen"
)

type staticProviders struct{ p domain.Provider }

func (p staticProviders) ForMailbox(context.Context, *domain.Mailbox) (domain.Provider, error) {
	return p.p, nil
}

type hookTestProvider struct {
	*testProvider
	syncHook func(context.Context, domain.SyncPageRequest) (domain.SyncPageResult, error)
}

func (p *hookTestProvider) SyncPage(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	if p.syncHook != nil {
		return p.syncHook(ctx, req)
	}
	return p.testProvider.SyncPage(ctx, req)
}

type hookCountProvider struct {
	*testProvider
	hook func()
}

func (p *hookCountProvider) FolderCounts(ctx context.Context) ([]domain.Folder, error) {
	if p.hook != nil {
		p.hook()
	}
	return p.testProvider.FolderCounts(ctx)
}

func TestIMAPIncrementalStaleFlagSnapshotKeepsOldVersion(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_h", Name: "H", Provider: domain.ProviderIMAP, Email: "h@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_h", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true, TotalCount: 1, UnreadCount: 1},
	)
	m1 := headerMeta("mb_h", "p1", "INBOX", "one", "From: a@example.com\r\nSubject: one\r\n\r\n", now.Add(-time.Hour))
	m1.Unread = true
	prov := &testProvider{pages: map[string][]domain.SyncPageResult{
		"INBOX|baseline":    {{Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: m1}}, Done: true, CompletedCursor: json.RawMessage(`{"cursor":"base"}`)}},
		"INBOX|incremental": {{Done: true, CompletedCursor: json.RawMessage(`{"cursor":"inc1"}`)}},
	}}
	broker := events.New()
	changes, stop := broker.Subscribe()
	defer stop()
	svc := New(Options{Store: st, Providers: testProviders{p: prov}, Settings: testSettings{minutes: 30}, Events: broker, Now: func() time.Time { return now }})
	if !svc.stepMailbox(ctx, mb) || !svc.stepMailbox(ctx, mb) {
		t.Fatal("baseline steps did no work")
	}
	drain(changes)
	flagCalls := 0
	prov.flagSnapshotIfChanged = func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error) {
		flagCalls++
		if flagCalls == 1 {
			if err := mutationgen.Bump(ctx, st, mb.ID); err != nil {
				t.Fatalf("Bump: %v", err)
			}
		}
		return domain.FolderFlagSnapshot{
			Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: false, Flagged: true}},
			TotalCount:  1,
			UnreadCount: 0,
			CountsKnown: true,
		}, "v1", true, nil
	}
	now = now.Add(31 * time.Minute)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("stale incremental step did no work")
	}
	got, err := st.Messages().GetMessage(ctx, m1.ID)
	if err != nil || !got.Unread || got.Flagged {
		t.Fatalf("stale flag snapshot overwrote message: %+v err=%v", got, err)
	}
	state, _ := svc.loadState(ctx, "mb_h")
	if state.Folders[0].FlagVersion != "" {
		t.Fatalf("stale flag snapshot advanced FlagVersion to %q", state.Folders[0].FlagVersion)
	}
	for _, ev := range drainEvents(changes) {
		if ev.Kind == "mailbox-changed" && ev.Data["reason"] == "messages-changed" {
			t.Fatalf("stale flag snapshot emitted change event: %+v", ev)
		}
	}

	now = now.Add(31 * time.Minute)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("fresh incremental step did no work")
	}
	got, err = st.Messages().GetMessage(ctx, m1.ID)
	if err != nil || got.Unread || !got.Flagged {
		t.Fatalf("fresh flag snapshot not applied: %+v err=%v", got, err)
	}
	state, _ = svc.loadState(ctx, "mb_h")
	if state.Folders[0].FlagVersion != "v1" {
		t.Fatalf("stored FlagVersion = %q, want v1", state.Folders[0].FlagVersion)
	}
}

func TestHeaderIndexRefreshFolderCountsSkipsStaleCounts(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_h", Name: "H", Provider: domain.ProviderIMAP, Email: "h@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_h", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true, TotalCount: 2, UnreadCount: 1},
	)
	base := &testProvider{folderCounts: []domain.Folder{{ProviderID: "INBOX", CountsKnown: true, TotalCount: 7, UnreadCount: 4}}}
	prov := &hookCountProvider{testProvider: base, hook: func() {
		if err := mutationgen.Bump(ctx, st, mb.ID); err != nil {
			t.Fatalf("Bump: %v", err)
		}
	}}
	svc := New(Options{Store: st, Providers: testProviders{p: base}, Settings: testSettings{minutes: 30}, Now: func() time.Time { return now }})
	if changed := svc.refreshFolderCounts(ctx, mb, prov, now); changed {
		t.Fatal("stale folder counts reported a change")
	}
	inbox, _ := st.Folders().GetFolder(ctx, mb.ID, "INBOX")
	if inbox.TotalCount != 2 || inbox.UnreadCount != 1 {
		t.Fatalf("stale folder counts overwrote local counts: %+v", inbox)
	}
	prov.hook = nil
	if changed := svc.refreshFolderCounts(ctx, mb, prov, now); !changed {
		t.Fatal("fresh folder counts did not apply")
	}
	inbox, _ = st.Folders().GetFolder(ctx, mb.ID, "INBOX")
	if inbox.TotalCount != 7 || inbox.UnreadCount != 4 {
		t.Fatalf("fresh folder counts not applied: %+v", inbox)
	}
}

func TestHeaderIndexIncrementalStaleGenerationSkipsEventsAndCursor(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_h", Name: "H", Provider: domain.ProviderIMAP, Email: "h@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_h", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox},
	)
	m1 := headerMeta("mb_h", "p1", "INBOX", "one", "From: a@example.com\r\nSubject: one\r\n\r\n", now.Add(-time.Hour))
	m1.Unread = true
	base := &testProvider{pages: map[string][]domain.SyncPageResult{
		"INBOX|baseline": {{Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: m1}}, Done: true, CompletedCursor: json.RawMessage(`{"cursor":"base"}`)}},
	}}
	prov := &hookTestProvider{testProvider: base}
	svc := New(Options{Store: st, Providers: staticProviders{p: prov}, Settings: testSettings{minutes: 30}, Now: func() time.Time { return now }})
	if !svc.stepMailbox(ctx, mb) || !svc.stepMailbox(ctx, mb) {
		t.Fatal("baseline steps did no work")
	}
	calls := 0
	prov.syncHook = func(_ context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if req.Baseline {
			return base.SyncPage(context.Background(), req)
		}
		calls++
		if calls == 1 {
			if err := mutationgen.Bump(ctx, st, mb.ID); err != nil {
				t.Fatalf("Bump: %v", err)
			}
		}
		updated := headerMeta("mb_h", "p1", "INBOX", "one", "From: a@example.com\r\nSubject: one\r\n\r\n", now.Add(-time.Hour))
		updated.Unread = false
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{{Kind: domain.SyncEventUpdate, Message: updated}},
			Done:   true, CompletedCursor: json.RawMessage(`{"cursor":"inc2"}`),
		}, nil
	}
	now = now.Add(31 * time.Minute)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("stale incremental step did no work")
	}
	got, err := st.Messages().GetMessage(ctx, m1.ID)
	if err != nil || !got.Unread {
		t.Fatalf("stale event overwrote message: %+v err=%v", got, err)
	}
	state, _ := svc.loadState(ctx, "mb_h")
	if state.Folders[0].Cursor != `{"cursor":"base"}` {
		t.Fatalf("stale page advanced cursor to %q", state.Folders[0].Cursor)
	}
	if state.Folders[0].LastError != "stale_generation" {
		t.Fatalf("LastError = %q, want stale_generation", state.Folders[0].LastError)
	}
	now = now.Add(2 * time.Second)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("retry incremental step did no work")
	}
	got, err = st.Messages().GetMessage(ctx, m1.ID)
	if err != nil || got.Unread {
		t.Fatalf("retry event not applied: %+v err=%v", got, err)
	}
	state, _ = svc.loadState(ctx, "mb_h")
	if state.Folders[0].Cursor != `{"cursor":"inc2"}` {
		t.Fatalf("retry cursor = %q", state.Folders[0].Cursor)
	}
}

func drainEvents[T any](ch <-chan T) []T {
	n := 0
	var out []T
	for {
		select {
		case ev := <-ch:
			n++
			out = append(out, ev)
		default:
			_ = n
			return out
		}
	}
}
