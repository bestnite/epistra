package notifications

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"mail/internal/domain"
	"mail/internal/settings"
)

func telegramTestClient(handler func(*http.Request) (int, string)) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := handler(r)
		return &http.Response{
			StatusCode: status,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
}

func TestSanitizeTelegramHTMLAllowedSubset(t *testing.T) {
	raw := `<html><head><style>.x{display:none}</style><title>Ignored title</title></head><body>
<div><script>alert('x')</script>
<p>Hello <strong>bold</strong>, <em>ital</em>, <u>under</u>, <s>strike</s>, <code>a&lt;b</code></p>
<p>Link: <a href="https://example.org/path?a=1&amp;b=2">Example &amp; Co</a>
<a href="javascript:alert(1)">bad js</a> <a href="tg://resolve?domain=x">bad tg</a>
<a href="https://user:pass@example.org/x">bad creds</a> <a href="/relative">relative</a></p>
<ul><li>one</li><li>two</li></ul>
<img src="https://tracker.example/pixel.png" alt="pic">
<table><tr><td>A</td><td>B</td></tr></table>
<blockquote>quoted <b>text</b></blockquote>
<pre>line1
line2 &lt;tag&gt;</pre>
<p>5 &lt; 6 &amp; 7 &gt; 2</p>
<form><input value="secret"><button>Click</button></form>
<svg><text>svgtext</text></svg>
</div></body></html>`
	got := sanitizeTelegramHTML(raw, 200)
	for _, want := range []string{
		"<b>bold</b>", "<i>ital</i>", "<u>under</u>", "<s>strike</s>", "<code>a&lt;b</code>",
		`<a href="https://example.org/path?a=1&amp;b=2">Example &amp; Co</a>`,
		"• one", "• two", "<blockquote>quoted <b>text</b></blockquote>",
		"<pre>line1\nline2 &lt;tag&gt;</pre>", "5 &lt; 6 &amp; 7 &gt; 2", "A B",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("sanitize output missing %q:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{
		"Ignored title", "alert(", ".x{", "<script", "javascript:", "tg://", "user:pass",
		`href="/relative"`, "tracker.example", "pic", "<img", "<form", "<input", "Click",
		"svgtext", "<svg", "<div", "<p>", "<table", "<td", "<ul", "<li",
	} {
		if strings.Contains(got, unwanted) {
			t.Errorf("sanitize output leaked %q:\n%s", unwanted, got)
		}
	}
	// No raw markup may survive outside the generated whitelist tags.
	if strings.Contains(got, "bad js") && strings.Contains(got, `href="javascript`) {
		t.Errorf("javascript link survived: %s", got)
	}
	if !strings.Contains(got, "bad js") || !strings.Contains(got, "bad tg") || !strings.Contains(got, "bad creds") {
		t.Errorf("invalid links should keep their visible text: %s", got)
	}
}

func TestSanitizeTelegramHTMLNestedMarkupAndTruncation(t *testing.T) {
	got := sanitizeTelegramHTML(`<p><b>`+strings.Repeat("a", 50)+`</b></p>`, 10)
	if visible := strings.Count(got, "a"); visible != 9 {
		t.Fatalf("visible runes = %d, got %q", visible, got)
	}
	if got != "<b>aaaaaaaaa…</b>" {
		t.Fatalf("truncated markup = %q", got)
	}
	if total := utf8.RuneCountInString(strings.NewReplacer("<b>", "", "</b>", "").Replace(got)); total != 10 {
		t.Fatalf("truncated text runes = %d, want 10", total)
	}

	// The Telegram excerpt budget keeps the complete body of a short release
	// notification instead of applying an arbitrary short-channel cap.
	long := `v0.4.0-rc.1` + strings.Repeat(" release details", 30) + ` Visit the release page to download them.`
	bounded := sanitizeTelegramHTML(long, maxTelegramBodyExcerptRunes)
	if bounded != long {
		t.Fatalf("short telegram excerpt was altered or cut: %q", bounded)
	}
	over := sanitizeTelegramHTML(strings.Repeat("x", maxTelegramBodyExcerptRunes+300), maxTelegramBodyExcerptRunes)
	if over != strings.Repeat("x", maxTelegramBodyExcerptRunes-1)+"…" {
		t.Fatalf("over-limit excerpt length/ending = %d %q", utf8.RuneCountInString(over), over[len(over)-4:])
	}
	if utf8.RuneCountInString(over) != maxTelegramBodyExcerptRunes {
		t.Fatalf("over-limit excerpt runes = %d, want %d", utf8.RuneCountInString(over), maxTelegramBodyExcerptRunes)
	}

	// Anchor parsing by the HTML5 parser splits nested links into siblings;
	// unsafe schemes still lose their anchor while keeping the visible text.
	link := sanitizeTelegramHTML(`<a href="https://a.example"><b>one</b> <a href="javascript:alert(1)">two</a></a>`, 200)
	if strings.Count(link, "<a ") != 1 || strings.Contains(link, "javascript:") || strings.Contains(link, "alert") {
		t.Fatalf("nested anchors = %q", link)
	}
	if !strings.Contains(link, "<b>one</b>") || !strings.Contains(link, "two") {
		t.Fatalf("nested anchors lost text = %q", link)
	}

	// Newlines and whitespace collapse; block gaps never lead or trail.
	ws := sanitizeTelegramHTML(`<div> a   <span>b</span> <br> c </div><div>d</div>`, 200)
	if strings.HasPrefix(ws, "\n") || strings.HasSuffix(ws, "\n") {
		t.Fatalf("trimmed whitespace = %q", ws)
	}
	if !strings.Contains(ws, "a b") || !strings.Contains(ws, "c") || !strings.Contains(ws, "d") {
		t.Fatalf("collapsed whitespace = %q", ws)
	}

	if got := sanitizeTelegramHTML(`   `, 200); got != "" {
		t.Fatalf("blank input = %q", got)
	}
}

func TestTelegramDestinationValidationAndFingerprint(t *testing.T) {
	valid := &domain.Destination{Kind: KindTelegram, ChatID: "-100123", Format: FormatHTML, TitleFormat: "{subject}"}
	if err := ValidateDestinationConfig(valid); err != nil {
		t.Fatalf("valid telegram config rejected: %v", err)
	}
	plain := *valid
	plain.Format = FormatPlain
	if err := ValidateDestinationConfig(&plain); err != nil {
		t.Fatalf("plain telegram config rejected: %v", err)
	}
	for _, tc := range []*domain.Destination{
		{Kind: KindTelegram, ChatID: "", Format: FormatHTML},
		{Kind: KindTelegram, ChatID: "abc", Format: FormatHTML},
		{Kind: KindTelegram, ChatID: "-100123", Format: "markdown"},
		{Kind: KindTelegram, ChatID: "-100123", Format: FormatHTML, MessageThreadID: -1},
		{Kind: KindTelegram, ChatID: "-100123", Format: FormatHTML, TitleFormat: "{body}"},
	} {
		if err := ValidateDestinationConfig(tc); err == nil {
			t.Fatalf("invalid telegram config accepted: %+v", tc)
		}
	}
	base := Fingerprint(valid)
	topic := *valid
	topic.MessageThreadID = 9
	if Fingerprint(&topic) == base {
		t.Fatal("message thread id did not change telegram fingerprint")
	}
	chat := *valid
	chat.ChatID = "-100456"
	if Fingerprint(&chat) == base || Fingerprint(&chat) == Fingerprint(&topic) {
		t.Fatal("chat id did not change telegram fingerprint")
	}
	format := *valid
	format.Format = FormatPlain
	if Fingerprint(&format) != base {
		t.Fatal("presentation format changed routing fingerprint")
	}
	// Legacy non-Telegram fingerprints are unchanged by the Telegram fields.
	hook := &domain.Destination{Kind: KindWebhook, Endpoint: "https://hook.example/h", Topic: "t"}
	hook2 := *hook
	hook2.ChatID = "-100123"
	hook2.MessageThreadID = 3
	if Fingerprint(hook) != Fingerprint(&hook2) {
		t.Fatal("telegram fields changed webhook fingerprint")
	}
}

func TestTelegramTextModesAndRequest(t *testing.T) {
	dest := &domain.Destination{
		ID: "tg1", Kind: KindTelegram, Enabled: true, PrivacyMax: PrivacyFull,
		ChatID: "-1001234567890", MessageThreadID: 42, Format: FormatHTML,
		Silent: true, TitleFormat: "", ClickLink: true,
	}
	fields := map[string]string{
		"from":              "Alice <alice@example.org>",
		"to":                "Owner <owner@example.test>",
		"subject":           "A <b> & B",
		"body_excerpt":      "plain summary",
		"body_excerpt_html": "<b>Hello</b> <a href=\"https://example.org\">link</a>",
	}
	opt := deliveryOptions{level: PrivacyFull, titleFormat: "", clickLink: true, locale: "en"}
	secret := &domain.DestinationSecret{Token: "123456:ABCdefGHIJKLmnopqrstuvwxyz_012345"}
	req, err := buildTelegramRequest(context.Background(), dest, secret, fields, "https://mail.example.test/open/tok", false, opt)
	if err != nil {
		t.Fatalf("buildTelegramRequest: %v", err)
	}
	if req.Method != http.MethodPost || req.URL.Scheme != "https" || req.URL.Host != "api.telegram.org" ||
		req.URL.Path != "/bot"+secret.Token+"/sendMessage" {
		t.Fatalf("request = %s %s", req.Method, req.URL.String())
	}
	var payload struct {
		ChatID              string `json:"chat_id"`
		MessageThreadID     int64  `json:"message_thread_id"`
		Text                string `json:"text"`
		ParseMode           string `json:"parse_mode"`
		DisableNotification bool   `json:"disable_notification"`
		LinkPreviewOptions  struct {
			IsDisabled bool `json:"is_disabled"`
		} `json:"link_preview_options"`
		ReplyMarkup struct {
			InlineKeyboard [][]struct {
				Text string `json:"text"`
				URL  string `json:"url"`
			} `json:"inline_keyboard"`
		} `json:"reply_markup"`
	}
	if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if payload.ChatID != dest.ChatID || payload.MessageThreadID != 42 || payload.ParseMode != "HTML" ||
		!payload.DisableNotification || !payload.LinkPreviewOptions.IsDisabled {
		t.Fatalf("payload = %+v", payload)
	}
	if !strings.Contains(payload.Text, "<b>A &lt;b&gt; &amp; B</b>") ||
		!strings.Contains(payload.Text, "From: Alice &lt;alice@example.org&gt;") ||
		!strings.Contains(payload.Text, "To: Owner &lt;owner@example.test&gt;") ||
		!strings.Contains(payload.Text, `<b>Hello</b> <a href="https://example.org">link</a>`) ||
		strings.Contains(payload.Text, "plain summary") {
		t.Fatalf("html text = %q", payload.Text)
	}
	if len(payload.ReplyMarkup.InlineKeyboard) != 1 || len(payload.ReplyMarkup.InlineKeyboard[0]) != 1 ||
		payload.ReplyMarkup.InlineKeyboard[0][0].URL != "https://mail.example.test/open/tok" ||
		payload.ReplyMarkup.InlineKeyboard[0][0].Text != "Open message" {
		t.Fatalf("reply markup = %+v", payload.ReplyMarkup)
	}

	// Plain mode uses no parse_mode, does not double-escape plain text and
	// keeps no HTML markup.
	dest.Format = FormatPlain
	dest.Silent = false
	plainReq, err := buildTelegramRequest(context.Background(), dest, secret, fields, "", false, opt)
	if err != nil {
		t.Fatalf("plain request: %v", err)
	}
	var raw map[string]any
	if err := json.NewDecoder(plainReq.Body).Decode(&raw); err != nil {
		t.Fatalf("decode plain: %v", err)
	}
	if _, ok := raw["parse_mode"]; ok {
		t.Fatalf("plain mode set parse_mode: %v", raw)
	}
	if _, ok := raw["disable_notification"]; ok {
		t.Fatalf("non-silent mode set disable_notification: %v", raw)
	}
	if _, ok := raw["reply_markup"]; ok {
		t.Fatalf("empty deep URL still added reply_markup: %v", raw)
	}
	plainText, _ := raw["text"].(string)
	if !strings.Contains(plainText, "A <b> & B") || !strings.Contains(plainText, "plain summary") ||
		strings.Contains(plainText, "<b>A") {
		t.Fatalf("plain text = %q", plainText)
	}

	// Test messages use the same format and parse mode but no link button.
	testDest := *dest
	testDest.Format = FormatHTML
	testReq, err := buildTelegramRequest(context.Background(), &testDest, secret, nil, "", true, opt)
	if err != nil {
		t.Fatalf("test request: %v", err)
	}
	var testPayload map[string]any
	if err := json.NewDecoder(testReq.Body).Decode(&testPayload); err != nil {
		t.Fatalf("decode test: %v", err)
	}
	if testPayload["parse_mode"] != "HTML" || testPayload["text"] != "<b>Test notification</b>\n\nThis is a test notification." {
		t.Fatalf("test payload = %v", testPayload)
	}
	if _, ok := testPayload["reply_markup"]; ok {
		t.Fatalf("test payload has reply markup: %v", testPayload)
	}
}

func TestTelegramDeliveryHTMLAndRetryAfter(t *testing.T) {
	var requests []url.URL
	var bodies []map[string]any
	client := telegramTestClient(func(r *http.Request) (int, string) {
		requests = append(requests, *r.URL)
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		if len(requests) == 1 {
			return 429, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":7}}`
		}
		return 200, `{"ok":true,"result":{"message_id":1}}`
	})
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client {
		if service != KindTelegram {
			t.Errorf("clientFor service = %q, want telegram", service)
		}
		return client
	})
	env.engine.jitter = func(d time.Duration) time.Duration { return d }
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	env.settings.setGlobal(settings.KeyNotifyCatchUp, 24)
	mb := env.addMailbox("mb")
	const token = "123456:ABCdefGHIJKLmnopqrstuvwxyz_012345"
	dest := env.addDestination(&domain.Destination{
		ID: "tg", Kind: KindTelegram, Enabled: true, PrivacyMax: PrivacyFull,
		ChatID: "-1009876543210", Format: FormatHTML, Silent: true, TitleFormat: "{subject}",
	})
	env.addSecret(dest, domain.DestinationSecret{Token: token})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})

	plainCalled, htmlCalled := false, false
	env.engine.bodyExcerpt = func(context.Context, string, string) (string, error) {
		plainCalled = true
		return "Plain fallback summary", nil
	}
	env.engine.bodyExcerptHTML = func(context.Context, string, string) (string, error) {
		htmlCalled = true
		return `<p>Hello <b>bold</b> <a href="https://example.org/d">detail</a><script>alert(1)</script></p>`, nil
	}
	// Restore the frozen response clock because the test environment's clock
	// starts at its own base time and jitter was replaced above.
	now := env.clock.Now()
	msg := env.message("tg1", "alice@example.org", "Report <1>", now)
	msg.FromName = "Alice"
	msg.To = []domain.Address{{Email: "owner@example.test"}}
	env.process(mb, msg, ArrivalOptions{Now: now})
	jobs := env.jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d", len(jobs))
	}
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 || len(bodies) != 1 {
		t.Fatalf("first pass requests = %d", len(requests))
	}
	job, _ := env.store.Jobs().GetJob(context.Background(), jobs[0].ID)
	if job.Status != "pending" || job.LastError != "http_status_429" || !job.NextAttemptAt.Equal(now.Add(7*time.Second)) {
		t.Fatalf("job after 429 = status %q err %q next %v", job.Status, job.LastError, job.NextAttemptAt)
	}
	if !plainCalled || !htmlCalled {
		t.Fatalf("excerpt callbacks plain=%v html=%v", plainCalled, htmlCalled)
	}
	if requests[0].Host != "api.telegram.org" || requests[0].Path != "/bot"+token+"/sendMessage" {
		t.Fatalf("request URL = %s", requests[0].String())
	}
	text, _ := bodies[0]["text"].(string)
	if !strings.Contains(text, "<b>Report &lt;1&gt;</b>") ||
		!strings.Contains(text, `<b>bold</b> <a href="https://example.org/d">detail</a>`) ||
		strings.Contains(text, "script") || strings.Contains(text, "Plain fallback summary") {
		t.Fatalf("html delivery text = %q", text)
	}
	if bodies[0]["parse_mode"] != "HTML" || bodies[0]["disable_notification"] != true {
		t.Fatalf("delivery payload = %v", bodies[0])
	}
	if !strings.Contains(text, "From: Alice &lt;alice@example.org&gt;") || !strings.Contains(text, "To: owner@example.test") {
		t.Fatalf("html delivery metadata = %q", text)
	}

	// Before the retry delay nothing is attempted; after it, delivery succeeds.
	env.clock.Advance(6 * time.Second)
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 1 {
		t.Fatalf("early retry attempted: %d", len(requests))
	}
	env.clock.Advance(time.Second)
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("retry requests = %d, want 2", len(requests))
	}
	job, _ = env.store.Jobs().GetJob(context.Background(), jobs[0].ID)
	if job.Status != "sent" || job.Attempts != 2 || job.LastHTTPStatus != 200 {
		t.Fatalf("job after retry = %+v", job)
	}
}

