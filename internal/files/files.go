// Package files stores private mail attachment and signature bytes under one
// owner-controlled directory. Keys are opaque server-generated names; callers
// never pass user paths.
package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	// ErrInvalidKey rejects keys that could escape the storage root or name a
	// hidden file.
	ErrInvalidKey = errors.New("invalid file key")
	// ErrTooLarge reports that a stream exceeded the caller's maxBytes budget.
	ErrTooLarge = errors.New("file exceeds size limit")
)

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// Store is a private flat file store rooted at one directory. Files are
// written atomically with mode 0600 and opened without following symlinks.
type Store struct {
	root string
}

// New creates the root directory if needed and resolves it to a canonical
// absolute path so later joins cannot escape through a symlinked root.
func New(root string) (*Store, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("files: empty root")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("files: resolve root: %w", err)
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, fmt.Errorf("files: create root: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("files: resolve root: %w", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, fmt.Errorf("files: stat root: %w", err)
	}
	if !info.IsDir() {
		return nil, errors.New("files: root is not a directory")
	}
	return &Store{root: resolved}, nil
}

// Root returns the canonical storage root.
func (s *Store) Root() string {
	if s == nil {
		return ""
	}
	return s.root
}

func (s *Store) path(key string) (string, error) {
	if s == nil || s.root == "" {
		return "", errors.New("files: store not initialized")
	}
	if !keyPattern.MatchString(key) || strings.Contains(key, "..") {
		return "", ErrInvalidKey
	}
	p := filepath.Join(s.root, key)
	if filepath.Dir(p) != s.root {
		return "", ErrInvalidKey
	}
	return p, nil
}

// Save streams r into key atomically. It enforces maxBytes (must be positive)
// and returns the byte count and hex SHA-256 of the stored content. Existing
// content for key is replaced only after the full write succeeds.
func (s *Store) Save(ctx context.Context, key string, r io.Reader, maxBytes int64) (int64, string, error) {
	if s == nil {
		return 0, "", errors.New("files: store not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if maxBytes <= 0 {
		return 0, "", ErrTooLarge
	}
	if r == nil {
		return 0, "", errors.New("files: nil reader")
	}
	p, err := s.path(key)
	if err != nil {
		return 0, "", err
	}
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}

	tmp, err := os.CreateTemp(s.root, ".tmp-*")
	if err != nil {
		return 0, "", fmt.Errorf("files: create temp: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return 0, "", fmt.Errorf("files: chmod temp: %w", err)
	}

	h := sha256.New()
	lr := &limitReader{r: r, remaining: maxBytes}
	buf := make([]byte, 32*1024)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			cleanup()
			return 0, "", err
		}
		n, rerr := lr.Read(buf)
		if n > 0 {
			if _, werr := tmp.Write(buf[:n]); werr != nil {
				cleanup()
				return 0, "", fmt.Errorf("files: write temp: %w", werr)
			}
			h.Write(buf[:n])
			written += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			cleanup()
			if errors.Is(rerr, ErrTooLarge) {
				return 0, "", ErrTooLarge
			}
			return 0, "", fmt.Errorf("files: read source: %w", rerr)
		}
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return 0, "", fmt.Errorf("files: sync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return 0, "", fmt.Errorf("files: close temp: %w", err)
	}

	// Refuse to replace a symlink at the destination.
	if info, lerr := os.Lstat(p); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			_ = os.Remove(tmpName)
			return 0, "", ErrInvalidKey
		}
	} else if !os.IsNotExist(lerr) {
		_ = os.Remove(tmpName)
		return 0, "", fmt.Errorf("files: stat destination: %w", lerr)
	}
	if err := os.Rename(tmpName, p); err != nil {
		_ = os.Remove(tmpName)
		return 0, "", fmt.Errorf("files: commit file: %w", err)
	}
	return written, hex.EncodeToString(h.Sum(nil)), nil
}

// Open returns a read-seek handle to a stored regular file. Symlinks and
// non-regular entries are rejected.
func (s *Store) Open(key string) (io.ReadSeekCloser, error) {
	p, err := s.path(key)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, ErrInvalidKey
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !finfo.Mode().IsRegular() {
		_ = f.Close()
		return nil, ErrInvalidKey
	}
	return f, nil
}

// Delete removes a stored file. A missing file is treated as already deleted.
func (s *Store) Delete(key string) error {
	p, err := s.path(key)
	if err != nil {
		return err
	}
	info, err := os.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return ErrInvalidKey
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Exists reports whether key names a regular file in the store.
func (s *Store) Exists(key string) bool {
	p, err := s.path(key)
	if err != nil {
		return false
	}
	info, err := os.Lstat(p)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0
}

// Size returns the stored size of key.
func (s *Store) Size(key string) (int64, error) {
	p, err := s.path(key)
	if err != nil {
		return 0, err
	}
	info, err := os.Lstat(p)
	if err != nil {
		return 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return 0, ErrInvalidKey
	}
	return info.Size(), nil
}

// limitReader yields at most remaining bytes and then ErrTooLarge so callers
// can distinguish "exactly at limit" from "over limit".
type limitReader struct {
	r         io.Reader
	remaining int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.remaining < 0 {
		return 0, ErrTooLarge
	}
	if int64(len(p)) > l.remaining+1 {
		p = p[:l.remaining+1]
	}
	n, err := l.r.Read(p)
	if int64(n) > l.remaining {
		// More bytes exist than allowed.
		return 0, ErrTooLarge
	}
	l.remaining -= int64(n)
	return n, err
}
