package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

// TelegramMutationRequest is the narrow mutation submission shape accepted from
// a Telegram inline action callback.
type TelegramMutationRequest struct {
	RequestID string
	IDs       []string
	Op        string
}

// TelegramMutationResult is one accepted or rejected message mutation.
type TelegramMutationResult struct {
	ID          string
	Status      string
	Error       string
	Unsupported bool
}

// TelegramMutationOutput is the result of one Telegram mutation submission.
type TelegramMutationOutput struct {
	Results []TelegramMutationResult
}

const (
	telegramActionPrefix   = "a:"
	telegramActionTTL      = 30 * 24 * time.Hour
	maxTelegramCallbackLen = 64
)

// telegramActionOps maps callback action keys to durable mutation operations.
var telegramActionOps = map[string]string{
	"read":    "read",
	"star":    "flag",
	"archive": "archive",
	"junk":    "junk",
	"delete":  "trash",
}

func isPrivateTelegramChat(chatID string) bool {
	id, err := strconv.ParseInt(strings.TrimSpace(chatID), 10, 64)
	return err == nil && id > 0
}

func telegramActionData(token, action string) string {
	return telegramActionPrefix + token + ":" + action
}

func parseTelegramActionData(data string) (token, action string, ok bool) {
	if len(data) == 0 || len(data) > maxTelegramCallbackLen || !strings.HasPrefix(data, telegramActionPrefix) {
		return "", "", false
	}
	parts := strings.Split(data, ":")
	if len(parts) != 3 || parts[0] != "a" || parts[1] == "" {
		return "", "", false
	}
	if _, exists := telegramActionOps[parts[2]]; !exists {
		return "", "", false
	}
	return parts[1], parts[2], true
}

func (e *Engine) telegramLocale(ctx context.Context, mailboxID string) string {
	if e != nil && e.settings != nil {
		if value, err := e.settings.String(ctx, mailboxID, settings.KeyLanguage); err == nil {
			return normalizeTelegramLocale(value)
		}
	}
	return telegramDefaultLocale
}

func (e *Engine) telegramActionRepo() domain.TelegramActionRepo {
	if e == nil || e.store == nil {
		return nil
	}
	if st, ok := e.store.(domain.TelegramInteractionStore); ok {
		return st.TelegramActions()
	}
	return nil
}

func (e *Engine) telegramPollerRepo() domain.TelegramPollerRepo {
	if e == nil || e.store == nil {
		return nil
	}
	if st, ok := e.store.(domain.TelegramInteractionStore); ok {
		return st.TelegramPollers()
	}
	return nil
}

// createTelegramAction persists one opaque action token bound to a delivered
// Telegram notification and returns its raw value for callback_data.
func (e *Engine) createTelegramAction(ctx context.Context, job *domain.NotificationJob, dest *domain.Destination, now time.Time) (string, error) {
	repo := e.telegramActionRepo()
	if repo == nil {
		return "", errors.New("telegram action store unavailable")
	}
	if job == nil || dest == nil || strings.TrimSpace(job.MailboxID) == "" ||
		strings.TrimSpace(job.MessageID) == "" || !isPrivateTelegramChat(dest.ChatID) {
		return "", errors.New("telegram action target invalid")
	}
	raw := domain.RandomToken(16)
	action := &domain.TelegramAction{
		TokenHash:     HashLinkToken(raw),
		DestinationID: dest.ID,
		ChatID:        strings.TrimSpace(dest.ChatID),
		MailboxID:     job.MailboxID,
		MessageID:     job.MessageID,
		CreatedAt:     now.UTC(),
		ExpiresAt:     now.UTC().Add(telegramActionTTL),
	}
	if err := repo.CreateTelegramAction(ctx, action); err != nil {
		return "", err
	}
	return raw, nil
}

func telegramMutationRequestID(callbackID string) string {
	return "tg:" + HashLinkToken(callbackID)
}

