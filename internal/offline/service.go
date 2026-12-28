// Package offline owns durable body-prefetch jobs and the full-history
// archive. It downloads display bodies and privacy-permitted images only;
// attachment payloads are never part of either queue.
package offline

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/mailauth"
	"mail/internal/mutationgen"
)

// Enqueuer is implemented by Service and consumed by the sync scheduler.
type Enqueuer interface {
	EnqueueArrival(ctx context.Context, st domain.Store, mb *domain.Mailbox, m *domain.MessageMeta) error
}

type ProviderSource interface {
	ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error)
}

type Prefetcher interface {
	Prefetch(ctx context.Context, mailboxID, messageID, providerID string) (int64, error)
}

// Limiter is the app-wide provider request limiter (global and per-host
// caps). The sync scheduler and the offline worker share one instance.
type Limiter interface {
	Acquire(ctx context.Context, host string) error
	Release(host string)
}

type Options struct {
	Store           domain.Store
	Providers       ProviderSource
	Prefetcher      Prefetcher
	Limiter         Limiter
	Events          *events.Broker
	AuthFailures    mailauth.Marker
	Paused          func() bool
	Now             func() time.Time
	Tick            time.Duration
	EnumRetryDelays []time.Duration
}

var defaultEnumRetryDelays = []time.Duration{2 * time.Second, 5 * time.Second}

type Service struct {
	opts Options
	now  func() time.Time

	mu         sync.Mutex
	enumActive map[string]bool
	enumCancel map[string]context.CancelFunc
	enumWG     sync.WaitGroup
	wake       chan struct{}
}

func New(opts Options) *Service {
	s := &Service{opts: opts, now: time.Now, enumActive: map[string]bool{}, enumCancel: map[string]context.CancelFunc{}, wake: make(chan struct{}, 1)}
	if opts.Now != nil {
		s.now = opts.Now
	}
	if opts.Tick <= 0 {
		s.opts.Tick = time.Second
	}
	return s
}

func (s *Service) queue(st domain.Store) domain.ContentQueueRepo {
	cq, ok := st.(domain.ContentQueueStore)
	if !ok {
		return nil
	}
	return cq.ContentJobs()
}

func (s *Service) metaKey(mailboxID string) string {
	return domain.OfflineArchiveStateMetaKey(mailboxID)
}

func (s *Service) loadState(ctx context.Context, mailboxID string) (*domain.ArchiveState, error) {
	raw, err := s.opts.Store.Meta().Get(ctx, s.metaKey(mailboxID))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var st domain.ArchiveState
	if json.Unmarshal([]byte(raw), &st) != nil || st.Status == "" {
		return nil, nil
	}
	return &st, nil
}

func (s *Service) saveState(ctx context.Context, mailboxID string, st *domain.ArchiveState) error {
	if st == nil {
		return nil
	}
	st.UpdatedAt = s.now().UTC()
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return s.opts.Store.Meta().Set(ctx, s.metaKey(mailboxID), string(raw))
}

func (s *Service) emit(mailboxID, reason string) {
	if s.opts.Events == nil {
		return
	}
	s.opts.Events.Publish("mailbox-changed", map[string]any{"mailboxId": mailboxID, "reason": reason})
}

func (s *Service) markAuthFailure(mailboxID string) {
	if s.opts.AuthFailures == nil || strings.TrimSpace(mailboxID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = s.opts.AuthFailures.MarkNeedsReauth(ctx, mailboxID, s.now())
}

func (s *Service) paused() bool {
	return s.opts.Paused != nil && s.opts.Paused()
}

func (s *Service) wakeUp() {
	if s == nil || s.wake == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run drives archive enumeration and processes due content jobs until ctx is
// canceled.
func (s *Service) Run(ctx context.Context) {
	if s == nil || s.opts.Store == nil {
		return
	}
	if cq := s.queue(s.opts.Store); cq != nil {
		_ = cq.ResetRunningContentJobs(ctx)
	}
	delay := time.Duration(0)
	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			s.enumWG.Wait()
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
			delay = 10 * time.Millisecond
		} else {
			delay = s.opts.Tick
		}
	}
}

