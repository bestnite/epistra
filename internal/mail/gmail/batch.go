package gmail

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"mail/internal/domain"
)

const (
	gmailBatchModifyMax = 1000
	// gmailBatchFallbackMaxRequests bounds the extra requests one MutateBatch
	// call may spend isolating failed chunks. Without it a rejected 1000-message
	// chunk would turn into 1000 per-message requests.
	gmailBatchFallbackMaxRequests = 12
)

var _ domain.BatchMutator = (*Provider)(nil)

type batchModifyRequest struct {
	IDs            []string `json:"ids"`
	AddLabelIDs    []string `json:"addLabelIds,omitempty"`
	RemoveLabelIDs []string `json:"removeLabelIds,omitempty"`
}

// gmailBatchLabels maps a mutation onto the same label changes Mutate sends
// through messages.modify. trash has no batchModify representation.
func gmailBatchLabels(m domain.Mutation) (add, remove []string, err error) {
	folderID := strings.TrimSpace(m.FolderID)
	switch m.Op {
	case "read":
		return nil, []string{"UNREAD"}, nil
	case "unread":
		return []string{"UNREAD"}, nil, nil
	case "flag":
		return []string{"STARRED"}, nil, nil
	case "unflag":
		return nil, []string{"STARRED"}, nil
	case "archive":
		return nil, []string{"INBOX"}, nil
	case "junk":
		return []string{"SPAM"}, []string{"INBOX"}, nil
	case "not_junk":
		return []string{"INBOX"}, []string{"SPAM"}, nil
	case "move":
		if folderID == "" {
			return nil, nil, fmt.Errorf("%w: move requires a destination folder", domain.ErrInvalid)
		}
		if folderID == "INBOX" {
			return []string{folderID}, nil, nil
		}
		return []string{folderID}, []string{"INBOX"}, nil
	case "add_label":
		if folderID == "" {
			return nil, nil, fmt.Errorf("%w: add_label requires a label id", domain.ErrInvalid)
		}
		return []string{folderID}, nil, nil
	case "remove_label":
		if folderID == "" {
			return nil, nil, fmt.Errorf("%w: remove_label requires a label id", domain.ErrInvalid)
		}
		return nil, []string{folderID}, nil
	default:
		return nil, nil, fmt.Errorf("%w: unsupported gmail mutation", domain.ErrInvalid)
	}
}

// gmailBatchCanFallback reports whether a whole-batch failure is worth
// retrying per message. Throttling, transport outages and account-level auth
// failures would only be amplified by per-message retries, so their category
// is reported directly for every item.
func gmailBatchCanFallback(err error) bool {
	if err == nil {
		return false
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return false
	case errors.Is(err, domain.ErrRateLimited), errors.Is(err, domain.ErrUnavailable):
		return false
	case errors.Is(err, domain.ErrUnauthorized), errors.Is(err, domain.ErrForbidden):
		return false
	}
	return true
}

type gmailBatchItem struct {
	idx int
	id  string
}

type gmailBatchFallbackBudget struct {
	remaining int
	// abort stops further fallback requests after a non-fallback error such as
	// throttling, auth failure, transport outage or timeout.
	abort error
}

func newGmailBatchFallbackBudget() *gmailBatchFallbackBudget {
	return &gmailBatchFallbackBudget{remaining: gmailBatchFallbackMaxRequests}
}

func (b *gmailBatchFallbackBudget) take() bool {
	if b.remaining <= 0 {
		return false
	}
	b.remaining--
	return true
}

// gmailBatchBudgetExhausted reports an explicitly retryable per-message error
// for items whose fallback isolation ran out of budget. It never wraps the
// rejected batch error as the item's category because innocent messages in
// the chunk were not proven invalid.
func gmailBatchBudgetExhausted(cause error) error {
	if cause == nil {
		return fmt.Errorf("%w: gmail batch fallback budget exhausted", domain.ErrUnavailable)
	}
	return fmt.Errorf("%w: gmail batch fallback budget exhausted (batch error: %v)", domain.ErrUnavailable, cause)
}

