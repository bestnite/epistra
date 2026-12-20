package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mail/internal/bootstrap"
	"mail/internal/domain"
	"mail/internal/store"
)

func TestNewRuntimeUninitializedPrintsSetupCodeAndLocalAuthWorks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	out := &bytes.Buffer{}
	rt := mustRuntime(t, ctx, dir, out)
	defer rt.Close()

	if rt.Initialized() || rt.Ready() || rt.InitError() != "" {
		t.Fatalf("unexpected state initialized=%v ready=%v initErr=%q", rt.Initialized(), rt.Ready(), rt.InitError())
	}
	if _, err := rt.Core(); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("Core error = %v, want ErrUnavailable", err)
	}
	if rt.ConfigDir() != dir {
		t.Fatalf("ConfigDir = %q, want %q", rt.ConfigDir(), dir)
	}
	if rt.Version() != "test-1.0" || rt.StartedAt().IsZero() {
		t.Fatalf("version/startedAt wrong: %q %v", rt.Version(), rt.StartedAt())
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Fatalf("config dir mode = %v err=%v", fi.Mode().Perm(), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "profile.json")); !os.IsNotExist(err) {
		t.Fatalf("profile should not exist yet: %v", err)
	}

	code := parseSetupCode(t, out.String())
	if !strings.Contains(out.String(), "expires") {
		t.Fatalf("setup output missing expiry: %q", out.String())
	}
	status, err := rt.LocalAuth().Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !status.NeedsSetup || status.SetupDisabled || status.HasMasterKey {
		t.Fatalf("unexpected setup status: %+v", status)
	}

	raw, err := rt.LocalAuth().UnlockSetup(ctx, strings.ToLower(code), "127.0.0.1")
	if err != nil {
		t.Fatalf("UnlockSetup: %v", err)
	}
	sess, err := rt.LocalAuth().SetupSession(ctx, raw)
	if err != nil {
		t.Fatalf("SetupSession: %v", err)
	}
	if sess.Kind != "setup" {
		t.Fatalf("session kind = %q", sess.Kind)
	}
	if _, err := rt.LocalAuth().UnlockSetup(ctx, code, "127.0.0.1"); err == nil {
		t.Fatal("setup code was not single-use")
	}
}

