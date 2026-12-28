package store

import (
	"context"
	"encoding/json"
	"time"

	"mail/internal/domain"
)

type telegramActionRepo struct{ s *Store }

type telegramPollerRepo struct{ s *Store }

// TelegramActions exposes the Telegram notification action token repository.
func (s *Store) TelegramActions() domain.TelegramActionRepo {
	return &telegramActionRepo{s: s}
}

// TelegramPollers exposes the Telegram update poller state repository.
func (s *Store) TelegramPollers() domain.TelegramPollerRepo {
	return &telegramPollerRepo{s: s}
}

var _ domain.TelegramInteractionStore = (*Store)(nil)

const telegramActionCols = `token_hash, destination_id, chat_id, mailbox_id, message_id, created_at, expires_at`

func scanTelegramAction(row rowScanner) (*domain.TelegramAction, error) {
	var a domain.TelegramAction
	var createdAt, expiresAt int64
	if err := row.Scan(&a.TokenHash, &a.DestinationID, &a.ChatID, &a.MailboxID,
		&a.MessageID, &createdAt, &expiresAt); err != nil {
		return nil, mapNotFound(err)
	}
	a.CreatedAt = fromMS(createdAt)
	a.ExpiresAt = fromMS(expiresAt)
	return &a, nil
}

func (r *telegramActionRepo) CreateTelegramAction(ctx context.Context, a *domain.TelegramAction) error {
	if a == nil || a.TokenHash == "" {
		return errInvalid("nil telegram action")
	}
	_, err := r.s.exec(ctx, `INSERT INTO telegram_actions (
		token_hash, destination_id, chat_id, mailbox_id, message_id, created_at, expires_at
	) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		a.TokenHash, a.DestinationID, a.ChatID, a.MailboxID, a.MessageID,
		ms(a.CreatedAt), ms(a.ExpiresAt))
	return mapWriteError("create telegram action", err)
}

func (r *telegramActionRepo) GetTelegramAction(ctx context.Context, tokenHash string) (*domain.TelegramAction, error) {
	return scanTelegramAction(r.s.queryRow(ctx, `SELECT `+telegramActionCols+`
		FROM telegram_actions WHERE token_hash = ?`, tokenHash))
}

func (r *telegramActionRepo) DeleteExpiredTelegramActions(ctx context.Context, before time.Time) (int64, error) {
	res, err := r.s.exec(ctx, `DELETE FROM telegram_actions WHERE expires_at <= ?`, ms(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (r *telegramActionRepo) DeleteTelegramActionsByMailbox(ctx context.Context, mailboxID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM telegram_actions WHERE mailbox_id = ?`, mailboxID)
	return err
}

func (r *telegramActionRepo) DeleteTelegramActionsByDestination(ctx context.Context, destinationID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM telegram_actions WHERE destination_id = ?`, destinationID)
	return err
}

const telegramPollerCols = `token_hash, next_update_id, chats_json, last_error, updated_at`

func (r *telegramPollerRepo) GetTelegramPoller(ctx context.Context, tokenHash string) (*domain.TelegramPollerState, error) {
	var st domain.TelegramPollerState
	var chatsJSON string
	var updatedAt int64
	if err := r.s.queryRow(ctx, `SELECT `+telegramPollerCols+`
		FROM telegram_pollers WHERE token_hash = ?`, tokenHash).Scan(
		&st.TokenHash, &st.NextUpdateID, &chatsJSON, &st.LastError, &updatedAt); err != nil {
		return nil, mapNotFound(err)
	}
	if chatsJSON != "" {
		if err := json.Unmarshal([]byte(chatsJSON), &st.Chats); err != nil {
			return nil, errInvalid("stored telegram poller chats are corrupt")
		}
	}
	if st.Chats == nil {
		st.Chats = []domain.TelegramPollerChat{}
	}
	st.UpdatedAt = fromMS(updatedAt)
	return &st, nil
}

func (r *telegramPollerRepo) SaveTelegramPoller(ctx context.Context, state *domain.TelegramPollerState) error {
	if state == nil || state.TokenHash == "" {
		return errInvalid("nil telegram poller state")
	}
	chats := state.Chats
	if chats == nil {
		chats = []domain.TelegramPollerChat{}
	}
	raw, err := json.Marshal(chats)
	if err != nil {
		return err
	}
	_, err = r.s.exec(ctx, `INSERT INTO telegram_pollers (
		token_hash, next_update_id, chats_json, last_error, updated_at
	) VALUES (?, ?, ?, ?, ?)
	ON CONFLICT(token_hash) DO UPDATE SET
		next_update_id = excluded.next_update_id,
		chats_json = excluded.chats_json,
		last_error = excluded.last_error,
		updated_at = excluded.updated_at`,
		state.TokenHash, state.NextUpdateID, string(raw), state.LastError, ms(state.UpdatedAt))
	return mapWriteError("save telegram poller", err)
}

func (r *telegramPollerRepo) DeleteTelegramPoller(ctx context.Context, tokenHash string) error {
	_, err := r.s.exec(ctx, `DELETE FROM telegram_pollers WHERE token_hash = ?`, tokenHash)
	return err
}
