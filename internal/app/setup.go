package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mail/internal/auth"
	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/files"
	"mail/internal/store"
)

var (
	ErrSetupValidationRequired = fmt.Errorf("%w: setup validation is required", domain.ErrConflict)
	ErrSetupValidationStale    = fmt.Errorf("%w: setup validation is stale", domain.ErrConflict)
	ErrSetupListenerBind       = fmt.Errorf("%w: listener_bind_failed", domain.ErrConflict)
)

// Check is one named validation result.
type Check struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}

// SetupValidateRequest carries the wizard fields validated together.
type SetupValidateRequest struct {
	Listener         bootstrap.ListenerConfig `json:"listener"`
	PublicBaseURL    string                   `json:"publicBaseUrl"`
	DataDir          string                   `json:"dataDir"`
	Database         bootstrap.DBConfig       `json:"database"`
	DatabasePassword string                   `json:"databasePassword"`
	ApprovePrivate   bool                     `json:"approvePrivate"`
}

// SetupValidation is the result of SetupValidate.
type SetupValidation struct {
	OK        bool              `json:"ok"`
	Checks    []Check           `json:"checks"`
	Callbacks map[string]string `json:"callbacks"`
}

type setupValidationRecord struct {
	Fingerprint string
	Approved    bool
	ValidatedAt time.Time
}

func setupCallbacks(publicURL string) map[string]string {
	base := strings.TrimRight(publicURL, "/")
	return map[string]string{
		"gmail": base + "/api/oauth/callback/gmail",
		"graph": base + "/api/oauth/callback/outlook",
	}
}

func setupPendingFingerprint(p *auth.PendingSetup) string {
	if p == nil {
		return ""
	}
	h := sha256.New()
	pg := p.Database.Postgres
	fmt.Fprintf(h, "listener\x00%s\x00%d\x00public\x00%s\x00data\x00%s\x00engine\x00%s\x00sqlite\x00%s\x00pg\x00%s\x00%d\x00%s\x00%s\x00%s\x00%d\x00%d\x00%s\x00",
		p.Listener.Host, p.Listener.Port, p.PublicBaseURL, p.DataDir,
		p.Database.Engine, p.Database.SQLitePath,
		pg.Host, pg.Port, pg.Database, pg.User, pg.SSLMode,
		pg.ConnectTimeoutSeconds, pg.PoolSize, pg.CACertPEM)
	pw := sha256.Sum256([]byte(p.DBPasswordPlain))
	h.Write(pw[:])
	return hex.EncodeToString(h.Sum(nil))
}

func (r *Runtime) rememberSetupValidated(id string, rec *setupValidationRecord) {
	r.setupMu.Lock()
	defer r.setupMu.Unlock()
	if r.setupValidated == nil {
		r.setupValidated = make(map[string]*setupValidationRecord)
	}
	now := time.Now()
	for k, v := range r.setupValidated {
		if now.Sub(v.ValidatedAt) > time.Hour {
			delete(r.setupValidated, k)
		}
	}
	r.setupValidated[id] = rec
}

func (r *Runtime) getSetupValidated(id string) (*setupValidationRecord, bool) {
	r.setupMu.Lock()
	defer r.setupMu.Unlock()
	rec, ok := r.setupValidated[id]
	if !ok || rec == nil {
		return nil, false
	}
	copyRec := *rec
	return &copyRec, true
}

func (r *Runtime) clearSetupValidated(id string) {
	r.setupMu.Lock()
	delete(r.setupValidated, id)
	r.setupMu.Unlock()
}

