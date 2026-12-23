package imap

import (
	"context"

	"github.com/emersion/go-imap/v2"

	"mail/internal/domain"
)

const imapBatchFlagChunk = 500

var _ domain.BatchMutator = (*adapter)(nil)

func imapFlagStoreSpec(op string) (imap.StoreFlagsOp, imap.Flag, bool) {
	switch op {
	case "read":
		return imap.StoreFlagsAdd, imap.FlagSeen, true
	case "unread":
		return imap.StoreFlagsDel, imap.FlagSeen, true
	case "flag":
		return imap.StoreFlagsAdd, imap.FlagFlagged, true
	case "unflag":
		return imap.StoreFlagsDel, imap.FlagFlagged, true
	}
	return 0, "", false
}

// MutateBatch applies one mutation to several messages. Pure flag operations
// are grouped by folder, validated against UIDVALIDITY and stored with one
// UID STORE per chunk of a UID set; other operations fall back to the
// existing per-message mutation path (reusing any active session).
func (a *adapter) MutateBatch(ctx context.Context, providerIDs []string, m domain.Mutation) ([]error, error) {
	if len(providerIDs) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	results := make([]error, len(providerIDs))
	refs := make([]msgRef, len(providerIDs))
	valid := make([]bool, len(providerIDs))
	for i, providerID := range providerIDs {
		ref, err := decodeProviderID(providerID)
		if err != nil {
			results[i] = err
			continue
		}
		refs[i] = ref
		valid[i] = true
	}

	if storeOp, flag, ok := imapFlagStoreSpec(m.Op); ok {
		return a.mutateFlagBatch(ctx, results, refs, valid, storeOp, flag), nil
	}
	if err := validateIMAPMutation(m); err != nil {
		for i := range providerIDs {
			if valid[i] {
				results[i] = err
			}
		}
		return results, nil
	}
	for i := range providerIDs {
		if !valid[i] {
			continue
		}
		results[i] = a.mutateRef(ctx, refs[i], m)
	}
	return results, nil
}

func (a *adapter) mutateFlagBatch(ctx context.Context, results []error, refs []msgRef, valid []bool, storeOp imap.StoreFlagsOp, flag imap.Flag) []error {
	processed := make([]bool, len(refs))
	type folderGroup struct {
		folder string
		items  []int
	}
	groupIndex := make(map[string]int)
	var groups []folderGroup
	for i := range refs {
		if !valid[i] {
			processed[i] = true
			continue
		}
		gi, ok := groupIndex[refs[i].Folder]
		if !ok {
			gi = len(groups)
			groupIndex[refs[i].Folder] = gi
			groups = append(groups, folderGroup{folder: refs[i].Folder})
		}
		groups[gi].items = append(groups[gi].items, i)
	}

	sessionErr := a.withIMAPSession(ctx, func(sess *imapSession) error {
		for _, group := range groups {
			selected, err := a.selectFolder(sess, group.folder, false)
			if err != nil {
				for _, idx := range group.items {
					results[idx] = err
					processed[idx] = true
				}
				if shouldResetIMAPSession(err, sess) {
					return err
				}
				continue
			}
			active := make([]int, 0, len(group.items))
			for _, idx := range group.items {
				if refs[idx].UIDValidity != selected.UIDValidity {
					results[idx] = domain.Errorf(domain.ErrNotFound, "message reference is no longer valid")
					processed[idx] = true
					continue
				}
				active = append(active, idx)
			}
			for start := 0; start < len(active); start += imapBatchFlagChunk {
				end := start + imapBatchFlagChunk
				if end > len(active) {
					end = len(active)
				}
				var set imap.UIDSet
				for _, idx := range active[start:end] {
					set.AddNum(imap.UID(refs[idx].UID))
				}
				if err := a.storeFlags(sess, set, storeOp, flag); err != nil {
					for _, idx := range active[start:end] {
						results[idx] = err
						processed[idx] = true
					}
					if shouldResetIMAPSession(err, sess) || sess.ctx.Err() != nil {
						return err
					}
					continue
				}
				for _, idx := range active[start:end] {
					processed[idx] = true
				}
			}
		}
		return nil
	})
	if sessionErr != nil {
		for i := range refs {
			if valid[i] && !processed[i] {
				results[i] = sessionErr
				processed[i] = true
			}
		}
	}
	for i := range refs {
		if valid[i] && !processed[i] {
			results[i] = domain.Errorf(domain.ErrUnavailable, "imap batch mutation was not applied")
		}
	}
	return results
}
