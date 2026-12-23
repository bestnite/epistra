package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/files"
	"mail/internal/outbound"
	"mail/internal/store"
)

const (
	msgDatabaseMissing       = "database_missing"
	msgDatabaseUnavailable   = "database_unavailable"
	msgDatabaseNotWritable   = "database_not_writable"
	msgDatabaseNotWritable2  = "database_unwritable"
	msgInstallationMismatch  = "installation_mismatch"
	msgSchemaIncompatible    = "schema_incompatible"
	msgAlreadyInitialized    = "already_initialized"
	msgDatabaseNotEmpty      = "database_not_empty"
	msgConnectionFailed      = "connection_failed"
	msgInsufficientPrivs     = "insufficient_privileges"
	msgPrivateNeedsApproval  = "private_endpoint_requires_approval"
	msgPasswordRequired      = "password_required"
	msgPasswordUnavailable   = "database_password_unavailable"
	msgMasterKeyUnavailable2 = "master_key_unavailable"
	msgProfileSaveFailed     = "profile_save_failed"
)

// DatabaseRequest asks to test or apply a database connection. The engine is
// fixed after setup; Postgres.PasswordCipher is ignored and the plaintext
// password is supplied separately (or resolved from the stored profile only
// for the exact same target identity).
type DatabaseRequest struct {
	Engine         string                   `json:"engine"`
	SQLitePath     string                   `json:"sqlitePath,omitempty"`
	Postgres       bootstrap.PostgresConfig `json:"postgres,omitempty"`
	Password       string                   `json:"password,omitempty"`
	ApprovePrivate bool                     `json:"approvePrivate,omitempty"`
}

// DatabaseTestResult reports connectivity, identity, schema and permission
// checks without modifying data.
type DatabaseTestResult struct {
	OK     bool    `json:"ok"`
	Checks []Check `json:"checks"`
}

// RecoveryInfo is the non-secret recovery status view.
type RecoveryInfo struct {
	Engine           string `json:"engine,omitempty"`
	Healthy          bool   `json:"healthy"`
	Message          string `json:"message,omitempty"`
	InstallationID   string `json:"installationId,omitempty"`
	SQLitePath       string `json:"sqlitePath,omitempty"`
	PostgresHost     string `json:"postgresHost,omitempty"`
	PostgresPort     int    `json:"postgresPort,omitempty"`
	PostgresDatabase string `json:"postgresDatabase,omitempty"`
	PostgresUser     string `json:"postgresUser,omitempty"`
	SSLMode          string `json:"sslMode,omitempty"`
	CACertConfigured bool   `json:"caCertConfigured,omitempty"`
}

type databaseTarget struct {
	engine      string
	sqlitePath  string
	pg          bootstrap.PostgresConfig
	password    string
	passwordErr string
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
	info.Engine = p.Database.Engine
	info.SQLitePath = p.Database.SQLitePath
	pg := p.Database.Postgres
	info.PostgresHost = pg.Host
	info.PostgresPort = pg.Port
	info.PostgresDatabase = pg.Database
	info.PostgresUser = pg.User
	info.SSLMode = pg.SSLMode
	info.CACertConfigured = strings.TrimSpace(pg.CACertPEM) != ""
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

func (r *Runtime) prepareDatabaseTarget(profile *bootstrap.Profile, req DatabaseRequest) (*databaseTarget, error) {
	currentEngine := profile.Database.Engine
	if req.Engine == "" || req.Engine != currentEngine {
		return nil, domain.NewFieldError("engine", "engine is fixed for this installation")
	}
	switch req.Engine {
	case store.EngineSQLite:
		if err := validateAbsoluteCleanPath(req.SQLitePath); err != nil {
			return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "sqlitePath", Message: err.Error()}}}
		}
		return &databaseTarget{engine: store.EngineSQLite, sqlitePath: req.SQLitePath}, nil
	case store.EnginePostgres:
		pgIn := req.Postgres
		pgIn.PasswordCipher = ""
		if strings.TrimSpace(pgIn.CACertPEM) == "" && profile.Database.Engine == store.EnginePostgres {
			stored := profile.Database.Postgres
			candidate := pgIn
			candidate.CACertPEM = stored.CACertPEM
			if samePostgresTarget(stored, candidate) {
				pgIn.CACertPEM = stored.CACertPEM
			}
		}
		pg, verr := normalizePostgresRequest(pgIn)
		if verr != nil {
			return nil, verr
		}
		t := &databaseTarget{engine: store.EnginePostgres, pg: pg}
		password, cat := r.resolveDatabasePassword(profile, pg, req.Password)
		if cat != "" {
			t.passwordErr = cat
		} else {
			t.password = password
		}
		return t, nil
	default:
		return nil, domain.NewFieldError("engine", "engine must be sqlite or postgres")
	}
}

