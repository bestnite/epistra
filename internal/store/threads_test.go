package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func threadMessage(id, mailboxID, providerID string, received int64, fields func(*domain.MessageMeta)) domain.MessageMeta {
	m := domain.MessageMeta{
		ID:          id,
		MailboxID:   mailboxID,
		ProviderID:  providerID,
		Subject:     "Conversation",
		FromAddress: "alice@example.com",
		ReceivedAt:  at(received),
		CachedAt:    at(received),
		FolderIDs:   []string{"INBOX"},
	}
	if fields != nil {
		fields(&m)
	}
	return m
}

func TestMessageThreadsMergeByRFCHeadersAndProviderThreadID(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)

	// Child arrives before its root; siblings share the root reference.
	child := threadMessage("m_child", "mb_a", "child", 100, func(m *domain.MessageMeta) {
		m.MessageIDHeader = "<child@example.com>"
		m.InReplyToHeader = "<root@example.com>"
	})
	root := threadMessage("m_root", "mb_a", "root", 50, func(m *domain.MessageMeta) {
		m.MessageIDHeader = "<root@example.com>"
	})
	sibling := threadMessage("m_sibling", "mb_a", "sibling", 200, func(m *domain.MessageMeta) {
		m.MessageIDHeader = "<sibling@example.com>"
		m.ReferencesHeader = "<root@example.com> <other@example.com>"
	})
	noErr(t, s.Messages().UpsertMessages(ctx, []domain.MessageMeta{child, root, sibling}))

	rows, err := s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb_a", Limit: 10})
	noErr(t, err)
	if len(rows) != 1 {
		t.Fatalf("threads = %d, want 1", len(rows))
	}
	if got := messageIDs(rows[0].Messages); len(got) != 3 || got[0] != "m_root" || got[1] != "m_child" || got[2] != "m_sibling" {
		t.Fatalf("thread members = %v", got)
	}
	if rows[0].LatestID != "m_sibling" || len(rows[0].Messages[0].ThreadKey) == 0 {
		t.Fatalf("thread metadata = %+v", rows[0])
	}

	// Same subject without provider thread ID or RFC references stays separate.
	sameSubject := threadMessage("m_subject", "mb_a", "subject-only", 300, nil)
	noErr(t, s.Messages().UpsertMessage(ctx, &sameSubject))
	rows, err = s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb_a", Limit: 10})
	noErr(t, err)
	if len(rows) != 2 || rows[0].LatestID != "m_subject" {
		t.Fatalf("subject-only grouping = %+v", rows)
	}

	// Provider thread IDs group independently of RFC headers and never merge
	// across mailboxes.
	prov1 := threadMessage("m_p1", "mb_b", "p1", 110, func(m *domain.MessageMeta) {
		m.ThreadID = "provider-thread"
		m.MessageIDHeader = "<p1@example.com>"
	})
	prov2 := threadMessage("m_p2", "mb_b", "p2", 120, func(m *domain.MessageMeta) {
		m.ThreadID = "provider-thread"
		m.MessageIDHeader = "<p2@example.com>"
		m.ReferencesHeader = "<p1@example.com>"
	})
	otherMailbox := threadMessage("m_other_mb", "mb_c", "other", 130, func(m *domain.MessageMeta) {
		m.ReferencesHeader = "<root@example.com>"
	})
	noErr(t, s.Messages().UpsertMessages(ctx, []domain.MessageMeta{prov1, prov2, otherMailbox}))

	provRows, err := s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb_b", Limit: 10})
	noErr(t, err)
	if len(provRows) != 1 || len(provRows[0].Messages) != 2 || provRows[0].Messages[0].ThreadKey != "p:provider-thread" {
		t.Fatalf("provider thread = %+v", provRows)
	}
	otherRows, err := s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb_c", Limit: 10})
	noErr(t, err)
	if len(otherRows) != 1 || otherRows[0].ThreadKey == provRows[0].ThreadKey {
		t.Fatalf("cross-mailbox threading = %+v", otherRows)
	}
}

