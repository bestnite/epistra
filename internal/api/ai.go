package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/ai"
)

func mapAIError(err error) error {
	var genErr *ai.GenerationError
	if errors.As(err, &genErr) {
		switch genErr.Code {
		case "timeout":
			return APIError(http.StatusGatewayTimeout, "ai_timeout", "AI request timed out")
		case "invalid_response":
			return APIError(http.StatusBadGateway, "ai_invalid_response", "AI provider returned an invalid response")
		case "truncated":
			return APIError(http.StatusBadGateway, "ai_truncated", "AI provider response was incomplete")
		case "unavailable":
			return APIError(http.StatusServiceUnavailable, "ai_unavailable", "AI service is unavailable")
		default:
			return APIError(http.StatusBadGateway, "ai_upstream", "AI provider request failed")
		}
	}
	switch {
	case errors.Is(err, ai.ErrNotConfigured):
		return APIError(http.StatusConflict, "ai_not_configured", "AI summary is not configured")
	case errors.Is(err, ai.ErrConfigInvalid):
		return APIError(http.StatusConflict, "ai_config_invalid", "AI configuration is invalid")
	case errors.Is(err, ai.ErrNoContent):
		return APIError(http.StatusUnprocessableEntity, "message_no_content", "message has no readable text")
	default:
		return MapError(err)
	}
}

type aiConfigGetInput struct {
	Session string `cookie:"mail_session"`
}

type aiConfigOutput struct {
	Body ai.ConfigView
}

func (s *Server) handleAIConfigGet(ctx context.Context, in *aiConfigGetInput) (*aiConfigOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	if core.AI == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "AI service is unavailable")
	}
	view, err := core.AI.GetConfig(ctx)
	if err != nil {
		return nil, mapAIError(err)
	}
	return &aiConfigOutput{Body: *view}, nil
}

type aiConfigPutInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    ai.ConfigInput
}

func (s *Server) handleAIConfigPut(ctx context.Context, in *aiConfigPutInput) (*aiConfigOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	if core.AI == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "AI service is unavailable")
	}
	view, err := core.AI.UpdateConfig(ctx, in.Body)
	if err != nil {
		return nil, mapAIError(err)
	}
	return &aiConfigOutput{Body: *view}, nil
}

type messageSummaryGetInput struct {
	Session string `cookie:"mail_session"`
	ID      string `path:"id"`
}

type messageSummaryOutput struct {
	Body ai.SummaryView
}

func (s *Server) handleMessageSummaryGet(ctx context.Context, in *messageSummaryGetInput) (*messageSummaryOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	if core.AI == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "AI service is unavailable")
	}
	view, err := core.AI.GetSummary(ctx, in.ID)
	if err != nil {
		return nil, mapAIError(err)
	}
	return &messageSummaryOutput{Body: *view}, nil
}

type messageSummaryStartInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    struct {
		Force    bool   `json:"force,omitempty"`
		UILocale string `json:"uiLocale,omitempty"`
	}
}

func (s *Server) handleMessageSummaryStart(ctx context.Context, in *messageSummaryStartInput) (*messageSummaryOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if core.AI == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "AI service is unavailable")
	}
	view, err := core.AI.StartSummary(ctx, in.ID, in.Body.UILocale, in.Body.Force)
	if err != nil {
		return nil, mapAIError(err)
	}
	return &messageSummaryOutput{Body: *view}, nil
}

type aiComposeWriteInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    ai.ComposeWriteInput
}

type aiComposePolishInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    ai.ComposePolishInput
}

type aiComposeTextBody struct {
	Text string `json:"text"`
}

type aiComposeTextOutput struct {
	Body aiComposeTextBody
}

func (s *Server) handleAIComposeWrite(ctx context.Context, in *aiComposeWriteInput) (*aiComposeTextOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if core.AI == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "AI service is unavailable")
	}
	text, err := core.AI.WriteCompose(ctx, in.Body)
	if err != nil {
		return nil, mapAIError(err)
	}
	return &aiComposeTextOutput{Body: aiComposeTextBody{Text: text}}, nil
}

func (s *Server) handleAIComposePolish(ctx context.Context, in *aiComposePolishInput) (*aiComposeTextOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if core.AI == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "AI service is unavailable")
	}
	text, err := core.AI.PolishCompose(ctx, in.Body)
	if err != nil {
		return nil, mapAIError(err)
	}
	return &aiComposeTextOutput{Body: aiComposeTextBody{Text: text}}, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "ai-config-get",
			Method:      http.MethodGet,
			Path:        "/api/ai/config",
			Summary:     "Read the AI provider configuration without secrets",
			Tags:        []string{"ai"},
			Errors:      []int{401, 503},
		}, s.handleAIConfigGet)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "ai-config-put",
			Method:      http.MethodPut,
			Path:        "/api/ai/config",
			Summary:     "Update the AI provider configuration",
			Tags:        []string{"ai"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handleAIConfigPut)

		huma.Register(api, huma.Operation{
			OperationID: "message-summary-get",
			Method:      http.MethodGet,
			Path:        "/api/messages/{id}/summary",
			Summary:     "Get the summary state for a message",
			Tags:        []string{"ai"},
			Errors:      []int{400, 401, 404, 503},
		}, s.handleMessageSummaryGet)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "message-summary-start",
			Method:      http.MethodPost,
			Path:        "/api/messages/{id}/summary",
			Summary:     "Start or join summary generation for a message",
			Tags:        []string{"ai"},
			Errors:      []int{400, 401, 403, 404, 409, 422, 503},
		}), s.handleMessageSummaryStart)

		composeErrors := []int{400, 401, 403, 409, 422, 502, 503, 504}
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "ai-compose-write",
			Method:      http.MethodPost,
			Path:        "/api/ai/compose/write",
			Summary:     "Draft an email body with the configured AI provider",
			Tags:        []string{"ai"},
			Errors:      composeErrors,
		}), s.handleAIComposeWrite)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "ai-compose-polish",
			Method:      http.MethodPost,
			Path:        "/api/ai/compose/polish",
			Summary:     "Correct an email draft with the configured AI provider",
			Tags:        []string{"ai"},
			Errors:      composeErrors,
		}), s.handleAIComposePolish)
	})
}
