package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/crypto"
	"mail/internal/domain"
)

func TestLoginSuccessAndTokenHygiene(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	profile := e.initProfile(testPassword)
	t0 := e.clock.Now()

	// Wrong password first, then success to prove the limiter resets and the
	// unauthorized error is generic.
	wrongSecret := "this-is-not-the-password"
	badSess, badRaw, err := e.svc.Login(ctx, wrongSecret, "192.0.2.10", "Agent/1.0")
	if !errors.Is(err, domain.ErrUnauthorized) || badSess != nil || badRaw != "" {
		t.Fatalf("wrong password = (%v, %q, %v), want nil/empty/ErrUnauthorized", badSess, badRaw, err)
	}
	if errorContainsAny(err, wrongSecret, testPassword, profile.PasswordHash) {
		t.Fatalf("wrong password error leaked secrets: %v", err)
	}

	sess, raw, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "  Browser/1.0  ")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if raw == "" || sess == nil {
		t.Fatal("Login returned empty token or session")
	}
	if sess.Kind != sessionKindWeb || !strings.HasPrefix(sess.ID, "ses_") {
		t.Fatalf("session kind/id = %q/%q", sess.Kind, sess.ID)
	}
	if sess.TokenHash != crypto.HashToken(raw) || sess.TokenHash == raw {
		t.Fatal("session stores wrong token hash or raw token")
	}
	if len(sess.CSRF) < 32 || sess.CSRF == raw {
		t.Fatalf("CSRF token is weak or equals raw token")
	}
	if sess.UserAgent != "Browser/1.0" {
		t.Fatalf("UserAgent = %q, want trimmed value", sess.UserAgent)
	}
	if !sess.CreatedAt.Equal(t0) || !sess.LastSeenAt.Equal(t0) {
		t.Fatalf("timestamps = %v/%v, want %v", sess.CreatedAt, sess.LastSeenAt, t0)
	}
	if !sess.ExpiresAt.Equal(t0.Add(168 * time.Hour)) {
		t.Fatalf("ExpiresAt = %v, want default 168h", sess.ExpiresAt)
	}
	if !sess.FreshUntil.IsZero() || !sess.RevokedAt.IsZero() {
		t.Fatalf("new session fresh/revoked = %v/%v, want zero", sess.FreshUntil, sess.RevokedAt)
	}
	stored, err := e.st.sessions.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if stored.TokenHash != crypto.HashToken(raw) || stored.CSRF != sess.CSRF || stored.TokenHash == raw {
		t.Fatal("persisted session mismatch")
	}
	e.st.sessions.mu.Lock()
	for id, row := range e.st.sessions.rows {
		if row.TokenHash == raw || row.CSRF == raw || strings.Contains(id, raw) {
			e.st.sessions.mu.Unlock()
			t.Fatal("raw session token appears in persisted session state")
		}
	}
	e.st.sessions.mu.Unlock()

	got, err := e.svc.Authenticate(ctx, raw)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if got.ID != sess.ID || got.Kind != sessionKindWeb || got.CSRF != sess.CSRF {
		t.Fatalf("Authenticate session = %+v", got)
	}
	// Another login gets independent token and CSRF values.
	sess2, raw2, err := e.svc.Login(ctx, testPassword, "192.0.2.11", "Other/2.0")
	if err != nil {
		t.Fatalf("Login 2: %v", err)
	}
	if raw2 == raw || sess2.ID == sess.ID || sess2.CSRF == sess.CSRF {
		t.Fatal("sessions reused token, id or CSRF")
	}

	fresh := newTestEnv(t)
	if _, _, err := fresh.svc.Login(ctx, testPassword, "192.0.2.12", "UA"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("Login before setup error = %v, want ErrConflict", err)
	}
}

