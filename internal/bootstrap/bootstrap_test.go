package bootstrap

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func fullProfile() *Profile {
	t0 := time.Date(2026, 12, 20, 10, 11, 12, 345678901, time.UTC)
	return &Profile{
		Version:        1,
		InstallationID: "inst_test_123",
		SetupComplete:  true,
		SetupDisabled:  true,
		InitializedAt:  t0,
		Listener:       ListenerConfig{Host: "127.0.0.1", Port: 8080},
		PendingListener: &ListenerConfig{
			Host: "0.0.0.0",
			Port: 8443,
		},
		PendingListenerDeadline: t0.Add(10 * time.Minute),
		PublicBaseURL:           "https://mail.example.test",
		DataDir:                 "/var/lib/mail-data",
		Database: DBConfig{
			Engine:     "postgres",
			SQLitePath: "/var/lib/mail-data/mail.db",
			Postgres: PostgresConfig{
				Host:                  "db.internal.example",
				Port:                  5432,
				Database:              "mail",
				User:                  "mail_app",
				PasswordCipher:        "v1:c2VhbGVkLXBhc3N3b3Jk",
				SSLMode:               "verify-full",
				CACertPEM:             "-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----\n",
				ConnectTimeoutSeconds: 7,
				PoolSize:              8,
			},
		},
		PasswordHash: "$argon2id$v=19$m=65536,t=3,p=2$c2FsdA$aGFzaA",
		RecoveryHash: "$argon2id$v=19$m=65536,t=3,p=2$c2FsdDI$aGFzaDI",
		OAuth: map[string]OAuthClientConfig{
			"gmail": {ClientID: "gmail-client-id", ClientSecretCipher: "v1:Z2NpcA"},
			"graph": {ClientID: "graph-client-id", ClientSecretCipher: "v1:Z3JhcGg"},
		},
		PrivateAllowlist: []AllowEntry{
			{Service: "webhook", Host: "hooks.internal.example", Port: 443},
			{Service: "imap", Host: "192.168.1.10", Port: 993},
			{Service: "ntfy", Host: "localhost", Port: 8080},
		},
	}
}

func mustSave(t *testing.T, st *Store, p *Profile) {
	t.Helper()
	if err := st.Save(p); err != nil {
		t.Fatalf("Save: %v", err)
	}
}

func TestLoadMissingProfile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "does-not-exist", "config")
	st := NewStore(dir)

	exists, err := st.Exists()
	if err != nil || exists {
		t.Fatalf("Exists() = (%v, %v), want (false, nil)", exists, err)
	}
	if p, err := st.Load(); !errors.Is(err, ErrNotInitialized) || p != nil {
		t.Fatalf("Load() = (%v, %v), want ErrNotInitialized", p, err)
	}
	if key, err := st.MasterKey(); !errors.Is(err, ErrNotInitialized) || key != nil {
		t.Fatalf("MasterKey() = (%v, %v), want ErrNotInitialized", key, err)
	}
	if st.HasMasterKey() {
		t.Fatal("HasMasterKey() = true for a fresh store")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read operations created the config directory: %v", err)
	}
}

