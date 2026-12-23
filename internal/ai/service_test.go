package ai_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/ai"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/reader"
	"mail/internal/store"
)

type fakeReader struct {
	mu       sync.Mutex
	contents map[string]string
	calls    int
}

func (f *fakeReader) PlainContent(ctx context.Context, messageID string) (*reader.PlainContent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	text, ok := f.contents[messageID]
	if !ok {
		return nil, domain.Errorf(domain.ErrNotFound, "message not found")
	}
	return &reader.PlainContent{
		MailboxID: "mb1", MessageID: messageID, Subject: "Quarterly report",
		FromName: "Alice", FromAddress: "alice@example.test",
		Date: time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC), Text: text,
	}, nil
}

func (f *fakeReader) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

type testService struct {
	svc    *ai.Service
	store  domain.Store
	broker *events.Broker
	reader *fakeReader
}

func newTestService(t *testing.T) *testService {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "mail.db"), 2)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cipher, err := crypto.NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	broker := events.New()
	fr := &fakeReader{contents: map[string]string{"m_one": "Body for m_one", "m_second": "Different body"}}
	svc := ai.New(ai.Config{Store: st, Reader: fr, Cipher: cipher, Events: broker})
	return &testService{svc: svc, store: st, broker: broker, reader: fr}
}

func strPtr(v string) *string { return &v }

func waitSummary(t *testing.T, svc *ai.Service, id string, want func(*ai.SummaryView) bool) *ai.SummaryView {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last *ai.SummaryView
	var lastErr error
	for time.Now().Before(deadline) {
		last, lastErr = svc.GetSummary(context.Background(), id)
		if lastErr == nil && want(last) {
			return last
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("summary did not reach expected state: last=%+v err=%v", last, lastErr)
	return nil
}

func writeOpenAIResponse(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"id":"cmpl_1","object":"chat.completion","created":1,"model":"model-a","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, content)
}

func writeAnthropicResponse(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-test",`+
		`"content":[{"type":"thinking","thinking":"hidden","signature":"sig"},{"type":"text","text":%q}],`+
		`"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":5}}`, content)
}

func decodeJSONMap(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
		t.Fatalf("decode request body: %v", err)
	}
	return out
}

func openAIUserContent(t *testing.T, body map[string]any) string {
	t.Helper()
	messages, _ := body["messages"].([]any)
	if len(messages) < 2 {
		t.Fatalf("messages = %#v", body["messages"])
	}
	last, _ := messages[len(messages)-1].(map[string]any)
	content, _ := last["content"].(string)
	return content
}

