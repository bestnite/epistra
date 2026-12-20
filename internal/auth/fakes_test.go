package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
)

// fakeStore embeds the domain.Store interface only to satisfy the full
// interface for ActivateSetup. Tests override the three repositories auth
// actually uses; calling any other method would panic by design.
type fakeStore struct {
	domain.Store
	sessions *fakeSessions
	settings *fakeSettings
	meta     *fakeMeta
}

var (
	_ domain.Store = (*fakeStore)(nil)
	_ Store        = (*fakeStore)(nil)
)

func newFakeStore() *fakeStore {
	return &fakeStore{
		sessions: newFakeSessions(),
		settings: newFakeSettings(),
		meta:     &fakeMeta{rows: map[string]string{}},
	}
}

func (f *fakeStore) Sessions() domain.SessionRepo { return f.sessions }
func (f *fakeStore) Settings() domain.SettingRepo { return f.settings }
func (f *fakeStore) Meta() domain.MetaRepo        { return f.meta }

type fakeSessions struct {
	mu   sync.Mutex
	rows map[string]domain.Session
}

func newFakeSessions() *fakeSessions {
	return &fakeSessions{rows: map[string]domain.Session{}}
}

func copySession(s domain.Session) domain.Session {
	return s
}

func (r *fakeSessions) CreateSession(_ context.Context, s *domain.Session) error {
	if s == nil {
		return errors.New("nil session")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.rows[s.ID]; exists {
		return domain.ErrConflict
	}
	r.rows[s.ID] = copySession(*s)
	return nil
}

func (r *fakeSessions) GetSession(_ context.Context, id string) (*domain.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.rows[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := copySession(s)
	return &cp, nil
}

func (r *fakeSessions) GetSessionByTokenHash(_ context.Context, hash string) (*domain.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.rows {
		if s.TokenHash == hash {
			cp := copySession(s)
			return &cp, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *fakeSessions) UpdateSession(_ context.Context, s *domain.Session) error {
	if s == nil {
		return errors.New("nil session")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.rows[s.ID]; !ok {
		return domain.ErrNotFound
	}
	r.rows[s.ID] = copySession(*s)
	return nil
}

func (r *fakeSessions) ListSessions(_ context.Context) ([]domain.Session, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]domain.Session, 0, len(r.rows))
	for _, s := range r.rows {
		out = append(out, copySession(s))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (r *fakeSessions) DeleteSession(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rows, id)
	return nil
}

func (r *fakeSessions) DeleteSessionsByKind(_ context.Context, kind string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, s := range r.rows {
		if s.Kind == kind {
			delete(r.rows, id)
		}
	}
	return nil
}

func (r *fakeSessions) DeleteExpiredSessions(_ context.Context, before time.Time) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var n int64
	for id, s := range r.rows {
		if !s.ExpiresAt.After(before) {
			delete(r.rows, id)
			n++
		}
	}
	return n, nil
}

type fakeSettings struct {
	mu   sync.Mutex
	rows map[string]domain.Setting
}

func newFakeSettings() *fakeSettings {
	return &fakeSettings{rows: map[string]domain.Setting{}}
}

func settingKey(scope, owner, key string) string {
	return scope + "\x00" + owner + "\x00" + key
}

func (r *fakeSettings) Get(_ context.Context, scope, ownerID, key string) (*domain.Setting, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.rows[settingKey(scope, ownerID, key)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := s
	return &cp, nil
}

func (r *fakeSettings) Put(_ context.Context, s *domain.Setting) error {
	if s == nil {
		return errors.New("nil setting")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows[settingKey(s.Scope, s.OwnerID, s.Key)] = *s
	return nil
}

func (r *fakeSettings) Delete(_ context.Context, scope, ownerID, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rows, settingKey(scope, ownerID, key))
	return nil
}

func (r *fakeSettings) List(_ context.Context, scope, ownerID string) ([]domain.Setting, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []domain.Setting{}
	for _, s := range r.rows {
		if s.Scope == scope && s.OwnerID == ownerID {
			out = append(out, s)
		}
	}
	return out, nil
}

func (r *fakeSettings) DeleteOwner(_ context.Context, ownerID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, s := range r.rows {
		if s.OwnerID == ownerID {
			delete(r.rows, k)
		}
	}
	return nil
}

type fakeMeta struct {
	mu     sync.Mutex
	rows   map[string]string
	getErr error
	setErr error
}

func (r *fakeMeta) Get(_ context.Context, key string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.getErr != nil {
		return "", r.getErr
	}
	v, ok := r.rows[key]
	if !ok {
		return "", domain.ErrNotFound
	}
	return v, nil
}

func (r *fakeMeta) Set(_ context.Context, key, value string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.setErr != nil {
		return r.setErr
	}
	r.rows[key] = value
	return nil
}

func (r *fakeMeta) Delete(_ context.Context, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rows, key)
	return nil
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type testEnv struct {
	t     *testing.T
	dir   string
	bs    *bootstrap.Store
	st    *fakeStore
	svc   *Service
	clock *testClock
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	bs := bootstrap.NewStore(dir)
	st := newFakeStore()
	clock := &testClock{t: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)}
	svc := New(st, bs, nil)
	svc.now = clock.Now
	return &testEnv{t: t, dir: dir, bs: bs, st: st, svc: svc, clock: clock}
}

const (
	testPassword      = "correct horse battery staple"
	testNewPassword   = "a different correct horse battery"
	testRecoveryCred  = "recovery-credential-for-tests"
	testDBPassword    = "db-password-for-tests"
	testPublicBaseURL = "https://mail.example.test"
	testDataDir       = "/var/lib/mail-data"
)

var (
	testHashMu sync.Mutex
	testHashes = map[string]string{}
)

// cachedHash computes a real Argon2id hash once per distinct password to keep
// the suite fast while still exercising crypto.VerifyPassword normally.
func cachedHash(t *testing.T, password string) string {
	t.Helper()
	testHashMu.Lock()
	defer testHashMu.Unlock()
	if h, ok := testHashes[password]; ok {
		return h
	}
	h, err := crypto.HashPassword(password)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	testHashes[password] = h
	return h
}

func testCAPEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "mail test CA"},
		NotBefore:             time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func validPostgresConfig(t *testing.T) bootstrap.DBConfig {
	t.Helper()
	return bootstrap.DBConfig{
		Engine: "postgres",
		Postgres: bootstrap.PostgresConfig{
			Host:                  "db.internal.example",
			Port:                  5432,
			Database:              "mail",
			User:                  "mail_app",
			SSLMode:               "verify-full",
			CACertPEM:             testCAPEM(t),
			ConnectTimeoutSeconds: 10,
			PoolSize:              8,
		},
	}
}

func (e *testEnv) initProfile(password string) *bootstrap.Profile {
	e.t.Helper()
	key, err := crypto.GenerateMasterKey()
	if err != nil {
		e.t.Fatalf("GenerateMasterKey: %v", err)
	}
	profile := &bootstrap.Profile{
		Version:        1,
		InstallationID: "inst_test_initial",
		SetupComplete:  true,
		SetupDisabled:  true,
		InitializedAt:  e.clock.Now(),
		Listener:       bootstrap.ListenerConfig{Host: "127.0.0.1", Port: 8080},
		PublicBaseURL:  testPublicBaseURL,
		DataDir:        testDataDir,
		Database: bootstrap.DBConfig{
			Engine:     "sqlite",
			SQLitePath: testDataDir + "/mail.db",
		},
		PasswordHash: cachedHash(e.t, password),
		RecoveryHash: cachedHash(e.t, testRecoveryCred),
		OAuth: map[string]bootstrap.OAuthClientConfig{
			"gmail": {ClientID: "gmail-client-id"},
		},
	}
	if err := e.bs.Save(profile); err != nil {
		e.t.Fatalf("Save profile: %v", err)
	}
	if err := e.bs.SaveMasterKey(key); err != nil {
		e.t.Fatalf("SaveMasterKey: %v", err)
	}
	return profile
}

func (e *testEnv) unlockSetup() (*domain.Session, string) {
	e.t.Helper()
	code, _, err := e.svc.GenerateSetupCode()
	if err != nil {
		e.t.Fatalf("GenerateSetupCode: %v", err)
	}
	raw, err := e.svc.UnlockSetup(context.Background(), code, "127.0.0.1")
	if err != nil {
		e.t.Fatalf("UnlockSetup: %v", err)
	}
	sess, err := e.svc.SetupSession(context.Background(), raw)
	if err != nil {
		e.t.Fatalf("SetupSession: %v", err)
	}
	return sess, raw
}

func (e *testEnv) fillPendingValid(sessionID string) ([]byte, string) {
	e.t.Helper()
	ctx := context.Background()
	if err := e.svc.SetSetupPassword(ctx, sessionID, testPassword); err != nil {
		e.t.Fatalf("SetSetupPassword: %v", err)
	}
	if err := e.svc.SetSetupListener(ctx, sessionID, bootstrap.ListenerConfig{Host: "127.0.0.1", Port: 8443}); err != nil {
		e.t.Fatalf("SetSetupListener: %v", err)
	}
	if err := e.svc.SetSetupPublicURL(ctx, sessionID, testPublicBaseURL); err != nil {
		e.t.Fatalf("SetSetupPublicURL: %v", err)
	}
	if err := e.svc.SetSetupDataDir(ctx, sessionID, testDataDir); err != nil {
		e.t.Fatalf("SetSetupDataDir: %v", err)
	}
	if err := e.svc.SetSetupDatabase(ctx, sessionID, bootstrap.DBConfig{Engine: "sqlite", SQLitePath: testDataDir + "/mail.db"}, ""); err != nil {
		e.t.Fatalf("SetSetupDatabase: %v", err)
	}
	cred, err := e.svc.SetSetupMasterKey(ctx, sessionID, "generate", "")
	if err != nil {
		e.t.Fatalf("SetSetupMasterKey: %v", err)
	}
	pending, err := e.svc.Pending(ctx, sessionID)
	if err != nil {
		e.t.Fatalf("Pending: %v", err)
	}
	key := append([]byte(nil), pending.MasterKey...)
	return key, cred
}

func errorContainsAny(err error, secrets ...string) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, s := range secrets {
		if s != "" && strings.Contains(msg, s) {
			return true
		}
	}
	return false
}