func TestSetupValidateFieldErrorsAndChecks(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	out := &bytes.Buffer{}
	rt := mustRuntime(t, ctx, dir, out)
	defer rt.Close()
	code := parseSetupCode(t, out.String())
	raw, err := rt.LocalAuth().UnlockSetup(ctx, code, "127.0.0.1")
	if err != nil {
		t.Fatalf("UnlockSetup: %v", err)
	}
	sess, err := rt.LocalAuth().SetupSession(ctx, raw)
	if err != nil {
		t.Fatalf("SetupSession: %v", err)
	}

	badReq := SetupValidateRequest{
		Listener:      bootstrap.ListenerConfig{Host: "bad host", Port: 0},
		PublicBaseURL: "ftp://example.test",
		DataDir:       "relative/data",
		Database:      bootstrap.DBConfig{Engine: "sqlite", SQLitePath: "relative.db"},
	}
	val, err := rt.SetupValidate(ctx, sess.ID, badReq)
	if val != nil || err == nil {
		t.Fatalf("SetupValidate bad = (%+v, %v), want validation error", val, err)
	}
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("error type %T not ValidationError: %v", err, err)
	}
	fields := map[string]bool{}
	for _, f := range ve.Fields {
		fields[f.Field] = true
	}
	for _, want := range []string{"listener.host", "listener.port", "publicBaseUrl", "dataDir", "database.sqlitePath"} {
		if !fields[want] {
			t.Errorf("missing validation field %q in %+v", want, ve.Fields)
		}
	}

	if err := rt.LocalAuth().SetSetupPassword(ctx, sess.ID, "correct-horse-battery"); err != nil {
		t.Fatalf("SetSetupPassword: %v", err)
	}
	if _, err := rt.LocalAuth().SetSetupMasterKey(ctx, sess.ID, "generate", ""); err != nil {
		t.Fatalf("SetSetupMasterKey: %v", err)
	}

	// Data directory that is an existing regular file fails the check.
	dataParent := t.TempDir()
	blocker := filepath.Join(dataParent, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	req := SetupValidateRequest{
		Listener:      bootstrap.ListenerConfig{Host: "127.0.0.1", Port: freePort(t)},
		PublicBaseURL: "https://mail.example.test/",
		DataDir:       blocker,
		Database:      bootstrap.DBConfig{Engine: "sqlite", SQLitePath: filepath.Join(dataParent, "sub", "mail.db")},
	}
	val, err = rt.SetupValidate(ctx, sess.ID, req)
	if err != nil {
		t.Fatalf("SetupValidate blocker: %v", err)
	}
	if val.OK {
		t.Fatal("validation with file dataDir should fail")
	}
	checkMap := map[string]Check{}
	for _, c := range val.Checks {
		checkMap[c.Name] = c
	}
	if c := checkMap["data_dir"]; c.OK || c.Message == "" {
		t.Fatalf("data_dir check = %+v, want failure", c)
	}
	if got := val.Callbacks["gmail"]; got != "https://mail.example.test/api/oauth/callback/gmail" {
		t.Fatalf("gmail callback = %q", got)
	}
	if err := rt.SetupActivate(ctx, sess.ID); err == nil {
		t.Fatal("SetupActivate must fail without successful validation")
	}

	// Successful validation: all checks pass, marker preserved, DB not created.
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	marker := filepath.Join(dataDir, "marker.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	dbPath := filepath.Join(dataDir, "mail.db")
	port := freePort(t)
	req = SetupValidateRequest{
		Listener:      bootstrap.ListenerConfig{Host: "127.0.0.1", Port: port},
		PublicBaseURL: "https://mail.example.test",
		DataDir:       dataDir,
		Database:      bootstrap.DBConfig{Engine: "sqlite", SQLitePath: dbPath},
	}
	val, err = rt.SetupValidate(ctx, sess.ID, req)
	if err != nil {
		t.Fatalf("SetupValidate good: %v", err)
	}
	if !val.OK {
		t.Fatalf("validation failed: %+v", val)
	}
	if len(val.Checks) != 4 {
		t.Fatalf("checks = %+v", val.Checks)
	}
	for _, c := range val.Checks {
		if !c.OK {
			t.Errorf("check %s failed: %+v", c.Name, c)
		}
	}
	wantChecks := map[string]bool{"listener_bind": false, "public_url": false, "data_dir": false, "database": false}
	for _, c := range val.Checks {
		if _, ok := wantChecks[c.Name]; ok {
			wantChecks[c.Name] = true
		}
	}
	for name, seen := range wantChecks {
		if !seen {
			t.Errorf("missing check %q", name)
		}
	}
	if val.Callbacks["graph"] != "https://mail.example.test/api/oauth/callback/outlook" {
		t.Fatalf("graph callback = %q", val.Callbacks["graph"])
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("data dir marker changed: %q err=%v", data, err)
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Fatalf("validation must not create the database: %v", err)
	}
}

func TestSetupActivateEndToEndAndReopen(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	rt := inst.rt

	if !rt.Initialized() || !rt.Ready() || rt.InitError() != "" {
		t.Fatalf("state init=%v ready=%v err=%q", rt.Initialized(), rt.Ready(), rt.InitError())
	}
	core, err := rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	if core.Store == nil || core.Cipher == nil || core.Settings == nil || core.Auth == nil ||
		core.Factory == nil || core.OAuth == nil || core.Compose == nil || core.Reader == nil ||
		core.Sync == nil || core.Notify == nil || core.Files == nil {
		t.Fatalf("Core has nil fields: %+v", core)
	}
	profile, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("Load profile: %v", err)
	}
	if !profile.SetupComplete || !profile.SetupDisabled {
		t.Fatalf("profile setup flags wrong: %+v", profile)
	}
	if profile.Listener.Port != inst.listenPort || profile.DataDir != inst.dataDir ||
		profile.Database.Engine != "sqlite" || profile.Database.SQLitePath != inst.dbPath {
		t.Fatalf("profile fields wrong: %+v", profile)
	}
	if profile.InstallationID == "" || profile.PasswordHash == "" || profile.RecoveryHash == "" {
		t.Fatalf("profile identity missing: %+v", profile)
	}
	key, err := rt.Bootstrap().MasterKey()
	if err != nil || len(key) != 32 {
		t.Fatalf("master key len=%d err=%v", len(key), err)
	}
	if fi, err := os.Stat(filepath.Join(inst.configDir, "master.key")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("master.key mode=%v err=%v", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(inst.dataDir, "files")); err != nil || !fi.IsDir() {
		t.Fatalf("files dir missing: %v", err)
	}

	// The active database contains the app schema and matches the profile.
	raw, err := store.OpenSQLite(ctx, inst.dbPath, 1)
	if err != nil {
		t.Fatalf("open installed db: %v", err)
	}
	id, err := raw.Meta().Get(ctx, "installation_id")
	if err != nil || id != profile.InstallationID {
		t.Fatalf("installation_id = %q err=%v want %q", id, err, profile.InstallationID)
	}
	_ = raw.Close()

	status, err := rt.LocalAuth().Status()
	if err != nil {
		t.Fatalf("LocalAuth.Status: %v", err)
	}
	if status.NeedsSetup || !status.SetupDisabled || !status.HasMasterKey || status.SetupUnlocked {
		t.Fatalf("unexpected post-activation status: %+v", status)
	}
	if err := rt.SetupActivate(ctx, "any-session"); err == nil {
		t.Fatal("second activation must fail")
	}
	if err := inst.rt.SettingsChanged(ctx); err != nil {
		t.Fatalf("SettingsChanged: %v", err)
	}
	inst.close(t)

	// Reopen initialized installation: no setup code is printed, recovery
	// credential still unlocks a recovery session.
	out2 := &bytes.Buffer{}
	rt2 := mustRuntime(t, ctx, inst.configDir, out2)
	defer rt2.Close()
	if out2.Len() != 0 {
		t.Fatalf("initialized startup printed: %q", out2.String())
	}
	if !rt2.Ready() || rt2.InitError() != "" {
		t.Fatalf("reopen not ready: err=%q", rt2.InitError())
	}
	recToken, err := rt2.LocalAuth().UnlockRecovery(ctx, inst.recoveryCred, "127.0.0.1")
	if err != nil {
		t.Fatalf("UnlockRecovery: %v", err)
	}
	if _, err := rt2.LocalAuth().RecoverySession(ctx, recToken); err != nil {
		t.Fatalf("RecoverySession: %v", err)
	}
}

func TestSetupActivateRetryAfterFailedActivation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	out := &bytes.Buffer{}
	rt := mustRuntime(t, ctx, dir, out)
	defer rt.Close()
	code := parseSetupCode(t, out.String())
	raw, err := rt.LocalAuth().UnlockSetup(ctx, code, "127.0.0.1")
	if err != nil {
		t.Fatalf("UnlockSetup: %v", err)
	}
	sess, err := rt.LocalAuth().SetupSession(ctx, raw)
	if err != nil {
		t.Fatalf("SetupSession: %v", err)
	}
	if err := rt.LocalAuth().SetSetupPassword(ctx, sess.ID, "correct-horse-battery"); err != nil {
		t.Fatalf("SetSetupPassword: %v", err)
	}
	if _, err := rt.LocalAuth().SetSetupMasterKey(ctx, sess.ID, "generate", ""); err != nil {
		t.Fatalf("SetSetupMasterKey: %v", err)
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	dbPath := filepath.Join(dataDir, "mail.db")
	req := SetupValidateRequest{
		Listener:      bootstrap.ListenerConfig{Host: "127.0.0.1", Port: freePort(t)},
		PublicBaseURL: "https://mail.example.test",
		DataDir:       dataDir,
		Database:      bootstrap.DBConfig{Engine: "sqlite", SQLitePath: dbPath},
	}
	val, err := rt.SetupValidate(ctx, sess.ID, req)
	if err != nil || !val.OK {
		t.Fatalf("SetupValidate: %+v %v", val, err)
	}
	// Simulate a previous failed activation: schema migrated, installation id
	// recorded, but zero mailboxes or other data and no profile.
	st := openTestStore(t, ctx, dbPath, "inst_retry_partial")
	if err := st.Close(); err != nil {
		t.Fatalf("close partial store: %v", err)
	}
	if err := rt.SetupActivate(ctx, sess.ID); err != nil {
		t.Fatalf("SetupActivate retry: %v", err)
	}
	profile, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("Load profile: %v", err)
	}
	if profile.InstallationID != "inst_retry_partial" {
		t.Fatalf("installation id = %q, want reused partial id", profile.InstallationID)
	}
	if !rt.Ready() {
		t.Fatalf("not ready after retry: %q", rt.InitError())
	}
}

