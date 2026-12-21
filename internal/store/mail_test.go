package store

import (
	"errors"
	"reflect"
	"sort"
	"testing"

	"mail/internal/domain"
)

func testMailboxesAndFolders(t *testing.T, s *Store) {
	ctx := testCtx(t)
	mbB := &domain.Mailbox{
		ID: "mb_b", Name: "B", Provider: domain.ProviderGmail, Email: "b@gmail.example",
		ProviderAccountID: "acct-b", DisplayName: "Bee", SortOrder: 1,
		Config: domain.ProviderConfig{SentPolicy: "provider"},
		State:  domain.MailboxActive, CreatedAt: at(10), UpdatedAt: at(11),
	}
	mbA := &domain.Mailbox{
		ID: "mb_a", Name: "A", Provider: domain.ProviderIMAP, Email: "a@imap.example",
		ProviderAccountID: "acct-a", DisplayName: "Ay", SortOrder: 2,
		Config: domain.ProviderConfig{
			IMAP: &domain.IMAPConfig{
				Host: "imap.example", Port: 993, TLSMode: "tls", Username: "a@imap.example",
				ReuseSMTP: true, SentPolicy: "append", SentFolderID: "Sent",
			},
			SMTP:          &domain.SMTPConfig{Host: "smtp.example", Port: 465, TLSMode: "tls", Username: "a@imap.example", ReuseIMAP: true},
			FolderMapping: map[string]string{"inbox": "INBOX", "sent": "Sent"},
			SentPolicy:    "append",
		},
		State: domain.MailboxActive, StatusMessage: "ready", CreatedAt: at(20), UpdatedAt: at(21),
	}
	noErr(t, s.Mailboxes().CreateMailbox(ctx, mbB))
	noErr(t, s.Mailboxes().CreateMailbox(ctx, mbA))
	err := s.Mailboxes().CreateMailbox(ctx, mbA)
	wantUniqueConflict(t, err)

	got, err := s.Mailboxes().GetMailbox(ctx, "mb_a")
	noErr(t, err)
	if !reflect.DeepEqual(got, mbA) {
		t.Fatalf("mailbox mismatch:\n got %+v\nwant %+v", got, mbA)
	}
	_, err = s.Mailboxes().GetMailbox(ctx, "missing")
	wantNotFound(t, err)

	updA := *mbA
	updA.Name = "A renamed"
	updA.State = domain.MailboxPaused
	updA.LastError = "slow down"
	updA.UpdatedAt = at(30)
	noErr(t, s.Mailboxes().UpdateMailbox(ctx, &updA))
	got, err = s.Mailboxes().GetMailbox(ctx, "mb_a")
	noErr(t, err)
	if !reflect.DeepEqual(got, &updA) {
		t.Fatalf("updated mailbox mismatch:\n got %+v\nwant %+v", got, &updA)
	}
	missing := *mbA
	missing.ID = "missing"
	err = s.Mailboxes().UpdateMailbox(ctx, &missing)
	wantNotFound(t, err)

	list, err := s.Mailboxes().ListMailboxes(ctx)
	noErr(t, err)
	if len(list) != 2 || list[0].ID != "mb_b" || list[1].ID != "mb_a" {
		t.Fatalf("mailbox order = %+v", list)
	}

	_, err = s.Mailboxes().GetCredential(ctx, "mb_a")
	wantNotFound(t, err)
	cred := &domain.MailboxCredential{MailboxID: "mb_a", Kind: "imap_smtp", Ciphertext: "ct-1", UpdatedAt: at(31)}
	noErr(t, s.Mailboxes().PutCredential(ctx, cred))
	gotCred, err := s.Mailboxes().GetCredential(ctx, "mb_a")
	noErr(t, err)
	if !reflect.DeepEqual(gotCred, cred) {
		t.Fatalf("credential mismatch: %+v", gotCred)
	}
	cred.Kind = "oauth"
	cred.Ciphertext = "ct-2"
	cred.UpdatedAt = at(32)
	noErr(t, s.Mailboxes().PutCredential(ctx, cred))
	gotCred, err = s.Mailboxes().GetCredential(ctx, "mb_a")
	noErr(t, err)
	if gotCred.Kind != "oauth" || gotCred.Ciphertext != "ct-2" {
		t.Fatalf("credential upsert failed: %+v", gotCred)
	}
	noErr(t, s.Mailboxes().DeleteCredential(ctx, "mb_a"))
	_, err = s.Mailboxes().GetCredential(ctx, "mb_a")
	wantNotFound(t, err)
	noErr(t, s.Mailboxes().DeleteCredential(ctx, "mb_a"))

	// Folder replacement, stable IDs, and removal of absent folders.
	inbox := domain.Folder{
		ID: "fld_a_inbox", MailboxID: "mb_a", ProviderID: "INBOX", Name: "Inbox",
		Role: domain.FolderInbox, UnreadCount: 2, TotalCount: 9, CountsKnown: true,
		SortOrder: 0, UpdatedAt: at(40),
	}
	archive := domain.Folder{
		ID: "fld_a_archive", MailboxID: "mb_a", ProviderID: "Archive", Name: "Archive",
		Role: domain.FolderArchive, CountsKnown: false, SortOrder: 5, UpdatedAt: at(41),
	}
	err = s.Folders().ReplaceFolders(ctx, "mb_a", []domain.Folder{
		{MailboxID: "ignored", ID: inbox.ID, ProviderID: inbox.ProviderID, Name: inbox.Name, Role: inbox.Role, UnreadCount: inbox.UnreadCount, TotalCount: inbox.TotalCount, CountsKnown: inbox.CountsKnown, SortOrder: inbox.SortOrder, UpdatedAt: inbox.UpdatedAt},
		archive,
	})
	noErr(t, err)
	gotFolder, err := s.Folders().GetFolder(ctx, "mb_a", "INBOX")
	noErr(t, err)
	if gotFolder.ID != inbox.ID || gotFolder.MailboxID != "mb_a" || gotFolder.Name != "Inbox" || !gotFolder.CountsKnown {
		t.Fatalf("inbox folder = %+v", gotFolder)
	}
	_, err = s.Folders().GetFolder(ctx, "mb_a", "missing")
	wantNotFound(t, err)
	folders, err := s.Folders().ListFolders(ctx, "mb_a")
	noErr(t, err)
	if len(folders) != 2 || folders[0].ProviderID != "INBOX" || folders[1].ProviderID != "Archive" {
		t.Fatalf("folder order = %+v", folders)
	}

	inbox2 := inbox
	inbox2.ID = "fld_other_id"
	inbox2.Name = "Inbox 2"
	inbox2.UnreadCount = 7
	inbox2.UpdatedAt = at(42)
	noErr(t, s.Folders().ReplaceFolders(ctx, "mb_a", []domain.Folder{inbox2, archive}))
	gotFolder, err = s.Folders().GetFolder(ctx, "mb_a", "INBOX")
	noErr(t, err)
	if gotFolder.ID != "fld_a_inbox" || gotFolder.Name != "Inbox 2" || gotFolder.UnreadCount != 7 {
		t.Fatalf("stable folder upsert failed: %+v", gotFolder)
	}
	noErr(t, s.Folders().ReplaceFolders(ctx, "mb_a", []domain.Folder{archive}))
	folders, err = s.Folders().ListFolders(ctx, "mb_a")
	noErr(t, err)
	if len(folders) != 1 || folders[0].ProviderID != "Archive" {
		t.Fatalf("replaced folders = %+v", folders)
	}
	noErr(t, s.Folders().DeleteFolders(ctx, "mb_a"))
	folders, err = s.Folders().ListFolders(ctx, "mb_a")
	noErr(t, err)
	if folders == nil || len(folders) != 0 {
		t.Fatalf("folders after delete = %#v", folders)
	}

	// Credential cascades when the mailbox is deleted.
	noErr(t, s.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID: "mb_b", Kind: "oauth", Ciphertext: "ct-b", UpdatedAt: at(50),
	}))
	noErr(t, s.Mailboxes().DeleteMailbox(ctx, "mb_b"))
	noErr(t, s.Mailboxes().DeleteMailbox(ctx, "mb_b"))
	_, err = s.Mailboxes().GetMailbox(ctx, "mb_b")
	wantNotFound(t, err)
	_, err = s.Mailboxes().GetCredential(ctx, "mb_b")
	wantNotFound(t, err)
	list, err = s.Mailboxes().ListMailboxes(ctx)
	noErr(t, err)
	if len(list) != 1 || list[0].ID != "mb_a" {
		t.Fatalf("mailboxes after delete = %+v", list)
	}
}

