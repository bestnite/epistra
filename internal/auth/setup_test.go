package auth

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
)

func TestStatusFreshAndInitialized(t *testing.T) {
	fresh := newTestEnv(t)
	st, err := fresh.svc.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.NeedsSetup || st.SetupUnlocked || st.SetupDisabled || st.HasMasterKey {
		t.Fatalf("fresh Status = %+v, want needsSetup only", st)
	}
	if st.Listener.Host != defaultListenerHost || st.Listener.Port != defaultListenerPort {
		t.Fatalf("fresh default listener = %+v", st.Listener)
	}
	if st.PublicBaseURL != "" || st.DataDir != "" {
		t.Fatalf("fresh public URL/data dir = %q/%q, want empty", st.PublicBaseURL, st.DataDir)
	}

	code, expiresAt, err := fresh.svc.GenerateSetupCode()
	if err != nil {
		t.Fatalf("GenerateSetupCode: %v", err)
	}
	if got := len(normalizeSetupCode(code)); got < 8 {
		t.Fatalf("setup code normalized length = %d, want >= 8 (%q)", got, code)
	}
	if want := fresh.clock.Now().Add(defaultSetupCodeTTL); !expiresAt.Equal(want) {
		t.Fatalf("code expiresAt = %v, want %v", expiresAt, want)
	}

	inited := newTestEnv(t)
	profile := inited.initProfile(testPassword)
	st, err = inited.svc.Status()
	if err != nil {
		t.Fatalf("Status initialized: %v", err)
	}
	if st.NeedsSetup || st.SetupUnlocked || !st.SetupDisabled || !st.HasMasterKey {
		t.Fatalf("initialized Status = %+v", st)
	}
	if st.Listener != profile.Listener || st.PublicBaseURL != profile.PublicBaseURL || st.DataDir != profile.DataDir {
		t.Fatalf("initialized Status metadata mismatch: %+v", st)
	}
	if _, _, err := inited.svc.GenerateSetupCode(); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("GenerateSetupCode initialized error = %v, want ErrConflict", err)
	}
}

func TestSetupCodeSingleUseExpiryAndReplacement(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)

	code1, _, err := e.svc.GenerateSetupCode()
	if err != nil {
		t.Fatalf("GenerateSetupCode: %v", err)
	}
	if _, err := e.svc.UnlockSetup(ctx, "WRONG-CODE", "192.0.2.1"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("wrong code error = %v, want ErrUnauthorized", err)
	}
	// Codes are case-insensitive and ignore separators.
	relaxed := strings.ToLower(strings.ReplaceAll(code1, "-", ""))
	raw1, err := e.svc.UnlockSetup(ctx, relaxed, "192.0.2.1")
	if err != nil {
		t.Fatalf("UnlockSetup with normalized code: %v", err)
	}
	if raw1 == "" {
		t.Fatal("UnlockSetup returned empty raw token")
	}
	if _, err := e.svc.UnlockSetup(ctx, code1, "192.0.2.1"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("reused code error = %v, want ErrUnauthorized", err)
	}

	sess1, err := e.svc.SetupSession(ctx, raw1)
	if err != nil {
		t.Fatalf("SetupSession: %v", err)
	}
	if sess1.Kind != sessionKindSetup || sess1.ID == "" {
		t.Fatalf("setup session = %+v", sess1)
	}
	if sess1.CSRF == "" || sess1.CSRF == raw1 {
		t.Fatalf("setup session CSRF is missing or equals raw token")
	}
	if sess1.TokenHash != crypto.HashToken(raw1) || sess1.TokenHash == raw1 {
		t.Fatalf("setup session token hash = %q, want hash of raw token", sess1.TokenHash)
	}
	if want := e.clock.Now().Add(defaultSetupSessionTTL); !sess1.ExpiresAt.Equal(want) {
		t.Fatalf("setup session expiry = %v, want %v", sess1.ExpiresAt, want)
	}
	e.st.sessions.mu.Lock()
	for id, row := range e.st.sessions.rows {
		if row.TokenHash == raw1 || row.CSRF == raw1 || strings.Contains(id, raw1) {
			e.st.sessions.mu.Unlock()
			t.Fatal("raw setup token was persisted")
		}
	}
	e.st.sessions.mu.Unlock()

	status, err := e.svc.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !status.SetupUnlocked {
		t.Fatal("Status.SetupUnlocked = false after unlock")
	}

	// A newer code replaces the previous one.
	code2, _, err := e.svc.GenerateSetupCode()
	if err != nil {
		t.Fatalf("GenerateSetupCode 2: %v", err)
	}
	code3, _, err := e.svc.GenerateSetupCode()
	if err != nil {
		t.Fatalf("GenerateSetupCode 3: %v", err)
	}
	if _, err := e.svc.UnlockSetup(ctx, code2, "192.0.2.2"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("replaced code error = %v, want ErrUnauthorized", err)
	}
	raw2, err := e.svc.UnlockSetup(ctx, code3, "192.0.2.2")
	if err != nil {
		t.Fatalf("UnlockSetup code3: %v", err)
	}

	// Advance to exactly the 10 minute expiry: the code is no longer valid.
	code4, _, err := e.svc.GenerateSetupCode()
	if err != nil {
		t.Fatalf("GenerateSetupCode 4: %v", err)
	}
	e.clock.Advance(defaultSetupCodeTTL)
	if _, err := e.svc.UnlockSetup(ctx, code4, "192.0.2.3"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("expired code error = %v, want ErrUnauthorized", err)
	}

	// Setup sessions expire after 20 minutes.
	e.clock.Advance(defaultSetupSessionTTL)
	if _, err := e.svc.SetupSession(ctx, raw1); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("expired setup session error = %v, want ErrUnauthorized", err)
	}
	if _, err := e.svc.SetupSession(ctx, raw2); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("expired setup session 2 error = %v, want ErrUnauthorized", err)
	}
	status, err = e.svc.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.SetupUnlocked {
		t.Fatal("Status.SetupUnlocked = true with only expired setup sessions")
	}
}