func (s *Service) tick(ctx context.Context) bool {
	if s.paused() {
		return false
	}
	cq := s.queue(s.opts.Store)
	if cq == nil {
		return false
	}
	mailboxes, err := s.opts.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return false
	}
	busy := false
	for i := range mailboxes {
		mb := &mailboxes[i]
		if mb.State != domain.MailboxActive {
			continue
		}
		st, _ := s.loadState(ctx, mb.ID)
		if st != nil {
			s.driveArchive(ctx, mb, st)
		}
		processed := s.processJobs(ctx, mb, st, cq)
		if processed >= jobBatchSize {
			busy = true
		}
		if processed > 0 || (st != nil && st.Status == domain.ArchiveRunning && st.EnumerationDone) {
			s.maybeFinishArchive(ctx, mb.ID, cq)
		}
	}
	return busy
}

func (s *Service) driveArchive(ctx context.Context, mb *domain.Mailbox, st *domain.ArchiveState) {
	switch st.Status {
	case domain.ArchivePaused, domain.ArchiveDone, domain.ArchiveFailed:
		return
	case domain.ArchiveEnumerating:
		if st.EnumerationDone {
			st.Status = domain.ArchiveRunning
			_ = s.saveState(ctx, mb.ID, st)
			return
		}
		if !st.NextAttemptAt.IsZero() && s.now().Before(st.NextAttemptAt) {
			return
		}
		s.mu.Lock()
		if s.enumActive[mb.ID] {
			s.mu.Unlock()
			return
		}
		enumCtx, cancel := context.WithCancel(ctx)
		s.enumActive[mb.ID] = true
		s.enumCancel[mb.ID] = cancel
		s.mu.Unlock()
		mbCopy := *mb
		since := st.Since
		s.enumWG.Add(1)
		go func() {
			defer s.enumWG.Done()
			err := s.enumerate(enumCtx, &mbCopy, since)
			s.mu.Lock()
			delete(s.enumActive, mb.ID)
			delete(s.enumCancel, mb.ID)
			s.mu.Unlock()
			if enumCtx.Err() != nil {
				return
			}
			cur, _ := s.loadState(context.Background(), mb.ID)
			if cur == nil || cur.Status != domain.ArchiveEnumerating {
				return
			}
			if err != nil {
				cat := category(err)
				cur.LastError = cat
				cur.Status = domain.ArchiveFailed
				cur.NextAttemptAt = time.Time{}
				_ = s.saveState(context.Background(), mb.ID, cur)
				if cat == "unauthorized" {
					s.markAuthFailure(mb.ID)
				}
				s.emit(mb.ID, "archive-failed")
				s.wakeUp()
				return
			}
			cur.EnumerationDone = true
			cur.Status = domain.ArchiveRunning
			cur.NextAttemptAt = time.Time{}
			cur.LastError = ""
			if cq := s.queue(s.opts.Store); cq != nil {
				if pending, cerr := cq.HasPendingContentJobs(context.Background(), mb.ID, domain.ContentSourceArchive); cerr == nil && !pending {
					cur.Status = domain.ArchiveDone
					cur.FinishedAt = s.now().UTC()
				}
			}
			_ = s.saveState(context.Background(), mb.ID, cur)
			s.emit(mb.ID, "archive-enumerated")
			s.wakeUp()
		}()
	}
}

const maxEnumerationStaleRetries = 3

