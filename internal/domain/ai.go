package domain

import (
	"context"
	"time"
)

// AISummary is one persisted summary of a message body. PromptHash identifies
// the effective system prompt that produced it, and SourceHash identifies the
// body text it was generated from.
type AISummary struct {
	MailboxID  string
	MessageID  string
	PromptHash string
	SourceHash string
	Model      string
	Summary    string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// AISummaryRepo stores at most one summary per message and prompt hash. A
// stored row is only considered valid while its SourceHash matches the current
// body.
type AISummaryRepo interface {
	GetAISummary(ctx context.Context, messageID, promptHash string) (*AISummary, error)
	PutAISummary(ctx context.Context, s *AISummary) error
}

// AIConfig is the single installation-wide AI provider configuration. The API
// key is stored only as authenticated ciphertext bound to AIAPIKeyAAD.
type AIConfig struct {
	BaseURL       string
	APIKeyCipher  string
	Model         string
	SummaryPrompt string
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
