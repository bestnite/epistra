package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

var testBase = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func at(offsetMS int64) time.Time {
	return testBase.Add(time.Duration(offsetMS) * time.Millisecond)
}

func testCtx(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func noErr(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func wantNotFound(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func wantInvalid(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
}

func wantConflict(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("want ErrConflict, got %v", err)
	}
}

func wantUniqueConflict(t *testing.T, err error) {
	t.Helper()
	wantConflict(t, err)
	var ue *UniqueError
	if !errors.As(err, &ue) {
		t.Fatalf("want *UniqueError, got %T (%v)", err, err)
	}
}

func wantTime(t *testing.T, got, want time.Time, label string) {
	t.Helper()
	if !got.Equal(want) {
		t.Fatalf("%s time mismatch: got %v want %v", label, got, want)
	}
}

func strSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type storeOpener func(t testing.TB) *Store

func openTestSQLite(t testing.TB) *Store {
	t.Helper()
	st, err := OpenSQLite(testCtx(t), filepath.Join(t.TempDir(), "mail.db"), 4)
	noErr(t, err)
	sqlite := st.(*Store)
	t.Cleanup(func() { _ = sqlite.Close() })
	noErr(t, sqlite.Migrate(testCtx(t)))
	return sqlite
}

func openTestPostgres(t testing.TB) *Store {
	t.Helper()
	dsn := os.Getenv("MAIL_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("MAIL_TEST_PG_DSN not set")
	}
	ctx := testCtx(t)
	st, err := OpenPostgres(ctx, dsn, 4)
	noErr(t, err)
	s := st.(*Store)
	t.Cleanup(func() { _ = s.Close() })
	// Each subtest gets a fresh schema. The migration test intentionally leaves
	// a newer schema version row behind, so drop app tables before migrating.
	noErr(t, dropPostgresTestTables(ctx, s.db))
	noErr(t, s.Migrate(ctx))
	return s
}

var postgresTestTables = []string{
	"schema_migrations", "meta", "mailboxes", "mailbox_credentials", "folders",
	"messages", "message_folders", "message_refs", "message_headers",
	"sync_states", "arrivals", "settings", "drafts", "uploads", "send_attempts",
	"destinations", "rules", "notification_jobs", "notify_links", "sessions",
	"oauth_states", "unsubscribe_attempts", "receipts", "content_jobs",
	"mcp_tokens", "ai_summaries", "ai_config",
}

func dropPostgresTestTables(ctx context.Context, db *sql.DB) error {
	quoted := make([]string, len(postgresTestTables))
	for i, name := range postgresTestTables {
		quoted[i] = name
	}
	_, err := db.ExecContext(ctx, `DROP TABLE IF EXISTS `+strings.Join(quoted, ", ")+` CASCADE`)
	return err
}

func runStoreSuite(t *testing.T, open storeOpener) {
	tests := []struct {
		name string
		fn   func(*testing.T, *Store)
	}{
		{"MigrationsMetaInstallation", testMigrationsMetaInstallation},
		{"InTx", testInTx},
		{"MailboxesAndFolders", testMailboxesAndFolders},
		{"Messages", testMessages},
		{"MessageListing", testMessageListing},
		{"SyncStatesAndArrivals", testSyncStatesAndArrivals},
		{"Settings", testSettings},
		{"Drafts", testDrafts},
		{"Uploads", testUploads},
		{"Attempts", testAttempts},
		{"DestinationsRulesJobsLinks", testDestinationsRulesJobsLinks},
		{"SessionsAndOAuth", testSessionsAndOAuth},
		{"UnsubscribeAndReceipts", testUnsubscribeAndReceipts},
		{"Stats", testStats},
		{"HistoryRetention", testHistoryRetention},
		{"Concurrency", testConcurrency},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.fn(t, open(t))
		})
	}
}

func TestSQLiteStore(t *testing.T) {
	runStoreSuite(t, openTestSQLite)
}

func TestPostgresStore(t *testing.T) {
	if os.Getenv("MAIL_TEST_PG_DSN") == "" {
		t.Skip("MAIL_TEST_PG_DSN not set")
	}
	runStoreSuite(t, openTestPostgres)
}