func TestConfigValidationAndSecrecy(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()

	view, err := ts.svc.GetConfig(ctx)
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if view.Configured || view.APIKeyConfigured || view.Provider != ai.ProviderOpenAI || view.Thinking != "default" {
		t.Fatalf("unexpected default view: %+v", view)
	}
	if !strings.Contains(view.SystemPrompt, "untrusted data") || !strings.Contains(view.SystemPrompt, `Each bullet must start with "- "`) {
		t.Fatalf("default system prompt missing from view: %+v", view)
	}
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "ftp://bad.test", Model: "m"}); err == nil {
		t.Fatal("expected invalid base URL error")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "baseUrl" {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{Provider: "other", BaseURL: "https://api.example.test/v1", Model: "m"}); err == nil {
		t.Fatal("expected invalid provider error")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "provider" {
			t.Fatalf("unexpected provider error: %v", err)
		}
	}
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "https://api.example.test/v1", Model: "m", Thinking: strPtr("extreme")}); err == nil {
		t.Fatal("expected invalid thinking error")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "thinking" {
			t.Fatalf("unexpected thinking error: %v", err)
		}
	}
	longPrompt := strings.Repeat("a", 8001)
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "https://api.example.test/v1/", Model: "model-a", SystemPrompt: &longPrompt}); err == nil {
		t.Fatal("expected invalid system prompt error")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "systemPrompt" {
			t.Fatalf("unexpected system prompt error: %v", err)
		}
	}
	view, err = ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: "https://api.example.test/v1/", Model: "model-a", APIKey: "sk-secret", Thinking: strPtr("xhigh"),
	})
	if err != nil {
		t.Fatalf("update config: %v", err)
	}
	if view.Provider != ai.ProviderOpenAI || view.BaseURL != "https://api.example.test/v1" || !view.Configured ||
		!view.APIKeyConfigured || view.Thinking != "xhigh" {
		t.Fatalf("unexpected view: %+v", view)
	}
	raw, err := ts.store.AIConfig().GetAIConfig(ctx)
	if err != nil {
		t.Fatalf("load config row: %v", err)
	}
	if raw.APIKeyCipher == "" || strings.Contains(raw.APIKeyCipher, "sk-secret") {
		t.Fatalf("api key must be stored encrypted, got %q", raw.APIKeyCipher)
	}
	if raw.Provider != ai.ProviderOpenAI || raw.Thinking != "xhigh" {
		t.Fatalf("stored provider settings = %+v", raw)
	}
	// Leaving the key empty preserves the stored ciphertext and settings.
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "https://api.example.test/v1", Model: "model-b"}); err != nil {
		t.Fatalf("update without key: %v", err)
	}
	raw, _ = ts.store.AIConfig().GetAIConfig(ctx)
	if raw.APIKeyCipher == "" || raw.Thinking != "xhigh" || raw.Provider != ai.ProviderOpenAI {
		t.Fatalf("settings were not preserved: %+v", raw)
	}
	view, err = ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "https://api.example.test/v1", Model: "model-b", ClearAPIKey: true, Thinking: strPtr("")})
	if err != nil {
		t.Fatalf("clear key: %v", err)
	}
	if view.APIKeyConfigured || view.Thinking != "default" {
		t.Fatalf("key was not cleared or empty thinking was not normalized to default: %+v", view)
	}

	// The Anthropic base URL uses the SDK's own v1/messages path, so a pasted
	// /v1 suffix is removed to avoid a doubled version segment.
	view, err = ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		Provider: ai.ProviderAnthropic, BaseURL: "https://api.anthropic.test/v1/", Model: "claude-test",
	})
	if err != nil {
		t.Fatalf("update anthropic config: %v", err)
	}
	if view.Provider != ai.ProviderAnthropic || view.BaseURL != "https://api.anthropic.test" {
		t.Fatalf("unexpected anthropic view: %+v", view)
	}

	customPrompt := "Reply with exactly one sentence."
	view, err = ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: "https://api.example.test/v1", Model: "model-b", SystemPrompt: &customPrompt,
	})
	if err != nil {
		t.Fatalf("update custom prompt: %v", err)
	}
	if view.SystemPrompt != customPrompt {
		t.Fatalf("system prompt = %q, want %q", view.SystemPrompt, customPrompt)
	}
	raw, _ = ts.store.AIConfig().GetAIConfig(ctx)
	if raw.SummaryPrompt != customPrompt {
		t.Fatalf("stored system prompt = %q, want %q", raw.SummaryPrompt, customPrompt)
	}
	// Omitting the field preserves the saved prompt.
	view, err = ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "https://api.example.test/v1", Model: "model-b"})
	if err != nil {
		t.Fatalf("update without prompt: %v", err)
	}
	if view.SystemPrompt != customPrompt {
		t.Fatalf("omitted field replaced system prompt: %q", view.SystemPrompt)
	}
	// An empty value restores the built-in prompt.
	emptyPrompt := ""
	view, err = ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "https://api.example.test/v1", Model: "model-b", SystemPrompt: &emptyPrompt})
	if err != nil {
		t.Fatalf("reset system prompt: %v", err)
	}
	if !strings.Contains(view.SystemPrompt, "untrusted data") {
		t.Fatalf("system prompt was not reset: %q", view.SystemPrompt)
	}
	raw, _ = ts.store.AIConfig().GetAIConfig(ctx)
	if raw.SummaryPrompt != "" {
		t.Fatalf("reset did not store an empty override: %q", raw.SummaryPrompt)
	}
}

func TestCustomSummaryPromptIsUsedForGeneration(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	var gotSystem atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body := decodeJSONMap(t, r)
		messages, _ := body["messages"].([]any)
		if len(messages) > 0 {
			first, _ := messages[0].(map[string]any)
			if content, ok := first["content"].(string); ok {
				gotSystem.Store(content)
			}
		}
		writeOpenAIResponse(w, "- one point")
	}))
	defer srv.Close()

	customPrompt := "Summarize the email for a busy engineer. Preserve every deadline."
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: srv.URL + "/v1", Model: "model-a", SystemPrompt: &customPrompt,
	}); err != nil {
		t.Fatalf("config: %v", err)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	system, _ := gotSystem.Load().(string)
	if system != customPrompt {
		t.Fatalf("custom system prompt = %q, want exactly %q", system, customPrompt)
	}
	if strings.Contains(system, "untrusted data") {
		t.Fatalf("default system prompt leaked into custom prompt: %q", system)
	}
}

