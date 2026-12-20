package sync

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

type retentionRecord struct {
	Days      int       `json:"days"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type backfillRecord struct {
	Days             int       `json:"days"`
	OldestReceivedAt time.Time `json:"oldestReceivedAt,omitempty"`
	Complete         bool      `json:"complete"`
	Error            string    `json:"error,omitempty"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

type backfillOutcome struct {
	Attempted        bool
	Complete         bool
	OldestReceivedAt time.Time
	Error            string
	Skipped          string
}

// RetentionResult reports the pruning and possible silent backfill for one
// mailbox.
type RetentionResult struct {
	MailboxID         string    `json:"mailboxId"`
	RetentionDays     int       `json:"retentionDays"`
	Pruned            int64     `json:"pruned"`
	BackfillAttempted bool      `json:"backfillAttempted,omitempty"`
	BackfillComplete  bool      `json:"backfillComplete,omitempty"`
	BackfillOldest    time.Time `json:"backfillOldest,omitempty"`
	BackfillError     string    `json:"backfillError,omitempty"`
	BackfillSkipped   string    `json:"backfillSkipped,omitempty"`
}

// RetentionReport summarizes one RunRetention pass.
type RetentionReport struct {
	Mailboxes int               `json:"mailboxes"`
	Pruned    int64             `json:"pruned"`
	Backfills int               `json:"backfills,omitempty"`
	Results   []RetentionResult `json:"results"`
}

// RunRetention prunes cached message metadata older than each mailbox's
// effective cache.retentionDays while never touching drafts, uploads or the
// arrival ledger. When a mailbox's retention increased since the last recorded
// pass, it performs a silent Inbox backfill covering the newly retained window:
// older pages are cached and recorded in the arrival ledger as "old" so they
// can never trigger notification jobs. A failed backfill keeps the previous
// recorded retention so the next pass retries it.
func (s *Scheduler) RunRetention(ctx context.Context, now time.Time) (RetentionReport, error) {
	if now.IsZero() {
		now = s.clock()
	}
	report := RetentionReport{Results: []RetentionResult{}}
	if err := s.refreshLimits(ctx); err != nil {
		return report, err
	}
	mailboxes, err := s.store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return report, err
	}
	report.Mailboxes = len(mailboxes)
	for i := range mailboxes {
		mb := mailboxes[i]
		days, err := s.settingsInt(ctx, mb.ID, settings.KeyRetentionDays, 30, 1, 365)
		if err != nil {
			return report, err
		}
		cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
		pruned, err := s.store.Messages().PruneMessages(ctx, mb.ID, cutoff)
		if err != nil {
			return report, err
		}
		report.Pruned += pruned
		res := RetentionResult{MailboxID: mb.ID, RetentionDays: days, Pruned: pruned}

		rec, hasRec, err := s.loadRetentionRecord(ctx, mb.ID)
		if err != nil {
			return report, err
		}
		switch {
		case !hasRec:
			if err := s.saveRetentionRecord(ctx, mb.ID, days, now); err != nil {
				return report, err
			}
		case days > rec.Days:
			if s.isPaused() {
				res.BackfillSkipped = "paused"
				break
			}
			if !isActive(&mb) {
				res.BackfillSkipped = "mailbox_inactive"
				break
			}
			outcome, err := s.attemptBackfill(ctx, &mb, now, days)
			if err != nil {
				return report, err
			}
			res.BackfillAttempted = outcome.Attempted
			res.BackfillComplete = outcome.Complete
			res.BackfillOldest = outcome.OldestReceivedAt
			res.BackfillError = outcome.Error
			res.BackfillSkipped = outcome.Skipped
			if outcome.Skipped == "" {
				report.Backfills++
			}
			if outcome.Skipped == "" && outcome.Error == "" {
				if err := s.saveRetentionRecord(ctx, mb.ID, days, now); err != nil {
					return report, err
				}
			}
		default:
			// Equal or decreased retention: record the new value; decreasing
			// never triggers a backfill or deletes drafts/uploads.
			if err := s.saveRetentionRecord(ctx, mb.ID, days, now); err != nil {
				return report, err
			}
		}
		report.Results = append(report.Results, res)
	}
	return report, nil
}

func (s *Scheduler) loadRetentionRecord(ctx context.Context, mailboxID string) (retentionRecord, bool, error) {
	raw, ok, err := metaGet(ctx, s.store.Meta(), retentionKey(mailboxID))
	if err != nil || !ok {
		return retentionRecord{}, false, err
	}
	var rec retentionRecord
	if jerr := json.Unmarshal([]byte(raw), &rec); jerr != nil || rec.Days <= 0 {
		return retentionRecord{}, false, nil
	}
	return rec, true, nil
}

func (s *Scheduler) saveRetentionRecord(ctx context.Context, mailboxID string, days int, now time.Time) error {
	raw, err := json.Marshal(retentionRecord{Days: days, UpdatedAt: now})
	if err != nil {
		return err
	}
	return metaSet(ctx, s.store.Meta(), retentionKey(mailboxID), string(raw))
}

