package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mail/internal/auth"
	"mail/internal/bootstrap"
	"mail/internal/compose"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/notifications"
)

func TestRotateMasterKeyReencryptsEverySecret(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	defer inst.close(t)
	rt := inst.rt
	core, err := rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	oldCipher := core.Cipher
	oldKey, err := rt.Bootstrap().MasterKey()
	if err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	now := time.Now().UTC()

	mb := &domain.Mailbox{
		ID: "mb_rot", Name: "Rot", Provider: domain.ProviderIMAP, Email: "rot@example.org",
		DisplayName: "Rot", State: domain.MailboxActive, CreatedAt: now, UpdatedAt: now,
	}
	if err := core.Store.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	credPlain := `{"imapPassword":"imap-pw","smtpPassword":"smtp-pw"}`
	credSealed, err := oldCipher.Seal([]byte(credPlain), "mailbox-credential:"+mb.ID)
	if err != nil {
		t.Fatalf("seal credential: %v", err)
	}
	if err := core.Store.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID: mb.ID, Kind: "imap_smtp", Ciphertext: credSealed, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}

	dest := &domain.Destination{
		ID: "dst_rot", Name: "Phone", Kind: notifications.KindNtfy, Enabled: true,
		PrivacyMax: notifications.PrivacyGeneric, Endpoint: "https://ntfy.example.test",
		Topic: "alerts", Priority: 3, TitleFormat: "New mail", ClickLink: true,
		Fingerprint: "fp1", CreatedAt: now, UpdatedAt: now,
	}
	destPlain := `{"token":"ntfy-token-1"}`
	destSealed, err := oldCipher.Seal([]byte(destPlain), notifications.SecretAAD(dest.ID))
	if err != nil {
		t.Fatalf("seal destination: %v", err)
	}
	dest.SecretCiphertext = destSealed
	if err := core.Store.Destinations().CreateDestination(ctx, dest); err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}
	aiKeySealed, err := oldCipher.Seal([]byte("sk-rotation-secret"), domain.AIAPIKeyAAD)
	if err != nil {
		t.Fatalf("seal ai key: %v", err)
	}
	if err := core.Store.AIConfig().PutAIConfig(ctx, &domain.AIConfig{
		BaseURL: "https://ai.example.test/v1", APIKeyCipher: aiKeySealed,
		Model: "summary-model", UpdatedAt: now,
	}); err != nil {
		t.Fatalf("PutAIConfig: %v", err)
	}

	gmailSealed, err := oldCipher.Seal([]byte("gmail-client-secret"), "profile:oauth-client-secret:gmail")
	if err != nil {
		t.Fatalf("seal gmail secret: %v", err)
	}
	totpSealed, err := oldCipher.Seal([]byte("JBSWY3DPEHPK3PXP"), auth.TOTPSecretAAD)
	if err != nil {
		t.Fatalf("seal totp secret: %v", err)
	}
	if _, err := rt.Bootstrap().Update(func(p *bootstrap.Profile) error {
		p.OAuth = map[string]bootstrap.OAuthClientConfig{
			"gmail": {ClientID: "gmail-client", ClientSecretCipher: gmailSealed},
			"graph": {ClientID: "graph-client"},
		}
		p.TOTPEnabled = true
		p.TOTPSecretCipher = totpSealed
		return nil
	}); err != nil {
		t.Fatalf("update profile secrets: %v", err)
	}

	if _, err := rt.RotateMasterKey(ctx, "bogus", ""); err == nil || !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad mode error = %v", err)
	}
	if _, err := rt.RotateMasterKey(ctx, "import", "not-a-key"); err == nil || !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad import error = %v", err)
	}
	if key, _ := rt.Bootstrap().MasterKey(); !bytes.Equal(key, oldKey) {
		t.Fatal("failed validation changed master key")
	}

	fp, err := rt.RotateMasterKey(ctx, "generate", "")
	if err != nil {
		t.Fatalf("RotateMasterKey generate: %v", err)
	}
	newKey, err := rt.Bootstrap().MasterKey()
	if err != nil {
		t.Fatalf("MasterKey after rotate: %v", err)
	}
	if bytes.Equal(newKey, oldKey) {
		t.Fatal("master key did not change")
	}
	wantFP := hex.EncodeToString(func() []byte { s := sha256.Sum256(newKey); return s[:8] }())
	if fp != wantFP || len(fp) != 16 {
		t.Fatalf("fingerprint = %q, want %q", fp, wantFP)
	}
	newCipher, err := crypto.NewCipher(newKey)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}

	cred, err := core.Store.Mailboxes().GetCredential(ctx, mb.ID)
	if err != nil {
		t.Fatalf("GetCredential: %v", err)
	}
	if cred.Kind != "imap_smtp" {
		t.Fatalf("credential kind changed: %q", cred.Kind)
	}
	plain, err := newCipher.Open(cred.Ciphertext, "mailbox-credential:"+mb.ID)
	if err != nil || string(plain) != credPlain {
		t.Fatalf("new cipher credential open = %q err=%v", plain, err)
	}
	if _, err := oldCipher.Open(cred.Ciphertext, "mailbox-credential:"+mb.ID); err == nil {
		t.Fatal("old cipher still decrypts credential")
	}

	gotDest, err := core.Store.Destinations().GetDestination(ctx, dest.ID)
	if err != nil {
		t.Fatalf("GetDestination: %v", err)
	}
	if gotDest.Name != dest.Name || gotDest.Kind != dest.Kind || gotDest.Endpoint != dest.Endpoint ||
		gotDest.Topic != dest.Topic || gotDest.Priority != dest.Priority || !gotDest.Enabled ||
		gotDest.Fingerprint != dest.Fingerprint {
		t.Fatalf("destination metadata changed: %+v", gotDest)
	}
	plain, err = newCipher.Open(gotDest.SecretCiphertext, notifications.SecretAAD(dest.ID))
	if err != nil || string(plain) != destPlain {
		t.Fatalf("new cipher destination open = %q err=%v", plain, err)
	}
	if _, err := oldCipher.Open(gotDest.SecretCiphertext, notifications.SecretAAD(dest.ID)); err == nil {
		t.Fatal("old cipher still decrypts destination secret")
	}
	gotAI, err := core.Store.AIConfig().GetAIConfig(ctx)
	if err != nil {
		t.Fatalf("GetAIConfig: %v", err)
	}
	if plain, err := newCipher.Open(gotAI.APIKeyCipher, domain.AIAPIKeyAAD); err != nil || string(plain) != "sk-rotation-secret" {
		t.Fatalf("new cipher ai key = %q err=%v", plain, err)
	}
	if _, err := oldCipher.Open(gotAI.APIKeyCipher, domain.AIAPIKeyAAD); err == nil {
		t.Fatal("old cipher still decrypts ai key")
	}

	profile, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("Load profile: %v", err)
	}
	if plain, err := newCipher.Open(profile.OAuth["gmail"].ClientSecretCipher, "profile:oauth-client-secret:gmail"); err != nil || string(plain) != "gmail-client-secret" {
		t.Fatalf("new cipher gmail secret = %q err=%v", plain, err)
	}
	if _, err := oldCipher.Open(profile.OAuth["gmail"].ClientSecretCipher, "profile:oauth-client-secret:gmail"); err == nil {
		t.Fatal("old cipher still decrypts oauth secret")
	}
	if profile.OAuth["gmail"].ClientID != "gmail-client" || profile.OAuth["graph"].ClientID != "graph-client" || profile.OAuth["graph"].ClientSecretCipher != "" {
		t.Fatalf("oauth metadata changed: %+v", profile.OAuth)
	}
	if profile.TOTPSecretCipher == totpSealed || profile.TOTPSecretCipher == "" {
		t.Fatal("totp secret ciphertext was not rotated")
	}
	if plain, err := newCipher.Open(profile.TOTPSecretCipher, auth.TOTPSecretAAD); err != nil || string(plain) != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("new cipher totp secret = %q err=%v", plain, err)
	}
	if _, err := oldCipher.Open(profile.TOTPSecretCipher, auth.TOTPSecretAAD); err == nil {
		t.Fatal("old cipher still decrypts totp secret")
	}

	coreNow, err := rt.Core()
	if err != nil {
		t.Fatalf("Core after rotate: %v", err)
	}
	if coreNow.Cipher == oldCipher {
		t.Fatal("Core still holds old cipher")
	}
	if plain, err := coreNow.Cipher.Open(cred.Ciphertext, "mailbox-credential:"+mb.ID); err != nil || string(plain) != credPlain {
		t.Fatalf("new Core cipher failed: %q %v", plain, err)
	}

	// Import mode with an explicit key.
	fixedKey, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatalf("GenerateMasterKey: %v", err)
	}
	encoded, err := crypto.EncodeMasterKey(fixedKey)
	if err != nil {
		t.Fatalf("EncodeMasterKey: %v", err)
	}
	fp2, err := rt.RotateMasterKey(ctx, "import", encoded)
	if err != nil {
		t.Fatalf("RotateMasterKey import: %v", err)
	}
	if fp2 != masterKeyFingerprint(fixedKey) {
		t.Fatalf("import fingerprint = %q", fp2)
	}
	keyNow, err := rt.Bootstrap().MasterKey()
	if err != nil || !bytes.Equal(keyNow, fixedKey) {
		t.Fatalf("imported key mismatch err=%v", err)
	}
	coreNow, err = rt.Core()
	if err != nil {
		t.Fatalf("Core after import rotation: %v", err)
	}
	cred, err = coreNow.Store.Mailboxes().GetCredential(ctx, mb.ID)
	if err != nil {
		t.Fatalf("GetCredential after import rotation: %v", err)
	}
	if plain, err := coreNow.Cipher.Open(cred.Ciphertext, "mailbox-credential:"+mb.ID); err != nil || string(plain) != credPlain {
		t.Fatalf("cipher after import rotation failed: %q %v", plain, err)
	}
}