func TestSummaryLifecycleAndCaching(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	var calls atomic.Int32
	var gotAuth, gotModel, gotBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		gotAuth.Store(r.Header.Get("Authorization"))
		body := decodeJSONMap(t, r)
		model, _ := body["model"].(string)
		gotModel.Store(model)
		gotBody.Store(openAIUserContent(t, body))
		if effort, _ := body["reasoning_effort"].(string); effort != "high" {
			t.Errorf("reasoning_effort = %q, want high", effort)
		}
		if _, ok := body["temperature"]; ok {
			t.Errorf("temperature must be omitted: %v", body["temperature"])
		}
		if call == 1 {
			writeOpenAIResponse(w, "- first point\n- second point")
			return
		}
		writeOpenAIResponse(w, "- regenerated")
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: srv.URL + "/v1", Model: "model-a", APIKey: "sk-secret", Thinking: strPtr("high"),
	}); err != nil {
		t.Fatalf("config: %v", err)
	}

	view, err := ts.svc.StartSummary(ctx, "m_one", "en", false)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if view.State != ai.SummaryStateRunning {
		t.Fatalf("start state = %q, want running", view.State)
	}
	ready := waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	if ready.Summary == nil || ready.Summary.Text != "- first point\n- second point" || ready.Summary.Model != "model-a" || ready.Summary.UpdatedAt.IsZero() {
		t.Fatalf("unexpected ready view: %+v", ready)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	if auth, _ := gotAuth.Load().(string); auth != "Bearer sk-secret" {
		t.Fatalf("authorization = %q", auth)
	}
	if model, _ := gotModel.Load().(string); model != "model-a" {
		t.Fatalf("model = %q", model)
	}
	if body, _ := gotBody.Load().(string); !strings.Contains(body, "Body for m_one") || !strings.Contains(body, "Quarterly report") {
		t.Fatalf("prompt missing message content: %q", body)
	}

	// A stored summary is returned without calling upstream again.
	view, err = ts.svc.StartSummary(ctx, "m_one", "en", false)
	if err != nil {
		t.Fatalf("cached start: %v", err)
	}
	if view.State != ai.SummaryStateReady || calls.Load() != 1 {
		t.Fatalf("cache not honored: state=%q calls=%d", view.State, calls.Load())
	}

	// Manual regeneration overwrites the single stored row.
	view, err = ts.svc.StartSummary(ctx, "m_one", "en", true)
	if err != nil {
		t.Fatalf("regenerate: %v", err)
	}
	if view.State != ai.SummaryStateRunning {
		t.Fatalf("regenerate state = %q", view.State)
	}
	regenerated := waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool {
		return v.State == ai.SummaryStateReady && v.Summary != nil && v.Summary.Text == "- regenerated"
	})
	if regenerated.Summary == nil || regenerated.Summary.Model != "model-a" || calls.Load() != 2 {
		t.Fatalf("unexpected regenerated view: %+v calls=%d", regenerated, calls.Load())
	}

	// Changing the body never hides or regenerates the stored summary.
	ts.reader.mu.Lock()
	ts.reader.contents["m_one"] = "Changed body"
	ts.reader.mu.Unlock()
	view, err = ts.svc.GetSummary(ctx, "m_one")
	if err != nil {
		t.Fatalf("get after body change: %v", err)
	}
	if view.State != ai.SummaryStateReady || view.Summary == nil || view.Summary.Text != "- regenerated" {
		t.Fatalf("stored summary changed with body: %+v", view)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", false); err != nil {
		t.Fatalf("start after body change: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("body change triggered regeneration: calls=%d", calls.Load())
	}

	// Changing model, prompt or provider settings does not touch the summary.
	changedPrompt := "Summarize differently."
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: srv.URL + "/v1", Model: "model-b", SystemPrompt: &changedPrompt,
	}); err != nil {
		t.Fatalf("update config: %v", err)
	}
	view, err = ts.svc.GetSummary(ctx, "m_one")
	if err != nil {
		t.Fatalf("get after config change: %v", err)
	}
	if view.State != ai.SummaryStateReady || view.Summary == nil || view.Summary.Text != "- regenerated" || view.Summary.Model != "model-a" {
		t.Fatalf("stored summary changed with config: %+v", view)
	}
	stored, err := ts.store.AISummaries().GetAISummary(ctx, "m_one")
	if err != nil {
		t.Fatalf("load stored summary: %v", err)
	}
	if stored.Model != "model-a" || stored.Summary != "- regenerated" {
		t.Fatalf("stored row = %+v", stored)
	}

	// Disabling the provider hides nothing that was already stored.
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "", Model: "model-b"}); err != nil {
		t.Fatalf("disable config: %v", err)
	}
	view, err = ts.svc.GetSummary(ctx, "m_one")
	if err != nil {
		t.Fatalf("get after disabling: %v", err)
	}
	if !view.Available || view.State != ai.SummaryStateReady || view.Summary == nil {
		t.Fatalf("stored summary hidden after disabling provider: %+v", view)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", true); !errors.Is(err, ai.ErrNotConfigured) {
		t.Fatalf("regenerate without config err = %v, want ErrNotConfigured", err)
	}
}

