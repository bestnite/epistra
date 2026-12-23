package store

import (
	"errors"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestAISummaryAndConfigRepos(t *testing.T) {
	s := openTestSQLite(t)
	ctx := testCtx(t)

	if _, err := s.AISummaries().GetAISummary(ctx, "m_missing", "zh-CN"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing summary err = %v, want ErrNotFound", err)
	}
	if _, err := s.AIConfig().GetAIConfig(ctx); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing config err = %v, want ErrNotFound", err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	noErr(t, s.AISummaries().PutAISummary(ctx, &domain.AISummary{
		MailboxID: "mb1", MessageID: "m_1", Language: "zh-CN", SourceHash: "h1",
		Model: "model-a", Summary: "- first", CreatedAt: now, UpdatedAt: now,
	}))
	got, err := s.AISummaries().GetAISummary(ctx, "m_1", "zh-CN")
	noErr(t, err)
	if got.MailboxID != "mb1" || got.SourceHash != "h1" || got.Summary != "- first" || !got.UpdatedAt.Equal(now) {
		t.Fatalf("unexpected summary: %+v", got)
	}
	later := now.Add(time.Minute)
	noErr(t, s.AISummaries().PutAISummary(ctx, &domain.AISummary{
		MailboxID: "mb1", MessageID: "m_1", Language: "zh-CN", SourceHash: "h2",
		Model: "model-b", Summary: "- second", CreatedAt: later, UpdatedAt: later,
	}))
	got, err = s.AISummaries().GetAISummary(ctx, "m_1", "zh-CN")
	noErr(t, err)
	if got.SourceHash != "h2" || got.Summary != "- second" || got.Model != "model-b" {
		t.Fatalf("upsert did not replace summary: %+v", got)
	}
	if !got.CreatedAt.Equal(now) {
		t.Fatalf("createdAt = %v, want preserved %v", got.CreatedAt, now)
	}

	noErr(t, s.AIConfig().PutAIConfig(ctx, &domain.AIConfig{
		BaseURL: "https://example.test/v1", APIKeyCipher: "v1:secret", Model: "model-a",
		SummaryLanguage: "en", SummaryPrompt: "Custom prompt", UpdatedAt: now,
	}))
	cfg, err := s.AIConfig().GetAIConfig(ctx)
	noErr(t, err)
	if cfg.BaseURL != "https://example.test/v1" || cfg.APIKeyCipher != "v1:secret" || cfg.Model != "model-a" || cfg.SummaryLanguage != "en" || cfg.SummaryPrompt != "Custom prompt" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	noErr(t, s.AIConfig().PutAIConfig(ctx, &domain.AIConfig{
		BaseURL: "", Model: "model-b", SummaryLanguage: "ja", SummaryPrompt: "", UpdatedAt: later,
	}))
	cfg, err = s.AIConfig().GetAIConfig(ctx)
	noErr(t, err)
	if cfg.BaseURL != "" || cfg.Model != "model-b" || cfg.SummaryLanguage != "ja" || cfg.APIKeyCipher != "" || cfg.SummaryPrompt != "" {
		t.Fatalf("unexpected updated config: %+v", cfg)
	}
}
