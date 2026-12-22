package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"mail/internal/domain"
)

type jobRepo struct{ s *Store }

const jobCols = `id, event_id, destination_id, mailbox_id, message_id, status,
	attempts, max_attempts, next_attempt_at, allowed_fields_json, privacy_level,
	delivery_json, payload_json, endpoint_hash, last_error, last_http_status, created_at,
	updated_at, finished_at`

func scanJob(row rowScanner) (*domain.NotificationJob, error) {
	var j domain.NotificationJob
	var attempts, maxAttempts, nextAttemptAt, lastHTTPStatus, createdAt, updatedAt, finishedAt int64
	var allowedJSON, deliveryJSON, payloadJSON string
	err := row.Scan(&j.ID, &j.EventID, &j.DestinationID, &j.MailboxID, &j.MessageID,
		&j.Status, &attempts, &maxAttempts, &nextAttemptAt, &allowedJSON,
		&j.PrivacyLevel, &deliveryJSON, &payloadJSON, &j.EndpointHash, &j.LastError,
		&lastHTTPStatus, &createdAt, &updatedAt, &finishedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	j.Attempts = int(attempts)
	j.MaxAttempts = int(maxAttempts)
	j.LastHTTPStatus = int(lastHTTPStatus)
	j.NextAttemptAt = fromMS(nextAttemptAt)
	j.CreatedAt = fromMS(createdAt)
	j.UpdatedAt = fromMS(updatedAt)
	j.FinishedAt = fromMS(finishedAt)
	j.Payload = parseRawJSON(payloadJSON)
	if deliveryJSON != "" {
		var delivery domain.DeliveryParams
		if err := json.Unmarshal([]byte(deliveryJSON), &delivery); err != nil {
			return nil, errInvalid("stored delivery parameters are corrupt")
		}
		j.Delivery = &delivery
	}
	if j.AllowedFields, err = parseSlice[string](allowedJSON); err != nil {
		return nil, err
	}
	return &j, nil
}

func (r *jobRepo) CreateJob(ctx context.Context, j *domain.NotificationJob) (bool, error) {
	if j == nil {
		return false, errInvalid("nil job")
	}
	allowedJSON, err := jsonSlice(j.AllowedFields)
	if err != nil {
		return false, err
	}
	deliveryJSON := ""
	if j.Delivery != nil {
		raw, err := json.Marshal(j.Delivery)
		if err != nil {
			return false, err
		}
		deliveryJSON = string(raw)
	}
	res, err := r.s.exec(ctx, `INSERT INTO notification_jobs (
		id, event_id, destination_id, mailbox_id, message_id, status, attempts,
		max_attempts, next_attempt_at, allowed_fields_json, privacy_level,
		delivery_json, payload_json, endpoint_hash, last_error, last_http_status, created_at,
		updated_at, finished_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(event_id, destination_id) DO NOTHING`,
		j.ID, j.EventID, j.DestinationID, j.MailboxID, j.MessageID, j.Status,
		j.Attempts, j.MaxAttempts, ms(j.NextAttemptAt), allowedJSON, j.PrivacyLevel,
		deliveryJSON, rawJSONString(j.Payload), j.EndpointHash, j.LastError, j.LastHTTPStatus,
		ms(j.CreatedAt), ms(j.UpdatedAt), ms(j.FinishedAt))
	if err != nil {
		return false, mapWriteError("create job", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (r *jobRepo) GetJob(ctx context.Context, id string) (*domain.NotificationJob, error) {
	return scanJob(r.s.queryRow(ctx, `SELECT `+jobCols+` FROM notification_jobs WHERE id = ?`, id))
}

func (r *jobRepo) UpdateJob(ctx context.Context, j *domain.NotificationJob) error {
	if j == nil {
		return errInvalid("nil job")
	}
	allowedJSON, err := jsonSlice(j.AllowedFields)
	if err != nil {
		return err
	}
	deliveryJSON := ""
	if j.Delivery != nil {
		raw, err := json.Marshal(j.Delivery)
		if err != nil {
			return err
		}
		deliveryJSON = string(raw)
	}
	res, err := r.s.exec(ctx, `UPDATE notification_jobs SET
		event_id = ?, destination_id = ?, mailbox_id = ?, message_id = ?,
		status = ?, attempts = ?, max_attempts = ?, next_attempt_at = ?,
		allowed_fields_json = ?, privacy_level = ?, delivery_json = ?, payload_json = ?,
		endpoint_hash = ?, last_error = ?, last_http_status = ?, updated_at = ?,
		finished_at = ?
		WHERE id = ?`,
		j.EventID, j.DestinationID, j.MailboxID, j.MessageID, j.Status,
		j.Attempts, j.MaxAttempts, ms(j.NextAttemptAt), allowedJSON, j.PrivacyLevel,
		deliveryJSON, rawJSONString(j.Payload), j.EndpointHash, j.LastError, j.LastHTTPStatus,
		ms(j.UpdatedAt), ms(j.FinishedAt), j.ID)
	if err != nil {
		return mapWriteError("update job", err)
	}
	return requireAffected(res, "update job")
}

func (r *jobRepo) ListJobs(ctx context.Context, q domain.JobQuery) ([]domain.NotificationJob, error) {
	var where []string
	var args []any
	if q.MailboxID != "" {
		where = append(where, `mailbox_id = ?`)
		args = append(args, q.MailboxID)
	}
	if q.DestinationID != "" {
		where = append(where, `destination_id = ?`)
		args = append(args, q.DestinationID)
	}
	if len(q.Statuses) > 0 {
		statuses := dedupeStrings(q.Statuses)
		if len(statuses) > 0 {
			where = append(where, `status IN (`+placeholders(len(statuses))+`)`)
			args = append(args, stringArgs(statuses)...)
		}
	}
	query := `SELECT ` + jobCols + ` FROM notification_jobs`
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
	out := make([]domain.NotificationJob, 0)
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *jobRepo) ListDueJobs(ctx context.Context, now time.Time, limit int) ([]domain.NotificationJob, error) {
	rows, err := r.s.query(ctx, `SELECT `+jobCols+` FROM notification_jobs
		WHERE status = 'pending' AND next_attempt_at <= ?
		ORDER BY next_attempt_at ASC, id ASC LIMIT ?`, ms(now), positiveLimit(limit, 50))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.NotificationJob, 0)
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *jobRepo) DeleteJobsByMailbox(ctx context.Context, mailboxID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM notification_jobs WHERE mailbox_id = ?`, mailboxID)
	return err
}

func (r *jobRepo) CancelJobsByDestination(ctx context.Context, destinationID, reason string) (int64, error) {
	now := ms(time.Now())
	res, err := r.s.exec(ctx, `UPDATE notification_jobs
		SET status = 'canceled', last_error = ?, finished_at = ?, updated_at = ?
		WHERE destination_id = ? AND status = 'pending'`,
		reason, now, now, destinationID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

type linkRepo struct{ s *Store }

const linkCols = `token_hash, mailbox_id, message_id, provider_id, created_at, expires_at`

func scanLink(row rowScanner) (*domain.NotifyLink, error) {
	var l domain.NotifyLink
	var createdAt, expiresAt int64
	err := row.Scan(&l.TokenHash, &l.MailboxID, &l.MessageID, &l.ProviderID,
		&createdAt, &expiresAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	l.CreatedAt = fromMS(createdAt)
	l.ExpiresAt = fromMS(expiresAt)
	return &l, nil
}

func (r *linkRepo) CreateLink(ctx context.Context, l *domain.NotifyLink) error {
	if l == nil {
		return errInvalid("nil notify link")
	}
	_, err := r.s.exec(ctx, `INSERT INTO notify_links (
		token_hash, mailbox_id, message_id, provider_id, created_at, expires_at
	) VALUES (?, ?, ?, ?, ?, ?)`,
		l.TokenHash, l.MailboxID, l.MessageID, l.ProviderID,
		ms(l.CreatedAt), ms(l.ExpiresAt))
	return mapWriteError("create notify link", err)
}

func (r *linkRepo) GetLink(ctx context.Context, tokenHash string) (*domain.NotifyLink, error) {
	return scanLink(r.s.queryRow(ctx, `SELECT `+linkCols+`
		FROM notify_links WHERE token_hash = ?`, tokenHash))
}

func (r *linkRepo) DeleteExpiredLinks(ctx context.Context, before time.Time) (int64, error) {
	res, err := r.s.exec(ctx, `DELETE FROM notify_links WHERE expires_at <= ?`, ms(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (r *linkRepo) DeleteLinksByMailbox(ctx context.Context, mailboxID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM notify_links WHERE mailbox_id = ?`, mailboxID)
	return err
}
