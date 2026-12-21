package sync

import (
	"context"
	"strings"

	"mail/internal/domain"
)

// ClearCache clears cached mail metadata, folders and sync checkpoints for one
// mailbox while preserving the arrival ledger, drafts and uploads. The next
// scheduled sync performs a silent baseline refill (no alerts because the
// ledger is kept). Stored message headers are removed by the message cascade.
func (s *Scheduler) ClearCache(ctx context.Context, mailboxID string) error {
	if strings.TrimSpace(mailboxID) == "" {
		return domain.NewFieldError("mailboxId", "mailboxId is required")
	}
	if _, err := s.store.Mailboxes().GetMailbox(ctx, mailboxID); err != nil {
		return err
	}
	run, err := s.beginExclusive(ctx, mailboxID)
	if err != nil {
		return err
	}
	var runErr error
	defer func() { s.finishRun(mailboxID, run, runErr) }()
	runErr = s.store.InTx(ctx, func(st domain.Store) error {
		if err := st.Messages().DeleteMessagesByMailbox(ctx, mailboxID); err != nil {
			return err
		}
		if err := st.Folders().DeleteFolders(ctx, mailboxID); err != nil {
			return err
		}
		return st.SyncStates().DeleteSyncStates(ctx, mailboxID)
	})
	return runErr
}

// RebuildCache clears cached metadata and checkpoints, flags a possible
// notification gap and immediately re-baselines silently from a fresh provider
// boundary. The arrival ledger is preserved so no old alerts are replayed.
func (s *Scheduler) RebuildCache(ctx context.Context, mailboxID string) error {
	if strings.TrimSpace(mailboxID) == "" {
		return domain.NewFieldError("mailboxId", "mailboxId is required")
	}
	if s.isPaused() {
		return newSyncError("paused")
	}
	mb, err := s.store.Mailboxes().GetMailbox(ctx, mailboxID)
	if err != nil {
		return err
	}
	run, err := s.beginExclusive(ctx, mailboxID)
	if err != nil {
		return err
	}
	s.markRebuildRun(mailboxID)
	var runErr error
	defer func() { s.finishRun(mailboxID, run, runErr) }()
	err = s.store.InTx(ctx, func(st domain.Store) error {
		if err := st.Messages().DeleteMessagesByMailbox(ctx, mailboxID); err != nil {
			return err
		}
		if err := st.Folders().DeleteFolders(ctx, mailboxID); err != nil {
			return err
		}
		if err := st.SyncStates().DeleteSyncStates(ctx, mailboxID); err != nil {
			return err
		}
		return st.Meta().Set(ctx, gapKey(mailboxID), "user_rebuild")
	})
	if err != nil {
		runErr = err
		return err
	}
	if !isActive(mb) {
		// Metadata is reset and the gap marker stays until the mailbox is active
		// and the next baseline consumes it.
		return nil
	}
	runErr = s.execMailboxRun(ctx, mb)
	return runErr
}