// SetupValidate applies and validates the setup wizard fields through the
// local setup session, runs active checks (listener bind, data directory,
// database endpoint and state) and records a fingerprint of the validated
// pending state for SetupActivate.
func (r *Runtime) SetupValidate(ctx context.Context, setupSessionID string, req SetupValidateRequest) (*SetupValidation, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	closed := r.closed
	r.mu.RUnlock()
	if closed {
		return nil, fmt.Errorf("%w: runtime is closed", domain.ErrUnavailable)
	}
	if _, err := r.localAut.Pending(ctx, setupSessionID); err != nil {
		return nil, err
	}

	var fields []domain.FieldError
	collect := func(err error) error {
		if err == nil {
			return nil
		}
		var ve *domain.ValidationError
		if errors.As(err, &ve) {
			fields = append(fields, ve.Fields...)
			return nil
		}
		return err
	}
	if err := collect(r.localAut.SetSetupListener(ctx, setupSessionID, req.Listener)); err != nil {
		return nil, err
	}
	if err := collect(r.localAut.SetSetupPublicURL(ctx, setupSessionID, req.PublicBaseURL)); err != nil {
		return nil, err
	}
	if err := collect(r.localAut.SetSetupDataDir(ctx, setupSessionID, req.DataDir)); err != nil {
		return nil, err
	}
	if err := collect(r.localAut.SetSetupDatabase(ctx, setupSessionID, req.Database, req.DatabasePassword)); err != nil {
		return nil, err
	}
	if len(fields) > 0 {
		r.clearSetupValidated(setupSessionID)
		return nil, &domain.ValidationError{Fields: fields}
	}

	pending, err := r.localAut.Pending(ctx, setupSessionID)
	if err != nil {
		return nil, err
	}

	checks := make([]Check, 0, 4)
	checks = append(checks, r.checkSetupListenerBind(pending.Listener))
	checks = append(checks, Check{Name: "public_url", OK: true})
	checks = append(checks, checkDataDirWritable(pending.DataDir))
	dbCheck, err := r.checkSetupDatabase(ctx, pending, req.ApprovePrivate)
	if err != nil {
		return nil, err
	}
	checks = append(checks, dbCheck)

	allOK := true
	for _, c := range checks {
		if !c.OK {
			allOK = false
		}
	}
	callbacks := setupCallbacks(pending.PublicBaseURL)
	validation := &SetupValidation{OK: allOK, Checks: checks, Callbacks: callbacks}
	if allOK {
		r.rememberSetupValidated(setupSessionID, &setupValidationRecord{
			Fingerprint: setupPendingFingerprint(pending),
			Approved:    req.ApprovePrivate,
			ValidatedAt: time.Now().UTC(),
		})
	} else {
		r.clearSetupValidated(setupSessionID)
	}
	return validation, nil
}

// Only the exact listener reused by prepareSavedListener can skip the probe.
// A wildcard socket covers loopback but cannot become loopback-only in place.
func (r *Runtime) checkSetupListenerBind(l bootstrap.ListenerConfig) Check {
	if cur, ok := r.Listener().Current(); ok && sameListenerConfig(cur, l) {
		return Check{Name: "listener_bind", OK: true}
	}
	return checkListenerBind(l)
}

