package auth

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
)

// UnlockRecovery verifies the independent recovery credential and creates a
// short-lived recovery session. Attempts are rate-limited per IP and globally;
// success resets both limiters. The raw session token is returned once.
func (s *Service) UnlockRecovery(ctx context.Context, credential, ip string) (string, error) {
	if s == nil || s.bs == nil {
		return "", fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	profile, err := s.loadInitializedProfile()
	if err != nil {
		return "", err
	}
	if profile.RecoveryHash == "" {
		return "", fmt.Errorf("%w: recovery credential is not configured", domain.ErrForbidden)
	}
	ipKey := normalizeIPKey(ip)
	if retry, ok := s.recoveryIP.allow(ipKey); !ok {
		return "", &RateLimitError{RetryAfter: retry}
	}
	if retry, ok := s.recoveryGlobal.allow(globalLimiterKey); !ok {
		return "", &RateLimitError{RetryAfter: retry}
	}
	if !crypto.VerifyPassword(profile.RecoveryHash, strings.TrimSpace(credential)) {
		s.recoveryIP.recordFailure(ipKey)
		s.recoveryGlobal.recordFailure(globalLimiterKey)
		return "", fmt.Errorf("%w: invalid recovery credential", domain.ErrUnauthorized)
	}
	s.recoveryIP.reset(ipKey)
	s.recoveryGlobal.reset(globalLimiterKey)

	now := s.currentTime()
	rawToken, sess := buildSession(sessionKindRecovery, now, now.Add(s.recoverySessionTTL), "")
	if err := s.createSession(ctx, sess); err != nil {
		return "", err
	}
	return rawToken, nil
}

// RecoverySession validates a raw recovery session token and rejects web,
// setup, revoked and expired tokens.
func (s *Service) RecoverySession(ctx context.Context, rawToken string) (*domain.Session, error) {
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
	if err := s.requireSessionKind(sess, sessionKindRecovery); err != nil {
		return nil, err
	}
	return sess, nil
}

// RenewRecoveryCredential verifies the owner's current password (fresh
// re-authentication) and replaces the profile's recovery verification hash.
// The new raw recovery credential is returned once; the previous credential
// stops working immediately after the profile save. The caller may be a web or
// recovery session.
func (s *Service) RenewRecoveryCredential(ctx context.Context, session *domain.Session, currentPassword string) (string, error) {
	if err := s.requireSessionKind(session, sessionKindWeb, sessionKindRecovery); err != nil {
		return "", err
	}
	initial, err := s.loadInitializedProfile()
	if err != nil {
		return "", err
	}
	if initial.PasswordHash == "" || !crypto.VerifyPassword(initial.PasswordHash, currentPassword) {
		return "", fmt.Errorf("%w: invalid credentials", domain.ErrUnauthorized)
	}
	credential, err := generateRecoveryCredential()
	if err != nil {
		return "", err
	}
	recoveryHash, err := crypto.HashPassword(credential)
	if err != nil {
		return "", fmt.Errorf("auth: hash recovery credential: %w", err)
	}

	_, err = s.bs.Update(func(profile *bootstrap.Profile) error {
		if !profile.SetupComplete {
			return fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
		}
		if profile.PasswordHash != initial.PasswordHash {
			// The password changed while the recovery hash was being computed.
			// Re-verify against the latest hash before writing.
			if profile.PasswordHash == "" || !crypto.VerifyPassword(profile.PasswordHash, currentPassword) {
				return fmt.Errorf("%w: invalid credentials", domain.ErrUnauthorized)
			}
		}
		profile.RecoveryHash = recoveryHash
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrUnauthorized) || errors.Is(err, domain.ErrConflict) {
			return "", err
		}
		return "", fmt.Errorf("auth: save profile: %w", err)
	}
	return credential, nil
}

// RevokeAllSessions revokes every session except exceptID (empty revokes all).
// Pending setup wizard entries for revoked sessions are discarded as well.
// It is used by logout-all and maintenance flows.
func (s *Service) RevokeAllSessions(ctx context.Context, exceptID string) error {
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
		if sess.ID == exceptID || !sess.RevokedAt.IsZero() {
			continue
		}
		sess.RevokedAt = now
		if err := repo.UpdateSession(ctx, &sess); err != nil {
			return fmt.Errorf("auth: revoke session: %w", err)
		}
	}
	s.pendingMu.Lock()
	for id := range s.pending {
		if id != exceptID {
			delete(s.pending, id)
		}
	}
	s.pendingMu.Unlock()
	return nil
}
