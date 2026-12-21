package store

import (
	"context"
	"fmt"

	"mail/internal/domain"
)

type syncStateRepo struct{ s *Store }

const syncStateCols = `mailbox_id, scope, folder_id, cursor, baseline_done,
	last_success_at, last_attempt_at, last_error, failure_count, next_run_at,
	possible_gap, gap_note, updated_at`

func scanSyncState(row rowScanner) (*domain.SyncState, error) {
	var st domain.SyncState
	var baselineDone, possibleGap int64
	var lastSuccess, lastAttempt, nextRun, updatedAt int64
	err := row.Scan(&st.MailboxID, &st.Scope, &st.FolderID, &st.Cursor, &baselineDone,
		&lastSuccess, &lastAttempt, &st.LastError, &st.FailureCount, &nextRun,
		&possibleGap, &st.GapNote, &updatedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	st.BaselineDone = intBool(baselineDone)
	st.PossibleGap = intBool(possibleGap)
	st.LastSuccessAt = fromMS(lastSuccess)
	st.LastAttemptAt = fromMS(lastAttempt)
	st.NextRunAt = fromMS(nextRun)
	st.UpdatedAt = fromMS(updatedAt)
	return &st, nil
}

func (r *syncStateRepo) GetSyncState(ctx context.Context, mailboxID, scope, folderID string) (*domain.SyncState, error) {
	return scanSyncState(r.s.queryRow(ctx, `SELECT `+syncStateCols+` FROM sync_states
		WHERE mailbox_id = ? AND scope = ? AND folder_id = ?`, mailboxID, scope, folderID))
}

func (r *syncStateRepo) PutSyncState(ctx context.Context, st *domain.SyncState) error {
	_, err := r.s.exec(ctx, `INSERT INTO sync_states (
		mailbox_id, scope, folder_id, cursor, baseline_done, last_success_at,
		last_attempt_at, last_error, failure_count, next_run_at, possible_gap,
		gap_note, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(mailbox_id, scope, folder_id) DO UPDATE SET
		cursor = excluded.cursor,
		baseline_done = excluded.baseline_done,
		last_success_at = excluded.last_success_at,
		last_attempt_at = excluded.last_attempt_at,
		last_error = excluded.last_error,
		failure_count = excluded.failure_count,
		next_run_at = excluded.next_run_at,
		possible_gap = excluded.possible_gap,
		gap_note = excluded.gap_note,
		updated_at = excluded.updated_at`,
		st.MailboxID, st.Scope, st.FolderID, st.Cursor, boolInt(st.BaselineDone),
		ms(st.LastSuccessAt), ms(st.LastAttemptAt), st.LastError, st.FailureCount,
		ms(st.NextRunAt), boolInt(st.PossibleGap), st.GapNote, ms(st.UpdatedAt))
	return mapWriteError("put sync state", err)
}

func (r *syncStateRepo) ListSyncStates(ctx context.Context, mailboxID string) ([]domain.SyncState, error) {
	if mailboxID != "" {
		return r.listStates(ctx, ` WHERE mailbox_id = ?`, mailboxID)
	}
	return r.listStates(ctx, "")
}

func (r *syncStateRepo) ListInboxStates(ctx context.Context) ([]domain.SyncState, error) {
	return r.listStates(ctx, ` WHERE scope = 'inbox'`)
}

func (r *syncStateRepo) listStates(ctx context.Context, where string, args ...any) ([]domain.SyncState, error) {
	query := `SELECT ` + syncStateCols + ` FROM sync_states` + where + ` ORDER BY mailbox_id ASC, scope ASC, folder_id ASC`
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.SyncState, 0)
	for rows.Next() {
		st, err := scanSyncState(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *syncStateRepo) DeleteSyncStates(ctx context.Context, mailboxID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM sync_states WHERE mailbox_id = ?`, mailboxID)
	return err
}

type arrivalRepo struct{ s *Store }

const arrivalCols = `id, mailbox_id, message_id, provider_id, kind, decision,
	rule_id, destination_ids_json, job_ids_json, received_at, recorded_at`

func scanArrival(row rowScanner) (*domain.ArrivalRecord, error) {
	var a domain.ArrivalRecord
	var destJSON, jobsJSON string
	var receivedAt, recordedAt int64
	err := row.Scan(&a.ID, &a.MailboxID, &a.MessageID, &a.ProviderID, &a.Kind,
		&a.Decision, &a.RuleID, &destJSON, &jobsJSON, &receivedAt, &recordedAt)
	if err != nil {
		return nil, mapNotFound(err)
	}
	a.ReceivedAt = fromMS(receivedAt)
	a.RecordedAt = fromMS(recordedAt)
	a.DestinationIDs, err = parseSlice[string](destJSON)
	if err != nil {
		return nil, err
	}
	a.NotificationJobIDs, err = parseSlice[string](jobsJSON)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (r *arrivalRepo) ClaimArrival(ctx context.Context, rec *domain.ArrivalRecord) (bool, *domain.ArrivalRecord, error) {
	if rec == nil {
		return false, nil, errInvalid("nil arrival")
	}
	if rec.ID == "" {
		rec.ID = domain.NewID("arr")
	}
	destJSON, err := jsonSlice(rec.DestinationIDs)
	if err != nil {
		return false, nil, err
	}
	jobsJSON, err := jsonSlice(rec.NotificationJobIDs)
	if err != nil {
		return false, nil, err
	}
	var inserted bool
	var existing *domain.ArrivalRecord
	err = r.s.withTx(ctx, func(ts *Store) error {
		res, err := ts.exec(ctx, `INSERT INTO arrivals (
			id, mailbox_id, message_id, provider_id, kind, decision, rule_id,
			destination_ids_json, job_ids_json, received_at, recorded_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(mailbox_id, provider_id) DO NOTHING`,
			rec.ID, rec.MailboxID, rec.MessageID, rec.ProviderID, rec.Kind,
			rec.Decision, rec.RuleID, destJSON, jobsJSON, ms(rec.ReceivedAt), ms(rec.RecordedAt))
		if err != nil {
			return mapWriteError("claim arrival", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n > 0 {
			inserted = true
			return nil
		}
		existing, err = scanArrival(ts.queryRow(ctx, `SELECT `+arrivalCols+` FROM arrivals
			WHERE mailbox_id = ? AND provider_id = ?`, rec.MailboxID, rec.ProviderID))
		return err
	})
	if err != nil {
		return false, nil, err
	}
	return inserted, existing, nil
}

func (r *arrivalRepo) InsertArrival(ctx context.Context, rec *domain.ArrivalRecord) error {
	if rec == nil {
		return errInvalid("nil arrival")
	}
	if rec.ID == "" {
		rec.ID = domain.NewID("arr")
	}
	destJSON, err := jsonSlice(rec.DestinationIDs)
	if err != nil {
		return err
	}
	jobsJSON, err := jsonSlice(rec.NotificationJobIDs)
	if err != nil {
		return err
	}
	_, err = r.s.exec(ctx, `INSERT INTO arrivals (
		id, mailbox_id, message_id, provider_id, kind, decision, rule_id,
		destination_ids_json, job_ids_json, received_at, recorded_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.MailboxID, rec.MessageID, rec.ProviderID, rec.Kind,
		rec.Decision, rec.RuleID, destJSON, jobsJSON, ms(rec.ReceivedAt), ms(rec.RecordedAt))
	return mapWriteError("insert arrival", err)
}

func (r *arrivalRepo) GetArrivalByProviderID(ctx context.Context, mailboxID, providerID string) (*domain.ArrivalRecord, error) {
	return scanArrival(r.s.queryRow(ctx, `SELECT `+arrivalCols+` FROM arrivals
		WHERE mailbox_id = ? AND provider_id = ?`, mailboxID, providerID))
}

func (r *arrivalRepo) SetArrivalJobs(ctx context.Context, id string, destIDs, jobIDs []string) error {
	destJSON, err := jsonSlice(destIDs)
	if err != nil {
		return err
	}
	jobsJSON, err := jsonSlice(jobIDs)
	if err != nil {
		return err
	}
	res, err := r.s.exec(ctx, `UPDATE arrivals SET destination_ids_json = ?, job_ids_json = ?
		WHERE id = ?`, destJSON, jobsJSON, id)
	if err != nil {
		return mapWriteError("set arrival jobs", err)
	}
	return requireAffected(res, "set arrival jobs")
}

func (r *arrivalRepo) ListArrivals(ctx context.Context, mailboxID string, limit int) ([]domain.ArrivalRecord, error) {
	query := `SELECT ` + arrivalCols + ` FROM arrivals`
	var args []any
	if mailboxID != "" {
		query += ` WHERE mailbox_id = ?`
		args = append(args, mailboxID)
	}
	query += ` ORDER BY recorded_at DESC, id DESC LIMIT ?`
	args = append(args, positiveLimit(limit, 50))
	rows, err := r.s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.ArrivalRecord, 0)
	for rows.Next() {
		a, err := scanArrival(rows)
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

func (r *arrivalRepo) DeleteArrivals(ctx context.Context, mailboxID string) error {
	_, err := r.s.exec(ctx, `DELETE FROM arrivals WHERE mailbox_id = ?`, mailboxID)
	return err
}

func errInvalid(msg string) error {
	return fmt.Errorf("%w: %s", domain.ErrInvalid, msg)
}
