package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mail/internal/compose"
	"mail/internal/domain"
)

func (s *Server) registerMCPComposeReadTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_draft",
		Description: "Read one draft with its current version, all editable fields, and metadata for its referenced uploads. Use the returned version as expectedVersion for updates and sending.",
		Annotations: mcpReadAnnotations("Get draft"),
	}, s.handleMCPGetDraft)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_drafts",
		Description: "List editable drafts, newest updated first, optionally scoped to one mailbox.",
		Annotations: mcpReadAnnotations("List drafts"),
	}, s.handleMCPListDrafts)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_send_attempt",
		Description: "Read a recorded send attempt's status, failed recipients, recipient outcomes, warning and provider message id. Read-only; it never retries.",
		Annotations: mcpReadAnnotations("Get send attempt"),
	}, s.handleMCPGetSendAttempt)
}

type mcpGetDraftInput struct {
	ID string `json:"id" jsonschema:"draft id"`
}

type mcpGetDraftOutput struct {
	Draft   domain.Draft    `json:"draft"`
	Uploads []domain.Upload `json:"uploads"`
}

func (s *Server) handleMCPGetDraft(ctx context.Context, _ *mcp.CallToolRequest, in mcpGetDraftInput) (*mcp.CallToolResult, mcpGetDraftOutput, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeRead)
	if err != nil {
		return nil, mcpGetDraftOutput{}, mcpToolError(err)
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, mcpGetDraftOutput{}, mcpToolError(err)
	}
	draft, uploads, err := core.Compose.GetDraft(ctx, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, mcpGetDraftOutput{}, mcpToolError(wrMapSendError(err))
	}
	normalized := wrNormalizeDraft(draft)
	if normalized == nil {
		return nil, mcpGetDraftOutput{}, mcpToolError(APIError(http.StatusNotFound, "not_found", "draft not found"))
	}
	if uploads == nil {
		uploads = []domain.Upload{}
	}
	return nil, mcpGetDraftOutput{Draft: *normalized, Uploads: uploads}, nil
}

type mcpListDraftsInput struct {
	MailboxID string `json:"mailboxId,omitempty" jsonschema:"optional mailbox id; omit to list drafts across all mailboxes"`
}

type mcpListDraftsOutput struct {
	Drafts []domain.Draft `json:"drafts"`
}

func (s *Server) handleMCPListDrafts(ctx context.Context, _ *mcp.CallToolRequest, in mcpListDraftsInput) (*mcp.CallToolResult, mcpListDraftsOutput, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeRead)
	if err != nil {
		return nil, mcpListDraftsOutput{}, mcpToolError(err)
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, mcpListDraftsOutput{}, mcpToolError(err)
	}
	drafts, err := core.Compose.ListDrafts(ctx, strings.TrimSpace(in.MailboxID))
	if err != nil {
		return nil, mcpListDraftsOutput{}, mcpToolError(wrMapSendError(err))
	}
	out := mcpListDraftsOutput{Drafts: make([]domain.Draft, 0, len(drafts))}
	for i := range drafts {
		if normalized := wrNormalizeDraft(&drafts[i]); normalized != nil {
			out.Drafts = append(out.Drafts, *normalized)
		}
	}
	return nil, out, nil
}

type mcpGetSendAttemptInput struct {
	ID string `json:"id" jsonschema:"send attempt id"`
}

func (s *Server) handleMCPGetSendAttempt(ctx context.Context, _ *mcp.CallToolRequest, in mcpGetSendAttemptInput) (*mcp.CallToolResult, wrAttemptView, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeRead)
	if err != nil {
		return nil, wrAttemptView{}, mcpToolError(err)
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, wrAttemptView{}, mcpToolError(err)
	}
	attempt, err := core.Compose.GetAttempt(ctx, strings.TrimSpace(in.ID))
	if err != nil {
		return nil, wrAttemptView{}, mcpToolError(wrMapSendError(err))
	}
	return nil, wrAttemptViewOf(attempt), nil
}

func (s *Server) registerMCPComposeTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "create_draft",
		Description: "Create an editable draft. action=new (default) uses the supplied compose fields; action=reply, reply_all or forward additionally requires the read scope, needs sourceMessageId and pre-fills the quote, recipients and server-side signature. Always returns the saved draft with its version.",
		Annotations: mcpWriteAnnotations("Create draft", false, false, false),
	}, s.handleMCPCreateDraft)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "update_draft",
		Description: "Apply a partial update to a draft using expectedVersion. Fields omitted from patch keep their stored values; an explicitly empty string, array or false clears or flips that field. A version conflict returns the current draft in the error payload.",
		Annotations: mcpWriteAnnotations("Update draft", false, false, false),
	}, s.handleMCPUpdateDraft)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "delete_draft",
		Description: "Discard an editable draft. Refuses when the draft has a pending send attempt.",
		Annotations: mcpWriteAnnotations("Delete draft", true, true, false),
	}, s.handleMCPDeleteDraft)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "request_upload_url",
		Description: "Reserve a one-shot upload URL for an attachment or inline image bound to a mailbox and editable draft. Returns uploadId, an absolute URL, method PUT, expiresAt and maxBytes. Upload raw bytes with `curl -T ./file \"$URL\"` (or another PUT client) before expiry; the response contains the stored upload metadata and the final upload id matches uploadId. Then reference uploadId in update_draft attachmentIds or inlineUploadIds. URLs are single-use and never accept cookies or CSRF tokens.",
		Annotations: mcpWriteAnnotations("Request upload URL", false, false, false),
	}, s.handleMCPRequestUploadURL)
}

