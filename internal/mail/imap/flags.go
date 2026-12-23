package imap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/emersion/go-imap/v2"

	"mail/internal/domain"
)

const flagSnapshotBatch = 500

const condStoreVersionPrefix = "condstore:v1:"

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
	return a.folderFlagSnapshotOnConn(sess, folder, selected)
}

// FolderFlagSnapshotIfChanged returns a folder flag snapshot only when the
// folder's lightweight flag version differs from since or force is true.
// Servers with CONDSTORE use HIGHESTMODSEQ from SELECT: an unchanged version
// costs zero SEARCH/FETCH commands, and a changed version fetches only flags
// with MODSEQ greater than the stored version via CHANGEDSINCE. Servers
// without CONDSTORE fall back to the exact UNSEEN/FLAGGED UID set hash.
// Callers persist the returned version for the next pass; an error leaves the
// stored version untouched so it retries.
func (a *adapter) FolderFlagSnapshotIfChanged(ctx context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error) {
	folder := resolveFolder(folderID)
	sess, err := a.connectIMAP(ctx)
	if err != nil {
		return domain.FolderFlagSnapshot{}, "", false, err
	}
	defer sess.close()
	condStore := false
	if caps := sess.client.Caps(); caps != nil && caps.Has(imap.CapCondStore) {
		condStore = true
	}
	selected, err := a.selectFlagFolder(sess, folder, condStore)
	if err != nil {
		return domain.FolderFlagSnapshot{}, "", false, err
	}
	if condStore && selected.HighestModSeq > 0 {
		version := formatCondStoreVersion(folder, selected)
		if !force && since != "" && since == version {
			return domain.FolderFlagSnapshot{}, version, false, nil
		}
		if !force && since != "" {
			if previous, ok := parseCondStoreVersion(since); ok &&
				previous.folderTag == folderVersionTag(folder) &&
				previous.uidValidity == selected.UIDValidity &&
				selected.HighestModSeq > previous.highestModSeq {
				snapshot, derr := folderFlagSnapshotChangedSince(sess, folder, selected, previous.highestModSeq)
				if derr == nil {
					if len(snapshot.Flags) == 0 && previous.uidNext == selected.UIDNext {
						if previous.numMessages == selected.NumMessages {
							return snapshot, version, false, nil
						}
						if cerr := fillSnapshotCounts(sess, folder, &snapshot); cerr != nil {
							return domain.FolderFlagSnapshot{}, "", false, cerr
						}
						return snapshot, version, true, nil
					}
					if len(snapshot.Flags) > 0 {
						if cerr := fillSnapshotCounts(sess, folder, &snapshot); cerr != nil {
							return domain.FolderFlagSnapshot{}, "", false, cerr
						}
						return snapshot, version, true, nil
					}
					// UIDNEXT advanced but CHANGEDSINCE returned no rows;
					// do not trust a partial server delta, rescan below.
				} else if !errors.Is(derr, domain.ErrUnsupported) {
					return domain.FolderFlagSnapshot{}, "", false, derr
				}
				// A server that advertises CONDSTORE but rejects CHANGEDSINCE,
				// or a suspect empty delta, must not make flag updates
				// disappear; rescan exactly below.
				snapshot, ferr := a.folderFlagSnapshotOnConn(sess, folder, selected)
				if ferr != nil {
					return domain.FolderFlagSnapshot{}, "", false, ferr
				}
				return snapshot, version, true, nil
			}
		}
		snapshot, ferr := a.folderFlagSnapshotOnConn(sess, folder, selected)
		if ferr != nil {
			return domain.FolderFlagSnapshot{}, "", false, ferr
		}
		return snapshot, version, true, nil
	}
	version, err := folderFlagVersion(sess, folder, selected)
	if err != nil {
		return domain.FolderFlagSnapshot{}, "", false, err
	}
	if !force && since != "" && version == since {
		return domain.FolderFlagSnapshot{}, version, false, nil
	}
	snapshot, err := a.folderFlagSnapshotOnConn(sess, folder, selected)
	if err != nil {
		return domain.FolderFlagSnapshot{}, "", false, err
	}
	return snapshot, version, true, nil
}

// selectFlagFolder enables CONDSTORE on SELECT/EXAMINE when advertised. If a
// server advertises CONDSTORE but rejects the select parameter, fall back to a
// plain read-only select so flag syncing still works through exact SEARCH.
func (a *adapter) selectFlagFolder(sess *imapSession, folder string, condStore bool) (*imap.SelectData, error) {
	options := &imap.SelectOptions{ReadOnly: true}
	if condStore {
		options.CondStore = true
	}
	selected, err := sess.client.Select(folder, options).Wait()
	if err == nil && selected != nil {
		return selected, nil
	}
	if err == nil {
		return nil, domain.Errorf(domain.ErrUnavailable, "imap select failed")
	}
	normalized := normalizeIMAPError(sess.ctx, err)
	if condStore && errors.Is(normalized, domain.ErrUnsupported) {
		selected, retryErr := sess.client.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
		if retryErr != nil {
			return nil, normalizeIMAPError(sess.ctx, retryErr)
		}
		if selected == nil {
			return nil, domain.Errorf(domain.ErrUnavailable, "imap select failed")
		}
		return selected, nil
	}
	return nil, normalized
}