// rollbackAfterCallbackStore runs a transaction callback successfully and then
// forces the transaction to roll back instead of committing.
type rollbackAfterCallbackStore struct {
	domain.Store
}

func (s rollbackAfterCallbackStore) InTx(ctx context.Context, fn func(domain.Store) error) error {
	return s.Store.InTx(ctx, func(tx domain.Store) error {
		if err := fn(tx); err != nil {
			return err
		}
		return errors.New("injected commit failure")
	})
}

func TestRotateMasterKeyRollsBackOnCommitFailure(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	defer inst.close(t)
	rt := inst.rt
	core, err := rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	origStore := core.Store
	keyBefore, err := rt.Bootstrap().MasterKey()
	if err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	now := time.Now().UTC()
	mb := &domain.Mailbox{ID: "mb_rb", Name: "RB", Provider: domain.ProviderIMAP, Email: "rb@example.org", State: domain.MailboxActive, CreatedAt: now, UpdatedAt: now}
	if err := core.Store.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	plaintext := `{"imapPassword":"rb-pw"}`
	sealed, err := core.Cipher.Seal([]byte(plaintext), "mailbox-credential:"+mb.ID)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if err := core.Store.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{MailboxID: mb.ID, Kind: "imap_smtp", Ciphertext: sealed, UpdatedAt: now}); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	gmailSealed, err := core.Cipher.Seal([]byte("g-pw"), "profile:oauth-client-secret:gmail")
	if err != nil {
		t.Fatalf("seal gmail: %v", err)
	}
	totpSealed, err := core.Cipher.Seal([]byte("JBSWY3DPEHPK3PXP"), auth.TOTPSecretAAD)
	if err != nil {
		t.Fatalf("seal totp: %v", err)
	}
	if _, err := rt.Bootstrap().Update(func(p *bootstrap.Profile) error {
		p.OAuth = map[string]bootstrap.OAuthClientConfig{"gmail": {ClientID: "gid", ClientSecretCipher: gmailSealed}}
		p.TOTPEnabled = true
		p.TOTPSecretCipher = totpSealed
		return nil
	}); err != nil {
		t.Fatalf("profile update: %v", err)
	}

	core.Store = rollbackAfterCallbackStore{Store: origStore}
	_, rotErr := rt.RotateMasterKey(ctx, "generate", "")
	core.Store = origStore
	if rotErr == nil {
		t.Fatal("rotation succeeded despite commit failure")
	}
	if errors.Is(rotErr, ErrRollbackFailed) {
		t.Fatalf("rollback failed unexpectedly: %v", rotErr)
	}

	keyAfter, err := rt.Bootstrap().MasterKey()
	if err != nil || !bytes.Equal(keyAfter, keyBefore) {
		t.Fatalf("master key changed after failed rotation: err=%v", err)
	}
	cred, err := origStore.Mailboxes().GetCredential(ctx, mb.ID)
	if err != nil {
		t.Fatalf("GetCredential after rollback: %v", err)
	}
	if plain, err := core.Cipher.Open(cred.Ciphertext, "mailbox-credential:"+mb.ID); err != nil || string(plain) != plaintext {
		t.Fatalf("credential not decryptable with old cipher: %q %v", plain, err)
	}
	profile, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("Load profile after rollback: %v", err)
	}
	if profile.OAuth["gmail"].ClientSecretCipher != gmailSealed || profile.OAuth["gmail"].ClientID != "gid" {
		t.Fatal("profile oauth secret changed after rollback")
	}
	if profile.TOTPSecretCipher != totpSealed {
		t.Fatal("profile totp secret changed after rollback")
	}
	coreNow, err := rt.Core()
	if err != nil {
		t.Fatalf("Core lost after failed rotation: %v", err)
	}
	if coreNow != core || coreNow.Cipher != core.Cipher {
		t.Fatal("Core changed after failed rotation")
	}
}

