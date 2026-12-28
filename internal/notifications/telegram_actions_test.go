package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

const testTelegramToken = "123456:ABCdefGHIJKLMNOPQRSTUVWXYZ_012345"

func decodeTelegramPayload(t *testing.T, req *http.Request) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode request body %q: %v", raw, err)
	}
	return payload
}

func TestTelegramActionButtonsAndLocalization(t *testing.T) {
	dest := &domain.Destination{
		ID: "tg", Kind: KindTelegram, Enabled: true, PrivacyMax: PrivacyFull,
		ChatID: "42", Format: FormatHTML, ClickLink: true,
	}
	secret := &domain.DestinationSecret{Token: testTelegramToken}
	fields := map[string]string{"from": "Alice <alice@example.org>", "subject": "Report"}
	opt := deliveryOptions{
		level: PrivacyFull, clickLink: true, eventType: EventTypeNewMail,
		locale: "en", actionToken: "tok_abcdefghijklmnopqrstuv",
	}
	req, err := buildTelegramRequest(context.Background(), dest, secret, fields, "https://mail.example.test/open/tok", false, opt)
	if err != nil {
		t.Fatalf("buildTelegramRequest: %v", err)
	}
	payload := decodeTelegramPayload(t, req)
	markup, _ := payload["reply_markup"].(map[string]any)
	rows, _ := markup["inline_keyboard"].([]any)
	if len(rows) != 3 {
		t.Fatalf("keyboard rows = %#v", rows)
	}
	firstRow, _ := rows[0].([]any)
	if len(firstRow) != 1 {
		t.Fatalf("open row = %#v", firstRow)
	}
	openBtn, _ := firstRow[0].(map[string]any)
	if openBtn["text"] != "Open message" || openBtn["url"] != "https://mail.example.test/open/tok" || openBtn["callback_data"] != nil {
		t.Fatalf("open button = %#v", openBtn)
	}
	wantRows := [][]struct{ label, action string }{
		{{"Mark read", "read"}, {"Star", "star"}, {"Archive", "archive"}},
		{{"Junk", "junk"}, {"Delete", "delete"}},
	}
	for r := range wantRows {
		row, _ := rows[r+1].([]any)
		if len(row) != len(wantRows[r]) {
			t.Fatalf("row %d = %#v", r+1, row)
		}
		for c := range wantRows[r] {
			btn, _ := row[c].(map[string]any)
			wantData := telegramActionData(opt.actionToken, wantRows[r][c].action)
			if btn["text"] != wantRows[r][c].label || btn["callback_data"] != wantData || btn["url"] != nil {
				t.Fatalf("button %d/%d = %#v, want %s %s", r+1, c, btn, wantRows[r][c].label, wantData)
			}
			if len(wantData) > maxTelegramCallbackLen {
				t.Fatalf("callback_data too long: %d", len(wantData))
			}
		}
	}

	// Group chats, test notifications and auth failures never include actions.
	group := *dest
	group.ChatID = "-1001234567890"
	groupReq, err := buildTelegramRequest(context.Background(), &group, secret, fields, "", false, opt)
	if err != nil {
		t.Fatalf("group request: %v", err)
	}
	if payload := decodeTelegramPayload(t, groupReq); payload["reply_markup"] != nil {
		t.Fatalf("group chat got reply markup: %#v", payload["reply_markup"])
	}
	authOpt := opt
	authOpt.eventType = EventTypeMailboxAuthFailed
	authReq, err := buildTelegramRequest(context.Background(), dest, secret, fields, "", false, authOpt)
	if err != nil {
		t.Fatalf("auth request: %v", err)
	}
	if payload := decodeTelegramPayload(t, authReq); payload["reply_markup"] != nil {
		t.Fatalf("auth failure got reply markup: %#v", payload["reply_markup"])
	}
	testOpt := opt
	testReq, err := buildTelegramRequest(context.Background(), dest, secret, nil, "", true, testOpt)
	if err != nil {
		t.Fatalf("test request: %v", err)
	}
	if payload := decodeTelegramPayload(t, testReq); payload["reply_markup"] != nil {
		t.Fatalf("test notification got reply markup: %#v", payload["reply_markup"])
	}

	// Chinese locale localizes notification text, test text and buttons.
	zh := opt
	zh.locale = "zh-CN"
	zhFields := map[string]string{"from": "Alice <alice@example.org>"}
	zhReq, err := buildTelegramRequest(context.Background(), dest, secret, zhFields, "https://mail.example.test/open/tok", false, zh)
	if err != nil {
		t.Fatalf("zh request: %v", err)
	}
	zhPayload := decodeTelegramPayload(t, zhReq)
	zhText, _ := zhPayload["text"].(string)
	if !strings.Contains(zhText, "<b>新邮件</b>") || !strings.Contains(zhText, "发件人: Alice &lt;alice@example.org&gt;") {
		t.Fatalf("zh text = %q", zhText)
	}
	zhRows := zhPayload["reply_markup"].(map[string]any)["inline_keyboard"].([]any)
	if btn := zhRows[1].([]any)[0].(map[string]any); btn["text"] != "标记已读" {
		t.Fatalf("zh button = %#v", btn)
	}
	zhTestReq, err := buildTelegramRequest(context.Background(), dest, secret, nil, "", true, zh)
	if err != nil {
		t.Fatalf("zh test request: %v", err)
	}
	zhTestText, _ := decodeTelegramPayload(t, zhTestReq)["text"].(string)
	if zhTestText != "<b>测试通知</b>\n\n这是一条测试通知。" {
		t.Fatalf("zh test text = %q", zhTestText)
	}

	// Every supported locale must define every key.
	defaultPack := telegramLocaleCatalogs[telegramDefaultLocale]
	for locale := range telegramLocaleCatalogs {
		pack := telegramLocaleCatalogs[locale]
		for key := range defaultPack {
			if strings.TrimSpace(pack[key]) == "" {
				t.Errorf("locale %s missing translation %s", locale, key)
			}
		}
	}
	if normalizeTelegramLocale("unsupported") != telegramDefaultLocale {
		t.Fatal("unsupported locale did not fall back to default")
	}
}