func (r *Runtime) resolveDatabasePassword(profile *bootstrap.Profile, pg bootstrap.PostgresConfig, supplied string) (string, string) {
	if supplied != "" {
		return supplied, ""
	}
	if profile.Database.Engine != store.EnginePostgres {
		return "", msgPasswordRequired
	}
	stored := profile.Database.Postgres
	// Never send a stored database password to a different host or trust
	// context; a fresh password must be supplied for a changed target.
	if !samePostgresTarget(stored, pg) {
		return "", msgPasswordRequired
	}
	if strings.TrimSpace(stored.PasswordCipher) == "" {
		return "", msgPasswordRequired
	}
	cipher, err := r.cipherFromBootstrap()
	if err != nil {
		return "", msgMasterKeyUnavailable2
	}
	plain, err := cipher.Open(stored.PasswordCipher, "profile:db-password")
	if err != nil {
		return "", msgPasswordUnavailable
	}
	return string(plain), ""
}

func (r *Runtime) openProfileStore(ctx context.Context, profile *bootstrap.Profile, cipher *crypto.Cipher) (domain.Store, string, error) {
	switch profile.Database.Engine {
	case store.EngineSQLite:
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
	case store.EnginePostgres:
		if cipher == nil {
			return nil, initErrMasterKeyUnavailable, errors.New("master key unavailable")
		}
		pg := profile.Database.Postgres
		if strings.TrimSpace(pg.PasswordCipher) == "" {
			return nil, initErrDatabaseUnavailable, errors.New("stored database password unavailable")
		}
		plain, err := cipher.Open(pg.PasswordCipher, "profile:db-password")
		if err != nil {
			return nil, initErrDatabaseUnavailable, errors.New("stored database password unavailable")
		}
		if err := validateCACertPEM(strings.TrimSpace(pg.CACertPEM)); err != nil {
			return nil, initErrDatabaseUnavailable, err
		}
		st, err := openPostgresStore(ctx, pg, string(plain), pg.PoolSize)
		if err != nil {
			return nil, initErrDatabaseUnavailable, err
		}
		if category, err := verifyStoreIdentityAndMigrate(ctx, st, profile.InstallationID); err != nil {
			_ = st.Close()
			return nil, category, err
		}
		return st, "", nil
	default:
		return nil, initErrDatabaseUnavailable, errors.New("unknown database engine")
	}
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

// DatabaseTest tests connectivity, TLS trust, privileges, installation
// identity and schema compatibility without modifying data.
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
	target, err := r.prepareDatabaseTarget(profile, req)
	if err != nil {
		return nil, err
	}
	checks, ok, err := r.probeDatabaseTarget(ctx, profile, target, req.ApprovePrivate)
	if err != nil {
		return nil, err
	}
	return &DatabaseTestResult{OK: ok, Checks: checks}, nil
}