func TestListThreadsPaginationFilterAndFolderScope(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)

	t1old := threadMessage("t1_old", "mb_a", "t1old", 100, func(m *domain.MessageMeta) {
		m.MessageIDHeader = "<t1@example.com>"
		m.Unread = true
		m.FolderIDs = []string{"INBOX", "Archive"}
	})
	t1new := threadMessage("t1_new", "mb_a", "t1new", 300, func(m *domain.MessageMeta) {
		m.MessageIDHeader = "<t1-new@example.com>"
		m.ReferencesHeader = "<t1@example.com>"
		m.FolderIDs = []string{"INBOX"}
	})
	t2 := threadMessage("t2", "mb_a", "t2", 250, func(m *domain.MessageMeta) {
		m.MessageIDHeader = "<t2@example.com>"
		m.Flagged = true
		m.FolderIDs = []string{"Archive"}
	})
	t3 := threadMessage("t3", "mb_a", "t3", 200, func(m *domain.MessageMeta) {
		m.MessageIDHeader = "<t3@example.com>"
	})
	noErr(t, s.Messages().UpsertMessages(ctx, []domain.MessageMeta{t1old, t1new, t2, t3}))

	page1, err := s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb_a", FolderID: "INBOX", Limit: 1})
	noErr(t, err)
	if len(page1) != 1 || page1[0].LatestID != "t1_new" || len(page1[0].Messages) != 2 ||
		page1[0].Messages[0].ID != "t1_old" || page1[0].Messages[1].ID != "t1_new" {
		t.Fatalf("page1 = %+v", page1)
	}
	// The archive-only thread is outside the INBOX folder scope.
	page2, err := s.Messages().ListThreads(ctx, domain.MessageQuery{
		MailboxID: "mb_a", FolderID: "INBOX", Limit: 1,
		BeforeTime: page1[0].LatestAt, BeforeID: page1[0].LatestID,
	})
	noErr(t, err)
	if len(page2) != 1 || page2[0].LatestID != "t3" {
		t.Fatalf("page2 = %+v", page2)
	}
	page3, err := s.Messages().ListThreads(ctx, domain.MessageQuery{
		MailboxID: "mb_a", FolderID: "INBOX", Limit: 1,
		BeforeTime: page2[0].LatestAt, BeforeID: page2[0].LatestID,
	})
	noErr(t, err)
	if len(page3) != 0 {
		t.Fatalf("page3 = %+v", page3)
	}

	// Unread filtering selects the thread by its unread member but still
	// returns every member in the folder scope and orders by the latest match.
	unread, err := s.Messages().ListThreads(ctx, domain.MessageQuery{
		MailboxID: "mb_a", FolderID: "INBOX", UnreadOnly: true, Limit: 10,
	})
	noErr(t, err)
	if len(unread) != 1 || unread[0].LatestID != "t1_old" || len(unread[0].Messages) != 2 {
		t.Fatalf("unread threads = %+v", unread)
	}
	flagged, err := s.Messages().ListThreads(ctx, domain.MessageQuery{
		MailboxID: "mb_a", FlaggedOnly: true, Limit: 10,
	})
	noErr(t, err)
	if len(flagged) != 1 || flagged[0].LatestID != "t2" {
		t.Fatalf("flagged threads = %+v", flagged)
	}

	// All-folder scope lists threads by their newest member.
	all, err := s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb_a", Limit: 10})
	noErr(t, err)
	if len(all) != 3 || all[0].LatestID != "t1_new" || all[1].LatestID != "t2" || all[2].LatestID != "t3" {
		t.Fatalf("all threads = %+v", all)
	}
}

func TestMessageRefsCleanedOnReupsert(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	m := threadMessage("m1", "mb_a", "p1", 100, func(m *domain.MessageMeta) {
		m.MessageIDHeader = "<one@example.com>"
		m.ReferencesHeader = "<root@example.com>"
	})
	noErr(t, s.Messages().UpsertMessage(ctx, &m))
	// Re-upsert without references: the old edge must disappear so later
	// messages referencing root do not join this message.
	m.ReferencesHeader = ""
	noErr(t, s.Messages().UpsertMessage(ctx, &m))
	reply := threadMessage("m2", "mb_a", "p2", 150, func(m *domain.MessageMeta) {
		m.MessageIDHeader = "<two@example.com>"
		m.InReplyToHeader = "<root@example.com>"
	})
	noErr(t, s.Messages().UpsertMessage(ctx, &reply))
	threads, err := s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb_a", Limit: 10})
	noErr(t, err)
	if len(threads) != 2 {
		t.Fatalf("threads after ref update = %+v", threads)
	}
}

func TestSQLiteUpgradeV4ToV5BackfillsThreadKeys(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "mail-v4.db")
	st, err := OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s := st.(*Store)
	for _, stmt := range baseSchema {
		_, err = s.db.ExecContext(ctx, stmt)
		noErr(t, err)
	}
	for _, stmt := range indexSchema {
		_, err = s.db.ExecContext(ctx, stmt)
		noErr(t, err)
	}
	_, err = s.db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version BIGINT PRIMARY KEY,
		applied_at BIGINT NOT NULL
	)`)
	noErr(t, err)
	for _, mig := range migrations[1:4] {
		for _, stmt := range mig.Statements {
			_, err = s.db.ExecContext(ctx, stmt)
			noErr(t, err)
		}
		_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, mig.Version, ms(time.Now()))
		noErr(t, err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO meta ("key", value) VALUES ('schema_version', '4')`)
	noErr(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO messages (
		id, mailbox_id, provider_id, thread_id, subject, received_ms, cached_at
	) VALUES ('m1', 'mb_a', 'p1', 'provider-thread', 'Subject', ?, ?)`, ms(at(100)), ms(at(100)))
	noErr(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO messages (
		id, mailbox_id, provider_id, thread_id, subject, received_ms, cached_at
	) VALUES ('m2', 'mb_a', 'p2', '', 'Subject', ?, ?)`, ms(at(200)), ms(at(200)))
	noErr(t, err)
	noErr(t, s.Close())

	st, err = OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s = st.(*Store)
	t.Cleanup(func() { _ = s.Close() })
	noErr(t, s.Migrate(ctx))
	version, err := s.Meta().Get(ctx, "schema_version")
	noErr(t, err)
	if version != fmt.Sprintf("%d", SchemaVersion) {
		t.Fatalf("schema_version = %q, want %d", version, SchemaVersion)
	}
	for id, want := range map[string]string{"m1": "p:provider-thread", "m2": "m:m2"} {
		var key string
		noErr(t, s.queryRow(ctx, `SELECT thread_key FROM messages WHERE id = ?`, id).Scan(&key))
		if key != want {
			t.Fatalf("thread_key for %s = %q, want %q", id, key, want)
		}
	}
	threads, err := s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb_a", Limit: 10})
	noErr(t, err)
	if len(threads) != 2 {
		t.Fatalf("migrated threads = %+v", threads)
	}
}

