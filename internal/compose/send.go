package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"sync"

	"mail/internal/domain"
)

// revisionLock serializes send and retry operations for one draft revision
// within this service instance. The service is designed as a single instance.
type revisionLock struct {
	mu   sync.Mutex
	refs int
}

var revisionLocks = struct {
	sync.Mutex
	m map[string]*revisionLock
}{m: make(map[string]*revisionLock)}

// lockDraftRevision blocks until no other send or retry for the same
// draft revision is in flight, then returns the unlock function. Locks are
// scoped per service, draft and revision so unrelated drafts never contend.
func lockDraftRevision(s *Service, draftID string, version int64) func() {
	if draftID == "" {
		return func() {}
	}
	key := fmt.Sprintf("%p|%s|%d", s, draftID, version)
	revisionLocks.Lock()
	l := revisionLocks.m[key]
	if l == nil {
		l = &revisionLock{}
		revisionLocks.m[key] = l
	}
	l.refs++
	revisionLocks.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		revisionLocks.Lock()
		l.refs--
		if l.refs == 0 {
			delete(revisionLocks.m, key)
		}
		revisionLocks.Unlock()
	}
}

// GetAttempt returns one frozen send attempt.
func (s *Service) GetAttempt(ctx context.Context, id string) (*domain.SendAttempt, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	a, err := s.store.Attempts().GetAttempt(ctx, strings.TrimSpace(id))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("attempt: %w", domain.ErrNotFound)
		}
		return nil, err
	}
	return a, nil
}

// ListAttempts lists attempts filtered by the query (mailbox, draft, statuses,
// unresolved). If q.Limit is zero a default page of 100 is used.
func (s *Service) ListAttempts(ctx context.Context, q domain.AttemptQuery) ([]domain.SendAttempt, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	if q.Limit <= 0 {
		q.Limit = 100
	}
	return s.store.Attempts().ListAttempts(ctx, q)
}

func validateIdempotencyKey(key string) error {
	if strings.TrimSpace(key) == "" {
		return &domain.ValidationError{Fields: []domain.FieldError{{Field: "idempotencyKey", Message: "idempotencyKey is required"}}}
	}
	if len(key) > 128 {
		return &domain.ValidationError{Fields: []domain.FieldError{{Field: "idempotencyKey", Message: "idempotencyKey is too long"}}}
	}
	if hasHeaderControl(key) {
		return &domain.ValidationError{Fields: []domain.FieldError{{Field: "idempotencyKey", Message: "idempotencyKey contains control characters"}}}
	}
	return nil
}

