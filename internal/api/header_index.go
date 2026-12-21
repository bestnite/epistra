package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
)

type headerIndexOutput struct {
	Body struct {
		Progress *domain.HeaderIndexProgress `json:"progress,omitempty"`
	}
}

type headerIndexStartInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    struct {
		Mode string `json:"mode,omitempty" enum:"missing,full" doc:"Reindex missing/failed folders or re-fetch every folder"`
	}
}

func (s *Server) headerIndexProgress(ctx context.Context, core *app.Core, mailboxID string) (*domain.HeaderIndexProgress, error) {
	if core.HeaderIndex == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "header index is unavailable")
	}
	progress, err := core.HeaderIndex.Progress(ctx, mailboxID)
	if err != nil {
		return nil, MapError(err)
	}
	return progress, nil
}

func (s *Server) handleHeaderIndexGet(ctx context.Context, in *mailboxGetInput) (*headerIndexOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	if _, err := loadMailbox(ctx, core, in.ID); err != nil {
		return nil, err
	}
	out := &headerIndexOutput{}
	out.Body.Progress, err = s.headerIndexProgress(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) handleHeaderIndexStart(ctx context.Context, in *headerIndexStartInput) (*headerIndexOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if _, err := loadMailbox(ctx, core, in.ID); err != nil {
		return nil, err
	}
	if core.HeaderIndex == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "header index is unavailable")
	}
	if s.RT.Paused() {
		return nil, APIError(http.StatusConflict, "workers_paused", "background workers are paused")
	}
	full := false
	switch in.Body.Mode {
	case "", "missing":
	case "full":
		full = true
	default:
		return nil, FieldError("mode", "mode must be missing or full")
	}
	if err := core.HeaderIndex.Start(ctx, in.ID, full); err != nil {
		return nil, MapError(err)
	}
	out := &headerIndexOutput{}
	out.Body.Progress, err = s.headerIndexProgress(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) handleHeaderIndexPause(ctx context.Context, in *mailboxIDInput) (*headerIndexOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if _, err := loadMailbox(ctx, core, in.ID); err != nil {
		return nil, err
	}
	if core.HeaderIndex == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "header index is unavailable")
	}
	if err := core.HeaderIndex.Pause(ctx, in.ID); err != nil {
		return nil, MapError(err)
	}
	out := &headerIndexOutput{}
	out.Body.Progress, err = s.headerIndexProgress(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) handleHeaderIndexResume(ctx context.Context, in *mailboxIDInput) (*headerIndexOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if _, err := loadMailbox(ctx, core, in.ID); err != nil {
		return nil, err
	}
	if core.HeaderIndex == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "header index is unavailable")
	}
	if err := core.HeaderIndex.Resume(ctx, in.ID); err != nil {
		return nil, MapError(err)
	}
	out := &headerIndexOutput{}
	out.Body.Progress, err = s.headerIndexProgress(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "mailbox-header-index",
			Method:      http.MethodGet,
			Path:        "/api/mailboxes/{id}/header-index",
			Summary:     "Report local message header index progress",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 404, 503},
		}, s.handleHeaderIndexGet)
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "mailbox-header-index-start",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/header-index",
			Summary:     "Complete or rebuild the local message header index",
			Tags:        []string{"mailboxes"},
			Errors:      []int{400, 401, 403, 404, 409, 422, 503},
		}), s.handleHeaderIndexStart)
		huma.Register(api, huma.Operation{
			OperationID: "mailbox-header-index-pause",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/header-index/pause",
			Summary:     "Pause local message header indexing",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleHeaderIndexPause)
		huma.Register(api, huma.Operation{
			OperationID: "mailbox-header-index-resume",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/header-index/resume",
			Summary:     "Resume local message header indexing",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleHeaderIndexResume)
	})
}