func TestTelegramDeliveryKeepsLongerHTMLExcerpt(t *testing.T) {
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
		ChatID: "-1009876543210", Format: FormatHTML, Silent: true,
	})
	env.addSecret(dest, domain.DestinationSecret{Token: "123456:ABCdefGHIJKLmnopqrstuvwxyz_012345"})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})

	longHTML := `<h1><a href="https://github.com/deepseek-ai/deepseek-harness/releases/tag/dsh-v0.4.0-rc.1">v0.4.0-rc.1</a></h1>` +
		`<p style="font-size:small">Repository: <a href="https://github.com/deepseek-ai/deepseek-harness">deepseek-ai/deepseek-harness</a> · Tag: <a href="https://github.com/deepseek-ai/deepseek-harness/tree/dsh-v0.4.0-rc.1">dsh-v0.4.0-rc.1</a> · Commit: <a href="https://github.com/deepseek-ai/deepseek-harness/commit/a27af8b">a27af8b</a> · Released by: <a href="https://github.com/imccyu">imccyu</a></p>` +
		`<p>This release has 2 assets:</p><ul><li>Source code (zip)</li><li>Source code (tar.gz)</li></ul>` +
		`<p>Visit the <a href="https://github.com/deepseek-ai/deepseek-harness/releases/tag/dsh-v0.4.0-rc.1">release page</a> to download them.</p>` +
		`<p>View it on GitHub or unsubscribe.</p>`
	longPlain := "v0.4.0-rc.1 Repository: deepseek-ai/deepseek-harness · Tag: dsh-v0.4.0-rc.1 · Commit: a27af8b · Released by: imccyu This release has 2 assets: Source code (zip) Source code (tar.gz) Visit the release page to download them. View it on GitHub or unsubscribe."
	env.engine.bodyExcerpt = func(context.Context, string, string) (string, error) { return longPlain, nil }
	env.engine.bodyExcerptHTML = func(context.Context, string, string) (string, error) { return longHTML, nil }

	now := env.clock.Now()
	msg := env.message("release", "notifications@github.com", "[deepseek-ai/deepseek-harness] Pre-release dsh-v0.4.0-rc.1 - v0.4.0-rc.1", now)
	msg.FromName = "imccyu"
	env.process(mb, msg, ArrivalOptions{Now: now})
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	text, _ := body["text"].(string)
	for _, want := range []string{
		`Released by: <a href="https://github.com/imccyu">imccyu</a>`, "This release has 2 assets:",
		"• Source code (zip)", "• Source code (tar.gz)",
		`Visit the <a href="https://github.com/deepseek-ai/deepseek-harness/releases/tag/dsh-v0.4.0-rc.1">release page</a> to download them.`,
		"View it on GitHub or unsubscribe.",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("delivered telegram text is missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "…") {
		t.Fatalf("short release notification was truncated:\n%s", text)
	}
}

