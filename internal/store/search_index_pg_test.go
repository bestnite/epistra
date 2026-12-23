package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
)

func postgresTestDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("MAIL_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("MAIL_TEST_PG_DSN not set")
	}
	return dsn
}

func openPostgresAdmin(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	noErr(t, err)
	db.SetMaxOpenConns(1)
	noErr(t, db.PingContext(testCtx(t)))
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func postgresIndexValid(t *testing.T, s *Store, schema, indexName string) bool {
	t.Helper()
	var valid bool
	err := s.queryRow(t.Context(), `SELECT i.indisvalid
		FROM pg_class c
		JOIN pg_index i ON i.indexrelid = c.oid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = ? AND c.relname = ?`, schema, indexName).Scan(&valid)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	noErr(t, err)
	return valid
}

func explainPostgresQuery(t *testing.T, s *Store, query string, args ...any) string {
	t.Helper()
	rows, err := s.query(t.Context(), `EXPLAIN (COSTS OFF) `+query, args...)
	noErr(t, err)
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		noErr(t, rows.Scan(&line))
		lines = append(lines, line)
	}
	noErr(t, rows.Err())
	return strings.Join(lines, "\n")
}

func TestPostgresMessageSearchMigrateConcurrentAndRepeated(t *testing.T) {
	dsn := postgresTestDSN(t)
	ctx := testCtx(t)
	base := openTestPostgres(t)
	noErr(t, dropPostgresTestTables(ctx, base.db))
	// Exercise the missing-extension path too when the test role can drop it;
	// concurrent instances must not race CREATE EXTENSION or CREATE INDEX.
	admin := openPostgresAdmin(t, dsn)
	if _, err := admin.ExecContext(ctx, `DROP EXTENSION IF EXISTS pg_trgm CASCADE`); err != nil {
		t.Logf("keeping existing pg_trgm extension: %v", err)
	}

	const workers = 6
	stores := make([]*Store, workers)
	for i := range stores {
		st, err := OpenPostgres(ctx, dsn, 4)
		noErr(t, err)
		stores[i] = st.(*Store)
		t.Cleanup(func() { _ = st.Close() })
	}
	runRound := func() {
		start := make(chan struct{})
		errCh := make(chan error, workers)
		var wg sync.WaitGroup
		for _, s := range stores {
			wg.Add(1)
			go func(s *Store) {
				defer wg.Done()
				<-start
				errCh <- s.Migrate(ctx)
			}(s)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			noErr(t, err)
		}
	}
	// First concurrent round creates the schema/index from scratch; the
	// second concurrent round verifies repeated Migrate is idempotent.
	runRound()
	runRound()

	for i, s := range stores {
		if !s.postgresSearchReady() {
			t.Fatalf("store %d not ready after Migrate", i)
		}
	}
	var migrationCount int64
	noErr(t, stores[0].queryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`,
		SchemaVersion).Scan(&migrationCount))
	if migrationCount != 1 {
		t.Fatalf("schema_migrations version %d count = %d, want 1", SchemaVersion, migrationCount)
	}
	version, err := stores[0].Meta().Get(ctx, "schema_version")
	noErr(t, err)
	if version != fmt.Sprintf("%d", SchemaVersion) {
		t.Fatalf("schema_version = %q, want %d", version, SchemaVersion)
	}
	if !postgresIndexValid(t, stores[0], "public", pgMessageSearchIndex) {
		t.Fatalf("index %s missing or invalid after concurrent Migrate", pgMessageSearchIndex)
	}
}

func TestPostgresMessageSearchMigrateInsideTransaction(t *testing.T) {
	postgresTestDSN(t)
	dsn := os.Getenv("MAIL_TEST_PG_DSN")
	ctx := testCtx(t)
	base := openTestPostgres(t)
	noErr(t, dropPostgresTestTables(ctx, base.db))
	st, err := OpenPostgres(ctx, dsn, 2)
	noErr(t, err)
	s := st.(*Store)
	t.Cleanup(func() { _ = s.Close() })

	noErr(t, s.InTx(ctx, func(ts domain.Store) error {
		return ts.Migrate(ctx)
	}))
	if !s.postgresSearchReady() {
		t.Fatal("in-transaction Migrate did not publish search readiness after commit")
	}
	if !postgresIndexValid(t, s, "public", pgMessageSearchIndex) {
		t.Fatalf("index %s missing or invalid after in-transaction Migrate", pgMessageSearchIndex)
	}
	var version string
	noErr(t, s.queryRow(ctx, `SELECT value FROM meta WHERE "key" = 'schema_version'`).Scan(&version))
	if version != fmt.Sprintf("%d", SchemaVersion) {
		t.Fatalf("schema_version = %q, want %d", version, SchemaVersion)
	}

	// Rolling back a transaction that migrated must not publish readiness or
	// leave the search index behind.
	noErr(t, dropPostgresTestTables(ctx, base.db))
	st2, err := OpenPostgres(ctx, dsn, 2)
	noErr(t, err)
	s2 := st2.(*Store)
	t.Cleanup(func() { _ = s2.Close() })
	sentinel := errors.New("rollback migrate")
	err = s2.InTx(ctx, func(ts domain.Store) error {
		noErr(t, ts.Migrate(ctx))
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("tx err = %v, want sentinel", err)
	}
	if s2.postgresSearchReady() {
		t.Fatal("rolled-back Migrate published PostgreSQL search readiness")
	}
	var messagesExists bool
	noErr(t, s2.queryRow(ctx, `SELECT to_regclass('messages') IS NOT NULL`).Scan(&messagesExists))
	if messagesExists {
		t.Fatal("rolled-back Migrate left messages table behind")
	}
	noErr(t, s2.Migrate(ctx))
	if !s2.postgresSearchReady() || !postgresIndexValid(t, s2, "public", pgMessageSearchIndex) {
		t.Fatal("Migrate after rollback did not prepare the search index")
	}
}

func TestPostgresMessageSearchDefaultPlannerCommonAndSparse(t *testing.T) {
	postgresTestDSN(t)
	ctx := testCtx(t)
	s := openTestPostgres(t)
	if !s.postgresSearchReady() {
		t.Fatal("PostgreSQL pg_trgm search index was not prepared")
	}
	_, err := s.exec(ctx, `INSERT INTO messages (
		id, mailbox_id, provider_id, thread_key, subject, from_name, from_address,
		to_json, cc_json, snippet, received_ms, cached_at, unread, flagged
	)
	SELECT 'pgplan_' || g, 'mb_plan', 'p_' || g, 'm:pgplan_' || g,
		CASE WHEN g = 19999 THEN 'rare planner needle' ELSE 'ordinary message subject ' || (g % 1000) END,
		'Sender ' || g, 'sender' || g || '@example.com', '[]', '[]',
		'routine notification body for item ' || g,
		g + 1, g + 1,
		CASE WHEN g % 2 = 0 THEN 1 ELSE 0 END,
		CASE WHEN g % 3 = 0 THEN 1 ELSE 0 END
	FROM generate_series(0, 19999) g`)
	noErr(t, err)
	_, err = s.exec(ctx, `ANALYZE messages`)
	noErr(t, err)

	// The default planner should keep the common-term LIKE on a sequential
	// scan (not a full trigram bitmap) and still use the trigram index for a
	// sparse term.
	commonPlan := explainPostgresQuery(t, s,
		`SELECT id FROM messages WHERE `+messageSearchPostgresExpr("")+` LIKE ?`,
		postgresLikeContains("ordinary message"))
	if strings.Contains(commonPlan, pgMessageSearchIndex) {
		t.Fatalf("default planner used trigram index for common term:\n%s", commonPlan)
	}
	sparsePlan := explainPostgresQuery(t, s,
		`SELECT id FROM messages WHERE `+messageSearchPostgresExpr("")+` LIKE ?`,
		postgresLikeContains("planner needle"))
	if !strings.Contains(sparsePlan, pgMessageSearchIndex) {
		t.Fatalf("default planner did not use %s for sparse term:\n%s", pgMessageSearchIndex, sparsePlan)
	}

	commonQuery := domain.MessageQuery{MailboxID: "mb_plan", Search: "ordinary message", Limit: 50}
	rows, err := s.Messages().ListMessages(ctx, commonQuery)
	noErr(t, err)
	if len(rows) != 50 || rows[0].ID != "pgplan_19998" {
		t.Fatalf("common message page = %v", searchMessageIDs(rows[:minInt(len(rows), 3)]))
	}
	threads, err := s.Messages().ListThreads(ctx, commonQuery)
	noErr(t, err)
	if len(threads) != 50 || threads[0].LatestID != "pgplan_19998" {
		t.Fatalf("common thread page = %d", len(threads))
	}
	sparseQuery := domain.MessageQuery{MailboxID: "mb_plan", Search: "planner needle", Limit: 50}
	rows, err = s.Messages().ListMessages(ctx, sparseQuery)
	noErr(t, err)
	if len(rows) != 1 || rows[0].ID != "pgplan_19999" {
		t.Fatalf("sparse messages = %v", searchMessageIDs(rows))
	}
	threads, err = s.Messages().ListThreads(ctx, sparseQuery)
	noErr(t, err)
	if len(threads) != 1 || threads[0].LatestID != "pgplan_19999" || len(threads[0].Messages) != 1 {
		t.Fatalf("sparse threads = %+v", threads)
	}

	// Default-planner common searches must not regress severely against the
	// exact LIKE fallback path (the probe should reject the common term early).
	best := func(fn func() error) time.Duration {
		var min time.Duration
		for i := 0; i < 3; i++ {
			start := time.Now()
			noErr(t, fn())
			elapsed := time.Since(start)
			if i == 0 || elapsed < min {
				min = elapsed
			}
		}
		return min
	}
	enabledCommon := best(func() error {
		_, err := s.Messages().ListMessages(ctx, commonQuery)
		return err
	})
	s.search.pgReady.Store(false)
	fallbackCommon := best(func() error {
		_, err := s.Messages().ListMessages(ctx, commonQuery)
		return err
	})
	s.search.pgReady.Store(true)
	if enabledCommon > fallbackCommon*5+100*time.Millisecond {
		t.Fatalf("common search with trigram candidate %v is much slower than LIKE fallback %v",
			enabledCommon, fallbackCommon)
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestPostgresMessageSearchFallsBackWithoutExtensionPrivilege(t *testing.T) {
	dsn := postgresTestDSN(t)
	ctx := testCtx(t)
	admin := openPostgresAdmin(t, dsn)

	dropRole := func() {
		_, _ = admin.ExecContext(ctx, `DROP SCHEMA IF EXISTS mail_search_fallback CASCADE`)
		_, _ = admin.ExecContext(ctx, `DROP OWNED BY mail_search_limited`)
		_, _ = admin.ExecContext(ctx, `DROP ROLE IF EXISTS mail_search_limited`)
	}
	dropRole()
	if _, err := admin.ExecContext(ctx, `CREATE ROLE mail_search_limited LOGIN PASSWORD 'limited'`); err != nil {
		t.Skipf("cannot create restricted role: %v", err)
	}
	if _, err := admin.ExecContext(ctx, `CREATE SCHEMA mail_search_fallback AUTHORIZATION mail_search_limited`); err != nil {
		dropRole()
		t.Skipf("cannot create restricted schema: %v", err)
	}
	if _, err := admin.ExecContext(ctx, `DO $$ BEGIN
		EXECUTE format('GRANT CONNECT ON DATABASE %I TO mail_search_limited', current_database());
		EXECUTE format('REVOKE CREATE ON DATABASE %I FROM mail_search_limited', current_database());
	END $$`); err != nil {
		dropRole()
		t.Skipf("cannot configure restricted role: %v", err)
	}
	if _, err := admin.ExecContext(ctx, `ALTER ROLE mail_search_limited SET search_path TO mail_search_fallback`); err != nil {
		dropRole()
		t.Skipf("cannot configure role search_path: %v", err)
	}
	if _, err := admin.ExecContext(ctx, `DROP EXTENSION IF EXISTS pg_trgm CASCADE`); err != nil {
		dropRole()
		t.Skipf("cannot drop pg_trgm to simulate unavailable extension: %v", err)
	}
	t.Cleanup(func() {
		dropRole()
		_, _ = admin.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm`)
	})

	u, err := url.Parse(dsn)
	noErr(t, err)
	u.User = url.UserPassword("mail_search_limited", "limited")
	st, err := OpenPostgres(ctx, u.String(), 2)
	noErr(t, err)
	limited := st.(*Store)
	t.Cleanup(func() { _ = limited.Close() })

	// Migrate must succeed without pg_trgm or CREATE EXTENSION privilege and
	// keep exact read-only search working through the LIKE fallback.
	noErr(t, limited.Migrate(ctx))
	if limited.postgresSearchReady() {
		t.Fatal("search index reported ready despite extension permission failure")
	}
	if postgresIndexValid(t, limited, "mail_search_fallback", pgMessageSearchIndex) {
		t.Fatal("trigram index was created without extension privileges")
	}
	msg := &domain.MessageMeta{
		ID: "pgl_1", MailboxID: "mb_limited", ProviderID: "p1",
		ThreadKey: "t1", Subject: "LimitedFallbackNeedle",
		ReceivedAt: at(10),
	}
	noErr(t, limited.Messages().UpsertMessage(ctx, msg))
	rows, err := limited.Messages().ListMessages(ctx, domain.MessageQuery{
		MailboxID: "mb_limited", Search: "LimitedFallbackNeedle", Limit: 10,
	})
	noErr(t, err)
	if len(rows) != 1 || rows[0].ID != "pgl_1" {
		t.Fatalf("fallback messages = %v", searchMessageIDs(rows))
	}
	threads, err := limited.Messages().ListThreads(ctx, domain.MessageQuery{
		MailboxID: "mb_limited", Search: "LimitedFallbackNeedle", Limit: 10,
	})
	noErr(t, err)
	if len(threads) != 1 || threads[0].LatestID != "pgl_1" {
		t.Fatalf("fallback threads = %+v", threads)
	}
}
