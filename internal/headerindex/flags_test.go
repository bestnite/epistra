package headerindex

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
)

func TestIMAPIncrementalAppliesFlagSnapshotAndEmitsChange(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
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
	if !svc.FolderComplete(ctx, "mb_h", "INBOX") {
		t.Fatal("baseline not complete")
	}
	drain(changes)
	prov.flagSnapshot = domain.FolderFlagSnapshot{
		Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: false, Flagged: true}},
		TotalCount:  1,
		UnreadCount: 0,
		CountsKnown: true,
	}
	now = now.Add(31 * time.Minute)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("incremental step did no work")
	}
	if prov.flagSnapshotCalls != 1 {
		t.Fatalf("flag snapshot calls = %d, want 1", prov.flagSnapshotCalls)
	}
	got, err := st.Messages().GetMessage(ctx, m1.ID)
	if err != nil || got.Unread || !got.Flagged {
		t.Fatalf("message flags = %+v err=%v", got, err)
	}
	folder, _ := st.Folders().GetFolder(ctx, "mb_h", "INBOX")
	if !folder.CountsKnown || folder.TotalCount != 1 || folder.UnreadCount != 0 {
		t.Fatalf("folder counts = %+v", folder)
	}
	select {
	case ev := <-changes:
		if ev.Kind != "mailbox-changed" || ev.Data["reason"] != "messages-changed" || ev.Data["mailboxId"] != "mb_h" {
			t.Fatalf("event = %+v", ev)
		}
	default:
		t.Fatal("messages-changed was not emitted after committed flag change")
	}
}

func TestIMAPIncrementalFlagFailureDoesNotBlockCursor(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_h", Name: "H", Provider: domain.ProviderIMAP, Email: "h@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_h", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox},
	)
	m1 := headerMeta("mb_h", "p1", "INBOX", "one", "From: a@example.com\r\nSubject: one\r\n\r\n", now.Add(-time.Hour))
	m1.Unread = true
	prov := &testProvider{pages: map[string][]domain.SyncPageResult{
		"INBOX|baseline":    {{Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: m1}}, Done: true, CompletedCursor: json.RawMessage(`{"cursor":"base"}`)}},
		"INBOX|incremental": {{Done: true, CompletedCursor: json.RawMessage(`{"cursor":"inc1"}`)}},
	}}
	svc := New(Options{Store: st, Providers: testProviders{p: prov}, Settings: testSettings{minutes: 30}, Now: func() time.Time { return now }})
	if !svc.stepMailbox(ctx, mb) || !svc.stepMailbox(ctx, mb) {
		t.Fatal("baseline steps did no work")
	}
	prov.flagSnapshotErr = context.DeadlineExceeded
	now = now.Add(31 * time.Minute)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("incremental step did no work")
	}
	state, err := svc.loadState(ctx, "mb_h")
	if err != nil || state == nil {
		t.Fatalf("loadState: %v", err)
	}
	if state.Folders[0].Cursor != `{"cursor":"inc1"}` {
		t.Fatalf("cursor did not advance after flag failure: %+v", state.Folders[0])
	}
	got, _ := st.Messages().GetMessage(ctx, m1.ID)
	if !got.Unread {
		t.Fatal("failed flag snapshot changed local state")
	}
}

func TestGraphHintRunsInboxDeltaBeforePeriodicCheck(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_g", Name: "G", Provider: domain.ProviderGraph, Email: "g@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_g", ProviderID: "graph_inbox", Name: "Inbox", Role: domain.FolderInbox},
	)
	m1 := headerMeta("mb_g", "g1", "graph_inbox", "one", "From: a@example.com\r\nSubject: one\r\n\r\n", now.Add(-time.Hour))
	m1.Unread = true
	m2 := *m1
	m2.Unread = false
	prov := &testProvider{pages: map[string][]domain.SyncPageResult{
		"graph_inbox|baseline":    {{Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: m1}}, Done: true, CompletedCursor: json.RawMessage(`{"delta":"base"}`)}},
		"graph_inbox|incremental": {{Events: []domain.SyncEvent{{Kind: domain.SyncEventUpdate, Message: &m2}}, Done: true, CompletedCursor: json.RawMessage(`{"delta":"next"}`)}},
	}}
	svc := New(Options{Store: st, Providers: testProviders{p: prov}, Settings: testSettings{minutes: 30}, Now: func() time.Time { return now }})
	if !svc.stepMailbox(ctx, mb) || !svc.stepMailbox(ctx, mb) {
		t.Fatal("baseline steps did no work")
	}
	// Normal cadence would wait 30 minutes.
	if svc.stepMailbox(ctx, mb) {
		t.Fatal("unexpected step before interval")
	}
	svc.HintInbox("mb_g")
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("hinted Inbox delta did not run")
	}
	got, err := st.Messages().GetMessage(ctx, m1.ID)
	if err != nil || got.Unread {
		t.Fatalf("delta flag change not applied: %+v err=%v", got, err)
	}
	if svc.stepMailbox(ctx, mb) {
		t.Fatal("hint was not cleared after use")
	}
}

func TestBaselineFailureRetriesWithBackoff(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_h", Name: "H", Provider: domain.ProviderIMAP, Email: "h@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_h", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox},
	)
	m1 := headerMeta("mb_h", "p1", "INBOX", "one", "From: a@example.com\r\nSubject: one\r\n\r\n", now.Add(-time.Hour))
	prov := &testProvider{
		captureErr: errors.New("temporary"),
		pages: map[string][]domain.SyncPageResult{
			"INBOX|baseline": {{Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: m1}}, Done: true, CompletedCursor: json.RawMessage(`{"cursor":"base"}`)}},
		},
	}
	svc := New(Options{Store: st, Providers: testProviders{p: prov}, Settings: testSettings{minutes: 30}, Now: func() time.Time { return now }})
	if !svc.stepMailbox(ctx, mb) || !svc.stepMailbox(ctx, mb) {
		t.Fatal("initial + failed baseline steps did no work")
	}
	state, _ := svc.loadState(ctx, "mb_h")
	f := state.Folders[0]
	if f.Status != "failed" || f.LastError != "unavailable" || f.RetryCount != 1 || !f.NextCheckAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("failed folder = %+v", f)
	}
	if svc.stepMailbox(ctx, mb) {
		t.Fatal("failed folder retried before backoff")
	}
	prov.captureErr = nil
	now = now.Add(2 * time.Minute)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("failed folder did not retry after backoff")
	}
	if !svc.FolderComplete(ctx, "mb_h", "INBOX") {
		t.Fatal("baseline did not complete after retry")
	}
	state, _ = svc.loadState(ctx, "mb_h")
	if state.Folders[0].RetryCount != 0 || state.Status != "complete" {
		t.Fatalf("recovered state = %+v", state.Folders[0])
	}
}

func drain[T any](ch <-chan T) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}