func TestLoginRateLimitBackoffAndReset(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	e.initProfile(testPassword)
	e.svc.loginIP.configure(2, time.Minute, 10*time.Second, time.Minute)
	e.svc.loginGlobal.configure(100, time.Minute, 10*time.Second, time.Minute)

	for i := 0; i < 2; i++ {
		if _, _, err := e.svc.Login(ctx, "wrong-password", "192.0.2.10", "UA"); !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("attempt %d error = %v, want ErrUnauthorized", i+1, err)
		}
	}
	_, _, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA")
	var rle *RateLimitError
	if !errors.As(err, &rle) || !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("blocked login error = %v, want *RateLimitError wrapping ErrRateLimited", err)
	}
	if rle.RetryAfter <= 0 || rle.RetryAfter > 10*time.Second {
		t.Fatalf("RetryAfter = %v, want (0, 10s]", rle.RetryAfter)
	}
	if errorContainsAny(err, "wrong-password", testPassword) {
		t.Fatalf("rate limit error leaked secret: %v", err)
	}
	// A different IP is unaffected by the per-IP limiter.
	if _, _, err := e.svc.Login(ctx, testPassword, "192.0.2.11", "UA"); err != nil {
		t.Fatalf("other IP login: %v", err)
	}
	e.clock.Advance(11 * time.Second)
	if _, _, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA"); err != nil {
		t.Fatalf("login after backoff: %v", err)
	}
	// Success reset the per-IP failure counter.
	if _, _, err := e.svc.Login(ctx, "wrong-password", "192.0.2.10", "UA"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("post-success failure error = %v, want ErrUnauthorized (not rate limited)", err)
	}

	// Exponential backoff with a threshold of one failure.
	ex := newTestEnv(t)
	ex.initProfile(testPassword)
	ex.svc.loginIP.configure(1, 10*time.Minute, 10*time.Second, time.Minute)
	ex.svc.loginGlobal.configure(100, 10*time.Minute, time.Second, time.Minute)
	if _, _, err := ex.svc.Login(ctx, "wrong", "192.0.2.20", "UA"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("backoff failure 1 error = %v", err)
	}
	_, _, err = ex.svc.Login(ctx, testPassword, "192.0.2.20", "UA")
	if !errors.As(err, &rle) || rle.RetryAfter != 10*time.Second {
		t.Fatalf("first lockout RetryAfter = %v, want 10s", err)
	}
	ex.clock.Advance(10 * time.Second)
	if _, _, err := ex.svc.Login(ctx, "wrong", "192.0.2.20", "UA"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("backoff failure 2 error = %v", err)
	}
	_, _, err = ex.svc.Login(ctx, testPassword, "192.0.2.20", "UA")
	if !errors.As(err, &rle) || rle.RetryAfter != 20*time.Second {
		t.Fatalf("second lockout error = %v, want RetryAfter 20s", err)
	}
	ex.clock.Advance(20 * time.Second)
	if _, _, err := ex.svc.Login(ctx, "wrong", "192.0.2.20", "UA"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("backoff failure 3 error = %v", err)
	}
	_, _, err = ex.svc.Login(ctx, testPassword, "192.0.2.20", "UA")
	if !errors.As(err, &rle) || rle.RetryAfter != 40*time.Second {
		t.Fatalf("third lockout error = %v, want RetryAfter 40s", err)
	}
	ex.clock.Advance(41 * time.Second)
	if _, _, err := ex.svc.Login(ctx, testPassword, "192.0.2.20", "UA"); err != nil {
		t.Fatalf("login after exponential backoff: %v", err)
	}

	// Global limiter triggers across IPs and resets on success.
	g := newTestEnv(t)
	g.initProfile(testPassword)
	g.svc.loginIP.configure(100, time.Minute, 10*time.Second, time.Minute)
	g.svc.loginGlobal.configure(2, time.Minute, 10*time.Second, time.Minute)
	for i, ip := range []string{"192.0.2.30", "192.0.2.31"} {
		if _, _, err := g.svc.Login(ctx, "wrong", ip, "UA"); !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("global failure %d error = %v", i+1, err)
		}
	}
	if _, _, err := g.svc.Login(ctx, testPassword, "192.0.2.32", "UA"); !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("global limited login error = %v, want ErrRateLimited", err)
	}
	g.clock.Advance(11 * time.Second)
	if _, _, err := g.svc.Login(ctx, testPassword, "192.0.2.32", "UA"); err != nil {
		t.Fatalf("global login after backoff: %v", err)
	}
	if _, _, err := g.svc.Login(ctx, "wrong", "192.0.2.33", "UA"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("global limiter was not reset after success: %v", err)
	}
}

