package auth

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
)

// Login verifies the owner password against the initialized profile and
// creates a web session. Attempts are rate-limited per IP and globally; wrong
// passwords return a generic unauthorized error and successful logins reset
// both limiters for the key. The raw session token is returned once and only
// its SHA-256 hash is stored.
func (s *Service) Login(ctx context.Context, password, ip, ua string) (*domain.Session, string, error) {
	return s.LoginWithTOTP(ctx, password, "", ip, ua)
}

// LoginWithTOTP verifies the owner password and, when TOTP is enabled, a
// second-factor code from the current time-step window. Codes from an already
// used time step are rejected through the persisted high-water mark. Failed
// password and TOTP checks count against the login rate limiters; a complete
// success resets both.
func (s *Service) LoginWithTOTP(ctx context.Context, password, code, ip, ua string) (*domain.Session, string, error) {
	if s == nil || s.bs == nil {
		return nil, "", fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	profile, err := s.loadInitializedProfile()
	if err != nil {
		return nil, "", err
	}
	if profile.PasswordHash == "" {
		return nil, "", fmt.Errorf("%w: invalid credentials", domain.ErrUnauthorized)
	}
	ipKey := normalizeIPKey(ip)
	if retry, ok := s.loginIP.allow(ipKey); !ok {
		return nil, "", &RateLimitError{RetryAfter: retry}
	}
	if retry, ok := s.loginGlobal.allow(globalLimiterKey); !ok {
		return nil, "", &RateLimitError{RetryAfter: retry}
	}
	fail := func() {
		s.loginIP.recordFailure(ipKey)
		s.loginGlobal.recordFailure(globalLimiterKey)
	}
	if !crypto.VerifyPassword(profile.PasswordHash, password) {
		fail()
		return nil, "", fmt.Errorf("%w: invalid credentials", domain.ErrUnauthorized)
	}
	if profile.TOTPEnabled {
		if strings.TrimSpace(code) == "" {
			return nil, "", ErrTOTPRequired
		}
		secret, err := s.openTOTPSecret(profile)
		if err != nil {
			return nil, "", err
		}
		matched, ok := matchTOTPStep(secret, code, s.currentTime())
		if !ok || matched <= profile.TOTPLastUsedStep {
			fail()
			return nil, "", ErrTOTPInvalid
		}
		_, err = s.bs.Update(func(updated *bootstrap.Profile) error {
			if !updated.SetupComplete {
				return fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
			}
			if !updated.TOTPEnabled || updated.TOTPSecretCipher == "" || updated.TOTPSecretCipher != profile.TOTPSecretCipher {
				return ErrTOTPInvalid
			}
			if matched <= updated.TOTPLastUsedStep {
				return ErrTOTPInvalid
			}
			updated.TOTPLastUsedStep = matched
			return nil
		})
		if err != nil {
			if errors.Is(err, ErrTOTPInvalid) {
				fail()
				return nil, "", ErrTOTPInvalid
			}
			if errors.Is(err, domain.ErrConflict) {
				return nil, "", err
			}
			return nil, "", fmt.Errorf("auth: save profile: %w", err)
		}
	}
	s.loginIP.reset(ipKey)
	s.loginGlobal.reset(globalLimiterKey)

	lifetime, err := s.effectiveSessionLifetime(ctx)
	if err != nil {
		return nil, "", err
	}
	now := s.currentTime()
	rawToken, sess := buildSession(sessionKindWeb, now, now.Add(lifetime), ua)
	if err := s.createSession(ctx, sess); err != nil {
		return nil, "", err
	}
	return sess, rawToken, nil
}

// Authenticate resolves a raw web session token by its stored hash. Missing,
// revoked, expired and non-web tokens are rejected with a generic unauthorized
// error. LastSeenAt is refreshed at most once per minute.
func (s *Service) Authenticate(ctx context.Context, rawToken string) (*domain.Session, error) {
	if rawToken == "" {
		return nil, fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
	}
	repo := s.sessionsRepo()
	if repo == nil {
		return nil, fmt.Errorf("%w: session store unavailable", domain.ErrUnavailable)
	}
	sess, err := repo.GetSessionByTokenHash(ctx, crypto.HashToken(rawToken))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
		}
		return nil, fmt.Errorf("auth: load session: %w", err)
	}
	if err := s.requireSessionKind(sess, sessionKindWeb); err != nil {
		return nil, err
	}
	now := s.currentTime()
	if sess.LastSeenAt.IsZero() || now.Sub(sess.LastSeenAt) >= lastSeenUpdateInterval {
		sess.LastSeenAt = now
		if err := repo.UpdateSession(ctx, sess); err != nil {
			return nil, fmt.Errorf("auth: update session: %w", err)
		}
	}
	return sess, nil
}