func TestTelegramDeliveryCreatesScopedActionToken(t *testing.T) {
	var body map[string]any
	client := telegramTestClient(func(r *http.Request) (int, string) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		return 200, `{"ok":true,"result":{"message_id":1}}`
	})
	env := newTestEnv(t, func(string, time.Duration) *http.Client { return client })
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	env.settings.setGlobal(settings.KeyNotifyCatchUp, 24)
	mb := env.addMailbox("mb")
	dest := env.addDestination(&domain.Destination{
		ID: "tg", Kind: KindTelegram, Enabled: true, PrivacyMax: PrivacyFull,
		ChatID: "42", Format: FormatHTML, Silent: true,
	})
	env.addSecret(dest, domain.DestinationSecret{Token: testTelegramToken})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})
	now := env.clock.Now()
	msg := env.message("p1", "alice@example.org", "Hello", now)
	env.process(mb, msg, ArrivalOptions{Now: now})
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	job := env.jobs()[0]
	if job.Status != "sent" {
		t.Fatalf("job status = %q (%s)", job.Status, job.LastError)
	}
	rows, _ := body["reply_markup"].(map[string]any)["inline_keyboard"].([]any)
	if len(rows) != 3 {
		t.Fatalf("delivery keyboard rows = %#v", rows)
	}
	readBtn := rows[1].([]any)[0].(map[string]any)
	data, _ := readBtn["callback_data"].(string)
	token, action, ok := parseTelegramActionData(data)
	if !ok || action != "read" || token == "" {
		t.Fatalf("callback_data = %q (ok=%v action=%q)", data, ok, action)
	}
	actionRec, err := env.store.TelegramActions().GetTelegramAction(context.Background(), HashLinkToken(token))
	if err != nil {
		t.Fatalf("GetTelegramAction: %v", err)
	}
	if actionRec.DestinationID != dest.ID || actionRec.ChatID != "42" || actionRec.MailboxID != "mb" ||
		actionRec.MessageID != job.MessageID || !actionRec.ExpiresAt.Equal(now.Add(telegramActionTTL)) {
		t.Fatalf("action record = %+v", actionRec)
	}
	if _, err := env.store.TelegramActions().GetTelegramAction(context.Background(), HashLinkToken(token)); err != nil {
		t.Fatalf("action token not persisted hashed: %v", err)
	}
	if _, exists := env.store.actions[token]; exists {
		t.Fatal("raw action token was stored")
	}
}

