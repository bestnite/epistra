package flagsync

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/store"
)

func openTestStore(t *testing.T) domain.Store {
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

func TestApplySnapshotUpdatesFlagsAndCounts(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb1", Name: "M", Provider: domain.ProviderIMAP, Email: "m@example.test", State: domain.MailboxActive, CreatedAt: now}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	if err := st.Folders().ReplaceFolders(ctx, mb.ID, []domain.Folder{
		{ID: "f_inbox", MailboxID: mb.ID, ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true, TotalCount: 2, UnreadCount: 1},
		{ID: "f_sent", MailboxID: mb.ID, ProviderID: "Sent", Name: "Sent", Role: domain.FolderSent, CountsKnown: true, TotalCount: 9, UnreadCount: 4},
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
	applier := Applier{Store: st, Now: func() time.Time { return now }}
	snapshot := domain.FolderFlagSnapshot{
		Flags: []domain.MessageFlagState{
			{ProviderID: "p1", Unread: false, Flagged: true},
			{ProviderID: "p2", Unread: true, Flagged: false},
			{ProviderID: "unknown", Unread: true, Flagged: true},
		},
		TotalCount: 3, UnreadCount: 2, CountsKnown: true,
	}
	res, err := applier.Apply(ctx, mb.ID, "INBOX", snapshot)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if res.FlagsChanged != 2 || !res.CountsChanged || !res.Changed {
		t.Fatalf("result = %+v", res)
	}
	m1, err := st.Messages().GetMessage(ctx, "m1")
	if err != nil || m1.Unread || !m1.Flagged || m1.Subject != "one" {
		t.Fatalf("m1 = %+v err=%v", m1, err)
	}
	m2, err := st.Messages().GetMessage(ctx, "m2")
	if err != nil || !m2.Unread || m2.Flagged {
		t.Fatalf("m2 = %+v err=%v", m2, err)
	}
	inbox, err := st.Folders().GetFolder(ctx, mb.ID, "INBOX")
	if err != nil || inbox.TotalCount != 3 || inbox.UnreadCount != 2 {
		t.Fatalf("inbox = %+v err=%v", inbox, err)
	}
	sent, err := st.Folders().GetFolder(ctx, mb.ID, "Sent")
	if err != nil || sent.TotalCount != 9 || sent.UnreadCount != 4 {
		t.Fatalf("sent folder was clobbered: %+v err=%v", sent, err)
	}
	// Reapplying the same snapshot is a no-op.
	res, err = applier.Apply(ctx, mb.ID, "INBOX", snapshot)
	if err != nil || res.Changed {
		t.Fatalf("idempotent apply = %+v err=%v", res, err)
	}
	// A snapshot without authoritative counts still updates flags only.
	res, err = applier.Apply(ctx, mb.ID, "INBOX", domain.FolderFlagSnapshot{
		Flags: []domain.MessageFlagState{{ProviderID: "p1", Unread: true, Flagged: false}},
	})
	if err != nil || res.FlagsChanged != 1 || res.CountsChanged || !res.Changed {
		t.Fatalf("flags-only apply = %+v err=%v", res, err)
	}
	inbox, _ = st.Folders().GetFolder(ctx, mb.ID, "INBOX")
	if inbox.TotalCount != 3 || inbox.UnreadCount != 2 {
		t.Fatalf("counts changed without authoritative snapshot: %+v", inbox)
	}
}

func TestSyncFolderCountsLeavesUnlistedFoldersAlone(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb2", Name: "M2", Provider: domain.ProviderGmail, Email: "g@example.test", State: domain.MailboxActive, CreatedAt: now}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	if err := st.Folders().ReplaceFolders(ctx, mb.ID, []domain.Folder{
		{ID: "f_inbox", MailboxID: mb.ID, ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true, TotalCount: 5, UnreadCount: 5},
		{ID: "f_keep", MailboxID: mb.ID, ProviderID: "Keep", Name: "Keep", Role: domain.FolderOther, CountsKnown: true, TotalCount: 7, UnreadCount: 3},
	}); err != nil {
		t.Fatalf("ReplaceFolders: %v", err)
	}
	changed, err := SyncFolderCounts(ctx, st, []domain.Folder{
		{ProviderID: "INBOX", CountsKnown: true, TotalCount: 5, UnreadCount: 2},
	}, mb.ID, now)
	if err != nil || !changed {
		t.Fatalf("SyncFolderCounts = %v, %v", changed, err)
	}
	inbox, _ := st.Folders().GetFolder(ctx, mb.ID, "INBOX")
	if inbox.UnreadCount != 2 || inbox.TotalCount != 5 {
		t.Fatalf("inbox counts = %+v", inbox)
	}
	keep, _ := st.Folders().GetFolder(ctx, mb.ID, "Keep")
	if keep.UnreadCount != 3 || keep.TotalCount != 7 {
		t.Fatalf("unlisted folder changed = %+v", keep)
	}
}