func TestProfileRoundTripAndRevision(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "config")
	st := NewStore(dir)
	p := fullProfile()

	if err := st.Save(p); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if p.Revision != 1 {
		t.Fatalf("p.Revision after first Save = %d, want 1", p.Revision)
	}
	exists, err := st.Exists()
	if err != nil || !exists {
		t.Fatalf("Exists() = (%v, %v), want (true, nil)", exists, err)
	}
	if st.HasMasterKey() {
		t.Fatal("saving a profile must not create master.key")
	}

	got, err := st.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := fullProfile()
	want.Revision = 1
	if !profilesJSONEqual(t, got, want) {
		t.Fatalf("round-tripped profile differs\n got: %s\nwant: %s", mustJSON(t, got), mustJSON(t, want))
	}

	// Mutating a loaded copy must not affect subsequent loads.
	got.SetupComplete = false
	got.Listener.Port = 9999
	got.OAuth["gmail"] = OAuthClientConfig{ClientID: "changed"}
	again, err := st.Load()
	if err != nil {
		t.Fatalf("Load second time: %v", err)
	}
	if !profilesJSONEqual(t, again, want) {
		t.Fatalf("loaded profile was mutated through a previous copy: %s", mustJSON(t, again))
	}

	again.SetupComplete = true
	again.Listener.Port = 9090
	again.PendingListener = nil
	again.OAuth = map[string]OAuthClientConfig{"gmail": {ClientID: "new-id"}}
	again.PrivateAllowlist = []AllowEntry{{Service: "smtp", Host: "127.0.0.1", Port: 1025}}
	if err := st.Save(again); err != nil {
		t.Fatalf("Save updated: %v", err)
	}
	if again.Revision != 2 {
		t.Fatalf("updated profile revision = %d, want 2", again.Revision)
	}
	third, err := st.Load()
	if err != nil {
		t.Fatalf("Load updated: %v", err)
	}
	if third.Revision != 2 || third.Listener.Port != 9090 || third.PendingListener != nil {
		t.Fatalf("updated profile not persisted correctly: %+v", third)
	}
	if len(third.OAuth) != 1 || third.OAuth["gmail"].ClientID != "new-id" {
		t.Fatalf("updated OAuth map not persisted: %+v", third.OAuth)
	}

	// A stale caller profile still advances from the revision on disk.
	if err := st.Save(p); err != nil {
		t.Fatalf("Save stale profile: %v", err)
	}
	if p.Revision != 3 {
		t.Fatalf("stale profile revision after Save = %d, want 3", p.Revision)
	}
	final, err := st.Load()
	if err != nil {
		t.Fatalf("Load final: %v", err)
	}
	if final.Revision != 3 {
		t.Fatalf("final revision = %d, want 3", final.Revision)
	}
}

func TestRevisionStartsAfterCallerRevisionOnFirstSave(t *testing.T) {
	st := NewStore(t.TempDir())
	p := &Profile{Version: 1, Revision: 41}
	mustSave(t, st, p)
	if p.Revision != 42 {
		t.Fatalf("revision after first Save = %d, want 42", p.Revision)
	}
	loaded, err := st.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Revision != 42 {
		t.Fatalf("loaded revision = %d, want 42", loaded.Revision)
	}
}

func profilesJSONEqual(t *testing.T, a, b *Profile) bool {
	t.Helper()
	return bytes.Equal(mustJSON(t, a), mustJSON(t, b))
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return data
}

