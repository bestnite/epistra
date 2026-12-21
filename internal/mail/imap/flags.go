package imap

import (
	"context"

	"github.com/emersion/go-imap/v2"

	"mail/internal/domain"
)

const flagSnapshotBatch = 500

func flagsForState(flags []imap.Flag) (unread, flagged bool) {
	unread = true
	for _, flag := range flags {
		switch flag {
		case imap.FlagSeen:
			unread = false
		case imap.FlagFlagged:
			flagged = true
		}
	}
	return unread, flagged
}

// FolderFlagSnapshot reads every current UID and FLAGS pair in one read-only
// folder session. It fetches no headers, bodies or envelopes.
func (a *adapter) FolderFlagSnapshot(ctx context.Context, folderID string) (domain.FolderFlagSnapshot, error) {
	folder := resolveFolder(folderID)
	sess, err := a.connectIMAP(ctx)
	if err != nil {
		return domain.FolderFlagSnapshot{}, err
	}
	defer sess.close()
	selected, err := a.selectFolder(sess, folder, true)
	if err != nil {
		return domain.FolderFlagSnapshot{}, err
	}
	uids, err := searchUIDs(sess, &imap.SearchCriteria{})
	if err != nil {
		return domain.FolderFlagSnapshot{}, err
	}
	flagsByUID := make(map[imap.UID][]imap.Flag, len(uids))
	for start := 0; start < len(uids); start += flagSnapshotBatch {
		end := start + flagSnapshotBatch
		if end > len(uids) {
			end = len(uids)
		}
		var set imap.UIDSet
		for _, uid := range uids[start:end] {
			set.AddNum(uid)
		}
		bufs, ferr := sess.client.Fetch(set, &imap.FetchOptions{UID: true, Flags: true}).Collect()
		if ferr != nil {
			return domain.FolderFlagSnapshot{}, normalizeIMAPError(sess.ctx, ferr)
		}
		for _, buf := range bufs {
			if buf == nil || buf.UID == 0 {
				continue
			}
			flagsByUID[buf.UID] = append([]imap.Flag(nil), buf.Flags...)
		}
	}
	snapshot := domain.FolderFlagSnapshot{
		Flags: make([]domain.MessageFlagState, 0, len(flagsByUID)),
	}
	unreadCount := 0
	for _, uid := range uids {
		flags, ok := flagsByUID[uid]
		if !ok {
			continue
		}
		unread, flagged := flagsForState(flags)
		if unread {
			unreadCount++
		}
		snapshot.Flags = append(snapshot.Flags, domain.MessageFlagState{
			ProviderID: encodeProviderID(folder, selected.UIDValidity, uid),
			Unread:     unread,
			Flagged:    flagged,
		})
	}
	// A concurrent expunge between SEARCH and FETCH makes the snapshot
	// incomplete; still apply the observed flag rows, but never publish partial
	// counts as authoritative.
	if len(flagsByUID) == len(uids) {
		snapshot.CountsKnown = true
		snapshot.TotalCount = len(uids)
		snapshot.UnreadCount = unreadCount
	}
	return snapshot, nil
}