func TestSetupUnlockRateLimitAndReset(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	e.svc.setupIP.configure(2, time.Minute, 10*time.Second, time.Minute)
	e.svc.setupGlobal.configure(100, time.Minute, 10*time.Second, time.Minute)
	code, _, err := e.svc.GenerateSetupCode()
	if err != nil {
		t.Fatalf("GenerateSetupCode: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := e.svc.UnlockSetup(ctx, "AAAAA-BBBBB", "192.0.2.10"); !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("attempt %d error = %v, want ErrUnauthorized", i+1, err)
		}
	}
	_, err = e.svc.UnlockSetup(ctx, code, "192.0.2.10")
	var rle *RateLimitError
	if !errors.As(err, &rle) || !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("third attempt error = %v, want *RateLimitError wrapping ErrRateLimited", err)
	}
	if rle.RetryAfter <= 0 || rle.RetryAfter > 10*time.Second {
		t.Fatalf("RetryAfter = %v, want (0, 10s]", rle.RetryAfter)
	}
	// While locked even the valid code is refused.
	if _, err := e.svc.UnlockSetup(ctx, code, "192.0.2.10"); !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("locked attempt error = %v, want ErrRateLimited", err)
	}
	e.clock.Advance(11 * time.Second)
	if _, err := e.svc.UnlockSetup(ctx, code, "192.0.2.10"); err != nil {
		t.Fatalf("UnlockSetup after backoff: %v", err)
	}
	// A successful unlock resets the limiter.
	newCode, _, err := e.svc.GenerateSetupCode()
	if err != nil {
		t.Fatalf("GenerateSetupCode after success: %v", err)
	}
	if _, err := e.svc.UnlockSetup(ctx, "CCCCC-DDDDD", "192.0.2.10"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("post-reset first failure error = %v, want ErrUnauthorized (not rate limited)", err)
	}
	if _, err := e.svc.UnlockSetup(ctx, newCode, "192.0.2.10"); err != nil {
		t.Fatalf("UnlockSetup new code: %v", err)
	}

	// Global limiter triggers across IPs and does not consume the code.
	g := newTestEnv(t)
	g.svc.setupIP.configure(100, time.Minute, 10*time.Second, time.Minute)
	g.svc.setupGlobal.configure(2, time.Minute, 10*time.Second, time.Minute)
	gcode, _, err := g.svc.GenerateSetupCode()
	if err != nil {
		t.Fatalf("GenerateSetupCode global: %v", err)
	}
	for i, ip := range []string{"192.0.2.1", "192.0.2.2"} {
		if _, err := g.svc.UnlockSetup(ctx, "EEEEE-FFFFF", ip); !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("global attempt %d error = %v, want ErrUnauthorized", i+1, err)
		}
	}
	if _, err := g.svc.UnlockSetup(ctx, gcode, "192.0.2.3"); !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("global limited error = %v, want ErrRateLimited", err)
	}
	g.clock.Advance(11 * time.Second)
	if _, err := g.svc.UnlockSetup(ctx, gcode, "192.0.2.3"); err != nil {
		t.Fatalf("global unlock after backoff: %v", err)
	}
}

func TestSetupUnlockConcurrentSingleUse(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	e.svc.setupIP.configure(1000, time.Minute, time.Second, time.Minute)
	e.svc.setupGlobal.configure(1000, time.Minute, time.Second, time.Minute)
	code, _, err := e.svc.GenerateSetupCode()
	if err != nil {
		t.Fatalf("GenerateSetupCode: %v", err)
	}
	const workers = 8
	var wg sync.WaitGroup
	results := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.svc.UnlockSetup(ctx, code, "192.0.2.50")
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else if !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("concurrent loser error = %v, want ErrUnauthorized", err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful unlocks = %d, want 1", successes)
	}
}

