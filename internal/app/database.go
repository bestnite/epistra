package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"mail/internal/bootstrap"
	"mail/internal/domain"
	"mail/internal/files"
	"mail/internal/store"
)

const (
	msgDatabaseMissing      = "database_missing"
	msgDatabaseUnavailable  = "database_unavailable"
	msgDatabaseNotWritable  = "database_not_writable"
	msgDatabaseNotWritable2 = "database_unwritable"
	msgInstallationMismatch = "installation_mismatch"
	msgSchemaIncompatible   = "schema_incompatible"
	msgAlreadyInitialized   = "already_initialized"
	msgDatabaseNotEmpty     = "database_not_empty"
	msgProfileSaveFailed    = "profile_save_failed"
)

// DatabaseRequest asks to test or apply a SQLite database path.
type DatabaseRequest struct {
	SQLitePath string `json:"sqlitePath,omitempty"`
}

// DatabaseTestResult reports file access, identity and schema checks without
// modifying data.
type DatabaseTestResult struct {
	OK     bool    `json:"ok"`
	Checks []Check `json:"checks"`
}

// RecoveryInfo is the non-secret recovery status view.
type RecoveryInfo struct {
	Healthy        bool   `json:"healthy"`
	Message        string `json:"message,omitempty"`
	InstallationID string `json:"installationId,omitempty"`
	SQLitePath     string `json:"sqlitePath,omitempty"`
}

type databaseTarget struct {
	sqlitePath string
}

// RecoveryInfo returns the sanitized recovery view derived from the bootstrap
// profile and current Core readiness. It never exposes passwords or ciphertext.
func (r *Runtime) RecoveryInfo() RecoveryInfo {
	r.mu.RLock()
	healthy := r.core != nil && !r.closed
	msg := r.initErr
	r.mu.RUnlock()

	info := RecoveryInfo{Healthy: healthy, Message: msg}
	p, err := r.bs.Load()
	if err != nil || p == nil {
		if info.Message == "" {
			if errors.Is(err, bootstrap.ErrNotInitialized) {
				info.Message = "not_initialized"
			} else {
				info.Message = "profile_unavailable"
			}
		}
		info.Healthy = false
		return info
	}
	info.InstallationID = p.InstallationID
	info.SQLitePath = p.Database.SQLitePath
	if info.Healthy {
		info.Message = ""
	} else if info.Message == "" {
		info.Message = "unavailable"
	}
	return info
}

func (r *Runtime) loadInitializedProfile() (*bootstrap.Profile, error) {
	exists, err := r.bs.Exists()
	if err != nil {
		return nil, fmt.Errorf("app: inspect bootstrap profile: %w", err)
	}
	if !exists {
		return nil, fmt.Errorf("%w: installation is not initialized", domain.ErrConflict)
	}
	p, err := r.bs.Load()
	if err != nil {
		return nil, fmt.Errorf("app: load bootstrap profile: %w", err)
	}
	if p == nil || !p.SetupComplete {
		return nil, fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
	}
	return p, nil
}

func (r *Runtime) prepareDatabaseTarget(req DatabaseRequest) (*databaseTarget, error) {
	if err := validateAbsoluteCleanPath(req.SQLitePath); err != nil {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "sqlitePath", Message: err.Error()}}}
	}
	return &databaseTarget{sqlitePath: req.SQLitePath}, nil
}

func (r *Runtime) openProfileStore(ctx context.Context, profile *bootstrap.Profile) (domain.Store, string, error) {
	path := profile.Database.SQLitePath
	if err := validateAbsoluteCleanPath(path); err != nil {
		return nil, initErrDatabaseUnavailable, err
	}
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, initErrDatabaseUnavailable, errors.New("sqlite database unavailable")
	}
	st, err := store.OpenSQLite(ctx, path, 2)
	if err != nil {
		return nil, initErrDatabaseUnavailable, err
	}
	if category, err := verifyStoreIdentityAndMigrate(ctx, st, profile.InstallationID); err != nil {
		_ = st.Close()
		return nil, category, err
	}
	return st, "", nil
}

