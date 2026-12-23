package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/domain"
	"mail/internal/reader"
)

// --- POST /api/messages/{id}/remote-grant ---

type wrRemoteTarget struct {
	Type   string `json:"type,omitempty"`
	Value  string `json:"value,omitempty"`
	Origin string `json:"origin,omitempty"`
	Email  string `json:"email,omitempty"`
	Domain string `json:"domain,omitempty"`
}

type wrRemoteGrantBody struct {
	Target   wrRemoteTarget `json:"target,omitempty"`
	ImageIDs []int          `json:"imageIds,omitempty"`
	Origins  []string       `json:"origins,omitempty"`
}

type wrRemoteGrantInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    wrRemoteGrantBody
}

type wrRemoteGrantResponse struct {
	reader.Detail
	FailedOrigins []reader.RemoteGrantFailure `json:"failedOrigins,omitempty"`
}

type wrRemoteGrantOutput struct {
	Body wrRemoteGrantResponse
}

func (s *Server) handleRemoteGrant(ctx context.Context, in *wrRemoteGrantInput) (*wrRemoteGrantOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireReader(core); err != nil {
		return nil, err
	}
	if in.Body.Origins != nil {
		target := in.Body.Target
		if target.Type != "" || target.Value != "" || target.Origin != "" || target.Email != "" || target.Domain != "" || len(in.Body.ImageIDs) > 0 {
			return nil, FieldError("origins", "origins cannot be combined with target or imageIds")
		}
		if len(in.Body.Origins) == 0 {
			return nil, FieldError("origins", "at least one origin is required")
		}
		detail, failed, err := core.Reader.GrantRemoteOrigins(ctx, sess.ID, in.ID, in.Body.Origins)
		if err != nil {
			return nil, MapError(err)
		}
		if detail == nil {
			return nil, APIError(http.StatusNotFound, "not_found", "not found")
		}
		return &wrRemoteGrantOutput{Body: wrRemoteGrantResponse{Detail: *detail, FailedOrigins: failed}}, nil
	}
	target := reader.RemoteGrantTarget{
		Type:   in.Body.Target.Type,
		Value:  in.Body.Target.Value,
		Origin: in.Body.Target.Origin,
		Email:  in.Body.Target.Email,
		Domain: in.Body.Target.Domain,
	}
	detail, err := core.Reader.GrantRemote(ctx, sess.ID, in.ID, target, in.Body.ImageIDs)
	if err != nil {
		return nil, MapError(err)
	}
	if detail == nil {
		return nil, APIError(http.StatusNotFound, "not_found", "not found")
	}
	return &wrRemoteGrantOutput{Body: wrRemoteGrantResponse{Detail: *detail}}, nil
}

// --- DELETE /api/messages/{id}/remote-grant ---

type wrRemoteRevokeInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
}

func (s *Server) handleRemoteRevoke(ctx context.Context, in *wrRemoteRevokeInput) (*wrOKOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireReader(core); err != nil {
		return nil, err
	}
	if err := core.Reader.RevokeRemote(ctx, sess.ID, in.ID); err != nil {
		return nil, MapError(err)
	}
	return wrNewOKOutput(), nil
}

// --- POST /api/messages/{id}/unsubscribe/prepare ---

type wrUnsubPrepareBody struct {
	Method   string `json:"method,omitempty"`
	URIIndex int    `json:"uriIndex,omitempty"`
}

type wrUnsubPrepareInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    wrUnsubPrepareBody
}

type wrUnsubPrepareOutput struct {
	Body reader.PrepareResult
}

func (s *Server) handleUnsubscribePrepare(ctx context.Context, in *wrUnsubPrepareInput) (*wrUnsubPrepareOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireReader(core); err != nil {
		return nil, err
	}
	res, err := core.Reader.PrepareUnsubscribe(ctx, sess.ID, in.ID, in.Body.Method, in.Body.URIIndex)
	if err != nil {
		return nil, MapError(err)
	}
	if res == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	return &wrUnsubPrepareOutput{Body: *res}, nil
}

// --- POST /api/unsubscribe/{actionId}/confirm ---

type wrUnsubConfirmInput struct {
	Session  string `cookie:"mail_session"`
	CSRF     string `header:"X-CSRF-Token"`
	ActionID string `path:"actionId"`
}

type wrUnsubConfirmOutput struct {
	Body reader.ConfirmResult
}

