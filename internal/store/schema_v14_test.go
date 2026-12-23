package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

// TestSQLiteUpgradeV13ToV14AddsThreadIDIndex builds a v13 database, verifies
// the new index is absent, then runs Migrate and checks the upgrade path.
func TestSQLiteUpgradeV13ToV14AddsThreadIDIndex(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "mail-v13.db")
	st, err := OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s := st.(*Store)
	for _, mig := range migrations {
		if mig.Version > 13 {
			break
		}
		for _, stmt := range mig.Statements {
			_, err = s.db.ExecContext(ctx, stmt)
			noErr(t, err)
		}
	}
	_, err = s.db.ExecContext(ctx, `CREATE TABLE schema_migrations (version BIGINT PRIMARY KEY, applied_at BIGINT NOT NULL)`)
	noErr(t, err)
	for v := int64(1); v <= 13; v++ {
		_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, v, ms(time.Now()))
		noErr(t, err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO meta ("key", value) VALUES ('schema_version', '13')`)
	noErr(t, err)
	var before int64
	noErr(t, s.queryRow(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_messages_mailbox_thread_id'`).Scan(&before))
	if before != 0 {
		t.Fatalf("thread id index exists before migration: %d", before)
	}
	noErr(t, s.Close())

	st, err = OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s = st.(*Store)
	t.Cleanup(func() { _ = s.Close() })
	noErr(t, s.Migrate(ctx))
	noErr(t, s.Migrate(ctx))
	version, err := s.Meta().Get(ctx, "schema_version")
	noErr(t, err)
	if version != fmt.Sprintf("%d", SchemaVersion) {
		t.Fatalf("schema_version = %q, want %d", version, SchemaVersion)
	}
	cols := indexColumns(t, s, "idx_messages_mailbox_thread_id")
	if got := strings.Join(cols, ","); got != "mailbox_id,thread_id,thread_key" {
		t.Fatalf("index columns = %q", got)
	}
}

func TestSQLiteThreadCandidateQueryUsesThreadIDIndex(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	cols := indexColumns(t, s, "idx_messages_mailbox_thread_id")
	if got := strings.Join(cols, ","); got != "mailbox_id,thread_id,thread_key" {
		t.Fatalf("fresh database index columns = %q", got)
	}
	rows, err := s.query(ctx, `EXPLAIN QUERY PLAN SELECT DISTINCT thread_key FROM messages
		WHERE mailbox_id = ? AND thread_id = ? AND thread_key <> '' AND id <> ?`, "mb", "tid", "mid")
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
		t.Fatalf("plan rows: %v", err)
	}
	if !strings.Contains(strings.Join(plan, "\n"), "idx_messages_mailbox_thread_id") {
		t.Fatalf("candidate query plan does not use thread id index: %v", plan)
	}
}

func indexColumns(t *testing.T, s *Store, name string) []string {
	t.Helper()
	rows, err := s.query(testCtx(t), `PRAGMA index_info(`+name+`)`)
	noErr(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var seq, cid int64
		var col string
		noErr(t, rows.Scan(&seq, &cid, &col))
		out = append(out, col)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("index info: %v", err)
	}
	return out
}

func TestBatchMailboxReadersAndMetaPrefix(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	now := at(1)
	for _, id := range []string{"mb_1", "mb_2", "mb_3"} {
		noErr(t, s.Mailboxes().CreateMailbox(ctx, &domain.Mailbox{
			ID: id, Name: id, Provider: domain.ProviderIMAP, Email: id + "@example.test",
			State: domain.MailboxActive, CreatedAt: now, UpdatedAt: now,
		}))
	}
	noErr(t, s.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID: "mb_1", Kind: "imap_smtp", Ciphertext: "sealed-not-decrypted", UpdatedAt: now,
	}))
	creds, err := s.CredentialMailboxIDs(ctx, []string{"mb_1", "mb_2", "mb_3", "mb_1"})
	noErr(t, err)
	if len(creds) != 1 || !creds["mb_1"] {
		t.Fatalf("credential mailbox ids = %v", creds)
	}

	noErr(t, s.Folders().ReplaceFolders(ctx, "mb_1", []domain.Folder{
		{ID: "f2", MailboxID: "mb_1", ProviderID: "B", Name: "B", Role: domain.FolderOther, SortOrder: 2, UpdatedAt: now},
		{ID: "f1", MailboxID: "mb_1", ProviderID: "A", Name: "A", Role: domain.FolderInbox, SortOrder: 1, UpdatedAt: now},
	}))
	noErr(t, s.Folders().ReplaceFolders(ctx, "mb_2", []domain.Folder{
		{ID: "f3", MailboxID: "mb_2", ProviderID: "C", Name: "C", Role: domain.FolderSent, SortOrder: 0, UpdatedAt: now},
	}))
	batched, err := s.ListFoldersByMailbox(ctx, []string{"mb_1", "mb_2", "mb_3"})
	noErr(t, err)
	if len(batched) != 2 || len(batched["mb_1"]) != 2 || len(batched["mb_2"]) != 1 || len(batched["mb_3"]) != 0 {
		t.Fatalf("batched folders = %+v", batched)
	}
	if batched["mb_1"][0].ProviderID != "A" || batched["mb_1"][1].ProviderID != "B" {
		t.Fatalf("batched folder order = %+v", batched["mb_1"])
	}
	for _, id := range []string{"mb_1", "mb_2"} {
		single, err := s.Folders().ListFolders(ctx, id)
		noErr(t, err)
		if fmt.Sprintf("%+v", batched[id]) != fmt.Sprintf("%+v", single) {
			t.Fatalf("batched folders %s = %+v, want %+v", id, batched[id], single)
		}
	}

	for key, value := range map[string]string{
		"offline.archive.state.mb_1": "{}",
		"offline.archive.state.mb_2": "{}",
		"offline.archive.stateX":     "{}",
		"header.index.state.mb_1":    "{}",
		"sync.initdue.mb_1":          "1",
		"unrelated":                  "1",
	} {
		noErr(t, s.Meta().Set(ctx, key, value))
	}
	keys, err := s.MetaKeysByPrefix(ctx, []string{"offline.archive.state.", "header.index.state."})
	noErr(t, err)
	want := map[string]bool{
		"offline.archive.state.mb_1": true,
		"offline.archive.state.mb_2": true,
		"header.index.state.mb_1":    true,
	}
	if len(keys) != len(want) {
		t.Fatalf("meta keys = %v, want %v", keys, want)
	}
	for k := range want {
		if !keys[k] {
			t.Fatalf("missing meta key %q in %v", k, keys)
		}
	}
	empty, err := s.MetaKeysByPrefix(ctx, nil)
	noErr(t, err)
	if len(empty) != 0 {
		t.Fatalf("empty prefix keys = %v", empty)
	}
}
