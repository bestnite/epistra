package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/compose"
	"mail/internal/domain"
)

// --- GET /api/drafts ---

type wrDraftListInput struct {
	Session   string `cookie:"mail_session"`
	MailboxID string `query:"mailboxId"`
	Summary   bool   `query:"summary"`
}

type wrDraftListOutput struct {
	Body struct {
		Drafts []domain.Draft `json:"drafts"`
	}
}

func (s *Server) handleDraftList(ctx context.Context, in *wrDraftListInput) (*wrDraftListOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	var drafts []domain.Draft
	if in.Summary {
		drafts, err = core.Compose.ListDraftSummaries(ctx, in.MailboxID)
	} else {
		drafts, err = core.Compose.ListDrafts(ctx, in.MailboxID)
	}
	if err != nil {
		return nil, MapError(err)
	}
	out := &wrDraftListOutput{}
	out.Body.Drafts = make([]domain.Draft, 0, len(drafts))
	for i := range drafts {
		nd := wrNormalizeDraft(&drafts[i])
		if nd != nil {
			out.Body.Drafts = append(out.Body.Drafts, *nd)
		}
	}
	return out, nil
}

// --- POST /api/drafts ---

type wrDraftCreateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    wrDraftBody
}

type wrDraftOutput struct {
	Body domain.Draft
}

// wrDraftCreateBody keeps the historical flat draft fields and adds optional
// enrichment. Nil enrichment fields are omitted when their query fails.
type wrDraftCreateBody struct {
	domain.Draft
	Uploads   *[]domain.Upload  `json:"uploads,omitempty"`
	Signature *wrDraftSignature `json:"signature,omitempty"`
}

type wrDraftCreateOutput struct {
	Body wrDraftCreateBody
}

// enrichDraftCreate attaches upload metadata and the effective compose
// signature after the draft has been created. Failures are swallowed so a
// successful creation never returns an error that would trigger a duplicate
// retry; omitted fields are the fallback for clients.
func enrichDraftCreate(ctx context.Context, core *app.Core, body *wrDraftCreateBody) {
	if body == nil || core == nil || ctx.Err() != nil {
		return
	}
	if len(body.InlineUploadIDs)+len(body.AttachmentIDs) == 0 {
		body.Uploads = &[]domain.Upload{}
	} else if core.Compose != nil {
		if _, uploads, err := core.Compose.GetDraft(ctx, body.ID); err == nil {
			if uploads == nil {
				uploads = []domain.Upload{}
			}
			body.Uploads = &uploads
		}
	}
	if sig, ok := loadDraftSignature(ctx, core, body.MailboxID); ok {
		body.Signature = &sig
	}
}

func (s *Server) handleDraftCreate(ctx context.Context, in *wrDraftCreateInput) (*wrDraftCreateOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	d, err := core.Compose.CreateDraft(ctx, in.Body.toInput())
	if err != nil {
		return nil, MapError(err)
	}
	nd := wrNormalizeDraft(d)
	if nd == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	body := wrDraftCreateBody{Draft: *nd}
	enrichDraftCreate(ctx, core, &body)
	return &wrDraftCreateOutput{Body: body}, nil
}

// --- GET /api/drafts/{id} ---

type wrDraftGetInput struct {
	Session string `cookie:"mail_session"`
	ID      string `path:"id"`
}

type wrDraftGetOutput struct {
	Body struct {
		Draft   domain.Draft    `json:"draft"`
		Uploads []domain.Upload `json:"uploads"`
	}
}

func (s *Server) handleDraftGet(ctx context.Context, in *wrDraftGetInput) (*wrDraftGetOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	d, uploads, err := core.Compose.GetDraft(ctx, in.ID)
	if err != nil {
		return nil, MapError(err)
	}
	nd := wrNormalizeDraft(d)
	if nd == nil {
		return nil, APIError(http.StatusNotFound, "not_found", "not found")
	}
	out := &wrDraftGetOutput{}
	out.Body.Draft = *nd
	if uploads == nil {
		out.Body.Uploads = []domain.Upload{}
	} else {
		out.Body.Uploads = uploads
	}
	return out, nil
}