func verifyStoreIdentityAndMigrate(ctx context.Context, st domain.Store, installationID string) (string, error) {
	id, err := st.Meta().Get(ctx, "installation_id")
	if err != nil || id == "" || id != installationID {
		return initErrInstallationMismatch, errors.New("installation id mismatch")
	}
	if err := st.Migrate(ctx); err != nil {
		if errors.Is(err, domain.ErrUnsupported) {
			return initErrSchemaIncompatible, err
		}
		return initErrDatabaseUnavailable, err
	}
	return "", nil
}

// DatabaseTest tests file access, installation identity and schema
// compatibility without modifying data.
func (r *Runtime) DatabaseTest(ctx context.Context, req DatabaseRequest) (*DatabaseTestResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	profile, err := r.loadInitializedProfile()
	if err != nil {
		return nil, err
	}
	target, err := r.prepareDatabaseTarget(req)
	if err != nil {
		return nil, err
	}
	checks, ok, err := probeSQLiteTarget(ctx, profile, target)
	if err != nil {
		return nil, err
	}
	return &DatabaseTestResult{OK: ok, Checks: checks}, nil
}

// DatabaseApply validates and switches the active SQLite database file while
// preserving workers on failure. On any failure the previous Core, store and
// profile are preserved.
func (r *Runtime) DatabaseApply(ctx context.Context, req DatabaseRequest) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Hold the exclusive request gate and opMu so no API mutation or
	// background worker can touch storage while the target is verified,
	// recovered and swapped in.
	releaseGate := r.EnterExclusive()
	defer releaseGate()
	r.opMu.Lock()
	defer r.opMu.Unlock()
	r.mu.RLock()
	oldCore := r.core
	closed := r.closed
	r.mu.RUnlock()
	if closed {
		return fmt.Errorf("%w: runtime is closed", domain.ErrUnavailable)
	}

	profile, err := r.loadInitializedProfile()
	if err != nil {
		return err
	}
	target, err := r.prepareDatabaseTarget(req)
	if err != nil {
		return err
	}
	checks, ok, err := probeSQLiteTarget(ctx, profile, target)
	if err != nil {
		return err
	}
	if !ok {
		return applyCheckError(checks)
	}
	cipher, err := r.cipherFromBootstrap()
	if err != nil {
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrMasterKeyUnavailable)
	}
	fs, err := files.New(filepath.Join(profile.DataDir, "files"))
	if err != nil {
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrStorageUnavailable)
	}

	prevPaused := r.Paused()
	r.SetPaused(true)
	defer r.SetPaused(prevPaused)
	r.stopCoreWorkers(oldCore)
	swapped := false
	defer func() {
		if !swapped {
			r.startCoreWorkers(oldCore)
		}
	}()

	var st domain.Store
	fi, err := os.Stat(target.sqlitePath)
	if err != nil || !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", domain.ErrConflict, msgDatabaseMissing)
	}
	st, err = store.OpenSQLite(ctx, target.sqlitePath, 2)
	if err != nil {
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, msgDatabaseUnavailable)
	}
	newDB := bootstrap.DBConfig{SQLitePath: target.sqlitePath}
	cleanupNew := func() {
		if st != nil {
			_ = st.Close()
		}
	}

	if category, err := verifyStoreIdentityAndMigrate(ctx, st, profile.InstallationID); err != nil {
		cleanupNew()
		switch category {
		case initErrSchemaIncompatible:
			return fmt.Errorf("%w: %s", domain.ErrConflict, msgSchemaIncompatible)
		case initErrInstallationMismatch:
			return fmt.Errorf("%w: %s", domain.ErrConflict, msgInstallationMismatch)
		default:
			return fmt.Errorf("%w: %s", domain.ErrUnavailable, msgDatabaseUnavailable)
		}
	}
	newCore, err := r.assembleCore(profile, st, cipher, fs)
	if err != nil {
		cleanupNew()
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrStorageUnavailable)
	}
	oldDB := profile.Database
	// Commit the connection profile before running startup recovery so a
	// failed save cannot leave the target database mutated without the new
	// configuration. Recovery mutations happen only after the new profile is
	// durable; on recovery failure the profile is reverted.
	if _, err := r.bs.Update(func(p *bootstrap.Profile) error {
		p.Database = newDB
		return nil
	}); err != nil {
		cleanupNew()
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, msgProfileSaveFailed)
	}
	if err := r.runStartupRecovery(ctx, newCore); err != nil {
		if _, rerr := r.bs.Update(func(p *bootstrap.Profile) error {
			p.Database = oldDB
			return nil
		}); rerr != nil {
			cleanupNew()
			return fmt.Errorf("%w: %s", domain.ErrUnavailable, msgProfileSaveFailed)
		}
		cleanupNew()
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, msgDatabaseUnavailable)
	}
	r.installCore(newCore, true)
	swapped = true
	return nil
}

