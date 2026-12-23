package app

import (
	"errors"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"mail/internal/crypto"
)

func validateAbsoluteCleanPath(path string) error {
	if path == "" {
		return errors.New("path is required")
	}
	if !utf8.ValidString(path) || strings.ContainsRune(path, 0) || containsControl(path) {
		return errors.New("path must not contain NUL or control characters")
	}
	if !filepath.IsAbs(path) {
		return errors.New("path must be absolute")
	}
	if filepath.Clean(path) != path {
		return errors.New("path must be clean")
	}
	return nil
}

func containsControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func (r *Runtime) cipherFromBootstrap() (*crypto.Cipher, error) {
	key, err := r.bs.MasterKey()
	if err != nil {
		return nil, err
	}
	return crypto.NewCipher(key)
}
