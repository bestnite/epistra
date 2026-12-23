package domain

import (
	"context"
	"time"
)

// AISummary is the single persisted summary of one message. It is bound to the
// message ID alone: configuration, language or prompt changes never invalidate
// it, and only an explicit regeneration replaces it.
type AISummary struct {
	MailboxID string
	MessageID string
	Model     string
	Summary   string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// AISummaryRepo stores at most one summary per message ID.
type AISummaryRepo interface {
	GetAISummary(ctx context.Context, messageID string) (*AISummary, error)
	PutAISummary(ctx context.Context, s *AISummary) error
}

// AIConfig is the single installation-wide AI provider configuration. The API
// key is stored only as authenticated ciphertext bound to AIAPIKeyAAD.
type AIConfig struct {
	BaseURL       string
	APIKeyCipher  string
	Model         string
	Provider      string
	Thinking      string
	SummaryPrompt string
	ComposePrompt string
	PolishPrompt  string
	UpdatedAt     time.Time
}

// AIConfigRepo persists the singleton AI configuration row.
type AIConfigRepo interface {
	GetAIConfig(ctx context.Context) (*AIConfig, error)
	PutAIConfig(ctx context.Context, c *AIConfig) error
}

// AIAPIKeyAAD is the associated data used when sealing the AI provider API
// key with the installation cipher.
const AIAPIKeyAAD = "ai:api-key"