// --- PUT /api/drafts/{id} ---

type wrDraftUpdateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    wrDraftUpdateBody
}

func (s *Server) handleDraftUpdate(ctx context.Context, in *wrDraftUpdateInput) (*wrDraftOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	d, err := core.Compose.UpdateDraft(ctx, in.ID, in.Body.ExpectedVersion, in.Body.toInput())
	if err != nil {
		return nil, MapError(err)
	}
	nd := wrNormalizeDraft(d)
	if nd == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	return &wrDraftOutput{Body: *nd}, nil
}

// --- DELETE /api/drafts/{id} ---

type wrDraftDeleteInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
}

func (s *Server) handleDraftDelete(ctx context.Context, in *wrDraftDeleteInput) (*wrOKOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	if err := core.Compose.DeleteDraft(ctx, in.ID); err != nil {
		return nil, wrMapSendError(err)
	}
	return wrNewOKOutput(), nil
}

// --- POST /api/drafts/{id}/duplicate ---

type wrDraftDuplicateBody struct {
	ExpectedVersion int64 `json:"expectedVersion,omitempty"`
}

type wrDraftDuplicateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    wrDraftDuplicateBody
}

type wrDraftDuplicateOutput struct {
	Body struct {
		Draft domain.Draft `json:"draft"`
	}
}

func (s *Server) handleDraftDuplicate(ctx context.Context, in *wrDraftDuplicateInput) (*wrDraftDuplicateOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	d, err := core.Compose.DuplicateDraft(ctx, in.ID, in.Body.ExpectedVersion)
	if err != nil {
		return nil, MapError(err)
	}
	nd := wrNormalizeDraft(d)
	if nd == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	out := &wrDraftDuplicateOutput{}
	out.Body.Draft = *nd
	return out, nil
}

// --- POST /api/drafts/{id}/move ---

type wrDraftMoveBody struct {
	ExpectedVersion int64  `json:"expectedVersion"`
	MailboxID       string `json:"mailboxId"`
}

type wrDraftMoveInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    wrDraftMoveBody
}

type wrDraftMoveOutput struct {
	Body struct {
		Draft       domain.Draft      `json:"draft"`
		Uploads     []domain.Upload   `json:"uploads"`
		UploadIDMap map[string]string `json:"uploadIdMap,omitempty"`
	}
}

func (s *Server) handleDraftMove(ctx context.Context, in *wrDraftMoveInput) (*wrDraftMoveOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	d, uploads, uploadIDMap, err := core.Compose.MoveDraft(ctx, in.ID, in.Body.ExpectedVersion, in.Body.MailboxID)
	if err != nil {
		return nil, MapError(err)
	}
	nd := wrNormalizeDraft(d)
	if nd == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	out := &wrDraftMoveOutput{}
	out.Body.Draft = *nd
	if uploads == nil {
		out.Body.Uploads = []domain.Upload{}
	} else {
		out.Body.Uploads = uploads
	}
	if len(uploadIDMap) > 0 {
		out.Body.UploadIDMap = uploadIDMap
	}
	return out, nil
}

// --- POST /api/drafts/{id}/convert-preview ---

type wrDraftConvertBody struct {
	To string `json:"to,omitempty"`
}

type wrDraftConvertInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    wrDraftConvertBody
}

type wrDraftConvertOutput struct {
	Body compose.ConversionPreview
}

func (s *Server) handleDraftConvertPreview(ctx context.Context, in *wrDraftConvertInput) (*wrDraftConvertOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	preview, err := core.Compose.ConvertPreview(ctx, in.ID, in.Body.To)
	if err != nil {
		return nil, MapError(err)
	}
	np := wrNormalizeConversionPreview(preview)
	if np == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	return &wrDraftConvertOutput{Body: *np}, nil
}

