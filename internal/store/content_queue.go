package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"mail/internal/domain"
)

type contentQueueRepo struct{ s *Store }

// ContentJobs exposes the durable body-prefetch queue. It is intentionally not
// part of domain.Store; callers that need it type-assert ContentQueueStore.
func (s *Store) ContentJobs() domain.ContentQueueRepo {
	return &contentQueueRepo{s: s}
}

const contentJobCols = `id, mailbox_id, message_id, provider_id, folder_id, source,
	state, attempts, bytes, last_error, next_attempt_at, created_at, updated_at, finished_at`

func scanContentJob(row rowScanner) (*domain.ContentJob, error) {
	var j domain.ContentJob
	var next, created, updated, finished int64
	if err := row.Scan(&j.ID, &j.MailboxID, &j.MessageID, &j.ProviderID, &j.FolderID,
		&j.Source, &j.State, &j.Attempts, &j.Bytes, &j.LastError, &next, &created,
		&updated, &finished); err != nil {
		return nil, err
	}
	j.NextAttemptAt = fromMS(next)
	j.CreatedAt = fromMS(created)
	j.UpdatedAt = fromMS(updated)
	j.FinishedAt = fromMS(finished)
	return &j, nil
}

func (r *contentQueueRepo) EnqueueContentJob(ctx context.Context, job *domain.ContentJob) (bool, error) {
	if job == nil || job.MailboxID == "" || job.MessageID == "" || job.ProviderID == "" {
		return false, domain.Errorf(domain.ErrInvalid, "content job is incomplete")
	}
	if job.ID == "" {
		job.ID = domain.NewID("cjb")
	}
	if job.Source == "" {
		job.Source = domain.ContentSourceArrival
	}
	if job.State == "" {
		job.State = domain.ContentJobPending
	}
	now := time.Now().UTC()
	if job.CreatedAt.IsZero() {
		job.CreatedAt = now
	}
	if job.UpdatedAt.IsZero() {
		job.UpdatedAt = now
	}
	res, err := r.s.exec(ctx, `INSERT INTO content_jobs (
		id, mailbox_id, message_id, provider_id, folder_id, source, state,
		attempts, bytes, last_error, next_attempt_at, created_at, updated_at, finished_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(mailbox_id, message_id, source) DO NOTHING`,
		job.ID, job.MailboxID, job.MessageID, job.ProviderID, job.FolderID, job.Source,
		job.State, job.Attempts, job.Bytes, job.LastError, ms(job.NextAttemptAt),
		ms(job.CreatedAt), ms(job.UpdatedAt), ms(job.FinishedAt))
	if err != nil {
		return false, mapWriteError("enqueue content job", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (r *contentQueueRepo) ResetRunningContentJobs(ctx context.Context) error {
	now := ms(time.Now().UTC())
	_, err := r.s.exec(ctx, `UPDATE content_jobs SET state = ?, updated_at = ?, next_attempt_at = ?
		WHERE state = ?`, domain.ContentJobPending, now, now, domain.ContentJobRunning)
	return err
}

func (r *contentQueueRepo) ListDueContentJobs(ctx context.Context, mailboxID string, now time.Time, limit int) ([]domain.ContentJob, error) {
	if limit <= 0 {
		limit = 8
	}
	nowMS := now.UTC().UnixMilli()

	// Arrival jobs always outrank archive jobs. Query the source groups
	// separately instead of sorting the whole due set by a CASE expression,
	// and order by next_attempt_at, id so the due index supplies the order
	// and each query can stop at LIMIT without a temporary sort. The arrival
	// id subquery keeps a large archive backlog from being scanned when only
	// a few arrival jobs are due.
	arrivalFilter := `source = ? AND state = ?`
	arrivalArgs := []any{domain.ContentSourceArrival, domain.ContentJobPending}
	if mailboxID != "" {
		arrivalFilter = `mailbox_id = ? AND ` + arrivalFilter
		arrivalArgs = []any{mailboxID, domain.ContentSourceArrival, domain.ContentJobPending}
	}
	arrivalQuery := `SELECT ` + contentJobCols + ` FROM content_jobs
		WHERE id IN (SELECT id FROM content_jobs WHERE ` + arrivalFilter + `)
		AND next_attempt_at <= ?
		ORDER BY next_attempt_at ASC, id ASC LIMIT ?`
	arrivalArgs = append(arrivalArgs, nowMS, limit)
	arrivals, err := r.queryContentJobs(ctx, arrivalQuery, arrivalArgs, limit)
	if err != nil {
		return nil, err
	}
	if len(arrivals) >= limit {
		return arrivals[:limit], nil
	}

	remaining := limit - len(arrivals)
	query := `SELECT ` + contentJobCols + ` FROM content_jobs
		WHERE next_attempt_at <= ? AND state = ? AND source <> ?`
	args := []any{nowMS, domain.ContentJobPending, domain.ContentSourceArrival}
	if mailboxID != "" {
		query += ` AND mailbox_id = ?`
		args = append(args, mailboxID)
	}
	query += ` ORDER BY next_attempt_at ASC, id ASC LIMIT ?`
	args = append(args, remaining)
	rest, err := r.queryContentJobs(ctx, query, args, remaining)
	if err != nil {
		return nil, err
	}
	return append(arrivals, rest...), nil
}

func (r *contentQueueRepo) queryContentJobs(ctx context.Context, query string, args []any, capacity int) ([]domain.ContentJob, error) {
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.ContentJob, 0, capacity)
	for rows.Next() {
		job, serr := scanContentJob(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *job)
	}
	return out, rows.Err()
}

func (r *contentQueueRepo) HasPendingContentJobs(ctx context.Context, mailboxID, source string) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM content_jobs
		WHERE mailbox_id = ? AND state IN (?, ?)`
	args := []any{mailboxID, domain.ContentJobPending, domain.ContentJobRunning}
	if source != "" {
		query += ` AND source = ?`
		args = append(args, source)
	}
	query += `)`
	var exists bool
	if err := r.s.queryRow(ctx, query, args...).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func (r *contentQueueRepo) FinishContentJob(ctx context.Context, id, state string, attempts int, bytes int64, lastError string, nextAttemptAt time.Time) error {
	now := time.Now().UTC()
	var finished int64
	if state == domain.ContentJobDone || state == domain.ContentJobFailed {
		finished = now.UnixMilli()
	}
	res, err := r.s.exec(ctx, `UPDATE content_jobs SET state = ?, attempts = ?, bytes = ?,
		last_error = ?, next_attempt_at = ?, updated_at = ?, finished_at = ? WHERE id = ?`,
		state, attempts, bytes, lastError, ms(nextAttemptAt), now.UnixMilli(), finished, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (r *contentQueueRepo) CountContentJobs(ctx context.Context, mailboxID, source string) (domain.ContentJobCounts, error) {
	var out domain.ContentJobCounts
	query := `SELECT
		COUNT(*),
		COALESCE(SUM(CASE WHEN state = 'done' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state = 'failed' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state IN ('pending', 'running') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state = 'done' THEN bytes ELSE 0 END), 0)
		FROM content_jobs WHERE mailbox_id = ?`
	args := []any{mailboxID}
	if source != "" {
		query += ` AND source = ?`
		args = append(args, source)
	}
	err := r.s.queryRow(ctx, query, args...).Scan(&out.Total, &out.Done, &out.Failed, &out.Pending, &out.Bytes)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	return out, nil
}

func (r *contentQueueRepo) DeleteContentJobsByMailbox(ctx context.Context, mailboxID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM content_jobs WHERE mailbox_id = ?`, mailboxID)
	return err
}

