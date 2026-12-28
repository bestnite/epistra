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

func (s *Service) beginVerify(ip string) (*attemptReservation, error) {
	key := normalizeIPKey(ip)
	return reserveAttempts(s.verifyIP, s.verifyGlobal, key)
}

func (s *Service) finishVerify(reservation *attemptReservation, err error) {
	outcome := attemptNeutral
	switch {
	case err == nil:
		outcome = attemptSuccess
	case errors.Is(err, domain.ErrUnauthorized):
		outcome = attemptFailure
	}
	reservation.finish(outcome)
}

// ReauthLimited is Reauth with per-IP and global rate limiting on wrong
// passwords.
func (s *Service) ReauthLimited(ctx context.Context, session *domain.Session, password, ip string) error {
	reservation, err := s.beginVerify(ip)
	if err != nil {
		return err
	}
	err = s.Reauth(ctx, session, password)
	s.finishVerify(reservation, err)
	return err
}

// ChangePasswordLimited is ChangePassword with rate limiting on wrong current
// passwords; validation failures for the new password do not consume attempts.
func (s *Service) ChangePasswordLimited(ctx context.Context, session *domain.Session, current, next, ip string) error {
	reservation, err := s.beginVerify(ip)
	if err != nil {
		return err
	}
	err = s.ChangePassword(ctx, session, current, next)
	s.finishVerify(reservation, err)
	return err
}

// RenewRecoveryCredentialLimited is RenewRecoveryCredential with rate limiting
// on wrong current passwords.
func (s *Service) RenewRecoveryCredentialLimited(ctx context.Context, session *domain.Session, current, ip string) (string, error) {
	reservation, err := s.beginVerify(ip)
	if err != nil {
		return "", err
	}
	credential, err := s.RenewRecoveryCredential(ctx, session, current)
	s.finishVerify(reservation, err)
	return credential, err
}
