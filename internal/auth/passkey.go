package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"mail/internal/bootstrap"
	"mail/internal/domain"
)

const (
	webAuthnRPDisplayName   = "Mail"
	webAuthnUserID          = "owner"
	webAuthnUserName        = "owner"
	webAuthnUserDisplayName = "Owner"

	passkeyChallengeTTL          = 5 * time.Minute
	maxPendingPasskeyChallenges  = 1024
	defaultPasskeyName           = "Passkey"
	maxPasskeyNameRunes          = 100
	passkeyChallengeKindRegister = "register"
	passkeyChallengeKindLogin    = "login"
)

var (
	// ErrPasskeyUnavailable is returned when passkey login is requested but no
	// passkey is registered.
	ErrPasskeyUnavailable = errors.New("passkey unavailable")
	// ErrPasskeyFailed is returned for any invalid passkey ceremony response.
	// The concrete verification error is intentionally not exposed by the API.
	ErrPasskeyFailed = errors.New("passkey authentication failed")
)

type passkeyChallenge struct {
	kind      string
	sessionID string
	name      string
	ceremony  *webauthn.SessionData
	createdAt time.Time
	expiresAt time.Time
}

// ownerUser adapts the single fixed owner account to webauthn.User. The user
// ID is a stable opaque handle shared by every registered passkey.
type ownerUser struct {
	credentials []webauthn.Credential
}

func (u ownerUser) WebAuthnID() []byte { return []byte(webAuthnUserID) }

func (u ownerUser) WebAuthnName() string { return webAuthnUserName }

func (u ownerUser) WebAuthnDisplayName() string { return webAuthnUserDisplayName }

func (u ownerUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

// webauthnForProfile derives the relying party configuration from the
// configured public base URL: RPID is its hostname and the only accepted origin
// is scheme://host[:port].
func (s *Service) webauthnForProfile(profile *bootstrap.Profile) (*webauthn.WebAuthn, error) {
	if profile == nil {
		return nil, fmt.Errorf("%w: profile is unavailable", domain.ErrUnavailable)
	}
	raw := strings.TrimSpace(profile.PublicBaseURL)
	if raw == "" {
		return nil, domain.WrapField("publicBaseUrl", "public base URL is required for passkeys")
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" || u.Hostname() == "" {
		return nil, domain.WrapField("publicBaseUrl", "public base URL is not valid for passkeys")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, domain.WrapField("publicBaseUrl", "public base URL must use http or https")
	}
	if u.User != nil {
		return nil, domain.WrapField("publicBaseUrl", "public base URL must not contain user information")
	}
	hostname := strings.ToLower(u.Hostname())
	originHost := hostname
	if port := u.Port(); port != "" && !((scheme == "https" && port == "443") || (scheme == "http" && port == "80")) {
		originHost = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		originHost = "[" + hostname + "]"
	}
	origin := scheme + "://" + originHost
	cfg := &webauthn.Config{
		RPDisplayName:         webAuthnRPDisplayName,
		RPID:                  hostname,
		RPOrigins:             []string{origin},
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementPreferred,
			UserVerification: protocol.VerificationPreferred,
		},
	}
	webAuthn, err := webauthn.New(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: passkey configuration is invalid", domain.ErrUnavailable)
	}
	return webAuthn, nil
}

func decodePasskeyCredentials(records []bootstrap.PasskeyRecord) ([]webauthn.Credential, error) {
	creds := make([]webauthn.Credential, 0, len(records))
	for i := range records {
		rec := records[i]
		if len(rec.Credential) == 0 {
			return nil, fmt.Errorf("auth: passkey %q has no credential", rec.ID)
		}
		var cred webauthn.Credential
		if err := json.Unmarshal(rec.Credential, &cred); err != nil {
			return nil, fmt.Errorf("auth: decode passkey %q: %w", rec.ID, err)
		}
		creds = append(creds, cred)
	}
	return creds, nil
}

