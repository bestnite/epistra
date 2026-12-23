package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestAISummaryAndConfigRepos(t *testing.T) {
	s := openTestSQLite(t)
	ctx := testCtx(t)

	if _, err := s.AISummaries().GetAISummary(ctx, "m_missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing summary err = %v, want ErrNotFound", err)
	}
	if _, err := s.AIConfig().GetAIConfig(ctx); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing config err = %v, want ErrNotFound", err)
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	noErr(t, s.AISummaries().PutAISummary(ctx, &domain.AISummary{
		MailboxID: "mb1", MessageID: "m_1",
		Model: "model-a", Summary: "- first", CreatedAt: now, UpdatedAt: now,
	}))
	got, err := s.AISummaries().GetAISummary(ctx, "m_1")
	noErr(t, err)
	if got.MailboxID != "mb1" || got.MessageID != "m_1" || got.Summary != "- first" || got.Model != "model-a" || !got.UpdatedAt.Equal(now) {
		t.Fatalf("unexpected summary: %+v", got)
	}
	later := now.Add(time.Minute)
	noErr(t, s.AISummaries().PutAISummary(ctx, &domain.AISummary{
		MailboxID: "mb1", MessageID: "m_1",
		Model: "model-b", Summary: "- second", CreatedAt: later, UpdatedAt: later,
	}))
	got, err = s.AISummaries().GetAISummary(ctx, "m_1")
	noErr(t, err)
	if got.Summary != "- second" || got.Model != "model-b" {
		t.Fatalf("upsert did not replace summary: %+v", got)
	}
	if !got.CreatedAt.Equal(now) {
		t.Fatalf("createdAt = %v, want preserved %v", got.CreatedAt, now)
	}

	noErr(t, s.AIConfig().PutAIConfig(ctx, &domain.AIConfig{
		BaseURL: "https://example.test/v1", APIKeyCipher: "v1:secret", Model: "model-a",
		Provider: "anthropic", Thinking: "high", SummaryPrompt: "Custom prompt",
		ComposePrompt: "Compose prompt", PolishPrompt: "Polish prompt", UpdatedAt: now,
	}))
	cfg, err := s.AIConfig().GetAIConfig(ctx)
	noErr(t, err)
	if cfg.BaseURL != "https://example.test/v1" || cfg.APIKeyCipher != "v1:secret" || cfg.Model != "model-a" ||
		cfg.Provider != "anthropic" || cfg.Thinking != "high" || cfg.SummaryPrompt != "Custom prompt" ||
		cfg.ComposePrompt != "Compose prompt" || cfg.PolishPrompt != "Polish prompt" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	noErr(t, s.AIConfig().PutAIConfig(ctx, &domain.AIConfig{
		BaseURL: "", Model: "model-b", Provider: "openai", Thinking: "", UpdatedAt: later,
	}))
	cfg, err = s.AIConfig().GetAIConfig(ctx)
	noErr(t, err)
	if cfg.BaseURL != "" || cfg.Model != "model-b" || cfg.APIKeyCipher != "" || cfg.SummaryPrompt != "" ||
		cfg.ComposePrompt != "" || cfg.PolishPrompt != "" || cfg.Provider != "openai" || cfg.Thinking != "" {
		t.Fatalf("unexpected updated config: %+v", cfg)
	}
}