func TestSQLitePragmasAndPathSafety(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mail ?#.db")
	ctx := testCtx(t)
	st, err := OpenSQLite(ctx, path, 2)
	noErr(t, err)
	s := st.(*Store)
	defer s.Close()

	var mode string
	noErr(t, s.queryRow(ctx, `PRAGMA journal_mode`).Scan(&mode))
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	var fk, busy, sync int64
	noErr(t, s.queryRow(ctx, `PRAGMA foreign_keys`).Scan(&fk))
	noErr(t, s.queryRow(ctx, `PRAGMA busy_timeout`).Scan(&busy))
	noErr(t, s.queryRow(ctx, `PRAGMA synchronous`).Scan(&sync))
	if fk != 1 {
		t.Fatalf("foreign_keys = %d, want 1", fk)
	}
	if busy != 5000 {
		t.Fatalf("busy_timeout = %d, want 5000", busy)
	}
	if sync != 1 {
		t.Fatalf("synchronous = %d, want 1 (NORMAL)", sync)
	}

	if _, err := OpenSQLite(ctx, filepath.Join(dir, "missing", "mail.db"), 1); err == nil {
		t.Fatal("OpenSQLite with missing parent directory succeeded")
	}
	if _, err := OpenSQLite(ctx, dir, 1); err == nil {
		t.Fatal("OpenSQLite on a directory succeeded")
	}
	if _, err := Open(ctx, OpenOptions{Engine: "unknown"}); err == nil {
		t.Fatal("Open with unknown engine succeeded")
	}
	if _, err := Open(ctx, OpenOptions{Engine: EnginePostgres, PostgresDSN: ""}); err == nil {
		t.Fatal("OpenPostgres with empty dsn succeeded")
	}
	mem, err := Open(ctx, OpenOptions{Engine: EngineSQLite, SQLitePath: ":memory:", MaxOpenConns: 1})
	noErr(t, err)
	defer mem.Close()
	noErr(t, mem.Migrate(ctx))
	noErr(t, mem.Meta().Set(ctx, "mem", "ok"))
	got, err := mem.Meta().Get(ctx, "mem")
	noErr(t, err)
	if got != "ok" {
		t.Fatalf("memory db meta = %q", got)
	}
}

