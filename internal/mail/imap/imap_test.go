package imap

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"mail/internal/bootstrap"
	"mail/internal/domain"
	"mail/internal/outbound"
)

func mustProvider(t *testing.T, cfg Config) domain.Provider {
	t.Helper()
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func folderByName(t *testing.T, folders []domain.Folder, name string) domain.Folder {
	t.Helper()
	for _, f := range folders {
		if f.ProviderID == name {
			return f
		}
	}
	t.Fatalf("folder %q not found in %+v", name, folders)
	return domain.Folder{}
}

func TestConfigValidation(t *testing.T) {
	valid := testConfig(&testIMAPServer{host: "127.0.0.1", port: 993, mode: "tls", ca: nil}, &testSMTPServer{host: "127.0.0.1", port: 587, mode: "tls", ca: nil}, "")
	// A nil CA makes testClientTLS an empty pool, which is fine for config validation.
	if _, err := New(valid); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	adapterVal, err := New(valid)
	if err != nil {
		t.Fatal(err)
	}
	a := adapterVal.(*adapter)
	if a.sentPolicy != "server" {
		t.Fatalf("default sent policy = %q", a.sentPolicy)
	}
	if a.timeout != 3*time.Second {
		t.Fatalf("timeout = %v", a.timeout)
	}

	cases := []struct {
		name   string
		mutate func(c *Config)
	}{
		{"missing imap config", func(c *Config) { c.Config.IMAP = nil }},
		{"missing smtp config", func(c *Config) { c.Config.SMTP = nil }},
		{"empty imap host", func(c *Config) { c.Config.IMAP.Host = "" }},
		{"imap host with space", func(c *Config) { c.Config.IMAP.Host = "bad host" }},
		{"imap host with scheme", func(c *Config) { c.Config.IMAP.Host = "imap://x" }},
		{"imap port low", func(c *Config) { c.Config.IMAP.Port = 0 }},
		{"imap port high", func(c *Config) { c.Config.IMAP.Port = 70000 }},
		{"imap tls mode plain", func(c *Config) { c.Config.IMAP.TLSMode = "plain" }},
		{"imap tls mode none", func(c *Config) { c.Config.IMAP.TLSMode = "none" }},
		{"imap tls mode empty", func(c *Config) { c.Config.IMAP.TLSMode = "" }},
		{"imap username empty", func(c *Config) { c.Config.IMAP.Username = "  " }},
		{"imap password missing", func(c *Config) { c.Secrets.IMAPPassword = "" }},
		{"smtp host empty", func(c *Config) { c.Config.SMTP.Host = "" }},
		{"smtp port invalid", func(c *Config) { c.Config.SMTP.Port = -1 }},
		{"smtp tls mode plaintext", func(c *Config) { c.Config.SMTP.TLSMode = "plaintext" }},
		{"smtp username empty", func(c *Config) { c.Config.SMTP.Username = "" }},
		{"invalid sent policy", func(c *Config) { c.Config.SentPolicy = "weird" }},
		{"invalid imap sent policy", func(c *Config) { c.Config.IMAP.SentPolicy = "provider" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := valid
			imapCfg := *valid.Config.IMAP
			smtpCfg := *valid.Config.SMTP
			cfg.Config.IMAP = &imapCfg
			cfg.Config.SMTP = &smtpCfg
			tc.mutate(&cfg)
			_, err := New(cfg)
			if err == nil {
				t.Fatalf("expected error")
			}
			if strings.Contains(err.Error(), "imap-secret") || strings.Contains(err.Error(), "smtp-secret") {
				t.Fatalf("validation error leaked a secret: %v", err)
			}
		})
	}

	// Effective sent policy can come from IMAPConfig when ProviderConfig is empty.
	cfg := valid
	imapCfg := *valid.Config.IMAP
	cfg.Config.IMAP = &imapCfg
	cfg.Config.IMAP.SentPolicy = "append"
	cfg.Config.SentPolicy = ""
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New append policy: %v", err)
	}
	if p.(*adapter).sentPolicy != "append" {
		t.Fatalf("effective sent policy = %q", p.(*adapter).sentPolicy)
	}
}

func TestListFoldersRolesCountsHierarchyAndBoundary(t *testing.T) {
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 100)
	b.addMessage("INBOX", testMsgSpec{Subject: "one", FromEmail: "a@example.org", Flags: []imap.Flag{imap.FlagSeen}})
	b.addMessage("INBOX", testMsgSpec{Subject: "two", FromEmail: "a@example.org", Flags: []imap.Flag{imap.FlagFlagged}})
	b.addMessage("INBOX", testMsgSpec{Subject: "three", FromEmail: "a@example.org"})
	b.addMailbox("Mapped Sent", 101)
	b.addMessage("Mapped Sent", testMsgSpec{Subject: "sent", FromEmail: "a@example.org"})
	b.addMailbox("Sent Items", 102, imap.MailboxAttrSent)
	b.addMailbox("Drafts", 103)
	b.addMessage("Drafts", testMsgSpec{Subject: "draft", FromEmail: "a@example.org"})
	b.addMailbox("Deleted", 104)
	b.addMailbox("Spam", 105)
	b.addMessage("Spam", testMsgSpec{Subject: "spam1", FromEmail: "x@example.org"})
	b.addMessage("Spam", testMsgSpec{Subject: "spam2", FromEmail: "x@example.org", Flags: []imap.Flag{imap.FlagSeen}})
	b.addMailbox("All Saved", 106, imap.MailboxAttrArchive)
	b.addMailbox("Projects", 107)
	b.addMailbox("Projects/Work", 108)
	b.addMessage("Projects/Work", testMsgSpec{Subject: "work", FromEmail: "a@example.org"})
	srv := startTestIMAPServer(t, b, "tls", true)

	cfg := testConfig(srv, nil, "server")
	cfg.Config.FolderMapping = map[string]string{"sent": "Mapped Sent"}
	p := mustProvider(t, cfg)
	defer p.Close()
	ctx := context.Background()

	folders, err := p.ListFolders(ctx)
	if err != nil {
		t.Fatalf("ListFolders: %v", err)
	}
	if len(folders) != 9 {
		t.Fatalf("folders len = %d, %+v", len(folders), folders)
	}
	// INBOX must be first; role order then name.
	if folders[0].ProviderID != "INBOX" || folders[0].Role != domain.FolderInbox {
		t.Fatalf("first folder = %+v", folders[0])
	}
	for i := 1; i < len(folders); i++ {
		if roleRank(folders[i-1].Role) > roleRank(folders[i].Role) {
			t.Fatalf("role order violated: %+v then %+v", folders[i-1], folders[i])
		}
	}
	// SortOrder deterministic.
	for i, f := range folders {
		if f.SortOrder != i {
			t.Fatalf("folder %s sortOrder=%d want %d", f.ProviderID, f.SortOrder, i)
		}
	}
	inbox := folderByName(t, folders, "INBOX")
	if inbox.Role != domain.FolderInbox || inbox.TotalCount != 3 || inbox.UnreadCount != 2 || !inbox.CountsKnown {
		t.Fatalf("inbox = %+v", inbox)
	}
	if inbox.ID != folderID("mb_test", "INBOX") || !strings.HasPrefix(inbox.ID, "imf_") {
		t.Fatalf("inbox id = %q", inbox.ID)
	}
	mapped := folderByName(t, folders, "Mapped Sent")
	if mapped.Role != domain.FolderSent {
		t.Fatalf("mapped sent role = %q", mapped.Role)
	}
	sentItems := folderByName(t, folders, "Sent Items")
	if sentItems.Role == domain.FolderSent {
		t.Fatalf("mapping should take precedence; Sent Items still sent")
	}
	if folderByName(t, folders, "Drafts").Role != domain.FolderDrafts {
		t.Fatalf("Drafts role mismatch")
	}
	if folderByName(t, folders, "Deleted").Role != domain.FolderTrash {
		t.Fatalf("Deleted role mismatch")
	}
	spam := folderByName(t, folders, "Spam")
	if spam.Role != domain.FolderJunk || spam.TotalCount != 2 || spam.UnreadCount != 1 || !spam.CountsKnown {
		t.Fatalf("spam = %+v", spam)
	}
	archive := folderByName(t, folders, "All Saved")
	if archive.Role != domain.FolderArchive {
		t.Fatalf("special-use archive role = %q", archive.Role)
	}
	work := folderByName(t, folders, "Projects/Work")
	if work.ParentID != folderID("mb_test", "Projects") {
		t.Fatalf("nested parent = %q want %q", work.ParentID, folderID("mb_test", "Projects"))
	}
	if folderByName(t, folders, "Projects").ParentID != "" {
		t.Fatalf("top-level parent should be empty")
	}

	// Status failure for one folder is tolerated.
	b.mu.Lock()
	b.failStatus["Deleted"] = true
	b.mu.Unlock()
	folders2, err := p.ListFolders(ctx)
	if err != nil {
		t.Fatalf("ListFolders with status failure: %v", err)
	}
	del := folderByName(t, folders2, "Deleted")
	if del.CountsKnown || del.TotalCount != 0 || del.UnreadCount != 0 {
		t.Fatalf("failed status folder = %+v", del)
	}
	if !folderByName(t, folders2, "INBOX").CountsKnown {
		t.Fatalf("other folder status should still succeed")
	}
	// Deterministic IDs across calls.
	if folderByName(t, folders2, "INBOX").ID != inbox.ID {
		t.Fatalf("folder ID not deterministic")
	}

	boundary, err := p.CaptureBoundary(ctx, "")
	if err != nil {
		t.Fatalf("CaptureBoundary: %v", err)
	}
	var cur syncCursor
	if err := json.Unmarshal(boundary, &cur); err != nil {
		t.Fatalf("boundary json: %v (%s)", err, boundary)
	}
	if cur.UIDValidity != 100 || cur.UIDNext != 4 || cur.Folder != "INBOX" {
		t.Fatalf("boundary = %+v", cur)
	}
	if _, err := p.CaptureBoundary(ctx, "Missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing folder CaptureBoundary err = %v", err)
	}

	// All connections were closed via LOGOUT.
	_, opened, _, _, _, _ := b.counters()
	waitFor(t, 2*time.Second, func() bool {
		_, _, closed, _, _, _ := b.counters()
		return closed >= opened && opened > 0
	}, "imap sessions closed")
}

