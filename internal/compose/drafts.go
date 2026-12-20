package compose

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"sort"
	"strings"
	"time"

	"mail/internal/domain"
)

// DraftInput is the full editable draft state supplied to CreateDraft and
// UpdateDraft. MailboxID is required on create and ignored/rejected on update
// if it names another mailbox.
type DraftInput struct {
	MailboxID        string
	Mode             string
	Subject          string
	To               []domain.Address
	Cc               []domain.Address
	Bcc              []domain.Address
	ReplyTo          string
	InReplyTo        string
	References       string
	BodyHTML         string
	BodyText         string
	QuoteHTML        string
	QuoteText        string
	InlineUploadIDs  []string
	AttachmentIDs    []string
	SignatureAuto    bool
	UnsubscribeDraft bool
}

// CreateDraft validates and stores a new draft at version 1.
func (s *Service) CreateDraft(ctx context.Context, in DraftInput) (*domain.Draft, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	mailboxID := strings.TrimSpace(in.MailboxID)
	if mailboxID == "" {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailboxId is required"}}}
	}
	if _, err := s.lookupMailbox(ctx, mailboxID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailbox does not exist"}}}
		}
		return nil, err
	}
	now := s.currentTime()
	id := domain.NewID("dr")
	d, err := s.buildDraft(ctx, mailboxID, id, 1, StatusDraft, now, now, nil, in, false)
	if err != nil {
		return nil, err
	}
	if err := s.store.Drafts().CreateDraft(ctx, d); err != nil {
		return nil, err
	}
	return d, nil
}

// buildDraft validates input as one unit and assembles the Draft record.
// base carries fields that must survive an update (CreatedAt and Unsubscribe).
func (s *Service) buildDraft(ctx context.Context, mailboxID, id string, version int64, status string, created, now time.Time, base *domain.Draft, in DraftInput, forSend bool) (*domain.Draft, error) {
	unsub := in.UnsubscribeDraft || (base != nil && base.UnsubscribeDraft)

	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" {
		if unsub {
			mode = ModePlain
		} else {
			var err error
			mode, err = s.defaultMode(ctx, mailboxID)
			if err != nil {
				return nil, err
			}
		}
	}

	fe := &fieldErrors{}
	if mode != ModeRich && mode != ModePlain {
		fe.add("mode", `must be "rich" or "plain"`)
	}
	validateHeaderValue(fe, "subject", in.Subject)
	if hasHeaderControl(in.ReplyTo) {
		fe.add("replyTo", "must not contain control characters or line breaks")
	}
	replyTo := strings.TrimSpace(in.ReplyTo)
	if replyTo != "" {
		if _, err := domain.ParseAddress(replyTo); err != nil {
			fe.add("replyTo", "invalid address")
		}
	}
	if hasHeaderControl(in.InReplyTo) {
		fe.add("inReplyTo", "must not contain control characters or line breaks")
	}
	if hasHeaderControl(in.References) {
		fe.add("references", "must not contain control characters or line breaks")
	}
	inReplyTo := strings.TrimSpace(in.InReplyTo)
	references := strings.TrimSpace(in.References)

	to := parseAddressListField(fe, "to", in.To)
	cc := parseAddressListField(fe, "cc", in.Cc)
	bcc := parseAddressListField(fe, "bcc", in.Bcc)
	totalRecipients := len(to) + len(cc) + len(bcc)

	if forSend && totalRecipients == 0 {
		fe.add("to", "at least one recipient is required")
	}

	invalidHTML := false
	if unsub {
		if mode != ModePlain {
			fe.add("mode", "unsubscribe drafts must be plain text")
		}
		if len(to) != 1 || len(cc) != 0 || len(bcc) != 0 {
			fe.add("to", "unsubscribe drafts require exactly one recipient")
		}
		if in.BodyHTML != "" {
			fe.add("bodyHtml", "unsubscribe drafts cannot contain HTML")
			invalidHTML = true
		}
		if in.QuoteHTML != "" || in.QuoteText != "" {
			fe.add("quoteHtml", "unsubscribe drafts cannot contain quoted content")
		}
		if len(in.InlineUploadIDs) > 0 {
			fe.add("inlineUploadIds", "unsubscribe drafts cannot contain inline images")
		}
		if len(in.AttachmentIDs) > 0 {
			fe.add("attachmentIds", "unsubscribe drafts cannot contain attachments")
		}
		if in.SignatureAuto {
			fe.add("signatureAuto", "unsubscribe drafts are never signed")
		}
	} else if mode == ModePlain {
		if in.BodyHTML != "" {
			fe.add("bodyHtml", "plain text drafts cannot contain HTML")
			invalidHTML = true
		}
		if in.QuoteHTML != "" {
			fe.add("quoteHtml", "plain text drafts cannot contain HTML")
		}
		if len(in.InlineUploadIDs) > 0 {
			fe.add("inlineUploadIds", "plain text drafts cannot contain inline images")
		}
	}

	if fe.len() > 0 {
		return nil, fe.err()
	}

	var inlineIDs []string
	var attachmentIDs []string
	if mode == ModeRich && !invalidHTML {
		inlineIDs = append(inlineIDs, in.InlineUploadIDs...)
		inlineIDs = append(inlineIDs, htmlUploadIDs(in.BodyHTML)...)
		inlineIDs = dedupeStrings(inlineIDs)
		for _, uid := range inlineIDs {
			if _, err := s.resolveUpload(ctx, mailboxID, uid, true, "inlineUploadIds"); err != nil {
				return nil, err
			}
		}
	}
	attachmentIDs = dedupeStrings(in.AttachmentIDs)
	for _, uid := range attachmentIDs {
		if _, err := s.resolveUpload(ctx, mailboxID, uid, false, "attachmentIds"); err != nil {
			return nil, err
		}
	}

	if created.IsZero() {
		created = now
	}
	d := &domain.Draft{
		ID:               id,
		MailboxID:        mailboxID,
		Version:          version,
		Mode:             mode,
		Subject:          in.Subject,
		To:               to,
		Cc:               cc,
		Bcc:              bcc,
		ReplyTo:          replyTo,
		InReplyTo:        inReplyTo,
		References:       references,
		BodyHTML:         in.BodyHTML,
		BodyText:         in.BodyText,
		QuoteHTML:        in.QuoteHTML,
		QuoteText:        in.QuoteText,
		InlineUploadIDs:  inlineIDs,
		AttachmentIDs:    attachmentIDs,
		Status:           status,
		SignatureAuto:    in.SignatureAuto,
		UnsubscribeDraft: unsub,
		CreatedAt:        created,
		UpdatedAt:        now,
	}
	return d, nil
}