func fieldSet(err error) map[string]bool {
	out := map[string]bool{}
	var verr *domain.ValidationError
	if errors.As(err, &verr) {
		for _, f := range verr.Fields {
			out[f.Field] = true
		}
	}
	return out
}

func TestSetupStepValidationAndOrdering(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	sess, _ := e.unlockSetup()

	pending, err := e.svc.Pending(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Pending fresh: %v", err)
	}
	if pending.PasswordHash != "" || pending.Listener.Port != 0 || pending.MasterKey != nil {
		t.Fatalf("fresh pending = %+v, want zero values", pending)
	}

	err = e.svc.ActivateSetup(ctx, e.st, sess)
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("ActivateSetup incomplete error = %v, want ErrInvalid", err)
	}
	fields := fieldSet(err)
	for _, want := range []string{"password", "listener", "publicBaseUrl", "dataDir", "database", "masterKey"} {
		if !fields[want] {
			t.Fatalf("incomplete activation fields = %v, missing %q", fields, want)
		}
	}
	if exists, _ := e.bs.Exists(); exists {
		t.Fatal("incomplete activation wrote a profile")
	}
	if e.bs.HasMasterKey() {
		t.Fatal("incomplete activation wrote a master key")
	}

	// Invalid session IDs are rejected by every pending mutator.
	if err := e.svc.SetSetupPassword(ctx, "ses_missing", testPassword); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("SetSetupPassword missing session error = %v", err)
	}
	if err := e.svc.SetSetupListener(ctx, "ses_missing", bootstrap.ListenerConfig{Host: "127.0.0.1", Port: 8080}); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("SetSetupListener missing session error = %v", err)
	}

	// Password policy.
	for _, pw := range []string{"short", strings.Repeat(" ", 14), strings.Repeat("a", maxPasswordLength+1)} {
		err := e.svc.SetSetupPassword(ctx, sess.ID, pw)
		if !errors.Is(err, domain.ErrInvalid) || !fieldSet(err)["password"] {
			t.Fatalf("SetSetupPassword(%q) error = %v, want password validation error", pw, err)
		}
	}
	if err := e.svc.SetSetupPassword(ctx, sess.ID, "twelve-chars"); err != nil {
		t.Fatalf("SetSetupPassword valid: %v", err)
	}
	pending, _ = e.svc.Pending(ctx, sess.ID)
	if pending.PasswordHash == "" || pending.PasswordHash == "twelve-chars" {
		t.Fatal("password was not hashed")
	}
	if !crypto.VerifyPassword(pending.PasswordHash, "twelve-chars") {
		t.Fatal("stored password hash does not verify the chosen password")
	}

	// Listener validation.
	badListeners := []bootstrap.ListenerConfig{
		{Host: "bad host", Port: 8080},
		{Host: "127.0.0.1", Port: 0},
		{Host: "-bad.example", Port: 8080},
		{Host: "127.0.0.1", Port: 70000},
	}
	for _, l := range badListeners {
		if err := e.svc.SetSetupListener(ctx, sess.ID, l); !errors.Is(err, domain.ErrInvalid) {
			t.Fatalf("SetSetupListener(%+v) error = %v, want ErrInvalid", l, err)
		}
	}
	if err := e.svc.SetSetupListener(ctx, sess.ID, bootstrap.ListenerConfig{Host: "", Port: 8443}); err != nil {
		t.Fatalf("SetSetupListener empty host: %v", err)
	}
	pending, _ = e.svc.Pending(ctx, sess.ID)
	if pending.Listener.Host != "" || pending.Listener.Port != 8443 {
		t.Fatalf("pending listener = %+v", pending.Listener)
	}

	// Public base URL validation.
	badURLs := []string{
		"",
		"ftp://mail.example.test",
		"http://mail.example.test",
		"https://user:pass@mail.example.test",
		"https://mail.example.test/path?q=1",
		"https://mail.example.test/#frag",
		"https://mail.example.test:99999",
		"https://mail.example.test:",
		"https://bad_host.example.test",
		"https://bad host.example.test",
	}
	for _, u := range badURLs {
		if err := e.svc.SetSetupPublicURL(ctx, sess.ID, u); !errors.Is(err, domain.ErrInvalid) {
			t.Fatalf("SetSetupPublicURL(%q) error = %v, want ErrInvalid", u, err)
		}
	}
	for _, u := range []string{
		testPublicBaseURL,
		"http://localhost:8080",
		"http://127.0.0.1:8080/base",
		"http://[::1]:8080",
		"https://[2001:db8::1]:8443",
	} {
		if err := e.svc.SetSetupPublicURL(ctx, sess.ID, u); err != nil {
			t.Fatalf("SetSetupPublicURL(%q): %v", u, err)
		}
	}
	if err := e.svc.SetSetupPublicURL(ctx, sess.ID, testPublicBaseURL); err != nil {
		t.Fatalf("SetSetupPublicURL final: %v", err)
	}

	// Data directory validation.
	for _, dir := range []string{"", "relative/path", "/tmp/\x00bad", "/tmp/../etc", "/tmp//mail", "/tmp/"} {
		if err := e.svc.SetSetupDataDir(ctx, sess.ID, dir); !errors.Is(err, domain.ErrInvalid) {
			t.Fatalf("SetSetupDataDir(%q) error = %v, want ErrInvalid", dir, err)
		}
	}
	if err := e.svc.SetSetupDataDir(ctx, sess.ID, testDataDir); err != nil {
		t.Fatalf("SetSetupDataDir valid: %v", err)
	}

	// Database validation.
	if err := e.svc.SetSetupDatabase(ctx, sess.ID, bootstrap.DBConfig{}, ""); !errors.Is(err, domain.ErrInvalid) || !fieldSet(err)["database.engine"] {
		t.Fatalf("empty engine error = %v", err)
	}
	if err := e.svc.SetSetupDatabase(ctx, sess.ID, bootstrap.DBConfig{Engine: "sqlite", SQLitePath: "relative.db"}, ""); !fieldSet(err)["database.sqlitePath"] {
		t.Fatalf("relative sqlite path error = %v", err)
	}
	if err := e.svc.SetSetupDatabase(ctx, sess.ID, bootstrap.DBConfig{Engine: "sqlite", SQLitePath: testDataDir + "/mail.db"}, "ignored"); err != nil {
		t.Fatalf("sqlite db: %v", err)
	}
	pending, _ = e.svc.Pending(ctx, sess.ID)
	if pending.Database.Engine != "sqlite" || pending.Database.SQLitePath != testDataDir+"/mail.db" || pending.DBPasswordPlain != "" {
		t.Fatalf("pending sqlite database = %+v password %q", pending.Database, pending.DBPasswordPlain)
	}

	badPG := validPostgresConfig(t)
	badPG.Postgres.Host = ""
	badPG.Postgres.Port = 0
	badPG.Postgres.Database = ""
	badPG.Postgres.User = " "
	badPG.Postgres.SSLMode = "require"
	badPG.Postgres.CACertPEM = ""
	badPG.Postgres.ConnectTimeoutSeconds = 0
	badPG.Postgres.PoolSize = 65
	err = e.svc.SetSetupDatabase(ctx, sess.ID, badPG, "")
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad postgres error = %v, want ErrInvalid", err)
	}
	for _, want := range []string{
		"database.postgres.host", "database.postgres.port", "database.postgres.database",
		"database.postgres.user", "database.postgres.sslMode", "database.postgres.caCertPem",
		"database.postgres.connectTimeoutSeconds", "database.postgres.poolSize",
	} {
		if !fieldSet(err)[want] {
			t.Fatalf("bad postgres fields = %v, missing %q", fieldSet(err), want)
		}
	}
	badPEM := validPostgresConfig(t)
	badPEM.Postgres.CACertPEM = "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"
	if err := e.svc.SetSetupDatabase(ctx, sess.ID, badPEM, ""); !fieldSet(err)["database.postgres.caCertPem"] {
		t.Fatalf("non-certificate PEM error = %v", err)
	}
	badPEM.Postgres.CACertPEM = "not a pem"
	if err := e.svc.SetSetupDatabase(ctx, sess.ID, badPEM, ""); !fieldSet(err)["database.postgres.caCertPem"] {
		t.Fatalf("malformed PEM error = %v", err)
	}
	badMode := validPostgresConfig(t)
	badMode.Postgres.SSLMode = ""
	if err := e.svc.SetSetupDatabase(ctx, sess.ID, badMode, ""); !fieldSet(err)["database.postgres.sslMode"] {
		t.Fatalf("empty sslMode error = %v", err)
	}
	badBounds := validPostgresConfig(t)
	badBounds.Postgres.ConnectTimeoutSeconds = 121
	badBounds.Postgres.PoolSize = 0
	err = e.svc.SetSetupDatabase(ctx, sess.ID, badBounds, "")
	if !fieldSet(err)["database.postgres.connectTimeoutSeconds"] || !fieldSet(err)["database.postgres.poolSize"] {
		t.Fatalf("timeout/pool bounds error = %v", err)
	}

	pg := validPostgresConfig(t)
	pg.Postgres.PasswordCipher = "attacker-controlled-ciphertext"
	if err := e.svc.SetSetupDatabase(ctx, sess.ID, pg, testDBPassword); err != nil {
		t.Fatalf("valid postgres: %v", err)
	}
	pending, _ = e.svc.Pending(ctx, sess.ID)
	if pending.Database.Engine != "postgres" || pending.DBPasswordPlain != testDBPassword {
		t.Fatalf("pending postgres = %+v password %q", pending.Database, pending.DBPasswordPlain)
	}
	if pending.Database.Postgres.PasswordCipher != "" {
		t.Fatal("pending database retained caller-supplied ciphertext")
	}
	if pending.Database.Postgres.Host != "db.internal.example" || pending.Database.Postgres.SSLMode != "verify-full" {
		t.Fatalf("pending postgres config mismatch: %+v", pending.Database.Postgres)
	}

	// Master key validation and copy hygiene.
	if _, err := e.svc.SetSetupMasterKey(ctx, sess.ID, "bogus", ""); !errors.Is(err, domain.ErrInvalid) || !fieldSet(err)["mode"] {
		t.Fatalf("bad master key mode error = %v", err)
	}
	secretInput := "THIS-IS-NOT-A-VALID-MASTER-KEY"
	if _, err := e.svc.SetSetupMasterKey(ctx, sess.ID, "import", secretInput); !errors.Is(err, domain.ErrInvalid) || !fieldSet(err)["masterKey"] {
		t.Fatalf("bad master key import error = %v", err)
	} else if errorContainsAny(err, secretInput) {
		t.Fatalf("master key validation error leaked input: %v", err)
	}
	known := bytes.Repeat([]byte{0x5a}, 32)
	encoded, err := crypto.EncodeMasterKey(known)
	if err != nil {
		t.Fatalf("EncodeMasterKey: %v", err)
	}
	if _, err := e.svc.SetSetupMasterKey(ctx, sess.ID, "import", encoded); err != nil {
		t.Fatalf("SetSetupMasterKey import: %v", err)
	}
	p1, _ := e.svc.Pending(ctx, sess.ID)
	if !bytes.Equal(p1.MasterKey, known) || p1.MasterKeyMode != "import" {
		t.Fatalf("imported key mode/hash mismatch: mode=%q keylen=%d", p1.MasterKeyMode, len(p1.MasterKey))
	}
	p1.MasterKey[0] ^= 0xff
	p2, _ := e.svc.Pending(ctx, sess.ID)
	if !bytes.Equal(p2.MasterKey, known) {
		t.Fatal("Pending returned an alias of internal master key state")
	}
}