func checkListenerBind(l bootstrap.ListenerConfig) Check {
	check := Check{Name: "listener_bind"}
	addr := net.JoinHostPort(l.Host, fmt.Sprintf("%d", l.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		check.Message = "listener_bind_failed"
		return check
	}
	_ = ln.Close()
	check.OK = true
	return check
}

func checkDataDirWritable(dir string) Check {
	check := Check{Name: "data_dir"}
	if err := validateAbsoluteCleanPath(dir); err != nil {
		check.Message = "invalid_data_dir"
		return check
	}
	if fi, err := os.Stat(dir); err == nil {
		if !fi.IsDir() {
			check.Message = "data_dir_unwritable"
			return check
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		check.Message = "data_dir_unwritable"
		return check
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		check.Message = "data_dir_unwritable"
		return check
	}
	f, err := os.CreateTemp(dir, ".mail-check-*")
	if err != nil {
		check.Message = "data_dir_unwritable"
		return check
	}
	name := f.Name()
	_, werr := f.Write([]byte("ok"))
	cerr := f.Close()
	_ = os.Remove(name)
	if werr != nil || cerr != nil {
		check.Message = "data_dir_unwritable"
		return check
	}
	check.OK = true
	return check
}

func (r *Runtime) checkSetupDatabase(ctx context.Context, pending *auth.PendingSetup, approvePrivate bool) (Check, error) {
	check := Check{Name: "database"}
	db := pending.Database
	switch db.Engine {
	case store.EngineSQLite:
		path := db.SQLitePath
		if err := validateAbsoluteCleanPath(path); err != nil {
			check.Message = msgDatabaseUnavailable
			return check, nil
		}
		parent := filepath.Dir(path)
		if fi, err := os.Stat(parent); err == nil {
			if !fi.IsDir() {
				check.Message = msgDatabaseNotWritable2
				return check, nil
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if err := os.MkdirAll(parent, 0o700); err != nil {
				check.Message = msgDatabaseNotWritable2
				return check, nil
			}
		} else {
			check.Message = msgDatabaseNotWritable2
			return check, nil
		}
		tmp, err := os.CreateTemp(parent, ".mail-db-check-*")
		if err != nil {
			check.Message = msgDatabaseNotWritable2
			return check, nil
		}
		name := tmp.Name()
		_ = tmp.Close()
		_ = os.Remove(name)

		fi, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			check.OK = true
			return check, nil
		}
		if err != nil {
			check.Message = msgDatabaseUnavailable
			return check, nil
		}
		if fi.IsDir() {
			check.Message = msgDatabaseNotEmpty
			return check, nil
		}
		if fi.Size() == 0 {
			check.OK = true
			return check, nil
		}
		insp, err := inspectSQLiteFile(ctx, path)
		if err != nil {
			if ctx.Err() != nil {
				return check, ctx.Err()
			}
			check.Message = msgDatabaseUnavailable
			return check, nil
		}
		if insp.NotSQLite {
			check.Message = msgDatabaseNotEmpty
			return check, nil
		}
		if msg := setupSchemaProblem(insp); msg != "" {
			check.Message = msg
			return check, nil
		}
		check.OK = true
		return check, nil
	case store.EnginePostgres:
		pg := db.Postgres
		private, err := resolveEndpointPrivacy(ctx, pg.Host)
		if err != nil {
			if ctx.Err() != nil {
				return check, ctx.Err()
			}
			check.Message = msgConnectionFailed
			return check, nil
		}
		if private && !approvePrivate {
			check.Message = msgPrivateNeedsApproval
			return check, nil
		}
		probe, cleanup, err := openPGProbe(ctx, pg, pending.DBPasswordPlain)
		if err != nil {
			if ctx.Err() != nil {
				return check, ctx.Err()
			}
			check.Message = msgConnectionFailed
			return check, nil
		}
		defer cleanup()
		qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := checkPGPrivileges(qctx, probe); err != nil {
			if ctx.Err() != nil {
				return check, ctx.Err()
			}
			if errors.Is(err, errInsufficientPrivileges) {
				check.Message = msgInsufficientPrivs
			} else {
				check.Message = msgConnectionFailed
			}
			return check, nil
		}
		insp, err := inspectPostgresDB(qctx, probe)
		if err != nil {
			if ctx.Err() != nil {
				return check, ctx.Err()
			}
			check.Message = msgConnectionFailed
			return check, nil
		}
		if msg := setupSchemaProblem(insp); msg != "" {
			check.Message = msg
			return check, nil
		}
		check.OK = true
		return check, nil
	default:
		check.Message = msgDatabaseUnavailable
		return check, nil
	}
}

// setupSchemaProblem applies the same acceptance rule during validation and
// activation: an empty database or a zero-row app schema from a retried
// activation is accepted; foreign tables, populated app data and newer schema
// versions are rejected.
func setupSchemaProblem(insp dbInspection) string {
	if insp.HasAppTable {
		if insp.HasNonAppTable {
			return msgDatabaseNotEmpty
		}
		if insp.DataRows > 0 {
			return msgAlreadyInitialized
		}
		if insp.SchemaVersion > store.SchemaVersion {
			return msgSchemaIncompatible
		}
		return ""
	}
	if insp.HasNonAppTable || len(insp.Tables) > 0 {
		return msgDatabaseNotEmpty
	}
	return ""
}

func validatePendingComplete(p *auth.PendingSetup) error {
	var fields []domain.FieldError
	if p.PasswordHash == "" {
		fields = append(fields, domain.FieldError{Field: "password", Message: "password has not been set"})
	}
	if p.Listener.Port < 1 || p.Listener.Port > 65535 {
		fields = append(fields, domain.FieldError{Field: "listener", Message: "listener has not been validated"})
	}
	if p.PublicBaseURL == "" {
		fields = append(fields, domain.FieldError{Field: "publicBaseUrl", Message: "public base URL has not been set"})
	}
	if p.DataDir == "" {
		fields = append(fields, domain.FieldError{Field: "dataDir", Message: "data directory has not been set"})
	}
	db := p.Database
	okDB := false
	switch db.Engine {
	case store.EngineSQLite:
		okDB = db.SQLitePath != ""
	case store.EnginePostgres:
		pg := db.Postgres
		okDB = pg.Host != "" && pg.Port > 0 && pg.Database != "" && pg.User != "" &&
			(pg.SSLMode == "verify-ca" || pg.SSLMode == "verify-full") && pg.CACertPEM != ""
	}
	if !okDB {
		fields = append(fields, domain.FieldError{Field: "database", Message: "database has not been validated"})
	}
	if len(p.MasterKey) != 32 || p.RecoveryHash == "" {
		fields = append(fields, domain.FieldError{Field: "masterKey", Message: "master key has not been configured"})
	}
	if len(fields) > 0 {
		return &domain.ValidationError{Fields: fields}
	}
	return nil
}

// SetupActivate creates or verifies the target database, runs activation
// through auth (writes master.key and profile), builds the Core and starts
// background workers. Only a fully ready Core returns nil.
func (r *Runtime) SetupActivate(ctx context.Context, setupSessionID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.opMu.Lock()
	defer r.opMu.Unlock()
	r.mu.RLock()
	closed := r.closed
	r.mu.RUnlock()
	if closed {
		return fmt.Errorf("%w: runtime is closed", domain.ErrUnavailable)
	}

	pending, err := r.localAut.Pending(ctx, setupSessionID)
	if err != nil {
		return err
	}
	if err := validatePendingComplete(pending); err != nil {
		return err
	}
	rec, ok := r.getSetupValidated(setupSessionID)
	if !ok {
		return ErrSetupValidationRequired
	}
	if rec.Fingerprint != setupPendingFingerprint(pending) {
		return ErrSetupValidationStale
	}
	lm := r.Listener()
	prepared, err := lm.prepareSavedListener(pending.Listener)
	if err != nil {
		return ErrSetupListenerBind
	}
	adopted := false
	defer func() {
		if prepared != nil && !adopted {
			_ = prepared.ln.Close()
		}
	}()

	var st domain.Store
	switch pending.Database.Engine {
	case store.EngineSQLite:
		st, err = openSetupSQLite(ctx, pending.Database.SQLitePath)
		if err != nil {
			return err
		}
	case store.EnginePostgres:
		st, err = r.openSetupPostgres(ctx, pending, rec)
		if err != nil {
			return err
		}
	default:
		return domain.WrapField("database.engine", `engine must be "sqlite" or "postgres"`)
	}
	closeStore := func() {
		if st != nil {
			_ = st.Close()
		}
	}

	if err := r.localAut.ActivateSetup(ctx, st, &domain.Session{ID: setupSessionID}); err != nil {
		closeStore()
		return err
	}
	r.clearSetupValidated(setupSessionID)

	// Profile and master key now exist; build the Core from the same store.
	profile, err := r.bs.Load()
	if err != nil {
		closeStore()
		r.setInitFailure(initErrDatabaseUnavailable, err)
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrDatabaseUnavailable)
	}
	key, err := r.bs.MasterKey()
	if err != nil {
		closeStore()
		r.setInitFailure(initErrMasterKeyUnavailable, err)
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrMasterKeyUnavailable)
	}
	cipher, err := crypto.NewCipher(key)
	if err != nil {
		closeStore()
		r.setInitFailure(initErrMasterKeyUnavailable, err)
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrMasterKeyUnavailable)
	}
	if err := store.EnsureInstallation(ctx, st, profile.InstallationID); err != nil {
		closeStore()
		r.setInitFailure(initErrInstallationMismatch, err)
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrInstallationMismatch)
	}
	fs, err := files.New(filepath.Join(profile.DataDir, "files"))
	if err != nil {
		closeStore()
		r.setInitFailure(initErrStorageUnavailable, err)
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrStorageUnavailable)
	}
	core, err := r.assembleCore(profile, st, cipher, fs)
	if err != nil {
		closeStore()
		r.setInitFailure(initErrStorageUnavailable, err)
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrStorageUnavailable)
	}
	if err := r.runStartupRecovery(ctx, core); err != nil {
		closeStore()
		r.setInitFailure(initErrDatabaseUnavailable, err)
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrDatabaseUnavailable)
	}
	r.installCore(core, true)

	// If the wizard chose a different listener than the bootstrap listener,
	// promote the socket already bound before activation and retire the
	// bootstrap listener after a short grace period.
	if lm != nil {
		if err := lm.adoptPreparedListener(ctx, prepared); err != nil {
			return err
		}
		adopted = true
	}
	return nil
}