// SendDraft freezes one draft revision, records a pending attempt before
// contacting the provider, and dispatches it once.
//
// Repeating the same (draftID, idempotencyKey) returns the stored attempt
// unchanged. A different key for the same revision conflicts: pending with
// code "send_in_progress", any terminal attempt with
// "revision_already_attempted". The draft is marked sent only for an accepted
// result; partial, rejected and unknown outcomes keep the draft available and
// are never retried automatically.
func (s *Service) SendDraft(ctx context.Context, draftID string, expectedVersion int64, idempotencyKey string) (*domain.SendAttempt, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	if err := s.requireFiles(); err != nil {
		return nil, err
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return nil, err
	}
	draftID = strings.TrimSpace(draftID)
	if draftID == "" {
		return nil, fmt.Errorf("draft: %w", domain.ErrNotFound)
	}

	// Hold the revision lock across the existence checks, attempt insertion
	// and provider dispatch so concurrent sends of the same revision cannot
	// both observe a sendable state and deliver twice.
	unlock := lockDraftRevision(s, draftID, expectedVersion)
	defer unlock()

	// Idempotent replay is checked before draft state so a repeated request
	// still returns its attempt after the draft was sent or discarded.
	if existing, err := s.store.Attempts().GetAttemptByIdempotencyKey(ctx, draftID, idempotencyKey); err == nil && existing != nil {
		return existing, nil
	} else if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return nil, err
	}

	d, err := s.store.Drafts().GetDraft(ctx, draftID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("draft: %w", domain.ErrNotFound)
		}
		return nil, err
	}
	if d.Version != expectedVersion {
		return nil, &DraftConflictError{Current: d, Reason: "version_mismatch"}
	}

	// Same-revision attempt conflicts.
	if pending, perr := s.store.Attempts().GetPendingAttemptForRevision(ctx, draftID, d.Version); perr == nil && pending != nil {
		return nil, &SendConflictError{Code: SendConflictInProgress, Attempt: pending, Detail: "a send attempt for this revision is pending"}
	} else if perr != nil && !errors.Is(perr, domain.ErrNotFound) {
		return nil, perr
	}
	attempts, err := s.store.Attempts().ListAttempts(ctx, domain.AttemptQuery{DraftID: draftID, Limit: 1000})
	if err != nil {
		return nil, err
	}
	for i := range attempts {
		a := attempts[i]
		if a.Status == AttemptPending {
			continue
		}
		if a.DraftVersion == d.Version && a.IdempotencyKey != idempotencyKey {
			return nil, &SendConflictError{Code: SendConflictRevisionAlreadyAttempted, Attempt: &a, Detail: "this revision already has a recorded attempt; use explicit retry"}
		}
	}

	if d.Status != StatusDraft {
		return nil, &SendConflictError{Code: SendConflictDraftNotSendable, Detail: "draft is not in draft status"}
	}
	if err := s.validateDraftForSend(ctx, d); err != nil {
		return nil, err
	}

	mb, err := s.lookupMailbox(ctx, d.MailboxID)
	if err != nil {
		return nil, err
	}
	now := s.currentTime()
	built, err := s.buildOutgoingMessage(ctx, mb, d, now)
	if err != nil {
		return nil, err
	}
	if err := checkEncodedSize(mb.Provider, built.frozen.Raw); err != nil {
		return nil, err
	}
	frozenJSON, err := json.Marshal(&built.frozen)
	if err != nil {
		return nil, fmt.Errorf("freeze message: %w", err)
	}
	frozenUploads := dedupeStrings(append(append([]string{}, built.frozen.InlineUploadIDs...), built.frozen.AttachmentUploadIDs...))
	attempt := &domain.SendAttempt{
		ID:              domain.NewID("att"),
		MailboxID:       d.MailboxID,
		DraftID:         d.ID,
		DraftVersion:    d.Version,
		IdempotencyKey:  idempotencyKey,
		Status:          AttemptPending,
		Frozen:          frozenJSON,
		FrozenUploadIDs: frozenUploads,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.store.Attempts().CreateAttempt(ctx, attempt); err != nil {
		if errors.Is(err, domain.ErrConflict) {
			if existing, gerr := s.store.Attempts().GetAttemptByIdempotencyKey(ctx, draftID, idempotencyKey); gerr == nil && existing != nil {
				return existing, nil
			}
			if pending, perr := s.store.Attempts().GetPendingAttemptForRevision(ctx, draftID, d.Version); perr == nil && pending != nil {
				return nil, &SendConflictError{Code: SendConflictInProgress, Attempt: pending, Detail: "a send attempt for this revision is pending"}
			}
			if all, lerr := s.store.Attempts().ListAttempts(ctx, domain.AttemptQuery{DraftID: draftID, Limit: 1000}); lerr == nil {
				for i := range all {
					a := all[i]
					if a.Status == AttemptPending {
						continue
					}
					if a.DraftVersion == d.Version && a.IdempotencyKey != idempotencyKey {
						return nil, &SendConflictError{Code: SendConflictRevisionAlreadyAttempted, Attempt: &a}
					}
				}
			}
		}
		return nil, err
	}
	return s.dispatchAttempt(ctx, attempt, &built.frozen)
}