func TestProfileJSONFieldNames(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir)
	p := fullProfile()
	mustSave(t, st, p)

	data, err := os.ReadFile(filepath.Join(dir, "profile.json"))
	if err != nil {
		t.Fatalf("read profile.json: %v", err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("unmarshal profile.json: %v", err)
	}
	wantKeys := []string{
		"version", "installationId", "setupComplete", "setupDisabled",
		"initializedAt", "listener", "pendingListener", "pendingListenerDeadline",
		"publicBaseUrl", "dataDir", "database", "passwordHash", "recoveryHash",
		"oauth", "privateAllowlist", "revision",
	}
	if len(root) != len(wantKeys) {
		t.Fatalf("profile.json has %d top-level keys, want %d: %v", len(root), len(wantKeys), root)
	}
	for _, key := range wantKeys {
		if _, ok := root[key]; !ok {
			t.Errorf("profile.json missing key %q", key)
		}
	}

	decode := func(raw json.RawMessage, dst any) {
		t.Helper()
		if err := json.Unmarshal(raw, dst); err != nil {
			t.Fatalf("unmarshal nested value: %v", err)
		}
	}
	var listener map[string]any
	decode(root["listener"], &listener)
	if len(listener) != 2 || listener["host"] != "127.0.0.1" || listener["port"] != float64(8080) {
		t.Fatalf("listener JSON = %v", listener)
	}
	var pending map[string]any
	decode(root["pendingListener"], &pending)
	if pending["host"] != "0.0.0.0" || pending["port"] != float64(8443) {
		t.Fatalf("pendingListener JSON = %v", pending)
	}

	var db map[string]json.RawMessage
	decode(root["database"], &db)
	if db["engine"] == nil || db["sqlitePath"] == nil || db["postgres"] == nil {
		t.Fatalf("database JSON keys = %v", db)
	}
	var pg map[string]any
	decode(db["postgres"], &pg)
	pgKeys := []string{
		"host", "port", "database", "user", "passwordCipher", "sslMode",
		"caCertPem", "connectTimeoutSeconds", "poolSize",
	}
	if len(pg) != len(pgKeys) {
		t.Fatalf("postgres JSON keys = %v, want %v", pg, pgKeys)
	}
	for _, key := range pgKeys {
		if _, ok := pg[key]; !ok {
			t.Errorf("postgres JSON missing %q", key)
		}
	}

	var oauth map[string]map[string]any
	decode(root["oauth"], &oauth)
	if len(oauth) != 2 {
		t.Fatalf("oauth JSON = %v", oauth)
	}
	for _, provider := range []string{"gmail", "graph"} {
		entry := oauth[provider]
		if len(entry) != 2 || entry["clientId"] == nil || entry["clientSecretCipher"] == nil {
			t.Fatalf("oauth[%s] JSON = %v", provider, entry)
		}
	}

	var allow []map[string]any
	decode(root["privateAllowlist"], &allow)
	if len(allow) != 3 {
		t.Fatalf("privateAllowlist JSON length = %d, want 3", len(allow))
	}
	if allow[0]["service"] != "webhook" || allow[0]["host"] != "hooks.internal.example" || allow[0]["port"] != float64(443) {
		t.Fatalf("privateAllowlist[0] JSON = %v", allow[0])
	}

	var revision int64
	decode(root["revision"], &revision)
	if revision != 1 {
		t.Fatalf("revision JSON = %d, want 1", revision)
	}
}

func TestProfileOmitsOptionalFields(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir)
	minimal := &Profile{
		Version:        1,
		InstallationID: "inst_min",
		Listener:       ListenerConfig{Host: "127.0.0.1", Port: 8080},
		Database:       DBConfig{Engine: "sqlite", SQLitePath: "/tmp/mail.db"},
		PublicBaseURL:  "https://mail.example.test",
		DataDir:        "/tmp/mail-data",
	}
	mustSave(t, st, minimal)
	data, err := os.ReadFile(filepath.Join(dir, "profile.json"))
	if err != nil {
		t.Fatalf("read profile.json: %v", err)
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		t.Fatalf("unmarshal profile.json: %v", err)
	}
	for _, omitted := range []string{"pendingListener", "oauth", "privateAllowlist"} {
		if _, ok := root[omitted]; ok {
			t.Errorf("optional field %q was not omitted: %s", omitted, root[omitted])
		}
	}
	loaded, err := st.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.PendingListener != nil || loaded.OAuth != nil || loaded.PrivateAllowlist != nil {
		t.Fatalf("optional fields did not load as nil: %+v", loaded)
	}
	if loaded.Revision != 1 {
		t.Fatalf("revision = %d, want 1", loaded.Revision)
	}
}

func TestCorruptProfileIsRejected(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir)
	path := filepath.Join(dir, "profile.json")

	badDocs := []string{
		"",
		"{",
		`{"version":`,
		"not json",
		"null",
		"[]",
		`"string"`,
		`{"version":1} trailing`,
	}
	for i, content := range badDocs {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write corrupt profile: %v", err)
		}
		exists, err := st.Exists()
		if err != nil || !exists {
			t.Fatalf("case %d: Exists() = (%v, %v), want true", i, exists, err)
		}
		p, err := st.Load()
		if err == nil || p != nil {
			t.Fatalf("case %d: Load() = (%v, %v), want error", i, p, err)
		}
		if errors.Is(err, ErrNotInitialized) {
			t.Fatalf("case %d: corrupt profile reported as ErrNotInitialized", i)
		}
	}

	// Saving over an unreadable/corrupt existing profile fails instead of
	// silently replacing it with a fresh profile.
	corrupt := []byte("{broken")
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatalf("write corrupt profile: %v", err)
	}
	if err := st.Save(&Profile{Version: 1}); err == nil {
		t.Fatal("Save over a corrupt profile unexpectedly succeeded")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read profile after failed save: %v", err)
	}
	if !bytes.Equal(after, corrupt) {
		t.Fatalf("failed Save modified the corrupt profile: %q", after)
	}
}

func TestFileAndDirectoryPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes are not applicable on Windows")
	}
	base := t.TempDir()
	dir := filepath.Join(base, "config")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}
	st := NewStore(dir)
	mustSave(t, st, fullProfile())

	if info, err := os.Stat(dir); err != nil {
		t.Fatalf("stat dir: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("config dir mode = %o, want 700", perm)
	}
	if info, err := os.Stat(filepath.Join(dir, "profile.json")); err != nil {
		t.Fatalf("stat profile.json: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("profile.json mode = %o, want 600", perm)
	}

	key := bytes.Repeat([]byte{0x5a}, 32)
	if err := st.SaveMasterKey(key); err != nil {
		t.Fatalf("SaveMasterKey: %v", err)
	}
	if info, err := os.Stat(filepath.Join(dir, "master.key")); err != nil {
		t.Fatalf("stat master.key: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("master.key mode = %o, want 600", perm)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 2 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("config dir contains leftover temp files: %v", names)
	}
}

func TestDirectoryCreatedWithPrivateMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes are not applicable on Windows")
	}
	dir := filepath.Join(t.TempDir(), "new-parent", "new-config")
	st := NewStore(dir)
	if err := st.SaveMasterKey(bytes.Repeat([]byte{0x11}, 32)); err != nil {
		t.Fatalf("SaveMasterKey: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat config dir: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("created config dir mode = %o, want 700", perm)
	}
	keyInfo, err := os.Stat(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("stat master.key: %v", err)
	}
	if perm := keyInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("master.key mode = %o, want 600", perm)
	}
}

func TestMasterKeySeparationAndValidation(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir)
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}

	if err := st.SaveMasterKey(key); err != nil {
		t.Fatalf("SaveMasterKey: %v", err)
	}
	if !st.HasMasterKey() {
		t.Fatal("HasMasterKey() = false after SaveMasterKey")
	}
	if exists, err := st.Exists(); err != nil || exists {
		t.Fatalf("Exists() after SaveMasterKey = (%v, %v), want false", exists, err)
	}
	if p, err := st.Load(); !errors.Is(err, ErrNotInitialized) || p != nil {
		t.Fatalf("Load() after SaveMasterKey = (%v, %v), want ErrNotInitialized", p, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatalf("read master.key: %v", err)
	}
	if !bytes.Equal(raw, key) {
		t.Fatalf("master.key stores %x, want raw 32 key bytes %x", raw, key)
	}
	got, err := st.MasterKey()
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("MasterKey() = (%x, %v), want key", got, err)
	}
	got[0] ^= 0xff
	again, err := st.MasterKey()
	if err != nil || !bytes.Equal(again, key) {
		t.Fatal("mutating the returned master key changed stored state")
	}

	// Invalid key lengths never overwrite the stored key.
	for _, n := range []int{0, 1, 16, 31, 33, 64} {
		if err := st.SaveMasterKey(make([]byte, n)); err == nil {
			t.Fatalf("SaveMasterKey(%d bytes) unexpectedly succeeded", n)
		}
	}
	afterInvalid, err := st.MasterKey()
	if err != nil || !bytes.Equal(afterInvalid, key) {
		t.Fatal("invalid SaveMasterKey call modified the existing key")
	}

	// Saving the profile does not touch the key, and a new key can replace the
	// old one (rotation).
	mustSave(t, st, fullProfile())
	if !st.HasMasterKey() {
		t.Fatal("saving the profile removed master.key")
	}
	key2 := bytes.Repeat([]byte{0xee}, 32)
	if err := st.SaveMasterKey(key2); err != nil {
		t.Fatalf("SaveMasterKey rotate: %v", err)
	}
	rotated, err := st.MasterKey()
	if err != nil || !bytes.Equal(rotated, key2) {
		t.Fatalf("rotated MasterKey() = (%x, %v), want new key", rotated, err)
	}

	// Profile save must not create a master key in a fresh store.
	fresh := NewStore(t.TempDir())
	mustSave(t, fresh, fullProfile())
	if fresh.HasMasterKey() {
		t.Fatal("profile Save created master.key")
	}
	if got, err := fresh.MasterKey(); !errors.Is(err, ErrNotInitialized) || got != nil {
		t.Fatalf("MasterKey() on profile-only store = (%x, %v), want ErrNotInitialized", got, err)
	}
}

