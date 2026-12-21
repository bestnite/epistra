package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
)

// statusSummaryResponse is the lightweight status contract used by frequent
// polling. It keeps the mailbox progress fields without the full status
// detail lists, cache counters or sync state rows.
type statusSummaryResponse struct {
	WorkersPaused      bool                 `json:"workersPaused"`
	Mailboxes          []statusMailbox      `json:"mailboxes"`
	PendingListener    *pendingListenerView `json:"pendingListener,omitempty"`
	EditableDraftCount int                  `json:"editableDraftCount"`
}

type statusSummaryInput struct {
	Session string `cookie:"mail_session"`
}

type statusSummaryOutput struct {
	Body *statusSummaryResponse
}

func (s *Server) handleStatusSummary(ctx context.Context, in *statusSummaryInput) (*statusSummaryOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	resp, err := s.buildStatusSummary(ctx, core)
	if err != nil {
		return nil, err
	}
	return &statusSummaryOutput{Body: resp}, nil
}

// buildStatusSummary assembles the polling snapshot without calling
// buildStatus, cache statistics or the archive detail queries.
func (s *Server) buildStatusSummary(ctx context.Context, core *app.Core) (*statusSummaryResponse, error) {
	resp := &statusSummaryResponse{
		WorkersPaused: s.RT.Paused(),
		Mailboxes:     []statusMailbox{},
	}
	mailboxes, err := statusMailboxes(ctx, core, nil)
	if err != nil {
		return nil, err
	}
	resp.Mailboxes = mailboxes
	count, err := countEditableDrafts(ctx, core, "")
	if err != nil {
		return nil, MapError(err)
	}
	resp.EditableDraftCount = count
	if profile, err := s.loadProfile(); err == nil {
		resp.PendingListener = s.pendingListenerForProfile(profile)
	}
	return resp, nil
}

type draftCountInput struct {
	Session   string `cookie:"mail_session"`
	MailboxID string `query:"mailboxId"`
}

type draftCountOutput struct {
	Body struct {
		Count int `json:"count"`
	}
}

func (s *Server) handleDraftCount(ctx context.Context, in *draftCountInput) (*draftCountOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	mailboxID := strings.TrimSpace(in.MailboxID)
	if mailboxID != "" {
		if _, err := loadMailbox(ctx, core, mailboxID); err != nil {
			return nil, err
		}
	}
	count, err := countEditableDrafts(ctx, core, mailboxID)
	if err != nil {
		return nil, MapError(err)
	}
	out := &draftCountOutput{}
	out.Body.Count = count
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "status-summary-get",
			Method:      http.MethodGet,
			Path:        "/api/status/summary",
			Summary:     "Get lightweight worker, mailbox progress and editable draft summary",
			Tags:        []string{"status"},
			Errors:      []int{401, 503},
		}, s.handleStatusSummary)

		huma.Register(api, huma.Operation{
			OperationID: "compose-drafts-count",
			Method:      http.MethodGet,
			Path:        "/api/drafts/count",
			Summary:     "Count editable drafts",
			Tags:        []string{"compose"},
			Errors:      []int{401, 404, 503},
		}, s.handleDraftCount)
	})
}