func TestDefaultOpenAIRequestOmitsReasoningAndTemperature(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	var gotBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeJSONMap(t, r)
		gotBody.Store(body)
		writeOpenAIResponse(w, "- point")
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL + "/v1", Model: "model-a"}); err != nil {
		t.Fatalf("config: %v", err)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	body, _ := gotBody.Load().(map[string]any)
	if _, ok := body["reasoning_effort"]; ok {
		t.Fatalf("default request must omit reasoning_effort: %v", body["reasoning_effort"])
	}
	if _, ok := body["temperature"]; ok {
		t.Fatalf("request must omit temperature: %v", body["temperature"])
	}
}

func TestOpenAIThinkingLevelsMapping(t *testing.T) {
	for _, level := range []string{"default", "none", "low", "medium", "high", "xhigh", "max"} {
		t.Run(level, func(t *testing.T) {
			ts := newTestService(t)
			ctx := context.Background()
			gotEffort := make(chan string, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := decodeJSONMap(t, r)
				if effort, ok := body["reasoning_effort"].(string); ok {
					gotEffort <- effort
				} else {
					gotEffort <- ""
				}
				writeOpenAIResponse(w, "- point")
			}))
			defer srv.Close()
			if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
				BaseURL: srv.URL + "/v1", Model: "model-a", Thinking: strPtr(level),
			}); err != nil {
				t.Fatalf("config: %v", err)
			}
			if _, err := ts.svc.StartSummary(ctx, "m_one", "en", false); err != nil {
				t.Fatalf("start: %v", err)
			}
			waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
			want := level
			if level == "default" {
				want = ""
			}
			if effort := <-gotEffort; effort != want {
				t.Fatalf("reasoning_effort = %q, want %q", effort, want)
			}
		})
	}
}

func TestSummaryFailureAndRecovery(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()

	view, err := ts.svc.GetSummary(ctx, "m_one")
	if err != nil {
		t.Fatalf("get unconfigured: %v", err)
	}
	if view.State != ai.SummaryStateIdle || view.Available {
		t.Fatalf("unexpected unconfigured view: %+v", view)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", false); !errors.Is(err, ai.ErrNotConfigured) {
		t.Fatalf("start unconfigured err = %v, want ErrNotConfigured", err)
	}

	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "upstream secret body", http.StatusInternalServerError)
			return
		}
		writeOpenAIResponse(w, "- kept summary")
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL + "/v1", Model: "model-a"}); err != nil {
		t.Fatalf("config: %v", err)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	ready := waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	if ready.Summary == nil || ready.Summary.Text != "- kept summary" {
		t.Fatalf("unexpected ready view: %+v", ready)
	}

	// A failed regeneration reports the failure without exposing upstream text
	// and keeps the previous stored summary.
	fail.Store(true)
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", true); err != nil {
		t.Fatalf("regenerate: %v", err)
	}
	failed := waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool {
		return v.State == ai.SummaryStateReady && v.Error == "upstream"
	})
	if failed.Summary == nil || failed.Summary.Text != "- kept summary" {
		t.Fatalf("previous summary not preserved after failure: %+v", failed)
	}
	if strings.Contains(failed.Error, "secret") {
		t.Fatalf("failure leaked upstream body: %q", failed.Error)
	}

	// Empty body is rejected before contacting upstream.
	ts.reader.mu.Lock()
	ts.reader.contents["m_empty"] = "   "
	ts.reader.mu.Unlock()
	if _, err := ts.svc.StartSummary(ctx, "m_empty", "en", false); !errors.Is(err, ai.ErrNoContent) {
		t.Fatalf("empty body err = %v, want ErrNoContent", err)
	}
}