func TestListThreadsTieBreakPaginationAndFilteredRepresentative(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)

	// Two messages in the same provider thread share a timestamp; the higher
	// id is the newest representative. A second thread ties across threads.
	older := threadMessage("m_t1_a", "mb_a", "t1-a", 100, func(m *domain.MessageMeta) {
		m.ThreadID = "thread-1"
		m.Subject = "special match"
	})
	newer := threadMessage("m_t1_z", "mb_a", "t1-z", 100, func(m *domain.MessageMeta) {
		m.ThreadID = "thread-1"
		m.Subject = "plain"
	})
	t2 := threadMessage("m_t2_mid", "mb_a", "t2", 100, func(m *domain.MessageMeta) {
		m.ThreadID = "thread-2"
		m.Subject = "other"
	})
	noErr(t, s.Messages().UpsertMessages(ctx, []domain.MessageMeta{older, newer, t2}))

	page1, err := s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb_a", Limit: 1})
	noErr(t, err)
	if len(page1) != 1 || page1[0].LatestID != "m_t2_mid" {
		t.Fatalf("tie page1 = %+v", page1)
	}
	page2, err := s.Messages().ListThreads(ctx, domain.MessageQuery{
		MailboxID: "mb_a", Limit: 1,
		BeforeTime: page1[0].LatestAt, BeforeID: page1[0].LatestID,
	})
	noErr(t, err)
	if len(page2) != 1 || page2[0].LatestID != "m_t1_z" || len(page2[0].Messages) != 2 {
		t.Fatalf("tie page2 = %+v", page2)
	}
	page3, err := s.Messages().ListThreads(ctx, domain.MessageQuery{
		MailboxID: "mb_a", Limit: 1,
		BeforeTime: page2[0].LatestAt, BeforeID: page2[0].LatestID,
	})
	noErr(t, err)
	if len(page3) != 0 {
		t.Fatalf("tie page3 = %+v", page3)
	}

	// Search filters select the newest *matching* message as representative
	// while every member in the folder scope is still returned.
	matched, err := s.Messages().ListThreads(ctx, domain.MessageQuery{
		MailboxID: "mb_a", Search: "special", Limit: 10,
	})
	noErr(t, err)
	if len(matched) != 1 || matched[0].LatestID != "m_t1_a" || len(matched[0].Messages) != 2 {
		t.Fatalf("filtered thread = %+v", matched)
	}
}

func TestListThreadsEmptyStoredKeyJoinsEffectiveThread(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	_, err := s.exec(ctx, `INSERT INTO messages (id, mailbox_id, provider_id, thread_key, subject, received_ms, cached_at) VALUES
		('x', 'mb_a', 'p_x', '', 'legacy key row', ?, ?),
		('m_other', 'mb_a', 'p_other', 'm:x', 'stored key row', ?, ?)`,
		ms(at(300)), ms(at(300)), ms(at(200)), ms(at(200)))
	noErr(t, err)
	threads, err := s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb_a", Limit: 10})
	noErr(t, err)
	if len(threads) != 1 || threads[0].ThreadKey != "m:x" || threads[0].LatestID != "x" ||
		len(threads[0].Messages) != 2 || threads[0].Messages[0].ID != "m_other" || threads[0].Messages[1].ID != "x" {
		t.Fatalf("effective fallback threads = %+v", threads)
	}
}

func TestParseRFCIDsCapsIdentifiers(t *testing.T) {
	var b strings.Builder
	for i := 0; i < maxMessageRefIDs+50; i++ {
		fmt.Fprintf(&b, "<ref-%d@example.com> ", i)
	}
	ids := parseRFCIDs(b.String())
	if len(ids) != maxMessageRefIDs {
		t.Fatalf("parseRFCIDs len = %d, want %d", len(ids), maxMessageRefIDs)
	}
}
