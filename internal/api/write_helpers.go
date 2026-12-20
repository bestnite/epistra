package api

import (
	"errors"
	"net/http"
	"strings"

	"mail/internal/app"
	"mail/internal/compose"
	"mail/internal/domain"
)

// wrDraftBody is the full editable draft state accepted by POST /api/drafts.
// JSON names follow the web client and ARCHITECTURE §6.4.
type wrDraftBody struct {
	MailboxID        string           `json:"mailboxId,omitempty"`
	Mode             string           `json:"mode,omitempty"`
	Subject          string           `json:"subject,omitempty"`
	To               []domain.Address `json:"to,omitempty"`
	Cc               []domain.Address `json:"cc,omitempty"`
	Bcc              []domain.Address `json:"bcc,omitempty"`
	FromName         string           `json:"fromName,omitempty"`
	FromEmail        string           `json:"fromEmail,omitempty"`
	ReplyTo          string           `json:"replyTo,omitempty"`
	Priority         string           `json:"priority,omitempty"`
	RequestReceipt   bool             `json:"requestReceipt,omitempty"`
	InReplyTo        string           `json:"inReplyTo,omitempty"`
	References       string           `json:"references,omitempty"`
	BodyHTML         string           `json:"bodyHtml,omitempty"`
	BodyText         string           `json:"bodyText,omitempty"`
	QuoteHTML        string           `json:"quoteHtml,omitempty"`
	QuoteText        string           `json:"quoteText,omitempty"`
	InlineUploadIDs  []string         `json:"inlineUploadIds,omitempty"`
	AttachmentIDs    []string         `json:"attachmentIds,omitempty"`
	SignatureAuto    bool             `json:"signatureAuto,omitempty"`
	UnsubscribeDraft bool             `json:"unsubscribeDraft,omitempty"`
}

func (b wrDraftBody) toInput() compose.DraftInput {
	return compose.DraftInput{
		MailboxID:        b.MailboxID,
		Mode:             b.Mode,
		Subject:          b.Subject,
		To:               b.To,
		Cc:               b.Cc,
		Bcc:              b.Bcc,
		FromName:         b.FromName,
		FromEmail:        b.FromEmail,
		ReplyTo:          b.ReplyTo,
		Priority:         b.Priority,
		RequestReceipt:   b.RequestReceipt,
		InReplyTo:        b.InReplyTo,
		References:       b.References,
		BodyHTML:         b.BodyHTML,
		BodyText:         b.BodyText,
		QuoteHTML:        b.QuoteHTML,
		QuoteText:        b.QuoteText,
		InlineUploadIDs:  b.InlineUploadIDs,
		AttachmentIDs:    b.AttachmentIDs,
		SignatureAuto:    b.SignatureAuto,
		UnsubscribeDraft: b.UnsubscribeDraft,
	}
}

// wrDraftUpdateBody is the full editable revision plus the optimistic version
// check accepted by PUT /api/drafts/{id}.
type wrDraftUpdateBody struct {
	ExpectedVersion  int64            `json:"expectedVersion,omitempty"`
	MailboxID        string           `json:"mailboxId,omitempty"`
	Mode             string           `json:"mode,omitempty"`
	Subject          string           `json:"subject,omitempty"`
	To               []domain.Address `json:"to,omitempty"`
	Cc               []domain.Address `json:"cc,omitempty"`
	Bcc              []domain.Address `json:"bcc,omitempty"`
	FromName         string           `json:"fromName,omitempty"`
	FromEmail        string           `json:"fromEmail,omitempty"`
	ReplyTo          string           `json:"replyTo,omitempty"`
	Priority         string           `json:"priority,omitempty"`
	RequestReceipt   bool             `json:"requestReceipt,omitempty"`
	InReplyTo        string           `json:"inReplyTo,omitempty"`
	References       string           `json:"references,omitempty"`
	BodyHTML         string           `json:"bodyHtml,omitempty"`
	BodyText         string           `json:"bodyText,omitempty"`
	QuoteHTML        string           `json:"quoteHtml,omitempty"`
	QuoteText        string           `json:"quoteText,omitempty"`
	InlineUploadIDs  []string         `json:"inlineUploadIds,omitempty"`
	AttachmentIDs    []string         `json:"attachmentIds,omitempty"`
	SignatureAuto    bool             `json:"signatureAuto,omitempty"`
	UnsubscribeDraft bool             `json:"unsubscribeDraft,omitempty"`
}

func (b wrDraftUpdateBody) toInput() compose.DraftInput {
	return compose.DraftInput{
		MailboxID:        b.MailboxID,
		Mode:             b.Mode,
		Subject:          b.Subject,
		To:               b.To,
		Cc:               b.Cc,
		Bcc:              b.Bcc,
		FromName:         b.FromName,
		FromEmail:        b.FromEmail,
		ReplyTo:          b.ReplyTo,
		Priority:         b.Priority,
		RequestReceipt:   b.RequestReceipt,
		InReplyTo:        b.InReplyTo,
		References:       b.References,
		BodyHTML:         b.BodyHTML,
		BodyText:         b.BodyText,
		QuoteHTML:        b.QuoteHTML,
		QuoteText:        b.QuoteText,
		InlineUploadIDs:  b.InlineUploadIDs,
		AttachmentIDs:    b.AttachmentIDs,
		SignatureAuto:    b.SignatureAuto,
		UnsubscribeDraft: b.UnsubscribeDraft,
	}
}

