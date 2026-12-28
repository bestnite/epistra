package app

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"mail/internal/auth"
	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/files"
	"mail/internal/notifications"
)

// ErrRollbackFailed is returned when a failed master-key rotation also failed
// to restore the previous master key or profile secret fields.
var ErrRollbackFailed = errors.New("master key rotation rollback failed")

// RotateMasterKey re-encrypts every recoverable secret under a newly generated
// or imported 32-byte master key. All database ciphertext updates run in one
// transaction and the new master key and profile secret fields are persisted
// before commit; on commit failure the previous key and profile are restored.
// The returned fingerprint is the first 16 lowercase hex characters of
// SHA-256(newKey). Pending OAuth authorization states are intentionally not
// rotated and become invalid, requiring a fresh authorization.
func (r *Runtime) RotateMasterKey(ctx context.Context, mode, importedKey string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	releaseGate := r.EnterExclusive()
	defer releaseGate()
	r.opMu.Lock()
	defer r.opMu.Unlock()
	r.mu.RLock()
	core := r.core
	closed := r.closed
	cat := r.initErr
	r.mu.RUnlock()
	if closed || core == nil {
		if cat == "" {
			cat = "unavailable"
		}
		return "", fmt.Errorf("%w: %s", domain.ErrUnavailable, cat)
	}
	oldCipher := core.Cipher
	if oldCipher == nil {
		return "", fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrMasterKeyUnavailable)
	}
	oldKey, err := r.bs.MasterKey()
	if err != nil {
		return "", fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrMasterKeyUnavailable)
	}
	oldProfile, err := r.bs.Load()
	if err != nil {
		return "", fmt.Errorf("app: load profile: %w", err)
	}

	var newKey []byte
	switch mode {
	case "generate":
		newKey, err = crypto.GenerateMasterKey()
		if err != nil {
			return "", fmt.Errorf("app: generate master key: %w", err)
		}
	case "import":
		decoded, derr := crypto.DecodeMasterKey(strings.TrimSpace(importedKey))
		if derr != nil {
			return "", domain.WrapField("masterKey", "master key must be a valid base64url-encoded 32-byte value")
		}
		newKey = decoded
	default:
		return "", domain.WrapField("mode", `mode must be "generate" or "import"`)
	}
	newCipher, err := crypto.NewCipher(newKey)
	if err != nil {
		return "", fmt.Errorf("app: initialize cipher: %w", err)
	}

	st := core.Store
	now := time.Now().UTC()

	mailboxes, err := st.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return "", fmt.Errorf("app: list mailboxes: %w", err)
	}
	type credUpdate struct {
		cred *domain.MailboxCredential
	}
	var credUpdates []credUpdate
	for i := range mailboxes {
		mb := mailboxes[i]
		cred, err := st.Mailboxes().GetCredential(ctx, mb.ID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				continue
			}
			return "", fmt.Errorf("app: load mailbox credential: %w", err)
		}
		if cred == nil || cred.Ciphertext == "" {
			continue
		}
		plain, err := oldCipher.Open(cred.Ciphertext, "mailbox-credential:"+mb.ID)
		if err != nil {
			return "", fmt.Errorf("app: master key rotation failed: credential_decryption_failed")
		}
		sealed, err := newCipher.Seal(plain, "mailbox-credential:"+mb.ID)
		if err != nil {
			return "", fmt.Errorf("app: master key rotation failed: credential_encryption_failed")
		}
		cp := *cred
		cp.MailboxID = mb.ID
		cp.Ciphertext = sealed
		cp.UpdatedAt = now
		credUpdates = append(credUpdates, credUpdate{cred: &cp})
	}

	dests, err := st.Destinations().ListDestinations(ctx)
	if err != nil {
		return "", fmt.Errorf("app: list destinations: %w", err)
	}
	var destUpdates []*domain.Destination
	for i := range dests {
		d := dests[i]
		if d.SecretCiphertext == "" {
			continue
		}
		aad := notifications.SecretAAD(d.ID)
		plain, err := oldCipher.Open(d.SecretCiphertext, aad)
		if err != nil {
			return "", fmt.Errorf("app: master key rotation failed: destination_secret_decryption_failed")
		}
		sealed, err := newCipher.Seal(plain, aad)
		if err != nil {
			return "", fmt.Errorf("app: master key rotation failed: destination_secret_encryption_failed")
		}
		cp := d
		cp.SecretCiphertext = sealed
		cp.UpdatedAt = now
		destUpdates = append(destUpdates, &cp)
	}

	var aiConfigUpdate *domain.AIConfig
	aiCfg, err := st.AIConfig().GetAIConfig(ctx)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return "", fmt.Errorf("app: load ai config: %w", err)
	}
	if aiCfg != nil && aiCfg.APIKeyCipher != "" {
		plain, err := oldCipher.Open(aiCfg.APIKeyCipher, domain.AIAPIKeyAAD)
		if err != nil {
			return "", fmt.Errorf("app: master key rotation failed: ai_secret_decryption_failed")
		}
		sealed, err := newCipher.Seal(plain, domain.AIAPIKeyAAD)
		if err != nil {
			return "", fmt.Errorf("app: master key rotation failed: ai_secret_encryption_failed")
		}
		cp := *aiCfg
		cp.APIKeyCipher = sealed
		aiConfigUpdate = &cp
	}

	newOAuth := make(map[string]bootstrap.OAuthClientConfig, len(oldProfile.OAuth))
	for provider, cfg := range oldProfile.OAuth {
		out := cfg
		if cfg.ClientSecretCipher != "" {
			aad := "profile:oauth-client-secret:" + provider
			plain, err := oldCipher.Open(cfg.ClientSecretCipher, aad)
			if err != nil {
				return "", fmt.Errorf("app: master key rotation failed: profile_secret_decryption_failed")
			}
			sealed, err := newCipher.Seal(plain, aad)
			if err != nil {
				return "", fmt.Errorf("app: master key rotation failed: profile_secret_encryption_failed")
			}
			out.ClientSecretCipher = sealed
		}
		newOAuth[provider] = out
	}

	var newTOTPSecretCipher string
	if oldProfile.TOTPSecretCipher != "" {
		plain, err := oldCipher.Open(oldProfile.TOTPSecretCipher, auth.TOTPSecretAAD)
		if err != nil {
			return "", fmt.Errorf("app: master key rotation failed: totp_secret_decryption_failed")
		}
		sealed, err := newCipher.Seal(plain, auth.TOTPSecretAAD)
		if err != nil {
			return "", fmt.Errorf("app: master key rotation failed: totp_secret_encryption_failed")
		}
		newTOTPSecretCipher = sealed
	}

	newCore, err := r.assembleCore(oldProfile, st, newCipher, core.Files)
	if err != nil {
		return "", fmt.Errorf("app: master key rotation failed: assemble services: %w", err)
	}

	prevPaused := r.Paused()
	r.SetPaused(true)
	defer r.SetPaused(prevPaused)

	var (
		profileSaved  bool
		keySaved      bool
		savedOldOAuth map[string]string
		savedOldTOTP  string
	)
	txErr := st.InTx(ctx, func(tx domain.Store) error {
		if err := notifications.RotateVAPIDKey(ctx, tx.Meta(),
			func(ciphertext, aad string) ([]byte, error) { return oldCipher.Open(ciphertext, aad) },
			func(plaintext []byte, aad string) (string, error) { return newCipher.Seal(plaintext, aad) },
		); err != nil {
			return fmt.Errorf("app: master key rotation failed: %w", err)
		}
		for _, cu := range credUpdates {
			if err := tx.Mailboxes().PutCredential(ctx, cu.cred); err != nil {
				return err
			}
		}
		for _, du := range destUpdates {
			if err := tx.Destinations().UpdateDestination(ctx, du); err != nil {
				return err
			}
		}
		if aiConfigUpdate != nil {
			if err := tx.AIConfig().PutAIConfig(ctx, aiConfigUpdate); err != nil {
				return err
			}
		}
		if _, err := r.bs.Update(func(p *bootstrap.Profile) error {
			if !reflect.DeepEqual(p.OAuth, oldProfile.OAuth) {
				return fmt.Errorf("%w: profile changed during rotation", domain.ErrConflict)
			}
			if oldProfile.TOTPSecretCipher != "" && p.TOTPSecretCipher != oldProfile.TOTPSecretCipher {
				return fmt.Errorf("%w: profile changed during rotation", domain.ErrConflict)
			}
			savedOldOAuth = make(map[string]string, len(p.OAuth))
			for prov, cfg := range p.OAuth {
				savedOldOAuth[prov] = cfg.ClientSecretCipher
			}
			savedOldTOTP = p.TOTPSecretCipher
			if p.OAuth == nil {
				p.OAuth = make(map[string]bootstrap.OAuthClientConfig)
			}
			for prov, cfg := range newOAuth {
				current := p.OAuth[prov]
				current.ClientSecretCipher = cfg.ClientSecretCipher
				p.OAuth[prov] = current
			}
			if newTOTPSecretCipher != "" {
				p.TOTPSecretCipher = newTOTPSecretCipher
			}
			return nil
		}); err != nil {
			return err
		}
		profileSaved = true
		if err := r.bs.SaveMasterKey(newKey); err != nil {
			return err
		}
		keySaved = true
		return nil
	})
	if txErr != nil {
		restoreErr := r.restoreRotation(oldKey, profileSaved, keySaved, savedOldOAuth, savedOldTOTP)
		if restoreErr != nil {
			return "", fmt.Errorf("%w: %v (rotation error: %v)", ErrRollbackFailed, restoreErr, txErr)
		}
		return "", fmt.Errorf("app: master key rotation failed: %w", txErr)
	}

	r.installCore(newCore, true)
	return masterKeyFingerprint(newKey), nil
}

func masterKeyFingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:8])
}

func (r *Runtime) restoreRotation(oldKey []byte, profileSaved, keySaved bool, oldOAuth map[string]string, oldTOTP string) error {
	var errs []error
	if profileSaved {
		if _, err := r.bs.Update(func(p *bootstrap.Profile) error {
			for prov, ct := range oldOAuth {
				if p.OAuth == nil {
					p.OAuth = make(map[string]bootstrap.OAuthClientConfig)
				}
				cfg := p.OAuth[prov]
				cfg.ClientSecretCipher = ct
				p.OAuth[prov] = cfg
			}
			p.TOTPSecretCipher = oldTOTP
			return nil
		}); err != nil {
			errs = append(errs, err)
		}
	}
	if keySaved {
		if err := r.bs.SaveMasterKey(oldKey); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ImportMasterKey restores a missing master key from an encoded 32-byte key,
// or accepts a matching existing key. A different existing key is rejected
// with domain.ErrConflict; use RotateMasterKey instead. After a successful
// import the Core is reinitialized from the stored profile and any remaining
// database problem is reported sanitized via domain.ErrUnavailable.
func (r *Runtime) ImportMasterKey(ctx context.Context, encoded string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	releaseGate := r.EnterExclusive()
	defer releaseGate()
	r.opMu.Lock()
	defer r.opMu.Unlock()
	r.mu.RLock()
	closed := r.closed
	existingCore := r.core
	r.mu.RUnlock()
	if closed {
		return fmt.Errorf("%w: runtime is closed", domain.ErrUnavailable)
	}
	exists, err := r.bs.Exists()
	if err != nil {
		return fmt.Errorf("app: inspect bootstrap profile: %w", err)
	}
	if !exists {
		return fmt.Errorf("%w: installation is not initialized", domain.ErrConflict)
	}
	if _, err := r.bs.Load(); err != nil {
		return fmt.Errorf("app: load bootstrap profile: %w", err)
	}
	key, err := crypto.DecodeMasterKey(strings.TrimSpace(encoded))
	if err != nil || len(key) != 32 {
		return domain.WrapField("masterKey", "master key must be a valid base64url-encoded 32-byte value")
	}
	existingKey, keyErr := r.bs.MasterKey()
	switch {
	case keyErr == nil:
		if subtle.ConstantTimeCompare(existingKey, key) != 1 {
			return fmt.Errorf("%w: a different master key is already configured", domain.ErrConflict)
		}
		if existingCore != nil {
			return nil
		}
	case errors.Is(keyErr, bootstrap.ErrNotInitialized):
		if err := r.bs.SaveMasterKey(key); err != nil {
			return fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrMasterKeyUnavailable)
		}
	default:
		return fmt.Errorf("%w: master key file is invalid", domain.ErrConflict)
	}
	r.initializeFromProfile(ctx)
	if !r.Ready() {
		cat := r.InitError()
		if cat == "" {
			cat = initErrMasterKeyUnavailable
		}
		return fmt.Errorf("%w: %s", domain.ErrUnavailable, cat)
	}
	return nil
}

// RelocateDataDir copies private storage files to newDir/files, preserves
// modes (0600 files, 0700 directories), refuses symlinks, leaves the source
// intact, updates the profile DataDir and rebuilds the Core with the new files
// store. Workers must be paused before calling.
func (r *Runtime) RelocateDataDir(ctx context.Context, newDir string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	releaseGate := r.EnterExclusive()
	defer releaseGate()
	r.opMu.Lock()
	defer r.opMu.Unlock()
	r.mu.RLock()
	core := r.core
	closed := r.closed
	cat := r.initErr
	r.mu.RUnlock()
	if closed || core == nil {
		if cat == "" {
			cat = "unavailable"
		}
		return 0, fmt.Errorf("%w: %s", domain.ErrUnavailable, cat)
	}
	if !r.Paused() {
		return 0, fmt.Errorf("%w: workers_must_be_paused", domain.ErrConflict)
	}
	r.stopCoreWorkers(core)
	swapped := false
	defer func() {
		if !swapped {
			r.startCoreWorkers(core)
		}
	}()
	if err := validateAbsoluteCleanPath(newDir); err != nil {
		return 0, &domain.ValidationError{Fields: []domain.FieldError{{Field: "dataDir", Message: err.Error()}}}
	}
	profile, err := r.loadInitializedProfile()
	if err != nil {
		return 0, err
	}
	if newDir == profile.DataDir {
		return 0, &domain.ValidationError{Fields: []domain.FieldError{{Field: "dataDir", Message: "new data directory must differ from the current data directory"}}}
	}
	sourceRoot := core.Files.Root()
	if sourceRoot == "" {
		sourceRoot = filepath.Join(profile.DataDir, "files")
	}
	targetRoot := filepath.Join(newDir, "files")
	if err := checkRelocationOverlap(sourceRoot, targetRoot); err != nil {
		return 0, &domain.ValidationError{Fields: []domain.FieldError{{Field: "dataDir", Message: err.Error()}}}
	}
	if fi, err := os.Stat(newDir); err == nil {
		if !fi.IsDir() {
			return 0, &domain.ValidationError{Fields: []domain.FieldError{{Field: "dataDir", Message: "target data directory is not a directory"}}}
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(newDir, 0o700); err != nil {
			return 0, fmt.Errorf("%w: data_dir_unwritable", domain.ErrUnavailable)
		}
	} else {
		return 0, fmt.Errorf("%w: data_dir_unwritable", domain.ErrUnavailable)
	}
	tf, err := os.CreateTemp(newDir, ".mail-relocate-check-*")
	if err != nil {
		return 0, fmt.Errorf("%w: data_dir_unwritable", domain.ErrUnavailable)
	}
	tname := tf.Name()
	_ = tf.Close()
	_ = os.Remove(tname)

	if err := validateSourceTree(sourceRoot); err != nil {
		return 0, err
	}
	copied, err := copyTree(ctx, sourceRoot, targetRoot)
	if err != nil {
		return copied, err
	}
	if _, err := r.bs.Update(func(p *bootstrap.Profile) error {
		p.DataDir = newDir
		return nil
	}); err != nil {
		return copied, fmt.Errorf("%w: %s", domain.ErrUnavailable, msgProfileSaveFailed)
	}
	fs, err := files.New(targetRoot)
	if err != nil {
		if rerr := r.revertDataDir(profile.DataDir); rerr != nil {
			return copied, fmt.Errorf("%w: %v", ErrRollbackFailed, rerr)
		}
		return copied, fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrStorageUnavailable)
	}
	newProfile := *profile
	newProfile.DataDir = newDir
	newCore, err := r.assembleCore(&newProfile, core.Store, core.Cipher, fs)
	if err != nil {
		if rerr := r.revertDataDir(profile.DataDir); rerr != nil {
			return copied, fmt.Errorf("%w: %v", ErrRollbackFailed, rerr)
		}
		return copied, fmt.Errorf("%w: %s", domain.ErrUnavailable, initErrStorageUnavailable)
	}
	r.installCore(newCore, true)
	swapped = true
	return copied, nil
}

func (r *Runtime) revertDataDir(oldDir string) error {
	_, err := r.bs.Update(func(p *bootstrap.Profile) error {
		p.DataDir = oldDir
		return nil
	})
	return err
}

func checkRelocationOverlap(sourceRoot, targetRoot string) error {
	rel, err := filepath.Rel(sourceRoot, targetRoot)
	if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
		return errors.New("target files directory must not be inside the current files directory")
	}
	rel, err = filepath.Rel(targetRoot, sourceRoot)
	if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))) {
		return errors.New("target files directory must not contain the current files directory")
	}
	return nil
}

