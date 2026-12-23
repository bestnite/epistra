// Package store implements the persistence contract in internal/domain for
// both pure-Go SQLite and PostgreSQL.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
	"modernc.org/sqlite"

	"mail/internal/domain"
)

// Engine names accepted by OpenOptions.
const (
	EngineSQLite   = "sqlite"
	EnginePostgres = "postgres"
)

// OpenOptions selects the database engine and connection settings.
type OpenOptions struct {
	Engine       string // "sqlite" or "postgres"
	SQLitePath   string
	PostgresDSN  string
	MaxOpenConns int
}

// UniqueError reports a uniqueness/primary-key violation as a conflict. It
// wraps domain.ErrConflict so callers may use either errors.Is or errors.As.
type UniqueError struct {
	Operation  string
	Constraint string
}

func (e *UniqueError) Error() string {
	if e.Constraint != "" {
		return "conflict: " + e.Operation + " (" + e.Constraint + ")"
	}
	return "conflict: " + e.Operation
}

func (e *UniqueError) Unwrap() error { return domain.ErrConflict }

// Store is a root or transaction-scoped domain.Store.
type Store struct {
	db      *sql.DB
	dialect dialect
	engine  string
	tx      *sql.Tx
	search  *searchIndexState
	// searchReadyLocal records that this transaction created or verified the
	// optional search index. Readiness is published to the root store only
	// after the transaction commits so a rollback cannot leave a false
	// ready state behind.
	searchReadyLocal bool
}

var _ domain.Store = (*Store)(nil)

type dialect int

const (
	dialectSQLite dialect = iota
	dialectPostgres
)

// Open opens a store for the selected engine without running migrations.
func Open(ctx context.Context, opts OpenOptions) (domain.Store, error) {
	switch opts.Engine {
	case EngineSQLite:
		return OpenSQLite(ctx, opts.SQLitePath, opts.MaxOpenConns)
	case EnginePostgres:
		return OpenPostgres(ctx, opts.PostgresDSN, opts.MaxOpenConns)
	default:
		return nil, fmt.Errorf("%w: unknown database engine", domain.ErrInvalid)
	}
}