func TestCapabilitiesDetectionAndMapping(t *testing.T) {
	ctx := context.Background()

	t.Run("move and detected folders", func(t *testing.T) {
		b := newTestIMAPBackend()
		b.addMailbox("INBOX", 200)
		b.addMailbox("Archive", 201)
		b.addMailbox("Trash", 202)
		srv := startTestIMAPServer(t, b, "tls", true)
		p := mustProvider(t, testConfig(srv, nil, "server"))
		defer p.Close()
		caps, err := p.Capabilities(ctx)
		if err != nil {
			t.Fatalf("Capabilities: %v", err)
		}
		if caps.Provider != "imap" || caps.Move != true || caps.Archive != true || caps.Trash != true ||
			caps.Labels != false || caps.Flags != true || caps.Search != true || caps.BodySearch != true ||
			caps.OneClickUnsubscribe != true || caps.ReadReceipts != true || caps.RawDownload != true ||
			caps.MaxSendBytes != maxSendBytes {
			t.Fatalf("caps = %+v", caps)
		}
	})

	t.Run("no move and special-use archive only", func(t *testing.T) {
		b := newTestIMAPBackend()
		b.addMailbox("INBOX", 210)
		b.addMailbox("All Saved", 211, imap.MailboxAttrArchive)
		srv := startTestIMAPServer(t, b, "tls", false)
		cfg := testConfig(srv, nil, "server")
		p := mustProvider(t, cfg)
		defer p.Close()
		caps, err := p.Capabilities(ctx)
		if err != nil {
			t.Fatalf("Capabilities: %v", err)
		}
		if caps.Move || !caps.Archive || caps.Trash {
			t.Fatalf("caps = %+v", caps)
		}
	})

	t.Run("mapping enables roles without folders", func(t *testing.T) {
		b := newTestIMAPBackend()
		b.addMailbox("INBOX", 220)
		srv := startTestIMAPServer(t, b, "tls", false)
		cfg := testConfig(srv, nil, "server")
		cfg.Config.FolderMapping = map[string]string{"archive": "Configured Archive", "trash": "Configured Trash"}
		p := mustProvider(t, cfg)
		defer p.Close()
		caps, err := p.Capabilities(ctx)
		if err != nil {
			t.Fatalf("Capabilities: %v", err)
		}
		if !caps.Archive || !caps.Trash || caps.Move {
			t.Fatalf("caps = %+v", caps)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		b := newTestIMAPBackend()
		b.addMailbox("INBOX", 230)
		srv := startTestIMAPServer(t, b, "tls", false)
		p := mustProvider(t, testConfig(srv, nil, "server"))
		defer p.Close()
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := p.Capabilities(cctx); err == nil {
			t.Fatalf("expected capabilities error on canceled context")
		}
	})
}

func TestSyncBaselineIncrementalPaginationAndRebuild(t *testing.T) {
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 500)
	base := time.Date(2025, 2, 1, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		b.addMessage("INBOX", testMsgSpec{
			Subject:      "message",
			FromEmail:    "sender@example.org",
			Date:         base.Add(time.Duration(i) * time.Hour),
			InternalDate: base.Add(time.Duration(i) * time.Hour),
		})
	}
	srv := startTestIMAPServer(t, b, "tls", true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	ctx := context.Background()

	boundary, err := p.CaptureBoundary(ctx, "INBOX")
	if err != nil {
		t.Fatalf("CaptureBoundary: %v", err)
	}
	var state syncCursor
	if err := json.Unmarshal(boundary, &state); err != nil {
		t.Fatalf("boundary json: %v", err)
	}
	if state.UIDValidity != 500 || state.UIDNext != 6 {
		t.Fatalf("state = %+v", state)
	}

	// Baseline pages newest-first without alerting.
	res1, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "INBOX", Baseline: true, State: boundary, Limit: 2})
	if err != nil {
		t.Fatalf("baseline page1: %v", err)
	}
	if res1.Done || res1.NextPageToken == "" || len(res1.Events) != 2 {
		t.Fatalf("baseline page1 = %+v", res1)
	}
	if res1.Events[0].Kind != domain.SyncEventBaseline || res1.Events[1].Kind != domain.SyncEventBaseline {
		t.Fatalf("baseline event kinds = %+v", res1.Events)
	}
	ref10, _ := decodeProviderID(res1.Events[0].Message.ProviderID)
	ref11, _ := decodeProviderID(res1.Events[1].Message.ProviderID)
	if ref10.UID != 5 || ref11.UID != 4 {
		t.Fatalf("baseline order = %+v %+v", ref10, ref11)
	}
	if len(res1.Boundary) == 0 {
		t.Fatalf("baseline boundary should be set")
	}

	res2, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "INBOX", Baseline: true, State: boundary, PageToken: res1.NextPageToken, Limit: 2})
	if err != nil {
		t.Fatalf("baseline page2: %v", err)
	}
	if res2.Done || len(res2.Events) != 2 {
		t.Fatalf("baseline page2 = %+v", res2)
	}
	if uidOf(t, res2.Events[0]) != 3 || uidOf(t, res2.Events[1]) != 2 {
		t.Fatalf("baseline page2 uids mismatch")
	}
	res3, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "INBOX", Baseline: true, State: boundary, PageToken: res2.NextPageToken, Limit: 2})
	if err != nil {
		t.Fatalf("baseline page3: %v", err)
	}
	if !res3.Done || len(res3.Events) != 1 || uidOf(t, res3.Events[0]) != 1 {
		t.Fatalf("baseline page3 = %+v", res3)
	}
	var completed syncCursor
	if err := json.Unmarshal(res3.CompletedCursor, &completed); err != nil {
		t.Fatalf("completed cursor: %v (%s)", err, res3.CompletedCursor)
	}
	if completed.UIDValidity != 500 || completed.UIDNext != 6 {
		t.Fatalf("baseline completed cursor = %+v", completed)
	}

	// New messages arrive after the captured boundary.
	b.addMessage("INBOX", testMsgSpec{Subject: "six", FromEmail: "sender@example.org", InternalDate: base.Add(6 * time.Hour)})
	b.addMessage("INBOX", testMsgSpec{Subject: "seven", FromEmail: "sender@example.org", InternalDate: base.Add(7 * time.Hour)})

	inc1, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "INBOX", Baseline: false, State: boundary, Limit: 1})
	if err != nil {
		t.Fatalf("incremental page1: %v", err)
	}
	if inc1.Done || inc1.NextPageToken == "" || len(inc1.Events) != 1 {
		t.Fatalf("incremental page1 = %+v", inc1)
	}
	ev := inc1.Events[0]
	if ev.Kind != domain.SyncEventArrival || ev.Reason != "new_uid" {
		t.Fatalf("incremental event = %+v", ev)
	}
	if uidOf(t, ev) != 6 {
		t.Fatalf("incremental page1 uid = %d", uidOf(t, ev))
	}
	inc2, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "INBOX", Baseline: false, State: boundary, PageToken: inc1.NextPageToken, Limit: 1})
	if err != nil {
		t.Fatalf("incremental page2: %v", err)
	}
	if !inc2.Done || len(inc2.Events) != 1 || uidOf(t, inc2.Events[0]) != 7 {
		t.Fatalf("incremental page2 = %+v", inc2)
	}
	var cursorNow syncCursor
	if err := json.Unmarshal(inc2.CompletedCursor, &cursorNow); err != nil {
		t.Fatalf("incremental cursor: %v", err)
	}
	if cursorNow.UIDValidity != 500 || cursorNow.UIDNext != 8 {
		t.Fatalf("incremental completed cursor = %+v", cursorNow)
	}

	// No new messages still advances/returns a completed cursor.
	inc3, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "INBOX", State: inc2.CompletedCursor})
	if err != nil {
		t.Fatalf("incremental empty: %v", err)
	}
	if !inc3.Done || len(inc3.Events) != 0 {
		t.Fatalf("incremental empty = %+v", inc3)
	}
	var cursorSame syncCursor
	if err := json.Unmarshal(inc3.CompletedCursor, &cursorSame); err != nil || cursorSame.UIDNext != 8 {
		t.Fatalf("incremental empty cursor = %+v err=%v", cursorSame, err)
	}

	// Invalid/empty cursor.
	invalid, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "INBOX", State: json.RawMessage(`not-json`)})
	if err != nil {
		t.Fatalf("invalid cursor err: %v", err)
	}
	if !invalid.NeedRebuild || invalid.RebuildReason != "invalid_cursor" || !invalid.Done || len(invalid.Events) != 0 {
		t.Fatalf("invalid cursor result = %+v", invalid)
	}
	emptyState, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "INBOX", State: nil})
	if err != nil || !emptyState.NeedRebuild || emptyState.RebuildReason != "invalid_cursor" {
		t.Fatalf("empty cursor result = %+v err=%v", emptyState, err)
	}

	// Invalid page token is an error, not a fake empty page.
	badToken, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "INBOX", Baseline: true, State: boundary, PageToken: "!!!"})
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad token err = %v result=%+v", err, badToken)
	}

	// UIDVALIDITY change requests a rebuild with a possible gap.
	b.setUIDValidity("INBOX", 501)
	rebuild, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "INBOX", State: inc2.CompletedCursor})
	if err != nil {
		t.Fatalf("uidvalidity change err: %v", err)
	}
	if !rebuild.NeedRebuild || rebuild.RebuildReason != "uidvalidity_changed" || !rebuild.PossibleGap || !rebuild.Done || len(rebuild.Events) != 0 {
		t.Fatalf("uidvalidity rebuild = %+v", rebuild)
	}

	// UIDNEXT regression also requests a rebuild.
	b.setUIDValidity("INBOX", 500)
	regressed, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "INBOX", State: json.RawMessage(`{"uidValidity":500,"uidNext":99}`)})
	if err != nil {
		t.Fatalf("uidnext regression err: %v", err)
	}
	if !regressed.NeedRebuild || regressed.RebuildReason != "uidnext_regressed" || !regressed.PossibleGap || !regressed.Done {
		t.Fatalf("uidnext regression = %+v", regressed)
	}

	// Folder mismatch is rejected as rebuild.
	folderMismatch, err := p.SyncPage(ctx, domain.SyncPageRequest{FolderID: "Other", State: boundary})
	if err != nil || !folderMismatch.NeedRebuild || !folderMismatch.Done {
		t.Fatalf("folder mismatch = %+v err=%v", folderMismatch, err)
	}

	// Baseline with no messages (UIDNEXT=1).
	b2 := newTestIMAPBackend()
	b2.addMailbox("Empty", 600)
	srv2 := startTestIMAPServer(t, b2, "tls", false)
	p2 := mustProvider(t, testConfig(srv2, nil, "server"))
	defer p2.Close()
	emptyBoundary, err := p2.CaptureBoundary(ctx, "Empty")
	if err != nil {
		t.Fatalf("empty boundary: %v", err)
	}
	emptyRes, err := p2.SyncPage(ctx, domain.SyncPageRequest{FolderID: "Empty", Baseline: true, State: emptyBoundary})
	if err != nil || !emptyRes.Done || len(emptyRes.Events) != 0 || len(emptyRes.CompletedCursor) == 0 {
		t.Fatalf("empty baseline = %+v err=%v", emptyRes, err)
	}

	// All sync reads must have kept messages unread (no Seen flag set).
	for _, msg := range b.mailboxMessages("INBOX") {
		if hasFlag(msg.flags, imap.FlagSeen) {
			t.Fatalf("sync set Seen on uid %d", msg.uid)
		}
	}
}