func testMessages(t *testing.T, s *Store) {
	ctx := testCtx(t)
	noErr(t, s.Folders().ReplaceFolders(ctx, "mb_m", []domain.Folder{
		{ID: "fld_inbox", MailboxID: "mb_m", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox},
		{ID: "fld_archive", MailboxID: "mb_m", ProviderID: "Archive", Name: "Archive", Role: domain.FolderArchive},
	}))

	msg := &domain.MessageMeta{
		MailboxID: "mb_m", ProviderID: "pm1", ThreadID: "th1", Subject: "Original",
		FromName: "Alice", FromAddress: "alice@example.com", ReplyTo: "reply@example.com",
		To:             []domain.Address{{Name: "Bob", Email: "bob@example.com"}},
		Cc:             []domain.Address{{Email: "cc@example.com"}},
		ListID:         "list.example",
		Snippet:        "snippet",
		ReceivedAt:     at(1000),
		DateHeader:     at(900),
		Unread:         true,
		Flagged:        false,
		Junk:           false,
		Phishing:       false,
		HasAttachments: true,
		Size:           1234,
		CachedAt:       at(1100),
		FolderIDs:      []string{"INBOX", "Archive", "INBOX"},
	}
	noErr(t, s.Messages().UpsertMessage(ctx, msg))
	wantID := domain.MessageID("mb_m", "pm1")
	if msg.ID != wantID {
		t.Fatalf("deterministic message id = %q, want %q", msg.ID, wantID)
	}
	got, err := s.Messages().GetMessage(ctx, wantID)
	noErr(t, err)
	if got.Subject != "Original" || got.FromName != "Alice" || got.FromAddress != "alice@example.com" ||
		got.ThreadID != "th1" || got.ListID != "list.example" || got.Size != 1234 ||
		!got.Unread || got.Flagged || !got.HasAttachments || got.Junk || got.Phishing {
		t.Fatalf("message fields mismatch: %+v", got)
	}
	wantTime(t, got.ReceivedAt, at(1000), "received")
	wantTime(t, got.DateHeader, at(900), "date")
	wantTime(t, got.CachedAt, at(1100), "cached")
	if !reflect.DeepEqual(got.To, msg.To) || !reflect.DeepEqual(got.Cc, msg.Cc) {
		t.Fatalf("address conversion mismatch: to=%+v cc=%+v", got.To, got.Cc)
	}
	if !strSlicesEqual(got.FolderIDs, []string{"Archive", "INBOX"}) {
		t.Fatalf("folders = %v", got.FolderIDs)
	}

	if err := s.Messages().UpsertMessage(ctx, &domain.MessageMeta{MailboxID: "mb_m"}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("invalid message err = %v", err)
	}
	if err := s.Messages().UpsertMessage(ctx, nil); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("nil message err = %v", err)
	}
	_, err = s.Messages().GetMessage(ctx, "missing")
	wantNotFound(t, err)
	_, err = s.Messages().GetMessageByProviderID(ctx, "mb_m", "missing")
	wantNotFound(t, err)

	// Conflict on (mailbox_id, provider_id) updates the row but keeps its ID.
	upd := &domain.MessageMeta{
		ID: "attempted-new-id", MailboxID: "mb_m", ProviderID: "pm1", Subject: "Updated",
		FromAddress: "new@example.com", ReceivedAt: at(1000), Unread: false, Flagged: true,
		FolderIDs: []string{"INBOX"}, CachedAt: at(1200),
	}
	noErr(t, s.Messages().UpsertMessage(ctx, upd))
	if upd.ID != wantID {
		t.Fatalf("conflict returned id %q, want %q", upd.ID, wantID)
	}
	_, err = s.Messages().GetMessage(ctx, "attempted-new-id")
	wantNotFound(t, err)
	got, err = s.Messages().GetMessage(ctx, wantID)
	noErr(t, err)
	if got.Subject != "Updated" || got.FromAddress != "new@example.com" || !got.Flagged || got.Unread {
		t.Fatalf("conflict update mismatch: %+v", got)
	}
	if !strSlicesEqual(got.FolderIDs, []string{"INBOX"}) {
		t.Fatalf("updated folders = %v", got.FolderIDs)
	}

	// Batch upsert is transactional.
	good := domain.MessageMeta{MailboxID: "mb_m", ProviderID: "pm-batch", Subject: "Batch", ReceivedAt: at(500)}
	bad := domain.MessageMeta{MailboxID: "mb_m", Subject: "No provider", ReceivedAt: at(501)}
	err = s.Messages().UpsertMessages(ctx, []domain.MessageMeta{good, bad})
	wantInvalid(t, err)
	_, err = s.Messages().GetMessageByProviderID(ctx, "mb_m", "pm-batch")
	wantNotFound(t, err)

	second := domain.MessageMeta{
		MailboxID: "mb_m", ProviderID: "pm2", Subject: "Second", FromAddress: "b@example.com",
		ReceivedAt: at(800), FolderIDs: []string{"INBOX", "Archive"},
	}
	third := domain.MessageMeta{
		MailboxID: "mb_m", ProviderID: "pm3", Subject: "Third", ReceivedAt: at(700),
	}
	noErr(t, s.Messages().UpsertMessages(ctx, []domain.MessageMeta{second, third}))
	secondID := domain.MessageID("mb_m", "pm2")
	thirdID := domain.MessageID("mb_m", "pm3")
	gotSecond, err := s.Messages().GetMessageByProviderID(ctx, "mb_m", "pm2")
	noErr(t, err)
	if gotSecond.ID != secondID || !strSlicesEqual(gotSecond.FolderIDs, []string{"Archive", "INBOX"}) {
		t.Fatalf("second message = %+v", gotSecond)
	}
	gotThird, err := s.Messages().GetMessage(ctx, thirdID)
	noErr(t, err)
	if gotThird.ID != thirdID || gotThird.FolderIDs == nil || len(gotThird.FolderIDs) != 0 {
		t.Fatalf("third message = %+v", gotThird)
	}

	noErr(t, s.Messages().UpdateFlags(ctx, secondID, false, true))
	gotSecond, err = s.Messages().GetMessage(ctx, secondID)
	noErr(t, err)
	if gotSecond.Unread || !gotSecond.Flagged {
		t.Fatalf("flags not updated: %+v", gotSecond)
	}
	noErr(t, s.Messages().SetFolderMembership(ctx, secondID, []string{"Archive"}))
	gotSecond, err = s.Messages().GetMessage(ctx, secondID)
	noErr(t, err)
	if !strSlicesEqual(gotSecond.FolderIDs, []string{"Archive"}) {
		t.Fatalf("membership = %v", gotSecond.FolderIDs)
	}
	noErr(t, s.Messages().SetFolderMembership(ctx, secondID, nil))
	gotSecond, err = s.Messages().GetMessage(ctx, secondID)
	noErr(t, err)
	if gotSecond.FolderIDs == nil || len(gotSecond.FolderIDs) != 0 {
		t.Fatalf("cleared membership = %#v", gotSecond.FolderIDs)
	}
	err = s.Messages().SetFolderMembership(ctx, "missing", []string{"INBOX"})
	wantNotFound(t, err)
	err = s.Messages().UpdateFlags(ctx, "missing", true, false)
	wantNotFound(t, err)

	// RemoveFromFolder supports the folder's provider or local ID.
	noErr(t, s.Messages().SetFolderMembership(ctx, secondID, []string{"INBOX", "Archive"}))
	noErr(t, s.Messages().SetFolderMembership(ctx, thirdID, []string{"INBOX", "Archive"}))
	noErr(t, s.Messages().RemoveFromFolder(ctx, "mb_m", "INBOX", []string{secondID}))
	gotSecond, _ = s.Messages().GetMessage(ctx, secondID)
	gotThird, _ = s.Messages().GetMessage(ctx, thirdID)
	if !strSlicesEqual(gotSecond.FolderIDs, []string{"Archive"}) || !strSlicesEqual(gotThird.FolderIDs, []string{"Archive", "INBOX"}) {
		t.Fatalf("remove provider folder: second=%v third=%v", gotSecond.FolderIDs, gotThird.FolderIDs)
	}
	noErr(t, s.Messages().RemoveFromFolder(ctx, "mb_m", "fld_archive", []string{thirdID}))
	gotThird, _ = s.Messages().GetMessage(ctx, thirdID)
	if !strSlicesEqual(gotThird.FolderIDs, []string{"INBOX"}) {
		t.Fatalf("remove local folder: third=%v", gotThird.FolderIDs)
	}
	noErr(t, s.Messages().RemoveFromFolder(ctx, "mb_m", "INBOX", nil))

	// Delete cascades folder membership.
	noErr(t, s.Messages().DeleteMessage(ctx, thirdID))
	_, err = s.Messages().GetMessage(ctx, thirdID)
	wantNotFound(t, err)
	var memberships int64
	noErr(t, s.queryRow(ctx, `SELECT COUNT(*) FROM message_folders WHERE message_id = ?`, thirdID).Scan(&memberships))
	if memberships != 0 {
		t.Fatalf("memberships after delete = %d", memberships)
	}
	noErr(t, s.Messages().DeleteMessage(ctx, thirdID))

	// Bulk mailbox deletion leaves other mailboxes untouched.
	other := domain.MessageMeta{MailboxID: "mb_other", ProviderID: "po1", Subject: "Other", ReceivedAt: at(50)}
	noErr(t, s.Messages().UpsertMessage(ctx, &other))
	noErr(t, s.Messages().DeleteMessagesByMailbox(ctx, "mb_m"))
	countM, err := s.Messages().CountMessages(ctx, "mb_m")
	noErr(t, err)
	if countM != 0 {
		t.Fatalf("mb_m count = %d", countM)
	}
	countOther, err := s.Messages().CountMessages(ctx, "mb_other")
	noErr(t, err)
	if countOther != 1 {
		t.Fatalf("mb_other count = %d", countOther)
	}
	countAll, err := s.Messages().CountMessages(ctx, "")
	noErr(t, err)
	if countAll != 1 {
		t.Fatalf("all count = %d", countAll)
	}
}