func openSetupSQLite(ctx context.Context, path string) (domain.Store, error) {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, fmt.Errorf("%w: %s", domain.ErrUnavailable, msgDatabaseNotWritable2)
	}
	if fi, err := os.Stat(path); err == nil {
		if fi.IsDir() {
			return nil, fmt.Errorf("%w: %s", domain.ErrConflict, msgDatabaseNotEmpty)
		}
		if fi.Size() > 0 {
			insp, ierr := inspectSQLiteFile(ctx, path)
			if ierr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, fmt.Errorf("%w: %s", domain.ErrUnavailable, msgDatabaseUnavailable)
			}
			if insp.NotSQLite {
				return nil, fmt.Errorf("%w: %s", domain.ErrConflict, msgDatabaseNotEmpty)
			}
			if msg := setupSchemaProblem(insp); msg != "" {
				return nil, fmt.Errorf("%w: %s", domain.ErrConflict, msg)
			}
			// Zero-row app schema may be retried after a failed activation.
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", domain.ErrUnavailable, msgDatabaseUnavailable)
	}
	st, err := store.OpenSQLite(ctx, path, 2)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", domain.ErrUnavailable, msgDatabaseUnavailable)
	}
	if err := st.Migrate(ctx); err != nil {
		_ = st.Close()
		if errors.Is(err, domain.ErrUnsupported) {
			return nil, fmt.Errorf("%w: %s", domain.ErrConflict, msgSchemaIncompatible)
		}
		return nil, fmt.Errorf("%w: %s", domain.ErrUnavailable, msgDatabaseUnavailable)
	}
	return st, nil
}

