package api

import (
	"context"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
)

type archiveActionOutput struct {
	Body struct {
		Progress *domain.ArchiveProgress `json:"progress,omitempty"`
	}
}

type archiveStartInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    struct {
		Mode  string     `json:"mode" enum:"all,since" doc:"Download all history or messages received since the given time"`
		Since *time.Time `json:"since,omitempty" doc:"Inclusive lower bound for mode=since"`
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

func (s *Server) handleArchiveStart(ctx context.Context, in *archiveStartInput) (*archiveActionOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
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
	var since time.Time
	switch in.Body.Mode {
	case "all":
	case "since":
		if in.Body.Since == nil || in.Body.Since.IsZero() {
			return nil, FieldError("since", "since is required when mode is since")
		}
		since = in.Body.Since.UTC()
		if since.After(time.Now().UTC()) {
			return nil, FieldError("since", "since must not be in the future")
		}
	default:
		return nil, FieldError("mode", "mode must be all or since")
	}
	if err := core.Offline.Start(ctx, in.ID, since); err != nil {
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
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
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
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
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

func (s *Server) handleArchiveDismiss(ctx context.Context, in *mailboxIDInput) (*archiveActionOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	if _, err := loadMailbox(ctx, core, in.ID); err != nil {
		return nil, err
	}
	if core.Offline == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "archive is unavailable")
	}
	if err := core.Offline.Dismiss(ctx, in.ID); err != nil {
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
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "mailbox-archive-start",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/archive/start",
			Summary:     "Start downloading historical message bodies and allowed images",
			Tags:        []string{"mailboxes"},
			Errors:      []int{400, 401, 403, 404, 409, 422, 503},
		}), s.handleArchiveStart)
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
		huma.Register(api, huma.Operation{
			OperationID: "mailbox-archive-dismiss",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/archive/dismiss",
			Summary:     "Dismiss the failure notice for a finished archive",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleArchiveDismiss)
	})
}
