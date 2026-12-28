// Package flagsync applies provider flag snapshots to local message metadata
// and folder counts without creating arrival records or notifications.
package flagsync

import (
	"context"
	"errors"
	"strings"
	"time"

	"mail/internal/domain"
	"mail/internal/mutationgen"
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
		return a.applyTx(ctx, st, mailboxID, folderID, snapshot, &result)
	})
	if err != nil {
		return Result{}, err
	}
	return result, nil
}

// ApplyIfCurrent is Apply guarded by the mailbox mutation generation captured
// before the provider request. When another mutation has completed since then,
// the snapshot is stale and is skipped without touching local state.
func (a Applier) ApplyIfCurrent(ctx context.Context, mailboxID, folderID string, snapshot domain.FolderFlagSnapshot, expectedGen int64) (Result, bool, error) {
	var result Result
	current := false
	err := a.Store.InTx(ctx, func(st domain.Store) error {
		ok, err := mutationgen.StillCurrent(ctx, st, mailboxID, expectedGen)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if err := a.applyTx(ctx, st, mailboxID, folderID, snapshot, &result); err != nil {
			return err
		}
		current = true
		return nil
	})
	if err != nil {
		return Result{}, false, err
	}
	if !current {
		return Result{}, false, nil
	}
	return result, true, nil
}

func (a Applier) applyTx(ctx context.Context, st domain.Store, mailboxID, folderID string, snapshot domain.FolderFlagSnapshot, result *Result) error {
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
}

// SyncFolderCounts refreshes locally stored folder counts from the provider's
// folder list without touching names, roles or memberships. Folders whose
// provider response omits counts are left unchanged.
func SyncFolderCounts(ctx context.Context, store Store, folders []domain.Folder, mailboxID string, now time.Time) (bool, error) {
	changed := false
	err := store.InTx(ctx, func(st domain.Store) error {
		var err error
		changed, err = applyFolderCountsTx(ctx, st, folders, mailboxID, now)
		return err
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// SyncFolderCountsIfCurrent applies provider folder counts only when the
// mailbox mutation generation captured before the provider request is still
// current. Stale counts are skipped and the caller can retry on its next pass.
func SyncFolderCountsIfCurrent(ctx context.Context, store Store, folders []domain.Folder, mailboxID string, expectedGen int64, now time.Time) (bool, bool, error) {
	changed := false
	current := false
	err := store.InTx(ctx, func(st domain.Store) error {
		ok, err := mutationgen.StillCurrent(ctx, st, mailboxID, expectedGen)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		changed, err = applyFolderCountsTx(ctx, st, folders, mailboxID, now)
		if err != nil {
			return err
		}
		current = true
		return nil
	})
	if err != nil {
		return false, false, err
	}
	if !current {
		return false, false, nil
	}
	return changed, true, nil
}

func applyFolderCountsTx(ctx context.Context, st domain.Store, folders []domain.Folder, mailboxID string, now time.Time) (bool, error) {
	changed := false
	current, err := st.Folders().ListFolders(ctx, mailboxID)
	if err != nil {
		return false, err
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
			return false, err
		}
		changed = true
	}
	return changed, nil
}
