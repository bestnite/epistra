// Package auth implements the single-owner installation's setup unlock flow,
// password authentication, web/setup/recovery sessions, fresh-auth windows,
// CSRF token generation, login rate limiting and recovery credential handling.
// Raw session tokens and raw recovery credentials are never stored; only SHA-256
// token hashes and Argon2id password/recovery hashes are persisted.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
)

const (
	settingSessionLifetimeHours = "security.sessionLifetimeHours"
	defaultSessionLifetimeHours = 168
	minSessionLifetimeHours     = 1
	maxSessionLifetimeHours     = 720

	defaultSetupCodeTTL       = 10 * time.Minute
	defaultSetupSessionTTL    = 20 * time.Minute
	defaultRecoverySessionTTL = 30 * time.Minute
	defaultFreshWindow        = 5 * time.Minute
	lastSeenUpdateInterval    = time.Minute

	minPasswordLength = 12
	maxPasswordLength = 256
	maxUserAgentBytes = 512

	sessionKindWeb      = "web"
	sessionKindSetup    = "setup"
	sessionKindRecovery = "recovery"

	metaInstallationID = "installation_id"

	defaultListenerHost = "127.0.0.1"
	defaultListenerPort = 8080

	globalSettingScope = "global"
	globalSettingOwner = "global"
	globalLimiterKey   = "global"
	maxPendingSetups   = 32

	maxConcurrentPasswordVerifications = 4
)

// Store is the narrow persistence surface the auth service needs. The concrete
// *domain.Store satisfies it structurally, and tests can supply in-memory fakes.
type Store interface {
	Sessions() domain.SessionRepo
	Settings() domain.SettingRepo
	Meta() domain.MetaRepo
}

// Status is the public setup status returned by Status. It never contains
// secrets or session tokens.
type Status struct {
	NeedsSetup    bool                     `json:"needsSetup"`
	SetupUnlocked bool                     `json:"setupUnlocked"`
	SetupDisabled bool                     `json:"setupDisabled"`
	HasMasterKey  bool                     `json:"hasMasterKey"`
	Listener      bootstrap.ListenerConfig `json:"listener"`
	PublicBaseURL string                   `json:"publicBaseUrl"`
	DataDir       string                   `json:"dataDir"`
}

// SetupStatus is an alias for Status for callers that prefer the longer name.
type SetupStatus = Status

// PendingSetup holds the in-memory wizard fields for one unlocked setup
// session. Raw recovery credentials and master keys are never returned by
// Pending; only hashes and the selected master key remain in memory until
// activation or expiry.
type PendingSetup struct {
	PasswordHash  string
	RecoveryHash  string
	Listener      bootstrap.ListenerConfig
	PublicBaseURL string
	DataDir       string
	Database      bootstrap.DBConfig
	MasterKey     []byte
	MasterKeyMode string
}