// OpenSQLite opens a SQLite database using modernc.org/sqlite. The parent
// directory must already exist.
func OpenSQLite(ctx context.Context, path string, maxConns int) (domain.Store, error) {
	dsn, err := sqliteDSN(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if maxConns <= 0 {
		maxConns = 1
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{
		db:      db,
		dialect: dialectSQLite,
		engine:  EngineSQLite,
		search:  &searchIndexState{},
	}, nil
}

// OpenPostgres opens a PostgreSQL database using pgx/v5's pure-Go stdlib
// driver. DSN/TLS validation is the caller's responsibility.
func OpenPostgres(ctx context.Context, dsn string, maxConns int) (domain.Store, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("%w: empty postgres dsn", domain.ErrInvalid)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	if maxConns <= 0 {
		maxConns = 4
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{
		db:      db,
		dialect: dialectPostgres,
		engine:  EnginePostgres,
		search:  &searchIndexState{},
	}, nil
}

func sqliteDSN(path string) (string, error) {
	if path == "" || strings.ContainsRune(path, 0) {
		return "", fmt.Errorf("%w: invalid sqlite path", domain.ErrInvalid)
	}
	if path == ":memory:" {
		q := url.Values{}
		q.Add("_pragma", "busy_timeout(5000)")
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
		q.Add("_pragma", "foreign_keys(ON)")
		q.Set("_txlock", "immediate")
		q.Set("cache", "shared")
		return "file::memory:?" + q.Encode(), nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(abs)
	fi, err := os.Stat(parent)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%w: sqlite parent is not a directory", domain.ErrInvalid)
	}
	if fi, err := os.Stat(abs); err == nil && fi.IsDir() {
		return "", fmt.Errorf("%w: sqlite path is a directory", domain.ErrInvalid)
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
	q := u.Query()
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Set("_txlock", "immediate")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// Engine reports "sqlite" or "postgres".
func (s *Store) Engine() string { return s.engine }

func (s *Store) Ping(ctx context.Context) error {
	var one int
	return s.queryRow(ctx, "SELECT 1").Scan(&one)
}

func (s *Store) Close() error {
	if s.tx != nil {
		return nil
	}
	return s.db.Close()
}

// InTx runs fn inside a real transaction. A tx-scoped store reuses its
// existing transaction rather than starting a nested one. Panics roll back.
func (s *Store) InTx(ctx context.Context, fn func(domain.Store) error) error {
	if fn == nil {
		return fmt.Errorf("%w: nil transaction callback", domain.ErrInvalid)
	}
	if s.tx != nil {
		return fn(s)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			_ = tx.Rollback()
		}
	}()
	state := s.search
	if state == nil {
		state = &searchIndexState{}
	}
	ts := &Store{
		db:      s.db,
		dialect: s.dialect,
		engine:  s.engine,
		tx:      tx,
		search:  state,
	}
	if err := fn(ts); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	done = true
	if ts.searchReadyLocal {
		if ts.dialect == dialectPostgres {
			state.pgReady.Store(true)
		} else {
			state.sqliteReady.Store(true)
		}
	}
	return nil
}

func (s *Store) withTx(ctx context.Context, fn func(*Store) error) error {
	if s.tx != nil {
		return fn(s)
	}
	return s.InTx(ctx, func(st domain.Store) error {
		return fn(st.(*Store))
	})
}

// Migrate ensures the schema is at the latest known version. It is idempotent.
func (s *Store) Migrate(ctx context.Context) error {
	if s.dialect == dialectPostgres && s.tx == nil {
		// PostgreSQL can build the optional pg_trgm index with
		// CREATE INDEX CONCURRENTLY, which must run outside a transaction
		// block. The schema migration commits first, then the index build
		// runs under its own cross-instance advisory lock without holding
		// the schema migration transaction open.
		if err := s.withTx(ctx, func(ts *Store) error { return ts.migrateSchema(ctx) }); err != nil {
			return err
		}
		s.ensurePostgresSearchIndex(ctx)
		return ctx.Err()
	}
	return s.withTx(ctx, func(ts *Store) error {
		if err := ts.migrateSchema(ctx); err != nil {
			return err
		}
		if ts.dialect == dialectPostgres {
			// A caller-provided transaction cannot run CREATE INDEX
			// CONCURRENTLY; ensurePostgresSearchIndex falls back to the
			// savepoint-guarded transactional form.
			ts.ensurePostgresSearchIndex(ctx)
		}
		return nil
	})
}

func (s *Store) migrateSchema(ctx context.Context) error {
	if s.dialect == dialectPostgres {
		// Serialize migrations across processes. The transaction-scoped
		// advisory lock is released on commit or rollback, so concurrent
		// instances re-read schema_migrations after the winner finishes.
		if _, err := s.exec(ctx, `SELECT pg_advisory_xact_lock(?)`, pgMigrationAdvisoryLock); err != nil {
			return err
		}
	}
	if _, err := s.exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version BIGINT PRIMARY KEY,
		applied_at BIGINT NOT NULL
	)`); err != nil {
		return err
	}
	applied := make(map[int64]bool)
	rows, err := s.query(ctx, `SELECT version FROM schema_migrations`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	_ = rows.Close()

	var existingMax sql.NullInt64
	if err := s.queryRow(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&existingMax); err != nil {
		return err
	}
	if existingMax.Valid && existingMax.Int64 > SchemaVersion {
		return fmt.Errorf("%w: database schema is newer than this binary", domain.ErrUnsupported)
	}
	var latest int64
	for _, m := range migrations {
		if m.Version > latest {
			latest = m.Version
		}
		if m.Version > SchemaVersion {
			return fmt.Errorf("%w: unknown migration version", domain.ErrUnsupported)
		}
		if applied[m.Version] {
			continue
		}
		for _, stmt := range m.Statements {
			if _, err := s.exec(ctx, stmt); err != nil {
				return fmt.Errorf("migration %d: %w", m.Version, err)
			}
		}
		now := ms(time.Now())
		if _, err := s.exec(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, m.Version, now); err != nil {
			if unique, ok := uniqueViolation(err); ok {
				return &UniqueError{Operation: "record migration", Constraint: unique}
			}
			return err
		}
		applied[m.Version] = true
	}
	if s.dialect == dialectSQLite {
		var messageCount int64
		if err := s.queryRow(ctx, `SELECT COUNT(*) FROM messages`).Scan(&messageCount); err != nil {
			return err
		}
		if messageCount > 0 {
			// Search is an optional acceleration path: never fail a
			// migration when FTS5/trigram is unavailable.
			s.ensureMessageSearchIndex(ctx)
		}
	}
	var maxApplied sql.NullInt64
	if err := s.queryRow(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxApplied); err != nil {
		return err
	}
	if maxApplied.Valid && maxApplied.Int64 > SchemaVersion {
		return fmt.Errorf("%w: database schema is newer than this binary", domain.ErrUnsupported)
	}
	version := latest
	if maxApplied.Valid {
		version = maxApplied.Int64
	}
	if version < SchemaVersion {
		version = SchemaVersion
	}
	_, err = s.exec(ctx, `INSERT INTO meta ("key", value) VALUES ('schema_version', ?)
		ON CONFLICT("key") DO UPDATE SET value = excluded.value`, strconv.FormatInt(version, 10))
	return err
}

// Migrate runs migrations for any store implementation.
func Migrate(ctx context.Context, st domain.Store) error {
	if st == nil {
		return fmt.Errorf("%w: nil store", domain.ErrInvalid)
	}
	return st.Migrate(ctx)
}

// EnsureInstallation stores installation_id when absent and rejects a mismatch.
func (s *Store) EnsureInstallation(ctx context.Context, installationID string) error {
	if strings.TrimSpace(installationID) == "" {
		return fmt.Errorf("%w: empty installation id", domain.ErrInvalid)
	}
	if _, err := s.exec(ctx, `INSERT INTO meta ("key", value) VALUES ('installation_id', ?)
		ON CONFLICT("key") DO NOTHING`, installationID); err != nil {
		return err
	}
	var existing string
	if err := s.queryRow(ctx, `SELECT value FROM meta WHERE "key" = 'installation_id'`).Scan(&existing); err != nil {
		return mapNotFound(err)
	}
	if existing != installationID {
		return fmt.Errorf("%w: installation id mismatch", domain.ErrConflict)
	}
	return nil
}

type ensureInstaller interface {
	EnsureInstallation(context.Context, string) error
}

// EnsureInstallation is the store-level helper for callers holding a
// domain.Store. It uses the concrete store's atomic implementation when
// available.
func EnsureInstallation(ctx context.Context, st domain.Store, installationID string) error {
	if st == nil {
		return fmt.Errorf("%w: nil store", domain.ErrInvalid)
	}
	if strings.TrimSpace(installationID) == "" {
		return fmt.Errorf("%w: empty installation id", domain.ErrInvalid)
	}
	if ei, ok := st.(ensureInstaller); ok {
		return ei.EnsureInstallation(ctx, installationID)
	}
	if _, err := st.Meta().Get(ctx, "installation_id"); errors.Is(err, domain.ErrNotFound) {
		return st.Meta().Set(ctx, "installation_id", installationID)
	} else if err != nil {
		return err
	} else {
		got, err := st.Meta().Get(ctx, "installation_id")
		if err != nil {
			return err
		}
		if got != installationID {
			return fmt.Errorf("%w: installation id mismatch", domain.ErrConflict)
		}
		return nil
	}
}

func (s *Store) rebind(query string) string {
	if s.dialect != dialectPostgres {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 8)
	n := 0
	inString := false
	for i := 0; i < len(query); i++ {
		c := query[i]
		if c == '\'' {
			b.WriteByte(c)
			if inString && i+1 < len(query) && query[i+1] == '\'' {
				b.WriteByte(query[i+1])
				i++
				continue
			}
			inString = !inString
			continue
		}
		if c == '?' && !inString {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func (s *Store) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	q := s.rebind(query)
	if s.tx != nil {
		return s.tx.ExecContext(ctx, q, args...)
	}
	return s.db.ExecContext(ctx, q, args...)
}

func (s *Store) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q := s.rebind(query)
	if s.tx != nil {
		return s.tx.QueryContext(ctx, q, args...)
	}
	return s.db.QueryContext(ctx, q, args...)
}

func (s *Store) queryRow(ctx context.Context, query string, args ...any) *sql.Row {
	q := s.rebind(query)
	if s.tx != nil {
		return s.tx.QueryRowContext(ctx, q, args...)
	}
	return s.db.QueryRowContext(ctx, q, args...)
}

func mapNotFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ErrNotFound
	}
	return err
}

func mapWriteError(operation string, err error) error {
	if err == nil {
		return nil
	}
	if constraint, ok := uniqueViolation(err); ok {
		return &UniqueError{Operation: operation, Constraint: constraint}
	}
	return err
}

func uniqueViolation(err error) (string, bool) {
	var se *sqlite.Error
	if errors.As(err, &se) {
		code := se.Code()
		switch code {
		case 1555, 2067:
			return "", true
		}
		if code&0xff == 19 {
			msg := strings.ToLower(se.Error())
			if strings.Contains(msg, "unique") || strings.Contains(msg, "primary key") {
				return "", true
			}
		}
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return pe.ConstraintName, true
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "constraint failed: unique") {
		return "", true
	}
	return "", false
}

func requireAffected(res sql.Result, operation string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().UnixMilli()
}

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func intBool(v int64) bool { return v != 0 }

func jsonSlice[T any](in []T) (string, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return "", fmt.Errorf("%w: encode json", domain.ErrInvalid)
	}
	if string(b) == "null" {
		return "null", nil
	}
	return string(b), nil
}

func parseSlice[T any](raw string) ([]T, error) {
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var out []T
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("%w: stored json is corrupt", domain.ErrInvalid)
	}
	return out, nil
}

func jsonMap(in map[string]string) (string, error) {
	b, err := json.Marshal(in)
	if err != nil {
		return "", fmt.Errorf("%w: encode json", domain.ErrInvalid)
	}
	return string(b), nil
}

func parseStringMap(raw string) (map[string]string, error) {
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("%w: stored json is corrupt", domain.ErrInvalid)
	}
	return out, nil
}

func rawJSONString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	return string(raw)
}

func parseRawJSON(raw string) json.RawMessage {
	if raw == "" {
		return nil
	}
	out := make(json.RawMessage, len(raw))
	copy(out, raw)
	return out
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func stringArgs(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func clampLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > 500 {
		return 500
	}
	return limit
}

// positiveLimit keeps caller-requested limits (including values above 500
// used by maintenance scans) and supplies a default when omitted.
func positiveLimit(limit, fallback int) int {
	if limit <= 0 {
		return fallback
	}
	return limit
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, "!", "!!")
	s = strings.ReplaceAll(s, "%", "!%")
	s = strings.ReplaceAll(s, "_", "!_")
	return s
}

func likeContains(s string) string {
	return "%" + escapeLike(strings.ToLower(s)) + "%"
}

func dedupeStrings(v []string) []string {
	if len(v) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(v))
	out := make([]string, 0, len(v))
	for _, s := range v {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
