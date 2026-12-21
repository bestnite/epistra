package imap

import (
	"context"
	"sort"
	"strings"

	"github.com/emersion/go-imap/v2"

	"mail/internal/domain"
)

// ReconcileHeaderIndex compares the cached folder rows with the server's
// current UID/flag state. It returns full metadata (including raw headers) for
// new or flag-changed messages and removals for vanished UIDs. A UIDVALIDITY
// change asks the caller to rebuild the folder baseline.
func (a *adapter) ReconcileHeaderIndex(ctx context.Context, folderID string, known []domain.MessageMeta) (domain.HeaderReconcileResult, error) {
	folder := resolveFolder(folderID)
	res := domain.HeaderReconcileResult{Events: []domain.SyncEvent{}}
	knownByID := make(map[string]domain.MessageMeta, len(known))
	refs := make([]msgRef, 0, len(known))
	for i := range known {
		m := known[i]
		if strings.TrimSpace(m.ProviderID) == "" {
			continue
		}
		ref, err := decodeProviderID(m.ProviderID)
		if err != nil {
			continue
		}
		knownByID[m.ProviderID] = m
		refs = append(refs, ref)
	}
	sess, err := a.connectIMAP(ctx)
	if err != nil {
		return res, err
	}
	defer sess.close()
	selected, err := a.selectFolder(sess, folder, true)
	if err != nil {
		return res, err
	}
	for i := range refs {
		if refs[i].UIDValidity != selected.UIDValidity {
			res.NeedRebuild = true
			res.RebuildReason = "uidvalidity_changed"
			return res, nil
		}
	}
	allUIDs, err := searchUIDs(sess, &imap.SearchCriteria{})
	if err != nil {
		return res, err
	}
	serverFlags := make(map[imap.UID][]imap.Flag, len(allUIDs))
	if len(allUIDs) > 0 {
		var set imap.UIDSet
		for _, uid := range allUIDs {
			set.AddNum(uid)
		}
		bufs, ferr := sess.client.Fetch(set, &imap.FetchOptions{UID: true, Flags: true}).Collect()
		if ferr != nil {
			return res, normalizeIMAPError(sess.ctx, ferr)
		}
		for _, buf := range bufs {
			if buf == nil || buf.UID == 0 {
				continue
			}
			serverFlags[buf.UID] = append([]imap.Flag(nil), buf.Flags...)
		}
	}
	serverIDs := make(map[string]bool, len(serverFlags))
	fetchUIDs := make([]imap.UID, 0)
	for uid, flags := range serverFlags {
		providerID := encodeProviderID(folder, selected.UIDValidity, uid)
		serverIDs[providerID] = true
		existing, ok := knownByID[providerID]
		if !ok {
			fetchUIDs = append(fetchUIDs, uid)
			continue
		}
		unread, flagged := true, false
		for _, f := range flags {
			switch f {
			case imap.FlagSeen:
				unread = false
			case imap.FlagFlagged:
				flagged = true
			}
		}
		if unread != existing.Unread || flagged != existing.Flagged {
			fetchUIDs = append(fetchUIDs, uid)
		}
	}
	for providerID := range knownByID {
		if !serverIDs[providerID] {
			res.Events = append(res.Events, domain.SyncEvent{
				Kind:       domain.SyncEventRemove,
				ProviderID: providerID,
				FolderIDs:  []string{folder},
				Reason:     "vanished",
			})
		}
	}
	sort.Slice(fetchUIDs, func(i, j int) bool { return fetchUIDs[i] > fetchUIDs[j] })
	const reconcileBatch = 100
	for start := 0; start < len(fetchUIDs); start += reconcileBatch {
		end := start + reconcileBatch
		if end > len(fetchUIDs) {
			end = len(fetchUIDs)
		}
		metas, merr := a.fetchMetas(sess, folder, selected.UIDValidity, fetchUIDs[start:end])
		if merr != nil {
			return res, merr
		}
		for i := range metas {
			m := metas[i]
			res.Events = append(res.Events, domain.SyncEvent{
				Kind:    domain.SyncEventUpdate,
				Message: &m,
				Reason:  "reconcile",
			})
		}
	}
	return res, nil
}
