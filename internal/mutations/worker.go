package mutations

import (
	"context"
	"errors"
	"strings"
	"time"

	"mail/internal/domain"
	"mail/internal/mutationgen"
)

// Run drives durable mutation jobs until ctx is canceled. It recovers jobs
// interrupted by a previous process before processing due work.
func (s *Service) Run(ctx context.Context) {
	if s == nil || s.opts.Store == nil {
		return
	}
	_ = s.RecoverInterrupted(ctx)
	delay := time.Duration(0)
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
		if s.tick(ctx) {
			delay = 20 * time.Millisecond
		} else {
			delay = s.opts.Tick
		}
	}
}

func (s *Service) tick(ctx context.Context) bool {
	if s.paused() {
		return false
	}
	queue := s.Queue()
	if queue == nil {
		return false
	}
	now := s.now().UTC()
	s.pruneOccasionally(ctx, now)
	claimed, err := queue.ClaimDueMutationJobs(ctx, now, 32)
	if err != nil || len(claimed) == 0 {
		return false
	}

	type jobGroup struct {
		mailboxID string
		op        string
		folderID  string
		jobs      []domain.MutationJob
	}
	groupOrder := []string{}
	groups := map[string]*jobGroup{}
	for _, job := range claimed {
		key := job.MailboxID + "\x00" + job.Op + "\x00" + job.FolderID
		g, ok := groups[key]
		if !ok {
			g = &jobGroup{mailboxID: job.MailboxID, op: job.Op, folderID: job.FolderID}
			groups[key] = g
			groupOrder = append(groupOrder, key)
		}
		g.jobs = append(g.jobs, job)
	}
	for _, key := range groupOrder {
		if ctx.Err() != nil {
			break
		}
		g := groups[key]
		s.runJobGroup(ctx, g.mailboxID, g.op, g.folderID, g.jobs)
	}
	return len(claimed) > 0
}

func (s *Service) runJobGroup(ctx context.Context, mailboxID, op, providerFolderID string, jobs []domain.MutationJob) {
	mb, err := s.opts.Store.Mailboxes().GetMailbox(ctx, mailboxID)
	if err != nil || mb == nil {
		code := "mailbox_not_found"
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			code = ProviderErrorCategory(err)
		}
		for i := range jobs {
			s.finishFailure(ctx, mailboxID, &jobs[i], code, false, false)
		}
		return
	}
	if mb.State == domain.MailboxNeedsReauth {
		for i := range jobs {
			s.finishFailure(ctx, mailboxID, &jobs[i], "reauthorization_required", false, false)
		}
		return
	}
	items := make([]execItem, len(jobs))
	providerIDs := make([]string, len(jobs))
	for i := range jobs {
		items[i] = execItem{index: i, messageID: jobs[i].MessageID, providerID: jobs[i].ProviderID, job: &jobs[i]}
		providerIDs[i] = jobs[i].ProviderID
	}
	unlock := s.lockMessages(mailboxID, providerIDs)
	defer unlock()
	sem := make(chan struct{}, s.maxConcurrent(ctx))
	onOutcome := func(item execItem, opErr error) {
		job := item.job
		if job == nil {
			return
		}
		if opErr == nil {
			s.finishSuccess(ctx, mb, job)
			return
		}
		s.finishOutcomeError(ctx, mb, job, opErr)
	}
	s.executeGroupWithSem(ctx, s.opts.Providers, mb, items, op, providerFolderID, sem, onOutcome)
}

