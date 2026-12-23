package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
)

func searchFTSMatchCount(t *testing.T, s *Store, query string) int {
	t.Helper()
	query = `"` + strings.ReplaceAll(query, `"`, `""`) + `"`
	var count int
	noErr(t, s.queryRow(t.Context(), `SELECT COUNT(*) FROM `+messageSearchFTSTable+`
		WHERE `+messageSearchFTSTable+` MATCH ?`, query).Scan(&count))
	return count
}

func TestSQLiteMessageSearchIndexLifecycle(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)

	// The first write creates the optional index and populates it through the
	// insert trigger.
	m := &domain.MessageMeta{
		ID: "m_life", MailboxID: "mb", ProviderID: "p1",
		Subject: "AlphaNeedle subject", FromName: "Original Sender",
		FromAddress: "sender@example.com",
		To:          []domain.Address{{Name: "Recipient Name", Email: "old-recip@old.example"}},
		Cc:          []domain.Address{{Email: "copy@example.com"}},
		ReplyTo:     "reply@example.com", ListID: "list.example",
		MessageIDHeader: "<rfc@example.com>", Snippet: "snippet needle",
		ReceivedAt: at(100), CachedAt: at(100), FolderIDs: []string{"INBOX"},
	}
	noErr(t, s.Messages().UpsertMessage(ctx, m))
	if got := searchFTSMatchCount(t, s, "AlphaNeedle"); got < 1 {
		t.Fatalf("fts rows after upsert = %d, want >= 1", got)
	}
	if got := searchFTSMatchCount(t, s, "Original Sender"); got < 1 {
		t.Fatalf("fts from_name rows after upsert = %d, want >= 1", got)
	}

	// Re-upserting the same (mailbox_id, provider_id) must remove the old
	// indexed values and add the new ones without duplicating rows.
	updated := *m
	updated.Subject = "BetaNeedle subject"
	updated.FromName = "Updated Sender"
	updated.FromAddress = "updated@example.com"
	updated.To = []domain.Address{{Name: "New Recipient", Email: "new-recipient@new.example"}}
	updated.Cc = nil
	updated.ReplyTo = "updated-reply@example.com"
	updated.ListID = "updated-list.example"
	updated.MessageIDHeader = "<updated@example.com>"
	updated.Snippet = "updated snippet"
	updated.ReceivedAt = at(200)
	noErr(t, s.Messages().UpsertMessage(ctx, &updated))
	if got := searchFTSMatchCount(t, s, "AlphaNeedle"); got != 0 {
		t.Fatalf("fts rows for old subject = %d, want 0", got)
	}
	if got := searchFTSMatchCount(t, s, "Updated Sender"); got < 1 {
		t.Fatalf("fts rows for updated from_name = %d, want >= 1", got)
	}
	if got := searchFTSMatchCount(t, s, "new-recipient"); got < 1 {
		t.Fatalf("fts rows for updated recipient = %d, want >= 1", got)
	}
	if got := searchFTSMatchCount(t, s, "old-recip@old.example"); got != 0 {
		t.Fatalf("fts rows for old recipient = %d, want 0", got)
	}

	// Raw SQL writes still maintain the index because triggers own it.
	_, err := s.exec(ctx, `INSERT INTO messages
		(id, mailbox_id, provider_id, subject, snippet, received_ms, cached_at)
		VALUES ('raw_1', 'mb', 'raw_p1', 'RawNeedle', 'raw snippet', ?, ?)`,
		ms(at(300)), ms(at(300)))
	noErr(t, err)
	if got := searchFTSMatchCount(t, s, "RawNeedle"); got != 1 {
		t.Fatalf("fts rows after raw insert = %d, want 1", got)
	}
	_, err = s.exec(ctx, `UPDATE messages SET subject = 'EditedNeedle' WHERE id = 'raw_1'`)
	noErr(t, err)
	if got := searchFTSMatchCount(t, s, "RawNeedle"); got != 0 {
		t.Fatalf("fts rows after raw update old term = %d, want 0", got)
	}
	if got := searchFTSMatchCount(t, s, "EditedNeedle"); got != 1 {
		t.Fatalf("fts rows after raw update new term = %d, want 1", got)
	}
	_, err = s.exec(ctx, `DELETE FROM messages WHERE id = 'raw_1'`)
	noErr(t, err)
	if got := searchFTSMatchCount(t, s, "EditedNeedle"); got != 0 {
		t.Fatalf("fts rows after raw delete = %d, want 0", got)
	}

	// Rolled-back writes must not leak into the index.
	sentinel := errors.New("rollback")
	err = s.InTx(ctx, func(ts domain.Store) error {
		rollbackMsg := &domain.MessageMeta{
			MailboxID: "mb", ProviderID: "rolled", Subject: "RolledBackNeedle",
			ReceivedAt: at(400), CachedAt: at(400),
		}
		noErr(t, ts.Messages().UpsertMessage(ctx, rollbackMsg))
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("tx err = %v, want sentinel", err)
	}
	if got := searchFTSMatchCount(t, s, "RolledBackNeedle"); got != 0 {
		t.Fatalf("fts rows after rollback = %d, want 0", got)
	}

	// Store delete paths also remove indexed rows.
	noErr(t, s.Messages().DeleteMessage(ctx, updated.ID))
	if got := searchFTSMatchCount(t, s, "BetaNeedle"); got != 0 {
		t.Fatalf("fts rows after DeleteMessage = %d, want 0", got)
	}
	batch := &domain.MessageMeta{
		ID: "m_batch", MailboxID: "mb_batch", ProviderID: "p_batch",
		Subject: "BatchNeedle", ReceivedAt: at(500), CachedAt: at(500),
	}
	noErr(t, s.Messages().UpsertMessage(ctx, batch))
	if got := searchFTSMatchCount(t, s, "BatchNeedle"); got != 1 {
		t.Fatalf("fts rows for batch fixture = %d, want 1", got)
	}
	noErr(t, s.Messages().DeleteMessagesByMailbox(ctx, "mb_batch"))
	if got := searchFTSMatchCount(t, s, "BatchNeedle"); got != 0 {
		t.Fatalf("fts rows after DeleteMessagesByMailbox = %d, want 0", got)
	}
	old := &domain.MessageMeta{
		ID: "m_prune", MailboxID: "mb_prune", ProviderID: "p_prune",
		Subject: "PruneNeedle", ReceivedAt: at(100), CachedAt: at(100),
	}
	noErr(t, s.Messages().UpsertMessage(ctx, old))
	n, err := s.Messages().PruneMessages(ctx, "mb_prune", at(200))
	noErr(t, err)
	if n != 1 {
		t.Fatalf("pruned = %d, want 1", n)
	}
	if got := searchFTSMatchCount(t, s, "PruneNeedle"); got != 0 {
		t.Fatalf("fts rows after PruneMessages = %d, want 0", got)
	}
}