func (s *Service) enumerate(ctx context.Context, mb *domain.Mailbox, since time.Time) error {
	cq := s.queue(s.opts.Store)
	if cq == nil {
		return domain.Errorf(domain.ErrUnsupported, "content queue unavailable")
	}
	prov, err := s.opts.Providers.ForMailbox(ctx, mb)
	if err != nil || prov == nil {
		if errors.Is(err, domain.ErrUnauthorized) {
			s.markAuthFailure(mb.ID)
		}
		return domain.Errorf(domain.ErrUnavailable, "mail provider unavailable")
	}
	defer prov.Close()
	var folders []domain.Folder
	for attempt := 0; ; attempt++ {
		folderGen, gerr := mutationgen.Read(ctx, s.opts.Store, mb.ID)
		if gerr != nil {
			return gerr
		}
		folders, err = retryEnumeration(ctx, s, func() ([]domain.Folder, error) {
			return prov.ListFolders(ctx)
		})
		if err != nil {
			return err
		}
		if len(folders) == 0 {
			break
		}
		cleaned := make([]domain.Folder, 0, len(folders))
		for i := range folders {
			f := folders[i]
			if strings.TrimSpace(f.ProviderID) == "" {
				continue
			}
			if f.ID == "" {
				f.ID = domain.NewID("fld")
			}
			f.MailboxID = mb.ID
			cleaned = append(cleaned, f)
		}
		current, rerr := s.replaceFoldersIfCurrent(ctx, mb.ID, folderGen, cleaned)
		if rerr != nil {
			return rerr
		}
		if current {
			folders = cleaned
			break
		}
		if attempt >= maxEnumerationStaleRetries {
			return domain.Errorf(domain.ErrUnavailable, "archive folders changed during enumeration")
		}
	}
	for _, folder := range folders {
		if folder.Role == domain.FolderJunk || folder.Role == domain.FolderTrash {
			continue
		}
		pageToken := ""
		seenTokens := map[string]bool{}
		staleRetries := 0
		for pages := 0; pages < 10000; pages++ {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			gen, gerr := mutationgen.Read(ctx, s.opts.Store, mb.ID)
			if gerr != nil {
				return gerr
			}
			page, perr := retryEnumeration(ctx, s, func() (domain.MessagePage, error) {
				if lister, ok := prov.(domain.ArchivePageLister); ok {
					return lister.ListArchivePage(ctx, folder.ProviderID, pageToken, 50, since)
				}
				return prov.ListFolderPage(ctx, folder.ProviderID, pageToken, 50)
			})
			if perr != nil {
				return perr
			}
			if !since.IsZero() {
				kept := make([]domain.MessageMeta, 0, len(page.Messages))
				for i := range page.Messages {
					m := &page.Messages[i]
					if m.ReceivedAt.IsZero() || !m.ReceivedAt.Before(since) {
						kept = append(kept, *m)
					}
				}
				page.Messages = kept
			}
			if len(page.Messages) > 0 {
				current, serr := s.storeArchivePageIfCurrent(ctx, mb, &folder, page.Messages, cq, gen)
				if serr != nil {
					return serr
				}
				if !current {
					// A confirmed local mutation landed while the provider
					// page was in flight. Skip the stale metadata and request
					// the same page again from the unchanged token.
					staleRetries++
					if staleRetries > maxEnumerationStaleRetries {
						return domain.Errorf(domain.ErrUnavailable, "archive state changed during enumeration")
					}
					continue
				}
				staleRetries = 0
				s.emit(mb.ID, "archive-progress")
				s.wakeUp()
			}
			if strings.TrimSpace(page.NextPageToken) == "" {
				break
			}
			if seenTokens[page.NextPageToken] {
				return domain.Errorf(domain.ErrUnavailable, "archive pagination loop")
			}
			seenTokens[page.NextPageToken] = true
			pageToken = page.NextPageToken
		}
	}
	return nil
}