// DatabaseApply validates and switches the active database connection without
// changing engines. Workers are paused for the swap and restored afterward. On
// any failure the previous Core, store and profile are preserved.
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
	target, err := r.prepareDatabaseTarget(profile, req)
	if err != nil {
		return err
	}
	checks, ok, err := r.probeDatabaseTarget(ctx, profile, target, req.ApprovePrivate)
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

	var (
		st    domain.Store
		newDB bootstrap.DBConfig
	)
	switch target.engine {
	case store.EngineSQLite:
		fi, err := os.Stat(target.sqlitePath)
		if err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("%w: %s", domain.ErrConflict, msgDatabaseMissing)
		}
		st, err = store.OpenSQLite(ctx, target.sqlitePath, 2)
		if err != nil {
			return fmt.Errorf("%w: %s", domain.ErrUnavailable, msgDatabaseUnavailable)
		}
		newDB = bootstrap.DBConfig{Engine: store.EngineSQLite, SQLitePath: target.sqlitePath}
	case store.EnginePostgres:
		pg := target.pg
		sealed, err := cipher.Seal([]byte(target.password), "profile:db-password")
		if err != nil {
			return fmt.Errorf("%w: %s", domain.ErrUnavailable, "secret_encryption_failed")
		}
		pg.PasswordCipher = sealed
		st, err = openPostgresStore(ctx, target.pg, target.password, target.pg.PoolSize)
		if err != nil {
			return fmt.Errorf("%w: %s", domain.ErrUnavailable, msgDatabaseUnavailable)
		}
		newDB = bootstrap.DBConfig{Engine: store.EnginePostgres, Postgres: pg}
	default:
		return domain.NewFieldError("engine", "engine must be sqlite or postgres")
	}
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
	case msgPrivateNeedsApproval:
		return &domain.ValidationError{Fields: []domain.FieldError{{Field: "approvePrivate", Message: msgPrivateNeedsApproval}}}
	case msgPasswordRequired:
		return &domain.ValidationError{Fields: []domain.FieldError{{Field: "password", Message: msgPasswordRequired}}}
	case msgInsufficientPrivs:
		return fmt.Errorf("%w: %s", domain.ErrForbidden, msg)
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

func (r *Runtime) probeDatabaseTarget(ctx context.Context, profile *bootstrap.Profile, target *databaseTarget, approvePrivate bool) ([]Check, bool, error) {
	switch target.engine {
	case store.EngineSQLite:
		return probeSQLiteTarget(ctx, profile, target)
	case store.EnginePostgres:
		return probePostgresTarget(ctx, profile, target, approvePrivate)
	default:
		return failCheck("database", msgDatabaseUnavailable), false, nil
	}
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

func resolveEndpointPrivacy(ctx context.Context, host string) (bool, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return !outbound.IsPublicIP(ip), nil
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return false, err
	}
	for _, a := range addrs {
		if !outbound.IsPublicIP(a) {
			return true, nil
		}
	}
	return false, nil
}

func probePostgresTarget(ctx context.Context, profile *bootstrap.Profile, target *databaseTarget, approvePrivate bool) ([]Check, bool, error) {
	checks := make([]Check, 0, 5)
	private, err := resolveEndpointPrivacy(ctx, target.pg.Host)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return failCheck("database_connection", msgConnectionFailed), false, nil
	}
	if private && !approvePrivate {
		return failCheck("endpoint_approval", msgPrivateNeedsApproval), false, nil
	}
	checks = append(checks, Check{Name: "endpoint_approval", OK: true})
	if target.passwordErr != "" {
		return append(checks, Check{Name: "database_password", OK: false, Message: target.passwordErr}), false, nil
	}
	db, cleanup, err := openPGProbe(ctx, target.pg, target.password)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return append(checks, Check{Name: "database_connection", OK: false, Message: msgConnectionFailed}), false, nil
	}
	defer cleanup()
	checks = append(checks, Check{Name: "database_connection", OK: true})

	qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := checkPGPrivileges(qctx, db); err != nil {
		if errors.Is(err, errInsufficientPrivileges) {
			return append(checks, Check{Name: "database_privileges", OK: false, Message: msgInsufficientPrivs}), false, nil
		}
		return append(checks, Check{Name: "database_privileges", OK: false, Message: msgConnectionFailed}), false, nil
	}
	checks = append(checks, Check{Name: "database_privileges", OK: true})

	insp, err := inspectPostgresDB(qctx, db)
	if err != nil {
		return append(checks, Check{Name: "database_identity", OK: false, Message: msgDatabaseUnavailable}), false, nil
	}
	if !insp.HasAppTable || insp.InstallationID == "" || insp.InstallationID != profile.InstallationID {
		return append(checks, Check{Name: "database_identity", OK: false, Message: msgInstallationMismatch}), false, nil
	}
	checks = append(checks, Check{Name: "database_identity", OK: true})
	if insp.SchemaVersion > store.SchemaVersion {
		return append(checks, Check{Name: "database_schema", OK: false, Message: msgSchemaIncompatible}), false, nil
	}
	checks = append(checks, Check{Name: "database_schema", OK: true})
	return checks, true, nil
}

