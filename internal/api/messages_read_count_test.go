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

func seedReadCountFolders(t *testing.T, e *mailTestEnv, mailboxID string, folders ...domain.Folder) {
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
	for i := range folders {
		folders[i].MailboxID = mailboxID
		if folders[i].ID == "" {
			folders[i].ID = "fld_" + mailboxID + "_" + folders[i].ProviderID
		}
		if folders[i].Name == "" {
			folders[i].Name = folders[i].ProviderID
		}
		folders[i].UpdatedAt = now
	}
	if err := e.core.Store.Folders().ReplaceFolders(e.ctx, mailboxID, folders); err != nil {
		t.Fatalf("ReplaceFolders: %v", err)
	}
}

func testFolder(providerID string, unread, total int, countsKnown bool) domain.Folder {
	return domain.Folder{
		ProviderID:  providerID,
		Role:        domain.FolderOther,
		UnreadCount: unread,
		TotalCount:  total,
		CountsKnown: countsKnown,
	}
}

func folderCounts(t *testing.T, e *mailTestEnv, mailboxID, providerID string) (unread, total int) {
	t.Helper()
	f, err := e.core.Store.Folders().GetFolder(e.ctx, mailboxID, providerID)
	if err != nil {
		t.Fatalf("GetFolder(%s): %v", providerID, err)
	}
	return f.UnreadCount, f.TotalCount
}

