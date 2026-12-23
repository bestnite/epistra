package compose

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"sort"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"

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
	FromName         string
	FromEmail        string
	ReplyTo          string
	Priority         string
	RequestReceipt   bool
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
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode == "" && !in.UnsubscribeDraft {
		resolved, dere := s.defaultMode(ctx, mailboxID)
		if dere != nil {
			return nil, dere
		}
		mode = resolved
	}
	var created []*domain.Upload
	cleanup := func() {
		s.cleanupUploads(context.WithoutCancel(ctx), created)
	}
	if !in.UnsubscribeDraft && (mode == ModeRich || mode == ModePlain) {
		budgetBytes, _, berr := s.uploadBudgetBytes(ctx, mailboxID)
		if berr != nil {
			return nil, berr
		}
		sigContent, sigInlines, sigUploads, auto, serr := s.signatureForInsertion(ctx, mailboxID, id, mode, budgetBytes, now)
		created = append(created, sigUploads...)
		if serr != nil {
			cleanup()
			return nil, serr
		}
		in.BodyHTML, in.BodyText = composeBodyWithSignature(mode, in.BodyHTML, in.BodyText, sigContent, "", "")
		in.InlineUploadIDs = dedupeStrings(append(append([]string{}, sigInlines...), in.InlineUploadIDs...))
		in.SignatureAuto = auto
		in.Mode = mode
	}
	d, err := s.buildDraft(ctx, mailboxID, id, 1, StatusDraft, now, now, nil, in, false)
	if err != nil {
		cleanup()
		return nil, err
	}
	if err := s.store.Drafts().CreateDraft(ctx, d); err != nil {
		cleanup()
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
	fromName := validateDraftFromName(fe, in.FromName)
	fromEmail := validateDraftFromEmail(fe, in.FromEmail)
	priority, priorityOK := normalizePriority(in.Priority)
	if !priorityOK {
		fe.add("priority", `must be "normal", "high" or "low"`)
	}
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
		FromName:         fromName,
		FromEmail:        fromEmail,
		ReplyTo:          replyTo,
		Priority:         priority,
		RequestReceipt:   in.RequestReceipt,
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

// DraftPatch describes a partial draft update. Nil fields keep the stored
// value; a pointer to an empty string, empty slice or false clears or flips
// that field explicitly. Mailbox changes go through MoveDraft.
type DraftPatch struct {
	Mode             *string           `json:"mode,omitempty"`
	Subject          *string           `json:"subject,omitempty"`
	To               *[]domain.Address `json:"to,omitempty"`
	Cc               *[]domain.Address `json:"cc,omitempty"`
	Bcc              *[]domain.Address `json:"bcc,omitempty"`
	FromName         *string           `json:"fromName,omitempty"`
	FromEmail        *string           `json:"fromEmail,omitempty"`
	ReplyTo          *string           `json:"replyTo,omitempty"`
	Priority         *string           `json:"priority,omitempty"`
	RequestReceipt   *bool             `json:"requestReceipt,omitempty"`
	InReplyTo        *string           `json:"inReplyTo,omitempty"`
	References       *string           `json:"references,omitempty"`
	BodyHTML         *string           `json:"bodyHtml,omitempty"`
	BodyText         *string           `json:"bodyText,omitempty"`
	QuoteHTML        *string           `json:"quoteHtml,omitempty"`
	QuoteText        *string           `json:"quoteText,omitempty"`
	InlineUploadIDs  *[]string         `json:"inlineUploadIds,omitempty"`
	AttachmentIDs    *[]string         `json:"attachmentIds,omitempty"`
	SignatureAuto    *bool             `json:"signatureAuto,omitempty"`
	UnsubscribeDraft *bool             `json:"unsubscribeDraft,omitempty"`
}

func (p DraftPatch) apply(cur *domain.Draft) DraftInput {
	in := DraftInput{
		MailboxID:        cur.MailboxID,
		Mode:             cur.Mode,
		Subject:          cur.Subject,
		To:               append([]domain.Address(nil), cur.To...),
		Cc:               append([]domain.Address(nil), cur.Cc...),
		Bcc:              append([]domain.Address(nil), cur.Bcc...),
		FromName:         cur.FromName,
		FromEmail:        cur.FromEmail,
		ReplyTo:          cur.ReplyTo,
		Priority:         cur.Priority,
		RequestReceipt:   cur.RequestReceipt,
		InReplyTo:        cur.InReplyTo,
		References:       cur.References,
		BodyHTML:         cur.BodyHTML,
		BodyText:         cur.BodyText,
		QuoteHTML:        cur.QuoteHTML,
		QuoteText:        cur.QuoteText,
		InlineUploadIDs:  append([]string(nil), cur.InlineUploadIDs...),
		AttachmentIDs:    append([]string(nil), cur.AttachmentIDs...),
		SignatureAuto:    cur.SignatureAuto,
		UnsubscribeDraft: cur.UnsubscribeDraft,
	}
	if p.Mode != nil {
		in.Mode = *p.Mode
	}
	if p.Subject != nil {
		in.Subject = *p.Subject
	}
	if p.To != nil {
		in.To = append([]domain.Address(nil), (*p.To)...)
	}
	if p.Cc != nil {
		in.Cc = append([]domain.Address(nil), (*p.Cc)...)
	}
	if p.Bcc != nil {
		in.Bcc = append([]domain.Address(nil), (*p.Bcc)...)
	}
	if p.FromName != nil {
		in.FromName = *p.FromName
	}
	if p.FromEmail != nil {
		in.FromEmail = *p.FromEmail
	}
	if p.ReplyTo != nil {
		in.ReplyTo = *p.ReplyTo
	}
	if p.Priority != nil {
		in.Priority = *p.Priority
	}
	if p.RequestReceipt != nil {
		in.RequestReceipt = *p.RequestReceipt
	}
	if p.InReplyTo != nil {
		in.InReplyTo = *p.InReplyTo
	}
	if p.References != nil {
		in.References = *p.References
	}
	if p.BodyHTML != nil {
		in.BodyHTML = *p.BodyHTML
	}
	if p.BodyText != nil {
		in.BodyText = *p.BodyText
	}
	if p.QuoteHTML != nil {
		in.QuoteHTML = *p.QuoteHTML
	}
	if p.QuoteText != nil {
		in.QuoteText = *p.QuoteText
	}
	if p.InlineUploadIDs != nil {
		in.InlineUploadIDs = append([]string(nil), (*p.InlineUploadIDs)...)
	}
	if p.AttachmentIDs != nil {
		in.AttachmentIDs = append([]string(nil), (*p.AttachmentIDs)...)
	}
	if p.SignatureAuto != nil {
		in.SignatureAuto = *p.SignatureAuto
	}
	if p.UnsubscribeDraft != nil {
		in.UnsubscribeDraft = *p.UnsubscribeDraft
	}
	return in
}

// PatchDraft merges a partial update onto the stored draft and saves it
// through UpdateDraft, preserving optimistic concurrency and the single
// validation path. Omitted fields keep their stored values.
func (s *Service) PatchDraft(ctx context.Context, id string, expectedVersion int64, patch DraftPatch) (*domain.Draft, error) {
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
	if cur.Version != expectedVersion {
		return nil, &DraftConflictError{Current: cur, Reason: "version_mismatch"}
	}
	return s.UpdateDraft(ctx, draftID, expectedVersion, patch.apply(cur))
}

// MoveDraft transfers a stored draft to another sending mailbox. Mailbox
// ownership of existing uploads is never rewritten in place: every referenced
// upload owned by the current mailbox is copied into the target mailbox within
// its upload budget, and the draft's references are changed to the new upload
// IDs. Uploads owned by a third mailbox are rejected, global inline assets stay
// shared, and the original uploads remain available to other drafts and are
// reclaimed later as orphans. The returned map contains old -> new upload IDs
// for references that were copied.
func (s *Service) MoveDraft(ctx context.Context, id string, expectedVersion int64, mailboxID string) (*domain.Draft, []domain.Upload, map[string]string, error) {
	if err := s.requireStore(); err != nil {
		return nil, nil, nil, err
	}
	if err := s.requireFiles(); err != nil {
		return nil, nil, nil, err
	}
	draftID := strings.TrimSpace(id)
	targetID := strings.TrimSpace(mailboxID)
	if expectedVersion <= 0 {
		return nil, nil, nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "expectedVersion", Message: "must be a positive version"}}}
	}
	if targetID == "" {
		return nil, nil, nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailboxId is required"}}}
	}
	if _, err := s.lookupMailbox(ctx, targetID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil, nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailbox does not exist"}}}
		}
		return nil, nil, nil, err
	}

	// SendDraft and RetryAttempt hold the same per-revision lock through
	// dispatch. Wait for any in-flight send, then re-read the draft so an
	// accepted attempt cannot be followed by a cross-mailbox move.
	unlock := lockDraftRevision(s, draftID, expectedVersion)
	defer unlock()
	cur, err := s.store.Drafts().GetDraft(ctx, draftID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil, nil, fmt.Errorf("draft: %w", domain.ErrNotFound)
		}
		return nil, nil, nil, err
	}
	if cur.Status != StatusDraft {
		return nil, nil, nil, &DraftConflictError{Current: cur, Reason: "draft is not editable"}
	}
	if cur.Version != expectedVersion {
		return nil, nil, nil, &DraftConflictError{Current: cur, Reason: "version_mismatch"}
	}
	if targetID == cur.MailboxID {
		d, uploads, err := s.GetDraft(ctx, draftID)
		return d, uploads, map[string]string{}, err
	}
	pending, err := s.store.Attempts().ListAttempts(ctx, domain.AttemptQuery{
		DraftID:  draftID,
		Statuses: []string{AttemptPending},
		Limit:    1,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	if len(pending) > 0 {
		a := pending[0]
		return nil, nil, nil, &SendConflictError{Code: SendConflictInProgress, Attempt: &a, Detail: "draft has a pending send attempt"}
	}

	budgetBytes, budgetMB, err := s.uploadBudgetBytes(ctx, targetID)
	if err != nil {
		return nil, nil, nil, err
	}
	inlineIDs := append([]string{}, cur.InlineUploadIDs...)
	inlineIDs = append(inlineIDs, htmlUploadIDs(cur.BodyHTML)...)
	inlineIDs = dedupeStrings(append(inlineIDs, htmlUploadIDs(cur.QuoteHTML)...))
	attachmentIDs := dedupeStrings(cur.AttachmentIDs)
	allIDs := dedupeStrings(append(append([]string{}, inlineIDs...), attachmentIDs...))
	inlineSet := make(map[string]bool, len(inlineIDs))
	for _, uid := range inlineIDs {
		inlineSet[uid] = true
	}
	fieldFor := func(uid string) string {
		if inlineSet[uid] {
			return "inlineUploadIds"
		}
		return "attachmentIds"
	}

	sources := make(map[string]*domain.Upload, len(allIDs))
	for _, uid := range allIDs {
		u, uerr := s.store.Uploads().GetUpload(ctx, uid)
		if uerr != nil {
			if errors.Is(uerr, domain.ErrNotFound) {
				return nil, nil, nil, &UploadRefError{Reason: ErrUploadPending, UploadIDs: []string{uid}, Field: fieldFor(uid), Detail: "upload has not been stored"}
			}
			return nil, nil, nil, uerr
		}
		switch {
		case u.MailboxID == targetID:
		case u.MailboxID == GlobalMailbox && u.Inline:
		case u.MailboxID == cur.MailboxID:
			if u.Size > budgetBytes {
				return nil, nil, nil, &TooLargeError{LimitBytes: budgetBytes, LimitMB: budgetMB, Detail: "upload exceeds upload budget"}
			}
		default:
			return nil, nil, nil, &UploadRefError{Reason: ErrUploadNotOwned, UploadIDs: []string{uid}, Field: fieldFor(uid), Detail: "upload belongs to another mailbox"}
		}
		sources[uid] = u
	}

	mapping := make(map[string]string)
	var created []*domain.Upload
	cleanup := func() {
		s.cleanupUploads(context.WithoutCancel(ctx), created)
	}
	now := s.currentTime()
	for _, uid := range allIDs {
		u := sources[uid]
		if u.MailboxID != cur.MailboxID {
			continue
		}
		data, rerr := s.readUploadBytes(u)
		if rerr != nil {
			cleanup()
			return nil, nil, nil, rerr
		}
		clone, serr := s.storeUploadBytes(ctx, targetID, cur.ID, u.Filename, u.ContentType, data, u.Inline, now)
		if serr != nil {
			cleanup()
			return nil, nil, nil, serr
		}
		created = append(created, clone)
		sources[clone.ID] = clone
		mapping[uid] = clone.ID
	}

	updated := *cur
	updated.MailboxID = targetID
	updated.Version = cur.Version + 1
	updated.UpdatedAt = now
	updated.InlineUploadIDs = remapUploadIDs(cur.InlineUploadIDs, mapping)
	updated.AttachmentIDs = remapUploadIDs(cur.AttachmentIDs, mapping)
	updated.BodyHTML, err = remapUploadIDsInHTML(cur.BodyHTML, mapping)
	if err != nil {
		cleanup()
		return nil, nil, nil, xerr("rewrite draft html", err)
	}
	updated.QuoteHTML, err = remapUploadIDsInHTML(cur.QuoteHTML, mapping)
	if err != nil {
		cleanup()
		return nil, nil, nil, xerr("rewrite draft quote html", err)
	}

	if updated.Mode == ModeRich {
		inlineRefs := dedupeStrings(append(append([]string{}, updated.InlineUploadIDs...), htmlUploadIDs(updated.BodyHTML)...))
		for _, uid := range inlineRefs {
			if _, rerr := s.resolveUpload(ctx, targetID, uid, true, "inlineUploadIds"); rerr != nil {
				cleanup()
				return nil, nil, nil, rerr
			}
		}
	}
	for _, uid := range dedupeStrings(updated.AttachmentIDs) {
		if _, rerr := s.resolveUpload(ctx, targetID, uid, false, "attachmentIds"); rerr != nil {
			cleanup()
			return nil, nil, nil, rerr
		}
	}

	refIDs := append([]string{}, updated.InlineUploadIDs...)
	if updated.Mode == ModeRich {
		refIDs = append(refIDs, htmlUploadIDs(updated.BodyHTML)...)
	}
	refIDs = dedupeStrings(append(refIDs, updated.AttachmentIDs...))
	uploads := make([]domain.Upload, 0, len(refIDs))
	for _, uid := range refIDs {
		if u := sources[uid]; u != nil {
			uploads = append(uploads, *u)
		}
	}

	if err := s.store.Drafts().UpdateDraft(ctx, &updated, expectedVersion); err != nil {
		cleanup()
		if errors.Is(err, domain.ErrConflict) {
			latest, gerr := s.store.Drafts().GetDraft(ctx, draftID)
			if gerr != nil {
				latest = cur
			}
			return nil, nil, nil, &DraftConflictError{Current: latest, Reason: "version_mismatch"}
		}
		return nil, nil, nil, err
	}
	return &updated, uploads, mapping, nil
}

func remapUploadIDs(ids []string, mapping map[string]string) []string {
	if len(ids) == 0 {
		return nil
	}
	out := append([]string(nil), ids...)
	if len(mapping) == 0 {
		return out
	}
	for i, uid := range out {
		if next := mapping[uid]; next != "" {
			out[i] = next
		}
	}
	return out
}

var (
	htmlImgTagRe       = regexp.MustCompile(`(?is)<img\b[^>]*>`)
	htmlUploadIDAttrRe = regexp.MustCompile(`(?is)(\sdata-upload-id\s*=\s*)("[^"]*"|'[^']*'|[^\s"'=<>` + "`" + `]+)`)
)

func remapUploadIDsInHTML(raw string, mapping map[string]string) (string, error) {
	if raw == "" || len(mapping) == 0 {
		return raw, nil
	}
	if isFullHTMLDocument(raw) {
		return remapUploadIDsInFullDocument(raw, mapping), nil
	}
	root, err := parseHTMLFragment(raw)
	if err != nil {
		return "", err
	}
	changed := false
	walkHTML(root, func(n *xhtml.Node) {
		if n.Type != xhtml.ElementNode || n.Data != "img" {
			return
		}
		uid := strings.TrimSpace(getAttr(n, "data-upload-id"))
		if next := mapping[uid]; next != "" {
			setAttr(n, "data-upload-id", next)
			changed = true
		}
	})
	if !changed {
		return raw, nil
	}
	return renderNodeChildren(root)
}

// remapUploadIDsInFullDocument rewrites data-upload-id values on img tags with
// targeted text replacement so the doctype, <html> attributes and <head> /
// <style> blocks of a complete document are preserved byte-for-byte.
func remapUploadIDsInFullDocument(raw string, mapping map[string]string) string {
	changed := false
	out := htmlImgTagRe.ReplaceAllStringFunc(raw, func(tag string) string {
		return htmlUploadIDAttrRe.ReplaceAllStringFunc(tag, func(attr string) string {
			m := htmlUploadIDAttrRe.FindStringSubmatch(attr)
			if len(m) != 3 {
				return attr
			}
			prefix, token := m[1], m[2]
			var quote, val string
			switch token[0] {
			case '"', '\'':
				quote = token[:1]
				val = token[1 : len(token)-1]
			default:
				val = token
			}
			next := mapping[strings.TrimSpace(val)]
			if next == "" {
				return attr
			}
			changed = true
			if quote == "" {
				return prefix + next
			}
			return prefix + quote + next + quote
		})
	})
	if !changed {
		return raw
	}
	return out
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
	validateDraftFromName(fe, d.FromName)
	validateDraftFromEmail(fe, d.FromEmail)
	if _, ok := normalizePriority(d.Priority); !ok {
		fe.add("priority", `must be "normal", "high" or "low"`)
	}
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

// normalizePriority validates and normalizes a compose priority option. The
// empty value behaves like "normal".
func normalizePriority(raw string) (string, bool) {
	p := strings.ToLower(strings.TrimSpace(raw))
	switch p {
	case "", "normal", "high", "low":
		return p, true
	}
	return "", false
}

func validateDraftFromName(fe *fieldErrors, raw string) string {
	if hasHeaderControl(raw) {
		fe.add("fromName", "must not contain control characters or line breaks")
		return ""
	}
	return strings.TrimSpace(raw)
}

func validateDraftFromEmail(fe *fieldErrors, raw string) string {
	if hasHeaderControl(raw) {
		fe.add("fromEmail", "must not contain control characters or line breaks")
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := domain.ParseAddress(trimmed)
	if err != nil || parsed.Name != "" || strings.ContainsAny(trimmed, "<>") {
		fe.add("fromEmail", "invalid address")
		return ""
	}
	return parsed.Email
}

// applyDraftFrom applies draft-level sender overrides onto the mailbox default
// address. Empty overrides inherit the mailbox identity.
func applyDraftFrom(from domain.Address, draft *domain.Draft) (domain.Address, error) {
	if draft == nil {
		return from, nil
	}
	fe := &fieldErrors{}
	name := validateDraftFromName(fe, draft.FromName)
	email := validateDraftFromEmail(fe, draft.FromEmail)
	if fe.len() > 0 {
		return domain.Address{}, fe.err()
	}
	if name != "" {
		from.Name = name
	}
	if email != "" {
		from.Email = email
	}
	return from, nil
}