func uidOf(t *testing.T, ev domain.SyncEvent) uint32 {
	t.Helper()
	if ev.Message == nil {
		t.Fatalf("event has nil message")
	}
	ref, err := decodeProviderID(ev.Message.ProviderID)
	if err != nil {
		t.Fatalf("decode provider id: %v", err)
	}
	return ref.UID
}

func TestMessageMetadataFromEnvelopeFlagsHeadersAndStructure(t *testing.T) {
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 700)
	date1 := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	internal1 := date1.Add(2 * time.Hour)
	uid1 := b.addMessage("INBOX", testMsgSpec{
		Subject:       "你好世界 – Weekly",
		FromName:      "Alice 王",
		FromEmail:     "alice@example.org",
		To:            []testAddr{{Name: "Bob", Email: "bob@example.org"}},
		Cc:            []testAddr{{Name: "Carol", Email: "carol@example.org"}},
		ReplyTo:       "Reply Desk <reply@example.org>",
		ListIDHeader:  "Newsletter <News.Example.ORG>",
		Date:          date1,
		InternalDate:  internal1,
		Flags:         []imap.Flag{imap.FlagFlagged},
		BodyText:      "secret body should not be fetched",
		HasAttachment: true,
	})
	date2 := time.Date(2025, 3, 5, 5, 6, 7, 0, time.UTC)
	uid2 := b.addMessage("INBOX", testMsgSpec{
		Subject:      "Plain second",
		FromName:     "Bob",
		FromEmail:    "bob@example.org",
		Date:         date2,
		InternalDate: date2,
		Flags:        []imap.Flag{imap.FlagSeen},
		BodyText:     "plain body",
	})
	srv := startTestIMAPServer(t, b, "tls", false)
	cfg := testConfig(srv, nil, "server")
	cfg.Config.FolderMapping = map[string]string{"junk": "Spam"}
	p := mustProvider(t, cfg)
	defer p.Close()
	ctx := context.Background()

	page, err := p.ListFolderPage(ctx, "INBOX", "", 10)
	if err != nil {
		t.Fatalf("ListFolderPage: %v", err)
	}
	if len(page.Messages) != 2 {
		t.Fatalf("messages len = %d", len(page.Messages))
	}
	var meta1, meta2 domain.MessageMeta
	for _, m := range page.Messages {
		ref, derr := decodeProviderID(m.ProviderID)
		if derr != nil {
			t.Fatalf("decode provider id: %v", derr)
		}
		switch ref.UID {
		case uint32(uid1):
			meta1 = m
		case uint32(uid2):
			meta2 = m
		}
	}
	if meta1.ProviderID == "" || meta2.ProviderID == "" {
		t.Fatalf("missing metadata messages: %+v", page.Messages)
	}
	ref1, err := decodeProviderID(meta1.ProviderID)
	if err != nil || ref1.Folder != "INBOX" || ref1.UIDValidity != 700 || ref1.UID != uint32(uid1) {
		t.Fatalf("provider id = %+v err=%v", ref1, err)
	}
	if meta1.ID != domain.MessageID("mb_test", meta1.ProviderID) || meta1.MailboxID != "mb_test" {
		t.Fatalf("message identity = %+v", meta1)
	}
	if meta1.Subject != "你好世界 – Weekly" {
		t.Fatalf("subject = %q", meta1.Subject)
	}
	if meta1.FromName != "Alice 王" || meta1.FromAddress != "alice@example.org" {
		t.Fatalf("from = %q <%s>", meta1.FromName, meta1.FromAddress)
	}
	if len(meta1.To) != 1 || meta1.To[0].Name != "Bob" || meta1.To[0].Email != "bob@example.org" {
		t.Fatalf("to = %+v", meta1.To)
	}
	if len(meta1.Cc) != 1 || meta1.Cc[0].Email != "carol@example.org" {
		t.Fatalf("cc = %+v", meta1.Cc)
	}
	if meta1.ReplyTo != "reply@example.org" {
		t.Fatalf("reply-to = %q", meta1.ReplyTo)
	}
	if meta1.ListID != "news.example.org" {
		t.Fatalf("list-id = %q", meta1.ListID)
	}
	rawHeader := string(meta1.RawHeaders)
	if !strings.Contains(rawHeader, "MIME-Version: 1.0") || !strings.Contains(rawHeader, "Message-ID: <test-") {
		t.Fatalf("raw full headers missing: %q", rawHeader)
	}
	if !meta1.ReceivedAt.Equal(internal1) {
		t.Fatalf("receivedAt = %v want internaldate %v", meta1.ReceivedAt, internal1)
	}
	if !meta1.DateHeader.Equal(date1) {
		t.Fatalf("dateHeader = %v want %v", meta1.DateHeader, date1)
	}
	if !meta1.Unread || !meta1.Flagged {
		t.Fatalf("flags unread=%v flagged=%v", meta1.Unread, meta1.Flagged)
	}
	if !meta1.HasAttachments {
		t.Fatalf("expected attachment detected from BODYSTRUCTURE")
	}
	if meta1.Snippet != "" || meta1.Phishing || meta1.Junk {
		t.Fatalf("unexpected metadata fields: %+v", meta1)
	}
	if len(meta1.FolderIDs) != 1 || meta1.FolderIDs[0] != "INBOX" {
		t.Fatalf("folderIDs = %+v", meta1.FolderIDs)
	}
	if firstRaw := b.mailboxMessages("INBOX")[0].raw; meta1.Size != int64(len(firstRaw)) {
		t.Fatalf("size = %d want %d", meta1.Size, len(firstRaw))
	}

	ref2, _ := decodeProviderID(meta2.ProviderID)
	if ref2.UID != uint32(uid2) {
		t.Fatalf("second uid = %d", ref2.UID)
	}
	if meta2.Unread || meta2.Flagged || meta2.ReplyTo != "" || meta2.ListID != "" || meta2.HasAttachments {
		t.Fatalf("second metadata = %+v", meta2)
	}

	// Junk membership follows the mapped junk folder.
	b2 := newTestIMAPBackend()
	b2.addMailbox("Spam Folder", 701)
	b2.addMessage("Spam Folder", testMsgSpec{Subject: "junk", FromEmail: "x@example.org"})
	srv2 := startTestIMAPServer(t, b2, "tls", false)
	cfg2 := testConfig(srv2, nil, "server")
	cfg2.Config.FolderMapping = map[string]string{"junk": "Spam Folder"}
	p2 := mustProvider(t, cfg2)
	defer p2.Close()
	junkPage, err := p2.ListFolderPage(ctx, "Spam Folder", "", 10)
	if err != nil || len(junkPage.Messages) != 1 || !junkPage.Messages[0].Junk {
		t.Fatalf("junk metadata = %+v err=%v", junkPage, err)
	}
}