func seedMemberMessage(t *testing.T, e *mailTestEnv, mailboxID, providerID string, unread bool, folderIDs ...string) string {
	t.Helper()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	id := domain.MessageID(mailboxID, providerID)
	meta := &domain.MessageMeta{
		ID:          id,
		MailboxID:   mailboxID,
		ProviderID:  providerID,
		FolderIDs:   folderIDs,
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

func TestMaintainMutationCacheRemovesSourceFolderCounts(t *testing.T) {
	ops := []string{"archive", "trash", "junk", "not_junk", "remove_label"}
	for _, op := range ops {
		t.Run(op, func(t *testing.T) {
			e := newMailTestEnv(t)
			const mailboxID = "mb_remove"
			seedReadCountFolders(t, e, mailboxID,
				testFolder("INBOX", 2, 5, true),
				testFolder("Archive", 1, 4, true),
			)
			id := seedMemberMessage(t, e, mailboxID, "INBOX/1", true, "INBOX", "Archive")
			maintainMutationCache(e.ctx, e.core, id, mailboxID, op)
			if unread, total := folderCounts(t, e, mailboxID, "INBOX"); unread != 1 || total != 4 {
				t.Fatalf("INBOX counts after %s = (%d,%d), want (1,4)", op, unread, total)
			}
			if unread, total := folderCounts(t, e, mailboxID, "Archive"); unread != 0 || total != 3 {
				t.Fatalf("Archive counts after %s = (%d,%d), want (0,3)", op, unread, total)
			}
			if meta, err := e.core.Store.Messages().GetMessage(e.ctx, id); err == nil && meta != nil {
				t.Fatalf("message after %s still cached: meta=%+v", op, meta)
			}
		})
	}
}

func TestMaintainMutationCacheRemovesReadMessageOnlyFromTotals(t *testing.T) {
	e := newMailTestEnv(t)
	const mailboxID = "mb_remove_read"
	seedReadCountFolders(t, e, mailboxID, testFolder("INBOX", 2, 5, true))
	id := seedMemberMessage(t, e, mailboxID, "INBOX/1", false, "INBOX")
	maintainMutationCache(e.ctx, e.core, id, mailboxID, "archive")
	if unread, total := folderCounts(t, e, mailboxID, "INBOX"); unread != 2 || total != 4 {
		t.Fatalf("INBOX counts after archive of read message = (%d,%d), want (2,4)", unread, total)
	}
}

func TestMaintainMutationCacheMoveAdjustsSourceAndTarget(t *testing.T) {
	e := newMailTestEnv(t)
	const mailboxID = "mb_move"
	seedReadCountFolders(t, e, mailboxID, testFolder("INBOX", 1, 3, true), testFolder("Archive", 0, 2, true))
	id := seedMemberMessage(t, e, mailboxID, "INBOX/1", true, "INBOX")
	maintainMutationCacheWithFolder(e.ctx, e.core, id, mailboxID, "move", "Archive")
	if unread, total := folderCounts(t, e, mailboxID, "INBOX"); unread != 0 || total != 2 {
		t.Fatalf("INBOX counts after move = (%d,%d), want (0,2)", unread, total)
	}
	if unread, total := folderCounts(t, e, mailboxID, "Archive"); unread != 1 || total != 3 {
		t.Fatalf("Archive counts after move = (%d,%d), want (1,3)", unread, total)
	}
	if meta, err := e.core.Store.Messages().GetMessage(e.ctx, id); err == nil && meta != nil {
		t.Fatalf("message after move still cached: meta=%+v", meta)
	}
}

func TestMaintainMutationCacheMoveToSameFolderKeepsCounts(t *testing.T) {
	e := newMailTestEnv(t)
	const mailboxID = "mb_move_same"
	seedReadCountFolders(t, e, mailboxID, testFolder("INBOX", 1, 3, true))
	id := seedMemberMessage(t, e, mailboxID, "INBOX/1", true, "INBOX")
	maintainMutationCacheWithFolder(e.ctx, e.core, id, mailboxID, "move", "INBOX")
	if unread, total := folderCounts(t, e, mailboxID, "INBOX"); unread != 1 || total != 3 {
		t.Fatalf("INBOX counts after move to same folder = (%d,%d), want (1,3)", unread, total)
	}
}

func TestMaintainMutationCacheAddLabelAdjustsTargetAndIsIdempotent(t *testing.T) {
	e := newMailTestEnv(t)
	const mailboxID = "mb_label"
	seedReadCountFolders(t, e, mailboxID, testFolder("INBOX", 1, 3, true), testFolder("Label_9", 0, 1, true))
	id := seedMemberMessage(t, e, mailboxID, "INBOX/1", true, "INBOX")
	maintainMutationCacheWithFolder(e.ctx, e.core, id, mailboxID, "add_label", "Label_9")
	if unread, total := folderCounts(t, e, mailboxID, "INBOX"); unread != 1 || total != 3 {
		t.Fatalf("INBOX counts after add_label = (%d,%d), want (1,3)", unread, total)
	}
	if unread, total := folderCounts(t, e, mailboxID, "Label_9"); unread != 1 || total != 2 {
		t.Fatalf("Label_9 counts after add_label = (%d,%d), want (1,2)", unread, total)
	}
	// The cached row keeps its membership update, so repeating the same
	// add_label does not shift counts again.
	maintainMutationCacheWithFolder(e.ctx, e.core, id, mailboxID, "add_label", "Label_9")
	if unread, total := folderCounts(t, e, mailboxID, "Label_9"); unread != 1 || total != 2 {
		t.Fatalf("Label_9 counts after repeated add_label = (%d,%d), want (1,2)", unread, total)
	}
}

func TestMaintainMutationCacheSkipsUnknownCountsAndClampsRemoval(t *testing.T) {
	e := newMailTestEnv(t)
	const mailboxID = "mb_remove_clamp"
	seedReadCountFolders(t, e, mailboxID,
		testFolder("INBOX", 0, 0, true),
		testFolder("Unknown", 4, 4, false),
	)
	id := seedMemberMessage(t, e, mailboxID, "INBOX/1", true, "INBOX", "Unknown")
	maintainMutationCache(e.ctx, e.core, id, mailboxID, "trash")
	if unread, total := folderCounts(t, e, mailboxID, "INBOX"); unread != 0 || total != 0 {
		t.Fatalf("INBOX counts after clamped trash = (%d,%d), want (0,0)", unread, total)
	}
	if unread, total := folderCounts(t, e, mailboxID, "Unknown"); unread != 4 || total != 4 {
		t.Fatalf("Unknown counts after trash = (%d,%d), want (4,4)", unread, total)
	}
}
