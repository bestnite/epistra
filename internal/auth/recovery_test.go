package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"mail/internal/crypto"
	"mail/internal/domain"
)

func TestRecoveryUnlockRateLimitKindAndExpiry(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	e.initProfile(testPassword)
	e.svc.recoveryIP.configure(2, time.Minute, 10*time.Second, time.Minute)
	e.svc.recoveryGlobal.configure(100, time.Minute, 10*time.Second, time.Minute)

	for i := 0; i < 2; i++ {
		if _, err := e.svc.UnlockRecovery(ctx, "WRONG-RECOVERY", "192.0.2.10"); !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("recovery failure %d error = %v, want ErrUnauthorized", i+1, err)
		}
	}
	_, err := e.svc.UnlockRecovery(ctx, testRecoveryCred, "192.0.2.10")
	var rle *RateLimitError
	if !errors.As(err, &rle) || !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("blocked recovery error = %v, want *RateLimitError wrapping ErrRateLimited", err)
	}
	if rle.RetryAfter <= 0 || rle.RetryAfter > 10*time.Second {
		t.Fatalf("RetryAfter = %v, want (0, 10s]", rle.RetryAfter)
	}
	e.clock.Advance(11 * time.Second)
	raw, err := e.svc.UnlockRecovery(ctx, testRecoveryCred, "192.0.2.10")
	if err != nil {
		t.Fatalf("UnlockRecovery after backoff: %v", err)
	}
	// Success reset the limiter.
	if _, err := e.svc.UnlockRecovery(ctx, "WRONG-RECOVERY", "192.0.2.10"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("post-success recovery failure error = %v, want ErrUnauthorized", err)
	}

	sess, err := e.svc.RecoverySession(ctx, raw)
	if err != nil {
		t.Fatalf("RecoverySession: %v", err)
	}
	if sess.Kind != sessionKindRecovery || sess.TokenHash != crypto.HashToken(raw) || sess.TokenHash == raw {
		t.Fatalf("recovery session = %+v", sess)
	}
	if sess.CSRF == "" || sess.CSRF == raw {
		t.Fatal("recovery session CSRF missing or equals raw token")
	}
	if want := e.clock.Now().Add(defaultRecoverySessionTTL); !sess.ExpiresAt.Equal(want) {
		t.Fatalf("recovery expiry = %v, want %v", sess.ExpiresAt, want)
	}
	if _, err := e.svc.Authenticate(ctx, raw); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("recovery token authenticated as web: %v", err)
	}
	if _, err := e.svc.SetupSession(ctx, raw); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("recovery token opened setup session: %v", err)
	}
	e.clock.Advance(defaultRecoverySessionTTL)
	if _, err := e.svc.RecoverySession(ctx, raw); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("expired recovery session error = %v, want ErrUnauthorized", err)
	}

	// Global limiter triggers across IPs.
	g := newTestEnv(t)
	g.initProfile(testPassword)
	g.svc.recoveryIP.configure(100, time.Minute, 10*time.Second, time.Minute)
	g.svc.recoveryGlobal.configure(2, time.Minute, 10*time.Second, time.Minute)
	for i, ip := range []string{"192.0.2.1", "192.0.2.2"} {
		if _, err := g.svc.UnlockRecovery(ctx, "WRONG-RECOVERY", ip); !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("global recovery failure %d error = %v", i+1, err)
		}
	}
	if _, err := g.svc.UnlockRecovery(ctx, testRecoveryCred, "192.0.2.3"); !errors.Is(err, domain.ErrRateLimited) {
		t.Fatalf("global recovery limit error = %v, want ErrRateLimited", err)
	}
	g.clock.Advance(11 * time.Second)
	if _, err := g.svc.UnlockRecovery(ctx, testRecoveryCred, "192.0.2.3"); err != nil {
		t.Fatalf("global recovery after backoff: %v", err)
	}

	// Missing recovery hash is refused without verifying.
	noRec := newTestEnv(t)
	profile := noRec.initProfile(testPassword)
	profile.RecoveryHash = ""
	if err := noRec.bs.Save(profile); err != nil {
		t.Fatalf("Save no-recovery profile: %v", err)
	}
	if _, err := noRec.svc.UnlockRecovery(ctx, testRecoveryCred, "192.0.2.10"); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("missing recovery hash error = %v, want ErrForbidden", err)
	}

	// Uninitialized installation cannot use recovery.
	fresh := newTestEnv(t)
	if _, err := fresh.svc.UnlockRecovery(ctx, testRecoveryCred, "192.0.2.10"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("recovery before setup error = %v, want ErrConflict", err)
	}
}

