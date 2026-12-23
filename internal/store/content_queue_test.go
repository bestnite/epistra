package store

import (
	"testing"
	"time"

	"mail/internal/domain"
)

func contentJobIDs(jobs []domain.ContentJob) []string {
	out := make([]string, 0, len(jobs))
	for i := range jobs {
		out = append(out, jobs[i].ID)
	}
	return out
}

func equalIDs(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestContentQueueListDuePrioritizesArrivalWithoutSortingAllSources(t *testing.T) {
	ctx := testCtx(t)
	st := openTestSQLite(t)
	q := st.ContentJobs()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	jobs := []*domain.ContentJob{
		{ID: "arc-1", MailboxID: "mb1", MessageID: "m-arc-1", ProviderID: "p-arc-1",
			Source: domain.ContentSourceArchive, State: domain.ContentJobPending,
			NextAttemptAt: now.Add(-5 * time.Minute), CreatedAt: now.Add(-3 * time.Hour)},
		{ID: "arr-late", MailboxID: "mb1", MessageID: "m-arr-late", ProviderID: "p-arr-late",
			Source: domain.ContentSourceArrival, State: domain.ContentJobPending,
			NextAttemptAt: now.Add(-10 * time.Second), CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "arr-early", MailboxID: "mb1", MessageID: "m-arr-early", ProviderID: "p-arr-early",
			Source: domain.ContentSourceArrival, State: domain.ContentJobPending,
			NextAttemptAt: now.Add(-2 * time.Minute), CreatedAt: now.Add(-time.Hour)},
		{ID: "arc-2", MailboxID: "mb1", MessageID: "m-arc-2", ProviderID: "p-arc-2",
			Source: domain.ContentSourceArchive, State: domain.ContentJobPending,
			NextAttemptAt: now.Add(-time.Minute), CreatedAt: now.Add(-4 * time.Hour)},
		{ID: "arc-future", MailboxID: "mb1", MessageID: "m-arc-future", ProviderID: "p-arc-future",
			Source: domain.ContentSourceArchive, State: domain.ContentJobPending,
			NextAttemptAt: now.Add(time.Hour), CreatedAt: now.Add(-5 * time.Hour)},
		{ID: "arc-done", MailboxID: "mb1", MessageID: "m-arc-done", ProviderID: "p-arc-done",
			Source: domain.ContentSourceArchive, State: domain.ContentJobDone,
			NextAttemptAt: now.Add(-time.Hour), CreatedAt: now.Add(-5 * time.Hour)},
		{ID: "mb2-arr", MailboxID: "mb2", MessageID: "m-mb2-arr", ProviderID: "p-mb2-arr",
			Source: domain.ContentSourceArrival, State: domain.ContentJobPending,
			NextAttemptAt: now.Add(-90 * time.Second), CreatedAt: now.Add(-6 * time.Hour)},
	}
	for _, job := range jobs {
		if inserted, err := q.EnqueueContentJob(ctx, job); err != nil || !inserted {
			t.Fatalf("EnqueueContentJob(%s) inserted=%v err=%v", job.ID, inserted, err)
		}
	}
	cases := []struct {
		mailboxID string
		limit     int
		want      []string
	}{
		{"mb1", 1, []string{"arr-early"}},
		{"mb1", 2, []string{"arr-early", "arr-late"}},
		{"mb1", 3, []string{"arr-early", "arr-late", "arc-1"}},
		{"mb1", 10, []string{"arr-early", "arr-late", "arc-1", "arc-2"}},
		{"", 2, []string{"arr-early", "mb2-arr"}},
		{"", 10, []string{"arr-early", "mb2-arr", "arr-late", "arc-1", "arc-2"}},
		{"mb2", 10, []string{"mb2-arr"}},
	}
	for _, tc := range cases {
		got, err := q.ListDueContentJobs(ctx, tc.mailboxID, now, tc.limit)
		if err != nil {
			t.Fatalf("ListDueContentJobs(%q, %d): %v", tc.mailboxID, tc.limit, err)
		}
		if ids := contentJobIDs(got); !equalIDs(ids, tc.want) {
			t.Fatalf("ListDueContentJobs(%q, %d) = %v, want %v", tc.mailboxID, tc.limit, ids, tc.want)
		}
	}
}

func TestContentQueueHasPendingContentJobs(t *testing.T) {
	ctx := testCtx(t)
	st := openTestSQLite(t)
	q := st.ContentJobs()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, job := range []*domain.ContentJob{
		{ID: "arc-done", MailboxID: "mb1", MessageID: "m1", ProviderID: "p1",
			Source: domain.ContentSourceArchive, State: domain.ContentJobDone},
		{ID: "arc-failed", MailboxID: "mb1", MessageID: "m2", ProviderID: "p2",
			Source: domain.ContentSourceArchive, State: domain.ContentJobFailed},
		{ID: "arr-done", MailboxID: "mb1", MessageID: "m3", ProviderID: "p3",
			Source: domain.ContentSourceArrival, State: domain.ContentJobDone},
	} {
		if inserted, err := q.EnqueueContentJob(ctx, job); err != nil || !inserted {
			t.Fatalf("EnqueueContentJob(%s) inserted=%v err=%v", job.ID, inserted, err)
		}
	}
	assertPending := func(mailboxID, source string, want bool) {
		t.Helper()
		got, err := q.HasPendingContentJobs(ctx, mailboxID, source)
		if err != nil {
			t.Fatalf("HasPendingContentJobs(%q, %q): %v", mailboxID, source, err)
		}
		if got != want {
			t.Fatalf("HasPendingContentJobs(%q, %q) = %v, want %v", mailboxID, source, got, want)
		}
	}
	assertPending("mb1", domain.ContentSourceArchive, false)
	assertPending("mb1", domain.ContentSourceArrival, false)
	assertPending("mb1", "", false)
	assertPending("mb2", "", false)

	pending := &domain.ContentJob{
		ID: "arc-pending", MailboxID: "mb1", MessageID: "m4", ProviderID: "p4",
		Source: domain.ContentSourceArchive, State: domain.ContentJobPending,
		NextAttemptAt: now.Add(time.Hour), CreatedAt: now,
	}
	if inserted, err := q.EnqueueContentJob(ctx, pending); err != nil || !inserted {
		t.Fatalf("EnqueueContentJob(pending) inserted=%v err=%v", inserted, err)
	}
	assertPending("mb1", domain.ContentSourceArchive, true)
	assertPending("mb1", domain.ContentSourceArrival, false)
	assertPending("mb1", "", true)
	assertPending("mb2", "", false)

	running := &domain.ContentJob{
		ID: "arr-running", MailboxID: "mb1", MessageID: "m5", ProviderID: "p5",
		Source: domain.ContentSourceArrival, State: domain.ContentJobRunning,
		CreatedAt: now,
	}
	if inserted, err := q.EnqueueContentJob(ctx, running); err != nil || !inserted {
		t.Fatalf("EnqueueContentJob(running) inserted=%v err=%v", inserted, err)
	}
	assertPending("mb1", domain.ContentSourceArchive, true)
	assertPending("mb1", domain.ContentSourceArrival, true)
	assertPending("mb1", "", true)

	noErr(t, q.FinishContentJob(ctx, "arc-pending", domain.ContentJobDone, 1, 10, "", time.Time{}))
	assertPending("mb1", domain.ContentSourceArchive, false)
	assertPending("mb1", "", true)
	noErr(t, q.FinishContentJob(ctx, "arr-running", domain.ContentJobDone, 1, 10, "", time.Time{}))
	assertPending("mb1", domain.ContentSourceArrival, false)
	assertPending("mb1", "", false)
}