func TestFetchRawPeeksValidityAndAttachmentUnsupported(t *testing.T) {
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 800)
	raw := []byte("From: a@example.org\r\nTo: b@example.org\r\nSubject: Raw original\r\nMessage-ID: <raw-1@example.org>\r\nList-ID: <raw.example.org>\r\n\r\nbody bytes\r\n")
	uid := b.addMessage("INBOX", testMsgSpec{Raw: raw, Subject: "Raw original", FromEmail: "a@example.org"})
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	ctx := context.Background()

	page, err := p.ListFolderPage(ctx, "INBOX", "", 10)
	if err != nil || len(page.Messages) != 1 {
		t.Fatalf("list page = %+v err=%v", page, err)
	}
	pid := page.Messages[0].ProviderID
	got, err := p.FetchRaw(ctx, pid)
	if err != nil {
		t.Fatalf("FetchRaw: %v", err)
	}
	if string(got) != string(raw) {
		t.Fatalf("raw mismatch: %q vs %q", got, raw)
	}
	// BODY.PEEK must not set \Seen.
	if flags := b.flagsOf("INBOX", uid); hasFlag(flags, imap.FlagSeen) {
		t.Fatalf("FetchRaw set Seen: %v", flags)
	}

	ref, _ := decodeProviderID(pid)
	badValidity := encodeProviderID(ref.Folder, ref.UIDValidity+1, imap.UID(ref.UID))
	if _, err := p.FetchRaw(ctx, badValidity); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("validity mismatch err = %v", err)
	}
	missingUID := encodeProviderID("INBOX", 800, 99)
	if _, err := p.FetchRaw(ctx, missingUID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing uid err = %v", err)
	}
	if _, err := p.FetchRaw(ctx, "not-a-valid-id!"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("malformed id err = %v", err)
	}
	if _, _, err := p.FetchAttachment(ctx, pid, "p1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("FetchAttachment invalid section err = %v", err)
	}
}

