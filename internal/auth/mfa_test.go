package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/descope/virtualwebauthn"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/pquerna/otp/totp"

	"mail/internal/crypto"
	"mail/internal/domain"
)

func newMFAEnv(t *testing.T) *testEnv {
	t.Helper()
	e := newTestEnv(t)
	e.initProfile(testPassword)
	key, err := e.bs.MasterKey()
	if err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	cipher, err := crypto.NewCipher(key)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	e.svc.cipher = cipher
	e.svc.loginIP.configure(100, 15*time.Minute, 15*time.Second, 15*time.Minute)
	e.svc.loginGlobal.configure(100, 15*time.Minute, time.Minute, 30*time.Minute)
	return e
}

func wrongTOTPCode(t *testing.T, secret string, now time.Time) string {
	t.Helper()
	candidates := []string{"000000", "111111", "999999"}
	for _, candidate := range candidates {
		conflict := false
		for _, offset := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
			code, err := totp.GenerateCode(secret, now.Add(offset))
			if err != nil {
				t.Fatalf("GenerateCode: %v", err)
			}
			if code == candidate {
				conflict = true
				break
			}
		}
		if !conflict {
			return candidate
		}
	}
	t.Fatal("could not pick a wrong TOTP code")
	return ""
}

func TestTOTPEnrollmentLoginReplayAndDisable(t *testing.T) {
	ctx := context.Background()
	e := newMFAEnv(t)
	t0 := e.clock.Now()

	web, _, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if enabled, count, err := e.svc.AuthMethods(ctx); err != nil || enabled || count != 0 {
		t.Fatalf("initial AuthMethods = (%v, %d, %v), want (false, 0, nil)", enabled, count, err)
	}

	secret, uri, err := e.svc.SetupTOTP(ctx, web)
	if err != nil {
		t.Fatalf("SetupTOTP: %v", err)
	}
	if len(secret) < 16 {
		t.Fatalf("generated secret is too short: %q", secret)
	}
	if !strings.HasPrefix(uri, "otpauth://totp/Mail:owner?") ||
		!strings.Contains(uri, "secret="+secret) ||
		!strings.Contains(uri, "issuer=Mail") ||
		!strings.Contains(uri, "digits=6") ||
		!strings.Contains(uri, "period=30") ||
		!strings.Contains(uri, "algorithm=SHA1") {
		t.Fatalf("otpauth URI = %q", uri)
	}

	goodCode, err := totp.GenerateCode(secret, t0)
	if err != nil {
		t.Fatalf("GenerateCode: %v", err)
	}
	badCode := wrongTOTPCode(t, secret, t0)
	if err := e.svc.EnableTOTP(ctx, web, secret, badCode); !errors.Is(err, ErrTOTPInvalid) {
		t.Fatalf("EnableTOTP wrong code = %v, want ErrTOTPInvalid", err)
	}
	if err := e.svc.EnableTOTP(ctx, web, "not-base32!", goodCode); err == nil {
		t.Fatal("EnableTOTP accepted an invalid secret")
	}
	if err := e.svc.EnableTOTP(ctx, web, secret, goodCode); err != nil {
		t.Fatalf("EnableTOTP: %v", err)
	}
	if err := e.svc.EnableTOTP(ctx, web, secret, goodCode); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("EnableTOTP second call = %v, want ErrConflict", err)
	}

	profile, err := e.bs.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !profile.TOTPEnabled || profile.TOTPSecretCipher == "" {
		t.Fatalf("profile TOTP state = enabled=%v cipher=%q", profile.TOTPEnabled, profile.TOTPSecretCipher)
	}
	if strings.Contains(profile.TOTPSecretCipher, secret) {
		t.Fatal("TOTP secret stored in plaintext")
	}
	raw, err := e.svc.cipher.Open(profile.TOTPSecretCipher, totpSecretAAD)
	if err != nil || string(raw) != secret {
		t.Fatalf("decrypt stored TOTP secret = %q, %v", raw, err)
	}
	if _, _, err := e.svc.SetupTOTP(ctx, web); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("SetupTOTP while enabled = %v, want ErrConflict", err)
	}
	if enabled, count, err := e.svc.AuthMethods(ctx); err != nil || !enabled || count != 0 {
		t.Fatalf("AuthMethods = (%v, %d, %v), want (true, 0, nil)", enabled, count, err)
	}

	// Password-only login must demand a code once TOTP is enabled.
	if _, _, err := e.svc.Login(ctx, testPassword, "192.0.2.11", "UA"); !errors.Is(err, ErrTOTPRequired) {
		t.Fatalf("Login without code = %v, want ErrTOTPRequired", err)
	}
	if _, _, err := e.svc.LoginWithTOTP(ctx, testPassword, badCode, "192.0.2.11", "UA"); !errors.Is(err, ErrTOTPInvalid) {
		t.Fatalf("LoginWithTOTP wrong code = %v, want ErrTOTPInvalid", err)
	}
	// Wrong password must still be reported as unauthorized even with a code.
	_, _, wrongPasswordErr := e.svc.LoginWithTOTP(ctx, "wrong-password", goodCode, "192.0.2.11", "UA")
	if !errors.Is(wrongPasswordErr, domain.ErrUnauthorized) {
		t.Fatalf("LoginWithTOTP wrong password = %v, want unauthorized", wrongPasswordErr)
	}
	if errorContainsAny(wrongPasswordErr, secret, goodCode, testPassword) {
		t.Fatalf("TOTP login error leaked secret material: %v", wrongPasswordErr)
	}

	loginCode, err := totp.GenerateCode(secret, t0)
	if err != nil {
		t.Fatalf("GenerateCode login: %v", err)
	}
	sess, rawToken, err := e.svc.LoginWithTOTP(ctx, testPassword, loginCode, "192.0.2.11", "UA")
	if err != nil || sess == nil || rawToken == "" {
		t.Fatalf("LoginWithTOTP valid = (%v, %q, %v)", sess, rawToken, err)
	}
	if _, err := e.svc.Authenticate(ctx, rawToken); err != nil {
		t.Fatalf("Authenticate after TOTP login: %v", err)
	}
	// The same time-step code cannot be replayed.
	if _, _, err := e.svc.LoginWithTOTP(ctx, testPassword, loginCode, "192.0.2.11", "UA"); !errors.Is(err, ErrTOTPInvalid) {
		t.Fatalf("replayed TOTP code = %v, want ErrTOTPInvalid", err)
	}
	// A code for the next step is accepted within the skew window and then
	// also cannot be replayed.
	nextCode, err := totp.GenerateCode(secret, t0.Add(30*time.Second))
	if err != nil {
		t.Fatalf("GenerateCode next: %v", err)
	}
	if _, _, err := e.svc.LoginWithTOTP(ctx, testPassword, nextCode, "192.0.2.11", "UA"); err != nil {
		t.Fatalf("LoginWithTOTP next-step code: %v", err)
	}
	if _, _, err := e.svc.LoginWithTOTP(ctx, testPassword, nextCode, "192.0.2.11", "UA"); !errors.Is(err, ErrTOTPInvalid) {
		t.Fatalf("replayed next-step code = %v, want ErrTOTPInvalid", err)
	}

	// Disable clears the secret and replay state; password-only login works.
	if err := e.svc.DisableTOTP(ctx, web); err != nil {
		t.Fatalf("DisableTOTP: %v", err)
	}
	profile, err = e.bs.Load()
	if err != nil {
		t.Fatalf("Load after disable: %v", err)
	}
	if profile.TOTPEnabled || profile.TOTPSecretCipher != "" || profile.TOTPLastUsedStep != 0 {
		t.Fatalf("profile after disable = %+v", profile)
	}
	if _, _, err := e.svc.Login(ctx, testPassword, "192.0.2.12", "UA"); err != nil {
		t.Fatalf("password-only login after disable: %v", err)
	}
	if enabled, _, err := e.svc.AuthMethods(ctx); err != nil || enabled {
		t.Fatalf("AuthMethods after disable = (%v, %v)", enabled, err)
	}
	// Management methods reject non-web or missing sessions.
	if _, _, err := e.svc.SetupTOTP(ctx, nil); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("SetupTOTP nil session = %v, want unauthorized", err)
	}
	if err := e.svc.EnableTOTP(ctx, nil, secret, goodCode); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("EnableTOTP nil session = %v, want unauthorized", err)
	}
	if err := e.svc.DisableTOTP(ctx, nil); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("DisableTOTP nil session = %v, want unauthorized", err)
	}
}