func TestImportMasterKeyRestoresMissingKeyAndRejectsMismatch(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	rt := inst.rt
	core, err := rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	originalKey, err := rt.Bootstrap().MasterKey()
	if err != nil {
		t.Fatalf("MasterKey: %v", err)
	}
	profileBefore, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("Load profile: %v", err)
	}
	now := time.Now().UTC()
	mb := &domain.Mailbox{ID: "mb_imp", Name: "Imp", Provider: domain.ProviderIMAP, Email: "imp@example.org", State: domain.MailboxActive, CreatedAt: now, UpdatedAt: now}
	if err := core.Store.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	plaintext := `{"imapPassword":"import-pw"}`
	sealed, err := core.Cipher.Seal([]byte(plaintext), "mailbox-credential:"+mb.ID)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if err := core.Store.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{MailboxID: mb.ID, Kind: "imap_smtp", Ciphertext: sealed, UpdatedAt: now}); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	inst.close(t)

	if err := os.Remove(filepath.Join(inst.configDir, "master.key")); err != nil {
		t.Fatalf("remove master key: %v", err)
	}
	rt2 := mustRuntime(t, ctx, inst.configDir, &bytes.Buffer{})
	defer func() {
		if rt2 != nil {
			rt2.Close()
		}
	}()
	if !rt2.Initialized() || rt2.Ready() {
		t.Fatalf("missing key state initialized=%v ready=%v", rt2.Initialized(), rt2.Ready())
	}
	if rt2.InitError() != initErrMasterKeyUnavailable {
		t.Fatalf("InitError = %q, want master_key_unavailable", rt2.InitError())
	}
	info := rt2.RecoveryInfo()
	if info.Healthy || info.Message != initErrMasterKeyUnavailable || info.InstallationID != profileBefore.InstallationID {
		t.Fatalf("RecoveryInfo = %+v", info)
	}
	recToken, err := rt2.LocalAuth().UnlockRecovery(ctx, inst.recoveryCred, "127.0.0.1")
	if err != nil {
		t.Fatalf("UnlockRecovery with missing key: %v", err)
	}
	if _, err := rt2.LocalAuth().RecoverySession(ctx, recToken); err != nil {
		t.Fatalf("RecoverySession: %v", err)
	}

	if err := rt2.ImportMasterKey(ctx, "not-base64"); err == nil || !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("invalid import error = %v", err)
	}
	encoded, err := crypto.EncodeMasterKey(originalKey)
	if err != nil {
		t.Fatalf("EncodeMasterKey: %v", err)
	}
	if err := rt2.ImportMasterKey(ctx, encoded); err != nil {
		t.Fatalf("ImportMasterKey restore: %v", err)
	}
	if !rt2.Ready() || rt2.InitError() != "" {
		t.Fatalf("not ready after import: %q", rt2.InitError())
	}
	core2, err := rt2.Core()
	if err != nil {
		t.Fatalf("Core after import: %v", err)
	}
	cred, err := core2.Store.Mailboxes().GetCredential(ctx, mb.ID)
	if err != nil {
		t.Fatalf("GetCredential: %v", err)
	}
	if plain, err := core2.Cipher.Open(cred.Ciphertext, "mailbox-credential:"+mb.ID); err != nil || string(plain) != plaintext {
		t.Fatalf("credential decrypt failed after import: %q %v", plain, err)
	}

	// A different existing key is a conflict and must not replace master.key.
	otherKey, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatalf("GenerateMasterKey: %v", err)
	}
	otherEncoded, err := crypto.EncodeMasterKey(otherKey)
	if err != nil {
		t.Fatalf("EncodeMasterKey other: %v", err)
	}
	if err := rt2.ImportMasterKey(ctx, otherEncoded); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("mismatched import error = %v, want ErrConflict", err)
	}
	storedKey, err := rt2.Bootstrap().MasterKey()
	if err != nil || !bytes.Equal(storedKey, originalKey) {
		t.Fatalf("master key overwritten by rejected import: err=%v", err)
	}
	if err := rt2.ImportMasterKey(ctx, encoded); err != nil {
		t.Fatalf("matching import should be accepted: %v", err)
	}
}

