package auth

import (
	"context"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/hotp"
	"github.com/pquerna/otp/totp"

	"mail/internal/bootstrap"
	"mail/internal/domain"
)

const (
	TOTPSecretAAD    = "profile:totp-secret"
	totpSecretAAD    = TOTPSecretAAD
	totpIssuer       = "Mail"
	totpAccountName  = "owner"
	totpPeriod       = 30
	totpSkew         = 1
	totpSecretSize   = 20
	totpCodeLength   = 6
	minTOTPSecretLen = 10
	maxTOTPSecretLen = 64
)

var (
	// ErrTOTPRequired is returned by LoginWithTOTP when the password matched
	// but the profile has TOTP enabled and no code was supplied.
	ErrTOTPRequired = errors.New("totp required")
	// ErrTOTPInvalid is returned when a TOTP code does not match any accepted
	// time step or has already been used.
	ErrTOTPInvalid = errors.New("invalid totp code")
)

// PasskeyInfo is the non-secret public view of one registered passkey.
type PasskeyInfo struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

// AuthMethods reports whether TOTP is enabled and how many passkeys are
// registered. It returns zero values with a nil error before setup completes so
// the public session endpoint can always include the block.
func (s *Service) AuthMethods(ctx context.Context) (bool, int, error) {
	if err := ctx.Err(); err != nil {
		return false, 0, err
	}
	if s == nil || s.bs == nil {
		return false, 0, fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	profile, err := s.bs.Load()
	if err != nil {
		if errors.Is(err, bootstrap.ErrNotInitialized) {
			return false, 0, nil
		}
		return false, 0, fmt.Errorf("auth: load profile: %w", err)
	}
	if profile == nil || !profile.SetupComplete {
		return false, 0, nil
	}
	return profile.TOTPEnabled, len(profile.Passkeys), nil
}

// MFAStatus returns the TOTP state and the registered passkeys without any
// credential material.
func (s *Service) MFAStatus(ctx context.Context) (bool, []PasskeyInfo, error) {
	if err := ctx.Err(); err != nil {
		return false, nil, err
	}
	profile, err := s.loadInitializedProfile()
	if err != nil {
		return false, nil, err
	}
	out := make([]PasskeyInfo, 0, len(profile.Passkeys))
	for i := range profile.Passkeys {
		rec := profile.Passkeys[i]
		info := PasskeyInfo{
			ID:        rec.ID,
			Name:      rec.Name,
			CreatedAt: rec.CreatedAt.UTC(),
		}
		if rec.LastUsedAt != nil && !rec.LastUsedAt.IsZero() {
			t := rec.LastUsedAt.UTC()
			info.LastUsedAt = &t
		}
		out = append(out, info)
	}
	return profile.TOTPEnabled, out, nil
}

// SetupTOTP generates a new TOTP secret and otpauth URI for the owner account.
// The secret is returned once and is not persisted until EnableTOTP verifies a
// code generated from it.
func (s *Service) SetupTOTP(ctx context.Context, session *domain.Session) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if err := s.requireSessionKind(session, sessionKindWeb); err != nil {
		return "", "", err
	}
	profile, err := s.loadInitializedProfile()
	if err != nil {
		return "", "", err
	}
	if profile.TOTPEnabled {
		return "", "", fmt.Errorf("%w: two-factor authentication is already enabled", domain.ErrConflict)
	}
	key, err := totp.Generate(totp.GenerateOpts{
		Issuer:      totpIssuer,
		AccountName: totpAccountName,
		Period:      totpPeriod,
		SecretSize:  totpSecretSize,
		Digits:      otp.DigitsSix,
		Algorithm:   otp.AlgorithmSHA1,
	})
	if err != nil {
		return "", "", fmt.Errorf("auth: generate totp secret: %w", err)
	}
	return key.Secret(), key.URL(), nil
}