func (s *Scheduler) saveBackfillRecord(ctx context.Context, mailboxID string, rec backfillRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return metaSet(ctx, s.store.Meta(), backfillKey(mailboxID), string(raw))
}

// attemptBackfill walks older Inbox pages via Provider.ListFolderPage (Gmail,
// Graph and IMAP adapters implement it from their provider listing) and caches
// metadata within the new retention window silently. It runs under the same
// single-flight slot and host throttle as sync runs; if a sync run is already
// active for the mailbox it skips without waiting.
func (s *Scheduler) attemptBackfill(ctx context.Context, mb *domain.Mailbox, now time.Time, days int) (backfillOutcome, error) {
	var outcome backfillOutcome
	run, leader := s.beginRun(mb.ID)
	if !leader {
		return backfillOutcome{Skipped: "busy"}, nil
	}
	var runErr error
	defer func() { s.finishRun(mb.ID, run, runErr) }()

	host := domain.UpstreamHost(mb)
	if err := s.throttle.Acquire(ctx, host); err != nil {
		if ctx.Err() != nil {
			runErr = ctx.Err()
			return outcome, ctx.Err()
		}
		return backfillOutcome{Skipped: "busy"}, nil
	}
	defer s.throttle.Release(host)

	recordError := func(category string) (backfillOutcome, error) {
		outcome.Attempted = true
		outcome.Error = category
		_ = s.saveBackfillRecord(ctx, mb.ID, backfillRecord{Days: days, Error: category, UpdatedAt: now})
		return outcome, nil
	}

	callCtx, cancelFactory := s.withRequestTimeout(ctx)
	provider, err := s.opts.Providers.ForMailbox(callCtx, mb)
	cancelFactory()
	if err != nil {
		if ctx.Err() != nil {
			runErr = ctx.Err()
			return outcome, ctx.Err()
		}
		return recordError(categoryFor(err))
	}
	defer provider.Close()

	inbox, err := s.ensureInboxFolder(ctx, mb, provider, now)
	if err != nil {
		if ctx.Err() != nil {
			runErr = ctx.Err()
			return outcome, ctx.Err()
		}
		return recordError(categoryFor(err))
	}

	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
	outcome.Attempted = true
	pageToken := ""
	complete := false
	var oldest time.Time
	for page := 0; ; page++ {
		if page >= maxBackfillPages {
			break
		}
		if err := ctx.Err(); err != nil {
			runErr = err
			return outcome, err
		}
		callCtx, cancel := s.withRequestTimeout(ctx)
		result, err := provider.ListFolderPage(callCtx, inbox.ProviderID, pageToken, backfillPageSize)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				runErr = ctx.Err()
				return outcome, ctx.Err()
			}
			return recordError(categoryFor(err))
		}
		olderSeen := false
		if len(result.Messages) > 0 {
			messages := result.Messages
			err = s.store.InTx(ctx, func(st domain.Store) error {
				for i := range messages {
					msg := messages[i]
					if strings.TrimSpace(msg.ProviderID) == "" {
						continue
					}
					received := msg.ReceivedAt
					if received.IsZero() || received.Before(cutoff) {
						olderSeen = true
						continue
					}
					m := normalizeMessage(mb, inbox, &msg, now)
					if m == nil {
						continue
					}
					if err := st.Messages().UpsertMessage(ctx, m); err != nil {
						return err
					}
					arr := &domain.ArrivalRecord{
						ID:         domain.NewID("arr"),
						MailboxID:  mb.ID,
						MessageID:  m.ID,
						ProviderID: m.ProviderID,
						Kind:       "old",
						Decision:   "old",
						ReceivedAt: received,
						RecordedAt: now,
					}
					if _, _, err := st.Arrivals().ClaimArrival(ctx, arr); err != nil {
						return err
					}
					if oldest.IsZero() || received.Before(oldest) {
						oldest = received
					}
				}
				return nil
			})
			if err != nil {
				return outcome, err
			}
		}
		next := result.NextPageToken
		if next == "" {
			complete = true
			break
		}
		if olderSeen {
			// Provider pages are newest-first; reached messages outside the new
			// retention window, so the retained range is covered.
			complete = true
			break
		}
		pageToken = next
	}
	outcome.Complete = complete
	outcome.OldestReceivedAt = oldest
	if err := s.saveBackfillRecord(ctx, mb.ID, backfillRecord{
		Days:             days,
		OldestReceivedAt: oldest,
		Complete:         complete,
		UpdatedAt:        now,
	}); err != nil {
		return outcome, err
	}
	return outcome, nil
}

// ClearCache clears retained mail metadata, cached folders and sync checkpoints
// for one mailbox while preserving the arrival ledger, drafts and uploads. The
// next scheduled sync performs a silent baseline refill (no alerts because the
// ledger is kept).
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