// RetryAttempt explicitly retries a terminal attempt. Accepted attempts cannot
// be retried; partial attempts retry only the failed recipients (via
// OutgoingMessage.DirectTo); unknown attempts require confirmUnknown=true and
// carry a duplicate-delivery warning. Rejected attempts retry the whole frozen
// message. The retry creates a new attempt with RetryOf set and never touches
// draft edits.
func (s *Service) RetryAttempt(ctx context.Context, attemptID, idempotencyKey string, confirmUnknown bool) (*domain.SendAttempt, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return nil, err
	}
	orig, err := s.store.Attempts().GetAttempt(ctx, strings.TrimSpace(attemptID))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("attempt: %w", domain.ErrNotFound)
		}
		return nil, err
	}

	// Retries share the per-revision lock with SendDraft. The attempt is
	// re-read after acquiring it so a concurrent retry that already finished
	// is observed with its terminal state instead of the stale snapshot.
	if orig.DraftID != "" {
		unlock := lockDraftRevision(s, orig.DraftID, orig.DraftVersion)
		defer unlock()
		orig, err = s.store.Attempts().GetAttempt(ctx, orig.ID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil, fmt.Errorf("attempt: %w", domain.ErrNotFound)
			}
			return nil, err
		}
	}

	if existing, gerr := s.store.Attempts().GetAttemptByIdempotencyKey(ctx, orig.DraftID, idempotencyKey); gerr == nil && existing != nil {
		if existing.RetryOf == orig.ID {
			return existing, nil
		}
		return nil, &SendConflictError{Code: SendConflictIdempotencyKeyReused, Attempt: existing, Detail: "idempotency key already used for another attempt"}
	} else if gerr != nil && !errors.Is(gerr, domain.ErrNotFound) {
		return nil, gerr
	}

	switch orig.Status {
	case AttemptPending:
		return nil, &SendConflictError{Code: SendConflictAttemptPending, Attempt: orig, Detail: "attempt is still pending"}
	case AttemptAccepted:
		return nil, &SendConflictError{Code: SendConflictAttemptAccepted, Attempt: orig, Detail: "accepted attempts cannot be retried"}
	case AttemptUnknown:
		if !confirmUnknown {
			return nil, &SendConflictError{Code: SendConflictConfirmUnknown, Attempt: orig, Detail: "confirmUnknown must be true to retry an unknown outcome"}
		}
	case AttemptPartial:
		if len(failedRecipientsOf(orig)) == 0 {
			return nil, &SendConflictError{Code: SendConflictNothingToRetry, Attempt: orig, Detail: "partial attempt has no failed recipients"}
		}
	case AttemptRejected:
	default:
		return nil, fmt.Errorf("attempt state: %w", domain.ErrInvalid)
	}

	if len(orig.Frozen) == 0 {
		return nil, fmt.Errorf("attempt frozen state missing: %w", domain.ErrInvalid)
	}
	var frozen FrozenMessage
	if err := json.Unmarshal(orig.Frozen, &frozen); err != nil || len(frozen.Raw) == 0 {
		return nil, fmt.Errorf("attempt frozen state invalid: %w", domain.ErrInvalid)
	}
	frozen.MailboxID = orig.MailboxID
	frozen.To = cloneAddresses(frozen.To)
	frozen.Cc = cloneAddresses(frozen.Cc)
	frozen.Bcc = cloneAddresses(frozen.Bcc)
	frozen.DirectTo = append([]string(nil), frozen.DirectTo...)
	frozen.Raw = append([]byte(nil), frozen.Raw...)

	warning := ""
	switch orig.Status {
	case AttemptPartial:
		failed := failedRecipientsOf(orig)
		direct := make([]string, 0, len(failed))
		for _, addr := range failed {
			if hasHeaderControl(addr) {
				return nil, fmt.Errorf("attempt failed recipient invalid: %w", domain.ErrInvalid)
			}
			parsed, perr := domain.ParseAddress(addr)
			if perr != nil {
				return nil, fmt.Errorf("attempt failed recipient invalid: %w", domain.ErrInvalid)
			}
			direct = append(direct, parsed.Email)
		}
		frozen.DirectTo = direct
	case AttemptUnknown:
		warning = WarningDuplicatePossible
	}

	if orig.DraftID != "" {
		if pending, perr := s.store.Attempts().GetPendingAttemptForRevision(ctx, orig.DraftID, orig.DraftVersion); perr == nil && pending != nil {
			return nil, &SendConflictError{Code: SendConflictInProgress, Attempt: pending, Detail: "a send attempt for this revision is pending"}
		} else if perr != nil && !errors.Is(perr, domain.ErrNotFound) {
			return nil, perr
		}
		// A concurrent retry of the same revision may have completed while
		// this request waited for the revision lock. Its accepted, partial or
		// unknown outcome means delivery was already (possibly) attempted;
		// retrying this older attempt again could deliver duplicates.
		siblings, lerr := s.store.Attempts().ListAttempts(ctx, domain.AttemptQuery{DraftID: orig.DraftID, Limit: 1000})
		if lerr != nil {
			return nil, lerr
		}
		for i := range siblings {
			a := siblings[i]
			if a.ID == orig.ID || a.DraftVersion != orig.DraftVersion {
				continue
			}
			switch a.Status {
			case AttemptAccepted:
				return nil, &SendConflictError{Code: SendConflictAttemptAccepted, Attempt: &a, Detail: "a later attempt for this revision was accepted"}
			case AttemptPartial, AttemptUnknown:
				return nil, &SendConflictError{Code: SendConflictRevisionAlreadyAttempted, Attempt: &a, Detail: "this revision already has a later attempt; retry the latest attempt"}
			}
		}
	}
	mb, err := s.lookupMailbox(ctx, orig.MailboxID)
	if err != nil {
		return nil, err
	}
	if err := checkEncodedSize(mb.Provider, frozen.Raw); err != nil {
		return nil, err
	}

	frozenJSON, err := json.Marshal(&frozen)
	if err != nil {
		return nil, fmt.Errorf("freeze message: %w", err)
	}
	now := s.currentTime()
	na := &domain.SendAttempt{
		ID:              domain.NewID("att"),
		MailboxID:       orig.MailboxID,
		DraftID:         orig.DraftID,
		DraftVersion:    orig.DraftVersion,
		IdempotencyKey:  idempotencyKey,
		RetryOf:         orig.ID,
		Status:          AttemptPending,
		Frozen:          frozenJSON,
		FrozenUploadIDs: append([]string(nil), orig.FrozenUploadIDs...),
		Warning:         warning,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.store.Attempts().CreateAttempt(ctx, na); err != nil {
		if errors.Is(err, domain.ErrConflict) {
			if existing, gerr := s.store.Attempts().GetAttemptByIdempotencyKey(ctx, orig.DraftID, idempotencyKey); gerr == nil && existing != nil {
				if existing.RetryOf == orig.ID {
					return existing, nil
				}
				return nil, &SendConflictError{Code: SendConflictIdempotencyKeyReused, Attempt: existing}
			}
			if orig.DraftID != "" {
				if pending, perr := s.store.Attempts().GetPendingAttemptForRevision(ctx, orig.DraftID, orig.DraftVersion); perr == nil && pending != nil {
					return nil, &SendConflictError{Code: SendConflictInProgress, Attempt: pending}
				}
			}
		}
		return nil, err
	}
	return s.dispatchAttempt(ctx, na, &frozen)
}