func seedLocalMessage(t *testing.T, ts *testService, providerID string) string {
	t.Helper()
	id := domain.MessageID("mb1", providerID)
	now := time.Now().UTC()
	err := ts.store.Messages().UpsertMessage(context.Background(), &domain.MessageMeta{
		ID:          id,
		MailboxID:   "mb1",
		ProviderID:  providerID,
		Subject:     "Local message",
		FromAddress: "alice@example.test",
		ReceivedAt:  now,
		CachedAt:    now,
	})
	if err != nil {
		t.Fatalf("seed local message: %v", err)
	}
	return id
}

func setReaderContent(ts *testService, id, text string) {
	ts.reader.mu.Lock()
	ts.reader.contents[id] = text
	ts.reader.mu.Unlock()
}

func TestGetSummaryLocalMetadataAvoidsReaderAndModel(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	localID := seedLocalMessage(t, ts, "local-stored")

	// No summary and AI unconfigured: local metadata alone proves existence.
	view, err := ts.svc.GetSummary(ctx, localID)
	if err != nil {
		t.Fatalf("get unconfigured local summary: %v", err)
	}
	if view.State != ai.SummaryStateIdle || view.Available || view.Summary != nil {
		t.Fatalf("unexpected unconfigured local view: %+v", view)
	}
	if calls := ts.reader.Calls(); calls != 0 {
		t.Fatalf("reader loaded content for local metadata: calls=%d", calls)
	}

	// Stored summary is returned without loading content.
	now := time.Now().UTC()
	if err := ts.store.AISummaries().PutAISummary(ctx, &domain.AISummary{
		MailboxID: "mb1", MessageID: localID, Model: "model-a", Summary: "- stored",
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("store summary: %v", err)
	}
	before := ts.reader.Calls()
	view, err = ts.svc.GetSummary(ctx, localID)
	if err != nil {
		t.Fatalf("get stored local summary: %v", err)
	}
	if view.State != ai.SummaryStateReady || view.Summary == nil || view.Summary.Text != "- stored" {
		t.Fatalf("unexpected stored local view: %+v", view)
	}
	if calls := ts.reader.Calls(); calls != before {
		t.Fatalf("reader called for stored summary: calls=%d want=%d", calls, before)
	}

	// A running job is observed without another content load or model call.
	runningID := seedLocalMessage(t, ts, "local-running")
	setReaderContent(ts, runningID, "Body for running")
	var upstreamCalls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	released := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		entered <- struct{}{}
		<-release
		writeOpenAIResponse(w, "- running summary")
	}))
	defer srv.Close()
	defer func() {
		if !released {
			close(release)
		}
	}()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL + "/v1", Model: "model-a"}); err != nil {
		t.Fatalf("config running: %v", err)
	}
	if _, err := ts.svc.StartSummary(ctx, runningID, "en", false); err != nil {
		t.Fatalf("start running: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream call did not start")
	}
	before = ts.reader.Calls()
	modelCalls := upstreamCalls.Load()
	view, err = ts.svc.GetSummary(ctx, runningID)
	if err != nil {
		t.Fatalf("get running local summary: %v", err)
	}
	if view.State != ai.SummaryStateRunning || view.StartedAt == nil || view.Summary != nil {
		t.Fatalf("unexpected running local view: %+v", view)
	}
	if calls := ts.reader.Calls(); calls != before {
		t.Fatalf("reader called while job running: calls=%d want=%d", calls, before)
	}
	if calls := upstreamCalls.Load(); calls != modelCalls {
		t.Fatalf("GetSummary called the model: calls=%d want=%d", calls, modelCalls)
	}
	close(release)
	released = true
	waitSummary(t, ts.svc, runningID, func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })

	// A failed generation is reported without loading content or calling the model.
	failedID := seedLocalMessage(t, ts, "local-failed")
	setReaderContent(ts, failedID, "Body for failed")
	var failCalls atomic.Int32
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failCalls.Add(1)
		http.Error(w, "upstream secret body", http.StatusInternalServerError)
	}))
	defer failSrv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: failSrv.URL + "/v1", Model: "model-a"}); err != nil {
		t.Fatalf("config failed: %v", err)
	}
	if _, err := ts.svc.StartSummary(ctx, failedID, "en", false); err != nil {
		t.Fatalf("start failed: %v", err)
	}
	failed := waitSummary(t, ts.svc, failedID, func(v *ai.SummaryView) bool {
		return v.State == ai.SummaryStateIdle && v.Error != ""
	})
	if failed.Error != "upstream" {
		t.Fatalf("failure code = %q, want upstream", failed.Error)
	}
	before = ts.reader.Calls()
	modelCalls = failCalls.Load()
	view, err = ts.svc.GetSummary(ctx, failedID)
	if err != nil {
		t.Fatalf("get failed local summary: %v", err)
	}
	if view.State != ai.SummaryStateIdle || view.Error != "upstream" || view.Summary != nil {
		t.Fatalf("unexpected failed local view: %+v", view)
	}
	if calls := ts.reader.Calls(); calls != before {
		t.Fatalf("reader called for failed job: calls=%d want=%d", calls, before)
	}
	if calls := failCalls.Load(); calls != modelCalls {
		t.Fatalf("GetSummary retried the model: calls=%d want=%d", calls, modelCalls)
	}
}

