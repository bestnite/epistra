package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"mail/internal/domain"
)

// PruneNotifyFallbackDestination removes destinationID from every stored
// notifications.fallbackDestinationIds list (global and per-mailbox). It runs
// against the caller's store so destination deletion can prune references in
// the same transaction. Rows that do not reference destinationID are left
// untouched.
func PruneNotifyFallbackDestination(ctx context.Context, st domain.Store, destinationID string) error {
	if st == nil || st.Settings() == nil {
		return nil
	}
	repo := st.Settings()
	type scopeOwner struct {
		scope Scope
		owner string
	}
	targets := []scopeOwner{{scope: ScopeGlobal, owner: "global"}}
	if mbRepo := st.Mailboxes(); mbRepo != nil {
		mailboxes, err := mbRepo.ListMailboxes(ctx)
		if err != nil {
			return err
		}
		for _, mb := range mailboxes {
			targets = append(targets, scopeOwner{scope: ScopeMailbox, owner: mb.ID})
		}
	}
	now := time.Now().UTC()
	for _, target := range targets {
		row, err := repo.Get(ctx, string(target.scope), target.owner, KeyNotifyFallback)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		ids, err := decodeStringList(json.RawMessage(row.Value))
		if err != nil {
			return fmt.Errorf("settings: invalid stored fallback destinations for %s: %w", target.owner, err)
		}
		kept := make([]string, 0, len(ids))
		changed := false
		for _, id := range ids {
			if id == destinationID {
				changed = true
				continue
			}
			kept = append(kept, id)
		}
		if !changed {
			continue
		}
		encoded, err := json.Marshal(kept)
		if err != nil {
			return err
		}
		row.Value = string(encoded)
		row.UpdatedAt = now
		if err := repo.Put(ctx, row); err != nil {
			return err
		}
	}
	return nil
}