func (r *contentQueueRepo) ArchiveFolderCounts(ctx context.Context, mailboxID, source string) ([]domain.ArchiveFolderProgress, error) {
	query := `SELECT folder_id, COUNT(*),
		COALESCE(SUM(CASE WHEN state = 'done' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state = 'failed' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state IN ('pending', 'running') THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN state = 'done' THEN bytes ELSE 0 END), 0)
		FROM content_jobs WHERE mailbox_id = ?`
	args := []any{mailboxID}
	if source != "" {
		query += ` AND source = ?`
		args = append(args, source)
	}
	query += ` GROUP BY folder_id ORDER BY folder_id`
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ArchiveFolderProgress
	for rows.Next() {
		var f domain.ArchiveFolderProgress
		if err := rows.Scan(&f.FolderID, &f.Total, &f.Processed, &f.Failed, &f.Pending, &f.Bytes); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (r *contentQueueRepo) ListFailedContentJobs(ctx context.Context, mailboxID, source string, limit int) ([]domain.ContentJob, error) {
	if limit <= 0 {
		limit = 20
	}
	query := `SELECT ` + contentJobCols + ` FROM content_jobs WHERE mailbox_id = ? AND state = 'failed'`
	args := []any{mailboxID}
	if source != "" {
		query += ` AND source = ?`
		args = append(args, source)
	}
	query += ` ORDER BY updated_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ContentJob
	for rows.Next() {
		job, serr := scanContentJob(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *job)
	}
	return out, rows.Err()
}

func (r *contentQueueRepo) RetryFailedContentJobs(ctx context.Context, mailboxID, source string) (int64, error) {
	now := time.Now().UTC().UnixMilli()
	query := `UPDATE content_jobs SET state = ?, attempts = 0, last_error = '', next_attempt_at = ?, updated_at = ?, finished_at = 0 WHERE mailbox_id = ? AND state = 'failed'`
	args := []any{domain.ContentJobPending, now, now, mailboxID}
	if source != "" {
		query += ` AND source = ?`
		args = append(args, source)
	}
	res, err := r.s.exec(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