func validateSourceTree(root string) error {
	fi, err := os.Lstat(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("%w: source storage unavailable", domain.ErrUnavailable)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: source storage is not a directory", domain.ErrConflict)
	}
	return filepath.WalkDir(root, func(path string, d iofs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("%w: inspect source storage", domain.ErrUnavailable)
		}
		if path == root {
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("%w: inspect source storage", domain.ErrUnavailable)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlinks are refused in file storage", domain.ErrConflict)
		}
		if info.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: non-regular file refused in file storage", domain.ErrConflict)
		}
		return nil
	})
}

func copyTree(ctx context.Context, sourceRoot, targetRoot string) (int, error) {
	if err := os.MkdirAll(targetRoot, 0o700); err != nil {
		return 0, fmt.Errorf("%w: data_dir_unwritable", domain.ErrUnavailable)
	}
	if err := os.Chmod(targetRoot, 0o700); err != nil {
		return 0, fmt.Errorf("%w: data_dir_unwritable", domain.ErrUnavailable)
	}
	if _, err := os.Lstat(sourceRoot); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("%w: source storage unavailable", domain.ErrUnavailable)
	}
	copied := 0
	err := filepath.WalkDir(sourceRoot, func(path string, d iofs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("%w: read source storage", domain.ErrUnavailable)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == sourceRoot {
			return nil
		}
		rel, err := filepath.Rel(sourceRoot, path)
		if err != nil {
			return fmt.Errorf("%w: read source storage", domain.ErrUnavailable)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("%w: read source storage", domain.ErrUnavailable)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlinks are refused in file storage", domain.ErrConflict)
		}
		target := filepath.Join(targetRoot, rel)
		if info.IsDir() {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return fmt.Errorf("%w: data_dir_unwritable", domain.ErrUnavailable)
			}
			if err := os.Chmod(target, 0o700); err != nil {
				return fmt.Errorf("%w: data_dir_unwritable", domain.ErrUnavailable)
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: non-regular file refused in file storage", domain.ErrConflict)
		}
		if err := copyFileAtomic(path, target); err != nil {
			return err
		}
		copied++
		return nil
	})
	if err != nil {
		return copied, err
	}
	return copied, nil
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("%w: read source storage", domain.ErrUnavailable)
	}
	defer in.Close()
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("%w: data_dir_unwritable", domain.ErrUnavailable)
	}
	tmp, err := os.CreateTemp(dir, ".copy-*")
	if err != nil {
		return fmt.Errorf("%w: data_dir_unwritable", domain.ErrUnavailable)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("%w: data_dir_unwritable", domain.ErrUnavailable)
	}
	if _, err := io.Copy(tmp, in); err != nil {
		cleanup()
		return fmt.Errorf("%w: copy storage file", domain.ErrUnavailable)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("%w: copy storage file", domain.ErrUnavailable)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("%w: copy storage file", domain.ErrUnavailable)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("%w: copy storage file", domain.ErrUnavailable)
	}
	return nil
}
