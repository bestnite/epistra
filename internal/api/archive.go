package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
)

type archiveActionOutput struct {
	Body struct {
		Progress *domain.ArchiveProgress `json:"progress,omitempty"`
	}
}

func (s *Server) archiveProgress(ctx context.Context, core *app.Core, mailboxID string) (*domain.ArchiveProgress, error) {
	if core.Offline == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "archive is unavailable")
	}
	progress, err := core.Offline.Progress(ctx, mailboxID)
	if err != nil {
		return nil, MapError(err)
	}
	return progress, nil
}

func (s *Server) handleArchiveStart(ctx context.Context, in *mailboxIDInput) (*archiveActionOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if _, err := loadMailbox(ctx, core, in.ID); err != nil {
		return nil, err
	}
	if core.Offline == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "archive is unavailable")
	}
	if s.RT.Paused() {
		return nil, APIError(http.StatusConflict, "workers_paused", "background workers are paused")
	}
	if err := core.Offline.Start(ctx, in.ID); err != nil {
		return nil, MapError(err)
	}
	out := &archiveActionOutput{}
	out.Body.Progress, err = s.archiveProgress(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) handleArchivePause(ctx context.Context, in *mailboxIDInput) (*archiveActionOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if _, err := loadMailbox(ctx, core, in.ID); err != nil {
		return nil, err
	}
	if core.Offline == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "archive is unavailable")
	}
	if err := core.Offline.Pause(ctx, in.ID); err != nil {
		return nil, MapError(err)
	}
	out := &archiveActionOutput{}
	out.Body.Progress, err = s.archiveProgress(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) handleArchiveResume(ctx context.Context, in *mailboxIDInput) (*archiveActionOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if _, err := loadMailbox(ctx, core, in.ID); err != nil {
		return nil, err
	}
	if core.Offline == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "archive is unavailable")
	}
	if err := core.Offline.Resume(ctx, in.ID); err != nil {
		return nil, MapError(err)
	}
	out := &archiveActionOutput{}
	out.Body.Progress, err = s.archiveProgress(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "mailbox-archive-start",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/archive/start",
			Summary:     "Start downloading all historical message bodies and allowed images",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleArchiveStart)
		huma.Register(api, huma.Operation{
			OperationID: "mailbox-archive-pause",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/archive/pause",
			Summary:     "Pause the historical archive",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleArchivePause)
		huma.Register(api, huma.Operation{
			OperationID: "mailbox-archive-resume",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/archive/resume",
			Summary:     "Resume the historical archive",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleArchiveResume)
	})
}