func TestSQLiteMessageSearchSemanticsMatchLikeFallback(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	noErr(t, s.Folders().ReplaceFolders(ctx, "mb_a", []domain.Folder{
		{ID: "fld_inbox", MailboxID: "mb_a", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox},
		{ID: "fld_archive", MailboxID: "mb_a", ProviderID: "Archive", Name: "Archive", Role: domain.FolderArchive},
	}))
	noErr(t, s.Folders().ReplaceFolders(ctx, "mb_b", []domain.Folder{
		{ID: "fld_b_inbox", MailboxID: "mb_b", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox},
	}))

	msgs := []domain.MessageMeta{
		{
			ID: "m1", MailboxID: "mb_a", ProviderID: "p1", ThreadID: "thread-1",
			MessageIDHeader: "<rfc-only-token@example.com>",
			Subject:         "Alpha One 100% under_score! café",
			FromName:        "FromOnlyName Alice",
			FromAddress:     "from-only-token@example.com",
			ReplyTo:         "reply-only-token@example.com",
			To: []domain.Address{
				{Name: "Bob Name", Email: "bob@example.com"},
			},
			Cc:         []domain.Address{{Name: "Carol Name", Email: "carol@example.com"}},
			ListID:     "list-only-token@example.com",
			Snippet:    "snippet-only-token Éclair",
			ReceivedAt: at(100), CachedAt: at(100),
			FolderIDs: []string{"INBOX"}, Unread: true, Flagged: true,
		},
		{
			ID: "m2", MailboxID: "mb_a", ProviderID: "p2", ThreadID: "thread-1",
			MessageIDHeader: "<reply-two@example.com>",
			InReplyToHeader: "<rfc-only-token@example.com>",
			Subject:         "ALPHA reply two",
			FromName:        "Second Sender",
			FromAddress:     "second@example.com",
			To:              []domain.Address{{Name: "Delta Name", Email: "delta@example.net"}},
			Snippet:         "short ab xy",
			ReceivedAt:      at(200), CachedAt: at(200),
			FolderIDs: []string{"INBOX"},
		},
		{
			ID: "m3", MailboxID: "mb_a", ProviderID: "p3", ThreadID: "thread-2",
			MessageIDHeader: "<third@example.com>",
			Subject:         "Unrelated third",
			FromName:        "Third Sender",
			FromAddress:     "third@example.com",
			ReplyTo:         "thread-reply-match@example.com",
			Snippet:         "snippet with 50% and a_b",
			ReceivedAt:      at(150), CachedAt: at(150),
			FolderIDs: []string{"INBOX", "Archive"},
		},
		{
			ID: "m4", MailboxID: "mb_b", ProviderID: "p4",
			MessageIDHeader: "<fourth@example.com>",
			Subject:         `Quoted "phrase" and alpha`,
			FromName:        "Fourth Sender",
			FromAddress:     "fourth@example.com",
			Snippet:         "unicode Straße ÄÖÜ",
			ReceivedAt:      at(250), CachedAt: at(250),
			FolderIDs: []string{"INBOX"},
		},
	}
	noErr(t, s.Messages().UpsertMessages(ctx, msgs))

	if got := searchFTSMatchCount(t, s, "email"); got < 1 {
		t.Fatalf("raw fts JSON key should be indexed as an over-approximation, got %d", got)
	}
	// A pre-query confirms the JSON key is only a candidate: the exact LIKE
	// filtering in ListMessages must not return rows just because the raw JSON
	// contained an "email" field name.
	rows, err := s.Messages().ListMessages(ctx, domain.MessageQuery{Search: `"email"`, Limit: 10})
	noErr(t, err)
	if len(rows) != 0 {
		t.Fatalf("raw JSON key matched messages: %v", searchMessageIDs(rows))
	}

	queries := []domain.MessageQuery{
		{Search: "alpha", Limit: 20},
		{Search: "ALPHA", Limit: 20},
		{Search: "alPhA", Limit: 20},
		{Search: "Alpha One", Limit: 20},
		{Search: "100%", Limit: 20},
		{Search: "under_score", Limit: 20},
		{Search: "!", Limit: 20},
		{Search: "!!", Limit: 20},
		{Search: "%", Limit: 20},
		{Search: "_", Limit: 20},
		{Search: "bob@example.com", Limit: 20},
		{Search: "Bob Name", Limit: 20},
		{Search: `"email":`, Limit: 20},
		{Search: `"phrase"`, Limit: 20},
		{Search: "café", Limit: 20},
		{Search: "CAFÉ", Limit: 20},
		{Search: "Straße", Limit: 20},
		{Search: "ÄÖÜ", Limit: 20},
		{Search: "ab", Limit: 20},
		{Search: " xy ", Limit: 20},
		{Search: "reply-only-token", Limit: 20},
		{Search: "list-only-token", Limit: 20},
		{Search: "rfc-only-token", Limit: 20},
		{Search: "snippet-only-token", Limit: 20},
		{Search: "from-only-token", Limit: 20},
		{Search: "50%", Limit: 20},
		{Search: "a_b", Limit: 20},
		{Search: "no-such-text", Limit: 20},
		{Search: "alpha", MailboxID: "mb_a", Limit: 20},
		{Search: "alpha", MailboxID: "mb_a", FolderID: "fld_inbox", Limit: 20},
		{Search: "alpha", MailboxID: "mb_a", FolderRole: domain.FolderInbox, Limit: 20},
		{Search: "alpha", FolderRole: domain.FolderInbox, Limit: 20},
		{Search: "alpha", UnreadOnly: true, Limit: 20},
		{Search: "alpha", FlaggedOnly: true, Limit: 20},
		{Search: "alpha", MailboxID: "mb_a", Limit: 1},
		{Search: "alpha", MailboxID: "mb_a", Limit: 1, BeforeTime: at(200), BeforeID: "m2"},
		{Search: "alpha", MailboxID: "mb_a", Limit: 10, BeforeTime: at(250)},
		{Search: "alpha", MailboxID: "mb_a", Limit: 10, BeforeID: "m2"},
		{Search: "snippet", Limit: 20},
		{Search: "Recipient", Limit: 20},
	}
	for _, q := range queries {
		q := q
		t.Run(fmt.Sprintf("messages_%q", q.Search)+fmt.Sprintf("_%d_%s_%s", q.Limit, q.MailboxID, q.FolderID), func(t *testing.T) {
			s.search.sqliteDisabled.Store(false)
			enabled, err := s.Messages().ListMessages(ctx, q)
			noErr(t, err)
			s.search.sqliteDisabled.Store(true)
			fallback, err := s.Messages().ListMessages(ctx, q)
			noErr(t, err)
			s.search.sqliteDisabled.Store(false)
			if !reflect.DeepEqual(enabled, fallback) {
				t.Fatalf("search %q enabled=%v fallback=%v", q.Search, searchMessageIDs(enabled), searchMessageIDs(fallback))
			}
		})
	}

	threadQueries := []domain.MessageQuery{
		{Search: "alpha", Limit: 20},
		{Search: "ALPHA", Limit: 20},
		{Search: "100%", Limit: 20},
		{Search: "under_score", Limit: 20},
		{Search: "%", Limit: 20},
		{Search: "reply-only-token", Limit: 20},
		{Search: "list-only-token", Limit: 20},
		{Search: "rfc-only-token", Limit: 20},
		{Search: "snippet-only-token", Limit: 20},
		{Search: "snippet", Limit: 20},
		{Search: "café", Limit: 20},
		{Search: "ÄÖÜ", Limit: 20},
		{Search: "ab", Limit: 20},
		{Search: "alpha", MailboxID: "mb_a", Limit: 20},
		{Search: "alpha", MailboxID: "mb_a", FolderID: "fld_inbox", Limit: 20},
		{Search: "alpha", FolderRole: domain.FolderInbox, Limit: 20},
		{Search: "alpha", UnreadOnly: true, Limit: 20},
		{Search: "alpha", FlaggedOnly: true, Limit: 20},
		{Search: "alpha", MailboxID: "mb_a", Limit: 1},
		{Search: "alpha", MailboxID: "mb_a", Limit: 1, BeforeTime: at(200), BeforeID: "m2"},
	}
	for _, q := range threadQueries {
		q := q
		t.Run(fmt.Sprintf("threads_%q", q.Search)+fmt.Sprintf("_%d_%s_%s", q.Limit, q.MailboxID, q.FolderID), func(t *testing.T) {
			s.search.sqliteDisabled.Store(false)
			enabled, err := s.Messages().ListThreads(ctx, q)
			noErr(t, err)
			s.search.sqliteDisabled.Store(true)
			fallback, err := s.Messages().ListThreads(ctx, q)
			noErr(t, err)
			s.search.sqliteDisabled.Store(false)
			if !reflect.DeepEqual(enabled, fallback) {
				t.Fatalf("thread search %q enabled=%+v fallback=%+v", q.Search, enabled, fallback)
			}
		})
	}
}

