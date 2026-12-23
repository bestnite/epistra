package ai_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mail/internal/ai"
	"mail/internal/domain"
)

func TestComposePromptConfig(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()

	view, err := ts.svc.GetConfig(ctx)
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if !strings.Contains(view.ComposePrompt, "untrusted data") || !strings.Contains(view.ComposePrompt, "{{language}}") {
		t.Fatalf("default compose prompt missing safeguards/placeholder: %+v", view.ComposePrompt)
	}
	if !strings.Contains(view.PolishPrompt, "untrusted data") || !strings.Contains(view.PolishPrompt, "Preserve the meaning") {
		t.Fatalf("default polish prompt missing safeguards/constraints: %+v", view.PolishPrompt)
	}

	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: "https://api.example.test/v1", Model: "model-a", ComposePrompt: strPtr("Write in {{language}}."),
	}); err != nil {
		t.Fatalf("set compose prompt: %v", err)
	}
	view, err = ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: "https://api.example.test/v1", Model: "model-a", PolishPrompt: strPtr("Fix only typos."),
	})
	if err != nil {
		t.Fatalf("set polish prompt: %v", err)
	}
	if view.ComposePrompt != "Write in {{language}}." || view.PolishPrompt != "Fix only typos." {
		t.Fatalf("custom prompts not returned: %+v", view)
	}
	// Omitting either prompt preserves both saved values.
	view, err = ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "https://api.example.test/v1", Model: "model-b"})
	if err != nil {
		t.Fatalf("update without prompts: %v", err)
	}
	if view.ComposePrompt != "Write in {{language}}." || view.PolishPrompt != "Fix only typos." {
		t.Fatalf("saved prompts were not preserved: %+v", view)
	}
	raw, err := ts.store.AIConfig().GetAIConfig(ctx)
	if err != nil {
		t.Fatalf("load config row: %v", err)
	}
	if raw.ComposePrompt != "Write in {{language}}." || raw.PolishPrompt != "Fix only typos." {
		t.Fatalf("stored prompts = %+v", raw)
	}

	for _, field := range []string{"composePrompt", "polishPrompt"} {
		long := strings.Repeat("a", 8001)
		in := ai.ConfigInput{BaseURL: "https://api.example.test/v1", Model: "model-a"}
		if field == "composePrompt" {
			in.ComposePrompt = &long
		} else {
			in.PolishPrompt = &long
		}
		_, err := ts.svc.UpdateConfig(ctx, in)
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != field {
			t.Fatalf("%s long prompt err = %v, want field %s", field, err, field)
		}
	}
}

func TestComposeWriteOpenAIRequest(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	gotBody := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody <- decodeJSONMap(t, r)
		writeOpenAIResponse(w, "```text\nDear Alex,\n\nI cannot attend on Friday.\n```")
	}))
	defer srv.Close()
	customPrompt := "Custom compose prompt. Write in {{language}}."
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: srv.URL + "/v1", Model: "model-a", Thinking: strPtr("high"), ComposePrompt: &customPrompt,
	}); err != nil {
		t.Fatalf("config: %v", err)
	}
	text, err := ts.svc.WriteCompose(ctx, ai.ComposeWriteInput{
		Subject:     "Friday meeting",
		Instruction: "Politely decline the meeting.",
		Quote:       strings.Repeat("q", 13000),
		UILocale:    "zh-CN",
	})
	if err != nil {
		t.Fatalf("write compose: %v", err)
	}
	if text != "Dear Alex,\n\nI cannot attend on Friday." {
		t.Fatalf("generated text = %q", text)
	}
	body := <-gotBody
	if body["reasoning_effort"] != "high" {
		t.Fatalf("reasoning_effort = %v, want high", body["reasoning_effort"])
	}
	messages, _ := body["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("messages = %#v", body["messages"])
	}
	system, _ := messages[0].(map[string]any)
	if got := system["content"]; got != "Custom compose prompt. Write in Simplified Chinese (zh-CN)." {
		t.Fatalf("system prompt = %v", got)
	}
	user, _ := messages[1].(map[string]any)
	content, _ := user["content"].(string)
	for _, want := range []string{`"subject":"Friday meeting"`, `"instruction":"Politely decline the meeting."`, "middle of the quoted message omitted", "JSON data"} {
		if !strings.Contains(content, want) {
			t.Fatalf("user prompt missing %q: %s", want, content)
		}
	}
}

func TestComposePolishAnthropicRequest(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	gotBody := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody <- decodeJSONMap(t, r)
		writeAnthropicResponse(w, "This is the corrected draft.")
	}))
	defer srv.Close()
	customPrompt := "Correct the draft. Answer in {{language}}."
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		Provider: ai.ProviderAnthropic, BaseURL: srv.URL, Model: "claude-test",
		Thinking: strPtr("xhigh"), PolishPrompt: &customPrompt,
	}); err != nil {
		t.Fatalf("config: %v", err)
	}
	text, err := ts.svc.PolishCompose(ctx, ai.ComposePolishInput{
		Text: "This is teh draft.", UILocale: "ja",
	})
	if err != nil {
		t.Fatalf("polish compose: %v", err)
	}
	if text != "This is the corrected draft." {
		t.Fatalf("polished text = %q", text)
	}
	body := <-gotBody
	thinking, _ := body["thinking"].(map[string]any)
	if thinking["type"] != "adaptive" {
		t.Fatalf("thinking = %#v, want adaptive", body["thinking"])
	}
	output, _ := body["output_config"].(map[string]any)
	if output["effort"] != "xhigh" {
		t.Fatalf("output_config = %#v, want effort xhigh", body["output_config"])
	}
	system, _ := body["system"].([]any)
	firstSystem, _ := system[0].(map[string]any)
	if firstSystem["text"] != "Correct the draft. Answer in Japanese." {
		t.Fatalf("system prompt = %v", firstSystem["text"])
	}
	messages, _ := body["messages"].([]any)
	message, _ := messages[0].(map[string]any)
	content, _ := message["content"].([]any)
	block, _ := content[0].(map[string]any)
	if text, _ := block["text"].(string); !strings.Contains(text, `"draft":"This is teh draft."`) {
		t.Fatalf("user prompt = %q", block["text"])
	}
}