// fallbackGmailBatchChunk isolates failures inside one chunk. Small chunks
// keep the existing per-message retry order so one bad id does not hide the
// outcomes of the rest; larger chunks bisect with batchModify requests so the
// number of fallback requests stays bounded and aligned results are still
// produced for every successfully isolated item.
func (p *Provider) fallbackGmailBatchChunk(ctx context.Context, chunk []gmailBatchItem, m domain.Mutation, add, remove []string, cause error, budget *gmailBatchFallbackBudget, results []error) {
	if len(chunk) == 0 {
		return
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		for _, item := range chunk {
			results[item.idx] = ctxErr
		}
		return
	}
	if budget.abort != nil {
		for _, item := range chunk {
			results[item.idx] = budget.abort
		}
		return
	}
	if len(chunk) <= budget.remaining {
		for _, item := range chunk {
			if ctxErr := ctx.Err(); ctxErr != nil {
				results[item.idx] = ctxErr
				continue
			}
			if budget.abort != nil {
				results[item.idx] = budget.abort
				continue
			}
			if !budget.take() {
				results[item.idx] = gmailBatchBudgetExhausted(cause)
				continue
			}
			err := p.Mutate(ctx, item.id, m)
			results[item.idx] = err
			if err != nil && !gmailBatchCanFallback(err) {
				budget.abort = err
			}
		}
		return
	}
	// The whole chunk was already rejected; start isolating from its halves.
	mid := len(chunk) / 2
	p.isolateGmailBatchChunk(ctx, chunk[:mid], m, add, remove, cause, budget, results)
	p.isolateGmailBatchChunk(ctx, chunk[mid:], m, add, remove, cause, budget, results)
}

func (p *Provider) isolateGmailBatchChunk(ctx context.Context, chunk []gmailBatchItem, m domain.Mutation, add, remove []string, cause error, budget *gmailBatchFallbackBudget, results []error) {
	if len(chunk) == 0 {
		return
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		for _, item := range chunk {
			results[item.idx] = ctxErr
		}
		return
	}
	if budget.abort != nil {
		for _, item := range chunk {
			results[item.idx] = budget.abort
		}
		return
	}
	if len(chunk) == 1 {
		if !budget.take() {
			results[chunk[0].idx] = gmailBatchBudgetExhausted(cause)
			return
		}
		results[chunk[0].idx] = p.Mutate(ctx, chunk[0].id, m)
		return
	}
	if !budget.take() {
		err := gmailBatchBudgetExhausted(cause)
		for _, item := range chunk {
			results[item.idx] = err
		}
		return
	}
	ids := make([]string, len(chunk))
	for i, item := range chunk {
		ids[i] = item.id
	}
	req := batchModifyRequest{IDs: ids, AddLabelIDs: add, RemoveLabelIDs: remove}
	err := p.doPOSTJSON(ctx, "/users/me/messages/batchModify", nil, req, nil)
	if err == nil {
		return
	}
	if !gmailBatchCanFallback(err) {
		budget.abort = err
		for _, item := range chunk {
			results[item.idx] = err
		}
		return
	}
	mid := len(chunk) / 2
	p.isolateGmailBatchChunk(ctx, chunk[:mid], m, add, remove, err, budget, results)
	p.isolateGmailBatchChunk(ctx, chunk[mid:], m, add, remove, err, budget, results)
}

// MutateBatch applies one mutation to several messages with batchModify,
// chunked at Gmail's per-request limit. trash falls back to per-message
// Mutate. When a whole chunk fails with a fallback-eligible error, small
// chunks retry each item once through Mutate and large chunks bisect the
// chunk under a strict fallback request budget; unresolved items receive a
// retryable ErrUnavailable result when that budget is exhausted.
func (p *Provider) MutateBatch(ctx context.Context, providerIDs []string, m domain.Mutation) ([]error, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(providerIDs) == 0 {
		return nil, nil
	}
	results := make([]error, len(providerIDs))
	if m.Op == "trash" {
		for i, providerID := range providerIDs {
			if err := ctx.Err(); err != nil {
				results[i] = err
				continue
			}
			results[i] = p.Mutate(ctx, providerID, m)
		}
		return results, nil
	}
	add, remove, opErr := gmailBatchLabels(m)
	if opErr != nil {
		for i := range results {
			results[i] = opErr
		}
		return results, nil
	}
	valid := make([]gmailBatchItem, 0, len(providerIDs))
	for i, raw := range providerIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			results[i] = fmt.Errorf("%w: gmail message id is required", domain.ErrInvalid)
			continue
		}
		valid = append(valid, gmailBatchItem{idx: i, id: id})
	}
	fallbackBudget := newGmailBatchFallbackBudget()
	for start := 0; start < len(valid); start += gmailBatchModifyMax {
		end := start + gmailBatchModifyMax
		if end > len(valid) {
			end = len(valid)
		}
		chunk := valid[start:end]
		ids := make([]string, len(chunk))
		for i, item := range chunk {
			ids[i] = item.id
		}
		req := batchModifyRequest{IDs: ids, AddLabelIDs: add, RemoveLabelIDs: remove}
		err := p.doPOSTJSON(ctx, "/users/me/messages/batchModify", nil, req, nil)
		if err == nil {
			continue
		}
		if !gmailBatchCanFallback(err) {
			for _, item := range chunk {
				results[item.idx] = err
			}
			continue
		}
		p.fallbackGmailBatchChunk(ctx, chunk, m, add, remove, err, fallbackBudget, results)
	}
	return results, nil
}