// Logout deletes the session row. It is idempotent for already absent sessions.
func (s *Service) Logout(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("%w: session id is required", domain.ErrInvalid)
	}
	repo := s.sessionsRepo()
	if repo == nil {
		return fmt.Errorf("%w: session store unavailable", domain.ErrUnavailable)
	}
	sess, err := repo.GetSession(ctx, sessionID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("auth: load session: %w", err)
	}
	if sess != nil && sess.Kind == sessionKindSetup {
		s.pendingMu.Lock()
		delete(s.pending, sessionID)
		s.pendingMu.Unlock()
	}
	if err := repo.DeleteSession(ctx, sessionID); err != nil && !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("auth: delete session: %w", err)
	}
	return nil
}

// RevokeSession revokes one web session. The current session may also be
// revoked this way; setup and recovery sessions are not addressable here.
func (s *Service) RevokeSession(ctx context.Context, currentSessionID, targetID string) error {
	if currentSessionID == "" {
		return fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
	}
	if targetID == "" {
		return fmt.Errorf("%w: session id is required", domain.ErrInvalid)
	}
	repo := s.sessionsRepo()
	if repo == nil {
		return fmt.Errorf("%w: session store unavailable", domain.ErrUnavailable)
	}
	sess, err := repo.GetSession(ctx, targetID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("%w: session not found", domain.ErrNotFound)
		}
		return fmt.Errorf("auth: load session: %w", err)
	}
	if sess.Kind != sessionKindWeb {
		return fmt.Errorf("%w: session not found", domain.ErrNotFound)
	}
	if !sess.RevokedAt.IsZero() {
		return nil
	}
	sess.RevokedAt = s.currentTime()
	if err := repo.UpdateSession(ctx, sess); err != nil {
		return fmt.Errorf("auth: revoke session: %w", err)
	}
	return nil
}