type mcpCreateDraftInput struct {
	Action           string           `json:"action,omitempty" jsonschema:"new (default), reply, reply_all or forward"`
	SourceMessageID  string           `json:"sourceMessageId,omitempty" jsonschema:"cached message id to quote; required for reply, reply_all and forward"`
	MailboxID        string           `json:"mailboxId,omitempty" jsonschema:"sending mailbox id; required for action=new unless a default mailbox is configured"`
	Mode             string           `json:"mode,omitempty" jsonschema:"rich or plain; defaults to the mailbox compose mode"`
	Subject          string           `json:"subject,omitempty" jsonschema:"subject header for action=new"`
	To               []domain.Address `json:"to,omitempty" jsonschema:"recipients for action=new"`
	Cc               []domain.Address `json:"cc,omitempty" jsonschema:"cc recipients for action=new"`
	Bcc              []domain.Address `json:"bcc,omitempty" jsonschema:"bcc recipients for action=new"`
	FromName         string           `json:"fromName,omitempty" jsonschema:"optional display name"`
	FromEmail        string           `json:"fromEmail,omitempty" jsonschema:"optional From address on a verified domain"`
	ReplyTo          string           `json:"replyTo,omitempty" jsonschema:"optional Reply-To address"`
	Priority         string           `json:"priority,omitempty" jsonschema:"normal, high or low"`
	RequestReceipt   bool             `json:"requestReceipt,omitempty" jsonschema:"request a read receipt"`
	InReplyTo        string           `json:"inReplyTo,omitempty" jsonschema:"RFC message id for threading"`
	References       string           `json:"references,omitempty" jsonschema:"RFC references header"`
	BodyHTML         string           `json:"bodyHtml,omitempty" jsonschema:"sanitized rich HTML body; the server inserts the signature and appends any quote"`
	BodyText         string           `json:"bodyText,omitempty" jsonschema:"plain-text body; the server inserts the signature and appends any quote"`
	QuoteHTML        string           `json:"quoteHtml,omitempty" jsonschema:"optional quoted HTML block"`
	QuoteText        string           `json:"quoteText,omitempty" jsonschema:"optional quoted plain-text block"`
	InlineUploadIDs  []string         `json:"inlineUploadIds,omitempty" jsonschema:"already uploaded inline image ids bound to the draft or global assets"`
	AttachmentIDs    []string         `json:"attachmentIds,omitempty" jsonschema:"already uploaded attachment ids bound to the draft"`
	SignatureAuto    bool             `json:"signatureAuto,omitempty" jsonschema:"whether the server inserted the automatic signature"`
	UnsubscribeDraft bool             `json:"unsubscribeDraft,omitempty" jsonschema:"true only for plain-text one-click unsubscribe drafts"`
}

func (in mcpCreateDraftInput) draftInput() compose.DraftInput {
	return compose.DraftInput{
		MailboxID:        in.MailboxID,
		Mode:             in.Mode,
		Subject:          in.Subject,
		To:               in.To,
		Cc:               in.Cc,
		Bcc:              in.Bcc,
		FromName:         in.FromName,
		FromEmail:        in.FromEmail,
		ReplyTo:          in.ReplyTo,
		Priority:         in.Priority,
		RequestReceipt:   in.RequestReceipt,
		InReplyTo:        in.InReplyTo,
		References:       in.References,
		BodyHTML:         in.BodyHTML,
		BodyText:         in.BodyText,
		QuoteHTML:        in.QuoteHTML,
		QuoteText:        in.QuoteText,
		InlineUploadIDs:  in.InlineUploadIDs,
		AttachmentIDs:    in.AttachmentIDs,
		SignatureAuto:    in.SignatureAuto,
		UnsubscribeDraft: in.UnsubscribeDraft,
	}
}

