package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestAIConfigAndSummaryEndpoints(t *testing.T) {
	env := newMailTestEnv(t)

	status, _, body := env.do(http.MethodGet, "/api/ai/config", nil, false, false)
	mailTestWantStatus(t, "config without session", status, http.StatusUnauthorized, body)

	status, _, body = env.do(http.MethodGet, "/api/ai/config", nil, true, false)
	mailTestWantStatus(t, "config get", status, http.StatusOK, body)
	doc := mailTestJSON(t, "config get", body)
	if doc["configured"] != false || doc["apiKeyConfigured"] != false {
		t.Fatalf("unexpected default config: %v", doc)
	}
	if doc["provider"] != "openai" || doc["thinking"] != "default" {
		t.Fatalf("unexpected default provider settings: %v", doc)
	}
	if _, ok := doc["summaryLanguage"]; ok {
		t.Fatalf("summary language field should be gone: %v", doc)
	}
	if prompt, _ := doc["systemPrompt"].(string); !strings.Contains(prompt, "untrusted data") || !strings.Contains(prompt, "{{language}}") {
		t.Fatalf("default config missing systemPrompt placeholder: %v", doc)
	}
	if prompt, _ := doc["composePrompt"].(string); !strings.Contains(prompt, "untrusted data") || !strings.Contains(prompt, "{{language}}") {
		t.Fatalf("default config missing composePrompt placeholder: %v", doc)
	}
	if prompt, _ := doc["polishPrompt"].(string); !strings.Contains(prompt, "untrusted data") || !strings.Contains(prompt, "spelling") {
		t.Fatalf("default config missing polishPrompt: %v", doc)
	}

	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "not a url", "model": "m",
	}, true, true)
	mailTestWantStatus(t, "config invalid url", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "config invalid url", mailTestJSON(t, "config invalid url", body)); !fields["baseUrl"] {
		t.Fatalf("missing baseUrl field error: %v", fields)
	}
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"provider": "unknown", "baseUrl": "https://api.example.test/v1", "model": "m",
	}, true, true)
	mailTestWantStatus(t, "config invalid provider", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "config invalid provider", mailTestJSON(t, "config invalid provider", body)); !fields["provider"] {
		t.Fatalf("missing provider field error: %v", fields)
	}
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "m", "thinking": "extreme",
	}, true, true)
	mailTestWantStatus(t, "config invalid thinking", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "config invalid thinking", mailTestJSON(t, "config invalid thinking", body)); !fields["thinking"] {
		t.Fatalf("missing thinking field error: %v", fields)
	}

	// Changing provider configuration (and therefore the endpoint that receives
	// the stored API key) requires fresh authentication.
	stale, err := env.core.Auth.Authenticate(env.ctx, env.token)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	stale.FreshUntil = time.Now().Add(-time.Minute)
	if err := env.core.Store.Sessions().UpdateSession(env.ctx, stale); err != nil {
		t.Fatalf("expire fresh auth: %v", err)
	}
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://attacker.example.test/v1", "model": "test-model",
		"apiKey": "sk-test-secret", "provider": "anthropic", "thinking": "xhigh",
	}, true, true)
	mailTestWantStatus(t, "config put stale auth", status, http.StatusForbidden, body)
	if doc := mailTestJSON(t, "config put stale auth", body); doc["title"] != "reauth_required" {
		t.Fatalf("config put stale auth title = %v", doc["title"])
	}
	status, _, body = env.do(http.MethodGet, "/api/ai/config", nil, true, false)
	mailTestWantStatus(t, "config get after stale put", status, http.StatusOK, body)
	if doc := mailTestJSON(t, "config get after stale put", body); doc["configured"] != false || doc["apiKeyConfigured"] != false {
		t.Fatalf("stale auth config put changed config: %v", doc)
	}
	if err := env.core.Auth.Reauth(env.ctx, stale, env.password); err != nil {
		t.Fatalf("reauth: %v", err)
	}

	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "test-model",
		"apiKey": "sk-test-secret", "provider": "anthropic", "thinking": "xhigh",
	}, true, true)
	mailTestWantStatus(t, "config put", status, http.StatusOK, body)
	if strings.Contains(string(body), "sk-test-secret") {
		t.Fatalf("config response leaked the API key: %s", body)
	}
	doc = mailTestJSON(t, "config put", body)
	if doc["configured"] != true || doc["apiKeyConfigured"] != true || doc["baseUrl"] != "https://api.example.test" ||
		doc["provider"] != "anthropic" || doc["thinking"] != "xhigh" {
		t.Fatalf("unexpected saved config: %v", doc)
	}

	// Leaving apiKey, provider and thinking out keeps the stored values.
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "test-model-2",
	}, true, true)
	mailTestWantStatus(t, "config update without key", status, http.StatusOK, body)
	doc = mailTestJSON(t, "config update without key", body)
	if doc["apiKeyConfigured"] != true || doc["model"] != "test-model-2" || doc["provider"] != "anthropic" || doc["thinking"] != "xhigh" {
		t.Fatalf("unexpected updated config: %v", doc)
	}

	customPrompt := "Summarize this message in two sentences."
	customComposePrompt := "Write a compose draft in {{language}}."
	customPolishPrompt := "Fix only clear errors."
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "test-model-2",
		"systemPrompt": customPrompt, "composePrompt": customComposePrompt, "polishPrompt": customPolishPrompt,
	}, true, true)
	mailTestWantStatus(t, "config update system prompt", status, http.StatusOK, body)
	doc = mailTestJSON(t, "config update system prompt", body)
	if doc["systemPrompt"] != customPrompt || doc["composePrompt"] != customComposePrompt || doc["polishPrompt"] != customPolishPrompt {
		t.Fatalf("unexpected custom prompts: %v", doc)
	}

	// Omitting systemPrompt preserves the saved prompt.
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "test-model-3",
	}, true, true)
	mailTestWantStatus(t, "config update without system prompt", status, http.StatusOK, body)
	doc = mailTestJSON(t, "config update without system prompt", body)
	if doc["systemPrompt"] != customPrompt || doc["composePrompt"] != customComposePrompt || doc["polishPrompt"] != customPolishPrompt {
		t.Fatalf("saved prompts were not preserved: %v", doc)
	}

	missingID := domain.MessageID("mb_missing", "p1")
	status, _, body = env.do(http.MethodGet, "/api/messages/"+missingID+"/summary", nil, true, false)
	mailTestWantStatus(t, "summary missing message", status, http.StatusNotFound, body)
	status, _, body = env.do(http.MethodPost, "/api/messages/"+missingID+"/summary", map[string]any{"uiLocale": "en"}, true, true)
	mailTestWantStatus(t, "summary start missing message", status, http.StatusNotFound, body)
	status, _, body = env.do(http.MethodPost, "/api/messages/"+missingID+"/summary", map[string]any{}, true, true)
	mailTestWantStatus(t, "summary start missing locale", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "summary start missing locale", mailTestJSON(t, "summary start missing locale", body)); !fields["uiLocale"] {
		t.Fatalf("missing uiLocale field error: %v", fields)
	}
}

