// Package bootstrap persists the small installation profile and the separate
// master key. The profile records instance-level choices (listener, database,
// public URL, OAuth clients and private-network grants) outside the active
// database so the installation can be recovered when the database is not
// reachable.
package bootstrap

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	profileFilename   = "profile.json"
	masterKeyFilename = "master.key"
	masterKeySize     = 32
)

// ErrNotInitialized is returned when the requested bootstrap file does not
// exist yet.
var ErrNotInitialized = errors.New("not initialized")

// ErrProfileExists is the sentinel for operations that require an absent
// profile.
var ErrProfileExists = errors.New("profile already exists")

// ListenerConfig is the local HTTP listener address.
type ListenerConfig struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

// PostgresConfig describes an optional PostgreSQL connection. The password is
// stored only as PasswordCipher, encrypted with the installation master key;
// private CA trust is recorded explicitly.
type PostgresConfig struct {
	Host                  string `json:"host"`
	Port                  int    `json:"port"`
	Database              string `json:"database"`
	User                  string `json:"user"`
	PasswordCipher        string `json:"passwordCipher,omitempty"`
	SSLMode               string `json:"sslMode"` // "require", "verify-ca", "verify-full"
	CACertPEM             string `json:"caCertPem,omitempty"`
	ConnectTimeoutSeconds int    `json:"connectTimeoutSeconds"`
	PoolSize              int    `json:"poolSize"`
}

// DBConfig selects the installation's single active database engine.
type DBConfig struct {
	Engine     string         `json:"engine"` // "sqlite" | "postgres"
	SQLitePath string         `json:"sqlitePath,omitempty"`
	Postgres   PostgresConfig `json:"postgres,omitempty"`
}