func (s *Service) finishSuccess(ctx context.Context, mb *domain.Mailbox, job *domain.MutationJob) {
	bg := context.WithoutCancel(ctx)
	now := s.now().UTC()
	job.State = domain.MutationJobSucceeded
	job.LastError = ""
	job.Unsupported = false
	job.NextAttemptAt = time.Time{}
	job.UpdatedAt = now
	job.FinishedAt = now

	cacheFailed := false
	queue := s.Queue()
	txErr := s.opts.Store.InTx(bg, func(st domain.Store) error {
		if err := MaintainCacheForProvider(bg, st, string(mb.Provider), job.MessageID, job.MailboxID, job.Op, job.FolderID); err != nil {
			cacheFailed = true
		}
		if err := mutationgen.Bump(bg, st, job.MailboxID); err != nil {
			return err
		}
		if queue != nil {
			qs, ok := st.(domain.MutationQueueStore)
			if !ok {
				return domain.Errorf(domain.ErrUnavailable, "mutation queue is unavailable")
			}
			return qs.MutationJobs().UpdateMutationJob(bg, job)
		}
		return nil
	})
	if cacheFailed {
		job.LastError = "cache_failed"
		if queue != nil {
			if txErr == nil {
				_ = queue.UpdateMutationJob(bg, job)
			}
		}
	}
	if txErr != nil {
		// The provider already accepted the operation. Never replay it because
		// local bookkeeping failed; mark the terminal state best-effort.
		job.LastError = "cache_failed"
		if queue != nil {
			_ = queue.UpdateMutationJob(bg, job)
		}
	}
	if mb.Provider == domain.ProviderIMAP && moveLikeOp(job.Op) && queue != nil {
		// IMAP provider references bind folder, UIDVALIDITY and UID. A move
		// invalidates the old reference, so later operations on it cannot run.
		_, _ = queue.ResolveFollowingMutationJobs(bg, job.MailboxID, job.ProviderID, job.Seq,
			domain.MutationJobSuperseded, "stale_reference", now)
	}
	s.publishChanged(job.MailboxID, "messages-changed", nil)
}

func (s *Service) finishOutcomeError(ctx context.Context, mb *domain.Mailbox, job *domain.MutationJob, opErr error) {
	bg := context.WithoutCancel(ctx)
	now := s.now().UTC()
	category := ProviderErrorCategory(opErr)
	unsupported := errors.Is(opErr, domain.ErrUnsupported)
	uncertain := false
	if mb.Provider == domain.ProviderIMAP && moveLikeOp(job.Op) {
		switch category {
		case "timeout", "canceled", "unavailable", "provider_error":
			uncertain = true
		}
	}
	budget := s.retryBudget(bg, job.MailboxID)
	retryable := retryableCategory(category) && !uncertain
	if retryable && job.Attempts <= budget {
		delay := retryDelay(job.Attempts, opErr)
		job.State = domain.MutationJobRetry
		job.LastError = category
		job.Unsupported = unsupported
		job.UpdatedAt = now
		job.NextAttemptAt = now.Add(delay)
		if queue := s.Queue(); queue != nil {
			_ = queue.UpdateMutationJob(bg, job)
		}
		return
	}
	state := domain.MutationJobFailed
	if uncertain {
		state = domain.MutationJobUnknown
		category = "unknown_outcome"
	}
	s.finishFailure(bg, job.MailboxID, job, category, unsupported, state == domain.MutationJobUnknown)
}

func (s *Service) finishFailure(ctx context.Context, mailboxID string, job *domain.MutationJob, category string, unsupported, unknown bool) {
	now := s.now().UTC()
	state := domain.MutationJobFailed
	if unknown {
		state = domain.MutationJobUnknown
	}
	job.State = state
	job.LastError = category
	job.Unsupported = unsupported
	job.NextAttemptAt = time.Time{}
	job.UpdatedAt = now
	job.FinishedAt = now
	queue := s.Queue()
	if queue != nil {
		_ = queue.UpdateMutationJob(ctx, job)
		followerState := domain.MutationJobFailed
		followerErr := "previous_operation_failed"
		if state == domain.MutationJobUnknown {
			followerState = domain.MutationJobFailed
			followerErr = "previous_operation_unknown"
		}
		_, _ = queue.ResolveFollowingMutationJobs(ctx, job.MailboxID, job.ProviderID, job.Seq,
			followerState, followerErr, now)
	}
	if category == "reauthorization_required" && s.opts.AuthFailures != nil {
		_, _ = s.opts.AuthFailures.MarkNeedsReauth(ctx, mailboxID, now)
	}
	s.publishChanged(job.MailboxID, "mutation-failed", map[string]any{
		"messageId":   job.MessageID,
		"op":          job.Op,
		"jobId":       job.ID,
		"error":       category,
		"unsupported": unsupported,
		"unknown":     unknown,
	})
}

