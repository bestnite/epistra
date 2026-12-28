package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"mail/internal/domain"
)

// Telegram destination constants.
const (
	FormatHTML  = "html"
	FormatPlain = "plain"

	telegramAPIBase        = "https://api.telegram.org"
	telegramProbeBodyLimit = 1 << 20 // 1 MiB
)

var (
	telegramTokenRe  = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{10,200}$`)
	telegramChatIDRe = regexp.MustCompile(`^-?[0-9]{1,20}$`)
)

// normaliseTelegramFormat returns the effective Telegram message format.
func normaliseTelegramFormat(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case FormatPlain:
		return FormatPlain
	default:
		return FormatHTML
	}
}

func validTelegramFormat(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", FormatHTML, FormatPlain:
		return true
	}
	return false
}

// ValidTelegramToken reports whether token has the shape of a Telegram bot
// token ("<digits>:<secret>").
func ValidTelegramToken(token string) bool {
	return telegramTokenRe.MatchString(strings.TrimSpace(token))
}

func validTelegramChatID(chatID string) bool {
	return telegramChatIDRe.MatchString(strings.TrimSpace(chatID))
}

func escapeTelegramText(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}

// telegramText renders the complete message text (and parse mode) for one
// Telegram notification. HTML mode keeps only the server-rebuilt excerpt
// markup from fields["body_excerpt_html"]; every other field is escaped plain
// text and the title template is never parsed as markup. Notification copy is
// localized from the effective interface language.
func telegramText(dest *domain.Destination, opt deliveryOptions, fields map[string]string, isTest bool) (string, string) {
	format := normaliseTelegramFormat(dest.Format)
	locale := normalizeTelegramLocale(opt.locale)
	if isTest {
		title := telegramPhrase(locale, "testTitle")
		body := telegramPhrase(locale, "testBody")
		if format == FormatPlain {
			return title + "\n\n" + body, ""
		}
		return "<b>" + escapeTelegramText(title) + "</b>\n\n" + escapeTelegramText(body), "HTML"
	}
	title := renderTelegramTitle(opt.eventType, opt.level, opt.titleFormat, fields, locale)
	details := make([]string, 0, 2)
	if opt.eventType == EventTypeMailboxAuthFailed {
		// The event title already names a permitted mailbox label; the body
		// carries the actionable text without any mail fields.
	} else if canonicalPrivacy(opt.level) == PrivacyFull {
		if v := fields["from"]; v != "" {
			details = append(details, truncateRunes(telegramPhrase(locale, "fromLabel")+": "+sanitizeText(v), 512))
		}
		if v := fields["to"]; v != "" {
			details = append(details, truncateRunes(telegramPhrase(locale, "toLabel")+": "+sanitizeText(v), 512))
		}
	} else {
		if v := fields["from"]; v != "" {
			details = append(details, truncateRunes(telegramPhrase(locale, "fromLabel")+": "+sanitizeText(v), 512))
		}
		if v := fields["subject"]; v != "" {
			details = append(details, truncateRunes(telegramPhrase(locale, "subjectLabel")+": "+sanitizeText(v), 512))
		}
	}
	if opt.eventType == EventTypeMailboxAuthFailed {
		authBody := telegramAuthFailureBody(fields, locale)
		if format == FormatPlain {
			return truncateRunes(title+"\n\n"+authBody, 4000), ""
		}
		return "<b>" + escapeTelegramText(truncateRunes(title, 200)) + "</b>\n\n" +
			escapeTelegramText(authBody), "HTML"
	}
	if format == FormatPlain {
		parts := []string{title}
		if len(details) > 0 {
			parts = append(parts, strings.Join(details, "\n"))
		}
		if excerpt := strings.TrimSpace(sanitizeText(fields["body_excerpt"])); excerpt != "" {
			parts = append(parts, excerpt)
		}
		return truncateRunes(strings.Join(parts, "\n\n"), 4000), ""
	}

	var b strings.Builder
	b.WriteString("<b>")
	b.WriteString(escapeTelegramText(truncateRunes(title, 200)))
	b.WriteString("</b>")
	if len(details) > 0 {
		b.WriteString("\n\n")
		for i, line := range details {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(escapeTelegramText(line))
		}
	}
	excerpt := fields["body_excerpt_html"]
	if excerpt == "" {
		if plain := strings.TrimSpace(sanitizeText(fields["body_excerpt"])); plain != "" {
			excerpt = escapeTelegramText(truncateRunes(plain, maxTelegramBodyExcerptRunes))
		}
	}
	if excerpt != "" {
		b.WriteString("\n\n")
		b.WriteString(excerpt)
	}
	return b.String(), "HTML"
}

type telegramLinkPreviewOptions struct {
	IsDisabled bool `json:"is_disabled"`
}

type telegramInlineKeyboardButton struct {
	Text         string `json:"text"`
	URL          string `json:"url,omitempty"`
	CallbackData string `json:"callback_data,omitempty"`
}

type telegramReplyMarkup struct {
	InlineKeyboard [][]telegramInlineKeyboardButton `json:"inline_keyboard"`
}

type telegramSendMessage struct {
	ChatID              string                      `json:"chat_id"`
	MessageThreadID     int64                       `json:"message_thread_id,omitempty"`
	Text                string                      `json:"text"`
	ParseMode           string                      `json:"parse_mode,omitempty"`
	DisableNotification bool                        `json:"disable_notification,omitempty"`
	LinkPreviewOptions  *telegramLinkPreviewOptions `json:"link_preview_options,omitempty"`
	ReplyMarkup         *telegramReplyMarkup        `json:"reply_markup,omitempty"`
}

// buildTelegramRequest builds the fixed-endpoint Telegram sendMessage request.
// The token comes only from the encrypted destination secret.
func buildTelegramRequest(ctx context.Context, dest *domain.Destination, secret *domain.DestinationSecret, fields map[string]string, deepURL string, isTest bool, opt deliveryOptions) (*http.Request, error) {
	if secret == nil || !ValidTelegramToken(secret.Token) {
		return nil, errors.New("telegram token missing")
	}
	if dest == nil || !validTelegramChatID(dest.ChatID) {
		return nil, errors.New("telegram chat id missing")
	}
	text, parseMode := telegramText(dest, opt, fields, isTest)
	payload := telegramSendMessage{
		ChatID:              strings.TrimSpace(dest.ChatID),
		MessageThreadID:     dest.MessageThreadID,
		Text:                text,
		ParseMode:           parseMode,
		DisableNotification: dest.Silent,
		LinkPreviewOptions:  &telegramLinkPreviewOptions{IsDisabled: true},
	}
	keyboard := make([][]telegramInlineKeyboardButton, 0, 3)
	locale := normalizeTelegramLocale(opt.locale)
	if !isTest && opt.clickLink && deepURL != "" {
		keyboard = append(keyboard, []telegramInlineKeyboardButton{{
			Text: telegramPhrase(locale, "openMessage"), URL: deepURL,
		}})
	}
	if !isTest && opt.eventType == EventTypeNewMail && opt.actionToken != "" && isPrivateTelegramChat(dest.ChatID) {
		actionButton := func(action string) telegramInlineKeyboardButton {
			return telegramInlineKeyboardButton{
				Text:         telegramActionLabel(locale, action),
				CallbackData: telegramActionData(opt.actionToken, action),
			}
		}
		keyboard = append(keyboard,
			[]telegramInlineKeyboardButton{actionButton("read"), actionButton("star"), actionButton("archive")},
			[]telegramInlineKeyboardButton{actionButton("junk"), actionButton("delete")},
		)
	}
	if len(keyboard) > 0 {
		payload.ReplyMarkup = &telegramReplyMarkup{InlineKeyboard: keyboard}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	endpoint := telegramAPIBase + "/bot" + strings.TrimSpace(secret.Token) + "/sendMessage"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(raw)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// telegramProbeError is a sanitized Telegram Bot API probe failure category.
type telegramProbeError struct {
	code       string
	retryAfter time.Duration
}

func (e *telegramProbeError) Error() string { return e.code }

// TelegramProbeCode returns the sanitized failure category for an
// InspectTelegramChats error.
func TelegramProbeCode(err error) string {
	var pe *telegramProbeError
	if errors.As(err, &pe) {
		return pe.code
	}
	return "telegram_unavailable"
}

// TelegramChat is one candidate chat discovered from recent bot updates.
type TelegramChat struct {
	ID              string `json:"id"`
	Type            string `json:"type"`
	Title           string `json:"title,omitempty"`
	Username        string `json:"username,omitempty"`
	MessageThreadID int64  `json:"messageThreadId,omitempty"`
}

// TelegramChatsResult is the sanitized result of a getMe/getUpdates probe.
type TelegramChatsResult struct {
	BotUsername string         `json:"botUsername,omitempty"`
	Chats       []TelegramChat `json:"chats"`
	Error       string         `json:"error,omitempty"`
}

type telegramUser struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

type telegramChat struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

type telegramMessage struct {
	Chat            telegramChat `json:"chat"`
	MessageThreadID int64        `json:"message_thread_id"`
	IsTopicMessage  bool         `json:"is_topic_message"`
}

type telegramChatMemberUpdated struct {
	Chat telegramChat `json:"chat"`
}

type telegramUpdate struct {
	UpdateID      int64                      `json:"update_id"`
	Message       *telegramMessage           `json:"message"`
	MyChatMember  *telegramChatMemberUpdated `json:"my_chat_member"`
	CallbackQuery *telegramCallbackQuery     `json:"callback_query"`
}

type telegramAPIResponse struct {
	OK         bool            `json:"ok"`
	Result     json.RawMessage `json:"result"`
	ErrorCode  int             `json:"error_code"`
	Parameters *struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

func (e *Engine) telegramClient(ctx context.Context) (*http.Client, time.Duration, error) {
	if e.clientFor == nil {
		return nil, 0, &telegramProbeError{code: "telegram_unavailable"}
	}
	timeout := e.requestTimeout(ctx)
	client := e.clientFor(KindTelegram, timeout)
	if client == nil {
		return nil, 0, &telegramProbeError{code: "telegram_unavailable"}
	}
	return client, timeout, nil
}

// telegramProbeCall performs one bounded Telegram Bot API GET request and
// decodes its JSON envelope. It never includes the request URL or token in
// returned errors.
func (e *Engine) telegramProbeCall(ctx context.Context, method, token string, query url.Values) (*telegramAPIResponse, error) {
	client, timeout, err := e.telegramClient(ctx)
	if err != nil {
		return nil, err
	}
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	endpoint := telegramAPIBase + "/bot" + token + "/" + method
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, &telegramProbeError{code: "telegram_unavailable"}
	}
	resp, err := client.Do(req)
	if err != nil {
		if isTimeoutError(err) || errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
			return nil, &telegramProbeError{code: "timeout"}
		}
		return nil, &telegramProbeError{code: "network_error"}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, telegramProbeBodyLimit))
	if err != nil {
		return nil, &telegramProbeError{code: "network_error"}
	}
	var out telegramAPIResponse
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound {
		return nil, &telegramProbeError{code: "token_invalid"}
	}
	if resp.StatusCode == http.StatusConflict {
		return nil, &telegramProbeError{code: "webhook_conflict"}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &telegramProbeError{code: "rate_limited"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !out.OK {
		return nil, &telegramProbeError{code: "telegram_error"}
	}
	return &out, nil
}

func telegramChatTitle(chat telegramChat) string {
	if title := strings.TrimSpace(chat.Title); title != "" {
		return title
	}
	name := strings.TrimSpace(strings.TrimSpace(chat.FirstName) + " " + strings.TrimSpace(chat.LastName))
	switch {
	case name != "" && chat.Username != "":
		return name + " (@" + chat.Username + ")"
	case name != "":
		return name
	case chat.Username != "":
		return "@" + chat.Username
	}
	return ""
}

// InspectTelegramChats validates a bot token with getMe and lists candidate
// chats. When the update poller already owns this token, the cached recent
// chats are returned instead of calling getUpdates concurrently; an unsaved
// token still uses the read-only getUpdates probe without confirming updates.
func (e *Engine) InspectTelegramChats(ctx context.Context, token string) (TelegramChatsResult, error) {
	token = strings.TrimSpace(token)
	if !ValidTelegramToken(token) {
		return TelegramChatsResult{Chats: []TelegramChat{}}, &telegramProbeError{code: "token_invalid"}
	}
	me, err := e.telegramProbeCall(ctx, "getMe", token, nil)
	if err != nil {
		return TelegramChatsResult{Chats: []TelegramChat{}}, err
	}
	var user telegramUser
	if err := json.Unmarshal(me.Result, &user); err != nil || !user.IsBot {
		return TelegramChatsResult{Chats: []TelegramChat{}}, &telegramProbeError{code: "telegram_error"}
	}
	out := TelegramChatsResult{BotUsername: strings.TrimSpace(user.Username), Chats: []TelegramChat{}}
	if repo := e.telegramPollerRepo(); repo != nil {
		if state, err := repo.GetTelegramPoller(ctx, HashLinkToken(token)); err == nil && state != nil {
			if state.LastError == "webhook_conflict" {
				return out, &telegramProbeError{code: "webhook_conflict"}
			}
			for _, chat := range state.Chats {
				out.Chats = append(out.Chats, TelegramChat{
					ID:              chat.ID,
					Type:            chat.Type,
					Title:           chat.Title,
					Username:        chat.Username,
					MessageThreadID: chat.MessageThreadID,
				})
			}
			return out, nil
		}
	}
	query := url.Values{}
	query.Set("timeout", "0")
	query.Set("limit", "20")
	query.Set("allowed_updates", `["message","my_chat_member"]`)
	updatesResp, err := e.telegramProbeCall(ctx, "getUpdates", token, query)
	if err != nil {
		return out, err
	}
	var updates []telegramUpdate
	if err := json.Unmarshal(updatesResp.Result, &updates); err != nil {
		return out, &telegramProbeError{code: "telegram_error"}
	}
	seen := map[string]bool{}
	// getUpdates is oldest first; walk backwards so the most recent chats come
	// first and win de-duplication.
	for i := len(updates) - 1; i >= 0; i-- {
		up := &updates[i]
		var chat *telegramChat
		threadID := int64(0)
		switch {
		case up.Message != nil:
			chat = &up.Message.Chat
			if up.Message.IsTopicMessage && up.Message.MessageThreadID > 0 {
				threadID = up.Message.MessageThreadID
			}
		case up.MyChatMember != nil:
			chat = &up.MyChatMember.Chat
		}
		if chat == nil || chat.ID == 0 {
			continue
		}
		key := chatTypeKey(chat.ID, threadID)
		if seen[key] {
			continue
		}
		seen[key] = true
		out.Chats = append(out.Chats, TelegramChat{
			ID:              formatTelegramID(chat.ID),
			Type:            strings.TrimSpace(chat.Type),
			Title:           telegramChatTitle(*chat),
			Username:        strings.TrimSpace(chat.Username),
			MessageThreadID: threadID,
		})
		if len(out.Chats) >= 20 {
			break
		}
	}
	return out, nil
}

func chatTypeKey(id, threadID int64) string {
	return strconv.FormatInt(id, 10) + ":" + strconv.FormatInt(threadID, 10)
}

func formatTelegramID(id int64) string {
	return strconv.FormatInt(id, 10)
}