func TestTelegramCallbackValidationAndQueue(t *testing.T) {
	var answers []map[string]any
	var answerPaths []string
	client := telegramTestClient(func(r *http.Request) (int, string) {
		answerPaths = append(answerPaths, r.URL.Path)
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		answers = append(answers, body)
		return 200, `{"ok":true,"result":true}`
	})
	env := newTestEnv(t, func(string, time.Duration) *http.Client { return client })
	mb := env.addMailbox("mb")
	dest := env.addDestination(&domain.Destination{
		ID: "tg", Kind: KindTelegram, Enabled: true, PrivacyMax: PrivacyFull,
		ChatID: "42", Format: FormatHTML, ClickLink: true,
	})
	env.addSecret(dest, domain.DestinationSecret{Token: testTelegramToken})
	const rawToken = "tok_abcdefghijklmnopqrstuv"
	now := env.clock.Now()
	if err := env.store.TelegramActions().CreateTelegramAction(context.Background(), &domain.TelegramAction{
		TokenHash: HashLinkToken(rawToken), DestinationID: dest.ID, ChatID: "42",
		MailboxID: mb.ID, MessageID: domain.MessageID(mb.ID, "p1"),
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateTelegramAction: %v", err)
	}
	var enqueued []TelegramMutationRequest
	env.engine.enqueueMutation = func(ctx context.Context, in TelegramMutationRequest) (*TelegramMutationOutput, error) {
		enqueued = append(enqueued, in)
		return &TelegramMutationOutput{Results: []TelegramMutationResult{{ID: in.IDs[0], Status: "queued"}}}, nil
	}
	query := func(id, data string) *telegramCallbackQuery {
		return &telegramCallbackQuery{
			ID:   id,
			From: telegramUser{ID: 42, FirstName: "Alice"},
			Message: &telegramCallbackMessage{
				MessageID: 10,
				Chat:      telegramChat{ID: 42, Type: "private", FirstName: "Alice"},
			},
			Data: data,
		}
	}
	latestAnswer := func() string {
		if len(answers) == 0 {
			return ""
		}
		text, _ := answers[len(answers)-1]["text"].(string)
		return text
	}

	env.engine.handleTelegramCallback(context.Background(), testTelegramToken, query("cq_read", telegramActionData(rawToken, "read")))
	if len(enqueued) != 1 || enqueued[0].Op != "read" || len(enqueued[0].IDs) != 1 ||
		enqueued[0].IDs[0] != domain.MessageID(mb.ID, "p1") || !strings.HasPrefix(enqueued[0].RequestID, "tg:") {
		t.Fatalf("enqueued read = %+v", enqueued)
	}
	firstRequestID := enqueued[0].RequestID
	assertAnswer := func(wantText string) {
		t.Helper()
		if len(answerPaths) == 0 || answerPaths[len(answerPaths)-1] != "/bot"+testTelegramToken+"/answerCallbackQuery" {
			t.Fatalf("answer path = %v", answerPaths)
		}
		if latestAnswer() != wantText {
			t.Fatalf("answer text = %q, want %q", latestAnswer(), wantText)
		}
	}
	assertAnswer("Queued: Mark read")
	if answers[0]["callback_query_id"] != "cq_read" {
		t.Fatalf("answer callback id = %#v", answers[0])
	}

	for action, wantOp := range map[string]string{"star": "flag", "archive": "archive", "junk": "junk", "delete": "trash"} {
		enqueued = nil
		env.engine.handleTelegramCallback(context.Background(), testTelegramToken, query("cq_"+action, telegramActionData(rawToken, action)))
		if len(enqueued) != 1 || enqueued[0].Op != wantOp {
			t.Fatalf("action %s enqueued = %+v", action, enqueued)
		}
	}
	// Repeated delivery of the same callback id keeps the same idempotency key.
	enqueued = nil
	env.engine.handleTelegramCallback(context.Background(), testTelegramToken, query("cq_read", telegramActionData(rawToken, "read")))
	if len(enqueued) != 1 || enqueued[0].RequestID != firstRequestID {
		t.Fatalf("repeated request id = %+v, want %s", enqueued, firstRequestID)
	}

	// Wrong sender, group chat, disabled destination and mismatched chat are denied.
	denials := []*telegramCallbackQuery{
		func() *telegramCallbackQuery {
			q := query("cq_deny_from", telegramActionData(rawToken, "read"))
			q.From.ID = 99
			return q
		}(),
		func() *telegramCallbackQuery {
			q := query("cq_deny_group", telegramActionData(rawToken, "read"))
			q.Message.Chat = telegramChat{ID: 42, Type: "supergroup"}
			return q
		}(),
		func() *telegramCallbackQuery {
			q := query("cq_deny_chat", telegramActionData(rawToken, "read"))
			q.Message.Chat.ID = 43
			q.From.ID = 43
			return q
		}(),
	}
	for _, q := range denials {
		enqueued = nil
		env.engine.handleTelegramCallback(context.Background(), testTelegramToken, q)
		if len(enqueued) != 0 {
			t.Fatalf("denied callback enqueued %+v", enqueued)
		}
		assertAnswer("This action is not available.")
	}
	destCopy := env.store.destinations[dest.ID]
	destCopy.Enabled = false
	enqueued = nil
	env.engine.handleTelegramCallback(context.Background(), testTelegramToken, query("cq_disabled", telegramActionData(rawToken, "read")))
	if len(enqueued) != 0 {
		t.Fatalf("disabled destination enqueued %+v", enqueued)
	}
	assertAnswer("This action is not available.")
	destCopy.Enabled = true

	// Invalid data, unknown/expired tokens and queue rejections answer with
	// sanitized localized toasts.
	enqueued = nil
	env.engine.handleTelegramCallback(context.Background(), testTelegramToken, query("cq_bad", "a:tok:move"))
	assertAnswer("Invalid action.")
	env.engine.handleTelegramCallback(context.Background(), testTelegramToken, query("cq_missing", telegramActionData("unknown_token_value", "read")))
	assertAnswer("This action link has expired.")
	env.store.actions[HashLinkToken(rawToken)].ExpiresAt = env.clock.Now().Add(-time.Second)
	env.engine.handleTelegramCallback(context.Background(), testTelegramToken, query("cq_expired", telegramActionData(rawToken, "read")))
	assertAnswer("This action link has expired.")
	if len(enqueued) != 0 {
		t.Fatalf("expired callback enqueued %+v", enqueued)
	}

	env.store.actions[HashLinkToken(rawToken)].ExpiresAt = env.clock.Now().Add(time.Hour)
	env.engine.enqueueMutation = func(ctx context.Context, in TelegramMutationRequest) (*TelegramMutationOutput, error) {
		return &TelegramMutationOutput{Results: []TelegramMutationResult{{ID: in.IDs[0], Status: "rejected", Error: "reauthorization_required"}}}, nil
	}
	env.engine.handleTelegramCallback(context.Background(), testTelegramToken, query("cq_reauth", telegramActionData(rawToken, "read")))
	assertAnswer("The mailbox needs reauthorization.")
	env.engine.enqueueMutation = func(ctx context.Context, in TelegramMutationRequest) (*TelegramMutationOutput, error) {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "ids", Message: "bad"}}}
	}
	env.engine.handleTelegramCallback(context.Background(), testTelegramToken, query("cq_invalid", telegramActionData(rawToken, "read")))
	assertAnswer("Invalid action.")
	env.engine.enqueueMutation = func(ctx context.Context, in TelegramMutationRequest) (*TelegramMutationOutput, error) {
		return nil, errors.New("db down")
	}
	env.engine.handleTelegramCallback(context.Background(), testTelegramToken, query("cq_fail", telegramActionData(rawToken, "read")))
	assertAnswer("Could not queue the action.")
}

