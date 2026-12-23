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
	if doc["configured"] != false || doc["summaryLanguage"] != "zh-CN" || doc["apiKeyConfigured"] != false {
		t.Fatalf("unexpected default config: %v", doc)
	}
	if prompt, _ := doc["systemPrompt"].(string); !strings.Contains(prompt, "untrusted data") {
		t.Fatalf("default config missing systemPrompt: %v", doc)
	}

	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "not a url", "model": "m", "summaryLanguage": "zh-CN",
	}, true, true)
	mailTestWantStatus(t, "config invalid url", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "config invalid url", mailTestJSON(t, "config invalid url", body)); !fields["baseUrl"] {
		t.Fatalf("missing baseUrl field error: %v", fields)
	}

	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "test-model",
		"summaryLanguage": "zh-CN", "apiKey": "sk-test-secret",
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
		"baseUrl": "https://api.example.test/v1", "model": "test-model-2", "summaryLanguage": "en",
	}, true, true)
	mailTestWantStatus(t, "config update without key", status, http.StatusOK, body)
	doc = mailTestJSON(t, "config update without key", body)
	if doc["apiKeyConfigured"] != true || doc["summaryLanguage"] != "en" || doc["model"] != "test-model-2" {
		t.Fatalf("unexpected updated config: %v", doc)
	}

	customPrompt := "Summarize this message in two sentences."
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "test-model-2", "summaryLanguage": "en",
		"systemPrompt": customPrompt,
	}, true, true)
	mailTestWantStatus(t, "config update system prompt", status, http.StatusOK, body)
	doc = mailTestJSON(t, "config update system prompt", body)
	if doc["systemPrompt"] != customPrompt {
		t.Fatalf("unexpected system prompt: %v", doc)
	}

	// Omitting systemPrompt preserves the saved prompt.
	status, _, body = env.do(http.MethodPut, "/api/ai/config", map[string]any{
		"baseUrl": "https://api.example.test/v1", "model": "test-model-3", "summaryLanguage": "en",
	}, true, true)
	mailTestWantStatus(t, "config update without system prompt", status, http.StatusOK, body)
	doc = mailTestJSON(t, "config update without system prompt", body)
	if doc["systemPrompt"] != customPrompt {
		t.Fatalf("system prompt was not preserved: %v", doc)
	}

	missingID := domain.MessageID("mb_missing", "p1")
	status, _, body = env.do(http.MethodGet, "/api/messages/"+missingID+"/summary", nil, true, false)
	mailTestWantStatus(t, "summary missing message", status, http.StatusNotFound, body)
	status, _, body = env.do(http.MethodPost, "/api/messages/"+missingID+"/summary", map[string]any{}, true, true)
	mailTestWantStatus(t, "summary start missing message", status, http.StatusNotFound, body)
}
