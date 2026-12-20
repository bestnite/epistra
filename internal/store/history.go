package store

import (
	"context"
	"time"

	"mail/internal/domain"
)

var _ domain.HistoryRetentionRepo = (*Store)(nil)

// DeleteFinishedAttemptsBefore removes terminal attempts that no longer need
// user action. Pending, unknown and partial attempts are deliberately retained.
func (s *Store) DeleteFinishedAttemptsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.exec(ctx, `DELETE FROM send_attempts
		WHERE status IN ('accepted', 'rejected') AND updated_at < ?`, ms(cutoff))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteFinishedNotificationJobsBefore removes delivered or canceled jobs.
// Failed jobs stay available for explicit replay, and pending/sending jobs are
// never removed. The arrival ledger is intentionally untouched so duplicate
// events cannot create new notification jobs.
func (s *Store) DeleteFinishedNotificationJobsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.exec(ctx, `DELETE FROM notification_jobs
		WHERE status IN ('sent', 'canceled')
		AND CASE WHEN finished_at > 0 THEN finished_at ELSE updated_at END < ?`, ms(cutoff))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteFinishedUnsubscribeAttemptsBefore removes terminal unsubscribe attempts
// while retaining pending and unknown outcomes.
func (s *Store) DeleteFinishedUnsubscribeAttemptsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.exec(ctx, `DELETE FROM unsubscribe_attempts
		WHERE status IN ('accepted', 'rejected') AND updated_at < ?`, ms(cutoff))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
