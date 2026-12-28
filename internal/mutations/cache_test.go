package mutations

import (
	"context"
	"testing"

	"mail/internal/domain"
)

func TestGmailCacheMaintenanceUsesLabelMembership(t *testing.T) {
	ctx := context.Background()
	env := newMutationTestEnv(t, "gmail", domain.CapabilitySet{Flags: true, Labels: true, Move: true, Archive: true})
	now := env.now
	folders := []domain.Folder{
		{ID: "fld_inbox", MailboxID: "mb1", ProviderID: "INBOX", Name: "INBOX", Role: domain.FolderInbox, UnreadCount: 1, TotalCount: 1, CountsKnown: true, UpdatedAt: now},
		{ID: "fld_label", MailboxID: "mb1", ProviderID: "Label_9", Name: "Label 9", Role: domain.FolderOther, UnreadCount: 1, TotalCount: 1, CountsKnown: true, UpdatedAt: now},
	}
	if err := env.st.Folders().ReplaceFolders(ctx, "mb1", folders); err != nil {
		t.Fatalf("ReplaceFolders: %v", err)
	}
	if err := env.st.Messages().UpsertMessage(ctx, &domain.MessageMeta{
		ID: env.msgID, MailboxID: "mb1", ProviderID: "p1", FolderIDs: []string{"INBOX", "Label_9"},
		Subject: "subject", FromAddress: "sender@example.test", ReceivedAt: now, Unread: true, CachedAt: now,
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	if err := MaintainCacheForProvider(ctx, env.st, "gmail", env.msgID, "mb1", "archive", ""); err != nil {
		t.Fatalf("archive cache: %v", err)
	}
	meta, err := env.st.Messages().GetMessage(ctx, env.msgID)
	if err != nil || meta == nil {
		t.Fatalf("message after Gmail archive = %+v err=%v", meta, err)
	}
	if len(meta.FolderIDs) != 1 || meta.FolderIDs[0] != "Label_9" {
		t.Fatalf("folder ids after Gmail archive = %v, want Label_9 only", meta.FolderIDs)
	}
	inbox, _ := env.st.Folders().GetFolder(ctx, "mb1", "INBOX")
	label, _ := env.st.Folders().GetFolder(ctx, "mb1", "Label_9")
	if inbox.UnreadCount != 0 || inbox.TotalCount != 0 {
		t.Fatalf("INBOX counts after archive = %+v", inbox)
	}
	if label.UnreadCount != 1 || label.TotalCount != 1 {
		t.Fatalf("Label_9 counts after archive = %+v", label)
	}
}
