package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/domain"
)

// --- POST /api/drafts/{id}/send ---

type wrDraftSendBody struct {
	ExpectedVersion int64  `json:"expectedVersion,omitempty"`
	IdempotencyKey  string `json:"idempotencyKey,omitempty"`
}

type wrDraftSendInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    wrDraftSendBody
}

type wrAttemptOutput struct {
	Body struct {
		Attempt wrAttemptView `json:"attempt"`
	}
}

func (s *Server) handleDraftSend(ctx context.Context, in *wrDraftSendInput) (*wrAttemptOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	attempt, err := core.Compose.SendDraft(ctx, in.ID, in.Body.ExpectedVersion, in.Body.IdempotencyKey)
	if err != nil {
		return nil, wrMapSendError(err)
	}
	if attempt == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	out := &wrAttemptOutput{}
	out.Body.Attempt = wrAttemptViewOf(attempt)
	return out, nil
}

// --- GET /api/attempts ---

type wrAttemptListInput struct {
	Session    string `cookie:"mail_session"`
	MailboxID  string `query:"mailboxId"`
	DraftID    string `query:"draftId"`
	Unresolved bool   `query:"unresolved"`
	Limit      int    `query:"limit"`
}

type wrAttemptListOutput struct {
	Body struct {
		Attempts []wrAttemptView `json:"attempts"`
	}
}

func (s *Server) handleAttemptList(ctx context.Context, in *wrAttemptListInput) (*wrAttemptListOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	if in.Limit < 0 {
		return nil, FieldError("limit", "must not be negative")
	}
	attempts, err := core.Compose.ListAttempts(ctx, domain.AttemptQuery{
		MailboxID:      in.MailboxID,
		DraftID:        in.DraftID,
		UnresolvedOnly: in.Unresolved,
		Limit:          in.Limit,
	})
	if err != nil {
		return nil, MapError(err)
	}
	out := &wrAttemptListOutput{}
	out.Body.Attempts = make([]wrAttemptView, 0, len(attempts))
	for i := range attempts {
		out.Body.Attempts = append(out.Body.Attempts, wrAttemptViewOf(&attempts[i]))
	}
	return out, nil
}

// --- GET /api/attempts/{id} ---

type wrAttemptGetInput struct {
	Session string `cookie:"mail_session"`
	ID      string `path:"id"`
}

func (s *Server) handleAttemptGet(ctx context.Context, in *wrAttemptGetInput) (*wrAttemptOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	attempt, err := core.Compose.GetAttempt(ctx, in.ID)
	if err != nil {
		return nil, MapError(err)
	}
	if attempt == nil {
		return nil, APIError(http.StatusNotFound, "not_found", "not found")
	}
	out := &wrAttemptOutput{}
	out.Body.Attempt = wrAttemptViewOf(attempt)
	return out, nil
}

// --- POST /api/attempts/{id}/retry ---

type wrAttemptRetryBody struct {
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	ConfirmUnknown bool   `json:"confirmUnknown,omitempty"`
}

type wrAttemptRetryInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    wrAttemptRetryBody
}

func (s *Server) handleAttemptRetry(ctx context.Context, in *wrAttemptRetryInput) (*wrAttemptOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	attempt, err := core.Compose.RetryAttempt(ctx, in.ID, in.Body.IdempotencyKey, in.Body.ConfirmUnknown)
	if err != nil {
		return nil, wrMapSendError(err)
	}
	if attempt == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	out := &wrAttemptOutput{}
	out.Body.Attempt = wrAttemptViewOf(attempt)
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "compose-drafts-send",
			Method:      http.MethodPost,
			Path:        "/api/drafts/{id}/send",
			Summary:     "Freeze a draft revision and submit it once",
			Tags:        []string{"compose"},
			Errors:      []int{400, 401, 403, 404, 409, 413, 422, 503},
		}), s.handleDraftSend)

		huma.Register(api, huma.Operation{
			OperationID: "compose-attempts-list",
			Method:      http.MethodGet,
			Path:        "/api/attempts",
			Summary:     "List recorded send attempts",
			Tags:        []string{"compose"},
			Errors:      []int{401, 422, 503},
		}, s.handleAttemptList)

		huma.Register(api, huma.Operation{
			OperationID: "compose-attempts-get",
			Method:      http.MethodGet,
			Path:        "/api/attempts/{id}",
			Summary:     "Get one send attempt",
			Tags:        []string{"compose"},
			Errors:      []int{401, 404, 503},
		}, s.handleAttemptGet)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "compose-attempts-retry",
			Method:      http.MethodPost,
			Path:        "/api/attempts/{id}/retry",
			Summary:     "Explicitly retry a terminal send attempt",
			Tags:        []string{"compose"},
			Errors:      []int{400, 401, 403, 404, 409, 413, 422, 503},
		}), s.handleAttemptRetry)
	})
}