func TestMutateFlagsMoveArchiveTrashAndNoExpunge(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 900)
	b.addMailbox("Archive", 901)
	b.addMailbox("Trash", 902)
	b.addMailbox("Custom Trash", 903)
	uid1 := b.addMessage("INBOX", testMsgSpec{Subject: "one", FromEmail: "a@example.org"})
	uid2 := b.addMessage("INBOX", testMsgSpec{Subject: "two", FromEmail: "a@example.org"})
	uid3 := b.addMessage("INBOX", testMsgSpec{Subject: "three", FromEmail: "a@example.org"})
	srv := startTestIMAPServer(t, b, "tls", true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()

	page, err := p.ListFolderPage(ctx, "INBOX", "", 10)
	if err != nil || len(page.Messages) != 3 {
		t.Fatalf("list page err=%v page=%+v", err, page)
	}
	ids := map[imap.UID]string{}
	for _, m := range page.Messages {
		ref, _ := decodeProviderID(m.ProviderID)
		ids[imap.UID(ref.UID)] = m.ProviderID
	}

	if err := p.Mutate(ctx, ids[imap.UID(uid1)], domain.Mutation{Op: "read"}); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !hasFlag(b.flagsOf("INBOX", uid1), imap.FlagSeen) {
		t.Fatalf("read did not add Seen")
	}
	if err := p.Mutate(ctx, ids[imap.UID(uid1)], domain.Mutation{Op: "unread"}); err != nil {
		t.Fatalf("unread: %v", err)
	}
	if hasFlag(b.flagsOf("INBOX", uid1), imap.FlagSeen) {
		t.Fatalf("unread did not remove Seen")
	}
	if err := p.Mutate(ctx, ids[imap.UID(uid1)], domain.Mutation{Op: "flag"}); err != nil {
		t.Fatalf("flag: %v", err)
	}
	if !hasFlag(b.flagsOf("INBOX", uid1), imap.FlagFlagged) {
		t.Fatalf("flag did not add Flagged")
	}
	if err := p.Mutate(ctx, ids[imap.UID(uid1)], domain.Mutation{Op: "unflag"}); err != nil {
		t.Fatalf("unflag: %v", err)
	}
	if hasFlag(b.flagsOf("INBOX", uid1), imap.FlagFlagged) {
		t.Fatalf("unflag did not remove Flagged")
	}
	if err := p.Mutate(ctx, ids[imap.UID(uid1)], domain.Mutation{Op: "add_label", FolderID: "x"}); !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("add_label err = %v", err)
	}
	if err := p.Mutate(ctx, ids[imap.UID(uid1)], domain.Mutation{Op: "bogus"}); !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("bogus mutation err = %v", err)
	}

	// Move to explicit destination.
	if err := p.Mutate(ctx, ids[imap.UID(uid1)], domain.Mutation{Op: "move", FolderID: "Archive"}); err != nil {
		t.Fatalf("move: %v", err)
	}
	if b.messageExists("INBOX", uid1) || len(b.mailboxMessages("Archive")) != 1 {
		t.Fatalf("move did not relocate message")
	}
	// Archive detected by well-known folder name.
	if err := p.Mutate(ctx, ids[imap.UID(uid2)], domain.Mutation{Op: "archive"}); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if b.messageExists("INBOX", uid2) || len(b.mailboxMessages("Archive")) != 2 {
		t.Fatalf("archive did not relocate message")
	}
	// Trash detected by well-known folder name.
	if err := p.Mutate(ctx, ids[imap.UID(uid3)], domain.Mutation{Op: "trash"}); err != nil {
		t.Fatalf("trash: %v", err)
	}
	if b.messageExists("INBOX", uid3) || len(b.mailboxMessages("Trash")) != 1 {
		t.Fatalf("trash did not relocate message")
	}
	_, _, _, expunges, copies, moves := b.counters()
	if expunges != 0 || copies != 0 || moves != 3 {
		t.Fatalf("counters expunges=%d copies=%d moves=%d", expunges, copies, moves)
	}

	// Stale UIDVALIDITY reference.
	b.setUIDValidity("INBOX", 999)
	if err := p.Mutate(ctx, ids[imap.UID(uid1)], domain.Mutation{Op: "read"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stale validity err = %v", err)
	}

	// Custom mapping for trash, and unsupported archive when no folder exists.
	b2 := newTestIMAPBackend()
	b2.addMailbox("INBOX", 910)
	b2.addMailbox("Rubbish", 911)
	uid := b2.addMessage("INBOX", testMsgSpec{Subject: "x", FromEmail: "a@example.org"})
	srv2 := startTestIMAPServer(t, b2, "tls", true)
	cfg2 := testConfig(srv2, nil, "server")
	cfg2.Config.FolderMapping = map[string]string{"trash": "Rubbish"}
	p2 := mustProvider(t, cfg2)
	defer p2.Close()
	page2, _ := p2.ListFolderPage(ctx, "INBOX", "", 10)
	pid := page2.Messages[0].ProviderID
	if err := p2.Mutate(ctx, pid, domain.Mutation{Op: "trash"}); err != nil {
		t.Fatalf("mapped trash: %v", err)
	}
	if len(b2.mailboxMessages("Rubbish")) != 1 || b2.messageExists("INBOX", uid) {
		t.Fatalf("mapped trash failed")
	}
	// Archive has no mapping/detection here.
	uidNext := b2.addMessage("INBOX", testMsgSpec{Subject: "y", FromEmail: "a@example.org"})
	page3, _ := p2.ListFolderPage(ctx, "INBOX", "", 10)
	var pidNext string
	for _, m := range page3.Messages {
		ref, _ := decodeProviderID(m.ProviderID)
		if uint32(ref.UID) == uint32(uidNext) {
			pidNext = m.ProviderID
		}
	}
	if err := p2.Mutate(ctx, pidNext, domain.Mutation{Op: "archive"}); !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("missing archive err = %v", err)
	}
	_, _, _, exp2, copy2, _ := b2.counters()
	if exp2 != 0 || copy2 != 0 {
		t.Fatalf("no MOVE support should not fallback: expunge=%d copy=%d", exp2, copy2)
	}

	// Server without MOVE capability: move/archive must return ErrUnsupported
	// without COPY+EXPUNGE fallback.
	b3 := newTestIMAPBackend()
	b3.addMailbox("INBOX", 920)
	b3.addMailbox("Archive", 921)
	b3.addMessage("INBOX", testMsgSpec{Subject: "z", FromEmail: "a@example.org"})
	srv3 := startTestIMAPServer(t, b3, "tls", false)
	p3 := mustProvider(t, testConfig(srv3, nil, "server"))
	defer p3.Close()
	page4, _ := p3.ListFolderPage(ctx, "INBOX", "", 10)
	if err := p3.Mutate(ctx, page4.Messages[0].ProviderID, domain.Mutation{Op: "move", FolderID: "Archive"}); !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("no-move move err = %v", err)
	}
	if err := p3.Mutate(ctx, page4.Messages[0].ProviderID, domain.Mutation{Op: "archive"}); !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("no-move archive err = %v", err)
	}
	_, _, _, exp3, copy3, moves3 := b3.counters()
	if exp3 != 0 || copy3 != 0 || moves3 != 0 {
		t.Fatalf("no-move counters expunges=%d copies=%d moves=%d", exp3, copy3, moves3)
	}
}