func (s *Service) replaceFoldersIfCurrent(ctx context.Context, mailboxID string, expectedGen int64, folders []domain.Folder) (bool, error) {
	current := false
	err := s.opts.Store.InTx(ctx, func(st domain.Store) error {
		ok, err := mutationgen.StillCurrent(ctx, st, mailboxID, expectedGen)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if err := st.Folders().ReplaceFolders(ctx, mailboxID, folders); err != nil {
			return err
		}
		current = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return current, nil
}

// retryEnumeration retries transient listing failures with a bounded,
// context-aware delay so a single timeout does not abandon a large archive.
func retryEnumeration[T any](ctx context.Context, s *Service, call func() (T, error)) (T, error) {
	var zero T
	delays := s.opts.EnumRetryDelays
	if delays == nil {
		delays = defaultEnumRetryDelays
	}
	for attempt := 0; ; attempt++ {
		value, err := call()
		if err == nil {
			return value, nil
		}
		if attempt >= len(delays) || !retryableEnumerationError(err) {
			return zero, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return zero, ctxErr
		}
		delay := delays[attempt]
		if delay < 0 {
			delay = 0
		}
		var retryAfter interface{ RetryAfter() time.Duration }
		if errors.As(err, &retryAfter) {
			if wait := retryAfter.RetryAfter(); wait > delay {
				delay = min(wait, time.Minute)
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return zero, ctx.Err()
		case <-timer.C:
		}
	}
}

func retryableEnumerationError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, domain.ErrRateLimited) || errors.Is(err, domain.ErrUnavailable) {
		return true
	}
	var temporary interface{ Temporary() bool }
	return errors.As(err, &temporary) && temporary.Temporary()
}

func (s *Service) storeArchivePage(ctx context.Context, mb *domain.Mailbox, folder *domain.Folder, msgs []domain.MessageMeta, cq domain.ContentQueueRepo) error {
	_, err := s.storeArchivePageGuarded(ctx, mb, folder, msgs, cq, 0, false)
	return err
}

func (s *Service) storeArchivePageIfCurrent(ctx context.Context, mb *domain.Mailbox, folder *domain.Folder, msgs []domain.MessageMeta, cq domain.ContentQueueRepo, expectedGen int64) (bool, error) {
	return s.storeArchivePageGuarded(ctx, mb, folder, msgs, cq, expectedGen, true)
}

func (s *Service) storeArchivePageGuarded(ctx context.Context, mb *domain.Mailbox, folder *domain.Folder, msgs []domain.MessageMeta, cq domain.ContentQueueRepo, expectedGen int64, guard bool) (bool, error) {
	current := false
	err := s.opts.Store.InTx(ctx, func(st domain.Store) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if guard {
			ok, err := mutationgen.StillCurrent(ctx, st, mb.ID, expectedGen)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
		}
		if _, err := st.Mailboxes().GetMailbox(ctx, mb.ID); err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				current = true
				return nil
			}
			return err
		}
		txq := s.queue(st)
		if txq == nil {
			txq = cq
		}
		for i := range msgs {
			m := msgs[i]
			if strings.TrimSpace(m.ProviderID) == "" {
				continue
			}
			m.MailboxID = mb.ID
			m.ID = domain.MessageID(mb.ID, m.ProviderID)
			if len(m.FolderIDs) == 0 {
				m.FolderIDs = []string{folder.ProviderID}
			}
			existing, gerr := st.Messages().GetMessageByProviderID(ctx, mb.ID, m.ProviderID)
			if gerr != nil && !errors.Is(gerr, domain.ErrNotFound) {
				return gerr
			}
			if existing == nil {
				m.CachedAt = s.now().UTC()
				if err := st.Messages().UpsertMessage(ctx, &m); err != nil {
					return err
				}
			} else {
				folders := append([]string{}, existing.FolderIDs...)
				folders = append(folders, m.FolderIDs...)
				folders = append(folders, folder.ProviderID)
				if err := st.Messages().SetFolderMembership(ctx, existing.ID, dedupe(folders)); err != nil {
					return err
				}
			}
			_, err := txq.EnqueueContentJob(ctx, &domain.ContentJob{
				MailboxID: mb.ID, MessageID: m.ID, ProviderID: m.ProviderID,
				FolderID: folder.ProviderID, Source: domain.ContentSourceArchive,
				State: domain.ContentJobPending, NextAttemptAt: s.now().UTC(), CreatedAt: s.now().UTC(),
			})
			if err != nil {
				return err
			}
		}
		current = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if guard && !current {
		return false, nil
	}
	return current, nil
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

const jobBatchSize = 16

func (s *Service) processJobs(ctx context.Context, mb *domain.Mailbox, st *domain.ArchiveState, cq domain.ContentQueueRepo) int {
	if s.opts.Prefetcher == nil {
		return 0
	}
	now := s.now().UTC()
	jobs, err := cq.ListDueContentJobs(ctx, mb.ID, now, jobBatchSize)
	if err != nil {
		return 0
	}
	batch := make([]domain.ContentJob, 0, jobBatchSize)
	for i := range jobs {
		job := jobs[i]
		if job.Source == domain.ContentSourceArchive {
			if st == nil || (st.Status != domain.ArchiveEnumerating && st.Status != domain.ArchiveRunning) {
				continue
			}
		}
		batch = append(batch, job)
	}
	if len(batch) == 0 {
		return 0
	}
	var wg sync.WaitGroup
	for i := range batch {
		job := batch[i]
		wg.Add(1)
		go func(job domain.ContentJob) {
			defer wg.Done()
			s.processJob(ctx, mb, &job, cq)
		}(job)
	}
	wg.Wait()
	return len(batch)
}

func (s *Service) processJob(ctx context.Context, mb *domain.Mailbox, job *domain.ContentJob, cq domain.ContentQueueRepo) {
	if s.paused() || ctx.Err() != nil {
		return
	}
	if s.opts.Limiter != nil {
		host := domain.UpstreamHost(mb)
		if err := s.opts.Limiter.Acquire(ctx, host); err != nil {
			return
		}
		defer s.opts.Limiter.Release(host)
	}
	if s.paused() || ctx.Err() != nil {
		return
	}
	if job.Source == domain.ContentSourceArchive {
		cur, _ := s.loadState(ctx, mb.ID)
		if cur == nil || (cur.Status != domain.ArchiveEnumerating && cur.Status != domain.ArchiveRunning) {
			return
		}
	}
	attempts := job.Attempts + 1
	_ = cq.FinishContentJob(ctx, job.ID, domain.ContentJobRunning, attempts, job.Bytes, job.LastError, time.Time{})
	n, perr := s.opts.Prefetcher.Prefetch(ctx, mb.ID, job.MessageID, job.ProviderID)
	if perr == nil {
		_ = cq.FinishContentJob(ctx, job.ID, domain.ContentJobDone, attempts, n, "", time.Time{})
		s.emit(mb.ID, "content-progress")
		return
	}
	cat := category(perr)
	if cat == "unauthorized" {
		s.markAuthFailure(mb.ID)
	}
	permanent := errors.Is(perr, domain.ErrTooLarge) || errors.Is(perr, domain.ErrInvalid) ||
		errors.Is(perr, domain.ErrUnsupported) || errors.Is(perr, domain.ErrUnauthorized) || attempts >= 3
	if permanent {
		_ = cq.FinishContentJob(ctx, job.ID, domain.ContentJobFailed, attempts, job.Bytes, cat, time.Time{})
	} else {
		delay := time.Minute * time.Duration(1<<uint(attempts-1))
		if errors.Is(perr, domain.ErrRateLimited) {
			delay = 5 * time.Minute
		}
		_ = cq.FinishContentJob(ctx, job.ID, domain.ContentJobPending, attempts, job.Bytes, cat, s.now().UTC().Add(delay))
	}
	s.emit(mb.ID, "content-progress")
}

func (s *Service) maybeFinishArchive(ctx context.Context, mailboxID string, cq domain.ContentQueueRepo) {
	st, _ := s.loadState(ctx, mailboxID)
	if st == nil || st.Status != domain.ArchiveRunning || !st.EnumerationDone {
		return
	}
	pending, err := cq.HasPendingContentJobs(ctx, mailboxID, domain.ContentSourceArchive)
	if err != nil || pending {
		return
	}
	counts, err := cq.CountContentJobs(ctx, mailboxID, domain.ContentSourceArchive)
	if err != nil || counts.Pending > 0 {
		return
	}
	st.Status = domain.ArchiveDone
	st.FinishedAt = s.now().UTC()
	if counts.Failed > 0 {
		st.Status = domain.ArchiveFailed
		st.LastError = "partial_failure"
	}
	_ = s.saveState(ctx, mailboxID, st)
	s.emit(mailboxID, "archive-done")
}

func category(err error) string {
	switch {
	case errors.Is(err, domain.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, domain.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, domain.ErrTooLarge):
		return "too_large"
	case errors.Is(err, domain.ErrInvalid):
		return "invalid"
	case errors.Is(err, domain.ErrUnsupported):
		return "unsupported"
	case errors.Is(err, domain.ErrNotFound):
		return "not_found"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "unavailable"
	}
}

// EnqueueArrival inserts an arrival prefetch job inside the caller's sync
// transaction. The caller has already checked the mailbox preference.
func (s *Service) EnqueueArrival(ctx context.Context, st domain.Store, mb *domain.Mailbox, m *domain.MessageMeta) error {
	if s == nil || st == nil || mb == nil || m == nil {
		return nil
	}
	cq := s.queue(st)
	if cq == nil {
		return nil
	}
	folderID := ""
	if len(m.FolderIDs) > 0 {
		folderID = m.FolderIDs[0]
	}
	_, err := cq.EnqueueContentJob(ctx, &domain.ContentJob{
		MailboxID: mb.ID, MessageID: m.ID, ProviderID: m.ProviderID, FolderID: folderID,
		Source: domain.ContentSourceArrival, State: domain.ContentJobPending,
		NextAttemptAt: s.now().UTC(), CreatedAt: s.now().UTC(),
	})
	return err
}

// Progress returns the persisted archive snapshot for one mailbox.
func (s *Service) Progress(ctx context.Context, mailboxID string) (*domain.ArchiveProgress, error) {
	st, err := s.loadState(ctx, mailboxID)
	if err != nil || st == nil {
		return nil, err
	}
	cq := s.queue(s.opts.Store)
	if cq == nil {
		return nil, nil
	}
	counts, err := cq.CountContentJobs(ctx, mailboxID, domain.ContentSourceArchive)
	if err != nil {
		return nil, err
	}
	progress := archiveProgressBase(st, counts)
	if folders, ferr := cq.ArchiveFolderCounts(ctx, mailboxID, domain.ContentSourceArchive); ferr == nil {
		names := map[string]string{}
		if list, lerr := s.opts.Store.Folders().ListFolders(ctx, mailboxID); lerr == nil {
			for _, f := range list {
				names[f.ProviderID] = f.Name
			}
		}
		for i := range folders {
			folders[i].Name = names[folders[i].FolderID]
			if folders[i].Name == "" {
				folders[i].Name = folders[i].FolderID
			}
		}
		progress.Folders = folders
	}
	if failed, ferr := cq.ListFailedContentJobs(ctx, mailboxID, domain.ContentSourceArchive, 20); ferr == nil {
		for _, job := range failed {
			progress.Failures = append(progress.Failures, domain.ArchiveFailure{
				MessageID: job.MessageID, FolderID: job.FolderID, Error: job.LastError,
			})
		}
	}
	return progress, nil
}

// ProgressSummary returns the aggregate archive status and counters without
// folder or failed-job details. Status polling uses this lighter snapshot.
func (s *Service) ProgressSummary(ctx context.Context, mailboxID string) (*domain.ArchiveProgress, error) {
	st, err := s.loadState(ctx, mailboxID)
	if err != nil || st == nil {
		return nil, err
	}
	cq := s.queue(s.opts.Store)
	if cq == nil {
		return nil, nil
	}
	counts, err := cq.CountContentJobs(ctx, mailboxID, domain.ContentSourceArchive)
	if err != nil {
		return nil, err
	}
	return archiveProgressBase(st, counts), nil
}

func archiveProgressBase(st *domain.ArchiveState, counts domain.ContentJobCounts) *domain.ArchiveProgress {
	progress := &domain.ArchiveProgress{
		Status: st.Status, EnumerationDone: st.EnumerationDone,
		Total: counts.Total, Processed: counts.Done, Failed: counts.Failed,
		Pending: counts.Pending, Bytes: counts.Bytes, LastError: st.LastError,
		StartedAt: st.StartedAt, UpdatedAt: st.UpdatedAt, FinishedAt: st.FinishedAt,
	}
	if !st.Since.IsZero() {
		since := st.Since
		progress.Since = &since
	}
	return progress
}

// Start begins or retries the history download for one active mailbox.
// A non-zero since limits enumeration to messages received at or after it.
func (s *Service) Start(ctx context.Context, mailboxID string, since time.Time) error {
	mb, err := s.opts.Store.Mailboxes().GetMailbox(ctx, mailboxID)
	if err != nil {
		return err
	}
	if mb.State != domain.MailboxActive {
		return domain.Errorf(domain.ErrConflict, "mailbox is not active")
	}
	st, err := s.loadState(ctx, mailboxID)
	if err != nil {
		return err
	}
	if st != nil && (st.Status == domain.ArchiveEnumerating || st.Status == domain.ArchiveRunning) {
		return nil
	}
	if st == nil {
		st = &domain.ArchiveState{StartedAt: s.now().UTC()}
	}
	if since.IsZero() {
		st.Since = time.Time{}
	} else {
		st.Since = since.UTC()
	}
	st.Status = domain.ArchiveEnumerating
	st.EnumerationDone = false
	st.NextAttemptAt = time.Time{}
	st.LastError = ""
	st.FinishedAt = time.Time{}
	if err := s.saveState(ctx, mailboxID, st); err != nil {
		return err
	}
	if cq := s.queue(s.opts.Store); cq != nil {
		_, _ = cq.RetryFailedContentJobs(ctx, mailboxID, domain.ContentSourceArchive)
	}
	s.emit(mailboxID, "archive-started")
	s.wakeUp()
	return nil
}

func (s *Service) Pause(ctx context.Context, mailboxID string) error {
	st, err := s.loadState(ctx, mailboxID)
	if err != nil {
		return err
	}
	if st == nil {
		return domain.Errorf(domain.ErrNotFound, "archive not found")
	}
	if st.Status == domain.ArchiveDone || st.Status == domain.ArchiveFailed {
		return domain.Errorf(domain.ErrConflict, "archive is not running")
	}
	st.Status = domain.ArchivePaused
	s.mu.Lock()
	if cancel := s.enumCancel[mailboxID]; cancel != nil {
		cancel()
	}
	s.mu.Unlock()
	if err := s.saveState(ctx, mailboxID, st); err != nil {
		return err
	}
	s.emit(mailboxID, "archive-paused")
	return nil
}

func (s *Service) Resume(ctx context.Context, mailboxID string) error {
	st, err := s.loadState(ctx, mailboxID)
	if err != nil {
		return err
	}
	if st == nil {
		return domain.Errorf(domain.ErrNotFound, "archive not found")
	}
	if st.Status != domain.ArchivePaused {
		return nil
	}
	if st.EnumerationDone {
		st.Status = domain.ArchiveRunning
	} else {
		st.Status = domain.ArchiveEnumerating
	}
	st.NextAttemptAt = time.Time{}
	if err := s.saveState(ctx, mailboxID, st); err != nil {
		return err
	}
	s.emit(mailboxID, "archive-resumed")
	s.wakeUp()
	return nil
}

// Dismiss silences the failure notice for a finished archive. Failed jobs stay
// recorded so the failure list and a later retry are preserved.
func (s *Service) Dismiss(ctx context.Context, mailboxID string) error {
	st, err := s.loadState(ctx, mailboxID)
	if err != nil {
		return err
	}
	if st == nil {
		return domain.Errorf(domain.ErrNotFound, "archive not found")
	}
	if !st.EnumerationDone {
		return domain.Errorf(domain.ErrConflict, "archive is not finished")
	}
	if st.Status != domain.ArchiveFailed {
		return domain.Errorf(domain.ErrConflict, "archive is not failed")
	}
	st.Status = domain.ArchiveDone
	st.LastError = ""
	if err := s.saveState(ctx, mailboxID, st); err != nil {
		return err
	}
	s.emit(mailboxID, "archive-dismissed")
	return nil
}

// OnMailboxRemoved cancels an in-flight enumeration and deletes queued jobs
// and archive state for the mailbox.
func (s *Service) OnMailboxRemoved(ctx context.Context, mailboxID string) {
	s.mu.Lock()
	if cancel := s.enumCancel[mailboxID]; cancel != nil {
		cancel()
	}
	delete(s.enumActive, mailboxID)
	delete(s.enumCancel, mailboxID)
	s.mu.Unlock()
	if cq := s.queue(s.opts.Store); cq != nil {
		_ = cq.DeleteContentJobsByMailbox(ctx, mailboxID)
	}
	_ = s.opts.Store.Meta().Delete(ctx, s.metaKey(mailboxID))
}