// ListSessions returns active web sessions ordered by most recent activity
// first, marking the current session. Revoked, expired and non-web sessions
// are excluded.
func (s *Service) ListSessions(ctx context.Context, currentSessionID string) ([]SessionInfo, error) {
	repo := s.sessionsRepo()
	if repo == nil {
		return nil, fmt.Errorf("%w: session store unavailable", domain.ErrUnavailable)
	}
	sessions, err := repo.ListSessions(ctx)
	if err != nil {
		return nil, fmt.Errorf("auth: list sessions: %w", err)
	}
	now := s.currentTime()
	out := make([]SessionInfo, 0, len(sessions))
	for i := range sessions {
		sess := sessions[i]
		if sess.Kind != sessionKindWeb || !sess.RevokedAt.IsZero() || !now.Before(sess.ExpiresAt) {
			continue
		}
		out = append(out, SessionInfo{
			ID:         sess.ID,
			Current:    sess.ID == currentSessionID,
			UserAgent:  sess.UserAgent,
			CreatedAt:  sess.CreatedAt.UTC(),
			LastSeenAt: sess.LastSeenAt.UTC(),
			ExpiresAt:  sess.ExpiresAt.UTC(),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].LastSeenAt.Equal(out[j].LastSeenAt) {
			return out[i].LastSeenAt.After(out[j].LastSeenAt)
		}
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// ChangePassword verifies the current password, stores a new Argon2id hash in
// the bootstrap profile without discarding unrelated profile fields, revokes
// every other web session, and extends the current session's fresh-auth window.
func (s *Service) ChangePassword(ctx context.Context, session *domain.Session, current, next string) error {
	if err := s.requireSessionKind(session, sessionKindWeb); err != nil {
		return err
	}
	if err := validatePassword("newPassword", next); err != nil {
		return err
	}
	initial, err := s.loadInitializedProfile()
	if err != nil {
		return err
	}
	if initial.PasswordHash == "" || !crypto.VerifyPassword(initial.PasswordHash, current) {
		return fmt.Errorf("%w: invalid current password", domain.ErrUnauthorized)
	}
	newHash, err := crypto.HashPassword(next)
	if err != nil {
		return fmt.Errorf("auth: hash password: %w", err)
	}

	_, err = s.bs.Update(func(profile *bootstrap.Profile) error {
		if !profile.SetupComplete {
			return fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
		}
		if profile.PasswordHash != initial.PasswordHash {
			// The password changed while the new hash was being computed.
			// Proceed only if the supplied current password still matches.
			if profile.PasswordHash == "" || !crypto.VerifyPassword(profile.PasswordHash, current) {
				return fmt.Errorf("%w: invalid current password", domain.ErrUnauthorized)
			}
		}
		profile.PasswordHash = newHash
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrUnauthorized) || errors.Is(err, domain.ErrConflict) {
			return err
		}
		return fmt.Errorf("auth: save profile: %w", err)
	}

	if err := s.revokeWebSessionsExcept(ctx, session.ID); err != nil {
		return err
	}
	now := s.currentTime()
	return s.refreshFreshWindow(ctx, session, now.Add(s.freshWindow))
}

// Reauth verifies the owner password and starts a fresh-auth window on the
// current web session.
func (s *Service) Reauth(ctx context.Context, session *domain.Session, password string) error {
	if err := s.requireSessionKind(session, sessionKindWeb); err != nil {
		return err
	}
	profile, err := s.loadInitializedProfile()
	if err != nil {
		return err
	}
	if profile.PasswordHash == "" || !crypto.VerifyPassword(profile.PasswordHash, password) {
		return fmt.Errorf("%w: invalid credentials", domain.ErrUnauthorized)
	}
	now := s.currentTime()
	return s.refreshFreshWindow(ctx, session, now.Add(s.freshWindow))
}

func (s *Service) refreshFreshWindow(ctx context.Context, session *domain.Session, until time.Time) error {
	repo := s.sessionsRepo()
	if repo == nil {
		return fmt.Errorf("%w: session store unavailable", domain.ErrUnavailable)
	}
	stored, err := repo.GetSession(ctx, session.ID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
		}
		return fmt.Errorf("auth: load session: %w", err)
	}
	if err := s.requireSessionKind(stored, sessionKindWeb); err != nil {
		return err
	}
	stored.FreshUntil = until
	if err := repo.UpdateSession(ctx, stored); err != nil {
		return fmt.Errorf("auth: update session: %w", err)
	}
	session.FreshUntil = until
	return nil
}

func (s *Service) revokeWebSessionsExcept(ctx context.Context, exceptID string) error {
	repo := s.sessionsRepo()
	if repo == nil {
		return fmt.Errorf("%w: session store unavailable", domain.ErrUnavailable)
	}
	sessions, err := repo.ListSessions(ctx)
	if err != nil {
		return fmt.Errorf("auth: list sessions: %w", err)
	}
	now := s.currentTime()
	for i := range sessions {
		sess := sessions[i]
		if sess.Kind != sessionKindWeb || sess.ID == exceptID || !sess.RevokedAt.IsZero() {
			continue
		}
		sess.RevokedAt = now
		if err := repo.UpdateSession(ctx, &sess); err != nil {
			return fmt.Errorf("auth: revoke session: %w", err)
		}
	}
	return nil
}