func applyCheckError(checks []Check) error {
	msg := msgDatabaseUnavailable
	for _, c := range checks {
		if !c.OK {
			msg = c.Message
			if msg == "" {
				msg = msgDatabaseUnavailable
			}
			break
		}
	}
	switch msg {
	case msgDatabaseMissing, msgInstallationMismatch, msgSchemaIncompatible,
		msgAlreadyInitialized, msgDatabaseNotEmpty, msgDatabaseNotWritable, msgDatabaseNotWritable2:
		return fmt.Errorf("%w: %s", domain.ErrConflict, msg)
	default:
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, msg)
	}
}

func failCheck(name, message string) []Check {
	return []Check{{Name: name, OK: false, Message: message}}
}

func probeSQLiteTarget(ctx context.Context, profile *bootstrap.Profile, target *databaseTarget) ([]Check, bool, error) {
	checks := make([]Check, 0, 3)
	fi, err := os.Stat(target.sqlitePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return failCheck("database_file", msgDatabaseMissing), false, nil
		}
		return failCheck("database_file", msgDatabaseUnavailable), false, nil
	}
	if !fi.Mode().IsRegular() {
		return failCheck("database_file", msgDatabaseMissing), false, nil
	}
	f, err := os.OpenFile(target.sqlitePath, os.O_RDWR, 0)
	if err != nil {
		return failCheck("database_file", msgDatabaseNotWritable), false, nil
	}
	_ = f.Close()
	tmp, err := os.CreateTemp(filepath.Dir(target.sqlitePath), ".mail-db-check-*")
	if err != nil {
		return failCheck("database_file", msgDatabaseNotWritable), false, nil
	}
	tmpName := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(tmpName)
	checks = append(checks, Check{Name: "database_file", OK: true})

	insp, err := inspectSQLiteFile(ctx, target.sqlitePath)
	if err != nil {
		return append(checks, Check{Name: "database_identity", OK: false, Message: msgDatabaseUnavailable}), false, nil
	}
	if insp.NotSQLite || !insp.HasAppTable || insp.InstallationID == "" || insp.InstallationID != profile.InstallationID {
		return append(checks, Check{Name: "database_identity", OK: false, Message: msgInstallationMismatch}), false, nil
	}
	checks = append(checks, Check{Name: "database_identity", OK: true})
	if insp.SchemaVersion > store.SchemaVersion {
		return append(checks, Check{Name: "database_schema", OK: false, Message: msgSchemaIncompatible}), false, nil
	}
	checks = append(checks, Check{Name: "database_schema", OK: true})
	return checks, true, nil
}