func (r *Runtime) openSetupPostgres(ctx context.Context, pending *auth.PendingSetup, rec *setupValidationRecord) (domain.Store, error) {
	pg := pending.Database.Postgres
	private, err := resolveEndpointPrivacy(ctx, pg.Host)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", domain.ErrUnavailable, msgConnectionFailed)
	}
	if private && !rec.Approved {
		return nil, domain.NewFieldError("approvePrivate", msgPrivateNeedsApproval)
	}
	probe, cleanup, err := openPGProbe(ctx, pg, pending.DBPasswordPlain)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", domain.ErrUnavailable, msgConnectionFailed)
	}
	qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = checkPGPrivileges(qctx, probe)
	var insp dbInspection
	if err == nil {
		insp, err = inspectPostgresDB(qctx, probe)
	}
	cancel()
	cleanup()
	if err != nil {
		if errors.Is(err, errInsufficientPrivileges) {
			return nil, fmt.Errorf("%w: %s", domain.ErrForbidden, msgInsufficientPrivs)
		}
		return nil, fmt.Errorf("%w: %s", domain.ErrUnavailable, msgConnectionFailed)
	}
	if msg := setupSchemaProblem(insp); msg != "" {
		return nil, fmt.Errorf("%w: %s", domain.ErrConflict, msg)
	}
	st, err := openPostgresStore(ctx, pg, pending.DBPasswordPlain, pg.PoolSize)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", domain.ErrUnavailable, msgConnectionFailed)
	}
	if err := st.Migrate(ctx); err != nil {
		_ = st.Close()
		if errors.Is(err, domain.ErrUnsupported) {
			return nil, fmt.Errorf("%w: %s", domain.ErrConflict, msgSchemaIncompatible)
		}
		return nil, fmt.Errorf("%w: %s", domain.ErrUnavailable, msgDatabaseUnavailable)
	}
	return st, nil
}