func sortMessages(msgs []domain.MessageMeta) {
	sort.SliceStable(msgs, func(i, j int) bool {
		if !msgs[i].ReceivedAt.Equal(msgs[j].ReceivedAt) {
			return msgs[i].ReceivedAt.After(msgs[j].ReceivedAt)
		}
		return msgs[i].ID > msgs[j].ID
	})
}

func messageIDs(msgs []domain.MessageMeta) []string {
	out := make([]string, len(msgs))
	for i := range msgs {
		out[i] = msgs[i].ID
	}
	return out
}

func sameMessageOrder(a, b []domain.MessageMeta) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

func testMessageListing(t *testing.T, s *Store) {
	ctx := testCtx(t)
	noErr(t, s.Folders().ReplaceFolders(ctx, "mb_a", []domain.Folder{
		{ID: "fld_a_inbox", MailboxID: "mb_a", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, SortOrder: 0},
		{ID: "fld_a_arch", MailboxID: "mb_a", ProviderID: "Archive", Name: "Archive", Role: domain.FolderArchive, SortOrder: 1},
	}))
	noErr(t, s.Folders().ReplaceFolders(ctx, "mb_b", []domain.Folder{
		{ID: "fld_b_inbox", MailboxID: "mb_b", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, SortOrder: 0},
	}))

	seed := []domain.MessageMeta{
		{
			ID: "msg_a1", MailboxID: "mb_a", ProviderID: "p1", Subject: "Alpha 100% report",
			FromName: "Alice", FromAddress: "alice@example.com",
			To:      []domain.Address{{Name: "Bob", Email: "bob@example.com"}},
			Cc:      []domain.Address{{Name: "Carol", Email: "carol@example.com"}},
			Snippet: "under_score note", ReceivedAt: at(200), Unread: true,
			FolderIDs: []string{"fld_a_inbox"},
		},
		{
			ID: "msg_a2", MailboxID: "mb_a", ProviderID: "p2", Subject: "Beta 1000 things",
			FromName: "Carol", FromAddress: "carol@example.com",
			To:      []domain.Address{{Email: "alice@example.com"}},
			Snippet: "underXscore", ReceivedAt: at(100), Flagged: true,
			FolderIDs: []string{"fld_a_inbox"},
		},
		{
			ID: "msg_a3", MailboxID: "mb_a", ProviderID: "p3", Subject: "Delta email",
			FromAddress: "dave@example.com",
			To:          []domain.Address{{Email: "bob@example.com"}},
			Snippet:     "archive", ReceivedAt: at(100), Unread: true,
			FolderIDs: []string{"fld_a_arch"},
		},
		{
			ID: "msg_b1", MailboxID: "mb_b", ProviderID: "p1", Subject: "Gamma",
			FromName: "Alice", FromAddress: "alice@example.com",
			To:      []domain.Address{{Email: "bob@example.com"}},
			Snippet: "misc", ReceivedAt: at(100), Unread: true,
			FolderIDs: []string{"fld_b_inbox"},
		},
	}
	// Use provider IDs as memberships in the same way sync adapters do; the
	// folder rows above are resolved for role filtering.
	for i := range seed {
		if seed[i].MailboxID == "mb_a" {
			if seed[i].ProviderID == "p3" {
				seed[i].FolderIDs = []string{"Archive"}
			} else {
				seed[i].FolderIDs = []string{"INBOX"}
			}
		} else {
			seed[i].FolderIDs = []string{"INBOX"}
		}
	}
	noErr(t, s.Messages().UpsertMessages(ctx, seed))

	all := append([]domain.MessageMeta(nil), seed...)
	sortMessages(all)

	got, err := s.Messages().ListMessages(ctx, domain.MessageQuery{Limit: 10})
	noErr(t, err)
	if !sameMessageOrder(got, all) {
		t.Fatalf("all order = %v, want %v", messageIDs(got), messageIDs(all))
	}
	for _, m := range got {
		if len(m.FolderIDs) != 1 {
			t.Fatalf("hydrated folder ids = %v for %s", m.FolderIDs, m.ID)
		}
	}

	// Keyset pagination across equal timestamps.
	var paged []domain.MessageMeta
	q := domain.MessageQuery{Limit: 2}
	for page := 0; page < 10; page++ {
		batch, err := s.Messages().ListMessages(ctx, q)
		noErr(t, err)
		paged = append(paged, batch...)
		if len(batch) < 2 {
			break
		}
		last := batch[len(batch)-1]
		q.BeforeTime = last.ReceivedAt
		q.BeforeID = last.ID
	}
	if !sameMessageOrder(paged, all) {
		t.Fatalf("paged order = %v, want %v", messageIDs(paged), messageIDs(all))
	}
	beforeOnly, err := s.Messages().ListMessages(ctx, domain.MessageQuery{BeforeTime: at(101), Limit: 10})
	noErr(t, err)
	if len(beforeOnly) != 3 {
		t.Fatalf("beforeTime only returned %d rows, want 3", len(beforeOnly))
	}
	for _, m := range beforeOnly {
		if m.ReceivedAt.After(at(100)) || m.ReceivedAt.Before(at(100)) {
			t.Fatalf("unexpected beforeTime row timestamp %v", m.ReceivedAt)
		}
	}

	// Folder and folder-role filters.
	inboxA, err := s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb_a", FolderID: "INBOX", Limit: 10})
	noErr(t, err)
	if len(inboxA) != 2 || inboxA[0].ProviderID != "p1" || inboxA[1].ProviderID != "p2" {
		t.Fatalf("mb_a inbox = %v", messageIDs(inboxA))
	}
	archA, err := s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb_a", FolderID: "Archive", Limit: 10})
	noErr(t, err)
	if len(archA) != 1 || archA[0].ProviderID != "p3" {
		t.Fatalf("mb_a archive = %v", messageIDs(archA))
	}
	archByLocal, err := s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb_a", FolderID: "fld_a_arch", Limit: 10})
	noErr(t, err)
	if len(archByLocal) != 1 || archByLocal[0].ProviderID != "p3" {
		t.Fatalf("mb_a archive by local id = %v", messageIDs(archByLocal))
	}
	if _, err := s.Messages().ListMessages(ctx, domain.MessageQuery{FolderID: "INBOX"}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("folder without mailbox err = %v", err)
	}

	unifiedInbox, err := s.Messages().ListMessages(ctx, domain.MessageQuery{FolderRole: domain.FolderInbox, Limit: 10})
	noErr(t, err)
	var inboxExpected []domain.MessageMeta
	for _, m := range all {
		if m.MailboxID == "mb_a" && m.ProviderID == "p3" {
			continue
		}
		inboxExpected = append(inboxExpected, m)
	}
	if !sameMessageOrder(unifiedInbox, inboxExpected) {
		t.Fatalf("unified inbox = %v, want %v", messageIDs(unifiedInbox), messageIDs(inboxExpected))
	}
	inboxAM, err := s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb_a", FolderRole: domain.FolderInbox, Limit: 10})
	noErr(t, err)
	if len(inboxAM) != 2 {
		t.Fatalf("mb_a inbox role = %v", messageIDs(inboxAM))
	}
	unreadInbox, err := s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb_a", FolderRole: domain.FolderInbox, UnreadOnly: true, Limit: 10})
	noErr(t, err)
	if len(unreadInbox) != 1 || unreadInbox[0].ProviderID != "p1" {
		t.Fatalf("unread inbox = %v", messageIDs(unreadInbox))
	}
	flaggedInbox, err := s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb_a", FolderRole: domain.FolderInbox, FlaggedOnly: true, Limit: 10})
	noErr(t, err)
	if len(flaggedInbox) != 1 || flaggedInbox[0].ProviderID != "p2" {
		t.Fatalf("flagged inbox = %v", messageIDs(flaggedInbox))
	}
	none, err := s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb_a", FolderRole: domain.FolderInbox, UnreadOnly: true, FlaggedOnly: true, Limit: 10})
	noErr(t, err)
	if none == nil || len(none) != 0 {
		t.Fatalf("combined flags = %#v", none)
	}

	// Search: case-insensitive, LIKE escaping, recipient values, and no JSON key hits.
	cases := []struct {
		query string
		want  []string // provider IDs, mailbox/provider
	}{
		{"ALPHA", []string{"mb_a/p1"}},
		{"bob@example.com", []string{"mb_a/p1", "mb_a/p3", "mb_b/p1"}},
		{"100%", []string{"mb_a/p1"}},
		{"under_score", []string{"mb_a/p1"}},
		{"email", []string{"mb_a/p3"}},
		{"no-such-text", nil},
	}
	for _, tc := range cases {
		res, err := s.Messages().ListMessages(ctx, domain.MessageQuery{Search: tc.query, Limit: 10})
		noErr(t, err)
		gotKeys := make(map[string]bool, len(res))
		for _, m := range res {
			gotKeys[m.MailboxID+"/"+m.ProviderID] = true
		}
		if len(res) != len(tc.want) {
			t.Fatalf("search %q returned %d rows (%v), want %d (%v)", tc.query, len(res), gotKeys, len(tc.want), tc.want)
		}
		for _, key := range tc.want {
			if !gotKeys[key] {
				t.Fatalf("search %q missing %s (got %v)", tc.query, key, gotKeys)
			}
		}
	}

	// Retention pruning is mailbox-scoped and cascades memberships.
	noErr(t, s.Messages().UpsertMessages(ctx, []domain.MessageMeta{
		{MailboxID: "mb_prune", ProviderID: "old1", Subject: "old1", ReceivedAt: at(100), FolderIDs: []string{"INBOX"}},
		{MailboxID: "mb_prune", ProviderID: "old2", Subject: "old2", ReceivedAt: at(200), FolderIDs: []string{"INBOX"}},
		{MailboxID: "mb_prune", ProviderID: "new1", Subject: "new1", ReceivedAt: at(300), FolderIDs: []string{"INBOX"}},
	}))
	prunedIDs := []string{domain.MessageID("mb_prune", "old1"), domain.MessageID("mb_prune", "old2")}
	n, err := s.Messages().PruneMessages(ctx, "mb_prune", at(250))
	noErr(t, err)
	if n != 2 {
		t.Fatalf("pruned %d, want 2", n)
	}
	remaining, err := s.Messages().CountMessages(ctx, "mb_prune")
	noErr(t, err)
	if remaining != 1 {
		t.Fatalf("remaining after prune = %d", remaining)
	}
	for _, id := range prunedIDs {
		_, err := s.Messages().GetMessage(ctx, id)
		wantNotFound(t, err)
		var memberships int64
		noErr(t, s.queryRow(ctx, `SELECT COUNT(*) FROM message_folders WHERE message_id = ?`, id).Scan(&memberships))
		if memberships != 0 {
			t.Fatalf("pruned memberships for %s = %d", id, memberships)
		}
	}
	if countA, _ := s.Messages().CountMessages(ctx, "mb_a"); countA != 3 {
		t.Fatalf("mb_a affected by prune: %d", countA)
	}

	// Default and maximum list limits.
	const limitRows = 505
	bulk := make([]domain.MessageMeta, 0, limitRows)
	for i := 0; i < limitRows; i++ {
		bulk = append(bulk, domain.MessageMeta{
			MailboxID: "mb_limit", ProviderID: "p" + pad4(i), Subject: "bulk",
			ReceivedAt: at(1000), FolderIDs: []string{"INBOX"},
		})
	}
	noErr(t, s.Messages().UpsertMessages(ctx, bulk))
	def, err := s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb_limit"})
	noErr(t, err)
	if len(def) != 50 {
		t.Fatalf("default limit returned %d, want 50", len(def))
	}
	capped, err := s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb_limit", Limit: 900})
	noErr(t, err)
	if len(capped) != 500 {
		t.Fatalf("capped limit returned %d, want 500", len(capped))
	}
}

