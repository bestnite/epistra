package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"mail/internal/domain"
)

const (
	messageSearchFTSTable  = "message_search_fts"
	messageSearchFTSInsert = "messages_search_fts_ai"
	messageSearchFTSDelete = "messages_search_fts_ad"
	messageSearchFTSUpdate = "messages_search_fts_au"
	messageSearchSavepoint = "mail_message_search_index"

	// The FTS candidate path materializes, filters, and sorts every candidate
	// before applying the requested page limit. Its budget therefore scales
	// with the page size instead of accepting a fixed global candidate set,
	// and stays far below the old 1024 cap for the two-NOT-EXISTS thread path.
	messageSearchCandidateMinLimit       = 64
	messageSearchCandidateMaxLimit       = 512
	messageSearchThreadCandidateMinLimit = 32
	messageSearchThreadCandidateMaxLimit = 128
	messageSearchOptimizeDeleteThreshold = 64
	messageSearchOptimizeSavepoint       = "mail_message_search_optimize"

	pgMessageSearchIndex     = "idx_messages_search_trgm"
	pgMessageSearchSavepoint = "mail_message_search_index_pg"

	// Cross-instance advisory lock keys ("mail_mig" / "mail_src"). The schema
	// lock serializes PostgreSQL migrations; the search lock serializes
	// CREATE/DROP INDEX CONCURRENTLY across instances without holding a
	// transaction open during the build.
	pgMigrationAdvisoryLock   int64 = 0x6d61696c5f6d6967
	pgSearchIndexAdvisoryLock int64 = 0x6d61696c5f737263
)

// searchIndexState is shared by the root store and every transaction-scoped
// store it creates. Readiness is published to ready/pgReady only after the
// transaction that created or verified the index commits.
type searchIndexState struct {
	sqliteReady    atomic.Bool
	sqliteDisabled atomic.Bool
	pgReady        atomic.Bool

	prepareCalls   atomic.Int64
	savepointCalls atomic.Int64
	optimizeRuns   atomic.Int64
	pendingDeletes atomic.Int64
}

// messageSearchFields are the raw message columns covered by the optional
// SQLite candidate index. ListMessages searches all of them; ListThreads
// searches a subset. Indexing the union is safe because every caller still
// applies its original LIKE predicates to the candidate rows, so rows matched
// only through a field outside a caller's subset are discarded afterward.
var messageSearchFields = []string{
	"subject",
	"from_name",
	"from_address",
	"to_json",
	"cc_json",
	"reply_to",
	"list_id",
	"rfc_message_id",
	"snippet",
}

// messageSearchCandidateBudget returns the maximum number of FTS candidates
// accepted before falling back to the ordered LIKE scan. Thread queries run
// two correlated NOT EXISTS predicates per candidate so their budget is much
// smaller than the flat message budget.
func messageSearchCandidateBudget(q domain.MessageQuery, threadPath bool) int {
	limit := clampLimit(q.Limit)
	if threadPath {
		budget := limit * 2
		if budget < messageSearchThreadCandidateMinLimit {
			budget = messageSearchThreadCandidateMinLimit
		}
		if budget > messageSearchThreadCandidateMaxLimit {
			budget = messageSearchThreadCandidateMaxLimit
		}
		return budget
	}
	budget := limit * 4
	if budget < messageSearchCandidateMinLimit {
		budget = messageSearchCandidateMinLimit
	}
	if budget > messageSearchCandidateMaxLimit {
		budget = messageSearchCandidateMaxLimit
	}
	return budget
}

