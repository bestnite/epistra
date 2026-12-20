package domain

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
)

// RandomToken returns n random bytes encoded as unpadded base64url.
func RandomToken(n int) string {
	if n <= 0 {
		n = 24
	}
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// NewID returns a random, URL-safe identifier with a short type prefix.
func NewID(prefix string) string {
	if prefix == "" {
		prefix = "id"
	}
	return prefix + "_" + RandomToken(16)
}

// MessageID builds the stable opaque message key for a mailbox-scoped provider
// message id. It is deterministic so search results and webhook deep links can
// reopen the same message before it ever enters the local recent cache.
func MessageID(mailboxID, providerID string) string {
	return "m_" + base64.RawURLEncoding.EncodeToString([]byte(mailboxID+"\x00"+providerID))
}

// ParseMessageID is the inverse of MessageID.
func ParseMessageID(id string) (mailboxID, providerID string, err error) {
	if !strings.HasPrefix(id, "m_") {
		return "", "", errors.New("invalid message id")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(id, "m_"))
	if err != nil {
		return "", "", errors.New("invalid message id")
	}
	parts := strings.SplitN(string(raw), "\x00", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", errors.New("invalid message id")
	}
	return parts[0], parts[1], nil
}