func testMigrationsMetaInstallation(t *testing.T, s *Store) {
	ctx := testCtx(t)
	noErr(t, Migrate(ctx, s))
	noErr(t, s.Migrate(ctx))
	noErr(t, s.Ping(ctx))
	if s.Engine() != EngineSQLite && s.Engine() != EnginePostgres {
		t.Fatalf("unexpected engine %q", s.Engine())
	}

	version, err := s.Meta().Get(ctx, "schema_version")
	noErr(t, err)
	if version != fmt.Sprintf("%d", SchemaVersion) {
		t.Fatalf("schema_version = %q, want %d", version, SchemaVersion)
	}
	var migrationCount int64
	noErr(t, s.queryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, SchemaVersion).Scan(&migrationCount))
	if migrationCount != 1 {
		t.Fatalf("migration count = %d, want 1", migrationCount)
	}

	wantTables := []string{
		"meta", "schema_migrations", "mailboxes", "mailbox_credentials", "folders",
		"messages", "message_folders", "sync_states", "arrivals", "settings",
		"drafts", "uploads", "send_attempts", "destinations", "rules",
		"notification_jobs", "notify_links", "sessions", "oauth_states",
		"unsubscribe_attempts", "receipts", "mcp_tokens",
	}
	quoted := make([]string, len(wantTables))
	for i, name := range wantTables {
		quoted[i] = "'" + name + "'"
	}
	inList := strings.Join(quoted, ",")
	var tableCount int64
	if s.Engine() == EngineSQLite {
		noErr(t, s.queryRow(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name IN (`+inList+`)`).Scan(&tableCount))
	} else {
		noErr(t, s.queryRow(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name IN (`+inList+`)`).Scan(&tableCount))
	}
	if tableCount != int64(len(wantTables)) {
		t.Fatalf("table count = %d, want %d", tableCount, len(wantTables))
	}

	// Meta CRUD and not-found.
	_, err = s.Meta().Get(ctx, "missing")
	wantNotFound(t, err)
	noErr(t, s.Meta().Set(ctx, "a", "1"))
	noErr(t, s.Meta().Set(ctx, "a", "2"))
	got, err := s.Meta().Get(ctx, "a")
	noErr(t, err)
	if got != "2" {
		t.Fatalf("meta a = %q, want 2", got)
	}
	noErr(t, s.Meta().Delete(ctx, "a"))
	noErr(t, s.Meta().Delete(ctx, "a"))
	_, err = s.Meta().Get(ctx, "a")
	wantNotFound(t, err)

	// EnsureInstallation: insert once, accept same, reject mismatch.
	noErr(t, s.EnsureInstallation(ctx, "inst-1"))
	noErr(t, s.EnsureInstallation(ctx, "inst-1"))
	err = s.EnsureInstallation(ctx, "inst-2")
	wantConflict(t, err)
	got, err = s.Meta().Get(ctx, "installation_id")
	noErr(t, err)
	if got != "inst-1" {
		t.Fatalf("installation_id = %q, want inst-1", got)
	}
	wantInvalid(t, s.EnsureInstallation(ctx, " "))
	noErr(t, EnsureInstallation(ctx, s, "inst-1"))
	wantConflict(t, EnsureInstallation(ctx, s, "inst-3"))

	// A database from a newer binary is rejected without changing metadata.
	_, err = s.exec(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		SchemaVersion+100, ms(time.Now()))
	noErr(t, err)
	err = s.Migrate(ctx)
	if !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("newer schema Migrate err = %v, want ErrUnsupported", err)
	}
	version, err = s.Meta().Get(ctx, "schema_version")
	noErr(t, err)
	if version != fmt.Sprintf("%d", SchemaVersion) {
		t.Fatalf("schema_version modified by rejected migration: %q", version)
	}
}

func testInTx(t *testing.T, s *Store) {
	ctx := testCtx(t)
	boom := errors.New("boom")
	err := s.InTx(ctx, func(ts domain.Store) error {
		if err := ts.Meta().Set(ctx, "tx_key", "value"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("want boom, got %v", err)
	}
	_, err = s.Meta().Get(ctx, "tx_key")
	wantNotFound(t, err)

	// Nested InTx reuses the outer transaction and rolls back together.
	err = s.InTx(ctx, func(ts domain.Store) error {
		if err := ts.Meta().Set(ctx, "outer", "1"); err != nil {
			return err
		}
		if err := ts.InTx(ctx, func(inner domain.Store) error {
			return inner.Meta().Set(ctx, "inner", "1")
		}); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("want boom, got %v", err)
	}
	_, err = s.Meta().Get(ctx, "outer")
	wantNotFound(t, err)
	_, err = s.Meta().Get(ctx, "inner")
	wantNotFound(t, err)

	// Nested success commits both writes.
	noErr(t, s.InTx(ctx, func(ts domain.Store) error {
		if err := ts.Meta().Set(ctx, "outer", "1"); err != nil {
			return err
		}
		return ts.InTx(ctx, func(inner domain.Store) error {
			return inner.Meta().Set(ctx, "inner", "1")
		})
	}))
	got, err := s.Meta().Get(ctx, "outer")
	noErr(t, err)
	if got != "1" {
		t.Fatalf("outer = %q", got)
	}
	got, err = s.Meta().Get(ctx, "inner")
	noErr(t, err)
	if got != "1" {
		t.Fatalf("inner = %q", got)
	}

	// Panic rolls the transaction back.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic to propagate")
			}
		}()
		_ = s.InTx(ctx, func(ts domain.Store) error {
			_ = ts.Meta().Set(ctx, "panic_key", "1")
			panic("tx panic")
		})
	}()
	_, err = s.Meta().Get(ctx, "panic_key")
	wantNotFound(t, err)
}