func TestTelegramFullDisclosureDeliversVerificationContent(t *testing.T) {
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
	env.addSecret(dest, domain.DestinationSecret{Token: "123456:ABCdefGHIJKLmnopqrstuvwxyz_012345"})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})
	called := false
	env.engine.bodyExcerpt = func(context.Context, string, string) (string, error) {
		called = true
		return "Your code is 123456", nil
	}
	env.engine.bodyExcerptHTML = func(context.Context, string, string) (string, error) {
		called = true
		return "<b>Your code is 123456</b>", nil
	}
	now := env.clock.Now()
	msg := env.message("otp", "alice@example.org", "Your verification code is 123456", now)
	msg.To = []domain.Address{{Email: "owner@example.test"}}
	env.process(mb, msg, ArrivalOptions{Now: now})
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("full disclosure did not fetch verification excerpt")
	}
	job := env.jobs()[0]
	if job.Status != "sent" {
		t.Fatalf("job status = %q", job.Status)
	}
	text, _ := body["text"].(string)
	if !strings.Contains(text, "<b>Your verification code is 123456</b>") ||
		!strings.Contains(text, "<b>Your code is 123456</b>") {
		t.Fatalf("telegram verification text = %q", text)
	}
}

func TestTelegramTestDestinationSynthetic(t *testing.T) {
	var gotPath string
	var body map[string]any
	client := telegramTestClient(func(r *http.Request) (int, string) {
		gotPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		return 200, `{"ok":true,"result":{"message_id":1}}`
	})
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client {
		if service != KindTelegram {
			t.Errorf("clientFor service = %q", service)
		}
		return client
	})
	const token = "123456:ABCdefGHIJKLmnopqrstuvwxyz_012345"
	dest := env.addDestination(&domain.Destination{
		ID: "tgtest", Kind: KindTelegram, Enabled: true, PrivacyMax: PrivacyFull,
		ChatID: "-100123", Format: FormatHTML, Silent: true,
	})
	env.addSecret(dest, domain.DestinationSecret{Token: token})
	res, err := env.engine.TestDestination(context.Background(), dest.ID)
	if err != nil {
		t.Fatalf("TestDestination: %v", err)
	}
	if !res.OK || res.Error != "" || res.HTTPStatus != 200 {
		t.Fatalf("TestDestination result = %+v", res)
	}
	if gotPath != "/bot"+token+"/sendMessage" {
		t.Fatalf("test request path = %q", gotPath)
	}
	if body["chat_id"] != "-100123" || body["parse_mode"] != "HTML" || body["disable_notification"] != true {
		t.Fatalf("test payload = %v", body)
	}
	if _, ok := body["reply_markup"]; ok {
		t.Fatalf("test payload has reply markup: %v", body)
	}
}

