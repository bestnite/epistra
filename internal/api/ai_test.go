package api

import (
	"net/http"
	"strings"
	"testing"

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
	if _, ok := doc["summaryLanguage"]; ok {
		t.Fatalf("summary language field should be gone: %v", doc)
	}
	if prompt, _ := doc["systemPrompt"].(string); !strings.Contains(prompt, "untrusted data") || !strings.Contains(prompt, "{{language}}") {
		t.Fatalf("default config missing systemPrompt placeholder: %v", doc)
	}

	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "not a url", "model": "m",
	}, true, true)
	mailTestWantStatus(t, "config invalid url", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "config invalid url", mailTestJSON(t, "config invalid url", body)); !fields["baseUrl"] {
		t.Fatalf("missing baseUrl field error: %v", fields)
	}

	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "test-model",
		"apiKey": "sk-test-secret",
	}, true, true)
	mailTestWantStatus(t, "config put", status, http.StatusOK, body)
	if strings.Contains(string(body), "sk-test-secret") {
		t.Fatalf("config response leaked the API key: %s", body)
	}
	doc = mailTestJSON(t, "config put", body)
	if doc["configured"] != true || doc["apiKeyConfigured"] != true || doc["baseUrl"] != "https://api.example.test/v1" {
		t.Fatalf("unexpected saved config: %v", doc)
	}

	// Leaving apiKey out keeps the stored key.
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "test-model-2",
	}, true, true)
	mailTestWantStatus(t, "config update without key", status, http.StatusOK, body)
	doc = mailTestJSON(t, "config update without key", body)
	if doc["apiKeyConfigured"] != true || doc["model"] != "test-model-2" {
		t.Fatalf("unexpected updated config: %v", doc)
	}

	customPrompt := "Summarize this message in two sentences."
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "test-model-2",
		"systemPrompt": customPrompt,
	}, true, true)
	mailTestWantStatus(t, "config update system prompt", status, http.StatusOK, body)
	doc = mailTestJSON(t, "config update system prompt", body)
	if doc["systemPrompt"] != customPrompt {
		t.Fatalf("unexpected system prompt: %v", doc)
	}

	// Omitting systemPrompt preserves the saved prompt.
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "test-model-3",
	}, true, true)
	mailTestWantStatus(t, "config update without system prompt", status, http.StatusOK, body)
	doc = mailTestJSON(t, "config update without system prompt", body)
	if doc["systemPrompt"] != customPrompt {
		t.Fatalf("system prompt was not preserved: %v", doc)
	}

	missingID := domain.MessageID("mb_missing", "p1")
	status, _, body = env.do(http.MethodGet, "/api/messages/"+missingID+"/summary", nil, true, false)
	mailTestWantStatus(t, "summary missing locale", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "summary missing locale", mailTestJSON(t, "summary missing locale", body)); !fields["uiLocale"] {
		t.Fatalf("missing uiLocale field error: %v", fields)
	}
	status, _, body = env.do(http.MethodGet, "/api/messages/"+missingID+"/summary?uiLocale=en", nil, true, false)
	mailTestWantStatus(t, "summary missing message", status, http.StatusNotFound, body)
	status, _, body = env.do(http.MethodPost, "/api/messages/"+missingID+"/summary", map[string]any{"uiLocale": "en"}, true, true)
	mailTestWantStatus(t, "summary start missing message", status, http.StatusNotFound, body)
}