func TestSetupMasterKeyRecoveryCredentialShownOnce(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	sess, _ := e.unlockSetup()

	cred1, err := e.svc.SetSetupMasterKey(ctx, sess.ID, "generate", "")
	if err != nil {
		t.Fatalf("generate master key: %v", err)
	}
	if len(normalizeRecoveryForTest(cred1)) < 32 || !strings.Contains(cred1, "-") {
		t.Fatalf("recovery credential %q is not grouped high-entropy text", cred1)
	}
	p1, _ := e.svc.Pending(ctx, sess.ID)
	if len(p1.MasterKey) != 32 || p1.MasterKeyMode != "generate" {
		t.Fatalf("pending master key mode/len = %q/%d", p1.MasterKeyMode, len(p1.MasterKey))
	}
	if p1.RecoveryHash == "" || p1.RecoveryHash == cred1 || strings.Contains(p1.RecoveryHash, cred1) {
		t.Fatal("pending recovery hash stores the raw credential")
	}
	if !crypto.VerifyPassword(p1.RecoveryHash, cred1) {
		t.Fatal("pending recovery hash does not verify returned credential")
	}
	if strings.Contains(p1.PasswordHash, cred1) || strings.Contains(p1.Database.Postgres.CACertPEM, cred1) {
		t.Fatal("recovery credential leaked into unrelated pending fields")
	}
	key1 := append([]byte(nil), p1.MasterKey...)

	cred2, err := e.svc.SetSetupMasterKey(ctx, sess.ID, "generate", "")
	if err != nil {
		t.Fatalf("second generate: %v", err)
	}
	if cred2 == cred1 {
		t.Fatal("second generate returned the same recovery credential")
	}
	p2, _ := e.svc.Pending(ctx, sess.ID)
	if bytes.Equal(p2.MasterKey, key1) {
		t.Fatal("second generate did not replace the master key")
	}
	if crypto.VerifyPassword(p2.RecoveryHash, cred1) {
		t.Fatal("old recovery credential still verifies after replacement")
	}
	if !crypto.VerifyPassword(p2.RecoveryHash, cred2) {
		t.Fatal("new recovery credential does not verify")
	}

	known := bytes.Repeat([]byte{0x33}, 32)
	encoded, _ := crypto.EncodeMasterKey(known)
	cred3, err := e.svc.SetSetupMasterKey(ctx, sess.ID, "import", encoded)
	if err != nil {
		t.Fatalf("import master key: %v", err)
	}
	p3, _ := e.svc.Pending(ctx, sess.ID)
	if !bytes.Equal(p3.MasterKey, known) || p3.MasterKeyMode != "import" {
		t.Fatal("import did not replace pending master key")
	}
	if crypto.VerifyPassword(p3.RecoveryHash, cred2) || !crypto.VerifyPassword(p3.RecoveryHash, cred3) {
		t.Fatal("import did not rotate recovery credential")
	}
}