func normalizePasskeyName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return defaultPasskeyName, nil
	}
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxPasskeyNameRunes {
		return "", domain.WrapField("name", "passkey name must be at most 100 characters")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", domain.WrapField("name", "passkey name must not contain control characters")
		}
	}
	return name, nil
}

func (s *Service) purgeChallengesLocked(now time.Time) {
	for id, state := range s.challenges {
		if state == nil || !now.Before(state.expiresAt) {
			delete(s.challenges, id)
		}
	}
}

func (s *Service) evictOldestChallengeLocked() {
	oldestID := ""
	var oldest time.Time
	for id, state := range s.challenges {
		if state == nil {
			delete(s.challenges, id)
			continue
		}
		if oldestID == "" || state.createdAt.Before(oldest) {
			oldestID = id
			oldest = state.createdAt
		}
	}
	if oldestID != "" {
		delete(s.challenges, oldestID)
	}
}

// storeChallenge keeps a one-time ceremony state in memory under a fresh
// random challenge id, dropping expired entries first.
func (s *Service) storeChallenge(state *passkeyChallenge) (string, error) {
	if state == nil || state.ceremony == nil {
		return "", errors.New("auth: empty passkey challenge")
	}
	now := s.currentTime()
	state.createdAt = now
	state.expiresAt = now.Add(passkeyChallengeTTL)
	id := domain.RandomToken(24)

	s.challengeMu.Lock()
	defer s.challengeMu.Unlock()
	if s.challenges == nil {
		s.challenges = make(map[string]*passkeyChallenge)
	}
	s.purgeChallengesLocked(now)
	if len(s.challenges) >= maxPendingPasskeyChallenges {
		s.evictOldestChallengeLocked()
	}
	s.challenges[id] = state
	return id, nil
}

// consumeChallenge returns and removes the challenge matching id and kind.
// Missing, expired and already consumed challenges return false.
func (s *Service) consumeChallenge(id, kind string) (*passkeyChallenge, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, false
	}
	now := s.currentTime()
	s.challengeMu.Lock()
	defer s.challengeMu.Unlock()
	s.purgeChallengesLocked(now)
	state, ok := s.challenges[id]
	if !ok || state == nil || state.kind != kind || !now.Before(state.expiresAt) {
		return nil, false
	}
	delete(s.challenges, id)
	return state, true
}

// BeginPasskeyRegistration starts a WebAuthn registration ceremony bound to
// the authenticated web session and stores the challenge in memory.
func (s *Service) BeginPasskeyRegistration(ctx context.Context, session *domain.Session, name string) (string, json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if err := s.requireSessionKind(session, sessionKindWeb); err != nil {
		return "", nil, err
	}
	normalized, err := normalizePasskeyName(name)
	if err != nil {
		return "", nil, err
	}
	profile, err := s.loadInitializedProfile()
	if err != nil {
		return "", nil, err
	}
	webAuthn, err := s.webauthnForProfile(profile)
	if err != nil {
		return "", nil, err
	}
	creds, err := decodePasskeyCredentials(profile.Passkeys)
	if err != nil {
		return "", nil, err
	}
	user := ownerUser{credentials: creds}
	var opts []webauthn.RegistrationOption
	if len(creds) > 0 {
		opts = append(opts, webauthn.WithExclusions(webauthn.Credentials(creds).CredentialDescriptors()))
	}
	creation, ceremony, err := webAuthn.BeginRegistration(user, opts...)
	if err != nil {
		return "", nil, fmt.Errorf("%w: passkey registration could not start", domain.ErrUnavailable)
	}
	options, err := json.Marshal(creation.Response)
	if err != nil {
		return "", nil, fmt.Errorf("auth: encode passkey options: %w", err)
	}
	challengeID, err := s.storeChallenge(&passkeyChallenge{
		kind:      passkeyChallengeKindRegister,
		sessionID: session.ID,
		name:      normalized,
		ceremony:  ceremony,
	})
	if err != nil {
		return "", nil, err
	}
	return challengeID, options, nil
}