// parseAddressListField validates and normalizes one address list, reporting
// per-index field errors and rejecting header control characters.
func parseAddressListField(fe *fieldErrors, field string, in []domain.Address) []domain.Address {
	if len(in) == 0 {
		return nil
	}
	out := make([]domain.Address, 0, len(in))
	for i, a := range in {
		name := strings.TrimSpace(a.Name)
		email := strings.TrimSpace(a.Email)
		idx := fmt.Sprintf("%s[%d]", field, i)
		if hasHeaderControl(a.Name) || hasHeaderControl(a.Email) {
			fe.add(idx, "must not contain control characters or line breaks")
			continue
		}
		if email == "" {
			fe.add(idx, "email address is required")
			continue
		}
		formatted := (&mail.Address{Name: name, Address: email}).String()
		parsed, err := domain.ParseAddress(formatted)
		if err != nil {
			fe.add(idx, "invalid address")
			continue
		}
		out = append(out, domain.Address{Name: parsed.Name, Email: parsed.Email})
	}
	return out
}

// UpdateDraft applies a full editable revision when expectedVersion matches.
// On mismatch (or a non-draft status) it returns *DraftConflictError carrying
// the stored draft.
func (s *Service) UpdateDraft(ctx context.Context, id string, expectedVersion int64, in DraftInput) (*domain.Draft, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	draftID := strings.TrimSpace(id)
	cur, err := s.store.Drafts().GetDraft(ctx, draftID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("draft: %w", domain.ErrNotFound)
		}
		return nil, err
	}
	if cur.Status != StatusDraft {
		return nil, &DraftConflictError{Current: cur, Reason: "draft is not editable"}
	}
	if expectedVersion <= 0 {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "expectedVersion", Message: "must be a positive version"}}}
	}
	if in.MailboxID != "" && strings.TrimSpace(in.MailboxID) != cur.MailboxID {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "draft belongs to another mailbox"}}}
	}
	if cur.Version != expectedVersion {
		return nil, &DraftConflictError{Current: cur, Reason: "version_mismatch"}
	}
	now := s.currentTime()
	updated, err := s.buildDraft(ctx, cur.MailboxID, cur.ID, cur.Version+1, StatusDraft, cur.CreatedAt, now, cur, in, false)
	if err != nil {
		return nil, err
	}
	if err := s.store.Drafts().UpdateDraft(ctx, updated, expectedVersion); err != nil {
		if errors.Is(err, domain.ErrConflict) {
			latest, gerr := s.store.Drafts().GetDraft(ctx, draftID)
			if gerr != nil {
				latest = cur
			}
			return nil, &DraftConflictError{Current: latest, Reason: "version_mismatch"}
		}
		return nil, err
	}
	return updated, nil
}