// handleTelegramCallback validates one inline action callback and enqueues the
// matching durable mutation. Every recognized callback is answered so the
// Telegram client stops its loading spinner.
func (e *Engine) handleTelegramCallback(ctx context.Context, botToken string, query *telegramCallbackQuery) {
	if query == nil || strings.TrimSpace(query.ID) == "" {
		return
	}
	locale := e.telegramLocale(ctx, "")
	answer := func(key string, params map[string]string) {
		text := telegramFormatMessage(locale, key, params)
		e.answerTelegramCallback(ctx, botToken, query.ID, text)
	}

	rawToken, actionKey, ok := parseTelegramActionData(query.Data)
	if !ok {
		answer("invalidAction", nil)
		return
	}
	repo := e.telegramActionRepo()
	if repo == nil {
		answer("queueFailed", nil)
		return
	}
	action, err := repo.GetTelegramAction(ctx, HashLinkToken(rawToken))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			answer("expired", nil)
		} else {
			answer("queueFailed", nil)
		}
		return
	}
	locale = e.telegramLocale(ctx, action.MailboxID)
	if e.clock().After(action.ExpiresAt) {
		answer("expired", nil)
		return
	}
	mutOp, ok := telegramActionOps[actionKey]
	if !ok {
		answer("invalidAction", nil)
		return
	}
	if query.Message == nil || query.From.ID == 0 || query.From.IsBot {
		answer("denied", nil)
		return
	}
	if query.Message.Chat.Type != "" && query.Message.Chat.Type != "private" {
		answer("denied", nil)
		return
	}
	dest, err := e.store.Destinations().GetDestination(ctx, action.DestinationID)
	if err != nil || dest == nil || strings.TrimSpace(dest.Kind) != KindTelegram || !dest.Enabled {
		answer("denied", nil)
		return
	}
	chatID := strings.TrimSpace(dest.ChatID)
	if !isPrivateTelegramChat(chatID) || strings.TrimSpace(action.ChatID) != chatID ||
		formatTelegramID(query.Message.Chat.ID) != chatID ||
		formatTelegramID(query.From.ID) != chatID {
		answer("denied", nil)
		return
	}
	if e.enqueueMutation == nil {
		answer("queueFailed", nil)
		return
	}
	out, err := e.enqueueMutation(ctx, TelegramMutationRequest{
		RequestID: telegramMutationRequestID(query.ID),
		IDs:       []string{action.MessageID},
		Op:        mutOp,
	})
	if err != nil {
		var ve *domain.ValidationError
		if errors.As(err, &ve) {
			answer("invalidAction", nil)
		} else {
			answer("queueFailed", nil)
		}
		return
	}
	if out == nil || len(out.Results) == 0 {
		answer("queueFailed", nil)
		return
	}
	result := out.Results[0]
	if result.Status == "queued" {
		answer("queued", map[string]string{"action": telegramActionLabel(locale, actionKey)})
		return
	}
	switch result.Error {
	case "reauthorization_required":
		answer("reauthRequired", nil)
	case "mailbox_not_found":
		answer("mailboxNotFound", nil)
	case "unsupported":
		answer("unsupported", nil)
	case "invalid_message_id", "invalid_folder", "invalid_request":
		answer("invalidAction", nil)
	default:
		answer("queueFailed", nil)
	}
}

func (e *Engine) answerTelegramCallback(ctx context.Context, botToken, callbackID, text string) {
	botToken = strings.TrimSpace(botToken)
	callbackID = strings.TrimSpace(callbackID)
	if !ValidTelegramToken(botToken) || callbackID == "" {
		return
	}
	text = truncateRunes(text, 200)
	raw, err := json.Marshal(map[string]string{
		"callback_query_id": callbackID,
		"text":              text,
	})
	if err != nil {
		return
	}
	_ = e.doHTTP(ctx, KindTelegram, func(attemptCtx context.Context) (*http.Request, error) {
		endpoint := telegramAPIBase + "/bot" + botToken + "/answerCallbackQuery"
		req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, endpoint, strings.NewReader(string(raw)))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
}
