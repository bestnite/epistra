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
}

func (f *fakeReader) PlainContent(ctx context.Context, messageID string) (*reader.PlainContent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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

func waitSummary(t *testing.T, svc *ai.Service, id string, want func(*ai.SummaryView) bool) *ai.SummaryView {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last *ai.SummaryView
	var lastErr error
	for time.Now().Before(deadline) {
		last, lastErr = svc.GetSummary(context.Background(), id, "en")
		if lastErr == nil && want(last) {
			return last
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("summary did not reach expected state: last=%+v err=%v", last, lastErr)
	return nil
}

func TestConfigValidationAndSecrecy(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()

	view, err := ts.svc.GetConfig(ctx)
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if view.Configured || view.APIKeyConfigured {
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
		BaseURL: "https://api.example.test/v1/", Model: "model-a", APIKey: "sk-secret",
	})
	if err != nil {
		t.Fatalf("update config: %v", err)
	}
	if view.BaseURL != "https://api.example.test/v1" || !view.Configured || !view.APIKeyConfigured {
		t.Fatalf("unexpected view: %+v", view)
	}
	raw, err := ts.store.AIConfig().GetAIConfig(ctx)
	if err != nil {
		t.Fatalf("load config row: %v", err)
	}
	if raw.APIKeyCipher == "" || strings.Contains(raw.APIKeyCipher, "sk-secret") {
		t.Fatalf("api key must be stored encrypted, got %q", raw.APIKeyCipher)
	}
	// Leaving the key empty preserves the stored ciphertext.
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "https://api.example.test/v1", Model: "model-b"}); err != nil {
		t.Fatalf("update without key: %v", err)
	}
	raw, _ = ts.store.AIConfig().GetAIConfig(ctx)
	if raw.APIKeyCipher == "" {
		t.Fatal("key was not preserved")
	}
	view, err = ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: "https://api.example.test/v1", Model: "model-b", ClearAPIKey: true})
	if err != nil {
		t.Fatalf("clear key: %v", err)
	}
	if view.APIKeyConfigured {
		t.Fatal("key should be cleared")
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
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if len(payload.Messages) > 0 {
			gotSystem.Store(payload.Messages[0].Content)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"- one point"}}]}`)
	}))
	defer srv.Close()

	customPrompt := "Summarize the email for a busy engineer. Preserve every deadline."
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: srv.URL, Model: "model-a", SystemPrompt: &customPrompt,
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
		calls.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		gotAuth.Store(r.Header.Get("Authorization"))
		var payload struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		gotModel.Store(payload.Model)
		if len(payload.Messages) > 0 {
			gotBody.Store(payload.Messages[len(payload.Messages)-1].Content)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"- first point\n- second point"}}]}`)
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: srv.URL + "/v1", Model: "model-a", APIKey: "sk-secret",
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
	if ready.Summary == nil || ready.Summary.Text != "- first point\n- second point" || ready.Summary.Model != "model-a" {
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

	// Cached valid summary is returned without calling upstream again.
	view, err = ts.svc.StartSummary(ctx, "m_one", "en", false)
	if err != nil {
		t.Fatalf("cached start: %v", err)
	}
	if view.State != ai.SummaryStateReady || calls.Load() != 1 {
		t.Fatalf("cache not honored: state=%q calls=%d", view.State, calls.Load())
	}

	// Force regeneration calls upstream again.
	view, err = ts.svc.StartSummary(ctx, "m_one", "en", true)
	if err != nil {
		t.Fatalf("regenerate: %v", err)
	}
	if view.State != ai.SummaryStateRunning {
		t.Fatalf("regenerate state = %q", view.State)
	}
	waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	if calls.Load() != 2 {
		t.Fatalf("calls after regenerate = %d, want 2", calls.Load())
	}

	// Changed body invalidates the old cached summary.
	ts.reader.mu.Lock()
	ts.reader.contents["m_one"] = "Changed body"
	ts.reader.mu.Unlock()
	view, err = ts.svc.GetSummary(ctx, "m_one", "en")
	if err != nil {
		t.Fatalf("get after change: %v", err)
	}
	if view.State != ai.SummaryStateIdle || view.Summary != nil {
		t.Fatalf("stale summary still visible: %+v", view)
	}
}