var errInsufficientPrivileges = errors.New("insufficient privileges")

func openPGProbe(ctx context.Context, pg bootstrap.PostgresConfig, password string) (*sql.DB, func(), error) {
	caPath, cleanupCA, err := writeTempCA(pg.CACertPEM)
	if err != nil {
		return nil, nil, err
	}
	dsn := buildPostgresDSN(pg, password, caPath)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		cleanupCA()
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	timeout := time.Duration(pg.ConnectTimeoutSeconds)*time.Second + 10*time.Second
	if timeout < 10*time.Second {
		timeout = 10 * time.Second
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	err = db.PingContext(pctx)
	cancel()
	if err != nil {
		_ = db.Close()
		cleanupCA()
		return nil, nil, err
	}
	cleanup := func() {
		_ = db.Close()
		cleanupCA()
	}
	return db, cleanup, nil
}

func checkPGPrivileges(ctx context.Context, db *sql.DB) error {
	var publicExists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.schemata WHERE schema_name = 'public')`).Scan(&publicExists); err != nil {
		return err
	}
	if !publicExists {
		return errInsufficientPrivileges
	}
	var connectOK, createOK sql.NullBool
	if err := db.QueryRowContext(ctx, `SELECT
		has_database_privilege(current_user, current_database(), 'CONNECT'),
		has_schema_privilege(current_user, 'public', 'CREATE')`).Scan(&connectOK, &createOK); err != nil {
		return err
	}
	if !connectOK.Valid || !connectOK.Bool || !createOK.Valid || !createOK.Bool {
		return errInsufficientPrivileges
	}
	return nil
}

var knownAppTables = map[string]bool{
	"meta": true, "mailboxes": true, "mailbox_credentials": true, "folders": true,
	"messages": true, "message_folders": true, "message_refs": true, "message_headers": true, "sync_states": true, "arrivals": true,
	"settings": true, "drafts": true, "uploads": true, "send_attempts": true,
	"destinations": true, "rules": true, "notification_jobs": true, "notify_links": true,
	"sessions": true, "oauth_states": true, "unsubscribe_attempts": true,
	"receipts": true, "content_jobs": true, "mcp_tokens": true, "schema_migrations": true,
	"ai_summaries": true, "ai_config": true,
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
	"content_jobs", "mcp_tokens", "ai_summaries", "ai_config",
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

func inspectPostgresDB(ctx context.Context, db *sql.DB) (dbInspection, error) {
	var out dbInspection
	rows, err := db.QueryContext(ctx, `SELECT n.nspname, c.relname
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p', 'v', 'm', 'f')
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
		ORDER BY n.nspname, c.relname`)
	if err != nil {
		return out, err
	}
	publicTables := make(map[string]bool)
	allTables := make(map[string]bool)
	for rows.Next() {
		var schema, name string
		if err := rows.Scan(&schema, &name); err != nil {
			rows.Close()
			return out, err
		}
		lower := strings.ToLower(name)
		allTables[lower] = true
		if schema == "public" {
			publicTables[lower] = true
		}
		if knownAppTables[lower] {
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
	for name := range allTables {
		out.Tables = append(out.Tables, name)
	}

	if publicTables["meta"] {
		var id string
		err := db.QueryRowContext(ctx, `SELECT value FROM public.meta WHERE "key" = 'installation_id'`).Scan(&id)
		if err == nil {
			out.InstallationID = id
		} else if !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		var sv string
		err = db.QueryRowContext(ctx, `SELECT value FROM public.meta WHERE "key" = 'schema_version'`).Scan(&sv)
		if err == nil {
			if v, perr := strconv.ParseInt(strings.TrimSpace(sv), 10, 64); perr == nil {
				out.SchemaVersion = v
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
		var extra int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM public.meta WHERE "key" NOT IN ('installation_id', 'schema_version')`).Scan(&extra); err == nil {
			out.DataRows += extra
		}
	}
	if publicTables["schema_migrations"] {
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM public.schema_migrations`).Scan(&out.SchemaVersion); err != nil {
			return out, err
		}
	}
	for _, t := range knownDataTables {
		if !publicTables[t] {
			continue
		}
		var n int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM public."`+t+`"`).Scan(&n); err != nil {
			return out, err
		}
		out.DataRows += n
	}
	return out, nil
}