func TestGetSummaryFallsBackToReaderForUnstoredMessages(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()

	unknownID := domain.MessageID("mb1", "missing-local")
	if _, err := ts.svc.GetSummary(ctx, unknownID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown message err = %v, want ErrNotFound", err)
	}

	searchID := domain.MessageID("mb1", "search-only")
	setReaderContent(ts, searchID, "Search result body")
	before := ts.reader.Calls()
	view, err := ts.svc.GetSummary(ctx, searchID)
	if err != nil {
		t.Fatalf("get unstored search message: %v", err)
	}
	if view.State != ai.SummaryStateIdle || view.Available || view.Summary != nil {
		t.Fatalf("unexpected unstored unconfigured view: %+v", view)
	}
	if calls := ts.reader.Calls(); calls != before+1 {
		t.Fatalf("reader calls for unstored message = %d, want %d", calls, before+1)
	}

	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "https://api.example.test/v1", Model: "model-a"}); err != nil {
		t.Fatalf("config: %v", err)
	}
	before = ts.reader.Calls()
	view, err = ts.svc.GetSummary(ctx, searchID)
	if err != nil {
		t.Fatalf("get configured unstored search message: %v", err)
	}
	if view.State != ai.SummaryStateIdle || !view.Available || view.Summary != nil {
		t.Fatalf("unexpected unstored configured view: %+v", view)
	}
	if calls := ts.reader.Calls(); calls != before+1 {
		t.Fatalf("reader calls for configured unstored message = %d, want %d", calls, before+1)
	}
	if _, err := ts.store.AISummaries().GetAISummary(ctx, searchID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetSummary generated a summary for an unstored message: err=%v", err)
	}
}