func normalizeRecoveryForTest(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "-", "")
}

func TestActivateSetupHappyPathPostgres(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	sess, rawSetup := e.unlockSetup()
	pg := validPostgresConfig(t)
	password := "activation-pass-123"
	if err := e.svc.SetSetupPassword(ctx, sess.ID, password); err != nil {
		t.Fatalf("SetSetupPassword: %v", err)
	}
	if err := e.svc.SetSetupListener(ctx, sess.ID, bootstrap.ListenerConfig{Host: "0.0.0.0", Port: 8443}); err != nil {
		t.Fatalf("SetSetupListener: %v", err)
	}
	if err := e.svc.SetSetupPublicURL(ctx, sess.ID, testPublicBaseURL); err != nil {
		t.Fatalf("SetSetupPublicURL: %v", err)
	}
	if err := e.svc.SetSetupDataDir(ctx, sess.ID, testDataDir); err != nil {
		t.Fatalf("SetSetupDataDir: %v", err)
	}
	if err := e.svc.SetSetupDatabase(ctx, sess.ID, pg, testDBPassword); err != nil {
		t.Fatalf("SetSetupDatabase: %v", err)
	}
	recoveryCred, err := e.svc.SetSetupMasterKey(ctx, sess.ID, "generate", "")
	if err != nil {
		t.Fatalf("SetSetupMasterKey: %v", err)
	}
	pending, _ := e.svc.Pending(ctx, sess.ID)
	masterKey := append([]byte(nil), pending.MasterKey...)

	if err := e.svc.ActivateSetup(ctx, e.st, sess); err != nil {
		t.Fatalf("ActivateSetup: %v", err)
	}

	profile, err := e.bs.Load()
	if err != nil {
		t.Fatalf("Load profile: %v", err)
	}
	if profile.Version != 1 || profile.SetupComplete != true || profile.SetupDisabled != true {
		t.Fatalf("profile flags = version %d complete %v disabled %v", profile.Version, profile.SetupComplete, profile.SetupDisabled)
	}
	if profile.InstallationID == "" || !strings.HasPrefix(profile.InstallationID, "inst_") {
		t.Fatalf("InstallationID = %q", profile.InstallationID)
	}
	if !profile.InitializedAt.Equal(e.clock.Now()) {
		t.Fatalf("InitializedAt = %v, want %v", profile.InitializedAt, e.clock.Now())
	}
	if profile.Listener != (bootstrap.ListenerConfig{Host: "0.0.0.0", Port: 8443}) ||
		profile.PublicBaseURL != testPublicBaseURL || profile.DataDir != testDataDir {
		t.Fatalf("profile instance fields mismatch: listener=%+v url=%q dir=%q", profile.Listener, profile.PublicBaseURL, profile.DataDir)
	}
	if profile.PendingListener != nil || !profile.PendingListenerDeadline.IsZero() {
		t.Fatal("profile has unexpected pending listener state")
	}
	if profile.Database.Engine != "postgres" || profile.Database.Postgres.Host != "db.internal.example" ||
		profile.Database.Postgres.Port != 5432 || profile.Database.Postgres.Database != "mail" ||
		profile.Database.Postgres.User != "mail_app" || profile.Database.Postgres.SSLMode != "verify-full" ||
		profile.Database.Postgres.CACertPEM != strings.TrimSpace(pg.Postgres.CACertPEM) ||
		profile.Database.Postgres.ConnectTimeoutSeconds != 10 || profile.Database.Postgres.PoolSize != 8 {
		t.Fatalf("profile database mismatch: %+v", profile.Database)
	}
	if !strings.HasPrefix(profile.Database.Postgres.PasswordCipher, "v1:") {
		t.Fatalf("db password ciphertext = %q, want v1 sealed token", profile.Database.Postgres.PasswordCipher)
	}
	profileCipher, err := crypto.NewCipher(masterKey)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	plain, err := profileCipher.Open(profile.Database.Postgres.PasswordCipher, "profile:db-password")
	if err != nil {
		t.Fatalf("Open db password: %v", err)
	}
	if string(plain) != testDBPassword {
		t.Fatalf("decrypted db password = %q, want test password", plain)
	}
	if _, err := profileCipher.Open(profile.Database.Postgres.PasswordCipher, "profile:other"); err == nil {
		t.Fatal("db password ciphertext opened with wrong AAD")
	}
	if profile.PasswordHash != pending.PasswordHash || !crypto.VerifyPassword(profile.PasswordHash, password) {
		t.Fatal("profile password hash mismatch")
	}
	if profile.RecoveryHash != pending.RecoveryHash || !crypto.VerifyPassword(profile.RecoveryHash, recoveryCred) {
		t.Fatal("profile recovery hash mismatch")
	}
	if len(profile.OAuth) != 0 {
		t.Fatalf("profile OAuth = %v, want empty", profile.OAuth)
	}
	if profile.Revision != 1 {
		t.Fatalf("profile revision = %d, want 1", profile.Revision)
	}
	storedKey, err := e.bs.MasterKey()
	if err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	if !bytes.Equal(storedKey, masterKey) {
		t.Fatal("saved master key differs from pending key")
	}
	if got, err := e.st.meta.Get(ctx, metaInstallationID); err != nil || got != profile.InstallationID {
		t.Fatalf("meta installation_id = (%q, %v), want %q", got, err, profile.InstallationID)
	}
	if _, err := e.svc.SetupSession(ctx, rawSetup); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("SetupSession after activation error = %v, want ErrUnauthorized", err)
	}
	e.st.sessions.mu.Lock()
	for _, s := range e.st.sessions.rows {
		if s.Kind == sessionKindSetup {
			e.st.sessions.mu.Unlock()
			t.Fatal("setup session survived activation")
		}
	}
	e.st.sessions.mu.Unlock()
	if _, err := e.svc.Pending(ctx, sess.ID); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Pending after activation error = %v, want ErrUnauthorized", err)
	}
	status, err := e.svc.Status()
	if err != nil {
		t.Fatalf("Status after activation: %v", err)
	}
	if status.NeedsSetup || status.SetupUnlocked || !status.SetupDisabled || !status.HasMasterKey {
		t.Fatalf("Status after activation = %+v", status)
	}
	if _, _, err := e.svc.GenerateSetupCode(); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("GenerateSetupCode after activation error = %v, want ErrConflict", err)
	}
	if _, err := e.svc.UnlockSetup(ctx, "ABCDE-FGHJK", "127.0.0.1"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("UnlockSetup after activation error = %v, want ErrConflict", err)
	}
	if err := e.svc.ActivateSetup(ctx, e.st, sess); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second ActivateSetup error = %v, want ErrConflict", err)
	}
	if again, _ := e.bs.Load(); again.Revision != 1 {
		t.Fatalf("profile changed on refused re-activation: revision %d", again.Revision)
	}
}