func TestRateLimiterBoundedAndConcurrent(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	l := newRateLimiter(getNow, 2, time.Minute, time.Second, time.Minute)
	l.maxKeys = 4
	for i := 0; i < 100; i++ {
		l.recordFailure(fmt.Sprintf("key-%d", i))
	}
	l.mu.Lock()
	n := len(l.entries)
	l.mu.Unlock()
	if n > 4 {
		t.Fatalf("limiter kept %d entries, want bounded <= 4", n)
	}

	l = newRateLimiter(getNow, 10, time.Minute, time.Second, time.Minute)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				key := fmt.Sprintf("ip-%d", i%3)
				_, _ = l.allow(key)
				l.recordFailure(key)
				if i%5 == 0 {
					l.reset(key)
				}
			}
		}(g)
	}
	wg.Wait()
	// Advancing the clock past the window lets lazy cleanup drop stale keys.
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	for i := 0; i < 64; i++ {
		l.recordFailure("fresh")
	}
	l.mu.Lock()
	n = len(l.entries)
	l.mu.Unlock()
	if n > l.maxKeys {
		t.Fatalf("limiter entries = %d, want <= %d", n, l.maxKeys)
	}
}

func TestSessionExpiryAndLifetimeSetting(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	e.initProfile(testPassword)
	t0 := e.clock.Now()
	first, firstRaw, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "A")
	if err != nil {
		t.Fatalf("Login first: %v", err)
	}
	if !first.ExpiresAt.Equal(t0.Add(168 * time.Hour)) {
		t.Fatalf("default expiry = %v", first.ExpiresAt)
	}
	if err := e.st.settings.Put(ctx, &domain.Setting{
		Scope: "global", OwnerID: "global", Key: settingSessionLifetimeHours,
		Value: "2", UpdatedAt: e.clock.Now(),
	}); err != nil {
		t.Fatalf("put setting: %v", err)
	}
	second, secondRaw, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "B")
	if err != nil {
		t.Fatalf("Login second: %v", err)
	}
	if !second.ExpiresAt.Equal(t0.Add(2 * time.Hour)) {
		t.Fatalf("2h setting expiry = %v, want %v", second.ExpiresAt, t0.Add(2*time.Hour))
	}
	storedFirst, _ := e.st.sessions.GetSession(ctx, first.ID)
	if !storedFirst.ExpiresAt.Equal(t0.Add(168 * time.Hour)) {
		t.Fatalf("existing session expiry changed to %v", storedFirst.ExpiresAt)
	}
	e.clock.Advance(3 * time.Hour)
	if _, err := e.svc.Authenticate(ctx, secondRaw); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("expired session auth error = %v, want ErrUnauthorized", err)
	}
	if _, err := e.svc.Authenticate(ctx, firstRaw); err != nil {
		t.Fatalf("long-lived session should still authenticate: %v", err)
	}

	// Invalid or out-of-range stored values fall back to the default lifetime.
	for _, value := range []string{"not-json", "-4", "0", "9999", `"2"`} {
		if err := e.st.settings.Put(ctx, &domain.Setting{
			Scope: "global", OwnerID: "global", Key: settingSessionLifetimeHours,
			Value: value, UpdatedAt: e.clock.Now(),
		}); err != nil {
			t.Fatalf("put setting %q: %v", value, err)
		}
		now := e.clock.Now()
		sess, _, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "C")
		if err != nil {
			t.Fatalf("Login with setting %q: %v", value, err)
		}
		if !sess.ExpiresAt.Equal(now.Add(168 * time.Hour)) {
			t.Fatalf("setting %q ExpiresAt = %v, want default 168h", value, sess.ExpiresAt)
		}
	}
	e.clock.Advance(170 * time.Hour)
	if _, err := e.svc.Authenticate(ctx, firstRaw); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("expired first session auth error = %v, want ErrUnauthorized", err)
	}
}

