package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"mail/internal/domain"
)

const (
	telegramPollTimeout       = 25
	telegramPollClientTimeout = 35 * time.Second
	telegramPollBodyLimit     = 4 << 20 // 4 MiB
	telegramPollReconcileTick = 15 * time.Second
	telegramPollerMaxChats    = 20
)

type telegramCallbackMessage struct {
	MessageID       int64        `json:"message_id"`
	MessageThreadID int64        `json:"message_thread_id"`
	IsTopicMessage  bool         `json:"is_topic_message"`
	Chat            telegramChat `json:"chat"`
}

type telegramCallbackQuery struct {
	ID           string                   `json:"id"`
	From         telegramUser             `json:"from"`
	Message      *telegramCallbackMessage `json:"message"`
	ChatInstance string                   `json:"chat_instance"`
	Data         string                   `json:"data"`
}

// WakeTelegramActions nudges the Telegram poller supervisor to reconcile
// active bot tokens without blocking.
func (e *Engine) WakeTelegramActions() {
	if e == nil || e.wakeTelegram == nil {
		return
	}
	select {
	case e.wakeTelegram <- struct{}{}:
	default:
	}
}

func (e *Engine) telegramPaused() bool {
	return e != nil && e.paused != nil && e.paused()
}

// RunTelegramActions supervises one long-poll loop per active Telegram bot
// token until ctx is canceled. It never registers a webhook or opens an
// inbound listener.
func (e *Engine) RunTelegramActions(ctx context.Context) {
	if e == nil || ctx == nil {
		return
	}
	var wg sync.WaitGroup
	active := map[string]context.CancelFunc{}
	stopAll := func() {
		for hash, cancel := range active {
			cancel()
			delete(active, hash)
		}
		wg.Wait()
	}
	defer stopAll()

	reconcile := func() {
		tokens, err := e.activeTelegramTokens(ctx)
		if err != nil {
			return
		}
		for hash, token := range tokens {
			if _, running := active[hash]; running {
				continue
			}
			pctx, cancel := context.WithCancel(ctx)
			active[hash] = cancel
			wg.Add(1)
			go func(tokenHash, botToken string, runCtx context.Context) {
				defer wg.Done()
				e.runTelegramPoller(runCtx, tokenHash, botToken)
			}(hash, token, pctx)
		}
		for hash, cancel := range active {
			if _, stillActive := tokens[hash]; !stillActive {
				cancel()
				delete(active, hash)
			}
		}
	}

	reconcile()
	ticker := time.NewTicker(telegramPollReconcileTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reconcile()
		case <-e.wakeTelegram:
			reconcile()
		}
	}
}

func (e *Engine) activeTelegramTokens(ctx context.Context) (map[string]string, error) {
	destinations, err := e.store.Destinations().ListDestinations(ctx)
	if err != nil {
		return nil, err
	}
	tokens := map[string]string{}
	for i := range destinations {
		dest := &destinations[i]
		if !dest.Enabled || strings.TrimSpace(dest.Kind) != KindTelegram {
			continue
		}
		secret, err := e.loadSecret(dest)
		if err != nil || secret == nil || !ValidTelegramToken(secret.Token) {
			continue
		}
		token := strings.TrimSpace(secret.Token)
		tokens[HashLinkToken(token)] = token
	}
	return tokens, nil
}

func (e *Engine) runTelegramPoller(ctx context.Context, tokenHash, botToken string) {
	repo := e.telegramPollerRepo()
	if repo == nil {
		return
	}
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		if e.telegramPaused() {
			if !sleepTelegramPoller(ctx, 500*time.Millisecond) {
				return
			}
			continue
		}
		state, err := repo.GetTelegramPoller(ctx, tokenHash)
		if err != nil {
			if !errors.Is(err, domain.ErrNotFound) {
				if !sleepTelegramPoller(ctx, backoff) {
					return
				}
				backoff = nextTelegramPollerBackoff(backoff, 60*time.Second)
				continue
			}
			state = &domain.TelegramPollerState{TokenHash: tokenHash, Chats: []domain.TelegramPollerChat{}}
		}
		if state.Chats == nil {
			state.Chats = []domain.TelegramPollerChat{}
		}
		started := time.Now()
		updates, perr := e.telegramGetUpdates(ctx, botToken, state.NextUpdateID)
		if perr != nil {
			if ctx.Err() != nil {
				return
			}
			category := TelegramProbeCode(perr)
			var pe *telegramProbeError
			_ = errors.As(perr, &pe)
			state.LastError = category
			state.UpdatedAt = e.clock()
			_ = repo.SaveTelegramPoller(ctx, state)
			delay := telegramPollerErrorDelay(category, pe, backoff)
			if !sleepTelegramPoller(ctx, delay) {
				return
			}
			if category == "timeout" || category == "network_error" || category == "telegram_error" {
				backoff = nextTelegramPollerBackoff(backoff, 60*time.Second)
			}
			continue
		}
		backoff = time.Second
		changed := e.applyTelegramUpdates(ctx, botToken, state, updates)
		if state.LastError != "" {
			state.LastError = ""
			changed = true
		}
		if changed {
			state.UpdatedAt = e.clock()
			_ = repo.SaveTelegramPoller(ctx, state)
		}
		if len(updates) == 0 && time.Since(started) < time.Second {
			// Guard against a server that returns empty results immediately.
			if !sleepTelegramPoller(ctx, 250*time.Millisecond) {
				return
			}
		}
	}
}

func nextTelegramPollerBackoff(current, max time.Duration) time.Duration {
	if current <= 0 {
		return time.Second
	}
	next := current * 2
	if next > max {
		return max
	}
	return next
}