// GetDraft returns the stored draft together with metadata for every upload it
// references (inline first, then attachments).
func (s *Service) GetDraft(ctx context.Context, id string) (*domain.Draft, []domain.Upload, error) {
	if err := s.requireStore(); err != nil {
		return nil, nil, err
	}
	d, err := s.store.Drafts().GetDraft(ctx, strings.TrimSpace(id))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil, fmt.Errorf("draft: %w", domain.ErrNotFound)
		}
		return nil, nil, err
	}
	ids := dedupeStrings(append(append([]string{}, d.InlineUploadIDs...), d.AttachmentIDs...))
	uploads := make([]domain.Upload, 0, len(ids))
	for _, uid := range ids {
		u, err := s.store.Uploads().GetUpload(ctx, uid)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				continue
			}
			return nil, nil, err
		}
		uploads = append(uploads, *u)
	}
	return d, uploads, nil
}

// ListDrafts lists editable drafts (status "draft"), newest updated first.
// mailboxID "" aggregates across every mailbox.
func (s *Service) ListDrafts(ctx context.Context, mailboxID string) ([]domain.Draft, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	mailboxID = strings.TrimSpace(mailboxID)
	var all []domain.Draft
	if mailboxID != "" {
		if _, err := s.lookupMailbox(ctx, mailboxID); err != nil {
			return nil, err
		}
		ds, err := s.allDraftsForMailbox(ctx, mailboxID)
		if err != nil {
			return nil, err
		}
		all = ds
	} else {
		mailboxes, err := s.store.Mailboxes().ListMailboxes(ctx)
		if err != nil {
			return nil, err
		}
		for _, mb := range mailboxes {
			ds, err := s.allDraftsForMailbox(ctx, mb.ID)
			if err != nil {
				return nil, err
			}
			all = append(all, ds...)
		}
	}
	out := make([]domain.Draft, 0, len(all))
	for _, d := range all {
		if d.Status == StatusDraft {
			out = append(out, d)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// allDraftsForMailbox pages through every stored draft for one mailbox,
// including sent and discarded rows.
func (s *Service) allDraftsForMailbox(ctx context.Context, mailboxID string) ([]domain.Draft, error) {
	const pageSize = 200
	var all []domain.Draft
	offset := 0
	for {
		page, err := s.store.Drafts().ListDrafts(ctx, mailboxID, pageSize, offset)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < pageSize {
			break
		}
		offset += len(page)
		if offset > 1_000_000 {
			break
		}
	}
	return all, nil
}

// DuplicateDraft saves a separate copy with a new ID at version 1. When
// expectedVersion > 0 the stored draft must still match it.
func (s *Service) DuplicateDraft(ctx context.Context, id string, expectedVersion int64) (*domain.Draft, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	cur, err := s.store.Drafts().GetDraft(ctx, strings.TrimSpace(id))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("draft: %w", domain.ErrNotFound)
		}
		return nil, err
	}
	if cur.Status != StatusDraft {
		return nil, &DraftConflictError{Current: cur, Reason: "draft is not editable"}
	}
	if expectedVersion > 0 && cur.Version != expectedVersion {
		return nil, &DraftConflictError{Current: cur, Reason: "version_mismatch"}
	}
	now := s.currentTime()
	cp := *cur
	cp.ID = domain.NewID("dr")
	cp.Version = 1
	cp.Status = StatusDraft
	cp.CreatedAt = now
	cp.UpdatedAt = now
	cp.InlineUploadIDs = append([]string(nil), cur.InlineUploadIDs...)
	cp.AttachmentIDs = append([]string(nil), cur.AttachmentIDs...)
	cp.To = append([]domain.Address(nil), cur.To...)
	cp.Cc = append([]domain.Address(nil), cur.Cc...)
	cp.Bcc = append([]domain.Address(nil), cur.Bcc...)
	if err := s.store.Drafts().CreateDraft(ctx, &cp); err != nil {
		return nil, err
	}
	return &cp, nil
}

// DeleteDraft removes a draft. A pending send attempt referencing the draft
// blocks deletion with *SendConflictError (code send_in_progress). Uploads are
// not deleted here; CleanupOrphans reclaims them once unreferenced.
func (s *Service) DeleteDraft(ctx context.Context, id string) error {
	if err := s.requireStore(); err != nil {
		return err
	}
	draftID := strings.TrimSpace(id)
	if _, err := s.store.Drafts().GetDraft(ctx, draftID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("draft: %w", domain.ErrNotFound)
		}
		return err
	}
	pending, err := s.store.Attempts().ListAttempts(ctx, domain.AttemptQuery{
		DraftID:  draftID,
		Statuses: []string{AttemptPending},
		Limit:    1,
	})
	if err != nil {
		return err
	}
	if len(pending) > 0 {
		a := pending[0]
		return &SendConflictError{Code: SendConflictInProgress, Attempt: &a, Detail: "draft has a pending send attempt"}
	}
	if err := s.store.Drafts().DeleteDraft(ctx, draftID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("draft: %w", domain.ErrNotFound)
		}
		return err
	}
	return nil
}

