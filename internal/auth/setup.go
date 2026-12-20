package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
)

const setupCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

var ErrSetupMasterKeyMismatch = fmt.Errorf("%w: a different master key already exists", domain.ErrConflict)

type setupCodeState struct {
	hash      string
	expiresAt time.Time
	exists    bool
}

func generateSetupCode() (string, error) {
	var raw [10]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("auth: generate setup code: %w", err)
	}
	var b strings.Builder
	for i, v := range raw {
		if i == 5 {
			b.WriteByte('-')
		}
		b.WriteByte(setupCodeAlphabet[int(v)%len(setupCodeAlphabet)])
	}
	return b.String(), nil
}

func normalizeSetupCode(code string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(code) {
		if r == '-' || unicode.IsSpace(r) {
			continue
		}
		b.WriteRune(unicode.ToUpper(r))
	}
	return b.String()
}

func generateRecoveryCredential() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("auth: generate recovery credential: %w", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	var b strings.Builder
	for i := 0; i < len(encoded); i++ {
		if i > 0 && i%5 == 0 {
			b.WriteByte('-')
		}
		b.WriteByte(encoded[i])
	}
	return b.String(), nil
}

// GenerateSetupCode creates a short-lived, single-use, human-friendly unlock
// code for the local setup console. It is only available while the installation
// is uninitialized, replaces any previous code, and is kept only in memory.
func (s *Service) GenerateSetupCode() (string, time.Time, error) {
	if s == nil || s.bs == nil {
		return "", time.Time{}, fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	exists, err := s.bs.Exists()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("auth: read setup state: %w", err)
	}
	if exists {
		return "", time.Time{}, fmt.Errorf("%w: setup is disabled", domain.ErrConflict)
	}
	code, err := generateSetupCode()
	if err != nil {
		return "", time.Time{}, err
	}
	now := s.currentTime()
	expiresAt := now.Add(s.setupCodeTTL)
	s.setupMu.Lock()
	s.setupCode = setupCodeState{
		hash:      crypto.HashToken(normalizeSetupCode(code)),
		expiresAt: expiresAt,
		exists:    true,
	}
	s.setupMu.Unlock()
	return code, expiresAt, nil
}

