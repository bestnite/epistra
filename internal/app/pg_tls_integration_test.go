package app

import (
	"bytes"
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"mail/internal/bootstrap"
	"mail/internal/domain"
	"mail/internal/notifications"
)

// TestPostgresTLSSetupRotateReopenApply is an opt-in integration test against a
// real PostgreSQL server with TLS verification. It is skipped unless the
// MAIL_TEST_PG_* environment variables are supplied by a harness such as the
// ephemeral container workflow described in the repository history.
func TestPostgresTLSSetupRotateReopenApply(t *testing.T) {
	caFile := strings.TrimSpace(os.Getenv("MAIL_TEST_PG_CA_FILE"))
	if caFile == "" {
		t.Skip("MAIL_TEST_PG_CA_FILE not set; PostgreSQL TLS integration skipped")
	}
	host := envOr("MAIL_TEST_PG_HOST", "127.0.0.1")
	port, err := strconv.Atoi(envOr("MAIL_TEST_PG_PORT", "5432"))
	if err != nil || port <= 0 {
		t.Fatalf("bad MAIL_TEST_PG_PORT: %v", err)
	}
	dbName := envOr("MAIL_TEST_PG_DB", "mailtest")
	dbUser := envOr("MAIL_TEST_PG_USER", "mailtest")
	dbPass := envOr("MAIL_TEST_PG_PASSWORD", "mailtest")
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatalf("read CA PEM: %v", err)
	}

	ctx := context.Background()
	configDir := t.TempDir()
	out := &bytes.Buffer{}
	rt := mustRuntime(t, ctx, configDir, out)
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
	if err := rt.LocalAuth().SetSetupPassword(ctx, sess.ID, "correct-horse-battery-staple"); err != nil {
		t.Fatalf("SetSetupPassword: %v", err)
	}
	if _, err := rt.LocalAuth().SetSetupMasterKey(ctx, sess.ID, "generate", ""); err != nil {
		t.Fatalf("SetSetupMasterKey: %v", err)
	}
	listenPort := freeLoopbackPort(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	pgCfg := bootstrap.PostgresConfig{
		Host: host, Port: port, Database: dbName, User: dbUser,
		SSLMode: "verify-full", CACertPEM: string(caPEM),
		ConnectTimeoutSeconds: 10, PoolSize: 3,
	}
	val, err := rt.SetupValidate(ctx, sess.ID, SetupValidateRequest{
		Listener:         bootstrap.ListenerConfig{Host: "127.0.0.1", Port: listenPort},
		PublicBaseURL:    "http://localhost:" + strconv.Itoa(listenPort),
		DataDir:          dataDir,
		Database:         bootstrap.DBConfig{Engine: "postgres", Postgres: pgCfg},
		DatabasePassword: dbPass,
		ApprovePrivate:   true,
	})
	if err != nil {
		t.Fatalf("SetupValidate: %v", err)
	}
	if !val.OK {
		t.Fatalf("SetupValidate checks failed: %+v", val.Checks)
	}
	if err := rt.SetupActivate(ctx, sess.ID); err != nil {
		t.Fatalf("SetupActivate: %v", err)
	}
	if !rt.Ready() {
		t.Fatalf("runtime not ready after PG activation: %s", rt.InitError())
	}
	core, err := rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	profile, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("Load profile: %v", err)
	}
	if profile.Database.Engine != "postgres" || profile.Database.Postgres.PasswordCipher == "" {
		t.Fatalf("profile database config not persisted: engine=%q cipher=%v", profile.Database.Engine, profile.Database.Postgres.PasswordCipher != "")
	}
	id, err := core.Store.Meta().Get(ctx, "installation_id")
	if err != nil || id != profile.InstallationID {
		t.Fatalf("installation id = %q err=%v want %q", id, err, profile.InstallationID)
	}

	// Independent TLS-verified SQL check: tables exist and this session really
	// negotiated TLS (not a plaintext fallback).
	u := &url.URL{Scheme: "postgres", Host: host + ":" + strconv.Itoa(port), Path: "/" + dbName}
	u.User = url.UserPassword(dbUser, dbPass)
	q := u.Query()
	q.Set("sslmode", "verify-full")
	q.Set("sslrootcert", caFile)
	u.RawQuery = q.Encode()
	sqlDB, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer sqlDB.Close()
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var sslOn bool
	if err := sqlDB.QueryRowContext(checkCtx, "SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()").Scan(&sslOn); err != nil {
		t.Fatalf("pg_stat_ssl query: %v", err)
	}
	if !sslOn {
		t.Fatal("PostgreSQL session is not using TLS")
	}
	var messagesTable sql.NullString
	if err := sqlDB.QueryRowContext(checkCtx, "SELECT to_regclass('public.messages')").Scan(&messagesTable); err != nil || !messagesTable.Valid {
		t.Fatalf("messages table lookup = %v err=%v", messagesTable, err)
	}

	// Seed encrypted material across every re-encryption category.
	now := time.Now().UTC()
	mb := &domain.Mailbox{
		ID: "mb_pgtest", Name: "PG Test", Provider: domain.ProviderIMAP, Email: "pg@example.test",
		State: domain.MailboxPaused, CreatedAt: now, UpdatedAt: now,
	}
	if err := core.Store.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	oldCipher := core.Cipher
	credCT, err := oldCipher.Seal([]byte(`{"imapPassword":"pg-secret-password"}`), "mailbox-credential:mb_pgtest")
	if err != nil {
		t.Fatalf("Seal credential: %v", err)
	}
	if err := core.Store.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID: mb.ID, Kind: "imap_smtp", Ciphertext: credCT, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	dst := &domain.Destination{
		ID: "dst_pgtest", Name: "PG Hook", Kind: notifications.KindWebhook, Enabled: false,
		PrivacyMax: notifications.PrivacyGeneric, Endpoint: "https://example.com/hook",
		SecretCiphertext: "", CreatedAt: now, UpdatedAt: now,
	}
	dst.SecretCiphertext, err = oldCipher.Seal([]byte(`{"token":"dest-secret-pg"}`), notifications.SecretAAD(dst.ID))
	if err != nil {
		t.Fatalf("Seal destination: %v", err)
	}
	dst.Fingerprint = notifications.Fingerprint(dst)
	if err := core.Store.Destinations().CreateDestination(ctx, dst); err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}
	oauthCT, err := oldCipher.Seal([]byte("oauth-client-secret-pg"), "profile:oauth-client-secret:gmail")
	if err != nil {
		t.Fatalf("Seal oauth secret: %v", err)
	}
	if _, err := rt.Bootstrap().Update(func(p *bootstrap.Profile) error {
		if p.OAuth == nil {
			p.OAuth = map[string]bootstrap.OAuthClientConfig{}
		}
		p.OAuth["gmail"] = bootstrap.OAuthClientConfig{ClientID: "cid-pg", ClientSecretCipher: oauthCT}
		return nil
	}); err != nil {
		t.Fatalf("update oauth profile: %v", err)
	}

	fp, err := rt.RotateMasterKey(ctx, "generate", "")
	if err != nil {
		t.Fatalf("RotateMasterKey: %v", err)
	}
	if len(fp) != 16 {
		t.Fatalf("fingerprint = %q", fp)
	}
	rotated, err := rt.Core()
	if err != nil {
		t.Fatalf("Core after rotate: %v", err)
	}
	newCipher := rotated.Cipher
	if newCipher == oldCipher {
		t.Fatal("cipher was not replaced by rotation")
	}
	cred, err := rotated.Store.Mailboxes().GetCredential(ctx, mb.ID)
	if err != nil {
		t.Fatalf("GetCredential after rotation: %v", err)
	}
	if _, err := oldCipher.Open(cred.Ciphertext, "mailbox-credential:mb_pgtest"); err == nil {
		t.Fatal("old key still decrypts rotated mailbox credential")
	}
	if plain, err := newCipher.Open(cred.Ciphertext, "mailbox-credential:mb_pgtest"); err != nil || !strings.Contains(string(plain), "pg-secret-password") {
		t.Fatalf("new key decrypt mailbox credential err=%v plain=%q", err, plain)
	}
	gotDst, err := rotated.Store.Destinations().GetDestination(ctx, dst.ID)
	if err != nil {
		t.Fatalf("GetDestination after rotation: %v", err)
	}
	if plain, err := newCipher.Open(gotDst.SecretCiphertext, notifications.SecretAAD(dst.ID)); err != nil || !strings.Contains(string(plain), "dest-secret-pg") {
		t.Fatalf("new key decrypt destination err=%v plain=%q", err, plain)
	}
	prof2, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("Load profile after rotation: %v", err)
	}
	if plain, err := newCipher.Open(prof2.OAuth["gmail"].ClientSecretCipher, "profile:oauth-client-secret:gmail"); err != nil || string(plain) != "oauth-client-secret-pg" {
		t.Fatalf("new key decrypt oauth secret err=%v plain=%q", err, plain)
	}
	if dbPlain, err := newCipher.Open(prof2.Database.Postgres.PasswordCipher, "profile:db-password"); err != nil || string(dbPlain) != dbPass {
		t.Fatalf("new key decrypt db password err=%v match=%v", err, string(dbPlain) == dbPass)
	}

	// Reopen from disk, then exercise maintenance test/apply against life PG.
	if err := rt.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	rt2 := mustRuntime(t, ctx, configDir, &bytes.Buffer{})
	defer rt2.Close()
	if !rt2.Ready() {
		t.Fatalf("reopen not ready: %s", rt2.InitError())
	}
	pgNoCA := pgCfg
	pgNoCA.CACertPEM = ""
	res, err := rt2.DatabaseTest(ctx, DatabaseRequest{
		Engine: "postgres", Postgres: pgNoCA, ApprovePrivate: true,
	})
	if err != nil {
		t.Fatalf("DatabaseTest: %v", err)
	}
	if !res.OK {
		t.Fatalf("DatabaseTest failed: %+v", res.Checks)
	}
	if err := rt2.DatabaseApply(ctx, DatabaseRequest{
		Engine: "postgres", Postgres: pgNoCA, ApprovePrivate: true,
	}); err != nil {
		t.Fatalf("DatabaseApply: %v", err)
	}
	if !rt2.Ready() {
		t.Fatalf("not ready after DatabaseApply: %s", rt2.InitError())
	}
	finalCore, err := rt2.Core()
	if err != nil {
		t.Fatalf("Core after apply: %v", err)
	}
	mb2, err := finalCore.Store.Mailboxes().GetMailbox(ctx, mb.ID)
	if err != nil || mb2 == nil || mb2.Email != mb.Email {
		t.Fatalf("mailbox after apply = %+v err=%v", mb2, err)
	}
	cred2, err := finalCore.Store.Mailboxes().GetCredential(ctx, mb.ID)
	if err != nil {
		t.Fatalf("credential after apply: %v", err)
	}
	if plain, err := finalCore.Cipher.Open(cred2.Ciphertext, "mailbox-credential:mb_pgtest"); err != nil || !strings.Contains(string(plain), "pg-secret-password") {
		t.Fatalf("credential after apply err=%v", err)
	}
}

func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}