func pad4(n int) string {
	const digits = "0123456789"
	return string([]byte{
		digits[(n/1000)%10], digits[(n/100)%10], digits[(n/10)%10], digits[n%10],
	})
}

func testSyncStatesAndArrivals(t *testing.T, s *Store) {
	ctx := testCtx(t)
	_, err := s.SyncStates().GetSyncState(ctx, "mb_s", "inbox", "")
	wantNotFound(t, err)
	st1 := &domain.SyncState{
		MailboxID: "mb_s", Scope: "inbox", FolderID: "", Cursor: "c1",
		BaselineDone: false, LastSuccessAt: at(10), LastAttemptAt: at(9),
		LastError: "err", FailureCount: 2, NextRunAt: at(20),
		PossibleGap: true, GapNote: "gap", UpdatedAt: at(11),
	}
	st2 := &domain.SyncState{
		MailboxID: "mb_s", Scope: "folder", FolderID: "INBOX", Cursor: "c2",
		BaselineDone: true, LastSuccessAt: at(12), LastAttemptAt: at(11),
		NextRunAt: at(22), UpdatedAt: at(13),
	}
	stOther := &domain.SyncState{MailboxID: "mb_other", Scope: "inbox", Cursor: "x", UpdatedAt: at(1)}
	noErr(t, s.SyncStates().PutSyncState(ctx, st1))
	noErr(t, s.SyncStates().PutSyncState(ctx, st2))
	noErr(t, s.SyncStates().PutSyncState(ctx, stOther))
	got, err := s.SyncStates().GetSyncState(ctx, "mb_s", "inbox", "")
	noErr(t, err)
	if !reflect.DeepEqual(got, st1) {
		t.Fatalf("sync state mismatch:\n got %+v\nwant %+v", got, st1)
	}
	st1.Cursor = "c-next"
	st1.BaselineDone = true
	st1.UpdatedAt = at(15)
	noErr(t, s.SyncStates().PutSyncState(ctx, st1))
	got, err = s.SyncStates().GetSyncState(ctx, "mb_s", "inbox", "")
	noErr(t, err)
	if !reflect.DeepEqual(got, st1) {
		t.Fatalf("sync state upsert mismatch: %+v", got)
	}
	list, err := s.SyncStates().ListSyncStates(ctx, "mb_s")
	noErr(t, err)
	if len(list) != 2 || list[0].Scope != "folder" || list[1].Scope != "inbox" {
		t.Fatalf("sync state order = %+v", list)
	}
	otherList, err := s.SyncStates().ListSyncStates(ctx, "mb_other")
	noErr(t, err)
	if len(otherList) != 1 {
		t.Fatalf("other sync states = %+v", otherList)
	}
	noErr(t, s.SyncStates().DeleteSyncStates(ctx, "mb_s"))
	list, err = s.SyncStates().ListSyncStates(ctx, "mb_s")
	noErr(t, err)
	if list == nil || len(list) != 0 {
		t.Fatalf("sync states after delete = %#v", list)
	}
	if otherList, _ := s.SyncStates().ListSyncStates(ctx, "mb_other"); len(otherList) != 1 {
		t.Fatalf("other sync state deleted")
	}

	// Arrivals ledger.
	rec := &domain.ArrivalRecord{
		ID: "arr1", MailboxID: "mb_a", MessageID: "msg1", ProviderID: "prov1",
		Kind: "arrival", Decision: "notified", RuleID: "rule1",
		DestinationIDs: []string{"dest1"}, NotificationJobIDs: nil,
		ReceivedAt: at(100), RecordedAt: at(101),
	}
	inserted, existing, err := s.Arrivals().ClaimArrival(ctx, rec)
	noErr(t, err)
	if !inserted || existing != nil {
		t.Fatalf("first claim inserted=%v existing=%v", inserted, existing)
	}
	dup := &domain.ArrivalRecord{
		ID: "arr2", MailboxID: "mb_a", MessageID: "msg-other", ProviderID: "prov1",
		Kind: "baseline", Decision: "muted", ReceivedAt: at(99), RecordedAt: at(99),
	}
	inserted, existing, err = s.Arrivals().ClaimArrival(ctx, dup)
	noErr(t, err)
	if inserted || existing == nil || existing.ID != "arr1" || existing.Decision != "notified" {
		t.Fatalf("duplicate claim inserted=%v existing=%+v", inserted, existing)
	}
	if existing.DestinationIDs == nil || existing.NotificationJobIDs != nil {
		t.Fatalf("arrival slice nil/empty mismatch: %+v", existing)
	}
	gotRec, err := s.Arrivals().GetArrivalByProviderID(ctx, "mb_a", "prov1")
	noErr(t, err)
	if !reflect.DeepEqual(gotRec, existing) {
		t.Fatalf("get arrival mismatch: %+v vs %+v", gotRec, existing)
	}
	_, err = s.Arrivals().GetArrivalByProviderID(ctx, "mb_a", "missing")
	wantNotFound(t, err)
	err = s.Arrivals().InsertArrival(ctx, dup)
	wantUniqueConflict(t, err)
	rec2 := &domain.ArrivalRecord{
		ID: "arr3", MailboxID: "mb_a", MessageID: "msg3", ProviderID: "prov3",
		Kind: "arrival", Decision: "no_destination", ReceivedAt: at(200), RecordedAt: at(201),
	}
	noErr(t, s.Arrivals().InsertArrival(ctx, rec2))
	noErr(t, s.Arrivals().SetArrivalJobs(ctx, "arr1", []string{"d2", "d3"}, []string{"j1", "j2"}))
	gotRec, err = s.Arrivals().GetArrivalByProviderID(ctx, "mb_a", "prov1")
	noErr(t, err)
	if !strSlicesEqual(gotRec.DestinationIDs, []string{"d2", "d3"}) || !strSlicesEqual(gotRec.NotificationJobIDs, []string{"j1", "j2"}) {
		t.Fatalf("arrival jobs = %+v", gotRec)
	}
	err = s.Arrivals().SetArrivalJobs(ctx, "missing", nil, nil)
	wantNotFound(t, err)
	arrivals, err := s.Arrivals().ListArrivals(ctx, "mb_a", 10)
	noErr(t, err)
	if len(arrivals) != 2 || arrivals[0].ID != "arr3" || arrivals[1].ID != "arr1" {
		t.Fatalf("arrivals order = %+v", arrivals)
	}
	limited, err := s.Arrivals().ListArrivals(ctx, "mb_a", 1)
	noErr(t, err)
	if len(limited) != 1 || limited[0].ID != "arr3" {
		t.Fatalf("limited arrivals = %+v", limited)
	}
	noErr(t, s.Arrivals().DeleteArrivals(ctx, "mb_a"))
	arrivals, err = s.Arrivals().ListArrivals(ctx, "mb_a", 10)
	noErr(t, err)
	if arrivals == nil || len(arrivals) != 0 {
		t.Fatalf("arrivals after delete = %#v", arrivals)
	}
	otherRec := &domain.ArrivalRecord{ID: "arr-o", MailboxID: "mb_o", ProviderID: "po", Kind: "arrival", Decision: "baseline", RecordedAt: at(1)}
	noErr(t, s.Arrivals().InsertArrival(ctx, otherRec))
	noErr(t, s.Arrivals().DeleteArrivals(ctx, "mb_o"))
}

