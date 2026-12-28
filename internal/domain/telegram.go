package domain

import (
	"context"
	"time"
)

// TelegramAction is one opaque action token delivered in a Telegram
// notification inline keyboard. Only the token hash is persisted; the raw
// token exists only in the delivered Telegram message.
type TelegramAction struct {
	TokenHash     string    `json:"-"`
	DestinationID string    `json:"destinationId"`
	ChatID        string    `json:"chatId"`
	MailboxID     string    `json:"mailboxId"`
	MessageID     string    `json:"messageId"`
	CreatedAt     time.Time `json:"createdAt"`
	ExpiresAt     time.Time `json:"expiresAt"`
}

// TelegramActionRepo persists Telegram notification action tokens.
type TelegramActionRepo interface {
	CreateTelegramAction(ctx context.Context, a *TelegramAction) error
	GetTelegramAction(ctx context.Context, tokenHash string) (*TelegramAction, error)
	DeleteExpiredTelegramActions(ctx context.Context, before time.Time) (int64, error)
	DeleteTelegramActionsByMailbox(ctx context.Context, mailboxID string) error
	DeleteTelegramActionsByDestination(ctx context.Context, destinationID string) error
}

// TelegramPollerChat is one recent chat candidate discovered by the Telegram
// update poller. It only carries chat metadata, never message content.
type TelegramPollerChat struct {
	ID              string `json:"id"`
	Type            string `json:"type"`
	Title           string `json:"title,omitempty"`
	Username        string `json:"username,omitempty"`
	MessageThreadID int64  `json:"messageThreadId,omitempty"`
}

// TelegramPollerState is the durable cursor and chat discovery cache for one
// bot token (keyed by token hash; the raw token is never stored here).
type TelegramPollerState struct {
	TokenHash    string               `json:"-"`
	NextUpdateID int64                `json:"nextUpdateId"`
	Chats        []TelegramPollerChat `json:"chats,omitempty"`
	LastError    string               `json:"lastError,omitempty"`
	UpdatedAt    time.Time            `json:"updatedAt"`
}

// TelegramPollerRepo persists Telegram update poller cursors and chat caches.
type TelegramPollerRepo interface {
	GetTelegramPoller(ctx context.Context, tokenHash string) (*TelegramPollerState, error)
	SaveTelegramPoller(ctx context.Context, state *TelegramPollerState) error
	DeleteTelegramPoller(ctx context.Context, tokenHash string) error
}

// TelegramInteractionStore is the optional store capability used by Telegram
// action buttons and the update poller.
type TelegramInteractionStore interface {
	TelegramActions() TelegramActionRepo
	TelegramPollers() TelegramPollerRepo
}