// EnableTOTP verifies code against secret, encrypts the secret with the
// installation master key and enables TOTP in the bootstrap profile.
func (s *Service) EnableTOTP(ctx context.Context, session *domain.Session, secret, code string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.requireSessionKind(session, sessionKindWeb); err != nil {
		return err
	}
	if s.cipher == nil {
		return fmt.Errorf("%w: encryption is unavailable", domain.ErrUnavailable)
	}
	normalizedSecret, err := normalizeTOTPSecret(secret)
	if err != nil {
		return domain.WrapField("secret", "totp secret is invalid")
	}
	if _, ok := matchTOTPStep(normalizedSecret, code, s.currentTime()); !ok {
		return ErrTOTPInvalid
	}
	sealed, err := s.cipher.Seal([]byte(normalizedSecret), totpSecretAAD)
	if err != nil {
		return fmt.Errorf("auth: encrypt totp secret: %w", err)
	}
	_, err = s.bs.Update(func(profile *bootstrap.Profile) error {
		if !profile.SetupComplete {
			return fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
		}
		if profile.TOTPEnabled {
			return fmt.Errorf("%w: two-factor authentication is already enabled", domain.ErrConflict)
		}
		profile.TOTPEnabled = true
		profile.TOTPSecretCipher = sealed
		profile.TOTPLastUsedStep = 0
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return err
		}
		return fmt.Errorf("auth: save profile: %w", err)
	}
	return nil
}

// DisableTOTP removes the encrypted TOTP secret, disables TOTP and resets the
// replay high-water mark. It is idempotent when TOTP is already disabled.
func (s *Service) DisableTOTP(ctx context.Context, session *domain.Session) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.requireSessionKind(session, sessionKindWeb); err != nil {
		return err
	}
	_, err := s.bs.Update(func(profile *bootstrap.Profile) error {
		if !profile.SetupComplete {
			return fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
		}
		profile.TOTPEnabled = false
		profile.TOTPSecretCipher = ""
		profile.TOTPLastUsedStep = 0
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return err
		}
		return fmt.Errorf("auth: save profile: %w", err)
	}
	return nil
}

func (s *Service) openTOTPSecret(profile *bootstrap.Profile) (string, error) {
	if s.cipher == nil {
		return "", fmt.Errorf("%w: encryption is unavailable", domain.ErrUnavailable)
	}
	if profile == nil || profile.TOTPSecretCipher == "" {
		return "", fmt.Errorf("%w: two-factor authentication is misconfigured", domain.ErrUnavailable)
	}
	raw, err := s.cipher.Open(profile.TOTPSecretCipher, totpSecretAAD)
	if err != nil {
		return "", fmt.Errorf("%w: two-factor authentication is misconfigured", domain.ErrUnavailable)
	}
	secret, err := normalizeTOTPSecret(string(raw))
	if err != nil {
		return "", fmt.Errorf("%w: two-factor authentication is misconfigured", domain.ErrUnavailable)
	}
	return secret, nil
}

// normalizeTOTPSecret accepts padded or unpadded base32 (case-insensitive,
// spaces and hyphens ignored) and returns the canonical uppercase unpadded
// form used for HMAC generation.
func normalizeTOTPSecret(secret string) (string, error) {
	s := strings.ToUpper(strings.TrimSpace(secret))
	s = strings.Map(func(r rune) rune {
		switch r {
		case ' ', '-', '\t', '\r', '\n':
			return -1
		}
		return r
	}, s)
	s = strings.TrimRight(s, "=")
	if s == "" || strings.ContainsAny(s, "=\r\n") {
		return "", errors.New("invalid base32 secret")
	}
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(s)
	if err != nil {
		return "", err
	}
	if len(raw) < minTOTPSecretLen || len(raw) > maxTOTPSecretLen {
		return "", errors.New("totp secret has an unsupported length")
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw), nil
}

func normalizeTOTPCode(code string) (string, bool) {
	var b strings.Builder
	for _, r := range code {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '\t' || r == '\r' || r == '\n':
			continue
		default:
			return "", false
		}
		if b.Len() > totpCodeLength {
			return "", false
		}
	}
	s := b.String()
	if len(s) != totpCodeLength {
		return "", false
	}
	return s, true
}

// matchTOTPStep returns the time step matched by code within the current
// window (current step and one step on either side). The candidates are tried
// from the highest step down so the replay high-water mark advances as far as
// possible. hotp.ValidateCustom compares the generated code in constant time.
func matchTOTPStep(secret, code string, now time.Time) (int64, bool) {
	normalized, ok := normalizeTOTPCode(code)
	if !ok {
		return 0, false
	}
	current := now.UTC().Unix() / totpPeriod
	opts := hotp.ValidateOpts{Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1}
	for _, step := range []int64{current + totpSkew, current, current - totpSkew} {
		if step < 0 {
			continue
		}
		valid, err := hotp.ValidateCustom(normalized, uint64(step), secret, opts)
		if err == nil && valid {
			return step, true
		}
	}
	return 0, false
}
