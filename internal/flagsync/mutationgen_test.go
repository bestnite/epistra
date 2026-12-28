package flagsync

import (
	"context"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/mutationgen"
)

func seedGenerationTestStore(t *testing.T) (domain.Store, *domain.Mailbox, time.Time) {
	t.Helper()
	ctx := context.Background()
	st := openTestStore(t)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb1", Name: "M", Provider: domain.ProviderIMAP, Email: "m@example.test", State: domain.MailboxActive, CreatedAt: now}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	if err := st.Folders().ReplaceFolders(ctx, mb.ID, []domain.Folder{
		{ID: "f_inbox", MailboxID: mb.ID, ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true, TotalCount: 2, UnreadCount: 1},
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
	return st, mb, now
}

func TestApplyIfCurrentSkipsSnapshotAfterMutationGenerationBump(t *testing.T) {
	ctx := context.Background()
	st, mb, now := seedGenerationTestStore(t)
	gen, err := mutationgen.Read(ctx, st, mb.ID)
	if err != nil {
		t.Fatalf("Read generation: %v", err)
	}
	if err := mutationgen.Bump(ctx, st, mb.ID); err != nil {
		t.Fatalf("Bump generation: %v", err)
	}
	snapshot := domain.FolderFlagSnapshot{
		Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: false, Flagged: true}},
		TotalCount:  9,
		UnreadCount: 8,
		CountsKnown: true,
	}
	applier := Applier{Store: st, Now: func() time.Time { return now }}
	res, current, err := applier.ApplyIfCurrent(ctx, mb.ID, "INBOX", snapshot, gen)
	if err != nil {
		t.Fatalf("ApplyIfCurrent: %v", err)
	}
	if current || res.Changed {
		t.Fatalf("stale snapshot result = %+v current=%v, want skipped", res, current)
	}
	m1, err := st.Messages().GetMessage(ctx, "m1")
	if err != nil || !m1.Unread || m1.Flagged {
		t.Fatalf("stale snapshot overwrote message flags: %+v err=%v", m1, err)
	}
	inbox, _ := st.Folders().GetFolder(ctx, mb.ID, "INBOX")
	if inbox.TotalCount != 2 || inbox.UnreadCount != 1 {
		t.Fatalf("stale snapshot overwrote counts: %+v", inbox)
	}

	applied, current, err := applier.ApplyIfCurrent(ctx, mb.ID, "INBOX", snapshot, gen+1)
	if err != nil {
		t.Fatalf("ApplyIfCurrent current: %v", err)
	}
	if !current || !applied.Changed {
		t.Fatalf("current snapshot result = %+v current=%v, want applied", applied, current)
	}
	m1, _ = st.Messages().GetMessage(ctx, "m1")
	if m1.Unread || !m1.Flagged {
		t.Fatalf("current snapshot was not applied: %+v", m1)
	}
}

func TestSyncFolderCountsIfCurrentSkipsStaleCounts(t *testing.T) {
	ctx := context.Background()
	st, mb, now := seedGenerationTestStore(t)
	gen, err := mutationgen.Read(ctx, st, mb.ID)
	if err != nil {
		t.Fatalf("Read generation: %v", err)
	}
	if err := mutationgen.Bump(ctx, st, mb.ID); err != nil {
		t.Fatalf("Bump generation: %v", err)
	}
	folders := []domain.Folder{{ProviderID: "INBOX", CountsKnown: true, TotalCount: 7, UnreadCount: 4}}
	changed, current, err := SyncFolderCountsIfCurrent(ctx, st, folders, mb.ID, gen, now)
	if err != nil {
		t.Fatalf("SyncFolderCountsIfCurrent: %v", err)
	}
	if changed || current {
		t.Fatalf("stale counts result changed=%v current=%v, want skipped", changed, current)
	}
	inbox, _ := st.Folders().GetFolder(ctx, mb.ID, "INBOX")
	if inbox.TotalCount != 2 || inbox.UnreadCount != 1 {
		t.Fatalf("stale counts overwrote folder: %+v", inbox)
	}

	changed, current, err = SyncFolderCountsIfCurrent(ctx, st, folders, mb.ID, gen+1, now)
	if err != nil {
		t.Fatalf("SyncFolderCountsIfCurrent current: %v", err)
	}
	if !changed || !current {
		t.Fatalf("current counts result changed=%v current=%v, want apply", changed, current)
	}
	inbox, _ = st.Folders().GetFolder(ctx, mb.ID, "INBOX")
	if inbox.TotalCount != 7 || inbox.UnreadCount != 4 {
		t.Fatalf("current counts not applied: %+v", inbox)
	}
}