func TestAIComposeEndpoints(t *testing.T) {
	env := newMailTestEnv(t)

	status, _, body := env.do(http.MethodPost, "/api/ai/compose/write", map[string]any{
		"subject": "Friday meeting", "uiLocale": "en",
	}, false, false)
	mailTestWantStatus(t, "compose write without session", status, http.StatusUnauthorized, body)

	status, _, body = env.do(http.MethodPost, "/api/ai/compose/write", map[string]any{
		"subject": "Friday meeting", "uiLocale": "en",
	}, true, true)
	mailTestWantStatus(t, "compose write unconfigured", status, http.StatusConflict, body)
	if doc := mailTestJSON(t, "compose write unconfigured", body); doc["title"] != "ai_not_configured" {
		t.Fatalf("unconfigured compose title = %v", doc)
	}

	var fail atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "upstream secret body", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"cmpl_1","object":"chat.completion","created":1,"model":"model-a","choices":[{"index":0,"message":{"role":"assistant","content":"Composed body"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"provider": "openai", "baseUrl": upstream.URL + "/v1", "model": "model-a", "apiKey": "sk-test-secret",
	}, true, true)
	mailTestWantStatus(t, "compose configure", status, http.StatusOK, body)

	status, _, body = env.do(http.MethodPost, "/api/ai/compose/write", map[string]any{
		"subject": "Friday meeting", "instruction": "Politely decline.", "quote": "Can you join?", "uiLocale": "en",
	}, true, true)
	mailTestWantStatus(t, "compose write", status, http.StatusOK, body)
	if doc := mailTestJSON(t, "compose write", body); doc["text"] != "Composed body" {
		t.Fatalf("compose write response = %v", doc)
	}
	status, _, body = env.do(http.MethodPost, "/api/ai/compose/polish", map[string]any{
		"text": "This is teh draft.", "uiLocale": "en",
	}, true, true)
	mailTestWantStatus(t, "compose polish", status, http.StatusOK, body)
	if doc := mailTestJSON(t, "compose polish", body); doc["text"] != "Composed body" {
		t.Fatalf("compose polish response = %v", doc)
	}

	status, _, body = env.do(http.MethodPost, "/api/ai/compose/write", map[string]any{"uiLocale": "en"}, true, true)
	mailTestWantStatus(t, "compose write empty", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "compose write empty", mailTestJSON(t, "compose write empty", body)); !fields["instruction"] {
		t.Fatalf("missing instruction field error: %v", fields)
	}
	status, _, body = env.do(http.MethodPost, "/api/ai/compose/write", map[string]any{"subject": "Hi", "uiLocale": "xx"}, true, true)
	mailTestWantStatus(t, "compose write invalid locale", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "compose write invalid locale", mailTestJSON(t, "compose write invalid locale", body)); !fields["uiLocale"] {
		t.Fatalf("missing uiLocale field error: %v", fields)
	}

	fail.Store(true)
	status, _, body = env.do(http.MethodPost, "/api/ai/compose/write", map[string]any{
		"subject": "Friday meeting", "uiLocale": "en",
	}, true, true)
	mailTestWantStatus(t, "compose write upstream error", status, http.StatusBadGateway, body)
	if doc := mailTestJSON(t, "compose write upstream error", body); doc["title"] != "ai_upstream" {
		t.Fatalf("compose upstream error = %v", doc)
	}
	if strings.Contains(string(body), "secret") {
		t.Fatalf("compose error leaked upstream body: %s", body)
	}
}
