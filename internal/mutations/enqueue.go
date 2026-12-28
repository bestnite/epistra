package mutations

import (
	"context"
	"errors"
	"strings"
	"time"

	"mail/internal/domain"
)

// EnqueueResult reports whether one message was accepted into the queue or
// rejected before any task was created.
type EnqueueResult struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	JobID       string `json:"jobId,omitempty"`
	Error       string `json:"error,omitempty"`
	Unsupported bool   `json:"unsupported,omitempty"`
}

// EnqueueOutput is the asynchronous mutation submission response.
type EnqueueOutput struct {
	RequestID string          `json:"requestId,omitempty"`
	Results   []EnqueueResult `json:"results"`
}

// Enqueue validates a mutation request, persists accepted jobs and returns
// immediately without touching provider networks.
func (s *Service) Enqueue(ctx context.Context, in Input) (*EnqueueOutput, error) {
	requestID := strings.TrimSpace(in.RequestID)
	if len(requestID) > 128 || hasControl(requestID) {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "requestId", Message: "requestId is invalid"}}}
	}
	norm, fields := normalizeInput(in)
	if len(fields) > 0 {
		return nil, &domain.ValidationError{Fields: fields}
	}
	queue := s.Queue()
	if queue == nil || s.opts.Store == nil {
		return nil, domain.Errorf(domain.ErrUnavailable, "mutation queue is unavailable")
	}
	hash := requestHash(norm.Op, norm.FolderID, norm.IDs)

	type accepted struct {
		index       int
		job         domain.MutationJob
		resultIndex int
	}
	var toInsert []accepted
	results := make([]EnqueueResult, len(norm.IDs))
	type mailboxCache struct {
		mb      *domain.Mailbox
		err     error
		folders []domain.Folder
		listed  bool
	}
	mailboxes := make(map[string]mailboxCache)
	lookup := func(mailboxID string) mailboxCache {
		if c, ok := mailboxes[mailboxID]; ok {
			return c
		}
		mb, err := s.opts.Store.Mailboxes().GetMailbox(ctx, mailboxID)
		c := mailboxCache{mb: mb, err: err}
		mailboxes[mailboxID] = c
		return c
	}
	for idx, id := range norm.IDs {
		res := EnqueueResult{ID: id, Status: "rejected"}
		mailboxID, providerID, perr := domain.ParseMessageID(id)
		if perr != nil {
			res.Error = "invalid_message_id"
			results[idx] = res
			continue
		}
		c := lookup(mailboxID)
		if c.err != nil || c.mb == nil {
			if c.err != nil && !errors.Is(c.err, domain.ErrNotFound) {
				res.Error = ProviderErrorCategory(c.err)
			} else {
				res.Error = "mailbox_not_found"
			}
			results[idx] = res
			continue
		}
		if c.mb.State == domain.MailboxNeedsReauth {
			res.Error = "reauthorization_required"
			results[idx] = res
			continue
		}
		if (norm.Op == "add_label" || norm.Op == "remove_label") && c.mb.Provider != domain.ProviderGmail {
			res.Error = "unsupported"
			res.Unsupported = true
			results[idx] = res
			continue
		}
		providerFolderID := ""
		if NeedsFolder(norm.Op) {
			if !c.listed {
				c.folders, c.err = s.opts.Store.Folders().ListFolders(ctx, mailboxID)
				c.listed = true
				mailboxes[mailboxID] = c
			}
			if c.err != nil {
				res.Error = ProviderErrorCategory(c.err)
				results[idx] = res
				continue
			}
			providerFolderID = ResolveProviderFolderID(c.folders, norm.FolderID)
			if providerFolderID == "" {
				res.Error = "invalid_folder"
				results[idx] = res
				continue
			}
		}
		now := s.now().UTC()
		job := domain.MutationJob{
			ID:            domain.NewID("mut"),
			RequestID:     requestID,
			RequestHash:   hash,
			MailboxID:     mailboxID,
			MessageID:     id,
			ProviderID:    providerID,
			Op:            norm.Op,
			FolderID:      providerFolderID,
			State:         domain.MutationJobPending,
			NextAttemptAt: now,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		results[idx] = EnqueueResult{ID: id, Status: "queued", JobID: job.ID}
		toInsert = append(toInsert, accepted{index: idx, job: job, resultIndex: idx})
	}

	var existing []domain.MutationJob
	insert := func(st domain.Store) error {
		qs, ok := st.(domain.MutationQueueStore)
		if !ok {
			return domain.Errorf(domain.ErrUnavailable, "mutation queue is unavailable")
		}
		repo := qs.MutationJobs()
		if requestID != "" {
			found, err := repo.ListMutationJobsByRequest(ctx, requestID)
			if err != nil {
				return err
			}
			if len(found) > 0 {
				for _, j := range found {
					if j.RequestHash != hash {
						return domain.Errorf(domain.ErrConflict, "requestId was already used with a different request")
					}
				}
				existing = found
				return nil
			}
		}
		jobs := make([]domain.MutationJob, len(toInsert))
		for i := range toInsert {
			jobs[i] = toInsert[i].job
		}
		if err := repo.EnqueueMutationJobs(ctx, jobs); err != nil {
			return err
		}
		for i := range toInsert {
			toInsert[i].job = jobs[i]
			results[toInsert[i].resultIndex].JobID = jobs[i].ID
		}
		return nil
	}

	if len(toInsert) > 0 || requestID != "" {
		if err := s.opts.Store.InTx(ctx, insert); err != nil {
			return nil, err
		}
	}
	if len(existing) > 0 {
		byMessage := make(map[string]domain.MutationJob, len(existing))
		for _, j := range existing {
			byMessage[j.MessageID] = j
		}
		for i := range results {
			if results[i].Status == "queued" || results[i].JobID == "" {
				if j, ok := byMessage[norm.IDs[i]]; ok && results[i].Status == "queued" {
					results[i].JobID = j.ID
				}
			}
		}
	}
	out := &EnqueueOutput{RequestID: requestID, Results: results}
	anyQueued := false
	for _, r := range results {
		if r.Status == "queued" {
			anyQueued = true
			break
		}
	}
	if anyQueued && len(existing) == 0 {
		s.Wake()
	}
	return out, nil
}

// List returns pending jobs by default, or pending plus recent terminal jobs
// when IncludeTerminal is set.
func (s *Service) List(ctx context.Context, query domain.MutationQueueQuery) ([]domain.MutationJob, error) {
	queue := s.Queue()
	if queue == nil {
		return nil, domain.Errorf(domain.ErrUnavailable, "mutation queue is unavailable")
	}
	return queue.ListMutationJobs(ctx, query)
}

// ForgetMailbox removes all queued and terminal jobs for one deleted mailbox.
func (s *Service) ForgetMailbox(ctx context.Context, mailboxID string) error {
	queue := s.Queue()
	if queue == nil {
		return nil
	}
	return queue.DeleteMutationJobsByMailbox(ctx, mailboxID)
}

// Prune removes terminal jobs older than the retention window.
func (s *Service) Prune(ctx context.Context, before time.Time) {
	queue := s.Queue()
	if queue == nil {
		return
	}
	_ = queue.PruneFinishedMutationJobs(ctx, before)
}
