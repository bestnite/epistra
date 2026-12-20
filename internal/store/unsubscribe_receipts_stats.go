package store

import (
	"context"
	"strings"
	"time"

	"mail/internal/domain"
)

type unsubscribeRepo struct{ s *Store }

const unsubscribeCols = `id, mailbox_id, message_id, method, target_host, status,
	http_status, detail, created_at, updated_at`

func scanUnsubscribe(row rowScanner) (*domain.UnsubscribeAttempt, error) {
	var a domain.UnsubscribeAttempt
	var httpStatus, createdAt, updatedAt int64
	err := row.Scan(&a.ID, &a.MailboxID, &a.MessageID, &a.Method, &a.TargetHost,
		&a.Status, &httpStatus, &a.Detail, &createdAt, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	a.HTTPStatus = int(httpStatus)
	a.CreatedAt = fromMS(createdAt)
	a.UpdatedAt = fromMS(updatedAt)
	return &a, nil
}

func (r *unsubscribeRepo) CreateUnsubscribeAttempt(ctx context.Context, a *domain.UnsubscribeAttempt) error {
	if a == nil {
		return errInvalid("nil unsubscribe attempt")
	}
	_, err := r.s.exec(ctx, `INSERT INTO unsubscribe_attempts (
		id, mailbox_id, message_id, method, target_host, status, http_status,
		detail, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.MailboxID, a.MessageID, a.Method, a.TargetHost, a.Status,
		a.HTTPStatus, a.Detail, ms(a.CreatedAt), ms(a.UpdatedAt))
	return mapWriteError("create unsubscribe attempt", err)
}

func (r *unsubscribeRepo) UpdateUnsubscribeAttempt(ctx context.Context, a *domain.UnsubscribeAttempt) error {
	if a == nil {
		return errInvalid("nil unsubscribe attempt")
	}
	res, err := r.s.exec(ctx, `UPDATE unsubscribe_attempts SET
		mailbox_id = ?, message_id = ?, method = ?, target_host = ?, status = ?,
		http_status = ?, detail = ?, updated_at = ?
		WHERE id = ?`,
		a.MailboxID, a.MessageID, a.Method, a.TargetHost, a.Status,
		a.HTTPStatus, a.Detail, ms(a.UpdatedAt), a.ID)
	if err != nil {
		return mapWriteError("update unsubscribe attempt", err)
	}
	return requireAffected(res, "update unsubscribe attempt")
}

func (r *unsubscribeRepo) GetUnsubscribeAttempt(ctx context.Context, id string) (*domain.UnsubscribeAttempt, error) {
	return scanUnsubscribe(r.s.queryRow(ctx, `SELECT `+unsubscribeCols+`
		FROM unsubscribe_attempts WHERE id = ?`, id))
}

func (r *unsubscribeRepo) LatestUnsubscribeAttempt(ctx context.Context, mailboxID, messageID, method, targetHost string) (*domain.UnsubscribeAttempt, error) {
	return scanUnsubscribe(r.s.queryRow(ctx, `SELECT `+unsubscribeCols+`
		FROM unsubscribe_attempts
		WHERE mailbox_id = ? AND message_id = ? AND method = ? AND target_host = ?
		ORDER BY created_at DESC, id DESC LIMIT 1`,
		mailboxID, messageID, method, targetHost))
}

func (r *unsubscribeRepo) ListUnsubscribeAttempts(ctx context.Context, mailboxID, messageID string, limit int) ([]domain.UnsubscribeAttempt, error) {
	var where []string
	var args []any
	if mailboxID != "" {
		where = append(where, `mailbox_id = ?`)
		args = append(args, mailboxID)
	}
	if messageID != "" {
		where = append(where, `message_id = ?`)
		args = append(args, messageID)
	}
	query := `SELECT ` + unsubscribeCols + ` FROM unsubscribe_attempts`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, positiveLimit(limit, 50))
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.UnsubscribeAttempt, 0)
	for rows.Next() {
		a, err := scanUnsubscribe(rows)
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

func (r *unsubscribeRepo) DeleteUnsubscribeAttemptsByMailbox(ctx context.Context, mailboxID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM unsubscribe_attempts WHERE mailbox_id = ?`, mailboxID)
	return err
}

func (r *unsubscribeRepo) MarkPendingUnsubscribeUnknown(ctx context.Context) (int64, error) {
	res, err := r.s.exec(ctx, `UPDATE unsubscribe_attempts SET status = 'unknown', updated_at = ?
		WHERE status = 'pending'`, ms(time.Now()))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

type receiptRepo struct{ s *Store }

const receiptCols = `id, mailbox_id, message_id, recipient, status, attempt_id,
	detail, created_at, updated_at`

func scanReceipt(row rowScanner) (*domain.ReceiptRecord, error) {
	var rec domain.ReceiptRecord
	var createdAt, updatedAt int64
	err := row.Scan(&rec.ID, &rec.MailboxID, &rec.MessageID, &rec.Recipient,
		&rec.Status, &rec.AttemptID, &rec.Detail, &createdAt, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	rec.CreatedAt = fromMS(createdAt)
	rec.UpdatedAt = fromMS(updatedAt)
	return &rec, nil
}

func (r *receiptRepo) ClaimReceipt(ctx context.Context, rec *domain.ReceiptRecord) (bool, *domain.ReceiptRecord, error) {
	if rec == nil {
		return false, nil, errInvalid("nil receipt")
	}
	if rec.ID == "" {
		rec.ID = domain.NewID("rcpt")
	}
	var inserted bool
	var existing *domain.ReceiptRecord
	err := r.s.withTx(ctx, func(ts *Store) error {
		res, err := ts.exec(ctx, `INSERT INTO receipts (
			id, mailbox_id, message_id, recipient, status, attempt_id, detail,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(mailbox_id, message_id, recipient) DO NOTHING`,
			rec.ID, rec.MailboxID, rec.MessageID, rec.Recipient, rec.Status,
			rec.AttemptID, rec.Detail, ms(rec.CreatedAt), ms(rec.UpdatedAt))
		if err != nil {
			return mapWriteError("claim receipt", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n > 0 {
			inserted = true
			return nil
		}
		existing, err = scanReceipt(ts.queryRow(ctx, `SELECT `+receiptCols+`
			FROM receipts WHERE mailbox_id = ? AND message_id = ? AND recipient = ?`,
			rec.MailboxID, rec.MessageID, rec.Recipient))
		return err
	})
	if err != nil {
		return false, nil, err
	}
	return inserted, existing, nil
}

func (r *receiptRepo) UpdateReceipt(ctx context.Context, rec *domain.ReceiptRecord) error {
	if rec == nil {
		return errInvalid("nil receipt")
	}
	res, err := r.s.exec(ctx, `UPDATE receipts SET
		mailbox_id = ?, message_id = ?, recipient = ?, status = ?, attempt_id = ?,
		detail = ?, updated_at = ?
		WHERE id = ?`,
		rec.MailboxID, rec.MessageID, rec.Recipient, rec.Status, rec.AttemptID,
		rec.Detail, ms(rec.UpdatedAt), rec.ID)
	if err != nil {
		return mapWriteError("update receipt", err)
	}
	return requireAffected(res, "update receipt")
}

func (r *receiptRepo) ListReceiptsForMessage(ctx context.Context, mailboxID, messageID string) ([]domain.ReceiptRecord, error) {
	rows, err := r.s.query(ctx, `SELECT `+receiptCols+` FROM receipts
		WHERE mailbox_id = ? AND message_id = ? ORDER BY created_at ASC, id ASC`,
		mailboxID, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.ReceiptRecord, 0)
	for rows.Next() {
		rec, err := scanReceipt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *receiptRepo) DeleteReceiptsByMailbox(ctx context.Context, mailboxID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM receipts WHERE mailbox_id = ?`, mailboxID)
	return err
}

type statsRepo struct{ s *Store }

func (r *statsRepo) CacheStats(ctx context.Context) (domain.CacheStats, error) {
	var st domain.CacheStats
	err := r.s.queryRow(ctx, `SELECT
		(SELECT COUNT(*) FROM messages),
		(SELECT COALESCE(SUM(size), 0) FROM messages),
		(SELECT COUNT(*) FROM mailboxes),
		(SELECT COUNT(*) FROM drafts),
		(SELECT COUNT(*) FROM uploads),
		(SELECT COALESCE(SUM(size), 0) FROM uploads),
		(SELECT COUNT(*) FROM notification_jobs WHERE status = 'pending'),
		(SELECT COUNT(*) FROM notification_jobs WHERE status = 'failed'),
		(SELECT COUNT(*) FROM send_attempts WHERE status IN ('pending', 'unknown'))`).
		Scan(&st.Messages, &st.MessageBytes, &st.Mailboxes, &st.Drafts,
			&st.Uploads, &st.UploadBytes, &st.PendingJobs, &st.FailedJobs,
			&st.UnresolvedAug)
	return st, err
}