// --- POST /api/messages/{id}/drafts ---

type wrFromMessageBody struct {
	Action    string `json:"action,omitempty"`
	MailboxID string `json:"mailboxId,omitempty"`
	Mode      string `json:"mode,omitempty"`
}

type wrFromMessageInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    wrFromMessageBody
}

func (s *Server) handleMessageDraftCreate(ctx context.Context, in *wrFromMessageInput) (*wrDraftCreateOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	// Compose derives the receiving mailbox from the opaque message id for
	// reply/reply_all/forward, validates any supplied mailboxId, ignores the
	// path id for "new" and resolves the configured default mailbox when the
	// body omits mailboxId.
	d, err := core.Compose.CreateFromMessage(ctx, in.Body.MailboxID, in.ID, in.Body.Action, in.Body.Mode)
	if err != nil {
		return nil, MapError(err)
	}
	nd := wrNormalizeDraft(d)
	if nd == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	body := wrDraftCreateBody{Draft: *nd}
	enrichDraftCreate(ctx, core, &body)
	return &wrDraftCreateOutput{Body: body}, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "compose-drafts-list",
			Method:      http.MethodGet,
			Path:        "/api/drafts",
			Summary:     "List editable drafts",
			Tags:        []string{"compose"},
			Errors:      []int{401, 404, 503},
		}, s.handleDraftList)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "compose-drafts-create",
			Method:      http.MethodPost,
			Path:        "/api/drafts",
			Summary:     "Create a new editable draft",
			Tags:        []string{"compose"},
			Errors:      []int{400, 401, 403, 409, 413, 422, 503},
		}), s.handleDraftCreate)

		huma.Register(api, huma.Operation{
			OperationID: "compose-drafts-get",
			Method:      http.MethodGet,
			Path:        "/api/drafts/{id}",
			Summary:     "Get one draft with its referenced uploads",
			Tags:        []string{"compose"},
			Errors:      []int{401, 404, 503},
		}, s.handleDraftGet)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "compose-drafts-update",
			Method:      http.MethodPut,
			Path:        "/api/drafts/{id}",
			Summary:     "Update a draft with an optimistic version check",
			Tags:        []string{"compose"},
			Errors:      []int{400, 401, 403, 409, 413, 422, 503},
		}), s.handleDraftUpdate)

		huma.Register(api, huma.Operation{
			OperationID: "compose-drafts-delete",
			Method:      http.MethodDelete,
			Path:        "/api/drafts/{id}",
			Summary:     "Discard a draft",
			Tags:        []string{"compose"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleDraftDelete)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "compose-drafts-duplicate",
			Method:      http.MethodPost,
			Path:        "/api/drafts/{id}/duplicate",
			Summary:     "Save a separate copy of a draft",
			Tags:        []string{"compose"},
			Errors:      []int{400, 401, 403, 404, 409, 413, 422, 503},
		}), s.handleDraftDuplicate)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "compose-drafts-move",
			Method:      http.MethodPost,
			Path:        "/api/drafts/{id}/move",
			Summary:     "Move a draft to another sending mailbox",
			Tags:        []string{"compose"},
			Errors:      []int{400, 401, 403, 404, 409, 413, 422, 503},
		}), s.handleDraftMove)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "compose-drafts-convert-preview",
			Method:      http.MethodPost,
			Path:        "/api/drafts/{id}/convert-preview",
			Summary:     "Preview converting a draft between rich text and plain text",
			Tags:        []string{"compose"},
			Errors:      []int{400, 401, 403, 404, 413, 422, 503},
		}), s.handleDraftConvertPreview)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "compose-drafts-from-message",
			Method:      http.MethodPost,
			Path:        "/api/messages/{id}/drafts",
			Summary:     "Create a draft prefilled from a message or for new mail",
			Tags:        []string{"compose"},
			Errors:      []int{400, 401, 403, 413, 422, 503},
		}), s.handleMessageDraftCreate)
	})
}