func searchMessageIDs(rows []domain.MessageMeta) []string {
	out := make([]string, len(rows))
	for i := range rows {
		out[i] = rows[i].ID
	}
	return out
}

func TestSQLiteSearchIndexBackfillsOnMigrationAndFirstSearch(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "mail-v14.db")
	st, err := OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s := st.(*Store)
	noErr(t, s.Migrate(ctx))
	m := &domain.MessageMeta{
		ID: "legacy_m1", MailboxID: "mb", ProviderID: "p1",
		Subject: "LegacyNeedle subject", Snippet: "legacy snippet",
		ReceivedAt: at(100), CachedAt: at(100),
	}
	// Insert through the store first so all non-search schema columns and
	// triggers exist, then remove the v15 search index state to model a DB
	// upgraded from schema v14.
	noErr(t, s.Messages().UpsertMessage(ctx, m))
	_, err = s.exec(ctx, `DROP TRIGGER `+messageSearchFTSInsert)
	noErr(t, err)
	_, err = s.exec(ctx, `DROP TRIGGER `+messageSearchFTSDelete)
	noErr(t, err)
	_, err = s.exec(ctx, `DROP TRIGGER `+messageSearchFTSUpdate)
	noErr(t, err)
	_, err = s.exec(ctx, `DROP TABLE `+messageSearchFTSTable)
	noErr(t, err)
	_, err = s.exec(ctx, `DELETE FROM schema_migrations WHERE version = ?`, SchemaVersion)
	noErr(t, err)
	_, err = s.exec(ctx, `UPDATE meta SET value = ? WHERE "key" = 'schema_version'`, fmt.Sprintf("%d", SchemaVersion-1))
	noErr(t, err)
	noErr(t, s.Close())

	// Migrating an existing row set creates the index and backfills old rows.
	st, err = OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s = st.(*Store)
	t.Cleanup(func() { _ = s.Close() })
	noErr(t, s.Migrate(ctx))
	if got := searchFTSMatchCount(t, s, "LegacyNeedle"); got != 1 {
		t.Fatalf("fts rows after migration backfill = %d, want 1", got)
	}
	var table string
	noErr(t, s.queryRow(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`,
		messageSearchFTSTable).Scan(&table))
	if table != messageSearchFTSTable {
		t.Fatalf("fts table = %q", table)
	}
	found, err := s.Messages().ListMessages(ctx, domain.MessageQuery{Search: "LegacyNeedle", Limit: 10})
	noErr(t, err)
	if len(found) != 1 || found[0].ID != "legacy_m1" {
		t.Fatalf("backfilled search result = %v", searchMessageIDs(found))
	}

	// Remove the index state again but do not migrate: a direct search must
	// still lazily build the index and return the legacy row.
	_, err = s.exec(ctx, `DROP TRIGGER `+messageSearchFTSInsert)
	noErr(t, err)
	_, err = s.exec(ctx, `DROP TRIGGER `+messageSearchFTSDelete)
	noErr(t, err)
	_, err = s.exec(ctx, `DROP TRIGGER `+messageSearchFTSUpdate)
	noErr(t, err)
	_, err = s.exec(ctx, `DROP TABLE `+messageSearchFTSTable)
	noErr(t, err)
	s.search.sqliteReady.Store(false)
	s.search.sqliteDisabled.Store(false)
	found, err = s.Messages().ListMessages(ctx, domain.MessageQuery{Search: "LegacyNeedle", Limit: 10})
	noErr(t, err)
	if len(found) != 1 || found[0].ID != "legacy_m1" {
		t.Fatalf("lazily indexed search result = %v", searchMessageIDs(found))
	}
}

func TestSQLiteSearchCandidateUsesFTSIndexPlan(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	for i := 0; i < 100; i++ {
		m := domain.MessageMeta{
			ID: fmt.Sprintf("m_%03d", i), MailboxID: "mb", ProviderID: fmt.Sprintf("p_%03d", i),
			Subject: "ordinary message", Snippet: "ordinary snippet",
			ReceivedAt: at(int64(i + 1)), CachedAt: at(int64(i + 1)),
		}
		if i == 0 {
			m.Subject = "unique-index-needle"
		}
		noErr(t, s.Messages().UpsertMessage(ctx, &m))
	}
	rows, err := s.query(ctx, `EXPLAIN QUERY PLAN
		SELECT m.id FROM (SELECT rowid FROM `+messageSearchFTSTable+`
			WHERE `+messageSearchFTSTable+` MATCH ?) f
		CROSS JOIN messages m ON m.rowid = f.rowid
		WHERE m.mailbox_id = ? AND (LOWER(m.subject) LIKE ? ESCAPE '!')
		ORDER BY m.received_ms DESC, m.id DESC LIMIT ?`,
		`"unique-index-needle"`, "mb", `%unique-index-needle%`, 20)
	noErr(t, err)
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notused int64
		var detail string
		noErr(t, rows.Scan(&id, &parent, &notused, &detail))
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, messageSearchFTSTable) {
		t.Fatalf("query plan does not use %s: %s", messageSearchFTSTable, joined)
	}
	if !strings.Contains(joined, "INTEGER PRIMARY KEY") {
		t.Fatalf("query plan does not probe messages by rowid: %s", joined)
	}
	if strings.Contains(joined, "SCAN m\n") || strings.HasSuffix(joined, "SCAN m") {
		t.Fatalf("query plan scans all messages: %s", joined)
	}
}

func TestSQLiteSearchFallbackWhenIndexDisabled(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	m := &domain.MessageMeta{
		ID: "m_fallback", MailboxID: "mb", ProviderID: "p1",
		Subject: "FallbackNeedle", ReceivedAt: at(100), CachedAt: at(100),
	}
	s.search.sqliteDisabled.Store(true)
	noErr(t, s.Messages().UpsertMessage(ctx, m))
	var table string
	err := s.queryRow(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`,
		messageSearchFTSTable).Scan(&table)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unexpected sqlite_master lookup error: %v", err)
	}
	if err == nil {
		t.Fatalf("search index table %q created while disabled", table)
	}
	// The disabled optimization must not prevent writes or exact searches.
	found, err := s.Messages().ListMessages(ctx, domain.MessageQuery{Search: "FallbackNeedle", Limit: 10})
	noErr(t, err)
	if len(found) != 1 || found[0].ID != "m_fallback" {
		t.Fatalf("fallback search result = %v", searchMessageIDs(found))
	}
}