func TestSessionLastSeenThrottle(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	e.initProfile(testPassword)
	t0 := e.clock.Now()
	sess, raw, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	e.clock.Advance(30 * time.Second)
	got, err := e.svc.Authenticate(ctx, raw)
	if err != nil {
		t.Fatalf("Authenticate 30s: %v", err)
	}
	if !got.LastSeenAt.Equal(t0) {
		t.Fatalf("LastSeenAt updated within one minute: %v", got.LastSeenAt)
	}
	e.clock.Advance(40 * time.Second)
	t70 := t0.Add(70 * time.Second)
	got, err = e.svc.Authenticate(ctx, raw)
	if err != nil {
		t.Fatalf("Authenticate 70s: %v", err)
	}
	if !got.LastSeenAt.Equal(t70) {
		t.Fatalf("LastSeenAt = %v, want %v", got.LastSeenAt, t70)
	}
	stored, _ := e.st.sessions.GetSession(ctx, sess.ID)
	if !stored.LastSeenAt.Equal(t70) {
		t.Fatalf("persisted LastSeenAt = %v, want %v", stored.LastSeenAt, t70)
	}
	e.clock.Advance(10 * time.Second)
	got, _ = e.svc.Authenticate(ctx, raw)
	if !got.LastSeenAt.Equal(t70) {
		t.Fatalf("LastSeenAt updated again too soon: %v", got.LastSeenAt)
	}
}

func TestSessionKindIsolationAndCSRF(t *testing.T) {
	ctx := context.Background()

	// Setup tokens cannot authenticate as web sessions.
	fresh := newTestEnv(t)
	setupSess, setupRaw := fresh.unlockSetup()
	if setupSess.CSRF == "" {
		t.Fatal("setup session lacks CSRF token")
	}
	if _, err := fresh.svc.Authenticate(ctx, setupRaw); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Authenticate(setup token) error = %v, want ErrUnauthorized", err)
	}
	if got, err := fresh.svc.SetupSession(ctx, setupRaw); err != nil || got.ID != setupSess.ID {
		t.Fatalf("SetupSession(setup token) = (%v, %v)", got, err)
	}

	e := newTestEnv(t)
	e.initProfile(testPassword)
	webSess, webRaw, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if _, err := e.svc.SetupSession(ctx, webRaw); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("SetupSession(web token) error = %v", err)
	}
	if _, err := e.svc.RecoverySession(ctx, webRaw); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("RecoverySession(web token) error = %v", err)
	}
	recRaw, err := e.svc.UnlockRecovery(ctx, testRecoveryCred, "192.0.2.10")
	if err != nil {
		t.Fatalf("UnlockRecovery: %v", err)
	}
	recSess, err := e.svc.RecoverySession(ctx, recRaw)
	if err != nil {
		t.Fatalf("RecoverySession: %v", err)
	}
	if recSess.Kind != sessionKindRecovery || recSess.TokenHash != crypto.HashToken(recRaw) || recSess.CSRF == "" {
		t.Fatalf("recovery session = %+v", recSess)
	}
	if recSess.CSRF == webSess.CSRF || recSess.CSRF == recRaw || webSess.CSRF == webRaw {
		t.Fatal("CSRF tokens are not independent random values")
	}
	if _, err := e.svc.Authenticate(ctx, recRaw); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Authenticate(recovery token) error = %v, want ErrUnauthorized", err)
	}
	if _, err := e.svc.SetupSession(ctx, recRaw); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("SetupSession(recovery token) error = %v, want ErrUnauthorized", err)
	}
	if err := e.svc.RevokeSession(ctx, webSess.ID, recSess.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("RevokeSession(recovery target) error = %v, want ErrNotFound", err)
	}
	webSess2, _, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA2")
	if err != nil {
		t.Fatalf("Login 2: %v", err)
	}
	if webSess2.CSRF == webSess.CSRF {
		t.Fatal("two web sessions share a CSRF token")
	}
}

