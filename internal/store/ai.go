package store

import (
	"context"
	"time"

	"mail/internal/domain"
)

type aiSummaryRepo struct{ s *Store }

type aiConfigRepo struct{ s *Store }

func (r *aiSummaryRepo) GetAISummary(ctx context.Context, messageID string) (*domain.AISummary, error) {
	var out domain.AISummary
	var createdAt, updatedAt int64
	err := r.s.queryRow(ctx, `SELECT mailbox_id, message_id, model, summary, created_at, updated_at
		FROM ai_summaries WHERE message_id = ?`, messageID).
		Scan(&out.MailboxID, &out.MessageID, &out.Model, &out.Summary, &createdAt, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	out.CreatedAt = fromMS(createdAt)
	out.UpdatedAt = fromMS(updatedAt)
	return &out, nil
}

func (r *aiSummaryRepo) PutAISummary(ctx context.Context, s *domain.AISummary) error {
	if s == nil {
		return domain.Errorf(domain.ErrInvalid, "ai summary is required")
	}
	now := time.Now().UTC()
	created := s.CreatedAt
	if created.IsZero() {
		created = now
	}
	updated := s.UpdatedAt
	if updated.IsZero() {
		updated = now
	}
	_, err := r.s.exec(ctx, `INSERT INTO ai_summaries (
		mailbox_id, message_id, model, summary, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?)
	ON CONFLICT(message_id) DO UPDATE SET
		mailbox_id = excluded.mailbox_id,
		model = excluded.model,
		summary = excluded.summary,
		updated_at = excluded.updated_at`,
		s.MailboxID, s.MessageID, s.Model, s.Summary, ms(created), ms(updated))
	return mapWriteError("put ai summary", err)
}

func (r *aiConfigRepo) GetAIConfig(ctx context.Context) (*domain.AIConfig, error) {
	var out domain.AIConfig
	var updatedAt int64
	err := r.s.queryRow(ctx, `SELECT base_url, api_key_cipher, model, provider, thinking, summary_prompt, compose_prompt, polish_prompt, updated_at
		FROM ai_config WHERE id = 1`).
		Scan(&out.BaseURL, &out.APIKeyCipher, &out.Model, &out.Provider, &out.Thinking, &out.SummaryPrompt, &out.ComposePrompt, &out.PolishPrompt, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	out.UpdatedAt = fromMS(updatedAt)
	return &out, nil
}

func (r *aiConfigRepo) PutAIConfig(ctx context.Context, c *domain.AIConfig) error {
	if c == nil {
		return domain.Errorf(domain.ErrInvalid, "ai config is required")
	}
	updated := c.UpdatedAt
	if updated.IsZero() {
		updated = time.Now().UTC()
	}
	_, err := r.s.exec(ctx, `INSERT INTO ai_config (
		id, base_url, api_key_cipher, model, provider, thinking, summary_prompt, compose_prompt, polish_prompt, updated_at
	) VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET
		base_url = excluded.base_url,
		api_key_cipher = excluded.api_key_cipher,
		model = excluded.model,
		provider = excluded.provider,
		thinking = excluded.thinking,
		summary_prompt = excluded.summary_prompt,
		compose_prompt = excluded.compose_prompt,
		polish_prompt = excluded.polish_prompt,
		updated_at = excluded.updated_at`,
		c.BaseURL, c.APIKeyCipher, c.Model, c.Provider, c.Thinking, c.SummaryPrompt, c.ComposePrompt, c.PolishPrompt, ms(updated))
	return mapWriteError("put ai config", err)
}