// FinishPasskeyRegistration validates the attestation response against the
// stored challenge, then persists the credential in the bootstrap profile.
func (s *Service) FinishPasskeyRegistration(ctx context.Context, session *domain.Session, challengeID, credentialJSON string) (*PasskeyInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.requireSessionKind(session, sessionKindWeb); err != nil {
		return nil, err
	}
	state, ok := s.consumeChallenge(challengeID, passkeyChallengeKindRegister)
	if !ok || state.ceremony == nil {
		return nil, fmt.Errorf("%w: challenge is missing or expired", domain.ErrInvalid)
	}
	if state.sessionID != session.ID {
		return nil, fmt.Errorf("%w: challenge does not belong to this session", domain.ErrForbidden)
	}
	profile, err := s.loadInitializedProfile()
	if err != nil {
		return nil, err
	}
	webAuthn, err := s.webauthnForProfile(profile)
	if err != nil {
		return nil, err
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes([]byte(credentialJSON))
	if err != nil {
		return nil, fmt.Errorf("%w: registration response is invalid", ErrPasskeyFailed)
	}
	credential, err := webAuthn.CreateCredential(ownerUser{}, *state.ceremony, parsed)
	if err != nil || credential == nil || len(credential.ID) == 0 {
		return nil, fmt.Errorf("%w: registration response is invalid", ErrPasskeyFailed)
	}
	recordID := base64.RawURLEncoding.EncodeToString(credential.ID)
	payload, err := json.Marshal(credential)
	if err != nil {
		return nil, fmt.Errorf("auth: encode passkey credential: %w", err)
	}
	now := s.currentTime()
	record := bootstrap.PasskeyRecord{
		ID:         recordID,
		Name:       state.name,
		CreatedAt:  now,
		Credential: payload,
	}
	_, err = s.bs.Update(func(updated *bootstrap.Profile) error {
		if !updated.SetupComplete {
			return fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
		}
		for i := range updated.Passkeys {
			if updated.Passkeys[i].ID == recordID {
				return fmt.Errorf("%w: passkey is already registered", domain.ErrConflict)
			}
		}
		updated.Passkeys = append(updated.Passkeys, record)
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return nil, err
		}
		return nil, fmt.Errorf("auth: save profile: %w", err)
	}
	return &PasskeyInfo{ID: record.ID, Name: record.Name, CreatedAt: record.CreatedAt.UTC()}, nil
}

// DeletePasskey removes one registered passkey by its public record id.
func (s *Service) DeletePasskey(ctx context.Context, session *domain.Session, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.requireSessionKind(session, sessionKindWeb); err != nil {
		return err
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("%w: passkey id is required", domain.ErrInvalid)
	}
	_, err := s.bs.Update(func(profile *bootstrap.Profile) error {
		if !profile.SetupComplete {
			return fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
		}
		found := false
		kept := make([]bootstrap.PasskeyRecord, 0, len(profile.Passkeys))
		for i := range profile.Passkeys {
			if profile.Passkeys[i].ID == id {
				found = true
				continue
			}
			kept = append(kept, profile.Passkeys[i])
		}
		if !found {
			return fmt.Errorf("%w: passkey not found", domain.ErrNotFound)
		}
		profile.Passkeys = kept
		return nil
	})
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrConflict) {
			return err
		}
		return fmt.Errorf("auth: save profile: %w", err)
	}
	return nil
}