func TestSummaryDeduplicatesConcurrentStarts(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	var calls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		entered <- struct{}{}
		<-release
		writeOpenAIResponse(w, "- one")
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: srv.URL + "/v1", Model: "model-a",
	}); err != nil {
		t.Fatalf("config: %v", err)
	}
	first, err := ts.svc.StartSummary(ctx, "m_one", "en", false)
	if err != nil || first.State != ai.SummaryStateRunning {
		t.Fatalf("first start: view=%+v err=%v", first, err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream call did not start")
	}
	// Another page starting or forcing the same summary joins the running job
	// instead of issuing a second upstream request.
	for _, force := range []bool{false, true} {
		again, err := ts.svc.StartSummary(ctx, "m_one", "en", force)
		if err != nil {
			t.Fatalf("joined start force=%v: %v", force, err)
		}
		if again.State != ai.SummaryStateRunning {
			t.Fatalf("joined start state = %q, want running", again.State)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", calls.Load())
	}
	close(release)
	ready := waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	if ready.Summary == nil || ready.Summary.Text != "- one" {
		t.Fatalf("unexpected ready view: %+v", ready)
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls after completion = %d, want 1", calls.Load())
	}
}

func TestSummaryPromptLanguageOnlyAffectsNewGeneration(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	var calls atomic.Int32
	var gotSystem atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		body := decodeJSONMap(t, r)
		messages, _ := body["messages"].([]any)
		if len(messages) > 0 {
			first, _ := messages[0].(map[string]any)
			if content, ok := first["content"].(string); ok {
				gotSystem.Store(content)
			}
		}
		writeOpenAIResponse(w, "- point")
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL + "/v1", Model: "model-a"}); err != nil {
		t.Fatalf("config: %v", err)
	}

	// The built-in prompt substitutes the caller's interface language when a
	// summary is generated.
	if _, err := ts.svc.StartSummary(ctx, "m_one", "zh-CN", false); err != nil {
		t.Fatalf("start zh-CN: %v", err)
	}
	waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	system, _ := gotSystem.Load().(string)
	if !strings.Contains(system, "Write the summary in Simplified Chinese (zh-CN).") || strings.Contains(system, "{{language}}") {
		t.Fatalf("zh-CN placeholder not substituted: %q", system)
	}

	// A different interface language is not a new variant: the stored summary
	// stays visible and a non-force start returns it without an upstream call.
	view, err := ts.svc.GetSummary(ctx, "m_one")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if view.State != ai.SummaryStateReady || view.Summary == nil {
		t.Fatalf("stored summary missing: %+v", view)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "ja", false); err != nil {
		t.Fatalf("start ja without force: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("changing locale without force triggered generation: calls=%d", calls.Load())
	}

	// Manual regeneration in another language replaces the same summary.
	if _, err := ts.svc.StartSummary(ctx, "m_one", "ja", true); err != nil {
		t.Fatalf("regenerate ja: %v", err)
	}
	waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	if calls.Load() != 2 {
		t.Fatalf("calls after ja regenerate = %d, want 2", calls.Load())
	}
	system, _ = gotSystem.Load().(string)
	if !strings.Contains(system, "Write the summary in Japanese.") {
		t.Fatalf("ja placeholder not substituted: %q", system)
	}

	// A custom prompt replaces the built-in prompt only for new generations;
	// the stored summary remains until regeneration.
	custom := "Summarize briefly in {{language}}. Keep {{product}} as written."
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL + "/v1", Model: "model-a", SystemPrompt: &custom}); err != nil {
		t.Fatalf("custom config: %v", err)
	}
	view, err = ts.svc.GetSummary(ctx, "m_one")
	if err != nil {
		t.Fatalf("get after prompt change: %v", err)
	}
	if view.State != ai.SummaryStateReady || view.Summary == nil {
		t.Fatalf("prompt change hid stored summary: %+v", view)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "de", true); err != nil {
		t.Fatalf("regenerate de: %v", err)
	}
	waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	system, _ = gotSystem.Load().(string)
	if system != "Summarize briefly in German. Keep {{product}} as written." {
		t.Fatalf("custom placeholder result = %q", system)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls after custom regenerate = %d, want 3", calls.Load())
	}

	// A prompt without the placeholder ignores the interface language.
	noPlaceholder := "Reply with exactly one sentence."
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL + "/v1", Model: "model-a", SystemPrompt: &noPlaceholder}); err != nil {
		t.Fatalf("no-placeholder config: %v", err)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "fr", true); err != nil {
		t.Fatalf("regenerate fr: %v", err)
	}
	waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	system, _ = gotSystem.Load().(string)
	if system != noPlaceholder {
		t.Fatalf("no-placeholder system prompt = %q", system)
	}
	if calls.Load() != 4 {
		t.Fatalf("calls after no-placeholder regenerate = %d, want 4", calls.Load())
	}

	// Unknown interface locales are rejected only when generation needs them.
	if _, err := ts.svc.StartSummary(ctx, "m_one", "xx", true); err == nil {
		t.Fatal("expected invalid uiLocale error from StartSummary")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "uiLocale" {
			t.Fatalf("unexpected StartSummary locale error: %v", err)
		}
	}
	if _, err := ts.svc.StartSummary(ctx, "m_missing", "", false); err == nil {
		t.Fatal("expected missing uiLocale error for uncached generation")
	} else {
		var ve *domain.ValidationError
		if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "uiLocale" {
			t.Fatalf("unexpected missing locale error: %v", err)
		}
	}
}