// messageSearchPostgresExpr builds the combined lower-case search text used
// by the optional PostgreSQL pg_trgm expression index. It mirrors the fields
// and JSON normalization of the exact LIKE predicates. The candidate only
// needs to be a superset; callers always re-check the original predicates.
func messageSearchPostgresExpr(alias string) string {
	p := ""
	if alias != "" {
		p = alias + "."
	}
	return `LOWER(` +
		`COALESCE(` + p + `subject, '') || ' ' || ` +
		`COALESCE(` + p + `from_name, '') || ' ' || ` +
		`COALESCE(` + p + `from_address, '') || ' ' || ` +
		`REPLACE(REPLACE(COALESCE(` + p + `to_json, ''), '"email":', ''), '"name":', '') || ' ' || ` +
		`REPLACE(REPLACE(COALESCE(` + p + `cc_json, ''), '"email":', ''), '"name":', '') || ' ' || ` +
		`COALESCE(` + p + `reply_to, '') || ' ' || ` +
		`COALESCE(` + p + `list_id, '') || ' ' || ` +
		`COALESCE(` + p + `rfc_message_id, '') || ' ' || ` +
		`COALESCE(` + p + `snippet, '')` +
		`)`
}

// postgresLikeContains builds a lower-case contains pattern using
// PostgreSQL's default backslash LIKE escape. It deliberately does not use
// ESCAPE in the SQL expression because that wraps the parameter in
// like_escape() and prevents the planner from using a pg_trgm index.
func postgresLikeContains(s string) string {
	escaped := strings.ToLower(s)
	escaped = strings.ReplaceAll(escaped, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `%`, `\%`)
	escaped = strings.ReplaceAll(escaped, `_`, `\_`)
	return "%" + escaped + "%"
}

type postgresSearchConn interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type storePostgresSearchConn struct{ s *Store }

func (c storePostgresSearchConn) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return c.s.exec(ctx, query, args...)
}

func (c storePostgresSearchConn) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return c.s.queryRow(ctx, query, args...)
}