func TestMasterKeyFileLengthValidation(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir)
	path := filepath.Join(dir, "master.key")
	for _, n := range []int{0, 1, 31, 33, 64} {
		if err := os.WriteFile(path, bytes.Repeat([]byte{0xaa}, n), 0o600); err != nil {
			t.Fatalf("write master.key: %v", err)
		}
		if !st.HasMasterKey() {
			t.Fatalf("HasMasterKey() = false for existing file of %d bytes", n)
		}
		got, err := st.MasterKey()
		if err == nil || got != nil {
			t.Fatalf("MasterKey() with %d-byte file = (%v, %v), want error", n, got, err)
		}
		if errors.Is(err, ErrNotInitialized) {
			t.Fatalf("corrupt master key of %d bytes reported as ErrNotInitialized", n)
		}
	}
	valid := bytes.Repeat([]byte{0xbb}, 32)
	if err := os.WriteFile(path, valid, 0o600); err != nil {
		t.Fatalf("write valid master.key: %v", err)
	}
	if got, err := st.MasterKey(); err != nil || !bytes.Equal(got, valid) {
		t.Fatalf("MasterKey() with valid file = (%x, %v)", got, err)
	}
}

func TestUpdateReadModifyWrite(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir)
	mustSave(t, st, fullProfile()) // revision 1

	updated, err := st.Update(func(p *Profile) error {
		if p.Revision != 1 {
			return fmt.Errorf("unexpected revision inside Update: %d", p.Revision)
		}
		p.Version = 2
		p.Listener.Port = 8181
		p.PrivateAllowlist = append(p.PrivateAllowlist, AllowEntry{Service: "smtp", Host: "localhost", Port: 25})
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated == nil || updated.Revision != 2 || updated.Version != 2 || updated.Listener.Port != 8181 {
		t.Fatalf("Update returned unexpected profile: %+v", updated)
	}
	if len(updated.PrivateAllowlist) != 4 {
		t.Fatalf("Update allowlist length = %d, want 4", len(updated.PrivateAllowlist))
	}
	loaded, err := st.Load()
	if err != nil {
		t.Fatalf("Load after Update: %v", err)
	}
	if loaded.Revision != 2 || loaded.Version != 2 || loaded.Listener.Port != 8181 ||
		len(loaded.PrivateAllowlist) != 4 {
		t.Fatalf("Update was not persisted: %+v", loaded)
	}

	// An error from fn leaves the store untouched.
	sentinel := errors.New("abort update")
	got, err := st.Update(func(p *Profile) error {
		p.Version = 99
		p.Listener.Port = 1
		return sentinel
	})
	if !errors.Is(err, sentinel) || got != nil {
		t.Fatalf("Update error = (%v, %v), want (nil, sentinel)", got, err)
	}
	unchanged, err := st.Load()
	if err != nil {
		t.Fatalf("Load after aborted Update: %v", err)
	}
	if unchanged.Revision != 2 || unchanged.Version != 2 || unchanged.Listener.Port != 8181 {
		t.Fatalf("aborted Update changed stored profile: %+v", unchanged)
	}

	if p, err := st.Update(nil); err == nil || p != nil {
		t.Fatalf("Update(nil) = (%v, %v), want error", p, err)
	}
	missing := NewStore(filepath.Join(t.TempDir(), "missing"))
	if p, err := missing.Update(func(*Profile) error { return nil }); !errors.Is(err, ErrNotInitialized) || p != nil {
		t.Fatalf("Update on missing profile = (%v, %v), want ErrNotInitialized", p, err)
	}
}

func TestUpdateConcurrentReadModifyWrite(t *testing.T) {
	st := NewStore(t.TempDir())
	start := &Profile{Version: 1, InstallationID: "inst_update"}
	mustSave(t, st, start) // revision 1
	const workers = 24

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	results := make(chan *Profile, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := st.Update(func(p *Profile) error {
				p.Version++
				return nil
			})
			if err != nil {
				errs <- err
				return
			}
			results <- p
		}()
	}
	wg.Wait()
	close(errs)
	close(results)
	for err := range errs {
		t.Fatalf("concurrent Update failed: %v", err)
	}
	seenRevisions := make(map[int64]bool)
	seenVersions := make(map[int]bool)
	for p := range results {
		if p.Version < 2 || p.Version > workers+1 {
			t.Fatalf("Update returned version %d, want 2..%d", p.Version, workers+1)
		}
		if seenVersions[p.Version] {
			t.Fatalf("version %d observed from two Updates (lost update)", p.Version)
		}
		seenVersions[p.Version] = true
		if seenRevisions[p.Revision] {
			t.Fatalf("revision %d assigned to two Updates", p.Revision)
		}
		seenRevisions[p.Revision] = true
	}
	final, err := st.Load()
	if err != nil {
		t.Fatalf("Load final: %v", err)
	}
	if final.Version != workers+1 {
		t.Fatalf("final Version = %d, want %d", final.Version, workers+1)
	}
	if final.Revision != workers+1 {
		t.Fatalf("final Revision = %d, want %d", final.Revision, workers+1)
	}
}