func TestRenewRecoveryCredential(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	initial := e.initProfile(testPassword)
	web, _, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	oldCred := testRecoveryCred
	wrongSecret := "wrong-renew-password"
	if _, err := e.svc.RenewRecoveryCredential(ctx, web, wrongSecret); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("renew wrong password error = %v, want ErrUnauthorized", err)
	}
	if errorContainsAny(err, wrongSecret, testPassword) {
		t.Fatal("renew error leaked password")
	}
	if p, _ := e.bs.Load(); p.Revision != 1 || p.RecoveryHash != initial.RecoveryHash {
		t.Fatal("failed renewal changed the profile")
	}
	if _, err := e.svc.RenewRecoveryCredential(ctx, nil, testPassword); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("renew nil session error = %v", err)
	}

	newCred, err := e.svc.RenewRecoveryCredential(ctx, web, testPassword)
	if err != nil {
		t.Fatalf("RenewRecoveryCredential: %v", err)
	}
	if newCred == "" || newCred == oldCred || len(normalizeRecoveryForTest(newCred)) < 32 {
		t.Fatalf("new recovery credential is weak or unchanged")
	}
	profile, err := e.bs.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if profile.Revision != 2 {
		t.Fatalf("profile revision = %d, want 2", profile.Revision)
	}
	if profile.RecoveryHash == newCred || strings.Contains(profile.RecoveryHash, newCred) {
		t.Fatal("profile stores the raw recovery credential")
	}
	if !crypto.VerifyPassword(profile.RecoveryHash, newCred) {
		t.Fatal("profile recovery hash does not verify new credential")
	}
	if crypto.VerifyPassword(profile.RecoveryHash, oldCred) {
		t.Fatal("old recovery credential still verifies after renewal")
	}
	if !crypto.VerifyPassword(profile.PasswordHash, testPassword) || profile.PasswordHash != initial.PasswordHash {
		t.Fatal("renewal changed password hash")
	}
	if profile.InstallationID != initial.InstallationID || profile.Listener != initial.Listener ||
		profile.PublicBaseURL != initial.PublicBaseURL || profile.Database.Engine != initial.Database.Engine ||
		profile.OAuth["gmail"] != initial.OAuth["gmail"] {
		t.Fatal("renewal did not preserve unrelated profile fields")
	}

	if _, err := e.svc.UnlockRecovery(ctx, oldCred, "192.0.2.10"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("old recovery credential unlock error = %v, want ErrUnauthorized", err)
	}
	rawRec, err := e.svc.UnlockRecovery(ctx, newCred, "192.0.2.10")
	if err != nil {
		t.Fatalf("UnlockRecovery new credential: %v", err)
	}
	recSess, err := e.svc.RecoverySession(ctx, rawRec)
	if err != nil {
		t.Fatalf("RecoverySession: %v", err)
	}

	// A recovery session can also renew using the owner password.
	secondCred, err := e.svc.RenewRecoveryCredential(ctx, recSess, testPassword)
	if err != nil {
		t.Fatalf("Renew via recovery session: %v", err)
	}
	if secondCred == newCred {
		t.Fatal("second renewal returned same credential")
	}
	if _, err := e.svc.UnlockRecovery(ctx, newCred, "192.0.2.10"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("credential after second renewal still works: %v", err)
	}
	if _, err := e.svc.UnlockRecovery(ctx, secondCred, "192.0.2.10"); err != nil {
		t.Fatalf("second renewed credential unlock: %v", err)
	}

	// Calling again returns a fresh raw credential and invalidates the prior one.
	thirdCred, err := e.svc.RenewRecoveryCredential(ctx, recSess, testPassword)
	if err != nil {
		t.Fatalf("third renewal: %v", err)
	}
	if thirdCred == secondCred {
		t.Fatal("third renewal reused credential")
	}
	if _, err := e.svc.UnlockRecovery(ctx, secondCred, "192.0.2.10"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("second credential after third renewal still works: %v", err)
	}
	if _, err := e.svc.UnlockRecovery(ctx, thirdCred, "192.0.2.10"); err != nil {
		t.Fatalf("third credential unlock: %v", err)
	}
	finalProfile, _ := e.bs.Load()
	if finalProfile.Revision != 4 {
		t.Fatalf("profile revision = %d, want 4", finalProfile.Revision)
	}
	if !crypto.VerifyPassword(finalProfile.RecoveryHash, thirdCred) {
		t.Fatal("final recovery hash mismatch")
	}

	// Expired sessions cannot renew.
	expired := newTestEnv(t)
	expired.initProfile(testPassword)
	oldWeb, _, err := expired.svc.Login(ctx, testPassword, "192.0.2.10", "UA")
	if err != nil {
		t.Fatalf("Login expired env: %v", err)
	}
	expired.clock.Advance(169 * time.Hour)
	if _, err := expired.svc.RenewRecoveryCredential(ctx, oldWeb, testPassword); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("renew from expired session error = %v, want ErrUnauthorized", err)
	}
}