// ensurePostgresSearchIndexOn installs pg_trgm when available and ensures the
// optional GiST trigram expression index exists and is valid. Every failure
// is reported as false so callers keep the exact LIKE path.
func ensurePostgresSearchIndexOn(ctx context.Context, c postgresSearchConn, concurrent bool) bool {
	var one int
	err := c.QueryRowContext(ctx, `SELECT 1 FROM pg_extension WHERE extname = 'pg_trgm'`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := c.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm`); err != nil {
			return false
		}
	} else if err != nil {
		return false
	}
	indexQuery := `SELECT i.indisvalid
		FROM pg_class c
		JOIN pg_index i ON i.indexrelid = c.oid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = current_schema() AND c.relname = '` + pgMessageSearchIndex + `'`
	var valid bool
	err = c.QueryRowContext(ctx, indexQuery).Scan(&valid)
	if err == nil && valid {
		return true
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err == nil {
		// A previous concurrent build was interrupted and left an INVALID
		// index. Drop it with the matching concurrency mode before rebuilding.
		drop := `DROP INDEX IF EXISTS ` + pgMessageSearchIndex
		if concurrent {
			drop = `DROP INDEX CONCURRENTLY IF EXISTS ` + pgMessageSearchIndex
		}
		if _, err := c.ExecContext(ctx, drop); err != nil {
			return false
		}
	}
	create := `CREATE INDEX IF NOT EXISTS ` + pgMessageSearchIndex +
		` ON messages USING gist ((` + messageSearchPostgresExpr("") + `) gist_trgm_ops)`
	if concurrent {
		create = `CREATE INDEX CONCURRENTLY IF NOT EXISTS ` + pgMessageSearchIndex +
			` ON messages USING gist ((` + messageSearchPostgresExpr("") + `) gist_trgm_ops)`
	}
	if _, err := c.ExecContext(ctx, create); err != nil {
		return false
	}
	var afterValid bool
	if err := c.QueryRowContext(ctx, indexQuery).Scan(&afterValid); err != nil {
		return false
	}
	return afterValid
}

// ensurePostgresSearchIndex prepares the optional PostgreSQL search index. On
// a root store it builds CONCURRENTLY outside a transaction under a
// cross-instance session advisory lock so a large build never blocks writes
// and concurrent instances serialize. Inside an existing transaction (or a
// tx-scoped Migrate) PostgreSQL forbids CONCURRENTLY, so it uses a
// transaction-scoped advisory lock and a savepoint-guarded transactional
// build. All failures keep the LIKE fallback.
func (s *Store) ensurePostgresSearchIndex(ctx context.Context) bool {
	if s == nil || s.dialect != dialectPostgres || s.search == nil {
		return false
	}
	if s.postgresSearchReady() {
		return true
	}
	if s.tx != nil {
		ok := s.ensurePostgresSearchIndexInTx(ctx)
		if ok {
			s.searchReadyLocal = true
		}
		return ok
	}
	ok := s.ensurePostgresSearchIndexConcurrent(ctx)
	if ok {
		s.search.pgReady.Store(true)
	}
	return ok
}

func (s *Store) ensurePostgresSearchIndexConcurrent(ctx context.Context) bool {
	if s.db == nil {
		return false
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, pgSearchIndexAdvisoryLock); err != nil {
		return false
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.ExecContext(unlockCtx, `SELECT pg_advisory_unlock($1)`, pgSearchIndexAdvisoryLock)
	}()
	return ensurePostgresSearchIndexOn(ctx, conn, true)
}

func (s *Store) ensurePostgresSearchIndexInTx(ctx context.Context) bool {
	if _, err := s.exec(ctx, `SAVEPOINT `+pgMessageSearchSavepoint); err != nil {
		return false
	}
	cleanup := func() {
		cleanupCtx := context.WithoutCancel(ctx)
		_, _ = s.exec(cleanupCtx, `ROLLBACK TO SAVEPOINT `+pgMessageSearchSavepoint)
		_, _ = s.exec(cleanupCtx, `RELEASE SAVEPOINT `+pgMessageSearchSavepoint)
	}
	if _, err := s.exec(ctx, `SELECT pg_advisory_xact_lock(?)`, pgSearchIndexAdvisoryLock); err != nil {
		cleanup()
		return false
	}
	if !ensurePostgresSearchIndexOn(ctx, storePostgresSearchConn{s}, false) {
		cleanup()
		return false
	}
	if _, err := s.exec(ctx, `RELEASE SAVEPOINT `+pgMessageSearchSavepoint); err != nil {
		return false
	}
	return true
}

func (s *Store) postgresSearchReady() bool {
	return s != nil && s.dialect == dialectPostgres && s.search != nil &&
		(s.search.pgReady.Load() || (s.tx != nil && s.searchReadyLocal))
}

func (s *Store) messageSearchReady() bool {
	return s != nil && s.dialect == dialectSQLite && s.search != nil &&
		(s.search.sqliteReady.Load() || (s.tx != nil && s.searchReadyLocal))
}

func postgresSearchQueryable(search string) bool {
	if !utf8.ValidString(search) || utf8.RuneCountInString(search) < 3 {
		return false
	}
	return !strings.ContainsRune(search, 0)
}

// postgresSearchCandidate bounds the pg_trgm candidate set before adding the
// indexed expression to the real query. GiST can stop after the threshold
// common terms, so common searches keep the ordered LIKE fallback while sparse
// searches still use the trigram index.
func (r *messageRepo) postgresSearchCandidate(ctx context.Context, search string, baseWhere []string, baseArgs []any, budget int) bool {
	if budget <= 0 {
		return false
	}
	where := append([]string(nil), baseWhere...)
	where = append(where, `(`+messageSearchPostgresExpr("m")+` LIKE ?)`)
	args := append([]any(nil), baseArgs...)
	args = append(args, postgresLikeContains(search), budget+1)
	query := `SELECT 1 FROM messages m WHERE ` + strings.Join(where, ` AND `) + ` LIMIT ?`
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return false
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > budget {
			return false
		}
	}
	return rows.Err() == nil
}

// ensureMessageSearchIndex creates the optional SQLite FTS5 trigram index
// and its maintenance triggers when needed. Once the root store observes the
// committed index as ready, this is a pure atomic load with no SQL and no
// savepoint. Any index failure disables the optimization for this store
// instead of affecting query results or writes.
func (s *Store) ensureMessageSearchIndex(ctx context.Context) bool {
	if s == nil || s.dialect != dialectSQLite || s.search == nil {
		return false
	}
	if s.search.sqliteDisabled.Load() {
		return false
	}
	if s.messageSearchReady() {
		return true
	}
	var ok bool
	var err error
	if s.tx != nil {
		ok, err = s.prepareMessageSearchIndexInSavepoint(ctx)
		if err == nil && ok {
			s.searchReadyLocal = true
		}
	} else {
		err = s.withTx(ctx, func(ts *Store) error {
			ok = ts.ensureMessageSearchIndex(ctx)
			return nil
		})
	}
	if err != nil {
		if ctx.Err() == nil {
			s.search.sqliteDisabled.Store(true)
		}
		return false
	}
	return ok
}

func (s *Store) prepareMessageSearchIndexInSavepoint(ctx context.Context) (bool, error) {
	s.search.savepointCalls.Add(1)
	if _, err := s.exec(ctx, `SAVEPOINT `+messageSearchSavepoint); err != nil {
		return false, err
	}
	ok, err := s.prepareMessageSearchIndex(ctx)
	if err != nil {
		cleanupCtx := context.WithoutCancel(ctx)
		_, _ = s.exec(cleanupCtx, `ROLLBACK TO SAVEPOINT `+messageSearchSavepoint)
		_, _ = s.exec(cleanupCtx, `RELEASE SAVEPOINT `+messageSearchSavepoint)
		return false, err
	}
	if _, err := s.exec(ctx, `RELEASE SAVEPOINT `+messageSearchSavepoint); err != nil {
		return false, err
	}
	return ok, nil
}

type messageSearchTriggerDef struct {
	name string
	sql  string
}

func messageSearchTriggerDefs() []messageSearchTriggerDef {
	columns := strings.Join(messageSearchFields, ", ")
	newColumns := make([]string, len(messageSearchFields))
	oldColumns := make([]string, len(messageSearchFields))
	changed := make([]string, len(messageSearchFields))
	for i, field := range messageSearchFields {
		newColumns[i] = "new." + field
		oldColumns[i] = "old." + field
		changed[i] = "old." + field + " IS NOT new." + field
	}
	newValues := strings.Join(newColumns, ", ")
	oldValues := strings.Join(oldColumns, ", ")
	return []messageSearchTriggerDef{
		{
			name: messageSearchFTSInsert,
			sql: `CREATE TRIGGER ` + messageSearchFTSInsert + ` AFTER INSERT ON messages BEGIN
			INSERT INTO ` + messageSearchFTSTable + `(rowid, ` + columns + `)
			VALUES (new.rowid, ` + newValues + `);
		END`,
		},
		{
			name: messageSearchFTSDelete,
			sql: `CREATE TRIGGER ` + messageSearchFTSDelete + ` AFTER DELETE ON messages BEGIN
			INSERT INTO ` + messageSearchFTSTable + `(` + messageSearchFTSTable + `, rowid, ` + columns + `)
			VALUES ('delete', old.rowid, ` + oldValues + `);
		END`,
		},
		{
			// SQLite fires UPDATE OF triggers whenever a listed column
			// appears in the SET list, even when the value is unchanged.
			// upsertOne writes every search column on conflict, so guard
			// the FTS rewrite with a value comparison over all 9 columns.
			name: messageSearchFTSUpdate,
			sql: `CREATE TRIGGER ` + messageSearchFTSUpdate + ` AFTER UPDATE OF ` + columns + ` ON messages
		WHEN ` + strings.Join(changed, " OR ") + `
		BEGIN
			INSERT INTO ` + messageSearchFTSTable + `(` + messageSearchFTSTable + `, rowid, ` + columns + `)
			VALUES ('delete', old.rowid, ` + oldValues + `);
			INSERT INTO ` + messageSearchFTSTable + `(rowid, ` + columns + `)
			VALUES (new.rowid, ` + newValues + `);
		END`,
		},
	}
}

func (s *Store) prepareMessageSearchIndex(ctx context.Context) (bool, error) {
	s.search.prepareCalls.Add(1)
	triggers := messageSearchTriggerDefs()

	var tableCount int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM sqlite_master
		WHERE type = 'table' AND name = ?`, messageSearchFTSTable).Scan(&tableCount); err != nil {
		return false, err
	}
	existing := make(map[string]string, len(triggers))
	rows, err := s.query(ctx, `SELECT name, sql FROM sqlite_master
		WHERE type = 'trigger' AND name IN (?, ?, ?)`,
		messageSearchFTSInsert, messageSearchFTSDelete, messageSearchFTSUpdate)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var name string
		var sqlText sql.NullString
		if err := rows.Scan(&name, &sqlText); err != nil {
			rows.Close()
			return false, err
		}
		if sqlText.Valid {
			existing[name] = strings.TrimSpace(sqlText.String)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, err
	}
	_ = rows.Close()

	if tableCount == 1 && len(existing) == len(triggers) {
		allCurrent := true
		for _, t := range triggers {
			if existing[t.name] != strings.TrimSpace(t.sql) {
				allCurrent = false
				break
			}
		}
		if allCurrent {
			return true, nil
		}
		// Table and trigger set are intact; only a trigger definition
		// changed (for example an older UPDATE trigger without the WHEN
		// guard). Replacing triggers preserves the existing index content.
		for _, t := range triggers {
			if existing[t.name] == strings.TrimSpace(t.sql) {
				continue
			}
			if _, err := s.exec(ctx, `DROP TRIGGER IF EXISTS `+t.name); err != nil {
				return false, err
			}
			if _, err := s.exec(ctx, t.sql); err != nil {
				return false, err
			}
		}
		return true, nil
	}

	if tableCount == 0 {
		columns := strings.Join(messageSearchFields, ", ")
		if _, err := s.exec(ctx, `CREATE VIRTUAL TABLE `+messageSearchFTSTable+` USING fts5(
			`+columns+`,
			content='messages',
			content_rowid='rowid',
			tokenize='trigram'
		)`); err != nil {
			return false, err
		}
	}
	for _, t := range triggers {
		if _, err := s.exec(ctx, `DROP TRIGGER IF EXISTS `+t.name); err != nil {
			return false, err
		}
		if _, err := s.exec(ctx, t.sql); err != nil {
			return false, err
		}
	}
	// Rebuild covers rows that predate the index and any partial index state.
	if _, err := s.exec(ctx, `INSERT INTO `+messageSearchFTSTable+`(`+messageSearchFTSTable+`) VALUES ('rebuild')`); err != nil {
		return false, err
	}
	return true, nil
}