func TestListFolderPagePagingCountsAndErrors(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 950)
	for i := 0; i < 5; i++ {
		flags := []imap.Flag(nil)
		if i%2 == 0 {
			flags = []imap.Flag{imap.FlagSeen}
		}
		b.addMessage("INBOX", testMsgSpec{Subject: "p", FromEmail: "a@example.org", Flags: flags})
	}
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()

	page1, err := p.ListFolderPage(ctx, "INBOX", "", 2)
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if len(page1.Messages) != 2 || page1.TotalCount != 5 || page1.UnreadCount != 2 || !page1.CountsKnown || page1.Partial {
		t.Fatalf("page1 = %+v", page1)
	}
	if page1.NextPageToken == "" {
		t.Fatalf("expected next token")
	}
	uids := func(page domain.MessagePage) []uint32 {
		out := make([]uint32, 0, len(page.Messages))
		for _, m := range page.Messages {
			ref, err := decodeProviderID(m.ProviderID)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			out = append(out, ref.UID)
		}
		return out
	}
	u1 := uids(page1)
	if len(u1) != 2 || u1[0] != 5 || u1[1] != 4 {
		t.Fatalf("page1 uids = %v", u1)
	}
	page2, err := p.ListFolderPage(ctx, "INBOX", page1.NextPageToken, 2)
	if err != nil {
		t.Fatalf("page2: %v", err)
	}
	u2 := uids(page2)
	if len(u2) != 2 || u2[0] != 3 || u2[1] != 2 || page2.NextPageToken == "" {
		t.Fatalf("page2 = %v token=%q", u2, page2.NextPageToken)
	}
	page3, err := p.ListFolderPage(ctx, "INBOX", page2.NextPageToken, 2)
	if err != nil {
		t.Fatalf("page3: %v", err)
	}
	u3 := uids(page3)
	if len(u3) != 1 || u3[0] != 1 || page3.NextPageToken != "" {
		t.Fatalf("page3 = %v token=%q", u3, page3.NextPageToken)
	}
	if _, err := p.ListFolderPage(ctx, "INBOX", "garbage", 2); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad token err = %v", err)
	}
	if _, err := p.ListFolderPage(ctx, "Missing", "", 2); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing folder err = %v", err)
	}
	b.mu.Lock()
	b.failStatus["INBOX"] = true
	b.mu.Unlock()
	pageNoCounts, err := p.ListFolderPage(ctx, "", "", 10)
	if err != nil {
		t.Fatalf("status failure page: %v", err)
	}
	if pageNoCounts.CountsKnown || pageNoCounts.UnreadCount != 0 || pageNoCounts.TotalCount != 5 || len(pageNoCounts.Messages) != 5 {
		t.Fatalf("status failure page = %+v", pageNoCounts)
	}
	// No flags should change from listing.
	if flags := b.flagsOf("INBOX", 2); hasFlag(flags, imap.FlagSeen) {
		t.Fatalf("listing changed flags")
	}
}

func TestListArchivePageAppliesSinceCriteria(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 951)
	oldDate := time.Date(2025, 1, 10, 8, 0, 0, 0, time.UTC)
	b.addMessage("INBOX", testMsgSpec{
		Subject: "old", FromEmail: "old@example.org", InternalDate: oldDate,
	})
	newDate := time.Date(2025, 3, 10, 8, 0, 0, 0, time.UTC)
	b.addMessage("INBOX", testMsgSpec{
		Subject: "new", FromEmail: "new@example.org", InternalDate: newDate,
	})
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()

	since := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	lister, ok := p.(domain.ArchivePageLister)
	if !ok {
		t.Fatal("IMAP provider does not implement domain.ArchivePageLister")
	}
	page, err := lister.ListArchivePage(ctx, "INBOX", "", 10, since)
	if err != nil {
		t.Fatalf("ListArchivePage: %v", err)
	}
	if len(page.Messages) != 1 || page.Messages[0].Subject != "new" || !page.Messages[0].ReceivedAt.Equal(newDate) {
		t.Fatalf("ListArchivePage messages = %+v", page.Messages)
	}
}

func TestSearchFiltersPagingMultiFolderAndUnsupportedSafety(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 960)
	b.addMailbox("Archive", 961)
	b.addMailbox("Big", 962)
	b.addMailbox("Secret", 963)

	jul := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	feb := time.Date(2025, 2, 1, 12, 0, 0, 0, time.UTC)
	mar := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	dec := time.Date(2024, 12, 1, 12, 0, 0, 0, time.UTC)
	b.addMessage("INBOX", testMsgSpec{Subject: "Invoice March", FromEmail: "alice@example.org", To: []testAddr{{Email: "bob@example.org"}}, InternalDate: jul, Flags: []imap.Flag{imap.FlagSeen}, BodyText: "payment details alpha"})
	b.addMessage("INBOX", testMsgSpec{Subject: "Hello", FromEmail: "carol@example.org", To: []testAddr{{Email: "bob@example.org"}}, InternalDate: feb, Flags: []imap.Flag{imap.FlagFlagged}, BodyText: "secret token beta"})
	b.addMessage("INBOX", testMsgSpec{Subject: "Invoice April", FromEmail: "alice@example.org", To: []testAddr{{Email: "dave@example.org"}}, InternalDate: mar, BodyText: "payment gamma"})
	b.addMessage("INBOX", testMsgSpec{Subject: "Old invoice", FromEmail: "alice@example.org", To: []testAddr{{Email: "bob@example.org"}}, InternalDate: dec, BodyText: "payment delta"})
	b.addMessage("Archive", testMsgSpec{Subject: "Invoice archive", FromEmail: "alice@example.org", InternalDate: feb, BodyText: "payment archived"})
	for i := 0; i < 30; i++ {
		b.addMessage("Big", testMsgSpec{Subject: "bulk", FromEmail: "bulk@example.org", InternalDate: feb, BodyText: "bulk"})
	}
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()

	uidsOf := func(page domain.SearchPage) []uint32 {
		out := make([]uint32, 0, len(page.Messages))
		for _, m := range page.Messages {
			ref, err := decodeProviderID(m.ProviderID)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			out = append(out, ref.UID)
		}
		return out
	}
	assertUIDs := func(name string, got []uint32, want ...uint32) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s uids = %v want %v", name, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s uids = %v want %v", name, got, want)
			}
		}
	}

	res, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, From: "alice", Limit: 2})
	if err != nil {
		t.Fatalf("from search: %v", err)
	}
	assertUIDs("from page1", uidsOf(res), 4, 3)
	if res.NextPageToken == "" || res.Partial || len(res.Unsupported) != 0 || res.Warning != "" {
		t.Fatalf("from page1 metadata = %+v", res)
	}
	res2, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, From: "alice", Limit: 2, PageToken: res.NextPageToken})
	if err != nil {
		t.Fatalf("from page2: %v", err)
	}
	assertUIDs("from page2", uidsOf(res2), 1)
	if res2.NextPageToken != "" {
		t.Fatalf("from page2 token = %q", res2.NextPageToken)
	}

	toRes, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, To: "dave"})
	if err != nil {
		t.Fatalf("to search: %v", err)
	}
	assertUIDs("to", uidsOf(toRes), 3)

	subjRes, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, Subject: "invoice", Limit: 10})
	if err != nil {
		t.Fatalf("subject search: %v", err)
	}
	assertUIDs("subject", uidsOf(subjRes), 4, 3, 1)

	textBodyFalse, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, Text: "payment", Limit: 10})
	if err != nil {
		t.Fatalf("text search: %v", err)
	}
	assertUIDs("text payment", uidsOf(textBodyFalse), 4, 3, 1)

	bodyRes, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, Text: "gamma", Body: true})
	if err != nil {
		t.Fatalf("body search: %v", err)
	}
	assertUIDs("body gamma", uidsOf(bodyRes), 3)
	noBody, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, Text: "beta"})
	if err != nil {
		t.Fatalf("text beta: %v", err)
	}
	assertUIDs("text beta", uidsOf(noBody), 2)

	sinceRes, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, Since: feb, Limit: 10})
	if err != nil {
		t.Fatalf("since: %v", err)
	}
	assertUIDs("since", uidsOf(sinceRes), 3, 2)

	beforeRes, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, Before: feb, Limit: 10})
	if err != nil {
		t.Fatalf("before: %v", err)
	}
	assertUIDs("before", uidsOf(beforeRes), 4, 1)

	unreadRes, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, UnreadOnly: true, Limit: 10})
	if err != nil {
		t.Fatalf("unread: %v", err)
	}
	assertUIDs("unread", uidsOf(unreadRes), 4, 3, 2)

	flaggedRes, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, FlaggedOnly: true})
	if err != nil {
		t.Fatalf("flagged: %v", err)
	}
	assertUIDs("flagged", uidsOf(flaggedRes), 2)

	// Multiple folders are searched independently and merged in folder order.
	multi1, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX", "Archive"}, Text: "payment", Limit: 2})
	if err != nil {
		t.Fatalf("multi page1: %v", err)
	}
	assertUIDs("multi page1", uidsOf(multi1), 4, 3)
	if multi1.NextPageToken == "" || multi1.Partial || len(multi1.Unsupported) != 0 {
		t.Fatalf("multi page1 meta = %+v", multi1)
	}
	multi2, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX", "Archive"}, Text: "payment", Limit: 2, PageToken: multi1.NextPageToken})
	if err != nil {
		t.Fatalf("multi page2: %v", err)
	}
	assertUIDs("multi page2", uidsOf(multi2), 1, 1)
	if multi2.NextPageToken != "" {
		t.Fatalf("multi page2 token = %q", multi2.NextPageToken)
	}
	// Verify archive result's FolderIDs points at Archive.
	lastMeta := multi2.Messages[len(multi2.Messages)-1]
	if len(lastMeta.FolderIDs) != 1 || lastMeta.FolderIDs[0] != "Archive" {
		t.Fatalf("archive folder membership = %+v", lastMeta.FolderIDs)
	}

	singleArchive, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"Archive"}, Subject: "archive"})
	if err != nil {
		t.Fatalf("archive search: %v", err)
	}
	assertUIDs("archive", uidsOf(singleArchive), 1)

	// Zero FolderIDs searches INBOX; no matches is a real empty page.
	zeroFolder, err := p.Search(ctx, domain.SearchQuery{FolderIDs: nil, From: "nobody"})
	if err != nil {
		t.Fatalf("no-match search: %v", err)
	}
	if len(zeroFolder.Messages) != 0 || zeroFolder.NextPageToken != "" || zeroFolder.Partial {
		t.Fatalf("no-match page = %+v", zeroFolder)
	}
	if _, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, PageToken: "bad!"}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad search token err = %v", err)
	}
	if _, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"Missing"}, Subject: "x"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing folder search err = %v", err)
	}

	// Hard page cap is 25 messages per page even if a larger limit is requested.
	bigPage, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"Big"}, Limit: 100})
	if err != nil {
		t.Fatalf("big search: %v", err)
	}
	if len(bigPage.Messages) != 25 || bigPage.NextPageToken == "" {
		t.Fatalf("big page len=%d token=%q", len(bigPage.Messages), bigPage.NextPageToken)
	}
	bigPage2, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"Big"}, Limit: 100, PageToken: bigPage.NextPageToken})
	if err != nil {
		t.Fatalf("big search page2: %v", err)
	}
	if len(bigPage2.Messages) != 5 || bigPage2.NextPageToken != "" {
		t.Fatalf("big page2 len=%d token=%q", len(bigPage2.Messages), bigPage2.NextPageToken)
	}
}