func TestLogoutListAndRevokeSessions(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	e.initProfile(testPassword)
	t0 := e.clock.Now()

	a, rawA, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "Agent-A")
	if err != nil {
		t.Fatalf("Login A: %v", err)
	}
	e.clock.Advance(time.Minute)
	b, rawB, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "Agent-B")
	if err != nil {
		t.Fatalf("Login B: %v", err)
	}
	e.clock.Advance(time.Minute)
	c, rawC, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "Agent-C")
	if err != nil {
		t.Fatalf("Login C: %v", err)
	}

	list, err := e.svc.ListSessions(ctx, b.ID)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(list) != 3 || list[0].ID != c.ID || list[1].ID != b.ID || list[2].ID != a.ID {
		t.Fatalf("session ordering = %+v, want C,B,A", list)
	}
	if list[0].Current || !list[1].Current || list[2].Current {
		t.Fatalf("current flags wrong: %+v", list)
	}
	if list[2].UserAgent != "Agent-A" || !list[2].CreatedAt.Equal(t0) || !list[2].LastSeenAt.Equal(t0) ||
		!list[2].ExpiresAt.Equal(t0.Add(168*time.Hour)) {
		t.Fatalf("session info fields mismatch: %+v", list[2])
	}

	e.clock.Advance(2 * time.Minute)
	if _, err := e.svc.Authenticate(ctx, rawA); err != nil {
		t.Fatalf("Authenticate A: %v", err)
	}
	list, _ = e.svc.ListSessions(ctx, b.ID)
	if len(list) != 3 || list[0].ID != a.ID || list[1].ID != c.ID || list[2].ID != b.ID {
		t.Fatalf("session ordering after A activity = %+v, want A,C,B", list)
	}

	if err := e.svc.RevokeSession(ctx, b.ID, c.ID); err != nil {
		t.Fatalf("RevokeSession C: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, rawC); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("revoked C auth error = %v, want ErrUnauthorized", err)
	}
	if err := e.svc.RevokeSession(ctx, b.ID, c.ID); err != nil {
		t.Fatalf("idempotent revoke C: %v", err)
	}
	if err := e.svc.RevokeSession(ctx, b.ID, "ses_missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("revoke missing error = %v, want ErrNotFound", err)
	}
	if err := e.svc.RevokeSession(ctx, b.ID, ""); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("revoke empty target error = %v, want ErrInvalid", err)
	}
	if err := e.svc.RevokeSession(ctx, "", a.ID); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("revoke with empty current error = %v, want ErrUnauthorized", err)
	}
	list, _ = e.svc.ListSessions(ctx, b.ID)
	if len(list) != 2 || list[0].ID != a.ID || list[1].ID != b.ID {
		t.Fatalf("list after revoke C = %+v", list)
	}

	// Recovery sessions are not listed.
	now := e.clock.Now()
	rawRec, rec := buildSession(sessionKindRecovery, now, now.Add(time.Hour), "")
	if err := e.svc.createSession(ctx, rec); err != nil {
		t.Fatalf("create recovery session: %v", err)
	}
	_ = rawRec
	list, _ = e.svc.ListSessions(ctx, b.ID)
	if len(list) != 2 {
		t.Fatalf("list includes non-web sessions: %+v", list)
	}

	if err := e.svc.Logout(ctx, a.ID); err != nil {
		t.Fatalf("Logout A: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, rawA); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("logged out A auth error = %v, want ErrUnauthorized", err)
	}
	if _, err := e.st.sessions.GetSession(ctx, a.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("logged out session still stored: %v", err)
	}
	if err := e.svc.Logout(ctx, a.ID); err != nil {
		t.Fatalf("idempotent Logout: %v", err)
	}
	if err := e.svc.Logout(ctx, ""); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("Logout empty error = %v, want ErrInvalid", err)
	}

	if err := e.svc.RevokeSession(ctx, b.ID, b.ID); err != nil {
		t.Fatalf("self RevokeSession: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, rawB); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("self-revoked B auth error = %v, want ErrUnauthorized", err)
	}
	list, _ = e.svc.ListSessions(ctx, b.ID)
	if list == nil || len(list) != 0 {
		t.Fatalf("list after all revoked = %#v, want empty non-nil", list)
	}

	// Expired sessions are excluded from the listing.
	exp, expRaw, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "Agent-Exp")
	if err != nil {
		t.Fatalf("Login Exp: %v", err)
	}
	e.clock.Advance(169 * time.Hour)
	if _, err := e.svc.Authenticate(ctx, expRaw); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("expired session auth error = %v", err)
	}
	list, _ = e.svc.ListSessions(ctx, exp.ID)
	if len(list) != 0 {
		t.Fatalf("expired session listed: %+v", list)
	}
}