func TestRelocateDataDirCopiesPreservesAndRequiresPause(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	defer inst.close(t)
	rt := inst.rt
	core, err := rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	content := "private attachment bytes"
	if _, _, err := core.Files.Save(ctx, "asset-1", bytes.NewReader([]byte(content)), 1024); err != nil {
		t.Fatalf("Files.Save: %v", err)
	}
	now := time.Now().UTC()
	mb := &domain.Mailbox{ID: "mb_reloc", Name: "Reloc", Provider: domain.ProviderIMAP, Email: "reloc@example.org", State: domain.MailboxActive, CreatedAt: now, UpdatedAt: now}
	if err := core.Store.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	upload, err := core.Compose.UploadFile(ctx, compose.UploadInput{
		Reader: strings.NewReader("upload bytes"), Filename: "note.txt",
		DeclaredContentType: "text/plain", MailboxID: mb.ID,
	})
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	draft, err := core.Compose.CreateDraft(ctx, compose.DraftInput{
		MailboxID: mb.ID, Mode: compose.ModePlain, Subject: "relocation",
		To: []domain.Address{{Email: "you@example.org"}}, BodyText: "hello",
		AttachmentIDs: []string{upload.ID},
	})
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}

	target1 := filepath.Join(t.TempDir(), "relocated")
	if _, err := rt.RelocateDataDir(ctx, target1); !errors.Is(err, domain.ErrConflict) || !strings.Contains(err.Error(), "workers_must_be_paused") {
		t.Fatalf("RelocateDataDir while running = %v, want pause conflict", err)
	}
	if profile, _ := rt.Bootstrap().Load(); profile.DataDir != inst.dataDir {
		t.Fatalf("failed relocate changed data dir: %q", profile.DataDir)
	}

	rt.SetPaused(true)
	defer rt.SetPaused(false)
	if _, err := rt.RelocateDataDir(ctx, "relative/path"); err == nil || !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("relative relocate error = %v", err)
	}
	if _, err := rt.RelocateDataDir(ctx, inst.dataDir); err == nil || !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("same-dir relocate error = %v", err)
	}

	copied, err := rt.RelocateDataDir(ctx, target1)
	if err != nil {
		t.Fatalf("RelocateDataDir: %v", err)
	}
	if copied != 2 {
		t.Fatalf("filesCopied = %d, want 2", copied)
	}
	profile, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("Load profile: %v", err)
	}
	if profile.DataDir != target1 {
		t.Fatalf("profile.DataDir = %q, want %q", profile.DataDir, target1)
	}
	if profile.Database.SQLitePath != inst.dbPath {
		t.Fatalf("relocate changed db path: %q", profile.Database.SQLitePath)
	}
	newCore, err := rt.Core()
	if err != nil {
		t.Fatalf("Core after relocate: %v", err)
	}
	if newCore == core {
		t.Fatal("Core was not rebuilt")
	}
	if newCore.Store != core.Store {
		t.Fatal("relocate should reuse the active database store")
	}
	if newCore.Files.Root() != filepath.Join(target1, "files") {
		t.Fatalf("new files root = %q", newCore.Files.Root())
	}
	rc, err := newCore.Files.Open("asset-1")
	if err != nil {
		t.Fatalf("open relocated file: %v", err)
	}
	buf := make([]byte, len(content))
	n, err := rc.Read(buf)
	rc.Close()
	if err != nil || n != len(content) || string(buf) != content {
		t.Fatalf("relocated content = %q n=%d err=%v", buf[:n], n, err)
	}
	fi, err := os.Stat(filepath.Join(target1, "files", "asset-1"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("relocated mode = %v err=%v", fi.Mode().Perm(), err)
	}
	if fi, err := os.Stat(filepath.Join(target1, "files")); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("target files dir mode = %v err=%v", fi.Mode().Perm(), err)
	}
	// Source is left intact.
	srcFi, err := os.Stat(filepath.Join(inst.dataDir, "files", "asset-1"))
	if err != nil || srcFi.Mode().Perm() != 0o600 {
		t.Fatalf("source file missing or changed: %v", err)
	}
	if !rt.Paused() {
		t.Fatal("relocate changed paused state")
	}
	gotDraft, gotUploads, err := newCore.Compose.GetDraft(ctx, draft.ID)
	if err != nil {
		t.Fatalf("GetDraft after relocate: %v", err)
	}
	if gotDraft.Subject != "relocation" || gotDraft.BodyText != "hello" || len(gotUploads) != 1 || gotUploads[0].ID != upload.ID {
		t.Fatalf("draft/uploads after relocate = %+v uploads=%+v", gotDraft, gotUploads)
	}
	uf, err := newCore.Files.Open(gotUploads[0].StorageKey)
	if err != nil {
		t.Fatalf("open relocated upload: %v", err)
	}
	ub, err := io.ReadAll(uf)
	_ = uf.Close()
	if err != nil || string(ub) != "upload bytes" {
		t.Fatalf("relocated upload content = %q err=%v", ub, err)
	}

	// Symlinks in the source are refused and leave the profile untouched.
	linkPath := filepath.Join(newCore.Files.Root(), "evil-link")
	if err := os.Symlink("/etc/hostname", linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	target2 := filepath.Join(t.TempDir(), "relocated2")
	if _, err := rt.RelocateDataDir(ctx, target2); err == nil {
		t.Fatal("relocate accepted symlink in source storage")
	}
	profile, err = rt.Bootstrap().Load()
	if err != nil || profile.DataDir != target1 {
		t.Fatalf("failed relocate changed profile: %+v err=%v", profile, err)
	}
	coreAfter, err := rt.Core()
	if err != nil || coreAfter != newCore {
		t.Fatalf("failed relocate replaced core: err=%v", err)
	}
}
