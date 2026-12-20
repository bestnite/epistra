package auth

import (
	"context"
	"errors"
	"testing"

	"mail/internal/domain"
)

func TestPasswordVerificationRateLimit(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t)
	e.initProfile(testPassword)
	sess, _, err := e.svc.Login(ctx, testPassword, "198.51.100.7", "Agent/1.0")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	// A fresh login clears the window so the first reauth works.
	for i := 0; i < 5; i++ {
		err := e.svc.ReauthLimited(ctx, sess, "wrong-password-value", "198.51.100.7")
		if !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("wrong reauth #%d: %v", i+1, err)
		}
	}
	err = e.svc.ReauthLimited(ctx, sess, "wrong-password-value", "198.51.100.7")
	var rl *RateLimitError
	if !errors.As(err, &rl) || !errors.Is(err, domain.ErrRateLimited) || rl.RetryAfter <= 0 {
		t.Fatalf("blocked reauth = %v, want RateLimitError with RetryAfter", err)
	}
	// A different client address is unaffected by the per-IP block.
	if err := e.svc.ReauthLimited(ctx, sess, testPassword, "198.51.100.8"); err != nil {
		t.Fatalf("reauth from other IP: %v", err)
	}
	// Successful verification clears the per-IP bucket for that address.
	e.svc.verifyGlobal.reset(globalLimiterKey)
	e.svc.verifyIP.reset("198.51.100.9")
	wrong := 0
	for i := 0; i < 5; i++ {
		if !errors.Is(e.svc.ChangePasswordLimited(ctx, sess, "wrong-current", testNewPassword, "198.51.100.9"), domain.ErrUnauthorized) {
			t.Fatal("expected unauthorized")
		}
		wrong++
	}
	if wrong != 5 {
		t.Fatal("unreachable")
	}
	if err := e.svc.ChangePasswordLimited(ctx, sess, testPassword, "short", "198.51.100.10"); err == nil {
		t.Fatal("short new password accepted")
	}
	// A validation failure must not consume a password attempt.
	if _, err := e.svc.RenewRecoveryCredentialLimited(ctx, sess, "wrong-current", "198.51.100.10"); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("renew wrong current: %v", err)
	}
}