func TestActivateSetupSQLiteAndPresetInstallationID(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	if err := e.st.meta.Set(ctx, metaInstallationID, "inst_preset_abc"); err != nil {
		t.Fatalf("preset meta: %v", err)
	}
	sess, _ := e.unlockSetup()
	key, recoveryCred := e.fillPendingValid(sess.ID)
	if err := e.svc.ActivateSetup(ctx, e.st, sess); err != nil {
		t.Fatalf("ActivateSetup: %v", err)
	}
	profile, err := e.bs.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if profile.InstallationID != "inst_preset_abc" {
		t.Fatalf("InstallationID = %q, want preset", profile.InstallationID)
	}
	if got, _ := e.st.meta.Get(ctx, metaInstallationID); got != "inst_preset_abc" {
		t.Fatalf("meta installation_id = %q, want preset", got)
	}
	if profile.Database.Engine != "sqlite" || profile.Database.SQLitePath != testDataDir+"/mail.db" {
		t.Fatalf("sqlite profile database = %+v", profile.Database)
	}
	if profile.Database.Postgres.PasswordCipher != "" {
		t.Fatal("sqlite profile has unexpected postgres password ciphertext")
	}
	if !crypto.VerifyPassword(profile.PasswordHash, testPassword) || !crypto.VerifyPassword(profile.RecoveryHash, recoveryCred) {
		t.Fatal("sqlite activation hashes do not verify")
	}
	storedKey, _ := e.bs.MasterKey()
	if !bytes.Equal(storedKey, key) {
		t.Fatal("sqlite activation master key mismatch")
	}
}