func TestSQLiteSearchIndexCreationRollsBackWithWriteTransaction(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	sentinel := errors.New("rollback")
	err := s.InTx(ctx, func(ts domain.Store) error {
		noErr(t, ts.Messages().UpsertMessage(ctx, &domain.MessageMeta{
			ID: "m_rollback_create", MailboxID: "mb", ProviderID: "p1",
			Subject: "RolledBackCreate", ReceivedAt: at(10), CachedAt: at(10),
		}))
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("tx err = %v, want sentinel", err)
	}
	var count int64
	noErr(t, s.queryRow(ctx, `SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = ?`, messageSearchFTSTable).Scan(&count))
	if count != 0 {
		t.Fatalf("fts table survived rolled-back first write: %d", count)
	}
	noErr(t, s.Messages().UpsertMessage(ctx, &domain.MessageMeta{
		ID: "m_after_rollback", MailboxID: "mb", ProviderID: "p2",
		Subject: "AfterRollbackNeedle", ReceivedAt: at(20), CachedAt: at(20),
	}))
	rows, err := s.Messages().ListMessages(ctx, domain.MessageQuery{Search: "AfterRollbackNeedle", Limit: 10})
	noErr(t, err)
	if len(rows) != 1 || rows[0].ID != "m_after_rollback" {
		t.Fatalf("search after rollback = %v", searchMessageIDs(rows))
	}
}

func TestSQLiteSearchIndexVisibleInsideWriteTransaction(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	noErr(t, s.InTx(ctx, func(ts domain.Store) error {
		noErr(t, ts.Messages().UpsertMessage(ctx, &domain.MessageMeta{
			ID: "m_tx_visible", MailboxID: "mb", ProviderID: "p1",
			Subject: "TransactionVisibleNeedle", ReceivedAt: at(10), CachedAt: at(10),
		}))
		rows, err := ts.Messages().ListMessages(ctx, domain.MessageQuery{
			Search: "TransactionVisibleNeedle", Limit: 10,
		})
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].ID != "m_tx_visible" {
			return fmt.Errorf("in-transaction search = %v", searchMessageIDs(rows))
		}
		threads, err := ts.Messages().ListThreads(ctx, domain.MessageQuery{
			MailboxID: "mb", Search: "TransactionVisibleNeedle", Limit: 10,
		})
		if err != nil {
			return err
		}
		if len(threads) != 1 || threads[0].LatestID != "m_tx_visible" {
			return fmt.Errorf("in-transaction thread search = %+v", threads)
		}
		return nil
	}))
}