func retryableCategory(category string) bool {
	switch category {
	case "timeout", "canceled", "rate_limited", "unavailable", "provider_error", "conflict", "disabled":
		return true
	}
	return false
}

func retryDelay(attempts int, err error) time.Duration {
	delay := 2 * time.Second
	shift := attempts - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 5 {
		shift = 5
	}
	delay = delay * time.Duration(1<<uint(shift))
	if delay > 5*time.Minute {
		delay = 5 * time.Minute
	}
	if d, ok := retryAfterHint(err); ok && d > delay {
		delay = d
	}
	return delay
}

func retryAfterHint(err error) (time.Duration, bool) {
	var ra interface{ RetryAfter() time.Duration }
	if errors.As(err, &ra) {
		if d := ra.RetryAfter(); d > 0 {
			return d, true
		}
	}
	var ras interface{ RetryAfterSeconds() int }
	if errors.As(err, &ras) {
		if n := ras.RetryAfterSeconds(); n > 0 {
			return time.Duration(n) * time.Second, true
		}
	}
	return 0, false
}

func moveLikeOp(op string) bool {
	switch op {
	case "archive", "trash", "junk", "not_junk", "move":
		return true
	}
	return false
}

func (s *Service) publishChanged(mailboxID, reason string, extra map[string]any) {
	if s == nil || s.opts.Events == nil {
		return
	}
	data := map[string]any{"mailboxId": mailboxID, "reason": reason}
	for k, v := range extra {
		data[k] = v
	}
	s.opts.Events.Publish("mailbox-changed", data)
}

// RecoverInterrupted repairs jobs left running by a previous process. Read
// and flag operations are idempotent and retry safely; IMAP move-like jobs
// have an unknown provider outcome and are not blindly replayed.
func (s *Service) RecoverInterrupted(ctx context.Context) error {
	queue := s.Queue()
	if queue == nil {
		return nil
	}
	running, err := queue.ListRunningMutationJobs(ctx)
	if err != nil {
		return err
	}
	now := s.now().UTC()
	for i := range running {
		job := &running[i]
		mb, merr := s.opts.Store.Mailboxes().GetMailbox(ctx, job.MailboxID)
		if mb != nil && mb.State == domain.MailboxNeedsReauth {
			s.finishFailure(context.WithoutCancel(ctx), job.MailboxID, job, "reauthorization_required", false, false)
			continue
		}
		if merr == nil && mb != nil && mb.Provider == domain.ProviderIMAP && moveLikeOp(job.Op) {
			job.State = domain.MutationJobUnknown
			job.LastError = "interrupted_unknown"
			job.UpdatedAt = now
			job.FinishedAt = now
			_ = queue.UpdateMutationJob(ctx, job)
			_, _ = queue.ResolveFollowingMutationJobs(ctx, job.MailboxID, job.ProviderID, job.Seq,
				domain.MutationJobFailed, "previous_operation_unknown", now)
			s.publishChanged(job.MailboxID, "mutation-failed", map[string]any{
				"messageId": job.MessageID, "op": job.Op, "jobId": job.ID,
				"error": "interrupted_unknown", "unknown": true,
			})
			continue
		}
		job.State = domain.MutationJobRetry
		job.LastError = "interrupted"
		job.UpdatedAt = now
		job.NextAttemptAt = now
		_ = queue.UpdateMutationJob(ctx, job)
	}
	return nil
}

func (s *Service) pruneOccasionally(ctx context.Context, now time.Time) {
	if s == nil {
		return
	}
	s.pruneMu.Lock()
	if !s.lastPrune.IsZero() && now.Sub(s.lastPrune) < time.Hour {
		s.pruneMu.Unlock()
		return
	}
	s.lastPrune = now
	s.pruneMu.Unlock()
	if queue := s.Queue(); queue != nil {
		_ = queue.PruneFinishedMutationJobs(ctx, now.Add(-retentionTTL))
	}
}

// PendingKey returns a stable key for pending job overlay clients.
func PendingKey(job domain.MutationJob) string {
	return strings.TrimSpace(job.MailboxID) + "\x00" + strings.TrimSpace(job.MessageID)
}
