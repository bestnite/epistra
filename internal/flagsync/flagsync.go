// Package flagsync applies provider flag snapshots to local message metadata
// and folder counts without creating arrival records or notifications.
package flagsync

import (
	"context"
	"errors"
	"strings"
	"time"

	"mail/internal/domain"
)

// Result reports what one snapshot changed locally.
type Result struct {
	FlagsChanged  int
	CountsChanged bool
	Changed       bool
}

// Applier owns the transactional diff between a provider snapshot and the
// local message flags.
type Applier struct {
	Store Store
	Now   func() time.Time
}

// Store is the persistence subset needed by the applier.
type Store interface {
	InTx(ctx context.Context, fn func(domain.Store) error) error
	Messages() domain.MessageRepo
	Folders() domain.FolderRepo
}

func (a Applier) now() time.Time {
	if a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

// Apply matches snapshot entries by provider id against messages already in
// the folder. Unknown ids are left to the normal new-mail and indexing flows;
// concurrent local deletions are ignored because the next snapshot corrects
// any remaining mismatch.
func (a Applier) Apply(ctx context.Context, mailboxID, folderID string, snapshot domain.FolderFlagSnapshot) (Result, error) {
	var result Result
	err := a.Store.InTx(ctx, func(st domain.Store) error {
		rows, err := st.Messages().ListMessageFlags(ctx, mailboxID, folderID)
		if err != nil {
			return err
		}
		byProviderID := make(map[string]domain.MessageFlagRow, len(rows))
		for _, row := range rows {
			if row.ProviderID != "" {
				byProviderID[row.ProviderID] = row
			}
		}
		for _, next := range snapshot.Flags {
			row, ok := byProviderID[next.ProviderID]
			if !ok || (row.Unread == next.Unread && row.Flagged == next.Flagged) {
				continue
			}
			if err := st.Messages().UpdateFlags(ctx, row.ID, next.Unread, next.Flagged); err != nil {
				if errors.Is(err, domain.ErrNotFound) {
					continue
				}
				return err
			}
			result.FlagsChanged++
		}
		result.Changed = result.FlagsChanged > 0
		if snapshot.CountsKnown {
			current, err := st.Folders().GetFolder(ctx, mailboxID, folderID)
			if errors.Is(err, domain.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			countsDiffer := !current.CountsKnown ||
				current.TotalCount != snapshot.TotalCount || current.UnreadCount != snapshot.UnreadCount
			if countsDiffer {
				if err := st.Folders().UpdateFolderCounts(ctx, mailboxID, folderID,
					snapshot.TotalCount, snapshot.UnreadCount, true, a.now()); err != nil {
					return err
				}
				result.CountsChanged = true
			}
		}
		result.Changed = result.FlagsChanged > 0 || result.CountsChanged
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}

// SyncFolderCounts refreshes locally stored folder counts from the provider's
// folder list without touching names, roles or memberships. Folders whose
// provider response omits counts are left unchanged.
func SyncFolderCounts(ctx context.Context, store Store, folders []domain.Folder, mailboxID string, now time.Time) (bool, error) {
	changed := false
	err := store.InTx(ctx, func(st domain.Store) error {
		current, err := st.Folders().ListFolders(ctx, mailboxID)
		if err != nil {
			return err
		}
		byProvider := make(map[string]domain.Folder, len(current))
		for _, f := range current {
			byProvider[f.ProviderID] = f
		}
		for _, next := range folders {
			if !next.CountsKnown || strings.TrimSpace(next.ProviderID) == "" {
				continue
			}
			cur, ok := byProvider[next.ProviderID]
			if !ok || (cur.CountsKnown && cur.TotalCount == next.TotalCount && cur.UnreadCount == next.UnreadCount) {
				continue
			}
			if err := st.Folders().UpdateFolderCounts(ctx, mailboxID, next.ProviderID,
				next.TotalCount, next.UnreadCount, true, now.UTC()); err != nil {
				return err
			}
			changed = true
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}