func testSettings(t *testing.T, s *Store) {
	ctx := testCtx(t)
	_, err := s.Settings().Get(ctx, "global", "global", "missing")
	wantNotFound(t, err)
	one := &domain.Setting{Scope: "global", OwnerID: "global", Key: "b.key", Value: `"one"`, UpdatedAt: at(10)}
	two := &domain.Setting{Scope: "global", OwnerID: "global", Key: "a.key", Value: `"two"`, UpdatedAt: at(11)}
	noErr(t, s.Settings().Put(ctx, one))
	noErr(t, s.Settings().Put(ctx, two))
	got, err := s.Settings().Get(ctx, "global", "global", "a.key")
	noErr(t, err)
	if !reflect.DeepEqual(got, two) {
		t.Fatalf("setting = %+v", got)
	}
	one.Value = `"updated"`
	one.UpdatedAt = at(20)
	noErr(t, s.Settings().Put(ctx, one))
	got, err = s.Settings().Get(ctx, "global", "global", "b.key")
	noErr(t, err)
	if got.Value != `"updated"` || !got.UpdatedAt.Equal(at(20)) {
		t.Fatalf("updated setting = %+v", got)
	}
	list, err := s.Settings().List(ctx, "global", "global")
	noErr(t, err)
	if len(list) != 2 || list[0].Key != "a.key" || list[1].Key != "b.key" {
		t.Fatalf("settings order = %+v", list)
	}
	list, err = s.Settings().List(ctx, "mailbox", "mb1")
	noErr(t, err)
	if list == nil || len(list) != 0 {
		t.Fatalf("empty settings list = %#v", list)
	}
	noErr(t, s.Settings().Delete(ctx, "global", "global", "a.key"))
	noErr(t, s.Settings().Delete(ctx, "global", "global", "a.key"))
	_, err = s.Settings().Get(ctx, "global", "global", "a.key")
	wantNotFound(t, err)

	mb1Setting := &domain.Setting{Scope: "mailbox", OwnerID: "mb1", Key: "appearance.theme", Value: `"dark"`, UpdatedAt: at(30)}
	mb2Setting := &domain.Setting{Scope: "mailbox", OwnerID: "mb2", Key: "appearance.theme", Value: `"light"`, UpdatedAt: at(31)}
	noErr(t, s.Settings().Put(ctx, mb1Setting))
	noErr(t, s.Settings().Put(ctx, mb2Setting))
	noErr(t, s.Settings().DeleteOwner(ctx, "mb1"))
	_, err = s.Settings().Get(ctx, "mailbox", "mb1", "appearance.theme")
	wantNotFound(t, err)
	got, err = s.Settings().Get(ctx, "mailbox", "mb2", "appearance.theme")
	noErr(t, err)
	if got.Value != `"light"` {
		t.Fatalf("mb2 setting = %+v", got)
	}
	noErr(t, s.Settings().DeleteOwner(ctx, "does-not-exist"))
}