func TestDeleteMasterKey(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir)
	// Deleting an absent key is an idempotent no-op.
	if err := st.DeleteMasterKey(); err != nil {
		t.Fatalf("DeleteMasterKey on fresh store: %v", err)
	}
	mustSave(t, st, fullProfile())
	key := bytes.Repeat([]byte{0x77}, 32)
	if err := st.SaveMasterKey(key); err != nil {
		t.Fatalf("SaveMasterKey: %v", err)
	}
	if !st.HasMasterKey() {
		t.Fatal("HasMasterKey() = false after save")
	}
	if err := st.DeleteMasterKey(); err != nil {
		t.Fatalf("DeleteMasterKey: %v", err)
	}
	if st.HasMasterKey() {
		t.Fatal("HasMasterKey() = true after DeleteMasterKey")
	}
	if got, err := st.MasterKey(); !errors.Is(err, ErrNotInitialized) || got != nil {
		t.Fatalf("MasterKey after delete = (%v, %v), want ErrNotInitialized", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "master.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("master.key still exists after delete: %v", err)
	}
	if err := st.DeleteMasterKey(); err != nil {
		t.Fatalf("second DeleteMasterKey: %v", err)
	}
	// The profile is untouched by master-key deletion, and a later key can be
	// stored again.
	loaded, err := st.Load()
	if err != nil {
		t.Fatalf("Load after DeleteMasterKey: %v", err)
	}
	if loaded.Revision != 1 {
		t.Fatalf("profile revision changed by DeleteMasterKey: %d", loaded.Revision)
	}
	if err := st.SaveMasterKey(key); err != nil {
		t.Fatalf("SaveMasterKey after delete: %v", err)
	}
	if got, err := st.MasterKey(); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("MasterKey after re-save = (%x, %v)", got, err)
	}
	if err := NewStore("").DeleteMasterKey(); err == nil {
		t.Fatal("DeleteMasterKey with empty config dir unexpectedly succeeded")
	}
}