func failedRecipientsOf(a *domain.SendAttempt) []string {
	if len(a.FailedRecipients) > 0 {
		return sortedFailedRecipients(a.FailedRecipients)
	}
	seen := make(map[string]bool)
	var out []string
	for _, r := range a.Recipients {
		if (r.Status == "rejected" || r.Status == "unknown") && r.Address != "" && !seen[r.Address] {
			seen[r.Address] = true
			out = append(out, r.Address)
		}
	}
	return out
}

// SendRaw submits a fully-formed raw message for auxiliary services (MDN read
// receipts, list commands). It records a pending attempt with an empty DraftID
// and frozen raw bytes before contacting the provider and returns the updated
// attempt. No draft freeze or draft status change is involved.
func (s *Service) SendRaw(ctx context.Context, mailboxID string, msg domain.OutgoingMessage) (*domain.SendAttempt, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	mailboxID = strings.TrimSpace(mailboxID)
	if mailboxID == "" {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailboxId is required"}}}
	}
	mb, err := s.lookupMailbox(ctx, mailboxID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("mailbox: %w", domain.ErrNotFound)
		}
		return nil, err
	}
	if len(msg.Raw) == 0 {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "raw", Message: "raw message is required"}}}
	}
	fe := &fieldErrors{}
	if hasHeaderControl(msg.Subject) {
		fe.add("subject", "must not contain control characters or line breaks")
	}
	if hasHeaderControl(msg.ReplyTo) {
		fe.add("replyTo", "must not contain control characters or line breaks")
	}
	to := parseAddressListField(fe, "to", msg.To)
	cc := parseAddressListField(fe, "cc", msg.Cc)
	bcc := parseAddressListField(fe, "bcc", msg.Bcc)
	if len(to)+len(cc)+len(bcc) == 0 && len(msg.DirectTo) == 0 {
		fe.add("to", "at least one recipient is required")
	}
	var direct []string
	for i, addr := range msg.DirectTo {
		idx := fmt.Sprintf("directTo[%d]", i)
		if hasHeaderControl(addr) || strings.TrimSpace(addr) == "" {
			fe.add(idx, "invalid address")
			continue
		}
		parsed, perr := domain.ParseAddress(addr)
		if perr != nil {
			fe.add(idx, "invalid address")
			continue
		}
		direct = append(direct, parsed.Email)
	}
	from := msg.From
	if strings.TrimSpace(from.Email) == "" {
		mf, ferr := mailboxFromAddress(mb)
		if ferr != nil {
			return nil, ferr
		}
		from = mf
	} else {
		if hasHeaderControl(from.Name) || hasHeaderControl(from.Email) {
			fe.add("from", "must not contain control characters or line breaks")
		} else {
			formatted := (&mail.Address{Name: from.Name, Address: from.Email}).String()
			if parsed, perr := domain.ParseAddress(formatted); perr == nil {
				from = parsed
			} else {
				fe.add("from", "invalid address")
			}
		}
	}
	if fe.len() > 0 {
		return nil, fe.err()
	}
	if err := checkEncodedSize(mb.Provider, msg.Raw); err != nil {
		return nil, err
	}
	now := s.currentTime()
	frozen := FrozenMessage{
		MailboxID:      mb.ID,
		From:           from,
		To:             to,
		Cc:             cc,
		Bcc:            bcc,
		ReplyTo:        strings.TrimSpace(msg.ReplyTo),
		Subject:        msg.Subject,
		MessageID:      msg.MessageID,
		Raw:            append([]byte(nil), msg.Raw...),
		DirectTo:       direct,
		SentFolderHint: msg.SentFolderHint,
	}
	frozenJSON, err := json.Marshal(&frozen)
	if err != nil {
		return nil, fmt.Errorf("freeze message: %w", err)
	}
	attempt := &domain.SendAttempt{
		ID:             domain.NewID("att"),
		MailboxID:      mb.ID,
		IdempotencyKey: "raw_" + domain.RandomToken(12),
		Status:         AttemptPending,
		Frozen:         frozenJSON,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := s.store.Attempts().CreateAttempt(ctx, attempt); err != nil {
		return nil, err
	}
	return s.dispatchAttempt(ctx, attempt, &frozen)
}