func TestSQLiteSearchLargeCandidateSetFallsBackToLike(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	if !s.ensureMessageSearchIndex(ctx) {
		t.Fatal("SQLite FTS5 trigram search index is unavailable")
	}
	q := domain.MessageQuery{Limit: 10}
	budget := messageSearchCandidateBudget(q, false)
	total := budget + 100
	noErr(t, s.InTx(ctx, func(ts domain.Store) error {
		stmt, err := ts.(*Store).tx.PrepareContext(ctx, `INSERT INTO messages
			(id, mailbox_id, provider_id, thread_key, subject, received_ms, cached_at)
			VALUES (?, 'mb', ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := 0; i < total; i++ {
			id := fmt.Sprintf("m_common_%04d", i)
			if _, err := stmt.ExecContext(ctx, id, fmt.Sprintf("p_%04d", i),
				"m:"+id, fmt.Sprintf("CommonNeedle subject %d", i),
				ms(at(int64(i+1))), ms(at(int64(i+1)))); err != nil {
				return err
			}
		}
		return nil
	}))
	repo := &messageRepo{s: s}
	if _, ok := repo.messageSearchCandidate(ctx, "CommonNeedle", nil, nil, budget); ok {
		t.Fatal("large candidate set should fall back to the ordered LIKE scan")
	}
	rows, err := s.Messages().ListMessages(ctx, domain.MessageQuery{
		MailboxID: "mb", Search: "CommonNeedle", Limit: 10,
	})
	noErr(t, err)
	if len(rows) != 10 || rows[0].ID != fmt.Sprintf("m_common_%04d", total-1) {
		t.Fatalf("fallback page = %v", searchMessageIDs(rows))
	}
}

func ftsShadowStats(t *testing.T, s *Store) (int64, int64) {
	t.Helper()
	var count, bytes int64
	noErr(t, s.queryRow(t.Context(), `SELECT COUNT(*), COALESCE(SUM(LENGTH(block)), 0)
		FROM `+messageSearchFTSTable+`_data`).Scan(&count, &bytes))
	return count, bytes
}

func checkFTSIntegrity(t *testing.T, s *Store) {
	t.Helper()
	_, err := s.exec(t.Context(), `INSERT INTO `+messageSearchFTSTable+
		`(`+messageSearchFTSTable+`) VALUES ('integrity-check')`)
	noErr(t, err)
}

func legacyFTSUpdateTriggerSQL() string {
	columns := strings.Join(messageSearchFields, ", ")
	newColumns := make([]string, len(messageSearchFields))
	oldColumns := make([]string, len(messageSearchFields))
	for i, field := range messageSearchFields {
		newColumns[i] = "new." + field
		oldColumns[i] = "old." + field
	}
	return `CREATE TRIGGER ` + messageSearchFTSUpdate + ` AFTER UPDATE OF ` + columns + ` ON messages BEGIN
		INSERT INTO ` + messageSearchFTSTable + `(` + messageSearchFTSTable + `, rowid, ` + columns + `)
		VALUES ('delete', old.rowid, ` + strings.Join(oldColumns, ", ") + `);
		INSERT INTO ` + messageSearchFTSTable + `(rowid, ` + columns + `)
		VALUES (new.rowid, ` + strings.Join(newColumns, ", ") + `);
	END`
}

func TestSQLiteSearchCandidateBudgetBoundaries(t *testing.T) {
	for _, tc := range []struct {
		limit  int
		thread bool
		want   int
	}{
		{0, false, 200},
		{1, false, 64},
		{10, false, 64},
		{50, false, 200},
		{500, false, 512},
		{0, true, 100},
		{1, true, 32},
		{10, true, 32},
		{50, true, 100},
		{500, true, 128},
	} {
		if got := messageSearchCandidateBudget(domain.MessageQuery{Limit: tc.limit}, tc.thread); got != tc.want {
			t.Fatalf("budget(limit=%d, thread=%v) = %d, want %d", tc.limit, tc.thread, got, tc.want)
		}
	}
	if got := messageSearchCandidateBudget(domain.MessageQuery{Limit: 500}, true); got >= 1024 {
		t.Fatalf("thread candidate budget %d is not far below the legacy 1024 cap", got)
	}

	ctx := testCtx(t)
	s := openTestSQLite(t)
	if !s.ensureMessageSearchIndex(ctx) {
		t.Fatal("SQLite FTS5 trigram search index is unavailable")
	}
	msgs := make([]domain.MessageMeta, 0, 40)
	for i := 0; i < 40; i++ {
		msgs = append(msgs, domain.MessageMeta{
			ID: fmt.Sprintf("m_bound_%02d", i), MailboxID: "mb_bound", ProviderID: fmt.Sprintf("p_%02d", i),
			Subject: "BoundaryNeedle subject", ReceivedAt: at(int64(i + 1)), CachedAt: at(int64(i + 1)),
		})
	}
	noErr(t, s.Messages().UpsertMessages(ctx, msgs))

	repo := &messageRepo{s: s}
	baseWhere := []string{`m.mailbox_id = ?`}
	baseArgs := []any{"mb_bound"}
	if _, ok := repo.messageSearchCandidate(ctx, "BoundaryNeedle", baseWhere, baseArgs, 39); ok {
		t.Fatal("candidate budget below the 40 matches should fall back")
	}
	if _, ok := repo.messageSearchCandidate(ctx, "BoundaryNeedle", baseWhere, baseArgs, 40); !ok {
		t.Fatal("candidate budget equal to the 40 matches should use FTS")
	}
	if _, ok := repo.messageSearchCandidate(ctx, "BoundaryNeedle", baseWhere, baseArgs, 32); ok {
		t.Fatal("thread-sized budget below the matches should fall back")
	}
}

func compareSearchEnabledAndFallback(t *testing.T, s *Store, q domain.MessageQuery) {
	t.Helper()
	ctx := t.Context()
	s.search.sqliteDisabled.Store(false)
	enabledMsgs, err := s.Messages().ListMessages(ctx, q)
	noErr(t, err)
	enabledThreads, err := s.Messages().ListThreads(ctx, q)
	noErr(t, err)
	s.search.sqliteDisabled.Store(true)
	fallbackMsgs, err := s.Messages().ListMessages(ctx, q)
	noErr(t, err)
	fallbackThreads, err := s.Messages().ListThreads(ctx, q)
	noErr(t, err)
	s.search.sqliteDisabled.Store(false)
	if !reflect.DeepEqual(enabledMsgs, fallbackMsgs) {
		t.Fatalf("ListMessages mismatch for %+v: enabled=%v fallback=%v",
			q, searchMessageIDs(enabledMsgs), searchMessageIDs(fallbackMsgs))
	}
	if !reflect.DeepEqual(enabledThreads, fallbackThreads) {
		t.Fatalf("ListThreads mismatch for %+v: enabled=%+v fallback=%+v", q, enabledThreads, fallbackThreads)
	}
}

func TestSQLiteSearchThreadBudgetFallsBackAndPreservesSemantics(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	msgs := make([]domain.MessageMeta, 0, 60)
	for i := 0; i < 55; i++ {
		msgs = append(msgs, domain.MessageMeta{
			ID: fmt.Sprintf("sem_u_%02d", i), MailboxID: "mb_sem", ProviderID: fmt.Sprintf("pu_%02d", i),
			Subject: "shared needle topic", Unread: i%2 == 0, Flagged: i%3 == 0,
			ReceivedAt: at(int64(i + 1)), CachedAt: at(int64(i + 1)),
		})
	}
	for i := 0; i < 5; i++ {
		msgs = append(msgs, domain.MessageMeta{
			ID: fmt.Sprintf("sem_g_%02d", i), MailboxID: "mb_sem", ProviderID: fmt.Sprintf("pg_%02d", i),
			ThreadID: "group-thread", Subject: "shared needle topic",
			ReceivedAt: at(int64(101 + i)), CachedAt: at(int64(101 + i)),
		})
	}
	noErr(t, s.Messages().UpsertMessages(ctx, msgs))

	repo := &messageRepo{s: s}
	baseWhere := []string{`m.mailbox_id = ?`}
	baseArgs := []any{"mb_sem"}
	q := domain.MessageQuery{MailboxID: "mb_sem", Search: "shared needle", Limit: 20}
	if got := messageSearchCandidateBudget(q, false); got != 80 {
		t.Fatalf("message budget = %d, want 80", got)
	}
	if got := messageSearchCandidateBudget(q, true); got != 40 {
		t.Fatalf("thread budget = %d, want 40", got)
	}
	if _, ok := repo.messageSearchCandidate(ctx, q.Search, baseWhere, baseArgs, messageSearchCandidateBudget(q, false)); !ok {
		t.Fatal("60 matches should fit the message budget")
	}
	if _, ok := repo.messageSearchCandidate(ctx, q.Search, baseWhere, baseArgs, messageSearchCandidateBudget(q, true)); ok {
		t.Fatal("60 matches should exceed the thread budget")
	}

	page1, err := s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb_sem", Search: "shared needle", Limit: 10})
	noErr(t, err)
	if len(page1) != 10 {
		t.Fatalf("page1 = %v", searchMessageIDs(page1))
	}
	threadPage, err := s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb_sem", Search: "shared needle", Limit: 5})
	noErr(t, err)
	if len(threadPage) != 5 {
		t.Fatalf("thread page = %d", len(threadPage))
	}
	queries := []domain.MessageQuery{
		q,
		{MailboxID: "mb_sem", Search: "shared needle", Limit: 10, UnreadOnly: true},
		{MailboxID: "mb_sem", Search: "shared needle", Limit: 10, FlaggedOnly: true},
		{MailboxID: "mb_sem", Search: "shared needle", Limit: 10,
			BeforeTime: page1[len(page1)-1].ReceivedAt, BeforeID: page1[len(page1)-1].ID},
		{MailboxID: "mb_sem", Search: "shared needle", Limit: 5,
			BeforeTime: threadPage[len(threadPage)-1].LatestAt, BeforeID: threadPage[len(threadPage)-1].LatestID},
		{MailboxID: "mb_sem", Search: "shared needle", Limit: 100},
	}
	for _, query := range queries {
		compareSearchEnabledAndFallback(t, s, query)
	}

	// A sparse term stays on FTS for both paths and keeps thread membership.
	sparse := domain.MessageMeta{
		ID: "sem_sparse", MailboxID: "mb_sem", ProviderID: "p_sparse",
		ThreadID: "group-thread", Subject: "rare uniqueneedle alpha",
		ReceivedAt: at(500), CachedAt: at(500),
	}
	noErr(t, s.Messages().UpsertMessage(ctx, &sparse))
	qsparse := domain.MessageQuery{MailboxID: "mb_sem", Search: "uniqueneedle", Limit: 20}
	if _, ok := repo.messageSearchCandidate(ctx, qsparse.Search, baseWhere, baseArgs,
		messageSearchCandidateBudget(qsparse, true)); !ok {
		t.Fatal("sparse term should use the FTS candidate path")
	}
	found, err := s.Messages().ListMessages(ctx, qsparse)
	noErr(t, err)
	if len(found) != 1 || found[0].ID != "sem_sparse" {
		t.Fatalf("sparse messages = %v", searchMessageIDs(found))
	}
	threads, err := s.Messages().ListThreads(ctx, qsparse)
	noErr(t, err)
	if len(threads) != 1 || threads[0].LatestID != "sem_sparse" || len(threads[0].Messages) != 6 {
		t.Fatalf("sparse thread result = %+v", threads)
	}
}

func TestSQLiteSearchIndexTriggerSkipsUnchangedValuesAndUpgradesLegacy(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	m := &domain.MessageMeta{
		ID: "m_trigger", MailboxID: "mb", ProviderID: "p1",
		Subject: "StableNeedle subject", FromName: "Sender Name",
		FromAddress: "sender@example.com", ReplyTo: "reply@example.com",
		To:     []domain.Address{{Name: "Recipient", Email: "to@example.com"}},
		Cc:     []domain.Address{{Email: "cc@example.com"}},
		ListID: "list.example", MessageIDHeader: "<trigger@example.com>",
		Snippet: "snippet body", ReceivedAt: at(100), CachedAt: at(100),
	}
	noErr(t, s.Messages().UpsertMessage(ctx, m))
	count0, bytes0 := ftsShadowStats(t, s)

	// Same-content upsert must not rewrite FTS.
	noErr(t, s.Messages().UpsertMessage(ctx, m))
	if count, bytes := ftsShadowStats(t, s); count != count0 || bytes != bytes0 {
		t.Fatalf("same-content upsert rewrote FTS: (%d,%d) -> (%d,%d)", count0, bytes0, count, bytes)
	}
	// Flag-only update must not rewrite FTS.
	noErr(t, s.Messages().UpdateFlags(ctx, m.ID, true, true))
	if count, bytes := ftsShadowStats(t, s); count != count0 || bytes != bytes0 {
		t.Fatalf("flag update rewrote FTS: (%d,%d) -> (%d,%d)", count0, bytes0, count, bytes)
	}
	// A thread_key-only update is outside the UPDATE OF search column list.
	_, err := s.exec(ctx, `UPDATE messages SET thread_key = thread_key WHERE id = ?`, m.ID)
	noErr(t, err)
	if count, bytes := ftsShadowStats(t, s); count != count0 || bytes != bytes0 {
		t.Fatalf("thread_key-only update rewrote FTS: (%d,%d) -> (%d,%d)", count0, bytes0, count, bytes)
	}
	// UPDATE OF all search columns with identical values must not fire the
	// UPDATE trigger now that its WHEN guard compares old and new values.
	_, err = s.exec(ctx, `UPDATE messages SET thread_key = thread_key, subject = subject,
		from_name = from_name, from_address = from_address, reply_to = reply_to,
		to_json = to_json, cc_json = cc_json, list_id = list_id,
		rfc_message_id = rfc_message_id, snippet = snippet WHERE id = ?`, m.ID)
	noErr(t, err)
	if count, bytes := ftsShadowStats(t, s); count != count0 || bytes != bytes0 {
		t.Fatalf("same-value search-column update rewrote FTS: (%d,%d) -> (%d,%d)", count0, bytes0, count, bytes)
	}

	// Simulate a database created by the earlier trigger definition (without
	// WHEN) and verify the next ensure upgrades it in place without a rebuild.
	_, err = s.exec(ctx, `DROP TRIGGER `+messageSearchFTSUpdate)
	noErr(t, err)
	_, err = s.exec(ctx, legacyFTSUpdateTriggerSQL())
	noErr(t, err)
	s.search.sqliteReady.Store(false)
	if !s.ensureMessageSearchIndex(ctx) {
		t.Fatal("search index upgrade failed")
	}
	var triggerSQL string
	noErr(t, s.queryRow(ctx, `SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`,
		messageSearchFTSUpdate).Scan(&triggerSQL))
	if !strings.Contains(triggerSQL, "WHEN old.subject IS NOT new.subject") {
		t.Fatalf("legacy update trigger was not upgraded: %s", triggerSQL)
	}
	if count, bytes := ftsShadowStats(t, s); count != count0 || bytes != bytes0 {
		t.Fatalf("trigger upgrade rebuilt FTS: (%d,%d) -> (%d,%d)", count0, bytes0, count, bytes)
	}
	_, err = s.exec(ctx, `UPDATE messages SET subject = subject, snippet = snippet WHERE id = ?`, m.ID)
	noErr(t, err)
	if count, bytes := ftsShadowStats(t, s); count != count0 || bytes != bytes0 {
		t.Fatalf("upgraded WHEN guard rewrote FTS: (%d,%d) -> (%d,%d)", count0, bytes0, count, bytes)
	}

	// A real field change still refreshes FTS.
	_, err = s.exec(ctx, `UPDATE messages SET subject = 'ChangedNeedle subject' WHERE id = ?`, m.ID)
	noErr(t, err)
	if count, bytes := ftsShadowStats(t, s); count == count0 && bytes == bytes0 {
		t.Fatal("changed subject did not rewrite FTS")
	}
	if got := searchFTSMatchCount(t, s, "StableNeedle"); got != 0 {
		t.Fatalf("old term rows = %d, want 0", got)
	}
	if got := searchFTSMatchCount(t, s, "ChangedNeedle"); got != 1 {
		t.Fatalf("new term rows = %d, want 1", got)
	}
}

func TestSQLiteSearchIndexOptimizeAfterBulkDeletesAndRollback(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	if !s.ensureMessageSearchIndex(ctx) {
		t.Fatal("SQLite FTS5 trigram search index is unavailable")
	}
	seed := func(mailboxID, prefix, subject string, n int) []string {
		msgs := make([]domain.MessageMeta, 0, n)
		ids := make([]string, 0, n)
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("%s_%03d", prefix, i)
			ids = append(ids, id)
			msgs = append(msgs, domain.MessageMeta{
				ID: id, MailboxID: mailboxID, ProviderID: fmt.Sprintf("p_%s_%03d", prefix, i),
				Subject: subject, ReceivedAt: at(int64(i + 1)), CachedAt: at(int64(i + 1)),
			})
		}
		noErr(t, s.Messages().UpsertMessages(ctx, msgs))
		return ids
	}

	// Deleting below the threshold accumulates tombstones without optimizing;
	// crossing it triggers one optimize.
	ids := seed("mb_thresh", "thr", "ThresholdNeedle", 70)
	if s.search.pendingDeletes.Load() != 0 || s.search.optimizeRuns.Load() != 0 {
		t.Fatalf("unexpected initial maintenance state: pending=%d runs=%d",
			s.search.pendingDeletes.Load(), s.search.optimizeRuns.Load())
	}
	for i := 0; i < messageSearchOptimizeDeleteThreshold-1; i++ {
		noErr(t, s.Messages().DeleteMessage(ctx, ids[i]))
	}
	if got := s.search.optimizeRuns.Load(); got != 0 {
		t.Fatalf("optimize ran before threshold: %d", got)
	}
	if got := s.search.pendingDeletes.Load(); got != messageSearchOptimizeDeleteThreshold-1 {
		t.Fatalf("pending deletes = %d", got)
	}
	noErr(t, s.Messages().DeleteMessage(ctx, ids[messageSearchOptimizeDeleteThreshold-1]))
	if got := s.search.optimizeRuns.Load(); got != 1 {
		t.Fatalf("optimize runs after threshold = %d, want 1", got)
	}
	if got := s.search.pendingDeletes.Load(); got != 0 {
		t.Fatalf("pending deletes after optimize = %d, want 0", got)
	}
	remaining, err := s.Messages().ListMessages(ctx, domain.MessageQuery{
		MailboxID: "mb_thresh", Search: "ThresholdNeedle", Limit: 100,
	})
	noErr(t, err)
	if len(remaining) != 70-messageSearchOptimizeDeleteThreshold {
		t.Fatalf("remaining after threshold deletes = %d", len(remaining))
	}
	checkFTSIntegrity(t, s)

	// A bulk delete inside a rolled-back transaction must restore both the
	// rows and the FTS index, regardless of maintenance running inside the tx.
	seed("mb_roll", "roll", "RollbackNeedle", 70)
	sentinel := errors.New("rollback bulk delete")
	err = s.InTx(ctx, func(ts domain.Store) error {
		noErr(t, ts.Messages().DeleteMessagesByMailbox(ctx, "mb_roll"))
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("tx err = %v, want sentinel", err)
	}
	restored, err := s.Messages().ListMessages(ctx, domain.MessageQuery{
		MailboxID: "mb_roll", Search: "RollbackNeedle", Limit: 100,
	})
	noErr(t, err)
	if len(restored) != 70 {
		t.Fatalf("rolled-back search restored %d, want 70", len(restored))
	}
	checkFTSIntegrity(t, s)

	beforeRuns := s.search.optimizeRuns.Load()
	noErr(t, s.Messages().DeleteMessagesByMailbox(ctx, "mb_roll"))
	if got := s.search.optimizeRuns.Load(); got != beforeRuns+1 {
		t.Fatalf("bulk delete optimize runs = %d, want %d", got, beforeRuns+1)
	}
	gone, err := s.Messages().ListMessages(ctx, domain.MessageQuery{
		MailboxID: "mb_roll", Search: "RollbackNeedle", Limit: 100,
	})
	noErr(t, err)
	if len(gone) != 0 {
		t.Fatalf("deleted messages still found: %v", searchMessageIDs(gone))
	}
	checkFTSIntegrity(t, s)

	// Raw deletes only add FTS tombstones; optimize compacts the shadow data.
	seed("mb_compact", "cmp", "CompactNeedle", 100)
	_, err = s.exec(ctx, `DELETE FROM messages WHERE mailbox_id = ?`, "mb_compact")
	noErr(t, err)
	_, bloatedBytes := ftsShadowStats(t, s)
	if got := searchFTSMatchCount(t, s, "CompactNeedle"); got != 0 {
		t.Fatalf("raw delete left %d FTS rows", got)
	}
	runs := s.search.optimizeRuns.Load()
	s.optimizeMessageSearchIndex(ctx)
	if got := s.search.optimizeRuns.Load(); got != runs+1 {
		t.Fatalf("direct optimize runs = %d, want %d", got, runs+1)
	}
	_, compactedBytes := ftsShadowStats(t, s)
	if compactedBytes >= bloatedBytes {
		t.Fatalf("optimize did not compact FTS blocks: %d -> %d", bloatedBytes, compactedBytes)
	}
	checkFTSIntegrity(t, s)
}

func TestSQLiteSearchIndexReadyFastPathUsesNoPrepareOrSavepoint(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	first := &domain.MessageMeta{
		ID: "m_ready_1", MailboxID: "mb_ready", ProviderID: "p1",
		Subject: "ReadyFastPathNeedle", ReceivedAt: at(100), CachedAt: at(100),
	}
	noErr(t, s.Messages().UpsertMessage(ctx, first))
	if !s.search.sqliteReady.Load() {
		t.Fatal("root store did not publish committed search index readiness")
	}
	prepare0 := s.search.prepareCalls.Load()
	savepoint0 := s.search.savepointCalls.Load()
	if prepare0 != 1 || savepoint0 != 1 {
		t.Fatalf("initial prepare=%d savepoint=%d, want 1/1", prepare0, savepoint0)
	}

	second := &domain.MessageMeta{
		ID: "m_ready_2", MailboxID: "mb_ready", ProviderID: "p2",
		Subject: "ReadyFastPathNeedle two", ReceivedAt: at(200), CachedAt: at(200),
	}
	noErr(t, s.Messages().UpsertMessage(ctx, second))
	noErr(t, s.Messages().UpsertMessages(ctx, []domain.MessageMeta{{
		ID: "m_ready_3", MailboxID: "mb_ready", ProviderID: "p3",
		Subject: "ReadyFastPathNeedle three", ReceivedAt: at(300), CachedAt: at(300),
	}}))
	if _, err := s.Messages().ListMessages(ctx, domain.MessageQuery{
		MailboxID: "mb_ready", Search: "ReadyFastPathNeedle", Limit: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Messages().ListThreads(ctx, domain.MessageQuery{
		MailboxID: "mb_ready", Search: "ReadyFastPathNeedle", Limit: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if !s.ensureMessageSearchIndex(ctx) {
		t.Fatal("ready ensure returned false")
	}
	if got := s.search.prepareCalls.Load(); got != prepare0 {
		t.Fatalf("hot path prepare calls = %d, want %d", got, prepare0)
	}
	if got := s.search.savepointCalls.Load(); got != savepoint0 {
		t.Fatalf("hot path savepoint calls = %d, want %d", got, savepoint0)
	}
}

func TestSQLiteSearchIndexReadinessPublishesOnlyAfterCommit(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	sentinel := errors.New("rollback first index creation")
	err := s.InTx(ctx, func(ts domain.Store) error {
		noErr(t, ts.Messages().UpsertMessage(ctx, &domain.MessageMeta{
			ID: "m_tx_rollback", MailboxID: "mb_tx", ProviderID: "p1",
			Subject: "TxRollbackNeedle", ReceivedAt: at(10), CachedAt: at(10),
		}))
		if ts.(*Store).search.sqliteReady.Load() {
			t.Fatal("readiness published to root before transaction commit")
		}
		rows, err := ts.Messages().ListMessages(ctx, domain.MessageQuery{
			MailboxID: "mb_tx", Search: "TxRollbackNeedle", Limit: 10,
		})
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].ID != "m_tx_rollback" {
			return fmt.Errorf("in-tx search = %v", searchMessageIDs(rows))
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("tx err = %v, want sentinel", err)
	}
	if s.search.sqliteReady.Load() {
		t.Fatal("rolled-back transaction left root ready=true")
	}
	var tableCount int
	noErr(t, s.queryRow(ctx, `SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = ?`, messageSearchFTSTable).Scan(&tableCount))
	if tableCount != 0 {
		t.Fatalf("rolled-back index table count = %d, want 0", tableCount)
	}
	rows, err := s.Messages().ListMessages(ctx, domain.MessageQuery{
		MailboxID: "mb_tx", Search: "TxRollbackNeedle", Limit: 10,
	})
	noErr(t, err)
	if len(rows) != 0 {
		t.Fatalf("rolled-back messages still found: %v", searchMessageIDs(rows))
	}

	noErr(t, s.InTx(ctx, func(ts domain.Store) error {
		return ts.Messages().UpsertMessage(ctx, &domain.MessageMeta{
			ID: "m_tx_commit", MailboxID: "mb_tx", ProviderID: "p2",
			Subject: "TxCommitNeedle", ReceivedAt: at(20), CachedAt: at(20),
		})
	}))
	if !s.search.sqliteReady.Load() {
		t.Fatal("committed index creation did not publish readiness")
	}
	rows, err = s.Messages().ListMessages(ctx, domain.MessageQuery{
		MailboxID: "mb_tx", Search: "TxCommitNeedle", Limit: 10,
	})
	noErr(t, err)
	if len(rows) != 1 || rows[0].ID != "m_tx_commit" {
		t.Fatalf("committed search = %v", searchMessageIDs(rows))
	}
}

func TestSQLiteSearchIndexConcurrentFirstUse(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	const workers = 8
	start := make(chan struct{})
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errCh <- s.Messages().UpsertMessage(ctx, &domain.MessageMeta{
				ID: fmt.Sprintf("m_conc_%02d", i), MailboxID: "mb_conc",
				ProviderID: fmt.Sprintf("p_%02d", i), Subject: fmt.Sprintf("ConcurrentNeedle %d", i),
				ReceivedAt: at(int64(i + 1)), CachedAt: at(int64(i + 1)),
			})
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		noErr(t, err)
	}
	if !s.search.sqliteReady.Load() {
		t.Fatal("concurrent first use did not publish readiness")
	}
	rows, err := s.Messages().ListMessages(ctx, domain.MessageQuery{
		MailboxID: "mb_conc", Search: "ConcurrentNeedle", Limit: 20,
	})
	noErr(t, err)
	if len(rows) != workers {
		t.Fatalf("concurrent messages found = %d, want %d", len(rows), workers)
	}
	threads, err := s.Messages().ListThreads(ctx, domain.MessageQuery{
		MailboxID: "mb_conc", Search: "ConcurrentNeedle", Limit: 20,
	})
	noErr(t, err)
	if len(threads) != workers {
		t.Fatalf("concurrent threads found = %d, want %d", len(threads), workers)
	}
	checkFTSIntegrity(t, s)
}

func TestSQLiteSearchIndexFailureDisablesAndRollsBackDDL(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	// A conflicting regular table makes FTS preparation fail after trigger
	// creation; the savepoint must roll those triggers back and the store
	// must disable the optimization without failing writes or searches.
	_, err := s.exec(ctx, `CREATE TABLE `+messageSearchFTSTable+` (x TEXT)`)
	noErr(t, err)
	m := &domain.MessageMeta{
		ID: "m_fail", MailboxID: "mb_fail", ProviderID: "p1",
		Subject: "FailureFallbackNeedle", ReceivedAt: at(10), CachedAt: at(10),
	}
	noErr(t, s.Messages().UpsertMessage(ctx, m))
	if !s.search.sqliteDisabled.Load() {
		t.Fatal("index failure did not permanently disable optimization")
	}
	if s.search.sqliteReady.Load() {
		t.Fatal("failed index creation marked root ready")
	}
	var triggerCount int
	noErr(t, s.queryRow(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger'
		AND name IN (?, ?, ?)`, messageSearchFTSInsert, messageSearchFTSDelete, messageSearchFTSUpdate).Scan(&triggerCount))
	if triggerCount != 0 {
		t.Fatalf("failed preparation left %d triggers behind", triggerCount)
	}
	prepares := s.search.prepareCalls.Load()
	noErr(t, s.Messages().UpsertMessage(ctx, &domain.MessageMeta{
		ID: "m_fail_2", MailboxID: "mb_fail", ProviderID: "p2",
		Subject: "FailureFallbackNeedle two", ReceivedAt: at(20), CachedAt: at(20),
	}))
	if got := s.search.prepareCalls.Load(); got != prepares {
		t.Fatalf("disabled store retried preparation: %d -> %d", prepares, got)
	}
	rows, err := s.Messages().ListMessages(ctx, domain.MessageQuery{
		MailboxID: "mb_fail", Search: "FailureFallbackNeedle", Limit: 10,
	})
	noErr(t, err)
	if len(rows) != 2 {
		t.Fatalf("fallback search rows = %d, want 2", len(rows))
	}
}

func seedSearchBenchmark50k(tb testing.TB, s *Store, ctx context.Context) {
	tb.Helper()
	noErr(tb, s.InTx(ctx, func(ts domain.Store) error {
		stmt, err := ts.(*Store).tx.PrepareContext(ctx, `INSERT INTO messages
			(id, mailbox_id, provider_id, thread_id, thread_key, subject, from_name, from_address,
			 to_json, cc_json, snippet, received_ms, cached_at)
			VALUES (?, 'mb_bench', ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for i := 0; i < 50000; i++ {
			id := fmt.Sprintf("bench_%05d", i)
			subject := fmt.Sprintf("ordinary message subject %d", i%1000)
			snippet := fmt.Sprintf("routine notification body for item %d", i)
			if i == 49999 {
				subject = "rare benchmark needle"
			}
			if _, err := stmt.ExecContext(ctx,
				id, fmt.Sprintf("p_%05d", i), "m:"+id, subject,
				fmt.Sprintf("Sender %d", i), fmt.Sprintf("sender%d@example.com", i),
				`[{"name":"Recipient","email":"recipient@example.com"}]`, `[]`,
				snippet, ms(at(int64(i+1))), ms(at(int64(i+1)))); err != nil {
				return err
			}
		}
		return nil
	}))
}

func TestPostgresMessageSearchTrigramIndex(t *testing.T) {
	ctx := testCtx(t)
	s := openTestPostgres(t)
	if !s.postgresSearchReady() {
		t.Fatal("PostgreSQL pg_trgm search index was not prepared")
	}
	var exists bool
	noErr(t, s.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_indexes
		WHERE schemaname = current_schema() AND indexname = ?)`, pgMessageSearchIndex).Scan(&exists))
	if !exists {
		t.Fatalf("index %s was not created", pgMessageSearchIndex)
	}
	msgs := []domain.MessageMeta{
		{ID: "pg1", MailboxID: "mb1", ProviderID: "p1", ThreadKey: "t1",
			Subject: "PostgresNeedle subject", ReceivedAt: at(10)},
		{ID: "pg2", MailboxID: "mb1", ProviderID: "p2", ThreadKey: "t2",
			Subject: "other", To: []domain.Address{{Name: "Recipient", Email: "postgresneedle@example.com"}}, ReceivedAt: at(9)},
		{ID: "pg3", MailboxID: "mb1", ProviderID: "p3", ThreadKey: "t3",
			Subject: "100% literal_under", ReceivedAt: at(8)},
		{ID: "pg4", MailboxID: "mb1", ProviderID: "p4", ThreadKey: "t4",
			Subject: "hidden", Cc: []domain.Address{{Name: "PostgresNeedle", Email: "cc@example.com"}}, ReceivedAt: at(7)},
		{ID: "pg5", MailboxID: "mb1", ProviderID: "p5", ThreadKey: "t5",
			Subject: "unrelated", Snippet: "nothing to see", ReceivedAt: at(6)},
	}
	noErr(t, s.Messages().UpsertMessages(ctx, msgs))

	ids := func(rows []domain.MessageMeta) []string {
		out := make([]string, len(rows))
		for i := range rows {
			out[i] = rows[i].ID
		}
		return out
	}
	got, err := s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb1", Search: "postgresneedle", Limit: 50})
	noErr(t, err)
	if want := []string{"pg1", "pg2", "pg4"}; !reflect.DeepEqual(ids(got), want) {
		t.Fatalf("case-insensitive matches = %v, want %v", ids(got), want)
	}
	got, err = s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb1", Search: "100%", Limit: 50})
	noErr(t, err)
	if want := []string{"pg3"}; !reflect.DeepEqual(ids(got), want) {
		t.Fatalf("percent-escaped matches = %v, want %v", ids(got), want)
	}
	got, err = s.Messages().ListMessages(ctx, domain.MessageQuery{MailboxID: "mb1", Search: "PostgresNeedle", Limit: 1})
	noErr(t, err)
	if want := []string{"pg1"}; !reflect.DeepEqual(ids(got), want) {
		t.Fatalf("limited matches = %v, want %v", ids(got), want)
	}
	threads, err := s.Messages().ListThreads(ctx, domain.MessageQuery{MailboxID: "mb1", Search: "postgresneedle", Limit: 50})
	noErr(t, err)
	if len(threads) != 3 {
		t.Fatalf("thread matches = %d, want 3", len(threads))
	}

	var plan []string
	noErr(t, s.InTx(ctx, func(ds domain.Store) error {
		ts := ds.(*Store)
		if _, err := ts.exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
			return err
		}
		rows, err := ts.query(ctx, `EXPLAIN (COSTS OFF) SELECT id FROM messages WHERE `+
			messageSearchPostgresExpr("")+` LIKE ?`, postgresLikeContains("PostgresNeedle"))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			plan = append(plan, line)
		}
		return rows.Err()
	}))
	if joined := strings.Join(plan, "\n"); !strings.Contains(joined, pgMessageSearchIndex) {
		t.Fatalf("EXPLAIN did not use %s:\n%s", pgMessageSearchIndex, joined)
	}
}

func BenchmarkListMessagesSearchSQLite50k(b *testing.B) {
	ctx := testCtx(b)
	s := openTestSQLite(b)
	if !s.ensureMessageSearchIndex(ctx) {
		b.Fatal("SQLite FTS5 trigram search index is unavailable")
	}
	start := time.Now()
	seedSearchBenchmark50k(b, s, ctx)
	b.Logf("benchmark dataset setup: %v", time.Since(start))

	for _, tc := range []struct {
		name      string
		search    string
		wantCount int
		disabled  bool
	}{
		{"fts/sparse", "benchmark needle", 1, false},
		{"fts/common", "ordinary message", 50, false},
		{"like/sparse", "benchmark needle", 1, true},
		{"like/common", "ordinary message", 50, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s.search.sqliteDisabled.Store(tc.disabled)
			defer s.search.sqliteDisabled.Store(false)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rows, err := s.Messages().ListMessages(ctx, domain.MessageQuery{
					MailboxID: "mb_bench", Search: tc.search, Limit: 50,
				})
				if err != nil {
					b.Fatal(err)
				}
				if len(rows) != tc.wantCount {
					b.Fatalf("unexpected benchmark result count: %d", len(rows))
				}
			}
		})
	}
}

func BenchmarkListThreadsSearchSQLite50k(b *testing.B) {
	ctx := testCtx(b)
	s := openTestSQLite(b)
	if !s.ensureMessageSearchIndex(ctx) {
		b.Fatal("SQLite FTS5 trigram search index is unavailable")
	}
	start := time.Now()
	seedSearchBenchmark50k(b, s, ctx)
	b.Logf("benchmark dataset setup: %v", time.Since(start))

	for _, tc := range []struct {
		name      string
		search    string
		wantCount int
		disabled  bool
	}{
		{"fts/sparse", "benchmark needle", 1, false},
		{"fts/common", "ordinary message", 50, false},
		{"like/sparse", "benchmark needle", 1, true},
		{"like/common", "ordinary message", 50, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s.search.sqliteDisabled.Store(tc.disabled)
			defer s.search.sqliteDisabled.Store(false)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rows, err := s.Messages().ListThreads(ctx, domain.MessageQuery{
					MailboxID: "mb_bench", Search: tc.search, Limit: 50,
				})
				if err != nil {
					b.Fatal(err)
				}
				if len(rows) != tc.wantCount {
					b.Fatalf("unexpected benchmark result count: %d", len(rows))
				}
			}
		})
	}
}