func TestActivateSetupMasterKeyMismatchAndRetry(t *testing.T) {
	ctx := context.Background()

	t.Run("different existing key refused", func(t *testing.T) {
		e := newTestEnv(t)
		other := bytes.Repeat([]byte{0x99}, 32)
		if err := e.bs.SaveMasterKey(other); err != nil {
			t.Fatalf("SaveMasterKey other: %v", err)
		}
		sess, _ := e.unlockSetup()
		e.fillPendingValid(sess.ID)
		if err := e.svc.ActivateSetup(ctx, e.st, sess); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("ActivateSetup with different key error = %v, want ErrConflict", err)
		}
		if exists, _ := e.bs.Exists(); exists {
			t.Fatal("profile written despite master key mismatch")
		}
		if got, _ := e.bs.MasterKey(); !bytes.Equal(got, other) {
			t.Fatal("existing master key was overwritten")
		}
		pending, err := e.svc.Pending(ctx, sess.ID)
		if err != nil || len(pending.MasterKey) != 32 {
			t.Fatalf("pending state not preserved after refusal: %+v %v", pending, err)
		}
	})

	t.Run("identical existing key allows retry", func(t *testing.T) {
		e := newTestEnv(t)
		known := bytes.Repeat([]byte{0x44}, 32)
		if err := e.bs.SaveMasterKey(known); err != nil {
			t.Fatalf("SaveMasterKey known: %v", err)
		}
		sess, _ := e.unlockSetup()
		ctx := context.Background()
		if err := e.svc.SetSetupPassword(ctx, sess.ID, testPassword); err != nil {
			t.Fatalf("password: %v", err)
		}
		if err := e.svc.SetSetupListener(ctx, sess.ID, bootstrap.ListenerConfig{Host: "127.0.0.1", Port: 8080}); err != nil {
			t.Fatalf("listener: %v", err)
		}
		if err := e.svc.SetSetupPublicURL(ctx, sess.ID, testPublicBaseURL); err != nil {
			t.Fatalf("url: %v", err)
		}
		if err := e.svc.SetSetupDataDir(ctx, sess.ID, testDataDir); err != nil {
			t.Fatalf("dir: %v", err)
		}
		if err := e.svc.SetSetupDatabase(ctx, sess.ID, bootstrap.DBConfig{Engine: "sqlite", SQLitePath: testDataDir + "/mail.db"}, ""); err != nil {
			t.Fatalf("db: %v", err)
		}
		enc, _ := crypto.EncodeMasterKey(known)
		if _, err := e.svc.SetSetupMasterKey(ctx, sess.ID, "import", enc); err != nil {
			t.Fatalf("master key: %v", err)
		}
		if err := e.svc.ActivateSetup(ctx, e.st, sess); err != nil {
			t.Fatalf("retry activation: %v", err)
		}
		if got, _ := e.bs.MasterKey(); !bytes.Equal(got, known) {
			t.Fatal("master key changed on identical-key retry")
		}
	})
}

