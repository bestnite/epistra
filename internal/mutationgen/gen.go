// Package mutationgen tracks per-mailbox local mutation generations.
//
// Provider snapshots are fetched asynchronously from the server. A snapshot
// requested before a local mutation completed must not overwrite the newer
// confirmed state when it arrives later. Callers capture Read before starting
// a provider request and check StillCurrent before applying the result. Every
// confirmed mutation bumps the mailbox generation in the same transaction as
// the cache update.
package mutationgen

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"mail/internal/domain"
)

const keyPrefix = "mutation.gen."

func key(mailboxID string) string { return keyPrefix + strings.TrimSpace(mailboxID) }

// Read returns the current mutation generation for a mailbox. Missing keys
// report generation zero.
func Read(ctx context.Context, store domain.Store, mailboxID string) (int64, error) {
	if store == nil || strings.TrimSpace(mailboxID) == "" {
		return 0, nil
	}
	raw, err := store.Meta().Get(ctx, key(mailboxID))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return 0, nil
		}
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n < 0 {
		return 0, nil
	}
	return n, nil
}

// Bump increments the mailbox mutation generation. It participates in an
// enclosing store transaction when called with a transaction-scoped Store.
func Bump(ctx context.Context, store domain.Store, mailboxID string) error {
	if store == nil || strings.TrimSpace(mailboxID) == "" {
		return nil
	}
	current, err := Read(ctx, store, mailboxID)
	if err != nil {
		return err
	}
	return store.Meta().Set(ctx, key(mailboxID), strconv.FormatInt(current+1, 10))
}

// StillCurrent reports whether expected still matches the stored generation.
func StillCurrent(ctx context.Context, store domain.Store, mailboxID string, expected int64) (bool, error) {
	current, err := Read(ctx, store, mailboxID)
	if err != nil {
		return false, err
	}
	return current == expected, nil
}