// validateDraftForSend re-validates a stored revision as a unit before MIME
// construction. It enforces at least one recipient and verifies every upload
// reference against current storage and ownership.
func (s *Service) validateDraftForSend(ctx context.Context, d *domain.Draft) error {
	if err := s.requireStore(); err != nil {
		return err
	}
	fe := &fieldErrors{}
	if d.Mode != ModeRich && d.Mode != ModePlain {
		fe.add("mode", `must be "rich" or "plain"`)
	}
	validateHeaderValue(fe, "subject", d.Subject)
	if hasHeaderControl(d.ReplyTo) || hasHeaderControl(d.InReplyTo) || hasHeaderControl(d.References) {
		fe.add("headers", "must not contain control characters or line breaks")
	}
	if d.ReplyTo != "" {
		if _, err := domain.ParseAddress(d.ReplyTo); err != nil {
			fe.add("replyTo", "invalid address")
		}
	}
	if len(d.To)+len(d.Cc)+len(d.Bcc) == 0 {
		fe.add("to", "at least one recipient is required")
	}
	for _, list := range []struct {
		field string
		vals  []domain.Address
	}{{"to", d.To}, {"cc", d.Cc}, {"bcc", d.Bcc}} {
		for i, a := range list.vals {
			idx := fmt.Sprintf("%s[%d]", list.field, i)
			if hasHeaderControl(a.Name) || hasHeaderControl(a.Email) || a.Email == "" {
				fe.add(idx, "invalid address")
				continue
			}
			formatted := (&mail.Address{Name: a.Name, Address: a.Email}).String()
			if _, err := domain.ParseAddress(formatted); err != nil {
				fe.add(idx, "invalid address")
			}
		}
	}
	if d.UnsubscribeDraft {
		if d.Mode != ModePlain {
			fe.add("mode", "unsubscribe drafts must be plain text")
		}
		if len(d.To) != 1 || len(d.Cc) != 0 || len(d.Bcc) != 0 {
			fe.add("to", "unsubscribe drafts require exactly one recipient")
		}
		if d.BodyHTML != "" || d.QuoteHTML != "" || d.QuoteText != "" || len(d.InlineUploadIDs) > 0 || len(d.AttachmentIDs) > 0 || d.SignatureAuto {
			fe.add("body", "unsubscribe drafts must not carry HTML, quotes, uploads or signatures")
		}
	}
	if d.Mode == ModePlain {
		if d.BodyHTML != "" {
			fe.add("bodyHtml", "plain text drafts cannot contain HTML")
		}
		if d.QuoteHTML != "" {
			fe.add("quoteHtml", "plain text drafts cannot contain HTML")
		}
		if len(d.InlineUploadIDs) > 0 {
			fe.add("inlineUploadIds", "plain text drafts cannot contain inline images")
		}
	}
	if fe.len() > 0 {
		return fe.err()
	}
	if d.Mode == ModeRich {
		inlineIDs := dedupeStrings(append(append([]string{}, d.InlineUploadIDs...), htmlUploadIDs(d.BodyHTML)...))
		for _, uid := range inlineIDs {
			if _, err := s.resolveUpload(ctx, d.MailboxID, uid, true, "inlineUploadIds"); err != nil {
				return err
			}
		}
	}
	for _, uid := range dedupeStrings(d.AttachmentIDs) {
		if _, err := s.resolveUpload(ctx, d.MailboxID, uid, false, "attachmentIds"); err != nil {
			return err
		}
	}
	return nil
}