// BeginPasskeyLogin starts a WebAuthn assertion ceremony for the owner's
// registered passkeys. The returned options contain the allowed credential
// list so any registered passkey can be used.
func (s *Service) BeginPasskeyLogin(ctx context.Context, ip string) (string, json.RawMessage, error) {
	if s == nil || s.bs == nil {
		return "", nil, fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	profile, err := s.loadInitializedProfile()
	if err != nil {
		return "", nil, err
	}
	if len(profile.Passkeys) == 0 {
		return "", nil, ErrPasskeyUnavailable
	}
	ipKey := normalizeIPKey(ip)
	if retry, ok := s.loginIP.allow(ipKey); !ok {
		return "", nil, &RateLimitError{RetryAfter: retry}
	}
	if retry, ok := s.loginGlobal.allow(globalLimiterKey); !ok {
		return "", nil, &RateLimitError{RetryAfter: retry}
	}
	webAuthn, err := s.webauthnForProfile(profile)
	if err != nil {
		return "", nil, err
	}
	creds, err := decodePasskeyCredentials(profile.Passkeys)
	if err != nil {
		return "", nil, err
	}
	assertion, ceremony, err := webAuthn.BeginLogin(ownerUser{credentials: creds})
	if err != nil {
		return "", nil, fmt.Errorf("%w: passkey login could not start", domain.ErrUnavailable)
	}
	options, err := json.Marshal(assertion.Response)
	if err != nil {
		return "", nil, fmt.Errorf("auth: encode passkey options: %w", err)
	}
	challengeID, err := s.storeChallenge(&passkeyChallenge{
		kind:     passkeyChallengeKindLogin,
		ceremony: ceremony,
	})
	if err != nil {
		return "", nil, err
	}
	return challengeID, options, nil
}

// FinishPasskeyLogin validates an assertion response, rejects sign counters
// that signal a cloned authenticator, persists the updated credential
// (signCount/flags/lastUsedAt) and creates the same web session as a password
// login. Failed attempts count against the login rate limiters; success resets
// them.
func (s *Service) FinishPasskeyLogin(ctx context.Context, challengeID, credentialJSON, ip, ua string) (*domain.Session, string, error) {
	if s == nil || s.bs == nil {
		return nil, "", fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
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
	state, ok := s.consumeChallenge(challengeID, passkeyChallengeKindLogin)
	if !ok || state.ceremony == nil {
		fail()
		return nil, "", ErrPasskeyFailed
	}
	profile, err := s.loadInitializedProfile()
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			fail()
			return nil, "", ErrPasskeyFailed
		}
		return nil, "", err
	}
	webAuthn, err := s.webauthnForProfile(profile)
	if err != nil {
		return nil, "", err
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes([]byte(credentialJSON))
	if err != nil {
		fail()
		return nil, "", ErrPasskeyFailed
	}
	_, err = s.bs.Update(func(updated *bootstrap.Profile) error {
		if !updated.SetupComplete {
			return fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
		}
		creds, err := decodePasskeyCredentials(updated.Passkeys)
		if err != nil {
			return err
		}
		credential, err := webAuthn.ValidateLogin(ownerUser{credentials: creds}, *state.ceremony, parsed)
		if err != nil || credential == nil {
			return fmt.Errorf("%w: passkey assertion is invalid", ErrPasskeyFailed)
		}
		if credential.Authenticator.CloneWarning {
			return fmt.Errorf("%w: authenticator sign counter did not advance", ErrPasskeyFailed)
		}
		payload, err := json.Marshal(credential)
		if err != nil {
			return fmt.Errorf("auth: encode passkey credential: %w", err)
		}
		found := false
		for i := range updated.Passkeys {
			var stored webauthn.Credential
			if err := json.Unmarshal(updated.Passkeys[i].Credential, &stored); err != nil {
				continue
			}
			if bytes.Equal(stored.ID, credential.ID) {
				used := s.currentTime()
				updated.Passkeys[i].Credential = payload
				updated.Passkeys[i].LastUsedAt = &used
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%w: passkey is not registered", ErrPasskeyFailed)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrPasskeyFailed) {
			fail()
			return nil, "", ErrPasskeyFailed
		}
		if errors.Is(err, domain.ErrConflict) {
			return nil, "", err
		}
		return nil, "", fmt.Errorf("auth: save profile: %w", err)
	}
	lifetime, err := s.effectiveSessionLifetime(ctx)
	if err != nil {
		return nil, "", err
	}
	now := s.currentTime()
	rawToken, sess := buildSession(sessionKindWeb, now, now.Add(lifetime), ua)
	if err := s.createSession(ctx, sess); err != nil {
		return nil, "", err
	}
	s.loginIP.reset(ipKey)
	s.loginGlobal.reset(globalLimiterKey)
	return sess, rawToken, nil
}