func TestPasskeyRegistrationLoginReplayCloneAndDelete(t *testing.T) {
	ctx := context.Background()
	e := newMFAEnv(t)
	rp := virtualwebauthn.RelyingParty{Name: "Mail", ID: "mail.example.test", Origin: "https://mail.example.test"}

	web, _, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if _, _, err := e.svc.BeginPasskeyLogin(ctx, "192.0.2.10"); !errors.Is(err, ErrPasskeyUnavailable) {
		t.Fatalf("BeginPasskeyLogin before registration = %v, want ErrPasskeyUnavailable", err)
	}

	// Registration.
	authenticator := virtualwebauthn.NewAuthenticator()
	cred := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)
	challengeID, options, err := e.svc.BeginPasskeyRegistration(ctx, web, "  Laptop  ")
	if err != nil {
		t.Fatalf("BeginPasskeyRegistration: %v", err)
	}
	parsedAttestation, err := virtualwebauthn.ParseAttestationOptions(string(options))
	if err != nil {
		t.Fatalf("ParseAttestationOptions: %v", err)
	}
	if parsedAttestation.RelyingPartyID != "mail.example.test" || parsedAttestation.RelyingPartyName != "Mail" {
		t.Fatalf("attestation RP = %+v", parsedAttestation)
	}
	if parsedAttestation.UserID != "owner" || parsedAttestation.UserName != "owner" || parsedAttestation.UserDisplayName != "Owner" {
		t.Fatalf("attestation user = %+v", parsedAttestation)
	}
	if len(parsedAttestation.ExcludeCredentials) != 0 {
		t.Fatalf("unexpected exclusions: %v", parsedAttestation.ExcludeCredentials)
	}
	attestationResponse := virtualwebauthn.CreateAttestationResponse(rp, authenticator, cred, *parsedAttestation)
	info, err := e.svc.FinishPasskeyRegistration(ctx, web, challengeID, attestationResponse)
	if err != nil {
		t.Fatalf("FinishPasskeyRegistration: %v", err)
	}
	if info.ID == "" || info.Name != "Laptop" || info.CreatedAt.IsZero() {
		t.Fatalf("passkey info = %+v", info)
	}
	if info.LastUsedAt != nil {
		t.Fatalf("new passkey has lastUsedAt: %v", info.LastUsedAt)
	}
	if _, err := e.svc.FinishPasskeyRegistration(ctx, web, challengeID, attestationResponse); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("replayed registration challenge = %v, want ErrInvalid", err)
	}

	// A second registration excludes the first credential and defaults the name.
	cred2 := virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)
	challengeID2, options2, err := e.svc.BeginPasskeyRegistration(ctx, web, "")
	if err != nil {
		t.Fatalf("BeginPasskeyRegistration second: %v", err)
	}
	parsedAttestation2, err := virtualwebauthn.ParseAttestationOptions(string(options2))
	if err != nil {
		t.Fatalf("ParseAttestationOptions second: %v", err)
	}
	wantExcluded := base64.RawURLEncoding.EncodeToString(cred.ID)
	if len(parsedAttestation2.ExcludeCredentials) != 1 || parsedAttestation2.ExcludeCredentials[0] != wantExcluded {
		t.Fatalf("excludeCredentials = %v, want [%s]", parsedAttestation2.ExcludeCredentials, wantExcluded)
	}
	attestationResponse2 := virtualwebauthn.CreateAttestationResponse(rp, authenticator, cred2, *parsedAttestation2)
	info2, err := e.svc.FinishPasskeyRegistration(ctx, web, challengeID2, attestationResponse2)
	if err != nil {
		t.Fatalf("FinishPasskeyRegistration second: %v", err)
	}
	if info2.Name != defaultPasskeyName {
		t.Fatalf("default passkey name = %q, want %q", info2.Name, defaultPasskeyName)
	}
	if info2.ID == info.ID {
		t.Fatal("second passkey reused the first credential id")
	}
	if _, count, err := e.svc.AuthMethods(ctx); err != nil || count != 2 {
		t.Fatalf("AuthMethods passkey count = %d, %v; want 2", count, err)
	}
	if _, list, err := e.svc.MFAStatus(ctx); err != nil || len(list) != 2 || list[0].Name != "Laptop" || list[1].Name != defaultPasskeyName {
		t.Fatalf("MFAStatus = %+v, %v", list, err)
	}

	// Login with the first passkey.
	authenticator.Options.UserHandle = []byte("owner")
	authenticator.AddCredential(cred)
	authenticator.AddCredential(cred2)
	loginChallenge, loginOptions, err := e.svc.BeginPasskeyLogin(ctx, "192.0.2.20")
	if err != nil {
		t.Fatalf("BeginPasskeyLogin: %v", err)
	}
	parsedAssertion, err := virtualwebauthn.ParseAssertionOptions(string(loginOptions))
	if err != nil {
		t.Fatalf("ParseAssertionOptions: %v", err)
	}
	if parsedAssertion.RelyingPartyID != "mail.example.test" || len(parsedAssertion.AllowCredentials) != 2 {
		t.Fatalf("assertion options = %+v", parsedAssertion)
	}
	assertionResponse := virtualwebauthn.CreateAssertionResponse(rp, authenticator, cred, *parsedAssertion)
	sess, rawToken, err := e.svc.FinishPasskeyLogin(ctx, loginChallenge, assertionResponse, "192.0.2.20", "UA")
	if err != nil || sess == nil || rawToken == "" {
		t.Fatalf("FinishPasskeyLogin = (%v, %q, %v)", sess, rawToken, err)
	}
	authSess, err := e.svc.Authenticate(ctx, rawToken)
	if err != nil || authSess.ID != sess.ID || authSess.Kind != sessionKindWeb {
		t.Fatalf("Authenticate passkey session = %+v, %v", authSess, err)
	}
	if !sess.FreshUntil.IsZero() {
		t.Fatalf("passkey login unexpectedly set fresh window: %v", sess.FreshUntil)
	}
	if _, _, err := e.svc.FinishPasskeyLogin(ctx, loginChallenge, assertionResponse, "192.0.2.20", "UA"); !errors.Is(err, ErrPasskeyFailed) {
		t.Fatalf("replayed login challenge = %v, want ErrPasskeyFailed", err)
	}
	profile, err := e.bs.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if profile.Passkeys[0].LastUsedAt == nil || profile.Passkeys[0].LastUsedAt.IsZero() {
		t.Fatal("passkey lastUsedAt was not persisted")
	}
	if profile.Passkeys[1].LastUsedAt != nil {
		t.Fatal("unused passkey received lastUsedAt")
	}

	// The second registered passkey can also complete a login.
	secondChallenge, secondOptions, err := e.svc.BeginPasskeyLogin(ctx, "192.0.2.20")
	if err != nil {
		t.Fatalf("BeginPasskeyLogin second passkey: %v", err)
	}
	parsedSecond, err := virtualwebauthn.ParseAssertionOptions(string(secondOptions))
	if err != nil {
		t.Fatalf("ParseAssertionOptions second: %v", err)
	}
	secondResponse := virtualwebauthn.CreateAssertionResponse(rp, authenticator, cred2, *parsedSecond)
	if _, _, err := e.svc.FinishPasskeyLogin(ctx, secondChallenge, secondResponse, "192.0.2.20", "UA"); err != nil {
		t.Fatalf("FinishPasskeyLogin second passkey: %v", err)
	}

	// Sign counter advance persists; a non-advancing counter is rejected as a
	// possible clone and leaves the stored record unchanged.
	cred.Counter = 1
	loginChallenge, loginOptions, err = e.svc.BeginPasskeyLogin(ctx, "192.0.2.20")
	if err != nil {
		t.Fatalf("BeginPasskeyLogin counter advance: %v", err)
	}
	parsedAssertion, err = virtualwebauthn.ParseAssertionOptions(string(loginOptions))
	if err != nil {
		t.Fatalf("ParseAssertionOptions counter advance: %v", err)
	}
	assertionResponse = virtualwebauthn.CreateAssertionResponse(rp, authenticator, cred, *parsedAssertion)
	if _, _, err := e.svc.FinishPasskeyLogin(ctx, loginChallenge, assertionResponse, "192.0.2.20", "UA"); err != nil {
		t.Fatalf("FinishPasskeyLogin counter=1: %v", err)
	}
	profile, err = e.bs.Load()
	if err != nil {
		t.Fatalf("Load after counter advance: %v", err)
	}
	var stored webauthn.Credential
	if err := json.Unmarshal(profile.Passkeys[0].Credential, &stored); err != nil {
		t.Fatalf("decode stored credential: %v", err)
	}
	if stored.Authenticator.SignCount != 1 {
		t.Fatalf("stored signCount = %d, want 1", stored.Authenticator.SignCount)
	}
	usedBefore := *profile.Passkeys[0].LastUsedAt

	loginChallenge, loginOptions, err = e.svc.BeginPasskeyLogin(ctx, "192.0.2.20")
	if err != nil {
		t.Fatalf("BeginPasskeyLogin clone: %v", err)
	}
	parsedAssertion, err = virtualwebauthn.ParseAssertionOptions(string(loginOptions))
	if err != nil {
		t.Fatalf("ParseAssertionOptions clone: %v", err)
	}
	assertionResponse = virtualwebauthn.CreateAssertionResponse(rp, authenticator, cred, *parsedAssertion)
	if _, _, err := e.svc.FinishPasskeyLogin(ctx, loginChallenge, assertionResponse, "192.0.2.20", "UA"); !errors.Is(err, ErrPasskeyFailed) {
		t.Fatalf("clone-warning login = %v, want ErrPasskeyFailed", err)
	}
	profile, err = e.bs.Load()
	if err != nil {
		t.Fatalf("Load after clone rejection: %v", err)
	}
	if profile.Passkeys[0].LastUsedAt == nil || !profile.Passkeys[0].LastUsedAt.Equal(usedBefore) {
		t.Fatal("rejected clone login modified lastUsedAt")
	}

	// Expired challenges are rejected.
	loginChallenge, loginOptions, err = e.svc.BeginPasskeyLogin(ctx, "192.0.2.20")
	if err != nil {
		t.Fatalf("BeginPasskeyLogin expiry: %v", err)
	}
	parsedAssertion, err = virtualwebauthn.ParseAssertionOptions(string(loginOptions))
	if err != nil {
		t.Fatalf("ParseAssertionOptions expiry: %v", err)
	}
	assertionResponse = virtualwebauthn.CreateAssertionResponse(rp, authenticator, cred, *parsedAssertion)
	e.clock.Advance(6 * time.Minute)
	if _, _, err := e.svc.FinishPasskeyLogin(ctx, loginChallenge, assertionResponse, "192.0.2.20", "UA"); !errors.Is(err, ErrPasskeyFailed) {
		t.Fatalf("expired login challenge = %v, want ErrPasskeyFailed", err)
	}
	e.clock.Advance(-6 * time.Minute)

	// Deletion.
	if err := e.svc.DeletePasskey(ctx, web, "pk_unknown"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DeletePasskey unknown = %v, want ErrNotFound", err)
	}
	if err := e.svc.DeletePasskey(ctx, web, info2.ID); err != nil {
		t.Fatalf("DeletePasskey second: %v", err)
	}
	if _, count, err := e.svc.AuthMethods(ctx); err != nil || count != 1 {
		t.Fatalf("passkey count after delete = %d, %v", count, err)
	}
	if err := e.svc.DeletePasskey(ctx, web, info.ID); err != nil {
		t.Fatalf("DeletePasskey first: %v", err)
	}
	if err := e.svc.DeletePasskey(ctx, web, info.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("DeletePasskey already removed = %v, want ErrNotFound", err)
	}
	if _, _, err := e.svc.BeginPasskeyLogin(ctx, "192.0.2.20"); !errors.Is(err, ErrPasskeyUnavailable) {
		t.Fatalf("BeginPasskeyLogin after delete = %v, want ErrPasskeyUnavailable", err)
	}
	// Non-web session is rejected for management operations.
	if _, _, err := e.svc.BeginPasskeyRegistration(ctx, nil, "x"); err == nil {
		t.Fatal("BeginPasskeyRegistration accepted a nil session")
	}
	if err := e.svc.DeletePasskey(ctx, nil, info.ID); err == nil {
		t.Fatal("DeletePasskey accepted a nil session")
	}
}

func TestPasskeyInvalidPublicBaseURL(t *testing.T) {
	ctx := context.Background()
	e := newMFAEnv(t)
	profile, err := e.bs.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	profile.PublicBaseURL = ""
	if err := e.bs.Save(profile); err != nil {
		t.Fatalf("Save: %v", err)
	}
	web, _, err := e.svc.Login(ctx, testPassword, "192.0.2.10", "UA")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if _, _, err := e.svc.BeginPasskeyRegistration(ctx, web, "Laptop"); err == nil {
		t.Fatal("BeginPasskeyRegistration succeeded without a public base URL")
	}
}