func TestSaveNilAndInvalidStore(t *testing.T) {
	st := NewStore(t.TempDir())
	if err := st.Save(nil); err == nil {
		t.Fatal("Save(nil) unexpectedly succeeded")
	}
	empty := NewStore("")
	if _, err := empty.Exists(); err == nil {
		t.Fatal("Exists() with empty config dir unexpectedly succeeded")
	}
	if _, err := empty.Load(); err == nil {
		t.Fatal("Load() with empty config dir unexpectedly succeeded")
	}
	if err := empty.Save(fullProfile()); err == nil {
		t.Fatal("Save() with empty config dir unexpectedly succeeded")
	}
	if err := empty.SaveMasterKey(make([]byte, 32)); err == nil {
		t.Fatal("SaveMasterKey() with empty config dir unexpectedly succeeded")
	}
	if _, err := empty.MasterKey(); err == nil {
		t.Fatal("MasterKey() with empty config dir unexpectedly succeeded")
	}
	if empty.HasMasterKey() {
		t.Fatal("HasMasterKey() true with empty config dir")
	}
	var nilStore *Store
	if _, err := nilStore.Exists(); err == nil {
		t.Fatal("nil Store.Exists() unexpectedly succeeded")
	}
}

func TestConcurrentSavesIncrementUniqueRevisions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "concurrent")
	st := NewStore(dir)
	const workers = 24

	var wg sync.WaitGroup
	revisions := make(chan int64, workers)
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := fullProfile()
			p.InstallationID = fmt.Sprintf("inst_%02d", i)
			p.Listener.Port = 8000 + i
			if err := st.Save(p); err != nil {
				errs <- err
				return
			}
			revisions <- p.Revision
		}(i)
	}
	wg.Wait()
	close(errs)
	close(revisions)
	for err := range errs {
		t.Fatalf("concurrent Save failed: %v", err)
	}
	seen := make(map[int64]bool)
	for rev := range revisions {
		if rev < 1 || rev > workers {
			t.Fatalf("revision %d out of range 1..%d", rev, workers)
		}
		if seen[rev] {
			t.Fatalf("revision %d was assigned to more than one Save", rev)
		}
		seen[rev] = true
	}
	if len(seen) != workers {
		t.Fatalf("got %d distinct revisions, want %d", len(seen), workers)
	}
	final, err := st.Load()
	if err != nil {
		t.Fatalf("Load final: %v", err)
	}
	if final.Revision != workers {
		t.Fatalf("final revision = %d, want %d", final.Revision, workers)
	}
	if final.InstallationID == "" || final.Listener.Port < 8000 || final.Listener.Port >= 8000+workers {
		t.Fatalf("final profile contains unexpected partial data: %+v", final)
	}
}

func TestConcurrentReadersSeeWholeProfiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "readers")
	st := NewStore(dir)
	mustSave(t, st, fullProfile())

	const writers = 12
	stop := make(chan struct{})
	readErr := make(chan error, 1)
	var readerWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				p, err := st.Load()
				if err != nil {
					select {
					case readErr <- fmt.Errorf("Load during concurrent saves: %w", err):
					default:
					}
					return
				}
				if p.InstallationID == "" || p.DataDir != "/var/lib/mail-data" || p.Listener.Port != 8080 {
					select {
					case readErr <- fmt.Errorf("partial profile observed: %+v", p):
					default:
					}
					return
				}
			}
		}()
	}
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := fullProfile()
			if err := st.Save(p); err != nil {
				t.Errorf("Save: %v", err)
			}
		}()
	}
	wg.Wait()
	close(stop)
	readerWG.Wait()
	select {
	case err := <-readErr:
		t.Fatal(err)
	default:
	}
	final, err := st.Load()
	if err != nil {
		t.Fatalf("Load final: %v", err)
	}
	if final.Revision != 1+writers {
		t.Fatalf("final revision = %d, want %d", final.Revision, 1+writers)
	}
}