func TestChangePassword(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	before := e.initProfile(testPassword)
	current, currentRaw, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "Current")
	if err != nil {
		t.Fatalf("Login current: %v", err)
	}
	e.clock.Advance(time.Minute)
	otherA, rawA, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "Other-A")
	if err != nil {
		t.Fatalf("Login A: %v", err)
	}
	e.clock.Advance(time.Minute)
	otherB, rawB, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "Other-B")
	if err != nil {
		t.Fatalf("Login B: %v", err)
	}
	rawRec, err := e.svc.UnlockRecovery(ctx, testRecoveryCred, "192.0.2.10")
	if err != nil {
		t.Fatalf("UnlockRecovery: %v", err)
	}

	wrongCurrent := "wrong-current-secret"
	if err := e.svc.ChangePassword(ctx, current, wrongCurrent, testNewPassword); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("wrong current error = %v, want ErrUnauthorized", err)
	}
	for _, next := range []string{"short", strings.Repeat(" ", 14), strings.Repeat("z", maxPasswordLength+1)} {
		err := e.svc.ChangePassword(ctx, current, testPassword, next)
		if !errors.Is(err, domain.ErrInvalid) || !fieldSet(err)["newPassword"] {
			t.Fatalf("invalid next password %q error = %v", next, err)
		}
	}
	if p, _ := e.bs.Load(); p.Revision != 1 || !crypto.VerifyPassword(p.PasswordHash, testPassword) {
		t.Fatalf("profile changed by failed ChangePassword: revision %d", p.Revision)
	}

	tChange := e.clock.Now()
	if err := e.svc.ChangePassword(ctx, current, testPassword, testNewPassword); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	profile, err := e.bs.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !crypto.VerifyPassword(profile.PasswordHash, testNewPassword) || crypto.VerifyPassword(profile.PasswordHash, testPassword) {
		t.Fatal("profile password hash was not updated")
	}
	if profile.InstallationID != before.InstallationID || profile.Listener != before.Listener ||
		profile.PublicBaseURL != before.PublicBaseURL || profile.DataDir != before.DataDir ||
		profile.Database != before.Database ||
		profile.RecoveryHash != before.RecoveryHash || profile.OAuth["gmail"] != before.OAuth["gmail"] {
		t.Fatal("ChangePassword did not preserve unrelated profile fields")
	}
	if profile.Revision != 2 {
		t.Fatalf("profile revision = %d, want 2", profile.Revision)
	}
	if _, err := e.svc.Authenticate(ctx, rawA); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("other session A survived password change: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, rawB); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("other session B survived password change: %v", err)
	}
	if _, err := e.st.sessions.GetSession(ctx, otherA.ID); err != nil {
		t.Fatalf("load otherA: %v", err)
	}
	if stored, _ := e.st.sessions.GetSession(ctx, otherA.ID); stored.RevokedAt.IsZero() {
		t.Fatal("other session was deleted instead of revoked")
	}
	if stored, _ := e.st.sessions.GetSession(ctx, otherB.ID); stored.RevokedAt.IsZero() {
		t.Fatal("other session B was not revoked")
	}
	if _, err := e.svc.Authenticate(ctx, currentRaw); err != nil {
		t.Fatalf("current session stopped working: %v", err)
	}
	if _, err := e.svc.RecoverySession(ctx, rawRec); err != nil {
		t.Fatalf("recovery session was affected by password change: %v", err)
	}
	if err := e.svc.RequireFresh(current); err != nil {
		t.Fatalf("RequireFresh after ChangePassword: %v", err)
	}
	wantFresh := tChange.Add(defaultFreshWindow)
	if !current.FreshUntil.Equal(wantFresh) {
		t.Fatalf("FreshUntil = %v, want %v", current.FreshUntil, wantFresh)
	}
	e.clock.Advance(defaultFreshWindow)
	if err := e.svc.RequireFresh(current); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("RequireFresh after window = %v, want ErrForbidden", err)
	}

	if _, _, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("old password login error = %v, want ErrUnauthorized", err)
	}
	if _, _, err := e.svc.Login(ctx, testNewPassword, "192.0.2.10", "UA"); err != nil {
		t.Fatalf("new password login: %v", err)
	}
}