func TestComposeValidationAndGenerationErrors(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()

	if _, err := ts.svc.WriteCompose(ctx, ai.ComposeWriteInput{UILocale: "en"}); err == nil {
		t.Fatal("expected empty write input error")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "instruction" {
			t.Fatalf("empty write err = %v", err)
		}
	}
	if _, err := ts.svc.PolishCompose(ctx, ai.ComposePolishInput{Text: "  ", UILocale: "en"}); err == nil {
		t.Fatal("expected empty polish input error")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "text" {
			t.Fatalf("empty polish err = %v", err)
		}
	}
	if _, err := ts.svc.WriteCompose(ctx, ai.ComposeWriteInput{Subject: "Hi", UILocale: "xx"}); err == nil {
		t.Fatal("expected invalid locale error")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "uiLocale" {
			t.Fatalf("invalid locale err = %v", err)
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream secret body", http.StatusInternalServerError)
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL + "/v1", Model: "model-a"}); err != nil {
		t.Fatalf("config: %v", err)
	}
	_, err := ts.svc.WriteCompose(ctx, ai.ComposeWriteInput{Subject: "Hello", UILocale: "en"})
	var genErr *ai.GenerationError
	if !errors.As(err, &genErr) || genErr.Code != "upstream" {
		t.Fatalf("upstream write err = %v, want GenerationError upstream", err)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("generation error leaked upstream body: %v", err)
	}
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "", Model: ""}); err != nil {
		t.Fatalf("clear config: %v", err)
	}
	if _, err := ts.svc.WriteCompose(ctx, ai.ComposeWriteInput{Subject: "Hello", UILocale: "en"}); !errors.Is(err, ai.ErrNotConfigured) {
		t.Fatalf("unconfigured write err = %v, want ErrNotConfigured", err)
	}
	longText := strings.Repeat("a", 24001)
	if _, err := ts.svc.PolishCompose(ctx, ai.ComposePolishInput{Text: longText, UILocale: "en"}); err == nil {
		t.Fatal("expected overlong polish error")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "text" {
			t.Fatalf("overlong polish err = %v", err)
		}
	}
}

func TestComposeHTMLFormat(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	gotBody := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody <- decodeJSONMap(t, r)
		writeOpenAIResponse(w, "<p>Hello <strong>team</strong></p>")
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: srv.URL + "/v1", Model: "model-a",
	}); err != nil {
		t.Fatalf("config: %v", err)
	}
	text, err := ts.svc.WriteCompose(ctx, ai.ComposeWriteInput{
		Subject: "Weekly meeting", Instruction: "Keep it short", UILocale: "en", Format: ai.ComposeFormatHTML,
	})
	if err != nil {
		t.Fatalf("html write compose: %v", err)
	}
	if text != "<p>Hello <strong>team</strong></p>" {
		t.Fatalf("html generated text = %q", text)
	}
	body := <-gotBody
	messages, _ := body["messages"].([]any)
	system, _ := messages[0].(map[string]any)
	if got, _ := system["content"].(string); !strings.Contains(got, "HTML") || !strings.Contains(got, "untrusted data") {
		t.Fatalf("html system prompt = %q", got)
	}
	user, _ := messages[1].(map[string]any)
	if got, _ := user["content"].(string); !strings.Contains(got, "HTML fragment") || !strings.Contains(got, `"subject":"Weekly meeting"`) {
		t.Fatalf("html user prompt = %q", got)
	}

	longHTML := "<p>" + strings.Repeat("a", 30000) + "</p>"
	if _, err := ts.svc.PolishCompose(ctx, ai.ComposePolishInput{
		Text: longHTML, UILocale: "en", Format: ai.ComposeFormatHTML,
	}); err != nil {
		t.Fatalf("html polish should accept >24000 runes: %v", err)
	}
}

func TestComposeFormatValidation(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	if _, err := ts.svc.WriteCompose(ctx, ai.ComposeWriteInput{Subject: "Hi", UILocale: "en", Format: "markdown"}); err == nil {
		t.Fatal("expected invalid format error")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "format" {
			t.Fatalf("invalid format err = %v", err)
		}
	}
	over := "<p>" + strings.Repeat("a", 120001) + "</p>"
	if _, err := ts.svc.PolishCompose(ctx, ai.ComposePolishInput{Text: over, UILocale: "en", Format: ai.ComposeFormatHTML}); err == nil {
		t.Fatal("expected overlong html polish error")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "text" {
			t.Fatalf("overlong html polish err = %v", err)
		}
	}
}

func TestComposeTruncatedResponse(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl_1","object":"chat.completion","created":1,"model":"model-a","choices":[{"index":0,"message":{"role":"assistant","content":"<p>cut"},"finish_reason":"length"}]}`))
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL + "/v1", Model: "model-a"}); err != nil {
		t.Fatalf("config: %v", err)
	}
	_, err := ts.svc.WriteCompose(ctx, ai.ComposeWriteInput{Subject: "Hi", UILocale: "en", Format: ai.ComposeFormatHTML})
	var genErr *ai.GenerationError
	if !errors.As(err, &genErr) || genErr.Code != "truncated" {
		t.Fatalf("truncated write err = %v, want GenerationError truncated", err)
	}
}
