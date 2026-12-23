package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestSQLiteInspectionAllowsMessageSearchFTS(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "search.db")
	st := openTestStore(t, ctx, path, "inst_search_fts")
	err := st.Messages().UpsertMessage(ctx, &domain.MessageMeta{
		ID:         "m_search_1",
		MailboxID:  "mb_search_1",
		ProviderID: "p_search_1",
		Subject:    "needle in the haystack",
		ReceivedAt: time.Now().UTC(),
	})
	if err != nil {
		st.Close()
		t.Fatalf("UpsertMessage: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	insp, err := inspectSQLiteFile(ctx, path)
	if err != nil {
		t.Fatalf("inspectSQLiteFile: %v", err)
	}
	if insp.HasNonAppTable {
		t.Fatalf("message search FTS tables were reported as foreign: %v", insp.Tables)
	}
	found := false
	for _, name := range insp.Tables {
		if name == "message_search_fts" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("message search FTS table missing from inspection: %v", insp.Tables)
	}
}

func TestDegradedStartupDatabaseTestAndApply(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	profileBefore, err := inst.rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("load profile: %v", err)
	}
	dbPath := inst.dbPath
	configDir := inst.configDir
	dataDir := inst.dataDir
	installationID := profileBefore.InstallationID
	inst.close(t)

	// Make a consistent copy (for later restore/apply) before hiding the DB.
	backupPath := filepath.Join(t.TempDir(), "restored.db")
	copySQLiteDB(t, ctx, dbPath, backupPath)
	if err := os.Rename(dbPath, dbPath+".hidden"); err != nil {
		t.Fatalf("hide db: %v", err)
	}

	out := &bytes.Buffer{}
	rt := mustRuntime(t, ctx, configDir, out)
	defer func() {
		if rt != nil {
			rt.Close()
		}
	}()
	if out.Len() != 0 {
		t.Fatalf("initialized startup printed setup code: %q", out.String())
	}
	if !rt.Initialized() {
		t.Fatal("runtime should be initialized with profile present")
	}
	if rt.Ready() {
		t.Fatal("runtime should be degraded when SQLite file is missing")
	}
	if rt.InitError() != initErrDatabaseUnavailable {
		t.Fatalf("InitError = %q, want %q", rt.InitError(), initErrDatabaseUnavailable)
	}
	if _, err := rt.Core(); !errors.Is(err, domain.ErrUnavailable) || !strings.Contains(err.Error(), initErrDatabaseUnavailable) {
		t.Fatalf("Core error = %v, want sanitized database_unavailable", err)
	}

	// LocalAuth still handles recovery sessions while the main DB is down.
	recToken, err := rt.LocalAuth().UnlockRecovery(ctx, inst.recoveryCred, "127.0.0.1")
	if err != nil {
		t.Fatalf("UnlockRecovery while degraded: %v", err)
	}
	if _, err := rt.LocalAuth().RecoverySession(ctx, recToken); err != nil {
		t.Fatalf("RecoverySession while degraded: %v", err)
	}

	info := rt.RecoveryInfo()
	if info.Healthy || info.Message != initErrDatabaseUnavailable || info.Engine != "sqlite" ||
		info.SQLitePath != dbPath || info.InstallationID != installationID {
		t.Fatalf("RecoveryInfo = %+v", info)
	}
	if info.PostgresHost != "" || info.PostgresPort != 0 || info.PostgresDatabase != "" || info.CACertConfigured {
		t.Fatalf("RecoveryInfo leaked postgres fields: %+v", info)
	}

	// DatabaseTest: missing file is reported and never created.
	missingPath := filepath.Join(t.TempDir(), "missing.db")
	res, err := rt.DatabaseTest(ctx, DatabaseRequest{Engine: "sqlite", SQLitePath: missingPath})
	if err != nil {
		t.Fatalf("DatabaseTest missing: %v", err)
	}
	if res.OK {
		t.Fatalf("missing database reported OK: %+v", res)
	}
	assertCheckMessage(t, res.Checks, "database_missing")
	if _, err := os.Stat(missingPath); !os.IsNotExist(err) {
		t.Fatalf("DatabaseTest created missing db file: %v", err)
	}

	// Engine mismatch is rejected without touching the DB.
	if _, err := rt.DatabaseTest(ctx, DatabaseRequest{Engine: "postgres", SQLitePath: backupPath}); err == nil {
		t.Fatal("engine mismatch accepted")
	} else if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("engine mismatch error = %v, want ErrInvalid", err)
	}
	if err := rt.DatabaseApply(ctx, DatabaseRequest{Engine: "postgres", SQLitePath: backupPath}); err == nil || !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("DatabaseApply engine mismatch = %v", err)
	}

	// Mismatched installation identity is rejected.
	otherPath := filepath.Join(t.TempDir(), "other.db")
	other := openTestStore(t, ctx, otherPath, "inst_other")
	if err := other.Close(); err != nil {
		t.Fatalf("close other: %v", err)
	}
	res, err = rt.DatabaseTest(ctx, DatabaseRequest{Engine: "sqlite", SQLitePath: otherPath})
	if err != nil {
		t.Fatalf("DatabaseTest other: %v", err)
	}
	if res.OK {
		t.Fatalf("mismatched database reported OK: %+v", res)
	}
	assertCheckMessage(t, res.Checks, "installation_mismatch")

	// Empty/mismatched DB must not replace the installation.
	if err := rt.DatabaseApply(ctx, DatabaseRequest{Engine: "sqlite", SQLitePath: otherPath}); err == nil {
		t.Fatal("DatabaseApply accepted mismatched db")
	}
	if rt.Ready() || rt.InitError() != initErrDatabaseUnavailable {
		t.Fatalf("failed apply changed state: ready=%v err=%q", rt.Ready(), rt.InitError())
	}
	pAfterFail, err := rt.Bootstrap().Load()
	if err != nil || pAfterFail.Database.SQLitePath != dbPath {
		t.Fatalf("failed apply changed profile: %+v err=%v", pAfterFail, err)
	}

	// Apply valid restored copy repairs the installation.
	if err := rt.DatabaseApply(ctx, DatabaseRequest{Engine: "sqlite", SQLitePath: backupPath}); err != nil {
		t.Fatalf("DatabaseApply restored: %v", err)
	}
	if !rt.Ready() || rt.InitError() != "" {
		t.Fatalf("after apply ready=%v err=%q", rt.Ready(), rt.InitError())
	}
	if rt.Paused() {
		t.Fatal("workers must be unpaused after apply when previously running")
	}
	profileAfter, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("load profile after apply: %v", err)
	}
	if profileAfter.Database.SQLitePath != backupPath || profileAfter.InstallationID != installationID ||
		profileAfter.Listener != profileBefore.Listener || profileAfter.DataDir != profileBefore.DataDir ||
		profileAfter.PublicBaseURL != profileBefore.PublicBaseURL {
		t.Fatalf("profile after apply = %+v", profileAfter)
	}
	res, err = rt.DatabaseTest(ctx, DatabaseRequest{Engine: "sqlite", SQLitePath: backupPath})
	if err != nil || !res.OK {
		t.Fatalf("DatabaseTest after apply = %+v err=%v", res, err)
	}
	info = rt.RecoveryInfo()
	if !info.Healthy || info.Message != "" || info.SQLitePath != backupPath || info.InstallationID != installationID {
		t.Fatalf("RecoveryInfo after apply = %+v", info)
	}

	// A later bad apply preserves the healthy Core and profile.
	coreBefore, _ := rt.Core()
	if err := rt.DatabaseApply(ctx, DatabaseRequest{Engine: "sqlite", SQLitePath: otherPath}); err == nil {
		t.Fatal("second bad apply succeeded")
	}
	coreAfter, err := rt.Core()
	if err != nil || coreAfter != coreBefore {
		t.Fatalf("failed apply replaced core: before=%p after=%p err=%v", coreBefore, coreAfter, err)
	}
	profileAfter, err = rt.Bootstrap().Load()
	if err != nil || profileAfter.Database.SQLitePath != backupPath {
		t.Fatalf("failed apply changed healthy profile: %+v err=%v", profileAfter, err)
	}
	if err := rt.DatabaseApply(ctx, DatabaseRequest{Engine: "sqlite", SQLitePath: missingPath}); err == nil {
		t.Fatal("apply missing path succeeded")
	}
	if _, err := os.Stat(missingPath); !os.IsNotExist(err) {
		t.Fatalf("DatabaseApply created missing path: %v", err)
	}
	_ = dataDir
}

func TestDatabaseOperationsRequireInitializedProfile(t *testing.T) {
	ctx := context.Background()
	rt := mustRuntime(t, ctx, t.TempDir(), &bytes.Buffer{})
	defer rt.Close()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	if _, err := rt.DatabaseTest(ctx, DatabaseRequest{Engine: "sqlite", SQLitePath: path}); err == nil {
		t.Fatal("DatabaseTest on uninitialized runtime succeeded")
	}
	if err := rt.DatabaseApply(ctx, DatabaseRequest{Engine: "sqlite", SQLitePath: path}); err == nil {
		t.Fatal("DatabaseApply on uninitialized runtime succeeded")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("uninitialized operation created file: %v", err)
	}
}

func assertCheckMessage(t *testing.T, checks []Check, want string) {
	t.Helper()
	for _, c := range checks {
		if !c.OK && c.Message == want {
			return
		}
	}
	t.Fatalf("no failed check with message %q in %+v", want, checks)
}
