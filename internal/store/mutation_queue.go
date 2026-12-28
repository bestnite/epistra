package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"mail/internal/domain"
)

type mutationQueueRepo struct{ s *Store }

// MutationJobs exposes the durable mail mutation queue.
func (s *Store) MutationJobs() domain.MutationQueueRepo {
	return &mutationQueueRepo{s: s}
}

const mutationJobCols = `seq, id, request_id, request_hash, mailbox_id, message_id,
	provider_id, op, folder_id, folder_label_id, state, attempts, last_error,
	unsupported, next_attempt_at, created_at, updated_at, finished_at`

func scanMutationJob(row rowScanner) (*domain.MutationJob, error) {
	var j domain.MutationJob
	var unsupported int64
	var next, created, updated, finished int64
	if err := row.Scan(&j.Seq, &j.ID, &j.RequestID, &j.RequestHash, &j.MailboxID,
		&j.MessageID, &j.ProviderID, &j.Op, &j.FolderID, &j.FolderLabelID, &j.State,
		&j.Attempts, &j.LastError, &unsupported, &next, &created, &updated, &finished); err != nil {
		return nil, err
	}
	j.Unsupported = unsupported != 0
	j.NextAttemptAt = fromMS(next)
	j.CreatedAt = fromMS(created)
	j.UpdatedAt = fromMS(updated)
	j.FinishedAt = fromMS(finished)
	return &j, nil
}