func telegramPollerErrorDelay(category string, pe *telegramProbeError, current time.Duration) time.Duration {
	switch category {
	case "token_invalid":
		return 10 * time.Minute
	case "webhook_conflict":
		return time.Minute
	case "rate_limited":
		if pe != nil && pe.retryAfter > 0 {
			if pe.retryAfter > time.Hour {
				return time.Hour
			}
			if pe.retryAfter < time.Second {
				return time.Second
			}
			return pe.retryAfter
		}
		if current < 5*time.Second {
			return 5 * time.Second
		}
		return current
	default:
		if current < time.Second {
			return time.Second
		}
		return current
	}
}

func sleepTelegramPoller(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (e *Engine) telegramGetUpdates(ctx context.Context, token string, nextUpdateID int64) ([]telegramUpdate, error) {
	if e.clientFor == nil {
		return nil, &telegramProbeError{code: "telegram_unavailable"}
	}
	client := e.clientFor(KindTelegram, telegramPollClientTimeout)
	if client == nil {
		return nil, &telegramProbeError{code: "telegram_unavailable"}
	}
	query := url.Values{}
	query.Set("timeout", strconv.Itoa(telegramPollTimeout))
	query.Set("limit", "100")
	query.Set("allowed_updates", `["callback_query","message","my_chat_member"]`)
	if nextUpdateID > 0 {
		query.Set("offset", strconv.FormatInt(nextUpdateID, 10))
	}
	endpoint := telegramAPIBase + "/bot" + strings.TrimSpace(token) + "/getUpdates?" + query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, &telegramProbeError{code: "telegram_unavailable"}
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if isTimeoutError(err) {
			return nil, &telegramProbeError{code: "timeout"}
		}
		return nil, &telegramProbeError{code: "network_error"}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, telegramPollBodyLimit))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &telegramProbeError{code: "network_error"}
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusNotFound:
		return nil, &telegramProbeError{code: "token_invalid"}
	case http.StatusConflict:
		return nil, &telegramProbeError{code: "webhook_conflict"}
	case http.StatusTooManyRequests:
		var env telegramAPIResponse
		_ = json.Unmarshal(raw, &env)
		var retryAfter time.Duration
		if env.Parameters != nil && env.Parameters.RetryAfter > 0 {
			retryAfter = time.Duration(env.Parameters.RetryAfter) * time.Second
		}
		return nil, &telegramProbeError{code: "rate_limited", retryAfter: retryAfter}
	}
	var envelope telegramAPIResponse
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, &telegramProbeError{code: "telegram_error"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !envelope.OK {
		return nil, &telegramProbeError{code: "telegram_error"}
	}
	var updates []telegramUpdate
	if len(envelope.Result) > 0 && string(envelope.Result) != "null" {
		if err := json.Unmarshal(envelope.Result, &updates); err != nil {
			return nil, &telegramProbeError{code: "telegram_error"}
		}
	}
	return updates, nil
}

func (e *Engine) applyTelegramUpdates(ctx context.Context, botToken string, state *domain.TelegramPollerState, updates []telegramUpdate) bool {
	if state == nil {
		return false
	}
	changed := false
	for i := range updates {
		update := &updates[i]
		if update.UpdateID >= state.NextUpdateID {
			state.NextUpdateID = update.UpdateID + 1
			changed = true
		}
		if update.CallbackQuery != nil {
			e.handleTelegramCallback(ctx, botToken, update.CallbackQuery)
			continue
		}
		if update.Message != nil {
			if chat, ok := telegramPollerChatFromMessage(update.Message); ok {
				if upsertTelegramPollerChat(state, chat) {
					changed = true
				}
			}
			continue
		}
		if update.MyChatMember != nil {
			if chat, ok := telegramPollerChatFromChat(update.MyChatMember.Chat, 0); ok {
				if upsertTelegramPollerChat(state, chat) {
					changed = true
				}
			}
		}
	}
	return changed
}

func telegramPollerChatFromMessage(msg *telegramMessage) (domain.TelegramPollerChat, bool) {
	if msg == nil {
		return domain.TelegramPollerChat{}, false
	}
	threadID := int64(0)
	if msg.IsTopicMessage && msg.MessageThreadID > 0 {
		threadID = msg.MessageThreadID
	}
	return telegramPollerChatFromChat(msg.Chat, threadID)
}

func telegramPollerChatFromChat(chat telegramChat, threadID int64) (domain.TelegramPollerChat, bool) {
	if chat.ID == 0 {
		return domain.TelegramPollerChat{}, false
	}
	return domain.TelegramPollerChat{
		ID:              formatTelegramID(chat.ID),
		Type:            strings.TrimSpace(chat.Type),
		Title:           telegramChatTitle(chat),
		Username:        strings.TrimSpace(chat.Username),
		MessageThreadID: threadID,
	}, true
}

func upsertTelegramPollerChat(state *domain.TelegramPollerState, chat domain.TelegramPollerChat) bool {
	if state == nil || chat.ID == "" {
		return false
	}
	key := chat.ID + ":" + strconv.FormatInt(chat.MessageThreadID, 10)
	chats := make([]domain.TelegramPollerChat, 0, len(state.Chats)+1)
	chats = append(chats, chat)
	for _, existing := range state.Chats {
		if existing.ID+":"+strconv.FormatInt(existing.MessageThreadID, 10) == key {
			continue
		}
		chats = append(chats, existing)
		if len(chats) >= telegramPollerMaxChats {
			break
		}
	}
	state.Chats = chats
	return true
}
