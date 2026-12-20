// Package crypto provides the small set of cryptographic primitives shared by
// the application: authenticated encryption for stored secrets, master-key
// encoding, password hashing, token hashing and constant-time comparison.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	// masterKeySize is the AES-256 key size.
	masterKeySize = 32
	// envelopePrefix versions the sealed token format.
	envelopePrefix = "v1:"

	// Argon2id parameters used for newly hashed passwords. They are always
	// recorded in the encoded hash so they can be changed later without
	// invalidating existing passwords.
	argonMemory      = 64 * 1024 // KiB
	argonIterations  = 3
	argonParallelism = 2
	argonSaltSize    = 16
	argonKeySize     = 32

	// Bounds used when parsing an encoded hash. They keep a corrupt or hostile
	// encoded value from requesting an excessive amount of memory or CPU.
	maxArgonMemory      = 512 * 1024 // KiB
	maxArgonIterations  = 20
	maxArgonParallelism = 16
	minArgonSaltSize    = 8
	maxArgonSaltSize    = 64
	minArgonKeySize     = 16
	maxArgonKeySize     = 64
)

var (
	errInvalidMasterKey         = errors.New("crypto: master key must be 32 bytes")
	errInvalidMasterKeyEncoding = errors.New("crypto: invalid master key encoding")
	errInvalidEnvelope          = errors.New("crypto: invalid sealed token")
	errInvalidCipher            = errors.New("crypto: cipher is not initialized")
)

// Cipher encrypts and authenticates values with AES-256-GCM. The additional
// authenticated data binds every token to its usage context.
type Cipher struct {
	aead cipher.AEAD
}

// NewCipher constructs an AES-256-GCM cipher from a 32-byte master key.
func NewCipher(masterKey []byte) (*Cipher, error) {
	if len(masterKey) != masterKeySize {
		return nil, errInvalidMasterKey
	}
	block, err := aes.NewCipher(masterKey)
	if err != nil {
		return nil, fmt.Errorf("crypto: initialize cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypto: initialize gcm: %w", err)
	}
	return &Cipher{aead: gcm}, nil
}

// GenerateMasterKey returns a random 32-byte master key.
func GenerateMasterKey() ([]byte, error) {
	key := make([]byte, masterKeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("crypto: generate master key: %w", err)
	}
	return key, nil
}

// EncodeMasterKey encodes a 32-byte master key as unpadded base64url.
func EncodeMasterKey(key []byte) (string, error) {
	if len(key) != masterKeySize {
		return "", errInvalidMasterKey
	}
	return base64.RawURLEncoding.EncodeToString(key), nil
}

// DecodeMasterKey decodes an unpadded base64url master key and validates its
// length. Malformed, padded or incorrectly sized inputs are rejected.
func DecodeMasterKey(s string) ([]byte, error) {
	if strings.ContainsAny(s, "\r\n") {
		return nil, errInvalidMasterKeyEncoding
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("crypto: decode master key: %w", err)
	}
	if len(raw) != masterKeySize {
		return nil, errInvalidMasterKey
	}
	return raw, nil
}

// Seal encrypts plaintext with AES-256-GCM, authenticating aad as additional
// data. The returned token is "v1:" followed by unpadded base64url of the
// nonce concatenated with ciphertext (including the authentication tag).
func (c *Cipher) Seal(plaintext []byte, aad string) (string, error) {
	if c == nil || c.aead == nil {
		return "", errInvalidCipher
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("crypto: generate nonce: %w", err)
	}
	sealed := c.aead.Seal(nil, nonce, plaintext, []byte(aad))
	payload := make([]byte, 0, len(nonce)+len(sealed))
	payload = append(payload, nonce...)
	payload = append(payload, sealed...)
	return envelopePrefix + base64.RawURLEncoding.EncodeToString(payload), nil
}

// Open verifies and decrypts a token produced by Seal with the same aad. Any
// malformed, truncated, tampered or wrong-key/wrong-aad token is rejected.
func (c *Cipher) Open(token, aad string) ([]byte, error) {
	if c == nil || c.aead == nil {
		return nil, errInvalidCipher
	}
	if !strings.HasPrefix(token, envelopePrefix) {
		return nil, errInvalidEnvelope
	}
	encodedPayload := strings.TrimPrefix(token, envelopePrefix)
	if strings.ContainsAny(encodedPayload, "\r\n") {
		return nil, errInvalidEnvelope
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(encodedPayload)
	if err != nil {
		return nil, errInvalidEnvelope
	}
	nonceSize := c.aead.NonceSize()
	if len(payload) < nonceSize+c.aead.Overhead() {
		return nil, errInvalidEnvelope
	}
	nonce := payload[:nonceSize]
	ciphertext := payload[nonceSize:]
	plaintext, err := c.aead.Open(nil, nonce, ciphertext, []byte(aad))
	if err != nil {
		return nil, errInvalidEnvelope
	}
	return plaintext, nil
}

// HashPassword hashes password with Argon2id and returns a self-describing PHC
// string recording the algorithm, version, parameters, salt and derived key.
func HashPassword(password string) (string, error) {
	salt := make([]byte, argonSaltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return "", fmt.Errorf("crypto: generate password salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, argonIterations, argonMemory, argonParallelism, argonKeySize)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		19,
		argonMemory,
		argonIterations,
		argonParallelism,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

// VerifyPassword reports whether password matches encoded. The derived key is
// compared in constant time. Malformed or out-of-range encodings return false.
func VerifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false
	}
	if parts[2] != "v=19" {
		return false
	}
	memory, iterations, parallelism, ok := parseArgonParams(parts[3])
	if !ok {
		return false
	}
	if strings.ContainsAny(parts[4], "\r\n") || strings.ContainsAny(parts[5], "\r\n") {
		return false
	}
	salt, err := base64.RawStdEncoding.Strict().DecodeString(parts[4])
	if err != nil || len(salt) < minArgonSaltSize || len(salt) > maxArgonSaltSize {
		return false
	}
	expected, err := base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err != nil || len(expected) < minArgonKeySize || len(expected) > maxArgonKeySize {
		return false
	}
	derived := argon2.IDKey([]byte(password), salt, iterations, memory, parallelism, uint32(len(expected)))
	return subtle.ConstantTimeCompare(derived, expected) == 1
}

func parseArgonParams(s string) (memory, iterations uint32, parallelism uint8, ok bool) {
	fields := strings.Split(s, ",")
	if len(fields) != 3 {
		return 0, 0, 0, false
	}
	seen := make(map[string]bool, 3)
	var m, t, p int
	for _, field := range fields {
		k, v, found := strings.Cut(field, "=")
		if !found || seen[k] {
			return 0, 0, 0, false
		}
		seen[k] = true
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return 0, 0, 0, false
		}
		switch k {
		case "m":
			m = n
		case "t":
			t = n
		case "p":
			p = n
		default:
			return 0, 0, 0, false
		}
	}
	if !seen["m"] || !seen["t"] || !seen["p"] {
		return 0, 0, 0, false
	}
	if m < 8 || m > maxArgonMemory || t > maxArgonIterations || p > maxArgonParallelism {
		return 0, 0, 0, false
	}
	if uint32(m) < 8*uint32(p) {
		return 0, 0, 0, false
	}
	return uint32(m), uint32(t), uint8(p), true
}

// HashToken returns the lowercase hexadecimal SHA-256 digest of raw. It is
// used to store session, state and notification-link tokens by lookup key.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ConstantTimeEqual compares two strings without data-dependent early exit on
// their contents.
func ConstantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