// optimizeMessageSearchIndex compacts FTS5 segments after enough message
// deletions accumulated. Optimization is optional and runs inside a
// savepoint when in a transaction, so a failure rolls back only the
// maintenance step and never corrupts or aborts the calling transaction.
func (s *Store) optimizeMessageSearchIndex(ctx context.Context) {
	if s == nil || s.dialect != dialectSQLite || s.search == nil || !s.messageSearchReady() {
		return
	}
	stmt := `INSERT INTO ` + messageSearchFTSTable + `(` + messageSearchFTSTable + `) VALUES ('optimize')`
	ok := false
	if s.tx != nil {
		if _, err := s.exec(ctx, `SAVEPOINT `+messageSearchOptimizeSavepoint); err != nil {
			return
		}
		if _, err := s.exec(ctx, stmt); err == nil {
			if _, err := s.exec(ctx, `RELEASE SAVEPOINT `+messageSearchOptimizeSavepoint); err == nil {
				ok = true
			} else {
				cleanupCtx := context.WithoutCancel(ctx)
				_, _ = s.exec(cleanupCtx, `ROLLBACK TO SAVEPOINT `+messageSearchOptimizeSavepoint)
				_, _ = s.exec(cleanupCtx, `RELEASE SAVEPOINT `+messageSearchOptimizeSavepoint)
			}
		} else {
			cleanupCtx := context.WithoutCancel(ctx)
			_, _ = s.exec(cleanupCtx, `ROLLBACK TO SAVEPOINT `+messageSearchOptimizeSavepoint)
			_, _ = s.exec(cleanupCtx, `RELEASE SAVEPOINT `+messageSearchOptimizeSavepoint)
		}
	} else {
		if _, err := s.exec(ctx, stmt); err == nil {
			ok = true
		}
	}
	if ok {
		s.search.optimizeRuns.Add(1)
	}
}