func TestSummaryFailureAndNotConfigured(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()

	view, err := ts.svc.GetSummary(ctx, "m_one", "en")
	if err != nil {
		t.Fatalf("get unconfigured: %v", err)
	}
	if view.State != ai.SummaryStateIdle || view.Available {
		t.Fatalf("unexpected unconfigured view: %+v", view)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", false); !errors.Is(err, ai.ErrNotConfigured) {
		t.Fatalf("start unconfigured err = %v, want ErrNotConfigured", err)
	}

	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream secret body", int(status.Load()))
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL, Model: "model-a"}); err != nil {
		t.Fatalf("config: %v", err)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", false); err != nil {
		t.Fatalf("start: %v", err)
	}
	failed := waitSummary(t, ts.svc, "m_one", func(v *ai.SummaryView) bool {
		return v.State == ai.SummaryStateIdle && v.Error != ""
	})
	if failed.Error != "upstream" {
		t.Fatalf("failure code = %q, want upstream", failed.Error)
	}
	if failed.Summary != nil {
		t.Fatalf("failed summary should be empty: %+v", failed)
	}

	// Empty body is rejected before contacting upstream.
	ts.reader.mu.Lock()
	ts.reader.contents["m_empty"] = "   "
	ts.reader.mu.Unlock()
	if _, err := ts.svc.StartSummary(ctx, "m_empty", "en", false); !errors.Is(err, ai.ErrNoContent) {
		t.Fatalf("empty body err = %v, want ErrNoContent", err)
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
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"- one"}}]}`)
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{
		BaseURL: srv.URL, Model: "model-a",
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

func TestSummaryPromptLanguagePlaceholderAndVariants(t *testing.T) {
	ts := newTestService(t)
	ctx := context.Background()
	var calls atomic.Int32
	var gotSystem atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if len(payload.Messages) > 0 {
			gotSystem.Store(payload.Messages[0].Content)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"- point"}}]}`)
	}))
	defer srv.Close()
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL, Model: "model-a"}); err != nil {
		t.Fatalf("config: %v", err)
	}

	// The built-in prompt substitutes the caller's interface language.
	if _, err := ts.svc.StartSummary(ctx, "m_one", "zh-CN", false); err != nil {
		t.Fatalf("start zh-CN: %v", err)
	}
	ready := waitSummaryFor(t, ts.svc, "m_one", "zh-CN", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	if ready.Summary == nil || ready.Summary.Text != "- point" {
		t.Fatalf("unexpected zh-CN summary: %+v", ready)
	}
	system, _ := gotSystem.Load().(string)
	if !strings.Contains(system, "Write the summary in Simplified Chinese (zh-CN).") || strings.Contains(system, "{{language}}") {
		t.Fatalf("zh-CN placeholder not substituted: %q", system)
	}

	// A different interface language is a separate variant and regenerates.
	idle, err := ts.svc.GetSummary(ctx, "m_one", "ja")
	if err != nil {
		t.Fatalf("get ja: %v", err)
	}
	if idle.State != ai.SummaryStateIdle || idle.Summary != nil {
		t.Fatalf("ja variant should be empty: %+v", idle)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "ja", false); err != nil {
		t.Fatalf("start ja: %v", err)
	}
	waitSummaryFor(t, ts.svc, "m_one", "ja", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	if calls.Load() != 2 {
		t.Fatalf("calls after ja = %d, want 2", calls.Load())
	}
	system, _ = gotSystem.Load().(string)
	if !strings.Contains(system, "Write the summary in Japanese.") {
		t.Fatalf("ja placeholder not substituted: %q", system)
	}

	// A custom prompt replaces the built-in prompt and keeps unknown
	// braces verbatim.
	custom := "Summarize briefly in {{language}}. Keep {{product}} as written."
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL, Model: "model-a", SystemPrompt: &custom}); err != nil {
		t.Fatalf("custom config: %v", err)
	}
	// Changing the prompt makes the previously stored variant stale.
	stale, err := ts.svc.GetSummary(ctx, "m_one", "en")
	if err != nil {
		t.Fatalf("get after prompt change: %v", err)
	}
	if stale.State != ai.SummaryStateIdle || stale.Summary != nil {
		t.Fatalf("old prompt variant still visible: %+v", stale)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "de", false); err != nil {
		t.Fatalf("start de: %v", err)
	}
	waitSummaryFor(t, ts.svc, "m_one", "de", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	system, _ = gotSystem.Load().(string)
	if system != "Summarize briefly in German. Keep {{product}} as written." {
		t.Fatalf("custom placeholder result = %q", system)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls after custom = %d, want 3", calls.Load())
	}

	// A prompt without the placeholder ignores the interface language, so the
	// in-flight dedupe and cache key do not vary by locale.
	noPlaceholder := "Reply with exactly one sentence."
	if _, err := ts.svc.UpdateConfig(ctx, ai.ConfigInput{BaseURL: srv.URL, Model: "model-a", SystemPrompt: &noPlaceholder}); err != nil {
		t.Fatalf("no-placeholder config: %v", err)
	}
	if _, err := ts.svc.StartSummary(ctx, "m_one", "en", false); err != nil {
		t.Fatalf("start en: %v", err)
	}
	waitSummaryFor(t, ts.svc, "m_one", "en", func(v *ai.SummaryView) bool { return v.State == ai.SummaryStateReady })
	callsBefore := calls.Load()
	reused, err := ts.svc.StartSummary(ctx, "m_one", "fr", false)
	if err != nil {
		t.Fatalf("start fr: %v", err)
	}
	if reused.State != ai.SummaryStateReady || calls.Load() != callsBefore {
		t.Fatalf("locale should not create a new variant without placeholder: %+v calls=%d", reused, calls.Load())
	}
	system, _ = gotSystem.Load().(string)
	if system != noPlaceholder {
		t.Fatalf("no-placeholder system prompt = %q", system)
	}

	// Unknown interface locales are rejected.
	for _, id := range []string{"m_one"} {
		if _, err := ts.svc.GetSummary(ctx, id, "xx"); err == nil {
			t.Fatal("expected invalid uiLocale error from GetSummary")
		} else {
			var ve *domain.ValidationError
			if !errors.As(err, &ve) || len(ve.Fields) == 0 || ve.Fields[0].Field != "uiLocale" {
				t.Fatalf("unexpected GetSummary locale error: %v", err)
			}
		}
		if _, err := ts.svc.StartSummary(ctx, id, "", false); err == nil {
			t.Fatal("expected missing uiLocale error from StartSummary")
		}
	}
}

func waitSummaryFor(t *testing.T, svc *ai.Service, id, locale string, want func(*ai.SummaryView) bool) *ai.SummaryView {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last *ai.SummaryView
	var lastErr error
	for time.Now().Before(deadline) {
		last, lastErr = svc.GetSummary(context.Background(), id, locale)
		if lastErr == nil && want(last) {
			return last
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("summary did not reach expected state: last=%+v err=%v", last, lastErr)
	return nil
}
