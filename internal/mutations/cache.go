package mutations

import (
	"context"
	"errors"
	"time"

	"mail/internal/domain"
)

type folderCountDelta struct {
	unread int
	total  int
}

func addFolderCountDelta(deltas map[string]folderCountDelta, providerID string, unread, total int) {
	if providerID == "" {
		return
	}
	cur := deltas[providerID]
	cur.unread += unread
	cur.total += total
	deltas[providerID] = cur
}

// MaintainCache keeps the local confirmed cache consistent after the provider
// accepted a mutation. targetFolderID is the resolved provider folder id for
// move, add_label and remove_label. Folder counts are shifted in the same step
// so sidebar badges reflect local changes before the next flagsync, which
// remains the authoritative source.
//
// It is best-effort for folder adjustments (missing/unknown folders are
// ignored) and returns storage errors from message flag/membership updates so
// the worker can record a cache maintenance failure without retrying the
// provider operation.
func MaintainCache(ctx context.Context, st domain.Store, id, mailboxID, op, targetFolderID string) error {
	if st == nil {
		return nil
	}
	switch op {
	case "read", "unread", "flag", "unflag":
		return maintainFlagCache(ctx, st, id, mailboxID, op)
	case "archive", "trash", "junk", "not_junk", "remove_label":
		if meta := cachedMutationMeta(ctx, st, id, mailboxID); meta != nil {
			deltas := removeFromFoldersDelta(meta)
			applyFolderCountDeltas(ctx, st, mailboxID, deltas)
		}
		return ignoreNotFound(st.Messages().DeleteMessage(ctx, id))
	case "move":
		if meta := cachedMutationMeta(ctx, st, id, mailboxID); meta != nil {
			deltas := removeFromFoldersDelta(meta)
			addFolderCountDelta(deltas, targetFolderID, messageUnreadDelta(meta), 1)
			applyFolderCountDeltas(ctx, st, mailboxID, deltas)
		}
		return ignoreNotFound(st.Messages().DeleteMessage(ctx, id))
	case "add_label":
		if targetFolderID == "" {
			return nil
		}
		meta := cachedMutationMeta(ctx, st, id, mailboxID)
		if meta == nil {
			return nil
		}
		for _, folderID := range meta.FolderIDs {
			if folderID == targetFolderID {
				return nil
			}
		}
		deltas := map[string]folderCountDelta{}
		addFolderCountDelta(deltas, targetFolderID, messageUnreadDelta(meta), 1)
		applyFolderCountDeltas(ctx, st, mailboxID, deltas)
		next := append(append([]string(nil), meta.FolderIDs...), targetFolderID)
		return ignoreNotFound(st.Messages().SetFolderMembership(ctx, id, next))
	}
	return nil
}

func ignoreNotFound(err error) error {
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	return err
}

// MaintainCacheForProvider applies provider-specific membership semantics
// where the generic move/archive model does not match the provider behavior.
// Gmail operations are label changes rather than folder moves.
func MaintainCacheForProvider(ctx context.Context, st domain.Store, providerKind, id, mailboxID, op, targetFolderID string) error {
	if st == nil {
		return nil
	}
	if providerKind != "gmail" {
		return MaintainCache(ctx, st, id, mailboxID, op, targetFolderID)
	}
	switch op {
	case "read", "unread", "flag", "unflag":
		return maintainFlagCache(ctx, st, id, mailboxID, op)
	case "archive":
		return maintainGmailMembership(ctx, st, id, mailboxID, []string{"INBOX"}, nil)
	case "trash", "junk", "not_junk":
		// Keep the existing row-eviction behavior for trash/junk destinations;
		// the next provider sync reconciles the exact Gmail label set.
		return MaintainCache(ctx, st, id, mailboxID, op, targetFolderID)
	case "move":
		if targetFolderID == "" {
			return nil
		}
		remove := []string{}
		if targetFolderID != "INBOX" {
			remove = append(remove, "INBOX")
		}
		return maintainGmailMembership(ctx, st, id, mailboxID, remove, []string{targetFolderID})
	case "add_label":
		if targetFolderID == "" {
			return nil
		}
		return maintainGmailMembership(ctx, st, id, mailboxID, nil, []string{targetFolderID})
	case "remove_label":
		if targetFolderID == "" {
			return nil
		}
		return maintainGmailMembership(ctx, st, id, mailboxID, []string{targetFolderID}, nil)
	default:
		return MaintainCache(ctx, st, id, mailboxID, op, targetFolderID)
	}
}