// recordMessageSearchDeletes accumulates deleted message rows and runs the
// FTS5 optimize maintenance once enough tombstones collected. The caller runs
// it inside the same transaction as the DELETE so rollback restores both.
func (r *messageRepo) recordMessageSearchDeletes(ctx context.Context, ts *Store, affected int64) {
	if affected <= 0 || ts == nil || ts.dialect != dialectSQLite || ts.search == nil {
		return
	}
	if !ts.messageSearchReady() {
		return
	}
	pending := ts.search.pendingDeletes.Add(affected)
	if pending < messageSearchOptimizeDeleteThreshold {
		return
	}
	ts.search.pendingDeletes.Store(0)
	ts.optimizeMessageSearchIndex(ctx)
}

// messageSearchCandidate returns a SQLite FTS5 MATCH query when the candidate
// set fits the path-specific budget. The trigram phrase is only a superset
// filter; callers keep their original LOWER(...) LIKE predicates for exact
// semantics. Larger candidate sets fall back to the received-order LIKE scan
// so common terms still stop after filling one page.
func (r *messageRepo) messageSearchCandidate(ctx context.Context, search string, baseWhere []string, baseArgs []any, budget int) (string, bool) {
	if r.s.dialect != dialectSQLite || search == "" || budget <= 0 {
		return "", false
	}
	needle := strings.ToLower(search)
	if !messageSearchFTSQueryable(needle) {
		return "", false
	}
	if !r.s.ensureMessageSearchIndex(ctx) {
		return "", false
	}
	ftsQuery := `"` + strings.ReplaceAll(needle, `"`, `""`) + `"`
	probe := `SELECT 1 FROM (SELECT rowid FROM ` + messageSearchFTSTable +
		` WHERE ` + messageSearchFTSTable + ` MATCH ?) f
		CROSS JOIN messages m ON m.rowid = f.rowid`
	if len(baseWhere) > 0 {
		probe += ` WHERE ` + strings.Join(baseWhere, ` AND `)
	}
	probe += ` LIMIT ?`
	probeArgs := make([]any, 0, len(baseArgs)+2)
	probeArgs = append(probeArgs, ftsQuery)
	probeArgs = append(probeArgs, baseArgs...)
	probeArgs = append(probeArgs, budget+1)
	rows, err := r.s.query(ctx, probe, probeArgs...)
	if err != nil {
		if ctx.Err() == nil && r.s.search != nil {
			r.s.search.sqliteDisabled.Store(true)
		}
		return "", false
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		if count > budget {
			return "", false
		}
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() == nil && r.s.search != nil {
			r.s.search.sqliteDisabled.Store(true)
		}
		return "", false
	}
	return ftsQuery, true
}

func messageSearchFTSQueryable(needle string) bool {
	if !utf8.ValidString(needle) || utf8.RuneCountInString(needle) < 3 {
		return false
	}
	for _, r := range needle {
		// Trigram MATCH needs at least one trigram and quoted FTS syntax is
		// safest for ordinary text; unusual inputs fall back to plain LIKE.
		if r == 0 || r == '"' || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}