// wrNormalizeDraft returns a copy with the address lists always rendered as
// JSON arrays instead of null. No stored state is modified.
func wrNormalizeDraft(d *domain.Draft) *domain.Draft {
	if d == nil {
		return nil
	}
	cp := *d
	cp.To = wrNonNilAddresses(d.To)
	cp.Cc = wrNonNilAddresses(d.Cc)
	cp.Bcc = wrNonNilAddresses(d.Bcc)
	return &cp
}

func wrNonNilAddresses(in []domain.Address) []domain.Address {
	if len(in) == 0 {
		return []domain.Address{}
	}
	out := make([]domain.Address, len(in))
	copy(out, in)
	return out
}

func wrNormalizeConversionPreview(p *compose.ConversionPreview) *compose.ConversionPreview {
	if p == nil {
		return nil
	}
	cp := *p
	if cp.LostFormatting == nil {
		cp.LostFormatting = []compose.LostFormatting{}
	}
	if cp.InlineImages == nil {
		cp.InlineImages = []compose.InlineImagePreview{}
	}
	if cp.MovedAttachmentIDs == nil {
		cp.MovedAttachmentIDs = []string{}
	}
	return &cp
}

func wrRequireCompose(core *app.Core) error {
	if core == nil || core.Compose == nil {
		return APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	return nil
}

func wrRequireReader(core *app.Core) error {
	if core == nil || core.Reader == nil {
		return APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	return nil
}

// wrAttemptView is the public send-attempt shape. The frozen MIME snapshot is
// intentionally excluded: it carries the full raw body and is never needed by
// the client.
type wrAttemptView struct {
	ID                string                        `json:"id"`
	MailboxID         string                        `json:"mailboxId"`
	DraftID           string                        `json:"draftId"`
	DraftVersion      int64                         `json:"draftVersion"`
	IdempotencyKey    string                        `json:"idempotencyKey"`
	RetryOf           string                        `json:"retryOf,omitempty"`
	Status            string                        `json:"status"`
	Warning           string                        `json:"warning,omitempty"`
	Error             string                        `json:"error,omitempty"`
	FailedRecipients  map[string]string             `json:"failedRecipients,omitempty"`
	RecipientOutcomes []domain.SendRecipientOutcome `json:"recipientOutcomes,omitempty"`
	ProviderMessageID string                        `json:"providerMessageId,omitempty"`
	CreatedAt         string                        `json:"createdAt"`
	UpdatedAt         string                        `json:"updatedAt"`
}

func wrAttemptViewOf(a *domain.SendAttempt) wrAttemptView {
	if a == nil {
		return wrAttemptView{}
	}
	v := wrAttemptView{
		ID:                a.ID,
		MailboxID:         a.MailboxID,
		DraftID:           a.DraftID,
		DraftVersion:      a.DraftVersion,
		IdempotencyKey:    a.IdempotencyKey,
		RetryOf:           a.RetryOf,
		Status:            a.Status,
		Warning:           a.Warning,
		Error:             a.Error,
		ProviderMessageID: a.ProviderMessageID,
		CreatedAt:         a.CreatedAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"),
		UpdatedAt:         a.UpdatedAt.UTC().Format("2006-01-02T15:04:05.999999999Z07:00"),
	}
	if len(a.FailedRecipients) > 0 {
		v.FailedRecipients = make(map[string]string, len(a.FailedRecipients))
		for k, val := range a.FailedRecipients {
			v.FailedRecipients[k] = val
		}
	}
	if len(a.Recipients) > 0 {
		v.RecipientOutcomes = append([]domain.SendRecipientOutcome(nil), a.Recipients...)
	}
	return v
}

// wrMapSendError maps compose errors like MapError but substitutes the public
// attempt view for SendConflictError's extra attempt.
func wrMapSendError(err error) error {
	if err == nil {
		return nil
	}
	var sc *compose.SendConflictError
	if errors.As(err, &sc) {
		code := strings.TrimSpace(sc.Code)
		if code == "" {
			code = "conflict"
		}
		detail := sanitizeDetail(sc.Detail)
		if detail == "" {
			detail = "send conflict"
		}
		if sc.Attempt != nil {
			return APIErrorExtra(http.StatusConflict, code, detail, map[string]any{
				"attempt": wrAttemptViewOf(sc.Attempt),
			})
		}
		return APIError(http.StatusConflict, code, detail)
	}
	return MapError(err)
}

// wrOKOutput is the common {ok:true} response for delete/revoke operations.
type wrOKOutput struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

func wrNewOKOutput() *wrOKOutput {
	out := &wrOKOutput{}
	out.Body.OK = true
	return out
}