func maintainFlagCache(ctx context.Context, st domain.Store, id, mailboxID, op string) error {
	meta, gerr := st.Messages().GetMessage(ctx, id)
	if gerr != nil || meta == nil || meta.MailboxID != mailboxID {
		return nil
	}
	unread, flagged := meta.Unread, meta.Flagged
	switch op {
	case "read":
		unread = false
	case "unread":
		unread = true
	case "flag":
		flagged = true
	case "unflag":
		flagged = false
	}
	if err := st.Messages().UpdateFlags(ctx, id, unread, flagged); err != nil {
		return err
	}
	if unread != meta.Unread {
		delta := -1
		if unread {
			delta = 1
		}
		now := time.Now().UTC()
		for _, folderID := range meta.FolderIDs {
			_ = st.Folders().AdjustFolderUnread(ctx, mailboxID, folderID, delta, now)
		}
	}
	return nil
}

func maintainGmailMembership(ctx context.Context, st domain.Store, id, mailboxID string, remove, add []string) error {
	meta := cachedMutationMeta(ctx, st, id, mailboxID)
	if meta == nil {
		return nil
	}
	removeSet := make(map[string]bool, len(remove))
	for _, folderID := range remove {
		if folderID != "" {
			removeSet[folderID] = true
		}
	}
	oldSet := make(map[string]bool, len(meta.FolderIDs))
	for _, folderID := range meta.FolderIDs {
		oldSet[folderID] = true
	}
	nextIDs := make([]string, 0, len(meta.FolderIDs)+len(add))
	nextSet := make(map[string]bool, len(meta.FolderIDs)+len(add))
	for _, folderID := range meta.FolderIDs {
		if removeSet[folderID] {
			continue
		}
		if !nextSet[folderID] {
			nextSet[folderID] = true
			nextIDs = append(nextIDs, folderID)
		}
	}
	for _, folderID := range add {
		if folderID == "" || nextSet[folderID] {
			continue
		}
		nextSet[folderID] = true
		nextIDs = append(nextIDs, folderID)
	}
	changed := len(nextIDs) != len(meta.FolderIDs)
	if !changed {
		for i := range nextIDs {
			if nextIDs[i] != meta.FolderIDs[i] {
				changed = true
				break
			}
		}
	}
	if !changed {
		return nil
	}
	unread := messageUnreadDelta(meta)
	deltas := map[string]folderCountDelta{}
	for folderID := range oldSet {
		if !nextSet[folderID] {
			addFolderCountDelta(deltas, folderID, -unread, -1)
		}
	}
	for folderID := range nextSet {
		if !oldSet[folderID] {
			addFolderCountDelta(deltas, folderID, unread, 1)
		}
	}
	applyFolderCountDeltas(ctx, st, mailboxID, deltas)
	if len(nextIDs) == 0 {
		return ignoreNotFound(st.Messages().DeleteMessage(ctx, id))
	}
	return ignoreNotFound(st.Messages().SetFolderMembership(ctx, id, nextIDs))
}

func cachedMutationMeta(ctx context.Context, st domain.Store, id, mailboxID string) *domain.MessageMeta {
	meta, err := st.Messages().GetMessage(ctx, id)
	if err != nil || meta == nil || meta.MailboxID != mailboxID {
		return nil
	}
	return meta
}

func messageUnreadDelta(meta *domain.MessageMeta) int {
	if meta.Unread {
		return 1
	}
	return 0
}

func removeFromFoldersDelta(meta *domain.MessageMeta) map[string]folderCountDelta {
	deltas := make(map[string]folderCountDelta)
	unread := -messageUnreadDelta(meta)
	for _, folderID := range meta.FolderIDs {
		addFolderCountDelta(deltas, folderID, unread, -1)
	}
	return deltas
}

func applyFolderCountDeltas(ctx context.Context, st domain.Store, mailboxID string, deltas map[string]folderCountDelta) {
	now := time.Now().UTC()
	for providerID, d := range deltas {
		if d.unread == 0 && d.total == 0 {
			continue
		}
		_ = st.Folders().AdjustFolderCounts(ctx, mailboxID, providerID, d.unread, d.total, now)
	}
}