func TestTLSEnforcementAndOutboundPolicy(t *testing.T) {
	ctx := context.Background()

	t.Run("imap starttls succeeds and closes", func(t *testing.T) {
		b := newTestIMAPBackend()
		b.addMailbox("INBOX", 1000)
		srv := startTestIMAPServer(t, b, "starttls", false)
		p := mustProvider(t, testConfig(srv, nil, "server"))
		defer p.Close()
		folders, err := p.ListFolders(ctx)
		if err != nil || len(folders) != 1 {
			t.Fatalf("starttls folders = %+v err=%v", folders, err)
		}
		logins, opened, _, _, _, _ := b.counters()
		if logins != 1 {
			t.Fatalf("login attempts = %d", logins)
		}
		waitFor(t, 2*time.Second, func() bool {
			_, _, closed, _, _, _ := b.counters()
			return closed >= opened
		}, "starttls session closed")
	})

	t.Run("imap starttls rejects plaintext-only server without login", func(t *testing.T) {
		b := newTestIMAPBackend()
		b.addMailbox("INBOX", 1010)
		srv := startTestIMAPServer(t, b, "plain", false)
		cfg := testConfig(srv, nil, "server")
		cfg.Config.IMAP.TLSMode = "starttls"
		p := mustProvider(t, cfg)
		defer p.Close()
		if _, err := p.ListFolders(ctx); err == nil {
			t.Fatalf("expected STARTTLS failure")
		}
		logins, _, _, _, _, _ := b.counters()
		if logins != 0 {
			t.Fatalf("plaintext login attempted: %d", logins)
		}
	})

	t.Run("imap implicit tls rejects plaintext-only server", func(t *testing.T) {
		b := newTestIMAPBackend()
		b.addMailbox("INBOX", 1020)
		srv := startTestIMAPServer(t, b, "plain", false)
		cfg := testConfig(srv, nil, "server")
		cfg.Config.IMAP.TLSMode = "tls"
		p := mustProvider(t, cfg)
		defer p.Close()
		if _, err := p.ListFolders(ctx); err == nil {
			t.Fatalf("expected TLS handshake failure")
		}
		logins, _, _, _, _, _ := b.counters()
		if logins != 0 {
			t.Fatalf("plaintext login attempted on tls mode: %d", logins)
		}
	})

	t.Run("imap wrong password is sanitized unauthorized", func(t *testing.T) {
		b := newTestIMAPBackend()
		b.addMailbox("INBOX", 1025)
		srv := startTestIMAPServer(t, b, "tls", false)
		cfg := testConfig(srv, nil, "server")
		cfg.Secrets.IMAPPassword = "wrong-imap-secret"
		p := mustProvider(t, cfg)
		defer p.Close()
		_, err := p.ListFolders(ctx)
		if !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("wrong password err = %v", err)
		}
		if strings.Contains(err.Error(), "wrong-imap-secret") || strings.Contains(err.Error(), "imap-secret") {
			t.Fatalf("error leaked password: %v", err)
		}
		logins, opened, _, _, _, _ := b.counters()
		if logins != 1 {
			t.Fatalf("login attempts = %d", logins)
		}
		waitFor(t, 2*time.Second, func() bool {
			_, _, closed, _, _, _ := b.counters()
			return closed >= opened
		}, "failed login session closed")
	})

	t.Run("untrusted certificate fails", func(t *testing.T) {
		b := newTestIMAPBackend()
		b.addMailbox("INBOX", 1030)
		srv := startTestIMAPServer(t, b, "tls", false)
		cfg := testConfig(srv, nil, "server")
		cfg.TLSConfig = nil // system roots do not trust the test CA
		p := mustProvider(t, cfg)
		defer p.Close()
		if _, err := p.ListFolders(ctx); err == nil {
			t.Fatalf("expected untrusted certificate failure")
		}
		logins, _, _, _, _, _ := b.counters()
		if logins != 0 {
			t.Fatalf("login attempted despite TLS failure: %d", logins)
		}
	})

	t.Run("policy allowlist and rejection", func(t *testing.T) {
		b := newTestIMAPBackend()
		b.addMailbox("INBOX", 1040)
		srv := startTestIMAPServer(t, b, "tls", false)
		// Without allowlist, loopback is non-public and must be refused.
		deny := outbound.NewPolicy(func() []bootstrap.AllowEntry { return nil })
		cfgDeny := testConfig(srv, nil, "server")
		cfgDeny.Policy = deny
		pDeny := mustProvider(t, cfgDeny)
		defer pDeny.Close()
		if _, err := pDeny.ListFolders(ctx); err == nil {
			t.Fatalf("policy should reject loopback without allowlist")
		}
		logins, _, _, _, _, _ := b.counters()
		if logins != 0 {
			t.Fatalf("policy rejection still logged in")
		}
		allow := outbound.NewPolicy(func() []bootstrap.AllowEntry {
			return []bootstrap.AllowEntry{{Service: "imap", Host: "127.0.0.1", Port: srv.port}}
		})
		cfgAllow := testConfig(srv, nil, "server")
		cfgAllow.Policy = allow
		pAllow := mustProvider(t, cfgAllow)
		defer pAllow.Close()
		folders, err := pAllow.ListFolders(ctx)
		if err != nil || len(folders) != 1 {
			t.Fatalf("allowlisted imap failed: %+v err=%v", folders, err)
		}
	})
}

