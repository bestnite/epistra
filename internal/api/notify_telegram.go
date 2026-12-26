package api

import (
	"context"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/domain"
	"mail/internal/notifications"
)

type notifyTelegramChatsBody struct {
	DestinationID string `json:"destinationId,omitempty"`
	Token         string `json:"token,omitempty"`
}

type notifyTelegramChatsInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    notifyTelegramChatsBody
}

type notifyTelegramChatsOutput struct {
	Body struct {
		BotUsername string                       `json:"botUsername,omitempty"`
		Chats       []notifications.TelegramChat `json:"chats"`
		Error       string                       `json:"error,omitempty"`
	}
}

// handleNotifyTelegramChats runs a read-only getMe/getUpdates probe with
// either an unsaved form token or a saved destination's bot token. The token
// is never returned, logged or included in error details. Telegram failures
// are reported as sanitized categories in Body.Error so the UI can explain
// token, webhook and network problems without exposing upstream text.
func (s *Server) handleNotifyTelegramChats(ctx context.Context, in *notifyTelegramChatsInput) (*notifyTelegramChatsOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if core.Notify == nil || core.Store == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "notifications are unavailable")
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	token := strings.TrimSpace(in.Body.Token)
	destID := strings.TrimSpace(in.Body.DestinationID)
	if token == "" {
		if destID == "" {
			return nil, ValidationError([]domain.FieldError{{Field: "destinationId", Message: "destinationId or token is required"}})
		}
		dest, err := core.Store.Destinations().GetDestination(ctx, destID)
		if err != nil {
			return nil, MapError(err)
		}
		if strings.TrimSpace(dest.Kind) != notifications.KindTelegram {
			return nil, ValidationError([]domain.FieldError{{Field: "destinationId", Message: "destination is not a Telegram destination"}})
		}
		sec, err := notifyOpenDestinationSecret(core, dest)
		if err != nil {
			return nil, APIError(http.StatusInternalServerError, "internal_error", "stored secret is unavailable")
		}
		token = strings.TrimSpace(sec.Token)
	} else {
		if len(token) > notifySecretMaxBytes || notifyHasControl(token) || !utf8.ValidString(token) {
			return nil, ValidationError([]domain.FieldError{{Field: "token", Message: "token must be a valid Telegram bot token"}})
		}
		if destID != "" {
			dest, err := core.Store.Destinations().GetDestination(ctx, destID)
			if err != nil {
				return nil, MapError(err)
			}
			if strings.TrimSpace(dest.Kind) != notifications.KindTelegram {
				return nil, ValidationError([]domain.FieldError{{Field: "destinationId", Message: "destination is not a Telegram destination"}})
			}
		}
	}
	out := &notifyTelegramChatsOutput{}
	res, probeErr := core.Notify.InspectTelegramChats(ctx, token)
	out.Body.BotUsername = res.BotUsername
	out.Body.Chats = res.Chats
	if out.Body.Chats == nil {
		out.Body.Chats = []notifications.TelegramChat{}
	}
	if probeErr != nil {
		out.Body.Error = notifications.TelegramProbeCode(probeErr)
	}
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "notifications-telegram-chats",
			Method:      http.MethodPost,
			Path:        "/api/notifications/telegram/chats",
			Summary:     "List Telegram chats from recent bot updates (fresh auth required)",
			Tags:        []string{"notifications"},
			Errors:      []int{400, 401, 403, 404, 409, 422, 503},
		}), s.handleNotifyTelegramChats)
	})
}