func (s *Server) handleMCPCreateDraft(ctx context.Context, _ *mcp.CallToolRequest, in mcpCreateDraftInput) (*mcp.CallToolResult, domain.Draft, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeCompose)
	if err != nil {
		return nil, domain.Draft{}, mcpToolError(err)
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, domain.Draft{}, mcpToolError(err)
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action == "" {
		action = compose.ActionNew
	}
	var draft *domain.Draft
	switch action {
	case compose.ActionNew:
		if strings.TrimSpace(in.SourceMessageID) != "" {
			return nil, domain.Draft{}, mcpToolError(FieldError("sourceMessageId", "sourceMessageId is only valid for reply, reply_all or forward"))
		}
		draft, err = core.Compose.CreateDraft(ctx, in.draftInput())
	case compose.ActionReply, compose.ActionReplyAll, compose.ActionForward:
		if !mcpHasScope(ctx, mcpScopeRead) {
			return nil, domain.Draft{}, mcpToolError(APIError(http.StatusForbidden, "insufficient_scope", "reply, reply_all and forward require the read scope"))
		}
		sourceID := strings.TrimSpace(in.SourceMessageID)
		if sourceID == "" {
			return nil, domain.Draft{}, mcpToolError(FieldError("sourceMessageId", "sourceMessageId is required for this action"))
		}
		draft, err = core.Compose.CreateFromMessage(ctx, in.MailboxID, sourceID, action, in.Mode)
	default:
		return nil, domain.Draft{}, mcpToolError(FieldError("action", "action must be new, reply, reply_all or forward"))
	}
	if err != nil {
		return nil, domain.Draft{}, mcpToolError(wrMapSendError(err))
	}
	normalized := wrNormalizeDraft(draft)
	if normalized == nil {
		return nil, domain.Draft{}, mcpToolError(APIError(http.StatusInternalServerError, "internal_error", "internal server error"))
	}
	return nil, *normalized, nil
}

type mcpUpdateDraftInput struct {
	ID              string             `json:"id" jsonschema:"draft id"`
	ExpectedVersion int64              `json:"expectedVersion" jsonschema:"version returned by get_draft or create_draft; must match the stored version"`
	Patch           compose.DraftPatch `json:"patch" jsonschema:"partial draft fields; omitted fields keep their stored values, explicit empty values clear a field"`
}

func (s *Server) handleMCPUpdateDraft(ctx context.Context, _ *mcp.CallToolRequest, in mcpUpdateDraftInput) (*mcp.CallToolResult, domain.Draft, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeCompose)
	if err != nil {
		return nil, domain.Draft{}, mcpToolError(err)
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, domain.Draft{}, mcpToolError(err)
	}
	draft, err := core.Compose.PatchDraft(ctx, strings.TrimSpace(in.ID), in.ExpectedVersion, in.Patch)
	if err != nil {
		return nil, domain.Draft{}, mcpToolError(wrMapSendError(err))
	}
	normalized := wrNormalizeDraft(draft)
	if normalized == nil {
		return nil, domain.Draft{}, mcpToolError(APIError(http.StatusInternalServerError, "internal_error", "internal server error"))
	}
	return nil, *normalized, nil
}

type mcpDeleteDraftInput struct {
	ID string `json:"id" jsonschema:"draft id"`
}

type mcpOKOutput struct {
	OK bool `json:"ok"`
}

func (s *Server) handleMCPDeleteDraft(ctx context.Context, _ *mcp.CallToolRequest, in mcpDeleteDraftInput) (*mcp.CallToolResult, mcpOKOutput, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeCompose)
	if err != nil {
		return nil, mcpOKOutput{}, mcpToolError(err)
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, mcpOKOutput{}, mcpToolError(err)
	}
	if err := core.Compose.DeleteDraft(ctx, strings.TrimSpace(in.ID)); err != nil {
		return nil, mcpOKOutput{}, mcpToolError(wrMapSendError(err))
	}
	return nil, mcpOKOutput{OK: true}, nil
}

func (s *Server) registerMCPSendTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "send_draft",
		Description: "Freeze one saved draft revision and submit it once. Requires expectedVersion and a caller-supplied idempotencyKey; repeating the same draft id and idempotency key returns the recorded attempt. Returns the attempt status, failed recipients and warnings; never retries automatically.",
		Annotations: mcpWriteAnnotations("Send draft", true, true, true),
	}, s.handleMCPSendDraft)
}

type mcpSendDraftInput struct {
	ID              string `json:"id" jsonschema:"draft id"`
	ExpectedVersion int64  `json:"expectedVersion" jsonschema:"exact draft revision to freeze and send"`
	IdempotencyKey  string `json:"idempotencyKey" jsonschema:"unique caller key for this revision; reuse it only to read back the same attempt"`
}

func (s *Server) handleMCPSendDraft(ctx context.Context, _ *mcp.CallToolRequest, in mcpSendDraftInput) (*mcp.CallToolResult, wrAttemptView, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeSend)
	if err != nil {
		return nil, wrAttemptView{}, mcpToolError(err)
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, wrAttemptView{}, mcpToolError(err)
	}
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return nil, wrAttemptView{}, mcpToolError(FieldError("idempotencyKey", "idempotencyKey is required"))
	}
	attempt, err := core.Compose.SendDraft(ctx, strings.TrimSpace(in.ID), in.ExpectedVersion, key)
	if err != nil {
		return nil, wrAttemptView{}, mcpToolError(wrMapSendError(err))
	}
	if attempt == nil {
		return nil, wrAttemptView{}, mcpToolError(APIError(http.StatusInternalServerError, "internal_error", "internal server error"))
	}
	return nil, wrAttemptViewOf(attempt), nil
}