func TestReauthAndRequireFresh(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	e.initProfile(testPassword)
	t0 := e.clock.Now()
	sess, _, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	var fae *FreshAuthError
	err = e.svc.RequireFresh(sess)
	if !errors.Is(err, domain.ErrForbidden) || !errors.As(err, &fae) || fae.Reason != "reauth_required" {
		t.Fatalf("RequireFresh before Reauth = %v, want FreshAuthError/reauth_required", err)
	}
	if err := e.svc.RequireFresh(nil); !errors.As(err, &fae) {
		t.Fatalf("RequireFresh(nil) = %v, want FreshAuthError", err)
	}

	wrongSecret := "wrong-reauth-password"
	if err := e.svc.Reauth(ctx, sess, wrongSecret); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Reauth wrong password error = %v, want ErrUnauthorized", err)
	}
	if errorContainsAny(err, wrongSecret, testPassword) {
		t.Fatal("Reauth error leaked password")
	}
	if !sess.FreshUntil.IsZero() {
		t.Fatal("failed Reauth set FreshUntil")
	}
	if err := e.svc.Reauth(ctx, sess, testPassword); err != nil {
		t.Fatalf("Reauth: %v", err)
	}
	if !sess.FreshUntil.Equal(t0.Add(defaultFreshWindow)) {
		t.Fatalf("FreshUntil = %v, want %v", sess.FreshUntil, t0.Add(defaultFreshWindow))
	}
	stored, _ := e.st.sessions.GetSession(ctx, sess.ID)
	if !stored.FreshUntil.Equal(t0.Add(defaultFreshWindow)) {
		t.Fatalf("persisted FreshUntil = %v", stored.FreshUntil)
	}
	if err := e.svc.RequireFresh(sess); err != nil {
		t.Fatalf("RequireFresh within window: %v", err)
	}
	e.clock.Advance(defaultFreshWindow - time.Second)
	if err := e.svc.RequireFresh(sess); err != nil {
		t.Fatalf("RequireFresh 1s before expiry: %v", err)
	}
	e.clock.Advance(2 * time.Second)
	err = e.svc.RequireFresh(sess)
	if !errors.Is(err, domain.ErrForbidden) || !errors.As(err, &fae) || fae.Reason != "reauth_required" {
		t.Fatalf("RequireFresh after expiry = %v, want FreshAuthError", err)
	}
	if errorContainsAny(err, testPassword) {
		t.Fatal("RequireFresh error leaked password")
	}
	// Reauth again refreshes the window from the current time.
	t2 := e.clock.Now()
	if err := e.svc.Reauth(ctx, sess, testPassword); err != nil {
		t.Fatalf("Reauth second: %v", err)
	}
	if !sess.FreshUntil.Equal(t2.Add(defaultFreshWindow)) {
		t.Fatalf("second FreshUntil = %v, want %v", sess.FreshUntil, t2.Add(defaultFreshWindow))
	}
	if err := e.svc.RequireFresh(sess); err != nil {
		t.Fatalf("RequireFresh after second Reauth: %v", err)
	}
	if err := e.svc.Reauth(ctx, nil, testPassword); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Reauth nil session error = %v", err)
	}
	e.clock.Advance(169 * time.Hour)
	if err := e.svc.Reauth(ctx, sess, testPassword); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("Reauth expired session error = %v, want ErrUnauthorized", err)
	}
}