func (r *mutationQueueRepo) EnqueueMutationJobs(ctx context.Context, jobs []domain.MutationJob) error {
	if len(jobs) == 0 {
		return nil
	}
	now := time.Now().UTC()
	return r.s.withTx(ctx, func(ts *Store) error {
		for i := range jobs {
			job := &jobs[i]
			if job.MailboxID == "" || job.MessageID == "" || job.ProviderID == "" {
				return domain.Errorf(domain.ErrInvalid, "mutation job is incomplete")
			}
			if job.ID == "" {
				job.ID = domain.NewID("mut")
			}
			if job.State == "" {
				job.State = domain.MutationJobPending
			}
			if job.CreatedAt.IsZero() {
				job.CreatedAt = now
			}
			if job.UpdatedAt.IsZero() {
				job.UpdatedAt = now
			}
			if job.NextAttemptAt.IsZero() {
				job.NextAttemptAt = job.CreatedAt
			}
			unsupported := 0
			if job.Unsupported {
				unsupported = 1
			}
			res, err := ts.exec(ctx, `INSERT INTO mutation_jobs (
				id, request_id, request_hash, mailbox_id, message_id, provider_id,
				op, folder_id, folder_label_id, state, attempts, last_error,
				unsupported, next_attempt_at, created_at, updated_at, finished_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				job.ID, job.RequestID, job.RequestHash, job.MailboxID, job.MessageID, job.ProviderID,
				job.Op, job.FolderID, job.FolderLabelID, job.State, job.Attempts, job.LastError,
				unsupported, ms(job.NextAttemptAt), ms(job.CreatedAt), ms(job.UpdatedAt), ms(job.FinishedAt))
			if err != nil {
				return mapWriteError("enqueue mutation job", err)
			}
			if seq, serr := res.LastInsertId(); serr == nil {
				job.Seq = seq
			}
		}
		return nil
	})
}

func (r *mutationQueueRepo) ListMutationJobsByRequest(ctx context.Context, requestID string) ([]domain.MutationJob, error) {
	if requestID == "" {
		return nil, nil
	}
	rows, err := r.s.query(ctx, `SELECT `+mutationJobCols+` FROM mutation_jobs
		WHERE request_id = ? ORDER BY seq ASC`, requestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.MutationJob, 0, 4)
	for rows.Next() {
		job, serr := scanMutationJob(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *job)
	}
	return out, rows.Err()
}

func (r *mutationQueueRepo) GetMutationJob(ctx context.Context, id string) (*domain.MutationJob, error) {
	job, err := scanMutationJob(r.s.queryRow(ctx, `SELECT `+mutationJobCols+` FROM mutation_jobs WHERE id = ?`, id))
	if err != nil {
		return nil, mapNotFound(err)
	}
	return job, nil
}

func (r *mutationQueueRepo) ListMutationJobs(ctx context.Context, query domain.MutationQueueQuery) ([]domain.MutationJob, error) {
	limit := query.Limit
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	where := `WHERE 1=1`
	args := []any{}
	if query.MailboxID != "" {
		where += ` AND mailbox_id = ?`
		args = append(args, query.MailboxID)
	}
	if query.IncludeTerminal {
		if !query.Since.IsZero() {
			where += ` AND (state IN (?, ?, ?) OR finished_at >= ? OR updated_at >= ?)`
			args = append(args, domain.MutationJobPending, domain.MutationJobRunning, domain.MutationJobRetry, ms(query.Since), ms(query.Since))
		}
		args = append(args, limit)
		rows, err := r.s.query(ctx, `SELECT `+mutationJobCols+` FROM mutation_jobs `+where+`
			ORDER BY seq DESC LIMIT ?`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := make([]domain.MutationJob, 0, limit)
		for rows.Next() {
			job, serr := scanMutationJob(rows)
			if serr != nil {
				return nil, serr
			}
			out = append(out, *job)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		return out, nil
	}
	where += ` AND state IN (?, ?, ?)`
	args = append(args, domain.MutationJobPending, domain.MutationJobRunning, domain.MutationJobRetry)
	if !query.Since.IsZero() {
		where += ` AND updated_at >= ?`
		args = append(args, ms(query.Since))
	}
	args = append(args, limit)
	rows, err := r.s.query(ctx, `SELECT `+mutationJobCols+` FROM mutation_jobs `+where+`
		ORDER BY seq ASC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.MutationJob, 0, limit)
	for rows.Next() {
		job, serr := scanMutationJob(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *job)
	}
	return out, rows.Err()
}

func (r *mutationQueueRepo) ListRunningMutationJobs(ctx context.Context) ([]domain.MutationJob, error) {
	rows, err := r.s.query(ctx, `SELECT `+mutationJobCols+` FROM mutation_jobs
		WHERE state = ? ORDER BY seq ASC`, domain.MutationJobRunning)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.MutationJob, 0, 8)
	for rows.Next() {
		job, serr := scanMutationJob(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, *job)
	}
	return out, rows.Err()
}

// ClaimDueMutationJobs atomically marks due jobs running. A job is due only
// when no earlier unfinished job for the same mailbox message reference exists,
// so a retry wait blocks later operations on the same message.
func (r *mutationQueueRepo) ClaimDueMutationJobs(ctx context.Context, now time.Time, limit int) ([]domain.MutationJob, error) {
	if limit <= 0 || limit > 100 {
		limit = 32
	}
	nowMS := now.UTC().UnixMilli()
	var claimed []domain.MutationJob
	err := r.s.withTx(ctx, func(ts *Store) error {
		rows, err := ts.query(ctx, `SELECT `+mutationJobCols+` FROM mutation_jobs j
			WHERE j.state IN (?, ?)
			  AND j.next_attempt_at <= ?
			  AND NOT EXISTS (
				SELECT 1 FROM mutation_jobs e
				WHERE e.mailbox_id = j.mailbox_id
				  AND e.provider_id = j.provider_id
				  AND e.seq < j.seq
				  AND e.state IN (?, ?, ?, ?)
			  )
			ORDER BY j.seq ASC LIMIT ?`,
			domain.MutationJobPending, domain.MutationJobRetry, nowMS,
			domain.MutationJobPending, domain.MutationJobRunning, domain.MutationJobRetry, domain.MutationJobUnknown,
			limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			job, serr := scanMutationJob(rows)
			if serr != nil {
				rows.Close()
				return serr
			}
			claimed = append(claimed, *job)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		_ = rows.Close()
		for i := range claimed {
			job := &claimed[i]
			res, err := ts.exec(ctx, `UPDATE mutation_jobs SET state = ?, attempts = attempts + 1,
				updated_at = ?, next_attempt_at = 0
				WHERE id = ? AND state IN (?, ?)`,
				domain.MutationJobRunning, nowMS, job.ID,
				domain.MutationJobPending, domain.MutationJobRetry)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				// Claimed by another worker in a race; drop from this batch.
				job.State = ""
				continue
			}
			job.State = domain.MutationJobRunning
			job.Attempts++
			job.UpdatedAt = now.UTC()
			job.NextAttemptAt = time.Time{}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := claimed[:0]
	for _, job := range claimed {
		if job.State == domain.MutationJobRunning {
			out = append(out, job)
		}
	}
	return out, nil
}

func (r *mutationQueueRepo) UpdateMutationJob(ctx context.Context, job *domain.MutationJob) error {
	if job == nil || job.ID == "" {
		return domain.Errorf(domain.ErrInvalid, "mutation job id is required")
	}
	if job.UpdatedAt.IsZero() {
		job.UpdatedAt = time.Now().UTC()
	}
	var finished int64
	if job.State == domain.MutationJobSucceeded || job.State == domain.MutationJobFailed ||
		job.State == domain.MutationJobUnknown || job.State == domain.MutationJobSuperseded {
		if job.FinishedAt.IsZero() {
			job.FinishedAt = job.UpdatedAt
		}
		finished = ms(job.FinishedAt)
	}
	unsupported := 0
	if job.Unsupported {
		unsupported = 1
	}
	res, err := r.s.exec(ctx, `UPDATE mutation_jobs SET state = ?, attempts = ?, last_error = ?,
		unsupported = ?, next_attempt_at = ?, updated_at = ?, finished_at = ? WHERE id = ?`,
		job.State, job.Attempts, job.LastError, unsupported, ms(job.NextAttemptAt),
		ms(job.UpdatedAt), finished, job.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ResolveFollowingMutationJobs terminates unfinished jobs ordered after seq
// for one mailbox message reference. It is used when a provider reference is
// no longer valid (for example after an IMAP MOVE) or an earlier operation
// failed permanently.
func (r *mutationQueueRepo) ResolveFollowingMutationJobs(ctx context.Context, mailboxID, providerID string, seq int64, state, lastError string, now time.Time) (int64, error) {
	if mailboxID == "" || providerID == "" || seq <= 0 {
		return 0, nil
	}
	now = now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowMS := ms(now)
	res, err := r.s.exec(ctx, `UPDATE mutation_jobs
		SET state = ?, last_error = ?, next_attempt_at = 0, updated_at = ?, finished_at = ?
		WHERE mailbox_id = ? AND provider_id = ? AND seq > ?
		  AND state IN (?, ?, ?)`,
		state, lastError, nowMS, nowMS, mailboxID, providerID, seq,
		domain.MutationJobPending, domain.MutationJobRunning, domain.MutationJobRetry)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (r *mutationQueueRepo) DeleteMutationJobsByMailbox(ctx context.Context, mailboxID string) error {
	if mailboxID == "" {
		return nil
	}
	_, err := r.s.exec(ctx, `DELETE FROM mutation_jobs WHERE mailbox_id = ?`, mailboxID)
	return err
}

func (r *mutationQueueRepo) PruneFinishedMutationJobs(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return nil
	}
	_, err := r.s.exec(ctx, `DELETE FROM mutation_jobs
		WHERE state IN (?, ?, ?, ?) AND finished_at < ?`,
		domain.MutationJobSucceeded, domain.MutationJobFailed, domain.MutationJobUnknown,
		domain.MutationJobSuperseded, ms(before))
	return err
}

// Compile-time check that a Store exposes the optional queue capability.
var _ domain.MutationQueueStore = (*Store)(nil)

// Keep errors imported for mapNotFound callers in this file.
var _ = errors.Is