func TestTelegramPollerUpdatesOffsetChatsAndProbeCache(t *testing.T) {
	var requests []*http.Request
	client := telegramTestClient(func(r *http.Request) (int, string) {
		requests = append(requests, r)
		switch {
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			return 200, `{"ok":true,"result":[
				{"update_id":10,"message":{"chat":{"id":42,"type":"private","first_name":"Alice","username":"alice_tag"},"message_thread_id":0,"is_topic_message":false,"text":"hi"}},
				{"update_id":11,"message":{"chat":{"id":-1001234567890,"type":"supergroup","title":"Team"},"is_topic_message":true,"message_thread_id":7,"text":"/start"}},
				{"update_id":12,"callback_query":{"id":"cq_poll","from":{"id":42,"is_bot":false,"first_name":"Alice"},"message":{"message_id":5,"chat":{"id":42,"type":"private","first_name":"Alice"}},"chat_instance":"ci","data":"` + telegramActionData("tok_abcdefghijklmnopqrstuv", "star") + `"}},
				{"update_id":13,"my_chat_member":{"chat":{"id":-100555,"type":"channel","title":"Updates"}}}
			]}`
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			return 200, `{"ok":true,"result":{"id":1,"is_bot":true,"username":"mail_alerts_bot"}}`
		case strings.HasSuffix(r.URL.Path, "/answerCallbackQuery"):
			return 200, `{"ok":true,"result":true}`
		}
		return 404, `{"ok":false}`
	})
	env := newTestEnv(t, func(string, time.Duration) *http.Client { return client })
	mb := env.addMailbox("mb")
	dest := env.addDestination(&domain.Destination{
		ID: "tg", Kind: KindTelegram, Enabled: true, PrivacyMax: PrivacyFull,
		ChatID: "42", Format: FormatHTML, ClickLink: true,
	})
	env.addSecret(dest, domain.DestinationSecret{Token: testTelegramToken})
	now := env.clock.Now()
	if err := env.store.TelegramActions().CreateTelegramAction(context.Background(), &domain.TelegramAction{
		TokenHash: HashLinkToken("tok_abcdefghijklmnopqrstuv"), DestinationID: dest.ID, ChatID: "42",
		MailboxID: mb.ID, MessageID: domain.MessageID(mb.ID, "p1"), CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateTelegramAction: %v", err)
	}
	var enqueued []TelegramMutationRequest
	env.engine.enqueueMutation = func(ctx context.Context, in TelegramMutationRequest) (*TelegramMutationOutput, error) {
		enqueued = append(enqueued, in)
		return &TelegramMutationOutput{Results: []TelegramMutationResult{{ID: in.IDs[0], Status: "queued"}}}, nil
	}
	updates, err := env.engine.telegramGetUpdates(context.Background(), testTelegramToken, 5)
	if err != nil {
		t.Fatalf("telegramGetUpdates: %v", err)
	}
	if len(requests) != 1 || !strings.HasSuffix(requests[0].URL.Path, "/getUpdates") {
		t.Fatalf("requests = %d", len(requests))
	}
	query := requests[0].URL.Query()
	if query.Get("offset") != "5" || query.Get("timeout") != "25" || query.Get("limit") != "100" ||
		!strings.Contains(query.Get("allowed_updates"), "callback_query") ||
		!strings.Contains(query.Get("allowed_updates"), "message") ||
		!strings.Contains(query.Get("allowed_updates"), "my_chat_member") {
		t.Fatalf("query = %v", query)
	}
	state := &domain.TelegramPollerState{TokenHash: HashLinkToken(testTelegramToken)}
	if changed := env.engine.applyTelegramUpdates(context.Background(), testTelegramToken, state, updates); !changed {
		t.Fatal("applyTelegramUpdates reported no change")
	}
	if state.NextUpdateID != 14 {
		t.Fatalf("next update id = %d, want 14", state.NextUpdateID)
	}
	if len(state.Chats) != 3 || state.Chats[0].ID != "-100555" || state.Chats[1].ID != "-1001234567890" ||
		state.Chats[1].MessageThreadID != 7 || state.Chats[2].ID != "42" {
		t.Fatalf("chats = %+v", state.Chats)
	}
	if len(enqueued) != 1 || enqueued[0].Op != "flag" || enqueued[0].IDs[0] != domain.MessageID(mb.ID, "p1") {
		t.Fatalf("enqueued = %+v", enqueued)
	}
	if len(requests) != 2 {
		t.Fatalf("requests after apply = %d, want getUpdates + answerCallbackQuery", len(requests))
	}
	if !strings.HasSuffix(requests[1].URL.Path, "/answerCallbackQuery") {
		t.Fatalf("answer path = %s", requests[1].URL.Path)
	}
	state.UpdatedAt = env.clock.Now()
	if err := env.store.TelegramPollers().SaveTelegramPoller(context.Background(), state); err != nil {
		t.Fatalf("SaveTelegramPoller: %v", err)
	}

	// Once the poller owns the token, chat discovery reuses the cached chats
	// and does not call getUpdates concurrently.
	requests = nil
	res, err := env.engine.InspectTelegramChats(context.Background(), testTelegramToken)
	if err != nil {
		t.Fatalf("InspectTelegramChats: %v", err)
	}
	if res.BotUsername != "mail_alerts_bot" || len(res.Chats) != 3 || res.Chats[1].MessageThreadID != 7 {
		t.Fatalf("probe result = %+v", res)
	}
	if len(requests) != 1 || !strings.HasSuffix(requests[0].URL.Path, "/getMe") {
		t.Fatalf("probe requests = %d", len(requests))
	}

	// Error mapping on getUpdates and retry delay categories.
	for _, tc := range []struct {
		status int
		body   string
		code   string
		delay  time.Duration
	}{
		{401, `{"ok":false}`, "token_invalid", 10 * time.Minute},
		{409, `{"ok":false}`, "webhook_conflict", time.Minute},
		{429, `{"ok":false,"parameters":{"retry_after":7}}`, "rate_limited", 7 * time.Second},
	} {
		errEnv := newTestEnv(t, func(string, time.Duration) *http.Client {
			return telegramTestClient(func(*http.Request) (int, string) { return tc.status, tc.body })
		})
		_, err := errEnv.engine.telegramGetUpdates(context.Background(), testTelegramToken, 0)
		var pe *telegramProbeError
		if !errors.As(err, &pe) || pe.code != tc.code {
			t.Fatalf("status %d error = %v code=%q, want %s", tc.status, err, TelegramProbeCode(err), tc.code)
		}
		if got := telegramPollerErrorDelay(pe.code, pe, time.Second); got != tc.delay {
			t.Fatalf("status %d delay = %v, want %v", tc.status, got, tc.delay)
		}
	}
	if got := nextTelegramPollerBackoff(time.Second, 60*time.Second); got != 2*time.Second {
		t.Fatalf("backoff = %v", got)
	}
	if got := nextTelegramPollerBackoff(40*time.Second, 60*time.Second); got != 60*time.Second {
		t.Fatalf("backoff cap = %v", got)
	}
}

func TestActiveTelegramTokensDedupesByToken(t *testing.T) {
	env := newTestEnv(t, nil)
	env.addDestination(&domain.Destination{ID: "a", Kind: KindTelegram, Enabled: true, ChatID: "42"})
	env.addDestination(&domain.Destination{ID: "b", Kind: KindTelegram, Enabled: true, ChatID: "-1001"})
	disabled := env.addDestination(&domain.Destination{ID: "c", Kind: KindTelegram, Enabled: false, ChatID: "43"})
	for _, id := range []string{"a", "b", "c"} {
		dest := env.store.destinations[id]
		env.addSecret(dest, domain.DestinationSecret{Token: testTelegramToken})
	}
	_ = disabled
	destD := env.addDestination(&domain.Destination{ID: "d", Kind: KindTelegram, Enabled: true, ChatID: "44"})
	env.addSecret(destD, domain.DestinationSecret{Token: "987654:ZYXwvuTSRQponmlkJIHGfedcba_987654"})
	tokens, err := env.engine.activeTelegramTokens(context.Background())
	if err != nil {
		t.Fatalf("activeTelegramTokens: %v", err)
	}
	if len(tokens) != 2 {
		t.Fatalf("tokens = %+v, want 2 unique tokens", tokens)
	}
	if tokens[HashLinkToken(testTelegramToken)] != testTelegramToken {
		t.Fatalf("token not grouped: %+v", tokens)
	}
}