// UnlockSetup exchanges a valid setup code for a short-lived setup session.
// Attempts are rate-limited per IP and globally. Codes are consumed before the
// session is created so concurrent requests cannot redeem one code twice.
func (s *Service) UnlockSetup(ctx context.Context, code, ip string) (string, error) {
	if s == nil || s.bs == nil {
		return "", fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	exists, err := s.bs.Exists()
	if err != nil {
		return "", fmt.Errorf("auth: read setup state: %w", err)
	}
	if exists {
		return "", fmt.Errorf("%w: setup is disabled", domain.ErrConflict)
	}
	ipKey := normalizeIPKey(ip)
	if retry, ok := s.setupIP.allow(ipKey); !ok {
		return "", &RateLimitError{RetryAfter: retry}
	}
	if retry, ok := s.setupGlobal.allow(globalLimiterKey); !ok {
		return "", &RateLimitError{RetryAfter: retry}
	}

	now := s.currentTime()
	normalized := normalizeSetupCode(code)
	candidate := crypto.HashToken(normalized)
	s.setupMu.Lock()
	state := s.setupCode
	valid := state.exists &&
		now.Before(state.expiresAt) &&
		normalized != "" &&
		crypto.ConstantTimeEqual(state.hash, candidate)
	if valid || (state.exists && !now.Before(state.expiresAt)) {
		// Consume on success; discard expired codes so they cannot be revived.
		s.setupCode = setupCodeState{}
	}
	s.setupMu.Unlock()
	if !valid {
		s.setupIP.recordFailure(ipKey)
		s.setupGlobal.recordFailure(globalLimiterKey)
		return "", fmt.Errorf("%w: invalid or expired setup code", domain.ErrUnauthorized)
	}

	rawToken, sess := buildSession(sessionKindSetup, now, now.Add(s.setupSessionTTL), "")
	if err := s.createSession(ctx, sess); err != nil {
		return "", err
	}
	s.setupIP.reset(ipKey)
	s.setupGlobal.reset(globalLimiterKey)
	return rawToken, nil
}

// SetupSession validates a raw setup session token and returns the active
// setup session. It rejects web and recovery tokens as well as expired or
// revoked sessions, and refuses once setup has been activated.
func (s *Service) SetupSession(ctx context.Context, rawToken string) (*domain.Session, error) {
	if s == nil || s.bs == nil {
		return nil, fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	if rawToken == "" {
		return nil, fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
	}
	exists, err := s.bs.Exists()
	if err != nil {
		return nil, fmt.Errorf("auth: read setup state: %w", err)
	}
	if exists {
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
	if err := s.requireSetupStateSession(sess); err != nil {
		return nil, err
	}
	return sess, nil
}

func (s *Service) requireSetupStateSession(sess *domain.Session) error {
	if sess == nil ||
		sess.Kind != sessionKindSetup ||
		!sess.RevokedAt.IsZero() ||
		!s.currentTime().Before(sess.ExpiresAt) {
		return fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
	}
	return nil
}

func (s *Service) requireSetupSession(ctx context.Context, sessionID string) (*domain.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if sessionID == "" {
		return nil, fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
	}
	repo := s.sessionsRepo()
	if repo == nil {
		return nil, fmt.Errorf("%w: session store unavailable", domain.ErrUnavailable)
	}
	sess, err := repo.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
		}
		return nil, fmt.Errorf("auth: load session: %w", err)
	}
	if err := s.requireSetupStateSession(sess); err != nil {
		return nil, err
	}
	return sess, nil
}

func clonePendingSetup(info PendingSetup) PendingSetup {
	out := info
	if info.MasterKey != nil {
		out.MasterKey = append([]byte(nil), info.MasterKey...)
	}
	return out
}

// Pending returns a copy of the pending wizard state for setupSessionID.
// It returns zero values when the session is valid but no step has been saved.
func (s *Service) Pending(ctx context.Context, setupSessionID string) (*PendingSetup, error) {
	if _, err := s.requireSetupSession(ctx, setupSessionID); err != nil {
		return nil, err
	}
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if s.bs != nil {
		exists, err := s.bs.Exists()
		if err != nil {
			return nil, fmt.Errorf("auth: read setup state: %w", err)
		}
		if exists {
			return nil, fmt.Errorf("%w: setup is already complete", domain.ErrConflict)
		}
	}
	entry, ok := s.pending[setupSessionID]
	if !ok {
		return &PendingSetup{}, nil
	}
	out := clonePendingSetup(entry.info)
	return &out, nil
}

func (s *Service) mutatePending(setupSessionID string, apply func(*pendingSetup)) error {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if s.bs == nil {
		return fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	exists, err := s.bs.Exists()
	if err != nil {
		return fmt.Errorf("auth: read setup state: %w", err)
	}
	if exists {
		return fmt.Errorf("%w: setup is already complete", domain.ErrConflict)
	}
	entry, ok := s.pending[setupSessionID]
	if !ok {
		if len(s.pending) >= maxPendingSetups {
			evictOldestPending(s.pending)
		}
		entry = &pendingSetup{createdAt: s.currentTime()}
		s.pending[setupSessionID] = entry
	}
	apply(entry)
	return nil
}

func evictOldestPending(pending map[string]*pendingSetup) {
	var oldestID string
	var oldest time.Time
	first := true
	for id, entry := range pending {
		if first || entry.createdAt.Before(oldest) {
			first = false
			oldest = entry.createdAt
			oldestID = id
		}
	}
	if oldestID != "" {
		delete(pending, oldestID)
	}
}

func (s *Service) SetSetupPassword(ctx context.Context, setupSessionID, password string) error {
	if _, err := s.requireSetupSession(ctx, setupSessionID); err != nil {
		return err
	}
	if err := validatePassword("password", password); err != nil {
		return err
	}
	hash, err := crypto.HashPassword(password)
	if err != nil {
		return fmt.Errorf("auth: hash password: %w", err)
	}
	return s.mutatePending(setupSessionID, func(entry *pendingSetup) {
		entry.info.PasswordHash = hash
		entry.passwordSet = true
	})
}

func (s *Service) SetSetupListener(ctx context.Context, setupSessionID string, l bootstrap.ListenerConfig) error {
	if _, err := s.requireSetupSession(ctx, setupSessionID); err != nil {
		return err
	}
	if err := validateListenerConfig(l); err != nil {
		return err
	}
	return s.mutatePending(setupSessionID, func(entry *pendingSetup) {
		entry.info.Listener = bootstrap.ListenerConfig{Host: l.Host, Port: l.Port}
		entry.listenerSet = true
	})
}

func (s *Service) SetSetupPublicURL(ctx context.Context, setupSessionID, publicURL string) error {
	if _, err := s.requireSetupSession(ctx, setupSessionID); err != nil {
		return err
	}
	if err := validatePublicBaseURL(publicURL); err != nil {
		return err
	}
	return s.mutatePending(setupSessionID, func(entry *pendingSetup) {
		entry.info.PublicBaseURL = publicURL
		entry.publicURLSet = true
	})
}

func (s *Service) SetSetupDataDir(ctx context.Context, setupSessionID, dir string) error {
	if _, err := s.requireSetupSession(ctx, setupSessionID); err != nil {
		return err
	}
	if err := validateAbsoluteCleanPath("dataDir", dir); err != nil {
		return err
	}
	return s.mutatePending(setupSessionID, func(entry *pendingSetup) {
		entry.info.DataDir = dir
		entry.dataDirSet = true
	})
}

func (s *Service) SetSetupDatabase(ctx context.Context, setupSessionID string, db bootstrap.DBConfig, dbPassword string) error {
	if _, err := s.requireSetupSession(ctx, setupSessionID); err != nil {
		return err
	}
	normalized, password, err := validateDatabaseConfig(db, dbPassword)
	if err != nil {
		return err
	}
	return s.mutatePending(setupSessionID, func(entry *pendingSetup) {
		entry.info.Database = normalized
		entry.info.DBPasswordPlain = password
		entry.databaseSet = true
	})
}

// SetSetupMasterKey generates or imports the installation master key and
// enrolls a fresh recovery credential. The raw recovery credential is returned
// exactly once; only its Argon2id hash is retained. Calling again replaces both
// the pending key and recovery hash, invalidating earlier credentials.
func (s *Service) SetSetupMasterKey(ctx context.Context, setupSessionID, mode, imported string) (string, error) {
	if _, err := s.requireSetupSession(ctx, setupSessionID); err != nil {
		return "", err
	}
	var key []byte
	switch mode {
	case "generate":
		generated, err := crypto.GenerateMasterKey()
		if err != nil {
			return "", fmt.Errorf("auth: generate master key: %w", err)
		}
		key = generated
	case "import":
		decoded, err := crypto.DecodeMasterKey(strings.TrimSpace(imported))
		if err != nil {
			return "", domain.WrapField("masterKey", "master key must be a valid base64url-encoded 32-byte value")
		}
		key = decoded
	default:
		return "", domain.WrapField("mode", `mode must be "generate" or "import"`)
	}
	credential, err := generateRecoveryCredential()
	if err != nil {
		return "", err
	}
	recoveryHash, err := crypto.HashPassword(credential)
	if err != nil {
		return "", fmt.Errorf("auth: hash recovery credential: %w", err)
	}
	err = s.mutatePending(setupSessionID, func(entry *pendingSetup) {
		entry.info.MasterKey = append([]byte(nil), key...)
		entry.info.RecoveryHash = recoveryHash
		entry.info.MasterKeyMode = mode
		entry.masterKeySet = true
	})
	if err != nil {
		return "", err
	}
	return credential, nil
}

func validatePendingComplete(entry *pendingSetup) error {
	var fields []domain.FieldError
	if !entry.passwordSet || entry.info.PasswordHash == "" {
		fields = append(fields, domain.FieldError{Field: "password", Message: "password has not been set"})
	}
	if !entry.listenerSet {
		fields = append(fields, domain.FieldError{Field: "listener", Message: "listener has not been validated"})
	}
	if !entry.publicURLSet || entry.info.PublicBaseURL == "" {
		fields = append(fields, domain.FieldError{Field: "publicBaseUrl", Message: "public base URL has not been set"})
	}
	if !entry.dataDirSet || entry.info.DataDir == "" {
		fields = append(fields, domain.FieldError{Field: "dataDir", Message: "data directory has not been set"})
	}
	if !entry.databaseSet {
		fields = append(fields, domain.FieldError{Field: "database", Message: "database has not been validated"})
	}
	if !entry.masterKeySet || len(entry.info.MasterKey) != 32 || entry.info.RecoveryHash == "" {
		fields = append(fields, domain.FieldError{Field: "masterKey", Message: "master key has not been configured"})
	}
	if len(fields) > 0 {
		return &domain.ValidationError{Fields: fields}
	}
	return nil
}

// ActivateSetup validates every wizard step, records the installation identity
// in the target database, writes master.key and profile.json, and permanently
// disables setup. It never opens or migrates the database and never binds a
// listener; the caller performs those steps around activation as needed.
func (s *Service) ActivateSetup(ctx context.Context, st domain.Store, setupSession *domain.Session) error {
	if s == nil || s.bs == nil {
		return fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	exists, err := s.bs.Exists()
	if err != nil {
		return fmt.Errorf("auth: read setup state: %w", err)
	}
	if exists {
		return fmt.Errorf("%w: setup is already complete", domain.ErrConflict)
	}
	if st == nil {
		return fmt.Errorf("%w: database store unavailable", domain.ErrUnavailable)
	}
	if setupSession == nil || setupSession.ID == "" {
		return fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
	}

	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	exists, err = s.bs.Exists()
	if err != nil {
		return fmt.Errorf("auth: read setup state: %w", err)
	}
	if exists {
		return fmt.Errorf("%w: setup is already complete", domain.ErrConflict)
	}
	storedSession, err := s.requireSetupSession(ctx, setupSession.ID)
	if err != nil {
		return err
	}
	if storedSession == nil {
		return fmt.Errorf("%w: authentication required", domain.ErrUnauthorized)
	}

	entry, ok := s.pending[setupSession.ID]
	if !ok {
		entry = &pendingSetup{}
	}
	if err := validatePendingComplete(entry); err != nil {
		return err
	}
	info := clonePendingSetup(entry.info)

	meta := st.Meta()
	if meta == nil {
		return fmt.Errorf("%w: metadata store unavailable", domain.ErrUnavailable)
	}
	installationID, err := meta.Get(ctx, metaInstallationID)
	switch {
	case err == nil:
		installationID = strings.TrimSpace(installationID)
	case errors.Is(err, domain.ErrNotFound):
		installationID = ""
	default:
		return fmt.Errorf("auth: read installation id: %w", err)
	}
	if installationID == "" {
		installationID = domain.NewID("inst")
		if err := meta.Set(ctx, metaInstallationID, installationID); err != nil {
			return fmt.Errorf("auth: record installation id: %w", err)
		}
	}

	// Never trust a caller-supplied ciphertext in the pending database config;
	// encrypt only the password captured by the wizard with the new master key.
	database := info.Database
	database.Postgres.PasswordCipher = ""
	if database.Engine == "postgres" {
		profileCipher, err := crypto.NewCipher(info.MasterKey)
		if err != nil {
			return fmt.Errorf("auth: initialize profile cipher: %w", err)
		}
		sealed, err := profileCipher.Seal([]byte(info.DBPasswordPlain), dbPasswordAAD)
		if err != nil {
			return fmt.Errorf("auth: protect database password: %w", err)
		}
		database.Postgres.PasswordCipher = sealed
	}

	now := s.currentTime()
	profile := &bootstrap.Profile{
		Version:        1,
		InstallationID: installationID,
		SetupComplete:  true,
		SetupDisabled:  true,
		InitializedAt:  now,
		Listener:       info.Listener,
		PublicBaseURL:  info.PublicBaseURL,
		DataDir:        info.DataDir,
		Database:       database,
		PasswordHash:   info.PasswordHash,
		RecoveryHash:   info.RecoveryHash,
		OAuth:          map[string]bootstrap.OAuthClientConfig{},
	}

	existingKey, keyErr := s.bs.MasterKey()
	keyExists := keyErr == nil
	if keyErr != nil && !errors.Is(keyErr, bootstrap.ErrNotInitialized) {
		return fmt.Errorf("auth: read master key: %w", keyErr)
	}
	if keyExists {
		if len(existingKey) != len(info.MasterKey) || subtle.ConstantTimeCompare(existingKey, info.MasterKey) != 1 {
			return ErrSetupMasterKeyMismatch
		}
	}
	wroteMasterKey := false
	if !keyExists {
		if err := s.bs.SaveMasterKey(info.MasterKey); err != nil {
			return fmt.Errorf("auth: save master key: %w", err)
		}
		wroteMasterKey = true
	}
	saveProfile := s.saveProfile
	if saveProfile == nil {
		saveProfile = s.bs.Save
	}
	if err := saveProfile(profile); err != nil {
		if wroteMasterKey {
			deleteMasterKey := s.deleteMasterKey
			if deleteMasterKey == nil {
				deleteMasterKey = s.bs.DeleteMasterKey
			}
			_ = deleteMasterKey()
		}
		return fmt.Errorf("auth: save profile: %w", err)
	}

	// Activation is durable. Setup is permanently disabled by the saved
	// profile, which also invalidates any remaining setup sessions; clear the
	// in-memory state and delete setup sessions on a best-effort basis.
	clear(s.pending)
	s.setupMu.Lock()
	s.setupCode = setupCodeState{}
	s.setupMu.Unlock()
	if repo := s.sessionsRepo(); repo != nil {
		_ = repo.DeleteSessionsByKind(ctx, sessionKindSetup)
	}
	return nil
}