func TestSchemaV13AddsComposePrompts(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "mail-v12.db")
	st, err := OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s := st.(*Store)
	for _, stmt := range append(append([]string{}, baseSchema...), indexSchema...) {
		_, err = s.db.ExecContext(ctx, stmt)
		noErr(t, err)
	}
	_, err = s.db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version BIGINT PRIMARY KEY,
		applied_at BIGINT NOT NULL
	)`)
	noErr(t, err)
	for _, m := range migrations {
		if m.Version < 2 || m.Version > 12 {
			continue
		}
		for _, stmt := range m.Statements {
			_, err = s.db.ExecContext(ctx, stmt)
			noErr(t, err)
		}
		_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, m.Version, ms(time.Now()))
		noErr(t, err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO meta ("key", value) VALUES ('schema_version', '12')`)
	noErr(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO ai_config (
		id, base_url, api_key_cipher, model, summary_prompt, updated_at, provider, thinking
	) VALUES (1, 'https://api.example.test/v1', 'v1:secret', 'model-a', 'Keep summary prompt', 200, 'anthropic', 'high')`)
	noErr(t, err)
	noErr(t, s.Close())

	st, err = OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s = st.(*Store)
	t.Cleanup(func() { _ = s.Close() })
	noErr(t, s.Migrate(ctx))
	cfg, err := s.AIConfig().GetAIConfig(ctx)
	noErr(t, err)
	if cfg.SummaryPrompt != "Keep summary prompt" || cfg.ComposePrompt != "" || cfg.PolishPrompt != "" ||
		cfg.Provider != "anthropic" || cfg.Thinking != "high" {
		t.Fatalf("migrated ai_config = %+v", cfg)
	}
}

// TestSchemaV12CollapsesAISummaryVariants builds a v11 database with several
// prompt variants stored for one message and verifies the v12 migration keeps
// only the newest summary and moves the AI config to the new columns.
func TestSchemaV12CollapsesAISummaryVariants(t *testing.T) {
	ctx := testCtx(t)
	path := filepath.Join(t.TempDir(), "mail-v11.db")
	st, err := OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s := st.(*Store)
	for _, stmt := range append(append([]string{}, baseSchema...), indexSchema...) {
		_, err = s.db.ExecContext(ctx, stmt)
		noErr(t, err)
	}
	_, err = s.db.ExecContext(ctx, `CREATE TABLE schema_migrations (
		version BIGINT PRIMARY KEY,
		applied_at BIGINT NOT NULL
	)`)
	noErr(t, err)
	for _, m := range migrations {
		if m.Version < 2 || m.Version > 11 {
			continue
		}
		for _, stmt := range m.Statements {
			_, err = s.db.ExecContext(ctx, stmt)
			noErr(t, err)
		}
		_, err = s.db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, m.Version, ms(time.Now()))
		noErr(t, err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO meta ("key", value) VALUES ('schema_version', '11')`)
	noErr(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO ai_summaries (
		mailbox_id, message_id, prompt_hash, source_hash, model, summary, created_at, updated_at
	) VALUES
		('mb1', 'm_1', 'older', 'src', 'model-old', '- old', 100, 100),
		('mb1', 'm_1', 'newer', 'src', 'model-new', '- new', 200, 200),
		('mb1', 'm_2', 'only', 'src', 'model-2', '- two', 300, 300)`)
	noErr(t, err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO ai_config (
		id, base_url, api_key_cipher, model, summary_prompt, updated_at
	) VALUES (1, 'https://api.example.test/v1', 'v1:secret', 'model-new', '', 200)`)
	noErr(t, err)
	noErr(t, s.Close())

	st, err = OpenSQLite(ctx, path, 1)
	noErr(t, err)
	s = st.(*Store)
	t.Cleanup(func() { _ = s.Close() })
	noErr(t, s.Migrate(ctx))
	noErr(t, s.Migrate(ctx))

	got, err := s.AISummaries().GetAISummary(ctx, "m_1")
	noErr(t, err)
	if got.Summary != "- new" || got.Model != "model-new" || got.MailboxID != "mb1" {
		t.Fatalf("migrated m_1 summary = %+v", got)
	}
	got, err = s.AISummaries().GetAISummary(ctx, "m_2")
	noErr(t, err)
	if got.Summary != "- two" {
		t.Fatalf("migrated m_2 summary = %+v", got)
	}
	var count int
	noErr(t, s.queryRow(ctx, `SELECT COUNT(*) FROM ai_summaries`).Scan(&count))
	if count != 2 {
		t.Fatalf("ai_summaries rows after migration = %d, want 2", count)
	}
	cfg, err := s.AIConfig().GetAIConfig(ctx)
	noErr(t, err)
	if cfg.Provider != "openai" || cfg.Thinking != "" || cfg.BaseURL != "https://api.example.test/v1" || cfg.Model != "model-new" {
		t.Fatalf("migrated ai_config = %+v", cfg)
	}
}
