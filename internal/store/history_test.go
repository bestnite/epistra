package store

import (
	"testing"
	"time"

	"mail/internal/domain"
)

func testHistoryRetention(t *testing.T, s *Store) {
	ctx := testCtx(t)
	cutoff := at(10_000)
	retention, ok := any(s).(domain.HistoryRetentionRepo)
	if !ok {
		t.Fatal("store does not implement HistoryRetentionRepo")
	}

	attempt := func(id, status string, updated time.Time) *domain.SendAttempt {
		return &domain.SendAttempt{
			ID: id, MailboxID: "mb1", DraftID: "dr_" + id, DraftVersion: 1,
			IdempotencyKey: "idem", Status: status,
			CreatedAt: at(0), UpdatedAt: updated,
		}
	}
	attempts := []*domain.SendAttempt{
		attempt("att_acc_old", "accepted", cutoff.Add(-time.Millisecond)),
		attempt("att_rej_old", "rejected", cutoff.Add(-time.Millisecond)),
		attempt("att_acc_edge", "accepted", cutoff),
		attempt("att_acc_new", "accepted", cutoff.Add(time.Millisecond)),
		attempt("att_pending_old", "pending", cutoff.Add(-time.Hour)),
		attempt("att_unknown_old", "unknown", cutoff.Add(-time.Hour)),
		attempt("att_partial_old", "partial", cutoff.Add(-time.Hour)),
	}
	for _, a := range attempts {
		noErr(t, s.Attempts().CreateAttempt(ctx, a))
	}
	deleted, err := retention.DeleteFinishedAttemptsBefore(ctx, cutoff)
	noErr(t, err)
	if deleted != 2 {
		t.Fatalf("deleted attempts = %d, want 2", deleted)
	}
	for _, id := range []string{"att_acc_old", "att_rej_old"} {
		_, err := s.Attempts().GetAttempt(ctx, id)
		wantNotFound(t, err)
	}
	for _, id := range []string{"att_acc_edge", "att_acc_new", "att_pending_old", "att_unknown_old", "att_partial_old"} {
		if _, err := s.Attempts().GetAttempt(ctx, id); err != nil {
			t.Fatalf("attempt %s was removed: %v", id, err)
		}
	}
	deleted, err = retention.DeleteFinishedAttemptsBefore(ctx, cutoff)
	noErr(t, err)
	if deleted != 0 {
		t.Fatalf("second attempt prune = %d, want 0", deleted)
	}

	job := func(id, status string, updated, finished time.Time) *domain.NotificationJob {
		return &domain.NotificationJob{
			ID: id, EventID: "ev_" + id, DestinationID: "dest1", MailboxID: "mb1",
			MessageID: "msg1", Status: status, MaxAttempts: 1, NextAttemptAt: at(0),
			Payload: []byte(`{}`), AllowedFields: []string{},
			CreatedAt: at(0), UpdatedAt: updated, FinishedAt: finished,
		}
	}
	jobs := []*domain.NotificationJob{
		job("job_sent_old", "sent", cutoff.Add(-time.Millisecond), cutoff.Add(-time.Millisecond)),
		job("job_canceled_old", "canceled", cutoff.Add(-time.Millisecond), cutoff.Add(-time.Millisecond)),
		job("job_sent_fallback", "sent", cutoff.Add(-time.Millisecond), time.Time{}),
		job("job_sent_edge", "sent", cutoff, cutoff),
		job("job_sent_new", "sent", cutoff.Add(time.Millisecond), cutoff.Add(time.Millisecond)),
		job("job_failed_old", "failed", cutoff.Add(-time.Hour), cutoff.Add(-time.Hour)),
		job("job_pending_old", "pending", cutoff.Add(-time.Hour), time.Time{}),
		job("job_sending_old", "sending", cutoff.Add(-time.Hour), time.Time{}),
	}
	for _, j := range jobs {
		inserted, err := s.Jobs().CreateJob(ctx, j)
		noErr(t, err)
		if !inserted {
			t.Fatalf("job %s was not inserted", j.ID)
		}
	}
	deleted, err = retention.DeleteFinishedNotificationJobsBefore(ctx, cutoff)
	noErr(t, err)
	if deleted != 3 {
		t.Fatalf("deleted notification jobs = %d, want 3", deleted)
	}
	for _, id := range []string{"job_sent_old", "job_canceled_old", "job_sent_fallback"} {
		_, err := s.Jobs().GetJob(ctx, id)
		wantNotFound(t, err)
	}
	for _, id := range []string{"job_sent_edge", "job_sent_new", "job_failed_old", "job_pending_old", "job_sending_old"} {
		if _, err := s.Jobs().GetJob(ctx, id); err != nil {
			t.Fatalf("notification job %s was removed: %v", id, err)
		}
	}
	deleted, err = retention.DeleteFinishedNotificationJobsBefore(ctx, cutoff)
	noErr(t, err)
	if deleted != 0 {
		t.Fatalf("second job prune = %d, want 0", deleted)
	}

	unsub := func(id, status string, updated time.Time) *domain.UnsubscribeAttempt {
		return &domain.UnsubscribeAttempt{
			ID: id, MailboxID: "mb1", MessageID: "msg1", Method: "one_click",
			TargetHost: "lists.example", Status: status,
			CreatedAt: at(0), UpdatedAt: updated,
		}
	}
	unsubs := []*domain.UnsubscribeAttempt{
		unsub("un_acc_old", "accepted", cutoff.Add(-time.Millisecond)),
		unsub("un_rej_old", "rejected", cutoff.Add(-time.Millisecond)),
		unsub("un_acc_edge", "accepted", cutoff),
		unsub("un_acc_new", "accepted", cutoff.Add(time.Millisecond)),
		unsub("un_pending_old", "pending", cutoff.Add(-time.Hour)),
		unsub("un_unknown_old", "unknown", cutoff.Add(-time.Hour)),
	}
	for _, u := range unsubs {
		noErr(t, s.Unsubscribes().CreateUnsubscribeAttempt(ctx, u))
	}
	deleted, err = retention.DeleteFinishedUnsubscribeAttemptsBefore(ctx, cutoff)
	noErr(t, err)
	if deleted != 2 {
		t.Fatalf("deleted unsubscribe attempts = %d, want 2", deleted)
	}
	for _, id := range []string{"un_acc_old", "un_rej_old"} {
		_, err := s.Unsubscribes().GetUnsubscribeAttempt(ctx, id)
		wantNotFound(t, err)
	}
	for _, id := range []string{"un_acc_edge", "un_acc_new", "un_pending_old", "un_unknown_old"} {
		if _, err := s.Unsubscribes().GetUnsubscribeAttempt(ctx, id); err != nil {
			t.Fatalf("unsubscribe attempt %s was removed: %v", id, err)
		}
	}
	deleted, err = retention.DeleteFinishedUnsubscribeAttemptsBefore(ctx, cutoff)
	noErr(t, err)
	if deleted != 0 {
		t.Fatalf("second unsubscribe prune = %d, want 0", deleted)
	}

	// The arrival ledger backs notification deduplication and is never pruned
	// by history retention.
	arrival := &domain.ArrivalRecord{
		ID: "arr_old", MailboxID: "mb1", MessageID: "msg1", ProviderID: "prov1",
		Kind: "arrival", Decision: "notified", ReceivedAt: at(0), RecordedAt: at(0),
	}
	noErr(t, s.Arrivals().InsertArrival(ctx, arrival))
	if got, err := s.Arrivals().GetArrivalByProviderID(ctx, "mb1", "prov1"); err != nil || got.ID != "arr_old" {
		t.Fatalf("arrival ledger changed: got=%v err=%v", got, err)
	}
}