var knownAppTables = map[string]bool{
	"meta": true, "mailboxes": true, "mailbox_credentials": true, "folders": true,
	"messages": true, "message_folders": true, "message_refs": true, "message_headers": true, "sync_states": true, "arrivals": true,
	"settings": true, "drafts": true, "uploads": true, "send_attempts": true,
	"destinations": true, "rules": true, "notification_jobs": true, "notify_links": true,
	"sessions": true, "oauth_states": true, "unsubscribe_attempts": true,
	"receipts": true, "content_jobs": true, "mcp_tokens": true, "schema_migrations": true,
	"ai_summaries": true, "ai_config": true, "mutation_jobs": true,
	"telegram_actions": true, "telegram_pollers": true,
	// SQLite FTS5 search index and its shadow tables are owned by the store;
	// they must not make an otherwise valid application database look foreign.
	"message_search_fts": true, "message_search_fts_data": true, "message_search_fts_idx": true,
	"message_search_fts_content": true, "message_search_fts_docsize": true, "message_search_fts_config": true,
}

var knownDataTables = []string{
	"mailboxes", "mailbox_credentials", "folders", "messages", "message_folders", "message_refs", "message_headers",
	"sync_states", "arrivals", "settings", "drafts", "uploads", "send_attempts",
	"destinations", "rules", "notification_jobs", "notify_links", "sessions",
	"oauth_states", "unsubscribe_attempts", "receipts",
	"content_jobs", "mcp_tokens", "ai_summaries", "ai_config", "mutation_jobs",
	"telegram_actions", "telegram_pollers",
}

type dbInspection struct {
	NotSQLite      bool
	Tables         []string
	HasAppTable    bool
	HasNonAppTable bool
	InstallationID string
	SchemaVersion  int64
	DataRows       int64
}

func sqliteRawDSN(path, mode string) string {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := u.Query()
	q.Set("mode", mode)
	q.Set("_pragma", "busy_timeout(5000)")
	u.RawQuery = q.Encode()
	return u.String()
}

func hasSQLiteHeader(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	var hdr [16]byte
	n, err := f.Read(hdr[:])
	if err != nil && n == 0 {
		return false, err
	}
	return n == 16 && string(hdr[:]) == "SQLite format 3\x00", nil
}

func inspectSQLiteFile(ctx context.Context, path string) (dbInspection, error) {
	var out dbInspection
	fi, err := os.Stat(path)
	if err != nil {
		return out, err
	}
	if fi.Size() == 0 {
		return out, nil
	}
	ok, err := hasSQLiteHeader(path)
	if err != nil {
		return out, err
	}
	if !ok {
		out.NotSQLite = true
		return out, nil
	}
	db, err := sql.Open("sqlite", sqliteRawDSN(path, "rw"))
	if err != nil {
		return out, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := db.PingContext(qctx); err != nil {
		return out, err
	}
	rows, err := db.QueryContext(qctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return out, err
		}
		out.Tables = append(out.Tables, name)
		if knownAppTables[name] {
			out.HasAppTable = true
		} else {
			out.HasNonAppTable = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	_ = rows.Close()

	tables := make(map[string]bool, len(out.Tables))
	for _, t := range out.Tables {
		tables[t] = true
	}
	if tables["meta"] {
		var id string
		err := db.QueryRowContext(qctx, `SELECT value FROM meta WHERE "key" = 'installation_id'`).Scan(&id)
		if err == nil {
			out.InstallationID = id
		} else if !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		var sv string
		err = db.QueryRowContext(qctx, `SELECT value FROM meta WHERE "key" = 'schema_version'`).Scan(&sv)
		if err == nil {
			if v, perr := strconv.ParseInt(strings.TrimSpace(sv), 10, 64); perr == nil {
				out.SchemaVersion = v
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		var extra int64
		if err := db.QueryRowContext(qctx, `SELECT COUNT(*) FROM meta WHERE "key" NOT IN ('installation_id', 'schema_version')`).Scan(&extra); err == nil {
			out.DataRows += extra
		}
	}
	if tables["schema_migrations"] {
		if err := db.QueryRowContext(qctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&out.SchemaVersion); err != nil {
			return out, err
		}
	}
	for _, t := range knownDataTables {
		if !tables[t] {
			continue
		}
		var n int64
		if err := db.QueryRowContext(qctx, `SELECT COUNT(*) FROM "`+t+`"`).Scan(&n); err != nil {
			return out, err
		}
		out.DataRows += n
	}
	return out, nil
}