// AllowEntry grants one service access to a private host and port. The grant is
// scoped to the exact service, host and port tuple.
type AllowEntry struct {
	Service string `json:"service"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
}

// OAuthClientConfig is the per-provider OAuth application registration. The
// secret is stored only as ClientSecretCipher.
type OAuthClientConfig struct {
	ClientID           string `json:"clientId"`
	ClientSecretCipher string `json:"clientSecretCipher,omitempty"`
}

// PasskeyRecord is one registered WebAuthn credential for the single owner.
// Credential holds the JSON encoding of the WebAuthn credential record so the
// bootstrap package does not depend on the WebAuthn library.
type PasskeyRecord struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	CreatedAt  time.Time       `json:"createdAt"`
	LastUsedAt *time.Time      `json:"lastUsedAt,omitempty"`
	Credential json.RawMessage `json:"credential"`
}

// Profile is the complete non-database bootstrap state for one installation.
type Profile struct {
	Version                 int                          `json:"version"`
	InstallationID          string                       `json:"installationId"`
	SetupComplete           bool                         `json:"setupComplete"`
	SetupDisabled           bool                         `json:"setupDisabled"`
	InitializedAt           time.Time                    `json:"initializedAt"`
	Listener                ListenerConfig               `json:"listener"`
	PendingListener         *ListenerConfig              `json:"pendingListener,omitempty"`
	PendingListenerDeadline time.Time                    `json:"pendingListenerDeadline,omitempty"`
	PublicBaseURL           string                       `json:"publicBaseUrl"`
	DataDir                 string                       `json:"dataDir"`
	Database                DBConfig                     `json:"database"`
	PasswordHash            string                       `json:"passwordHash"`
	RecoveryHash            string                       `json:"recoveryHash"`
	TOTPEnabled             bool                         `json:"totpEnabled,omitempty"`
	TOTPSecretCipher        string                       `json:"totpSecretCipher,omitempty"`
	TOTPLastUsedStep        int64                        `json:"totpLastUsedStep,omitempty"`
	Passkeys                []PasskeyRecord              `json:"passkeys,omitempty"`
	OAuth                   map[string]OAuthClientConfig `json:"oauth,omitempty"` // keys "gmail", "graph"
	PrivateAllowlist        []AllowEntry                 `json:"privateAllowlist,omitempty"`
	Revision                int64                        `json:"revision"`
}

// Store manages profile.json and master.key in one configuration directory.
// All file operations are serialized and writes are atomic.
type Store struct {
	dir string
	mu  sync.Mutex
}

// NewStore returns a store rooted at configDir. Files are created lazily:
// <configDir>/profile.json and <configDir>/master.key.
func NewStore(configDir string) *Store {
	dir := configDir
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		} else {
			dir = filepath.Clean(dir)
		}
	}
	return &Store{dir: dir}
}

func (s *Store) profilePath() string {
	return filepath.Join(s.dir, profileFilename)
}

func (s *Store) masterKeyPath() string {
	return filepath.Join(s.dir, masterKeyFilename)
}

func (s *Store) check() error {
	if s == nil {
		return errors.New("bootstrap: store is nil")
	}
	if s.dir == "" {
		return errors.New("bootstrap: config directory is empty")
	}
	return nil
}

// Exists reports whether profile.json exists.
func (s *Store) Exists() (bool, error) {
	if err := s.check(); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := os.Stat(s.profilePath())
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("bootstrap: stat profile: %w", err)
}

// Load reads and decodes profile.json. It returns ErrNotInitialized when the
// file is absent; malformed files return a decode error.
func (s *Store) Load() (*Profile, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

func (s *Store) loadLocked() (*Profile, error) {
	data, err := os.ReadFile(s.profilePath())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotInitialized
		}
		return nil, fmt.Errorf("bootstrap: read profile: %w", err)
	}
	var p *Profile
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("bootstrap: decode profile: %w", err)
	}
	if p == nil {
		return nil, errors.New("bootstrap: decode profile: null document")
	}
	return p, nil
}

// Save writes p atomically with mode 0600. The profile revision is incremented
// past both p's revision and the revision currently stored on disk (starting
// at 1 for a new profile), and p.Revision is updated to the committed value.
func (s *Store) Save(p *Profile) error {
	if err := s.check(); err != nil {
		return err
	}
	if p == nil {
		return errors.New("bootstrap: cannot save a nil profile")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	existing, err := s.loadLocked()
	var minRevision int64
	switch {
	case err == nil:
		minRevision = existing.Revision
	case errors.Is(err, ErrNotInitialized):
	default:
		return fmt.Errorf("bootstrap: read existing profile before save: %w", err)
	}
	return s.writeProfileLocked(p, minRevision)
}

// Update atomically loads the current profile, applies fn while holding the
// store's write lock, and saves the result with an incremented revision. If fn
// returns an error, the error is returned and nothing is written. fn must not
// call methods on the same Store, because the write lock is already held.
func (s *Store) Update(fn func(*Profile) error) (*Profile, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	if fn == nil {
		return nil, errors.New("bootstrap: nil profile update function")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	p, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	currentRevision := p.Revision
	if err := fn(p); err != nil {
		return nil, err
	}
	if err := s.writeProfileLocked(p, currentRevision); err != nil {
		return nil, err
	}
	return p, nil
}

// writeProfileLocked serializes and atomically replaces profile.json while the
// caller holds s.mu. minRevision is the revision already stored on disk (zero
// for a new profile); the committed revision is one past both minRevision and
// p.Revision.
func (s *Store) writeProfileLocked(p *Profile, minRevision int64) error {
	baseRevision := p.Revision
	if baseRevision < minRevision {
		baseRevision = minRevision
	}
	if baseRevision < 0 {
		baseRevision = 0
	}
	const maxRevision = int64(1<<63 - 1)
	if baseRevision == maxRevision {
		return errors.New("bootstrap: profile revision overflow")
	}
	nextRevision := baseRevision + 1

	if err := s.ensureDirLocked(); err != nil {
		return err
	}
	copyProfile := *p
	copyProfile.Revision = nextRevision
	data, err := json.MarshalIndent(&copyProfile, "", "  ")
	if err != nil {
		return fmt.Errorf("bootstrap: encode profile: %w", err)
	}
	data = append(data, '\n')
	if err := writeFileAtomic(s.profilePath(), data, 0o600); err != nil {
		return fmt.Errorf("bootstrap: write profile: %w", err)
	}
	p.Revision = nextRevision
	return nil
}

// MasterKey returns a copy of the stored 32-byte master key. It returns
// ErrNotInitialized when master.key is absent.
func (s *Store) MasterKey() ([]byte, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key, err := os.ReadFile(s.masterKeyPath())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrNotInitialized
		}
		return nil, fmt.Errorf("bootstrap: read master key: %w", err)
	}
	if len(key) != masterKeySize {
		return nil, fmt.Errorf("bootstrap: master key must be %d bytes, found %d", masterKeySize, len(key))
	}
	return key, nil
}

// SaveMasterKey atomically stores a 32-byte master key with mode 0600. Any
// existing key file is replaced.
func (s *Store) SaveMasterKey(key []byte) error {
	if err := s.check(); err != nil {
		return err
	}
	if len(key) != masterKeySize {
		return fmt.Errorf("bootstrap: master key must be %d bytes", masterKeySize)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureDirLocked(); err != nil {
		return err
	}
	if err := writeFileAtomic(s.masterKeyPath(), key, 0o600); err != nil {
		return fmt.Errorf("bootstrap: write master key: %w", err)
	}
	return nil
}

// DeleteMasterKey removes master.key. A missing key is not an error so callers
// can use it to roll back a newly written key after a failed profile Save.
func (s *Store) DeleteMasterKey() error {
	if err := s.check(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.masterKeyPath()); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("bootstrap: delete master key: %w", err)
	}
	// Best-effort directory sync makes the removal durable where supported.
	if d, err := os.Open(s.dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// HasMasterKey reports whether a master key file is present. It does not load
// or validate the key material.
func (s *Store) HasMasterKey() bool {
	if s.check() != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := os.Stat(s.masterKeyPath())
	return err == nil && info.Mode().IsRegular()
}

func (s *Store) ensureDirLocked() error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("bootstrap: create config directory: %w", err)
	}
	if err := os.Chmod(s.dir, 0o700); err != nil {
		return fmt.Errorf("bootstrap: secure config directory: %w", err)
	}
	return nil
}

// writeFileAtomic writes data to a temporary file in the destination directory,
// syncs it, closes it, and renames it over path. A failure leaves any existing
// destination file untouched and removes the temporary file.
func writeFileAtomic(path string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	// Best-effort directory sync makes the rename durable on filesystems that
	// support syncing directories.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