func TestSetupValidatePrivatePostgresRequiresApproval(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	out := &bytes.Buffer{}
	rt := mustRuntime(t, ctx, dir, out)
	defer rt.Close()
	code := parseSetupCode(t, out.String())
	raw, err := rt.LocalAuth().UnlockSetup(ctx, code, "127.0.0.1")
	if err != nil {
		t.Fatalf("UnlockSetup: %v", err)
	}
	sess, err := rt.LocalAuth().SetupSession(ctx, raw)
	if err != nil {
		t.Fatalf("SetupSession: %v", err)
	}
	if err := rt.LocalAuth().SetSetupPassword(ctx, sess.ID, "correct-horse-battery"); err != nil {
		t.Fatalf("SetSetupPassword: %v", err)
	}
	if _, err := rt.LocalAuth().SetSetupMasterKey(ctx, sess.ID, "generate", ""); err != nil {
		t.Fatalf("SetSetupMasterKey: %v", err)
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	pg := bootstrap.PostgresConfig{
		Host:                  "127.0.0.1",
		Port:                  freePort(t),
		Database:              "mail",
		User:                  "mail",
		SSLMode:               "verify-full",
		CACertPEM:             testCA(t),
		ConnectTimeoutSeconds: 1,
		PoolSize:              1,
	}
	req := SetupValidateRequest{
		Listener:         bootstrap.ListenerConfig{Host: "127.0.0.1", Port: freePort(t)},
		PublicBaseURL:    "https://mail.example.test",
		DataDir:          dataDir,
		Database:         bootstrap.DBConfig{Engine: "postgres", Postgres: pg},
		DatabasePassword: "db-secret",
		ApprovePrivate:   false,
	}
	val, err := rt.SetupValidate(ctx, sess.ID, req)
	if err != nil {
		t.Fatalf("SetupValidate private: %v", err)
	}
	if val.OK {
		t.Fatalf("private endpoint should fail without approval: %+v", val)
	}
	var dbCheck *Check
	for i := range val.Checks {
		if val.Checks[i].Name == "database" {
			dbCheck = &val.Checks[i]
		}
	}
	if dbCheck == nil || dbCheck.OK || dbCheck.Message != "private_endpoint_requires_approval" {
		t.Fatalf("database check = %+v, want private_endpoint_requires_approval", dbCheck)
	}
	if val.Callbacks["gmail"] != "https://mail.example.test/api/oauth/callback/gmail" {
		t.Fatalf("callbacks missing on failed checks: %+v", val.Callbacks)
	}

	req.ApprovePrivate = true
	val, err = rt.SetupValidate(ctx, sess.ID, req)
	if err != nil {
		t.Fatalf("SetupValidate private approved: %v", err)
	}
	if val.OK {
		t.Fatalf("closed port should fail connection: %+v", val)
	}
	dbCheck = nil
	for i := range val.Checks {
		if val.Checks[i].Name == "database" {
			dbCheck = &val.Checks[i]
		}
	}
	if dbCheck == nil || dbCheck.OK || dbCheck.Message != "connection_failed" {
		t.Fatalf("database check = %+v, want connection_failed", dbCheck)
	}

	private, err := resolveEndpointPrivacy(ctx, "127.0.0.1")
	if err != nil || !private {
		t.Fatalf("127.0.0.1 private=%v err=%v", private, err)
	}
	private, err = resolveEndpointPrivacy(ctx, "localhost")
	if err != nil || !private {
		t.Fatalf("localhost private=%v err=%v", private, err)
	}
	private, err = resolveEndpointPrivacy(ctx, "8.8.8.8")
	if err != nil || private {
		t.Fatalf("8.8.8.8 private=%v err=%v", private, err)
	}

	// Validation must not have been recorded as valid.
	if rawRec, err := rt.LocalAuth().UnlockRecovery(ctx, "bogus", "127.0.0.1"); err == nil || rawRec != "" {
		t.Fatal("bogus recovery credential unlocked")
	}
}

func TestValidatePostgresRequestAndDSNHelpers(t *testing.T) {
	ca := testCA(t)
	pg, verr := normalizePostgresRequest(bootstrap.PostgresConfig{
		Host: "2001:db8::1", Port: 5432, Database: "mail db", User: "mail user",
		SSLMode: "verify-ca", CACertPEM: "  " + ca + "\n",
	})
	if verr != nil {
		t.Fatalf("normalize valid failed: %+v", verr)
	}
	if pg.ConnectTimeoutSeconds != 10 || pg.PoolSize != 4 {
		t.Fatalf("defaults = %+v", pg)
	}
	dsn := buildPostgresDSN(pg, "p@ss:/word", "/tmp/ca file.pem")
	for _, want := range []string{"sslmode=verify-ca", "sslrootcert=", "connect_timeout=10", "postgres://"} {
		if !strings.Contains(dsn, want) {
			t.Errorf("dsn %q missing %q", dsn, want)
		}
	}
	if strings.Contains(dsn, "p@ss:/word") {
		t.Errorf("dsn contains raw password: %q", dsn)
	}
	if _, verr := normalizePostgresRequest(bootstrap.PostgresConfig{
		Host: "bad host", Port: 0, Database: "", User: "", SSLMode: "require", CACertPEM: "nope",
	}); verr == nil {
		t.Fatal("invalid postgres request accepted")
	}
	if _, err := json.Marshal(DatabaseRequest{}); err != nil {
		t.Fatalf("marshal DatabaseRequest: %v", err)
	}
}

func TestSetupValidateExistingFilesAndEmptySQLiteAcceptance(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	out := &bytes.Buffer{}
	rt := mustRuntime(t, ctx, dir, out)
	defer rt.Close()
	code := parseSetupCode(t, out.String())
	raw, err := rt.LocalAuth().UnlockSetup(ctx, code, "127.0.0.1")
	if err != nil {
		t.Fatalf("UnlockSetup: %v", err)
	}
	sess, err := rt.LocalAuth().SetupSession(ctx, raw)
	if err != nil {
		t.Fatalf("SetupSession: %v", err)
	}
	if err := rt.LocalAuth().SetSetupPassword(ctx, sess.ID, "correct-horse-battery"); err != nil {
		t.Fatalf("SetSetupPassword: %v", err)
	}
	if _, err := rt.LocalAuth().SetSetupMasterKey(ctx, sess.ID, "generate", ""); err != nil {
		t.Fatalf("SetSetupMasterKey: %v", err)
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	dbPath := filepath.Join(dataDir, "mail.db")
	if err := os.WriteFile(dbPath, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatalf("write junk db: %v", err)
	}
	req := SetupValidateRequest{
		Listener:      bootstrap.ListenerConfig{Host: "127.0.0.1", Port: freePort(t)},
		PublicBaseURL: "https://mail.example.test",
		DataDir:       dataDir,
		Database:      bootstrap.DBConfig{Engine: "sqlite", SQLitePath: dbPath},
	}
	val, err := rt.SetupValidate(ctx, sess.ID, req)
	if err != nil {
		t.Fatalf("SetupValidate junk file: %v", err)
	}
	var dbCheck *Check
	for i := range val.Checks {
		if val.Checks[i].Name == "database" {
			dbCheck = &val.Checks[i]
		}
	}
	if val.OK || dbCheck == nil || dbCheck.OK || dbCheck.Message != "database_not_empty" {
		t.Fatalf("junk file validation = %+v/%+v", val, dbCheck)
	}
	if err := rt.SetupActivate(ctx, sess.ID); err == nil {
		t.Fatal("activation accepted junk file")
	}

	// An existing empty (zero-byte) SQLite file is accepted as fresh.
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatalf("truncate db: %v", err)
	}
	val, err = rt.SetupValidate(ctx, sess.ID, req)
	if err != nil || val == nil || !val.OK {
		t.Fatalf("empty file validation = %+v err=%v", val, err)
	}
	if err := rt.SetupActivate(ctx, sess.ID); err != nil {
		t.Fatalf("activation with empty sqlite file: %v", err)
	}
	if !rt.Ready() {
		t.Fatalf("not ready after empty-file activation: %q", rt.InitError())
	}
	profile, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("load profile: %v", err)
	}
	st, err := store.OpenSQLite(ctx, dbPath, 1)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	id, err := st.Meta().Get(ctx, "installation_id")
	_ = st.Close()
	if err != nil || id != profile.InstallationID {
		t.Fatalf("installation id after activation = %q err=%v want %q", id, err, profile.InstallationID)
	}
}