func (s *Server) handleUnsubscribeConfirm(ctx context.Context, in *wrUnsubConfirmInput) (*wrUnsubConfirmOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireReader(core); err != nil {
		return nil, err
	}
	res, err := core.Reader.ConfirmUnsubscribe(ctx, sess.ID, in.ActionID)
	if err != nil {
		return nil, MapError(err)
	}
	if res == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	return &wrUnsubConfirmOutput{Body: *res}, nil
}

// --- GET /api/messages/{id}/unsubscribe/attempts ---

type wrUnsubAttemptsInput struct {
	Session string `cookie:"mail_session"`
	ID      string `path:"id"`
}

type wrUnsubAttemptsOutput struct {
	Body struct {
		Attempts []domain.UnsubscribeAttempt `json:"attempts"`
	}
}

func (s *Server) handleUnsubscribeAttempts(ctx context.Context, in *wrUnsubAttemptsInput) (*wrUnsubAttemptsOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	if err := wrRequireReader(core); err != nil {
		return nil, err
	}
	mailboxID, _, perr := domain.ParseMessageID(in.ID)
	if perr != nil {
		return nil, MapError(domain.Errorf(domain.ErrInvalid, "invalid message id"))
	}
	attempts, err := core.Reader.UnsubscribeAttempts(ctx, mailboxID, in.ID)
	if err != nil {
		return nil, MapError(err)
	}
	out := &wrUnsubAttemptsOutput{}
	out.Body.Attempts = make([]domain.UnsubscribeAttempt, 0, len(attempts))
	out.Body.Attempts = append(out.Body.Attempts, attempts...)
	return out, nil
}

// --- POST /api/messages/{id}/receipt ---

type wrReceiptBody struct {
	Decision string `json:"decision,omitempty"`
}

type wrReceiptInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    wrReceiptBody
}

type wrReceiptOutput struct {
	Body reader.ReceiptResult
}

func (s *Server) handleReceiptDecision(ctx context.Context, in *wrReceiptInput) (*wrReceiptOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireReader(core); err != nil {
		return nil, err
	}
	res, err := core.Reader.SendReceipt(ctx, sess.ID, in.ID, in.Body.Decision)
	if err != nil {
		return nil, MapError(err)
	}
	if res == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	return &wrReceiptOutput{Body: *res}, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "reader-remote-grant",
			Method:      http.MethodPost,
			Path:        "/api/messages/{id}/remote-grant",
			Summary:     "Grant a one-time remote-content load for this view",
			Tags:        []string{"reader"},
			Errors:      []int{400, 401, 403, 404, 413, 422, 503},
		}), s.handleRemoteGrant)

		huma.Register(api, huma.Operation{
			OperationID: "reader-remote-revoke",
			Method:      http.MethodDelete,
			Path:        "/api/messages/{id}/remote-grant",
			Summary:     "Revoke one-time remote-content grants for this view",
			Tags:        []string{"reader"},
			Errors:      []int{400, 401, 403, 503},
		}, s.handleRemoteRevoke)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "reader-unsubscribe-prepare",
			Method:      http.MethodPost,
			Path:        "/api/messages/{id}/unsubscribe/prepare",
			Summary:     "Prepare an unsubscribe action without contacting the sender",
			Tags:        []string{"reader"},
			Errors:      []int{400, 401, 403, 404, 413, 422, 503},
		}), s.handleUnsubscribePrepare)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "reader-unsubscribe-confirm",
			Method:      http.MethodPost,
			Path:        "/api/unsubscribe/{actionId}/confirm",
			Summary:     "Confirm and dispatch a prepared one-click unsubscribe",
			Tags:        []string{"reader"},
			Errors:      []int{400, 401, 403, 404, 409, 413, 422, 503},
		}), s.handleUnsubscribeConfirm)

		huma.Register(api, huma.Operation{
			OperationID: "reader-unsubscribe-attempts",
			Method:      http.MethodGet,
			Path:        "/api/messages/{id}/unsubscribe/attempts",
			Summary:     "List redacted unsubscribe attempts for a message",
			Tags:        []string{"reader"},
			Errors:      []int{400, 401, 403, 503},
		}, s.handleUnsubscribeAttempts)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "reader-receipt-decision",
			Method:      http.MethodPost,
			Path:        "/api/messages/{id}/receipt",
			Summary:     "Record an explicit read-receipt decision",
			Tags:        []string{"reader"},
			Errors:      []int{400, 401, 403, 404, 413, 422, 503},
		}), s.handleReceiptDecision)
	})
}
