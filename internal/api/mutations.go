package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
	"mail/internal/mutations"
)

type messagesMutationEnqueueBody struct {
	RequestID string   `json:"requestId,omitempty"`
	IDs       []string `json:"ids,omitempty"`
	ID        string   `json:"id,omitempty"`
	Op        string   `json:"op,omitempty"`
	FolderID  string   `json:"folderId,omitempty"`
}

type messagesMutationEnqueueInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    messagesMutationEnqueueBody
}

type messagesMutationEnqueueResponse struct {
	RequestID string                    `json:"requestId,omitempty"`
	Results   []mutations.EnqueueResult `json:"results"`
}

type messagesMutationEnqueueOutput struct {
	Status int `json:"-"`
	Body   messagesMutationEnqueueResponse
}

func (s *Server) handleMessagesMutationEnqueue(ctx context.Context, in *messagesMutationEnqueueInput) (*messagesMutationEnqueueOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	return s.enqueueMessages(ctx, core, in.Body)
}

func (s *Server) enqueueMessages(ctx context.Context, core *app.Core, body messagesMutationEnqueueBody) (*messagesMutationEnqueueOutput, error) {
	if core == nil || core.Mutations == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "mutation queue is unavailable")
	}
	out, err := core.Mutations.Enqueue(ctx, mutations.Input{
		RequestID: body.RequestID,
		IDs:       body.IDs,
		ID:        body.ID,
		Op:        body.Op,
		FolderID:  body.FolderID,
	})
	if err != nil {
		return nil, err
	}
	status := http.StatusOK
	for _, r := range out.Results {
		if r.Status == "queued" {
			status = http.StatusAccepted
			break
		}
	}
	return &messagesMutationEnqueueOutput{
		Status: status,
		Body: messagesMutationEnqueueResponse{
			RequestID: out.RequestID,
			Results:   out.Results,
		},
	}, nil
}

type messagesMutationListInput struct {
	Session         string `cookie:"mail_session"`
	MailboxID       string `query:"mailboxId"`
	IncludeTerminal bool   `query:"includeTerminal"`
	Since           string `query:"since"`
	Limit           int    `query:"limit"`
}

type messagesMutationListResponse struct {
	Jobs []domain.MutationJob `json:"jobs"`
}

type messagesMutationListOutput struct {
	Body messagesMutationListResponse
}

func (s *Server) handleMessagesMutationList(ctx context.Context, in *messagesMutationListInput) (*messagesMutationListOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	return s.listMessageMutations(ctx, core, in)
}

func (s *Server) listMessageMutations(ctx context.Context, core *app.Core, in *messagesMutationListInput) (*messagesMutationListOutput, error) {
	if core == nil || core.Mutations == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "mutation queue is unavailable")
	}
	mailboxID := strings.TrimSpace(in.MailboxID)
	if len(mailboxID) > mailMaxFieldLen || mailHasControl(mailboxID) {
		return nil, ValidationError([]domain.FieldError{{Field: "mailboxId", Message: "mailboxId is invalid"}})
	}
	var since time.Time
	if raw := strings.TrimSpace(in.Since); raw != "" {
		parsed, perr := time.Parse(time.RFC3339Nano, raw)
		if perr != nil {
			return nil, ValidationError([]domain.FieldError{{Field: "since", Message: "since must be RFC3339"}})
		}
		since = parsed.UTC()
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	jobs, err := core.Mutations.List(ctx, domain.MutationQueueQuery{
		MailboxID:       mailboxID,
		IncludeTerminal: in.IncludeTerminal,
		Since:           since,
		Limit:           limit,
	})
	if err != nil {
		return nil, err
	}
	if jobs == nil {
		jobs = []domain.MutationJob{}
	}
	return &messagesMutationListOutput{Body: messagesMutationListResponse{Jobs: jobs}}, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID:   "messages-mutations-enqueue",
			Method:        http.MethodPost,
			Path:          "/api/messages/mutations",
			Summary:       "Enqueue message operations and return immediately",
			Tags:          []string{"messages"},
			DefaultStatus: http.StatusAccepted,
			Errors:        []int{400, 401, 403, 409, 422, 503},
		}), s.handleMessagesMutationEnqueue)

		huma.Register(api, huma.Operation{
			OperationID: "messages-mutations-list",
			Method:      http.MethodGet,
			Path:        "/api/messages/mutations",
			Summary:     "List pending and recent message operation jobs",
			Tags:        []string{"messages"},
			Errors:      []int{401, 422, 503},
		}, s.handleMessagesMutationList)
	})
}
