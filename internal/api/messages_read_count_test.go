package api

import (
	"testing"
	"time"

	"mail/internal/domain"
)

func seedReadCountFolder(t *testing.T, e *mailTestEnv, mailboxID, providerID string, unread, total int, countsKnown bool) {
	t.Helper()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	mb := &domain.Mailbox{
		ID:        mailboxID,
		Name:      "IMAP",
		Provider:  domain.ProviderIMAP,
		Email:     "owner@example.test",
		State:     domain.MailboxActive,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if existing, err := e.core.Store.Mailboxes().GetMailbox(e.ctx, mailboxID); err != nil || existing == nil {
		if err := e.core.Store.Mailboxes().CreateMailbox(e.ctx, mb); err != nil {
			t.Fatalf("CreateMailbox: %v", err)
		}
	}
	folders := []domain.Folder{{
		ID:          "fld_" + mailboxID + "_" + providerID,
		MailboxID:   mailboxID,
		ProviderID:  providerID,
		Name:        providerID,
		Role:        domain.FolderInbox,
		UnreadCount: unread,
		TotalCount:  total,
		CountsKnown: countsKnown,
		UpdatedAt:   now,
	}}
	if err := e.core.Store.Folders().ReplaceFolders(e.ctx, mailboxID, folders); err != nil {
		t.Fatalf("ReplaceFolders: %v", err)
	}
}

func seedReadCountMessage(t *testing.T, e *mailTestEnv, mailboxID, providerID, folderID string, unread bool) string {
	t.Helper()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	id := domain.MessageID(mailboxID, providerID)
	meta := &domain.MessageMeta{
		ID:          id,
		MailboxID:   mailboxID,
		ProviderID:  providerID,
		FolderIDs:   []string{folderID},
		Subject:     "subject",
		FromAddress: "sender@example.test",
		ReceivedAt:  now,
		Unread:      unread,
		CachedAt:    now,
	}
	if err := e.core.Store.Messages().UpsertMessage(e.ctx, meta); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	return id
}

func folderUnread(t *testing.T, e *mailTestEnv, mailboxID, providerID string) int {
	t.Helper()
	f, err := e.core.Store.Folders().GetFolder(e.ctx, mailboxID, providerID)
	if err != nil {
		t.Fatalf("GetFolder: %v", err)
	}
	return f.UnreadCount
}

func TestMaintainMutationCacheAdjustsFolderUnread(t *testing.T) {
	e := newMailTestEnv(t)
	seedReadCountFolder(t, e, "mb_read_count", "INBOX", 2, 5, true)
	id := seedReadCountMessage(t, e, "mb_read_count", "INBOX/1", "INBOX", true)

	maintainMutationCache(e.ctx, e.core, id, "mb_read_count", "read")
	if got := folderUnread(t, e, "mb_read_count", "INBOX"); got != 1 {
		t.Fatalf("folder unread after read = %d, want 1", got)
	}
	meta, err := e.core.Store.Messages().GetMessage(e.ctx, id)
	if err != nil || meta == nil || meta.Unread {
		t.Fatalf("message after read: meta=%+v err=%v", meta, err)
	}

	// A repeated read no longer flips the message and must not shift counts.
	maintainMutationCache(e.ctx, e.core, id, "mb_read_count", "read")
	if got := folderUnread(t, e, "mb_read_count", "INBOX"); got != 1 {
		t.Fatalf("folder unread after repeated read = %d, want 1", got)
	}

	maintainMutationCache(e.ctx, e.core, id, "mb_read_count", "unread")
	if got := folderUnread(t, e, "mb_read_count", "INBOX"); got != 2 {
		t.Fatalf("folder unread after unread = %d, want 2", got)
	}

	// Flag-only operations never touch unread counts.
	maintainMutationCache(e.ctx, e.core, id, "mb_read_count", "flag")
	if got := folderUnread(t, e, "mb_read_count", "INBOX"); got != 2 {
		t.Fatalf("folder unread after flag = %d, want 2", got)
	}
}

func TestMaintainMutationCacheClampsAndSkipsUnknownCounts(t *testing.T) {
	e := newMailTestEnv(t)
	seedReadCountFolder(t, e, "mb_read_clamp", "INBOX", 0, 1, true)
	id := seedReadCountMessage(t, e, "mb_read_clamp", "INBOX/1", "INBOX", true)
	maintainMutationCache(e.ctx, e.core, id, "mb_read_clamp", "read")
	if got := folderUnread(t, e, "mb_read_clamp", "INBOX"); got != 0 {
		t.Fatalf("folder unread after clamped read = %d, want 0", got)
	}

	seedReadCountFolder(t, e, "mb_read_unknown", "INBOX", 0, 1, false)
	id = seedReadCountMessage(t, e, "mb_read_unknown", "INBOX/1", "INBOX", true)
	maintainMutationCache(e.ctx, e.core, id, "mb_read_unknown", "read")
	if got := folderUnread(t, e, "mb_read_unknown", "INBOX"); got != 0 {
		t.Fatalf("folder unread for unknown counts = %d, want 0", got)
	}
}