func testDrafts(t *testing.T, s *Store) {
	ctx := testCtx(t)
	d := &domain.Draft{
		ID: "dr1", MailboxID: "mb1", Version: 1, Mode: "rich", Subject: "Hello",
		To:       []domain.Address{{Name: "Bob", Email: "bob@example.com"}},
		Cc:       []domain.Address{},
		Bcc:      nil,
		FromName: "Alice Sender", FromEmail: "sender@example.com",
		ReplyTo: "reply@example.com", InReplyTo: "<in@example.com>",
		References: "<ref@example.com>", BodyHTML: "<p>hi</p>", BodyText: "hi",
		QuoteHTML: "<blockquote>q</blockquote>", QuoteText: "q",
		InlineUploadIDs:  []string{"u1", "u2"},
		AttachmentIDs:    nil,
		Status:           "draft",
		SignatureAuto:    true,
		UnsubscribeDraft: false,
		Priority:         "high",
		RequestReceipt:   true,
		CreatedAt:        at(10), UpdatedAt: at(11),
	}
	noErr(t, s.Drafts().CreateDraft(ctx, d))
	err := s.Drafts().CreateDraft(ctx, d)
	wantUniqueConflict(t, err)
	got, err := s.Drafts().GetDraft(ctx, "dr1")
	noErr(t, err)
	if !reflect.DeepEqual(got, d) {
		t.Fatalf("draft mismatch:\n got %+v\nwant %+v", got, d)
	}
	if got.Cc == nil || got.Bcc != nil || got.AttachmentIDs != nil {
		t.Fatalf("draft nil/empty preservation failed: %+v", got)
	}

	wrong := *d
	wrong.Subject = "Should not apply"
	err = s.Drafts().UpdateDraft(ctx, &wrong, 0)
	wantConflict(t, err)
	got, _ = s.Drafts().GetDraft(ctx, "dr1")
	if got.Subject != "Hello" || got.Version != 1 {
		t.Fatalf("failed update changed draft: %+v", got)
	}

	upd := *d
	upd.Version = 2
	upd.Subject = "Updated"
	upd.Bcc = []domain.Address{{Email: "bcc@example.com"}}
	upd.FromName = "Bob Sender"
	upd.FromEmail = "bob@example.com"
	upd.Priority = "low"
	upd.RequestReceipt = false
	upd.UpdatedAt = at(20)
	noErr(t, s.Drafts().UpdateDraft(ctx, &upd, 1))
	got, err = s.Drafts().GetDraft(ctx, "dr1")
	noErr(t, err)
	if !reflect.DeepEqual(got, &upd) {
		t.Fatalf("draft update mismatch:\n got %+v\nwant %+v", got, &upd)
	}
	noErr(t, s.Drafts().UpdateDraft(ctx, &upd, 2))
	missing := upd
	missing.ID = "missing"
	err = s.Drafts().UpdateDraft(ctx, &missing, 2)
	wantNotFound(t, err)
	_, err = s.Drafts().GetDraft(ctx, "missing")
	wantNotFound(t, err)

	d2 := *d
	d2.ID = "dr2"
	d2.Subject = "Two"
	d2.CreatedAt = at(12)
	d2.UpdatedAt = at(30)
	noErr(t, s.Drafts().CreateDraft(ctx, &d2))
	d3 := *d
	d3.ID = "dr3"
	d3.MailboxID = "mb2"
	d3.Subject = "Three"
	d3.CreatedAt = at(13)
	d3.UpdatedAt = at(25)
	noErr(t, s.Drafts().CreateDraft(ctx, &d3))

	list, err := s.Drafts().ListDrafts(ctx, "mb1", 10, 0)
	noErr(t, err)
	if len(list) != 2 || list[0].ID != "dr2" || list[1].ID != "dr1" {
		t.Fatalf("draft list mb1 = %+v", list)
	}
	list, err = s.Drafts().ListDrafts(ctx, "", 10, 0)
	noErr(t, err)
	if len(list) != 3 || list[0].ID != "dr2" || list[1].ID != "dr3" || list[2].ID != "dr1" {
		t.Fatalf("draft list all = %+v", list)
	}
	list, err = s.Drafts().ListDrafts(ctx, "", 1, 1)
	noErr(t, err)
	if len(list) != 1 || list[0].ID != "dr3" {
		t.Fatalf("draft page = %+v", list)
	}
	count, err := s.Drafts().CountDraftsByMailbox(ctx, "mb1")
	noErr(t, err)
	if count != 2 {
		t.Fatalf("draft count mb1 = %d", count)
	}
	count, err = s.Drafts().CountDraftsByMailbox(ctx, "mb2")
	noErr(t, err)
	if count != 1 {
		t.Fatalf("draft count mb2 = %d", count)
	}
	count, err = s.Drafts().CountDraftsByMailbox(ctx, "missing")
	noErr(t, err)
	if count != 0 {
		t.Fatalf("draft count missing = %d", count)
	}
	// Editable counts ignore rows in other lifecycle states, while the
	// mailbox maintenance count still includes every draft row.
	sent := *d
	sent.ID = "dr_sent"
	sent.Status = "sent"
	sent.UpdatedAt = at(31)
	noErr(t, s.Drafts().CreateDraft(ctx, &sent))
	discarded := *d
	discarded.ID = "dr_discarded"
	discarded.MailboxID = "mb2"
	discarded.Status = "discarded"
	discarded.UpdatedAt = at(32)
	noErr(t, s.Drafts().CreateDraft(ctx, &discarded))
	for _, tc := range []struct {
		mailboxID string
		want      int
	}{
		{"mb1", 3},
		{"mb2", 2},
	} {
		got, err := s.Drafts().CountDraftsByMailbox(ctx, tc.mailboxID)
		noErr(t, err)
		if got != tc.want {
			t.Fatalf("CountDraftsByMailbox(%q) = %d, want %d", tc.mailboxID, got, tc.want)
		}
	}
	for _, tc := range []struct {
		mailboxID string
		want      int
	}{
		{"mb1", 2},
		{"mb2", 1},
		{"", 3},
		{"missing", 0},
	} {
		got, err := s.Drafts().CountEditableDrafts(ctx, tc.mailboxID)
		noErr(t, err)
		if got != tc.want {
			t.Fatalf("CountEditableDrafts(%q) = %d, want %d", tc.mailboxID, got, tc.want)
		}
	}
	empty, err := s.Drafts().ListDrafts(ctx, "missing", 10, 0)
	noErr(t, err)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty drafts = %#v", empty)
	}
	noErr(t, s.Drafts().DeleteDraft(ctx, "dr3"))
	noErr(t, s.Drafts().DeleteDraft(ctx, "dr3"))
	_, err = s.Drafts().GetDraft(ctx, "dr3")
	wantNotFound(t, err)
}