type condStoreVersion struct {
	folderTag     string
	uidValidity   uint32
	uidNext       imap.UID
	numMessages   uint32
	highestModSeq uint64
}

func folderVersionTag(folder string) string {
	sum := sha256.Sum256([]byte(folder))
	return hex.EncodeToString(sum[:6])
}

func formatCondStoreVersion(folder string, selected *imap.SelectData) string {
	return fmt.Sprintf("%s%s:%d:%d:%d:%d", condStoreVersionPrefix, folderVersionTag(folder),
		selected.UIDValidity, uint32(selected.UIDNext), selected.NumMessages, selected.HighestModSeq)
}

func parseCondStoreVersion(version string) (condStoreVersion, bool) {
	raw, ok := strings.CutPrefix(version, condStoreVersionPrefix)
	if !ok {
		return condStoreVersion{}, false
	}
	parts := strings.Split(raw, ":")
	if len(parts) != 5 {
		return condStoreVersion{}, false
	}
	validity, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil {
		return condStoreVersion{}, false
	}
	uidNext, err := strconv.ParseUint(parts[2], 10, 32)
	if err != nil {
		return condStoreVersion{}, false
	}
	numMessages, err := strconv.ParseUint(parts[3], 10, 32)
	if err != nil {
		return condStoreVersion{}, false
	}
	modSeq, err := strconv.ParseUint(parts[4], 10, 64)
	if err != nil || modSeq == 0 {
		return condStoreVersion{}, false
	}
	return condStoreVersion{
		folderTag:     parts[0],
		uidValidity:   uint32(validity),
		uidNext:       imap.UID(uidNext),
		numMessages:   uint32(numMessages),
		highestModSeq: modSeq,
	}, true
}

// folderFlagSnapshotChangedSince fetches only messages whose flags changed
// after sinceModSeq. Unchanged UIDs are not fetched, so counts are obtained
// separately with one lightweight STATUS when there are changed messages.
func folderFlagSnapshotChangedSince(sess *imapSession, folder string, selected *imap.SelectData, sinceModSeq uint64) (domain.FolderFlagSnapshot, error) {
	var all imap.UIDSet
	all.AddRange(1, 0)
	bufs, err := sess.client.Fetch(all, &imap.FetchOptions{
		UID:          true,
		Flags:        true,
		ChangedSince: sinceModSeq,
	}).Collect()
	if err != nil {
		return domain.FolderFlagSnapshot{}, normalizeIMAPError(sess.ctx, err)
	}
	snapshot := domain.FolderFlagSnapshot{
		Flags: make([]domain.MessageFlagState, 0, len(bufs)),
	}
	seen := make(map[imap.UID]bool, len(bufs))
	for _, buf := range bufs {
		if buf == nil || buf.UID == 0 || seen[buf.UID] {
			continue
		}
		seen[buf.UID] = true
		unread, flagged := flagsForState(buf.Flags)
		snapshot.Flags = append(snapshot.Flags, domain.MessageFlagState{
			ProviderID: encodeProviderID(folder, selected.UIDValidity, buf.UID),
			Unread:     unread,
			Flagged:    flagged,
		})
	}
	return snapshot, nil
}

func fillSnapshotCounts(sess *imapSession, folder string, snapshot *domain.FolderFlagSnapshot) error {
	status, err := sess.client.Status(folder, &imap.StatusOptions{
		NumMessages: true,
		NumUnseen:   true,
	}).Wait()
	if err != nil {
		if sess.ctx.Err() != nil {
			return normalizeIMAPError(sess.ctx, err)
		}
		// Counts are auxiliary to the flag delta; a server that rejects
		// STATUS must not block applying changed flags.
		return nil
	}
	if status == nil || status.NumMessages == nil || status.NumUnseen == nil {
		return nil
	}
	snapshot.CountsKnown = true
	snapshot.TotalCount = int(*status.NumMessages)
	snapshot.UnreadCount = int(*status.NumUnseen)
	return nil
}

func folderFlagVersion(sess *imapSession, folder string, selected *imap.SelectData) (string, error) {
	unseen, err := searchUIDs(sess, &imap.SearchCriteria{NotFlag: []imap.Flag{imap.FlagSeen}})
	if err != nil {
		return "", err
	}
	flagged, err := searchUIDs(sess, &imap.SearchCriteria{Flag: []imap.Flag{imap.FlagFlagged}})
	if err != nil {
		return "", err
	}
	h := sha256.New()
	fmt.Fprintf(h, "v1:%d:%s:%d:%d:%d|u", len(folder), folder,
		selected.UIDValidity, uint32(selected.UIDNext), selected.NumMessages)
	for _, uid := range unseen {
		fmt.Fprintf(h, ",%d", uint32(uid))
	}
	h.Write([]byte("|f"))
	for _, uid := range flagged {
		fmt.Fprintf(h, ",%d", uint32(uid))
	}
	return "v1:" + hex.EncodeToString(h.Sum(nil)), nil
}

func (a *adapter) folderFlagSnapshotOnConn(sess *imapSession, folder string, selected *imap.SelectData) (domain.FolderFlagSnapshot, error) {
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