// SessionInfo is the safe, non-secret view of one active web session.
type SessionInfo struct {
	ID         string    `json:"id"`
	Current    bool      `json:"current"`
	UserAgent  string    `json:"userAgent"`
	CreatedAt  time.Time `json:"createdAt"`
	LastSeenAt time.Time `json:"lastSeenAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// Service owns setup unlock state, pending wizard state, rate limiters and
// session/password operations. It is safe for concurrent use.
type Service struct {
	st     Store
	bs     *bootstrap.Store
	cipher *crypto.Cipher
	now    func() time.Time

	setupMu   sync.Mutex
	setupCode setupCodeState

	pendingMu sync.Mutex
	pending   map[string]*pendingSetup

	challengeMu sync.Mutex
	challenges  map[string]*passkeyChallenge

	// saveProfile and deleteMasterKey default to the bootstrap store methods;
	// tests may override them to exercise activation rollback.
	saveProfile     func(*bootstrap.Profile) error
	deleteMasterKey func() error

	setupCodeTTL       time.Duration
	setupSessionTTL    time.Duration
	recoverySessionTTL time.Duration
	freshWindow        time.Duration

	loginIP        *rateLimiter
	loginGlobal    *rateLimiter
	setupIP        *rateLimiter
	setupGlobal    *rateLimiter
	recoveryIP     *rateLimiter
	recoveryGlobal *rateLimiter
	verifyIP       *rateLimiter
	verifyGlobal   *rateLimiter

	passwordSem chan struct{}
}

type pendingSetup struct {
	info         PendingSetup
	createdAt    time.Time
	passwordSet  bool
	listenerSet  bool
	publicURLSet bool
	dataDirSet   bool
	databaseSet  bool
	masterKeySet bool
}

// New constructs the auth service. The cipher argument is retained for wiring
// compatibility; setup activation derives the profile cipher from the pending
// master key because no installation key exists before activation.
func New(st Store, bs *bootstrap.Store, cipher *crypto.Cipher) *Service {
	s := &Service{
		st:                 st,
		bs:                 bs,
		cipher:             cipher,
		now:                time.Now,
		pending:            make(map[string]*pendingSetup),
		challenges:         make(map[string]*passkeyChallenge),
		setupCodeTTL:       defaultSetupCodeTTL,
		setupSessionTTL:    defaultSetupSessionTTL,
		recoverySessionTTL: defaultRecoverySessionTTL,
		freshWindow:        defaultFreshWindow,
		passwordSem:        make(chan struct{}, maxConcurrentPasswordVerifications),
	}
	if bs != nil {
		s.saveProfile = bs.Save
		s.deleteMasterKey = bs.DeleteMasterKey
	}
	now := func() time.Time { return s.currentTime() }
	s.loginIP = newRateLimiter(now, 5, 15*time.Minute, 15*time.Second, 15*time.Minute)
	s.loginGlobal = newRateLimiter(now, 50, 15*time.Minute, time.Minute, 30*time.Minute)
	s.setupIP = newRateLimiter(now, 5, 10*time.Minute, 30*time.Second, 10*time.Minute)
	s.setupGlobal = newRateLimiter(now, 20, 10*time.Minute, 30*time.Second, 10*time.Minute)
	s.recoveryIP = newRateLimiter(now, 5, 15*time.Minute, 30*time.Second, 15*time.Minute)
	s.recoveryGlobal = newRateLimiter(now, 30, 15*time.Minute, time.Minute, 15*time.Minute)
	s.verifyIP = newRateLimiter(now, 5, 15*time.Minute, 15*time.Second, 15*time.Minute)
	s.verifyGlobal = newRateLimiter(now, 50, 15*time.Minute, time.Minute, 30*time.Minute)
	return s
}

// verifyPassword bounds concurrent Argon2id verifications so an admitted
// burst cannot multiply the 64 MiB working-set allocation without limit.
func (s *Service) verifyPassword(encoded, password string) bool {
	if s != nil && s.passwordSem != nil {
		s.passwordSem <- struct{}{}
		defer func() { <-s.passwordSem }()
	}
	return crypto.VerifyPassword(encoded, password)
}

func (s *Service) currentTime() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) sessionsRepo() domain.SessionRepo {
	if s == nil || s.st == nil {
		return nil
	}
	return s.st.Sessions()
}

func (s *Service) settingsRepo() domain.SettingRepo {
	if s == nil || s.st == nil {
		return nil
	}
	return s.st.Settings()
}

func normalizeIPKey(ip string) string {
	key := strings.TrimSpace(ip)
	if key == "" {
		return "unknown"
	}
	if host, _, err := net.SplitHostPort(key); err == nil && host != "" {
		key = host
	}
	if parsed := net.ParseIP(key); parsed != nil {
		key = parsed.String()
	}
	if len(key) > 256 {
		key = key[:256]
	}
	return key
}

// Status reports whether first-run setup is available, whether a valid setup
// session is currently unlocked, whether setup is permanently disabled, and
// the safe instance metadata for the setup/login pages.
func (s *Service) Status() (Status, error) {
	if s == nil || s.bs == nil {
		return Status{}, fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	exists, err := s.bs.Exists()
	if err != nil {
		return Status{}, fmt.Errorf("auth: read setup state: %w", err)
	}
	st := Status{
		NeedsSetup:    !exists,
		SetupDisabled: exists,
		HasMasterKey:  s.bs.HasMasterKey(),
	}
	if exists {
		profile, err := s.bs.Load()
		if err != nil {
			return Status{}, fmt.Errorf("auth: load profile: %w", err)
		}
		st.Listener = profile.Listener
		st.PublicBaseURL = profile.PublicBaseURL
		st.DataDir = profile.DataDir
		return st, nil
	}
	st.Listener = bootstrap.ListenerConfig{Host: defaultListenerHost, Port: defaultListenerPort}
	unlocked, err := s.hasActiveSetupSession()
	if err != nil {
		return Status{}, err
	}
	st.SetupUnlocked = unlocked
	return st, nil
}

func (s *Service) hasActiveSetupSession() (bool, error) {
	repo := s.sessionsRepo()
	if repo == nil {
		return false, nil
	}
	sessions, err := repo.ListSessions(context.Background())
	if err != nil {
		return false, fmt.Errorf("auth: list sessions: %w", err)
	}
	now := s.currentTime()
	for i := range sessions {
		sess := sessions[i]
		if sess.Kind == sessionKindSetup && sess.RevokedAt.IsZero() && now.Before(sess.ExpiresAt) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) effectiveSessionLifetime(ctx context.Context) (time.Duration, error) {
	hours := defaultSessionLifetimeHours
	repo := s.settingsRepo()
	if repo != nil {
		setting, err := repo.Get(ctx, globalSettingScope, globalSettingOwner, settingSessionLifetimeHours)
		switch {
		case err == nil && setting != nil:
			var v int
			if json.Unmarshal([]byte(setting.Value), &v) == nil && v >= minSessionLifetimeHours && v <= maxSessionLifetimeHours {
				hours = v
			}
		case err != nil && !errors.Is(err, domain.ErrNotFound):
			return 0, fmt.Errorf("auth: read session lifetime: %w", err)
		}
	}
	return time.Duration(hours) * time.Hour, nil
}

func buildSession(kind string, now, expiresAt time.Time, ua string) (string, *domain.Session) {
	raw := domain.RandomToken(32)
	return raw, &domain.Session{
		ID:         domain.NewID("ses"),
		TokenHash:  crypto.HashToken(raw),
		CSRF:       domain.RandomToken(32),
		Kind:       kind,
		UserAgent:  sanitizeUserAgent(ua),
		CreatedAt:  now,
		LastSeenAt: now,
		ExpiresAt:  expiresAt,
	}
}

func sanitizeUserAgent(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range ua {
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		n := utf8.RuneLen(r)
		if n < 1 {
			n = 3
		}
		if b.Len()+n > maxUserAgentBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func (s *Service) createSession(ctx context.Context, sess *domain.Session) error {
	repo := s.sessionsRepo()
	if repo == nil {
		return fmt.Errorf("%w: session store unavailable", domain.ErrUnavailable)
	}
	if err := repo.CreateSession(ctx, sess); err != nil {
		return fmt.Errorf("auth: create session: %w", err)
	}
	return nil
}

func (s *Service) requireSessionKind(session *domain.Session, allowed ...string) error {
	if session == nil || session.ID == "" || !session.RevokedAt.IsZero() {
		return fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
	}
	if !s.currentTime().Before(session.ExpiresAt) {
		return fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
	}
	for _, kind := range allowed {
		if session.Kind == kind {
			return nil
		}
	}
	return fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
}

func (s *Service) loadProfile() (*bootstrap.Profile, error) {
	if s == nil || s.bs == nil {
		return nil, fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	profile, err := s.bs.Load()
	if err != nil {
		if errors.Is(err, bootstrap.ErrNotInitialized) {
			return nil, fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
		}
		return nil, fmt.Errorf("auth: load profile: %w", err)
	}
	return profile, nil
}

func (s *Service) loadInitializedProfile() (*bootstrap.Profile, error) {
	profile, err := s.loadProfile()
	if err != nil {
		return nil, err
	}
	if !profile.SetupComplete {
		return nil, fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
	}
	return profile, nil
}

// RequireFresh reports whether session completed a fresh password check within
// the fresh-auth window. Sensitive operations call this and map the returned
// *FreshAuthError (wrapping domain.ErrForbidden) to HTTP 403 reauth_required.
func (s *Service) RequireFresh(session *domain.Session) error {
	now := s.currentTime()
	if session == nil || session.FreshUntil.IsZero() || !now.Before(session.FreshUntil) {
		return &FreshAuthError{Reason: "reauth_required"}
	}
	return nil
}