func TestNoSecretLeakageInErrors(t *testing.T) {
	ctx := context.Background()
	const (
		shortPassword = "tiny-secret"
		masterInput   = "SECRET-MASTER-KEY-INPUT"
		wrongCode     = "SECRET-CODE-999"
		wrongLogin    = "SECRET-WRONG-LOGIN-PASSWORD"
		wrongRecovery = "SECRET-WRONG-RECOVERY"
		wrongReauth   = "SECRET-WRONG-REAUTH"
		wrongCurrent  = "SECRET-WRONG-CURRENT"
		wrongRenew    = "SECRET-WRONG-RENEW"
	)
	fresh := newTestEnv(t)
	sess, _ := fresh.unlockSetup()
	errs := []error{}
	_, _, err := fresh.svc.GenerateSetupCode()
	if err != nil {
		t.Fatalf("GenerateSetupCode: %v", err)
	}
	errs = append(errs, fresh.svc.SetSetupPassword(ctx, sess.ID, shortPassword))
	_, err = fresh.svc.SetSetupMasterKey(ctx, sess.ID, "import", masterInput)
	errs = append(errs, err)
	_, err = fresh.svc.UnlockSetup(ctx, wrongCode, "192.0.2.1")
	errs = append(errs, err)

	e := newTestEnv(t)
	profile := e.initProfile(testPassword)
	web, _, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	_, _, err = e.svc.Login(ctx, wrongLogin, "192.0.2.20", "UA")
	errs = append(errs, err)
	_, err = e.svc.UnlockRecovery(ctx, wrongRecovery, "192.0.2.20")
	errs = append(errs, err)
	errs = append(errs, e.svc.Reauth(ctx, web, wrongReauth))
	errs = append(errs, e.svc.ChangePassword(ctx, web, wrongCurrent, testNewPassword))
	_, err = e.svc.RenewRecoveryCredential(ctx, web, wrongRenew)
	errs = append(errs, err)
	// Trigger a rate limit error too.
	e.svc.loginIP.configure(1, time.Minute, 10*time.Second, time.Minute)
	_, _, _ = e.svc.Login(ctx, wrongLogin, "192.0.2.21", "UA")
	_, _, limitErr := e.svc.Login(ctx, wrongLogin, "192.0.2.21", "UA")
	errs = append(errs, limitErr)
	if limitErr == nil {
		t.Fatal("expected rate limit error")
	}

	secrets := []string{
		shortPassword, masterInput, wrongCode, wrongLogin, wrongRecovery, wrongReauth,
		wrongCurrent, wrongRenew, testPassword, testRecoveryCred,
		profile.PasswordHash, profile.RecoveryHash,
	}
	for i, err := range errs {
		if err == nil {
			t.Fatalf("error %d is nil, expected a failure", i)
		}
		if leak := errorContainsAny(err, secrets...); leak {
			t.Fatalf("error %d leaked a secret: %v", i, err)
		}
	}
}

func TestRateLimiterReserveBoundsConcurrentAttempts(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time { return now }
	ip := newRateLimiter(getNow, 2, time.Minute, 5*time.Second, time.Minute)
	global := newRateLimiter(getNow, 100, time.Minute, 5*time.Second, time.Minute)

	first, err := reserveAttempts(ip, global, "198.51.100.1")
	if err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	second, err := reserveAttempts(ip, global, "198.51.100.1")
	if err != nil {
		t.Fatalf("second reserve: %v", err)
	}
	if _, err := reserveAttempts(ip, global, "198.51.100.1"); !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("third concurrent reserve = %v, want rate limited", err)
	}
	first.finish(attemptFailure)
	// One failure plus one pending attempt consumes the budget of two.
	if _, err := reserveAttempts(ip, global, "198.51.100.1"); !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("reserve while another attempt pending = %v, want rate limited", err)
	}
	second.finish(attemptFailure)
	if _, err := reserveAttempts(ip, global, "198.51.100.1"); !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("reserve while blocked = %v, want rate limited", err)
	}
	now = now.Add(6 * time.Second)
	after, err := reserveAttempts(ip, global, "198.51.100.1")
	if err != nil {
		t.Fatalf("reserve after backoff: %v", err)
	}
	after.finish(attemptSuccess)
	if res, err := reserveAttempts(ip, global, "198.51.100.1"); err != nil {
		t.Fatalf("reserve after success: %v", err)
	} else {
		res.finish(attemptSuccess)
	}
}