func TestListOlderUsesDateOverlapFlagsAndLimit(t *testing.T) {
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 800)
	boundary := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	b.addMessage("INBOX", testMsgSpec{Subject: "flagged", InternalDate: boundary.Add(-4 * time.Hour), Flags: []imap.Flag{imap.FlagFlagged}})
	b.addMessage("INBOX", testMsgSpec{Subject: "older-unread-2", InternalDate: boundary.Add(-3 * time.Hour)})
	b.addMessage("INBOX", testMsgSpec{Subject: "older-unread", InternalDate: boundary.Add(-2 * time.Hour)})
	b.addMessage("INBOX", testMsgSpec{Subject: "seen", InternalDate: boundary.Add(-time.Hour), Flags: []imap.Flag{imap.FlagSeen}})
	b.addMessage("INBOX", testMsgSpec{Subject: "boundary", InternalDate: boundary})
	b.addMessage("INBOX", testMsgSpec{Subject: "newer", InternalDate: boundary.Add(time.Hour)})
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	ctx := context.Background()

	page, err := p.ListOlder(ctx, domain.ListOlderQuery{
		FolderID:   "INBOX",
		Before:     boundary,
		UnreadOnly: true,
		Limit:      2,
	})
	if err != nil {
		t.Fatalf("ListOlder unread: %v", err)
	}
	if len(page.Messages) != 2 || page.Messages[0].Subject != "boundary" || page.Messages[1].Subject != "older-unread" {
		t.Fatalf("ListOlder unread messages = %+v", page.Messages)
	}
	if !page.HasMore {
		t.Fatal("ListOlder should report the extra older unread message")
	}

	flagged, err := p.ListOlder(ctx, domain.ListOlderQuery{
		FolderID:    "INBOX",
		Before:      boundary,
		FlaggedOnly: true,
		Limit:       10,
	})
	if err != nil {
		t.Fatalf("ListOlder flagged: %v", err)
	}
	if len(flagged.Messages) != 1 || flagged.Messages[0].Subject != "flagged" || flagged.HasMore {
		t.Fatalf("ListOlder flagged = %+v", flagged)
	}
}

func TestBaselineUIDWindowPaginationAndHeaderCompleteness(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 710)
	b.addBulkMessages("INBOX", baselineMaxUIDs+1)
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()

	boundary, err := p.CaptureBoundary(ctx, "INBOX")
	if err != nil {
		t.Fatalf("CaptureBoundary: %v", err)
	}

	// Header-index baselines enumerate the whole folder, newest-first, using
	// bounded UID windows instead of rescanning every earlier UID per page.
	search0, _ := b.commandCounts()
	token := ""
	seen := 0
	prev := uint32(1 << 30)
	pages := 0
	var completed syncCursor
	for {
		pages++
		res, err := p.SyncPage(ctx, domain.SyncPageRequest{
			Scope:     domain.SyncScopeHeaders,
			FolderID:  "INBOX",
			Baseline:  true,
			State:     boundary,
			PageToken: token,
			Limit:     1000,
		})
		if err != nil {
			t.Fatalf("headers baseline page %d: %v", pages, err)
		}
		for _, ev := range res.Events {
			if ev.Kind != domain.SyncEventBaseline || ev.Message == nil {
				t.Fatalf("unexpected baseline event %+v", ev)
			}
			ref, err := decodeProviderID(ev.Message.ProviderID)
			if err != nil {
				t.Fatalf("decode provider id: %v", err)
			}
			if ref.UID >= prev {
				t.Fatalf("baseline order broke at uid %d after %d", ref.UID, prev)
			}
			prev = ref.UID
			seen++
		}
		if res.Done {
			if len(res.CompletedCursor) == 0 || string(res.CompletedCursor) == "null" {
				t.Fatalf("complete headers baseline missing completed cursor: %+v", res)
			}
			if err := json.Unmarshal(res.CompletedCursor, &completed); err != nil {
				t.Fatalf("completed cursor: %v", err)
			}
			break
		}
		if res.NextPageToken == "" {
			t.Fatal("missing next page token")
		}
		token = res.NextPageToken
		if pages > 20 {
			t.Fatal("headers baseline did not finish")
		}
	}
	if seen != baselineMaxUIDs+1 || prev != 1 {
		t.Fatalf("headers baseline seen=%d lastUID=%d", seen, prev)
	}
	if completed.UIDValidity != 710 || completed.UIDNext != baselineMaxUIDs+2 {
		t.Fatalf("completed cursor = %+v", completed)
	}
	search1, _ := b.commandCounts()
	if searches := search1 - search0; searches > 40 {
		t.Fatalf("headers baseline issued %d UID SEARCH calls for %d pages", searches, pages)
	}

	// Inbox baselines keep the bounded recent window and must not claim full
	// folder completion when older messages remain.
	token = ""
	seen = 0
	pages = 0
	for {
		pages++
		res, err := p.SyncPage(ctx, domain.SyncPageRequest{
			Scope:     "inbox",
			FolderID:  "INBOX",
			Baseline:  true,
			State:     boundary,
			PageToken: token,
			Limit:     1000,
		})
		if err != nil {
			t.Fatalf("inbox baseline page %d: %v", pages, err)
		}
		seen += len(res.Events)
		if res.Done {
			if len(res.CompletedCursor) != 0 && string(res.CompletedCursor) != "null" {
				t.Fatalf("truncated inbox baseline reported completed cursor: %s", res.CompletedCursor)
			}
			break
		}
		token = res.NextPageToken
		if token == "" {
			t.Fatal("inbox baseline missing next token")
		}
		if pages > 20 {
			t.Fatal("inbox baseline did not finish")
		}
	}
	if seen != baselineMaxUIDs {
		t.Fatalf("inbox baseline seen=%d want %d", seen, baselineMaxUIDs)
	}
}

func TestListFolderPageUIDWindowPagination(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 711)
	b.addBulkMessages("INBOX", 600)
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()

	token := ""
	seen := 0
	prev := uint32(1 << 30)
	search0, _ := b.commandCounts()
	for pages := 0; ; pages++ {
		beforeSearch, _ := b.commandCounts()
		page, err := p.ListFolderPage(ctx, "INBOX", token, 100)
		if err != nil {
			t.Fatalf("ListFolderPage: %v", err)
		}
		afterSearch, _ := b.commandCounts()
		if afterSearch-beforeSearch > 2 {
			t.Fatalf("page %d issued %d searches, want bounded UID windows", pages, afterSearch-beforeSearch)
		}
		if page.TotalCount != 600 {
			t.Fatalf("page %d totalCount=%d", pages, page.TotalCount)
		}
		for _, m := range page.Messages {
			ref, err := decodeProviderID(m.ProviderID)
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if ref.UID >= prev {
				t.Fatalf("list order broke at uid %d after %d", ref.UID, prev)
			}
			prev = ref.UID
			seen++
		}
		if page.NextPageToken == "" {
			break
		}
		token = page.NextPageToken
		if pages > 20 {
			t.Fatal("list pagination did not finish")
		}
	}
	if seen != 600 || prev != 1 {
		t.Fatalf("list paging seen=%d lastUID=%d", seen, prev)
	}
	search1, _ := b.commandCounts()
	if searches := search1 - search0; searches > 10 {
		t.Fatalf("list paging used %d searches for 600 messages", searches)
	}
}