// dispatchAttempt contacts the provider once for an already-recorded pending
// attempt, persists the outcome and marks the draft sent only when accepted.
// Any ambiguity maps to "unknown" so callers never auto-resend.
func (s *Service) dispatchAttempt(ctx context.Context, attempt *domain.SendAttempt, frozen *FrozenMessage) (*domain.SendAttempt, error) {
	var res domain.SendResult
	mb, mbErr := s.store.Mailboxes().GetMailbox(ctx, attempt.MailboxID)
	if mbErr != nil {
		if ctx.Err() != nil {
			res = domain.SendResult{Status: domain.SendUnknown, Error: ctxErrorCategory(ctx.Err()), Warning: "outcome_unknown"}
		} else {
			res = domain.SendResult{Status: domain.SendRejected, Error: "mailbox_unavailable"}
		}
	} else if s.providers == nil {
		res = domain.SendResult{Status: domain.SendRejected, Error: "provider_unavailable"}
	} else {
		prov, perr := s.providers.ForMailbox(ctx, mb)
		if perr != nil || prov == nil {
			if ctx.Err() != nil {
				res = domain.SendResult{Status: domain.SendUnknown, Error: ctxErrorCategory(ctx.Err()), Warning: "outcome_unknown"}
			} else {
				res = domain.SendResult{Status: domain.SendRejected, Error: "provider_unavailable"}
			}
		} else {
			out := frozen.Outgoing()
			out.MailboxID = attempt.MailboxID
			r, serr := prov.Send(ctx, out)
			_ = prov.Close()
			if r.Status == "" {
				if serr != nil {
					r.Status = domain.SendUnknown
					r.Error = classifySendError(ctx, serr)
					if r.Warning == "" {
						r.Warning = "outcome_unknown"
					}
				} else {
					r.Status = domain.SendUnknown
					r.Error = "invalid_provider_result"
					if r.Warning == "" {
						r.Warning = "outcome_unknown"
					}
				}
			} else if serr != nil {
				if r.Error == "" {
					r.Error = classifySendError(ctx, serr)
				}
				if r.Status != domain.SendAccepted && r.Status != domain.SendPartial && r.Status != domain.SendRejected && r.Status != domain.SendUnknown {
					r.Status = domain.SendUnknown
				}
			}
			res = r
		}
	}

	status := normalizeSendStatus(res.Status)
	errorText := sanitizeAttemptText(res.Error)
	outcomes := append([]domain.SendRecipientOutcome(nil), res.RecipientOutcomes...)
	failed := make(map[string]string, len(res.FailedRecipients))
	for k, v := range res.FailedRecipients {
		failed[k] = sanitizeAttemptText(v)
	}
	envelope := envelopeRecipients(frozen)
	if len(outcomes) == 0 && len(envelope) > 0 {
		for _, addr := range envelope {
			switch status {
			case AttemptAccepted:
				outcomes = append(outcomes, domain.SendRecipientOutcome{Address: addr, Status: "accepted"})
			case AttemptRejected:
				reason := errorText
				if reason == "" {
					reason = "rejected"
				}
				outcomes = append(outcomes, domain.SendRecipientOutcome{Address: addr, Status: "rejected", Reason: reason})
			case AttemptPartial:
				reason, isFailed := failed[addr]
				if isFailed {
					if reason == "" {
						reason = "rejected"
					}
					outcomes = append(outcomes, domain.SendRecipientOutcome{Address: addr, Status: "rejected", Reason: reason})
				} else {
					outcomes = append(outcomes, domain.SendRecipientOutcome{Address: addr, Status: "accepted"})
				}
			default:
				outcomes = append(outcomes, domain.SendRecipientOutcome{Address: addr, Status: "unknown", Reason: errorText})
			}
		}
	}
	switch status {
	case AttemptPartial:
		if len(failed) == 0 {
			for _, o := range outcomes {
				if o.Status == "rejected" || o.Status == "unknown" {
					reason := o.Reason
					if reason == "" {
						reason = "rejected"
					}
					failed[o.Address] = reason
				}
			}
		}
	case AttemptRejected:
		if len(failed) == 0 {
			for _, addr := range envelope {
				reason := errorText
				if reason == "" {
					reason = "rejected"
				}
				failed[addr] = reason
			}
		}
	}
	if len(failed) == 0 {
		failed = nil
	}

	attempt.Status = status
	attempt.ProviderMessageID = sanitizeAttemptText(res.ProviderMessageID)
	attempt.FailedRecipients = failed
	attempt.Recipients = outcomes
	if w := sanitizeAttemptText(res.Warning); w != "" {
		attempt.Warning = w
	}
	attempt.Error = errorText
	attempt.UpdatedAt = s.currentTime()

	persistCtx := context.WithoutCancel(ctx)
	if err := s.store.Attempts().UpdateAttempt(persistCtx, attempt); err != nil {
		return attempt, err
	}
	if status == AttemptAccepted && attempt.DraftID != "" {
		if err := s.markDraftSent(persistCtx, attempt); err != nil {
			return attempt, fmt.Errorf("mark draft sent: %w", err)
		}
	}
	return attempt, nil
}