func TestActivateSetupMetaFailureLeavesNoArtifacts(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	sess, _ := e.unlockSetup()
	e.fillPendingValid(sess.ID)
	e.st.meta.setErr = errors.New("meta unavailable")
	if err := e.svc.ActivateSetup(ctx, e.st, sess); err == nil {
		t.Fatal("ActivateSetup succeeded despite meta failure")
	}
	if exists, _ := e.bs.Exists(); exists {
		t.Fatal("profile written despite meta failure")
	}
	if e.bs.HasMasterKey() {
		t.Fatal("master key written despite meta failure")
	}
	if _, err := e.svc.Pending(ctx, sess.ID); err != nil {
		t.Fatalf("pending state lost after meta failure: %v", err)
	}
}

func TestActivateSetupCleansUpMasterKeyOnProfileFailure(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	sess, _ := e.unlockSetup()
	firstKey, _ := e.fillPendingValid(sess.ID)
	e.svc.saveProfile = func(*bootstrap.Profile) error { return errors.New("disk full") }
	if err := e.svc.ActivateSetup(ctx, e.st, sess); err == nil {
		t.Fatal("ActivateSetup succeeded despite profile save failure")
	}
	if e.bs.HasMasterKey() {
		t.Fatal("newly written master key was not cleaned up after profile save failure")
	}
	if exists, _ := e.bs.Exists(); exists {
		t.Fatal("profile exists after simulated save failure")
	}
	if _, err := e.svc.Pending(ctx, sess.ID); err != nil {
		t.Fatalf("pending state lost after profile save failure: %v", err)
	}
	// Retry is possible even with a different key because the failed key was
	// removed.
	newCred, err := e.svc.SetSetupMasterKey(ctx, sess.ID, "generate", "")
	if err != nil {
		t.Fatalf("SetSetupMasterKey after rollback: %v", err)
	}
	pending, _ := e.svc.Pending(ctx, sess.ID)
	newKey := append([]byte(nil), pending.MasterKey...)
	if bytes.Equal(newKey, firstKey) {
		t.Fatal("test expected a different regenerated key")
	}
	e.svc.saveProfile = e.bs.Save
	if err := e.svc.ActivateSetup(ctx, e.st, sess); err != nil {
		t.Fatalf("ActivateSetup retry: %v", err)
	}
	saved, err := e.bs.MasterKey()
	if err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	if !bytes.Equal(saved, newKey) {
		t.Fatal("retry saved a different master key than pending")
	}
	profile, err := e.bs.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !crypto.VerifyPassword(profile.RecoveryHash, newCred) {
		t.Fatal("retry recovery hash does not verify new credential")
	}
}

func TestActivateSetupRefusesNonSetupSession(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	sess, _ := e.unlockSetup()
	e.fillPendingValid(sess.ID)
	other := &domain.Session{ID: "ses_unknown", Kind: sessionKindSetup}
	if err := e.svc.ActivateSetup(ctx, e.st, other); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("ActivateSetup unknown session error = %v, want ErrUnauthorized", err)
	}
	if err := e.svc.ActivateSetup(ctx, e.st, nil); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("ActivateSetup nil session error = %v, want ErrUnauthorized", err)
	}
	if exists, _ := e.bs.Exists(); exists {
		t.Fatal("profile written for invalid session")
	}
}