func TestInspectTelegramChats(t *testing.T) {
	var calls []string
	client := telegramTestClient(func(r *http.Request) (int, string) {
		calls = append(calls, r.URL.Path+"?"+r.URL.RawQuery)
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			return 200, `{"ok":true,"result":{"id":1,"is_bot":true,"username":"mail_alerts_bot"}}`
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			return 200, `{"ok":true,"result":[
				{"update_id":10,"message":{"chat":{"id":42,"type":"private","first_name":"Alice","last_name":"A","username":"alice_tag"},"text":"hi"}},
				{"update_id":11,"message":{"chat":{"id":-1001234567890,"type":"supergroup","title":"Team"},"is_topic_message":true,"message_thread_id":7,"text":"/start"}},
				{"update_id":12,"message":{"chat":{"id":42,"type":"private","first_name":"Alice","last_name":"A","username":"alice_tag"},"text":"again"}},
				{"update_id":13,"my_chat_member":{"chat":{"id":-100555,"type":"channel","title":"Updates"}}}
			]}`
		}
		return 404, `{"ok":false}`
	})
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client {
		if service != KindTelegram {
			t.Errorf("clientFor service = %q", service)
		}
		return client
	})
	res, err := env.engine.InspectTelegramChats(context.Background(), "123456:ABCdefGHIJKLmnopqrstuvwxyz_012345")
	if err != nil {
		t.Fatalf("InspectTelegramChats: %v", err)
	}
	if res.BotUsername != "mail_alerts_bot" || res.Error != "" {
		t.Fatalf("result = %+v", res)
	}
	if len(res.Chats) != 3 {
		t.Fatalf("chats = %+v", res.Chats)
	}
	seen := map[string]TelegramChat{}
	for _, c := range res.Chats {
		seen[c.ID+":"+strconv.FormatInt(c.MessageThreadID, 10)] = c
	}
	if c, ok := seen["42:0"]; !ok || c.Type != "private" || !strings.Contains(c.Title, "Alice") || c.Username != "alice_tag" {
		t.Fatalf("private chat = %+v", c)
	}
	if c, ok := seen["-1001234567890:7"]; !ok || c.Title != "Team" || c.MessageThreadID != 7 {
		t.Fatalf("topic chat = %+v", c)
	}
	if c, ok := seen["-100555:0"]; !ok || c.Type != "channel" || c.Title != "Updates" {
		t.Fatalf("channel chat = %+v", c)
	}
	if len(calls) != 2 || !strings.Contains(calls[0], "/getMe") ||
		!strings.Contains(calls[1], "/getUpdates") ||
		!strings.Contains(calls[1], "allowed_updates=") || !strings.Contains(calls[1], "limit=20") ||
		!strings.Contains(calls[1], "timeout=0") {
		t.Fatalf("calls = %v", calls)
	}

	// Invalid token shape is rejected without touching the network.
	before := len(calls)
	if _, err := env.engine.InspectTelegramChats(context.Background(), "bad-token"); err == nil || TelegramProbeCode(err) != "token_invalid" {
		t.Fatalf("bad token err = %v code=%q", err, TelegramProbeCode(err))
	}
	if len(calls) != before {
		t.Fatalf("invalid token still made calls: %v", calls)
	}

	// Webhook conflict and unauthorized tokens map to sanitized categories.
	code := func(status int, body string) string {
		e := newTestEnv(t, func(string, time.Duration) *http.Client {
			return telegramTestClient(func(*http.Request) (int, string) { return status, body })
		})
		r, err := e.engine.InspectTelegramChats(context.Background(), "123456:ABCdefGHIJKLmnopqrstuvwxyz_012345")
		if err == nil {
			if r.Error != "" {
				return r.Error
			}
			return ""
		}
		return TelegramProbeCode(err)
	}
	if got := code(401, `{"ok":false,"error_code":401,"description":"Unauthorized"}`); got != "token_invalid" {
		t.Fatalf("401 code = %q", got)
	}
	webhookEnv := newTestEnv(t, func(string, time.Duration) *http.Client {
		return telegramTestClient(func(r *http.Request) (int, string) {
			if strings.HasSuffix(r.URL.Path, "/getMe") {
				return 200, `{"ok":true,"result":{"id":1,"is_bot":true,"username":"bot_name"}}`
			}
			return 409, `{"ok":false,"error_code":409,"description":"Conflict: can't use getUpdates method while webhook is active"}`
		})
	})
	webhookRes, webhookErr := webhookEnv.engine.InspectTelegramChats(context.Background(), "123456:ABCdefGHIJKLmnopqrstuvwxyz_012345")
	if TelegramProbeCode(webhookErr) != "webhook_conflict" || webhookRes.BotUsername != "bot_name" {
		t.Fatalf("webhook conflict = res %+v err %v", webhookRes, webhookErr)
	}
}

func TestSanitizeTelegramHTMLBoundsHostileInput(t *testing.T) {
	deep := strings.Repeat("<div>", 2000) + "needle" + strings.Repeat("</div>", 2000)
	out := sanitizeTelegramHTML(deep, 200)
	if len(out) > maxTelegramHTMLInputBytes {
		t.Fatalf("deep HTML output bytes = %d", len(out))
	}
	dense := strings.Repeat("<b>x</b>", maxTelegramHTMLTokens)
	got := sanitizeTelegramHTML(dense, 200)
	if len(got) > maxTelegramHTMLInputBytes {
		t.Fatalf("dense HTML output bytes = %d", len(got))
	}
	huge := strings.Repeat("<p>spam</p>", maxTelegramHTMLInputBytes/9+100)
	got = sanitizeTelegramHTML(huge, 200)
	if len(got) > maxTelegramHTMLInputBytes {
		t.Fatalf("huge HTML output bytes = %d", len(got))
	}
}