func normalizeSendStatus(s domain.SendStatus) string {
	switch s {
	case domain.SendAccepted:
		return AttemptAccepted
	case domain.SendPartial:
		return AttemptPartial
	case domain.SendRejected:
		return AttemptRejected
	case domain.SendUnknown:
		return AttemptUnknown
	}
	return AttemptUnknown
}

func envelopeRecipients(f *FrozenMessage) []string {
	var raw []string
	if len(f.DirectTo) > 0 {
		raw = f.DirectTo
	} else {
		for _, list := range [][]domain.Address{f.To, f.Cc, f.Bcc} {
			for _, a := range list {
				raw = append(raw, a.Email)
			}
		}
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(raw))
	for _, addr := range raw {
		key := strings.ToLower(strings.TrimSpace(addr))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, strings.TrimSpace(addr))
	}
	return out
}

func ctxErrorCategory(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "canceled"
}

func classifySendError(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return "canceled"
	}
	return "transport_ambiguous"
}

func sanitizeAttemptText(s string) string {
	s = strings.NewReplacer("\r", " ", "\n", " ", "\x00", "").Replace(s)
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if len(out) > 500 {
		out = out[:500]
	}
	return out
}

// markDraftSent records status "sent" without bumping the draft version. A
// newer edited revision is left untouched.
func (s *Service) markDraftSent(ctx context.Context, attempt *domain.SendAttempt) error {
	if attempt.DraftID == "" {
		return nil
	}
	for i := 0; i < 3; i++ {
		d, err := s.store.Drafts().GetDraft(ctx, attempt.DraftID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil
			}
			return err
		}
		if d.Version != attempt.DraftVersion {
			return nil
		}
		if d.Status == StatusSent {
			return nil
		}
		d.Status = StatusSent
		d.UpdatedAt = s.currentTime()
		if err := s.store.Drafts().UpdateDraft(ctx, d, attempt.DraftVersion); err != nil {
			if errors.Is(err, domain.ErrConflict) {
				continue
			}
			return err
		}
		return nil
	}
	return nil
}
