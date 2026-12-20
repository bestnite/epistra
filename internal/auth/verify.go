package auth

import (
	"context"
	"errors"

	"mail/internal/domain"
)

// Password-verification endpoints (reauth, password change and recovery
// credential renewal) verify the owner password outside Login. They share a
// dedicated per-IP and global limiter so a valid session cannot be used as an
// unthrottled password oracle.

func (s *Service) beginVerify(ip string) (string, error) {
	key := normalizeIPKey(ip)
	if retry, ok := s.verifyIP.allow(key); !ok {
		return key, &RateLimitError{RetryAfter: retry}
	}
	if retry, ok := s.verifyGlobal.allow(globalLimiterKey); !ok {
		return key, &RateLimitError{RetryAfter: retry}
	}
	return key, nil
}

func (s *Service) finishVerify(key string, err error) {
	if err == nil {
		s.verifyIP.reset(key)
		s.verifyGlobal.reset(globalLimiterKey)
		return
	}
	if errors.Is(err, domain.ErrUnauthorized) {
		s.verifyIP.recordFailure(key)
		s.verifyGlobal.recordFailure(globalLimiterKey)
	}
}

// ReauthLimited is Reauth with per-IP and global rate limiting on wrong
// passwords.
func (s *Service) ReauthLimited(ctx context.Context, session *domain.Session, password, ip string) error {
	key, err := s.beginVerify(ip)
	if err != nil {
		return err
	}
	err = s.Reauth(ctx, session, password)
	s.finishVerify(key, err)
	return err
}

// ChangePasswordLimited is ChangePassword with rate limiting on wrong current
// passwords; validation failures for the new password do not consume attempts.
func (s *Service) ChangePasswordLimited(ctx context.Context, session *domain.Session, current, next, ip string) error {
	key, err := s.beginVerify(ip)
	if err != nil {
		return err
	}
	err = s.ChangePassword(ctx, session, current, next)
	s.finishVerify(key, err)
	return err
}

// RenewRecoveryCredentialLimited is RenewRecoveryCredential with rate limiting
// on wrong current passwords.
func (s *Service) RenewRecoveryCredentialLimited(ctx context.Context, session *domain.Session, current, ip string) (string, error) {
	key, err := s.beginVerify(ip)
	if err != nil {
		return "", err
	}
	credential, err := s.RenewRecoveryCredential(ctx, session, current)
	s.finishVerify(key, err)
	return credential, err
}