func TestAnthropicProviderRequestAndThinking(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	var mu sync.Mutex
	var bodies []map[string]any
	var paths, apiKeys, versions []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := decodeJSONMap(t, r)
		mu.Lock()
		bodies = append(bodies, body)
		paths = append(paths, r.URL.Path)
		apiKeys = append(apiKeys, r.Header.Get("X-Api-Key"))
		versions = append(versions, r.Header.Get("Anthropic-Version"))
		mu.Unlock()
		writeAnthropicResponse(w, "- claude point")
	}))
	defer srv.Close()

	view, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		Provider: ai.ProviderAnthropic, BaseURL: srv.URL + "/v1", Model: "claude-test",
		APIKey: "sk-ant-secret", Thinking: strPtr("xhigh"),
	})
	if err != nil {
		t.Fatalf("config anthropic: %v", err)
	}
	if view.Provider != ai.ProviderAnthropic || view.BaseURL != srv.URL || view.Thinking != "xhigh" {
		t.Fatalf("unexpected anthropic view: %+v", view)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", false); err != nil {
		t.Fatalf("start anthropic: %v", err)
	}
	ready := waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	if ready.Summary == nil || ready.Summary.Text != "- claude point" || ready.Summary.Model != "claude-test" {
		t.Fatalf("unexpected anthropic summary: %+v", ready)
	}
	mu.Lock()
	if len(bodies) != 1 || paths[0] != "/v1/messages" || apiKeys[0] != "sk-ant-secret" || versions[0] == "" {
		mu.Unlock()
		t.Fatalf("anthropic request line: paths=%v keys=%v versions=%v", paths, apiKeys, versions)
	}
	first := bodies[0]
	mu.Unlock()
	if first["model"] != "claude-test" || first["max_tokens"] != float64(8192) {
		t.Fatalf("anthropic body model/max_tokens: %v", first)
	}
	if _, ok := first["temperature"]; ok {
		t.Fatalf("anthropic request must omit temperature: %v", first["temperature"])
	}
	thinking, _ := first["thinking"].(map[string]any)
	if thinking["type"] != "adaptive" {
		t.Fatalf("anthropic thinking = %#v, want adaptive", first["thinking"])
	}
	output, _ := first["output_config"].(map[string]any)
	if output["effort"] != "xhigh" {
		t.Fatalf("anthropic output_config = %#v, want effort xhigh", first["output_config"])
	}
	system, _ := first["system"].([]any)
	if len(system) != 1 {
		t.Fatalf("anthropic system = %#v", first["system"])
	}
	sysBlock, _ := system[0].(map[string]any)
	if sysBlock["text"] == "" || !strings.Contains(sysBlock["text"].(string), "untrusted data") {
		t.Fatalf("anthropic system text = %#v", sysBlock["text"])
	}
	messages, _ := first["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("anthropic messages = %#v", first["messages"])
	}
	userMsg, _ := messages[0].(map[string]any)
	userContent, _ := userMsg["content"].([]any)
	if len(userContent) == 0 {
		t.Fatalf("anthropic user content = %#v", userMsg["content"])
	}
	userBlock, _ := userContent[0].(map[string]any)
	if text, _ := userBlock["text"].(string); !strings.Contains(text, "Body for m_one") {
		t.Fatalf("anthropic user text = %q", text)
	}

	// Selecting none explicitly disables Anthropic thinking and omits output_config.
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: srv.URL + "/v1", Model: "claude-test", Thinking: strPtr("none"),
	}); err != nil {
		t.Fatalf("set thinking none: %v", err)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", true); err != nil {
		t.Fatalf("regenerate anthropic: %v", err)
	}
	waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	mu.Lock()
	second := bodies[1]
	mu.Unlock()
	secondThinking, _ := second["thinking"].(map[string]any)
	if secondThinking["type"] != "disabled" {
		t.Fatalf("anthropic thinking with none = %#v, want disabled", second["thinking"])
	}
	if _, ok := second["output_config"]; ok {
		t.Fatalf("anthropic request with thinking none still sent output_config: %#v", second["output_config"])
	}

	// Selecting default omits both thinking and output_config.
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: srv.URL + "/v1", Model: "claude-test", Thinking: strPtr("default"),
	}); err != nil {
		t.Fatalf("set thinking default: %v", err)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", true); err != nil {
		t.Fatalf("regenerate anthropic with default: %v", err)
	}
	waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	mu.Lock()
	third := bodies[2]
	mu.Unlock()
	if _, ok := third["thinking"]; ok {
		t.Fatalf("anthropic request with thinking default sent thinking: %#v", third["thinking"])
	}
	if _, ok := third["output_config"]; ok {
		t.Fatalf("anthropic request with thinking default sent output_config: %#v", third["output_config"])
	}
}

func TestSummaryInvalidUpstreamResponse(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "malformed json", body: "not-json"},
		{name: "empty choices", body: `{"id":"x","object":"chat.completion","choices":[]}`},
		{name: "empty content", body: `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newTestService(t)
			ctx := context.Background()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL + "/v1", Model: "model-a"}); err != nil {
				t.Fatalf("config: %v", err)
			}
			if _, err := ts.svc.StartSummary(ctx, "m_one", "en", false); err != nil {
				t.Fatalf("start: %v", err)
			}
			failed := waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool {
				return v.State == ai.SummaryStateIdle && v.Error != ""
			})
			if failed.Error != "invalid_response" || failed.Summary != nil {
				t.Fatalf("failure view = %+v, want invalid_response without summary", failed)
			}
		})
	}
}