func testUploads(t *testing.T, s *Store) {
	ctx := testCtx(t)
	u1 := &domain.Upload{
		ID: "u1", MailboxID: "mb1", DraftID: "dr1", Filename: "a.png",
		ContentType: "image/png", Size: 100, Inline: true, SHA256: "sha1",
		StorageKey: "priv/u1", CreatedAt: at(10), UpdatedAt: at(11),
	}
	u2 := &domain.Upload{
		ID: "u2", MailboxID: "mb1", DraftID: "dr1", Filename: "b.pdf",
		ContentType: "application/pdf", Size: 200, Inline: false, SHA256: "sha2",
		StorageKey: "priv/u2", CreatedAt: at(12), UpdatedAt: at(13),
	}
	u3 := &domain.Upload{
		ID: "u3", MailboxID: "global", DraftID: "", Filename: "sig.png",
		ContentType: "image/png", Size: 50, Inline: true, SHA256: "sha3",
		StorageKey: "priv/u3", CreatedAt: at(14), UpdatedAt: at(15),
	}
	noErr(t, s.Uploads().CreateUpload(ctx, u1))
	noErr(t, s.Uploads().CreateUpload(ctx, u2))
	noErr(t, s.Uploads().CreateUpload(ctx, u3))
	err := s.Uploads().CreateUpload(ctx, u1)
	wantUniqueConflict(t, err)
	got, err := s.Uploads().GetUpload(ctx, "u1")
	noErr(t, err)
	if !reflect.DeepEqual(got, u1) {
		t.Fatalf("upload mismatch:\n got %+v\nwant %+v", got, u1)
	}
	_, err = s.Uploads().GetUpload(ctx, "missing")
	wantNotFound(t, err)

	list, err := s.Uploads().ListUploads(ctx, "dr1")
	noErr(t, err)
	if len(list) != 2 || list[0].ID != "u1" || list[1].ID != "u2" {
		t.Fatalf("draft uploads = %+v", list)
	}
	list, err = s.Uploads().ListUploads(ctx, "")
	noErr(t, err)
	if len(list) != 1 || list[0].ID != "u3" {
		t.Fatalf("unassigned uploads = %+v", list)
	}
	list, err = s.Uploads().ListAllUploads(ctx)
	noErr(t, err)
	if len(list) != 3 || list[0].ID != "u1" || list[1].ID != "u2" || list[2].ID != "u3" {
		t.Fatalf("all uploads = %+v", list)
	}
	upd := *u1
	upd.Filename = "renamed.png"
	upd.Size = 150
	upd.UpdatedAt = at(20)
	noErr(t, s.Uploads().UpdateUpload(ctx, &upd))
	got, err = s.Uploads().GetUpload(ctx, "u1")
	noErr(t, err)
	if !reflect.DeepEqual(got, &upd) {
		t.Fatalf("updated upload mismatch: %+v", got)
	}
	missing := upd
	missing.ID = "missing"
	err = s.Uploads().UpdateUpload(ctx, &missing)
	wantNotFound(t, err)
	noErr(t, s.Uploads().SetUploadDraft(ctx, "u3", "dr2"))
	list, err = s.Uploads().ListUploads(ctx, "dr2")
	noErr(t, err)
	if len(list) != 1 || list[0].ID != "u3" {
		t.Fatalf("moved upload = %+v", list)
	}
	list, err = s.Uploads().ListUploads(ctx, "")
	noErr(t, err)
	if list == nil || len(list) != 0 {
		t.Fatalf("unassigned after move = %#v", list)
	}
	err = s.Uploads().SetUploadDraft(ctx, "missing", "dr2")
	wantNotFound(t, err)
	noErr(t, s.Uploads().DeleteUpload(ctx, "u2"))
	noErr(t, s.Uploads().DeleteUpload(ctx, "u2"))
	_, err = s.Uploads().GetUpload(ctx, "u2")
	wantNotFound(t, err)
	list, _ = s.Uploads().ListUploads(ctx, "dr1")
	if len(list) != 1 || list[0].ID != "u1" {
		t.Fatalf("uploads after delete = %+v", list)
	}
}
