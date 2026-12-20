package store

import (
	"context"
	"strings"
	"time"

	"mail/internal/domain"
)

type attemptRepo struct{ s *Store }

const attemptCols = `id, mailbox_id, draft_id, draft_version, idempotency_key,
	retry_of, status, frozen_json, frozen_upload_ids_json, provider_message_id,
	failed_recipients_json, warning, error, recipients_json, created_at, updated_at`

func scanAttempt(row rowScanner) (*domain.SendAttempt, error) {
	var a domain.SendAttempt
	var draftVersion, createdAt, updatedAt int64
	var frozenJSON, frozenUploadsJSON, failedJSON, recipientsJSON string
	err := row.Scan(&a.ID, &a.MailboxID, &a.DraftID, &draftVersion,
		&a.IdempotencyKey, &a.RetryOf, &a.Status, &frozenJSON, &frozenUploadsJSON,
		&a.ProviderMessageID, &failedJSON, &a.Warning, &a.Error, &recipientsJSON,
		&createdAt, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	a.DraftVersion = draftVersion
	a.Frozen = parseRawJSON(frozenJSON)
	a.CreatedAt = fromMS(createdAt)
	a.UpdatedAt = fromMS(updatedAt)
	if a.FrozenUploadIDs, err = parseSlice[string](frozenUploadsJSON); err != nil {
		return nil, err
	}
	if a.FailedRecipients, err = parseStringMap(failedJSON); err != nil {
		return nil, err
	}
	if a.Recipients, err = parseSlice[domain.SendRecipientOutcome](recipientsJSON); err != nil {
		return nil, err
	}
	return &a, nil
}

func (r *attemptRepo) CreateAttempt(ctx context.Context, a *domain.SendAttempt) error {
	if a == nil {
		return errInvalid("nil send attempt")
	}
	frozenUploadsJSON, err := jsonSlice(a.FrozenUploadIDs)
	if err != nil {
		return err
	}
	failedJSON, err := jsonMap(a.FailedRecipients)
	if err != nil {
		return err
	}
	recipientsJSON, err := jsonSlice(a.Recipients)
	if err != nil {
		return err
	}
	_, err = r.s.exec(ctx, `INSERT INTO send_attempts (
		id, mailbox_id, draft_id, draft_version, idempotency_key, retry_of,
		status, frozen_json, frozen_upload_ids_json, provider_message_id,
		failed_recipients_json, warning, error, recipients_json, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.MailboxID, a.DraftID, a.DraftVersion, a.IdempotencyKey, a.RetryOf,
		a.Status, rawJSONString(a.Frozen), frozenUploadsJSON, a.ProviderMessageID,
		failedJSON, a.Warning, a.Error, recipientsJSON, ms(a.CreatedAt), ms(a.UpdatedAt))
	return mapWriteError("create send attempt", err)
}

func (r *attemptRepo) GetAttempt(ctx context.Context, id string) (*domain.SendAttempt, error) {
	return scanAttempt(r.s.queryRow(ctx, `SELECT `+attemptCols+` FROM send_attempts WHERE id = ?`, id))
}

func (r *attemptRepo) GetAttemptByIdempotencyKey(ctx context.Context, draftID, key string) (*domain.SendAttempt, error) {
	return scanAttempt(r.s.queryRow(ctx, `SELECT `+attemptCols+` FROM send_attempts
		WHERE draft_id = ? AND idempotency_key = ?`, draftID, key))
}

func (r *attemptRepo) GetPendingAttemptForRevision(ctx context.Context, draftID string, version int64) (*domain.SendAttempt, error) {
	return scanAttempt(r.s.queryRow(ctx, `SELECT `+attemptCols+` FROM send_attempts
		WHERE draft_id = ? AND draft_version = ? AND status = 'pending'`, draftID, version))
}

func (r *attemptRepo) ListAttempts(ctx context.Context, q domain.AttemptQuery) ([]domain.SendAttempt, error) {
	var where []string
	var args []any
	if q.MailboxID != "" {
		where = append(where, `mailbox_id = ?`)
		args = append(args, q.MailboxID)
	}
	if q.DraftID != "" {
		where = append(where, `draft_id = ?`)
		args = append(args, q.DraftID)
	}
	if len(q.Statuses) > 0 {
		statuses := dedupeStrings(q.Statuses)
		if len(statuses) > 0 {
			where = append(where, `status IN (`+placeholders(len(statuses))+`)`)
			args = append(args, stringArgs(statuses)...)
		}
	}
	if q.UnresolvedOnly {
		where = append(where, `status IN ('pending', 'unknown')`)
	}
	query := `SELECT ` + attemptCols + ` FROM send_attempts`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, positiveLimit(q.Limit, 50))
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.SendAttempt, 0)
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *attemptRepo) UpdateAttempt(ctx context.Context, a *domain.SendAttempt) error {
	if a == nil {
		return errInvalid("nil send attempt")
	}
	frozenUploadsJSON, err := jsonSlice(a.FrozenUploadIDs)
	if err != nil {
		return err
	}
	failedJSON, err := jsonMap(a.FailedRecipients)
	if err != nil {
		return err
	}
	recipientsJSON, err := jsonSlice(a.Recipients)
	if err != nil {
		return err
	}
	res, err := r.s.exec(ctx, `UPDATE send_attempts SET
		mailbox_id = ?, draft_id = ?, draft_version = ?, idempotency_key = ?,
		retry_of = ?, status = ?, frozen_json = ?, frozen_upload_ids_json = ?,
		provider_message_id = ?, failed_recipients_json = ?, warning = ?, error = ?,
		recipients_json = ?, updated_at = ?
		WHERE id = ?`,
		a.MailboxID, a.DraftID, a.DraftVersion, a.IdempotencyKey, a.RetryOf,
		a.Status, rawJSONString(a.Frozen), frozenUploadsJSON, a.ProviderMessageID,
		failedJSON, a.Warning, a.Error, recipientsJSON, ms(a.UpdatedAt), a.ID)
	if err != nil {
		return mapWriteError("update send attempt", err)
	}
	return requireAffected(res, "update send attempt")
}

func (r *attemptRepo) DeleteAttemptsByMailbox(ctx context.Context, mailboxID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM send_attempts WHERE mailbox_id = ?`, mailboxID)
	return err
}

func (r *attemptRepo) CountUnresolvedByMailbox(ctx context.Context, mailboxID string) (int, error) {
	var count int64
	err := r.s.queryRow(ctx, `SELECT COUNT(*) FROM send_attempts
		WHERE mailbox_id = ? AND status IN ('pending', 'unknown')`, mailboxID).Scan(&count)
	if err != nil {
		return 0, err
	}
	return int(count), nil
}

func (r *attemptRepo) MarkPendingUnknown(ctx context.Context) (int64, error) {
	res, err := r.s.exec(ctx, `UPDATE send_attempts SET status = 'unknown', updated_at = ?
		WHERE status = 'pending'`, ms(time.Now()))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