func TestRevokeAllSessions(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	e.initProfile(testPassword)
	webA, rawA, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "A")
	if err != nil {
		t.Fatalf("Login A: %v", err)
	}
	e.clock.Advance(time.Minute)
	webB, rawB, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "B")
	if err != nil {
		t.Fatalf("Login B: %v", err)
	}
	rawRec, err := e.svc.UnlockRecovery(ctx, testRecoveryCred, "192.0.2.10")
	if err != nil {
		t.Fatalf("UnlockRecovery: %v", err)
	}
	now := e.clock.Now()
	_, setupExtra := buildSession(sessionKindSetup, now, now.Add(time.Hour), "")
	if err := e.svc.createSession(ctx, setupExtra); err != nil {
		t.Fatalf("create setup session: %v", err)
	}

	if err := e.svc.RevokeAllSessions(ctx, webA.ID); err != nil {
		t.Fatalf("RevokeAllSessions: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, rawA); err != nil {
		t.Fatalf("except session A should survive: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, rawB); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("session B survived RevokeAllSessions: %v", err)
	}
	if _, err := e.svc.RecoverySession(ctx, rawRec); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("recovery session survived RevokeAllSessions: %v", err)
	}
	for _, checkID := range []string{webB.ID, setupExtra.ID} {
		stored, err := e.st.sessions.GetSession(ctx, checkID)
		if err != nil {
			t.Fatalf("load %s: %v", checkID, err)
		}
		if stored.RevokedAt.IsZero() {
			t.Fatalf("session %s was not marked revoked", checkID)
		}
	}
	if err := e.svc.RevokeAllSessions(ctx, webA.ID); err != nil {
		t.Fatalf("idempotent RevokeAllSessions: %v", err)
	}
	if err := e.svc.RevokeAllSessions(ctx, ""); err != nil {
		t.Fatalf("RevokeAllSessions all: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, rawA); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("session A survived revoke-all: %v", err)
	}

	// Keeping a recovery session as the exception works.
	rawRec2, err := e.svc.UnlockRecovery(ctx, testRecoveryCred, "192.0.2.10")
	if err != nil {
		t.Fatalf("UnlockRecovery 2: %v", err)
	}
	recSess2, err := e.svc.RecoverySession(ctx, rawRec2)
	if err != nil {
		t.Fatalf("RecoverySession 2: %v", err)
	}
	_, rawC, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "C")
	if err != nil {
		t.Fatalf("Login C: %v", err)
	}
	if err := e.svc.RevokeAllSessions(ctx, recSess2.ID); err != nil {
		t.Fatalf("RevokeAllSessions except recovery: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, rawC); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("web session survived revoke-all except recovery: %v", err)
	}
	if _, err := e.svc.RecoverySession(ctx, rawRec2); err != nil {
		t.Fatalf("except recovery session should survive: %v", err)
	}
}
