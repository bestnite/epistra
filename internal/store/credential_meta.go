package store

import (
	"context"
	"time"
)

// CredentialMeta returns only the credential kind and revision timestamp for a
// mailbox. It never reads or returns ciphertext, so callers such as the token
// cache can cheaply verify that a cached credential still matches the stored
// envelope.
func (s *Store) CredentialMeta(ctx context.Context, mailboxID string) (kind string, updatedAt time.Time, err error) {
	var rawUpdatedAt int64
	if err := s.queryRow(ctx, `SELECT kind, updated_at
		FROM mailbox_credentials WHERE mailbox_id = ?`, mailboxID).
		Scan(&kind, &rawUpdatedAt); err != nil {
		return "", time.Time{}, mapNotFound(err)
	}
	return kind, fromMS(rawUpdatedAt), nil
}
