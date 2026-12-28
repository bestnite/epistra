package store

import (
	"testing"
	"time"

	"mail/internal/domain"
)

func TestMutationQueueClaimEnforcesPerMessageOrderAndRetryBlocksFollowers(t *testing.T) {
	ctx := testCtx(t)
	st := openTestSQLite(t)
	q := st.MutationJobs()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	jobs := []domain.MutationJob{
		{ID: "j1", MailboxID: "mb1", MessageID: "m1", ProviderID: "p1", Op: "read",
			State: domain.MutationJobPending, NextAttemptAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: "j2", MailboxID: "mb1", MessageID: "m1", ProviderID: "p1", Op: "flag",
			State: domain.MutationJobPending, NextAttemptAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: "j3", MailboxID: "mb1", MessageID: "m2", ProviderID: "p2", Op: "unread",
			State: domain.MutationJobPending, NextAttemptAt: now, CreatedAt: now, UpdatedAt: now},
	}
	if err := q.EnqueueMutationJobs(ctx, jobs); err != nil {
		t.Fatalf("EnqueueMutationJobs: %v", err)
	}
	if jobs[0].Seq >= jobs[1].Seq || jobs[1].Seq >= jobs[2].Seq {
		t.Fatalf("seq not increasing: %+v", jobs)
	}
	claimed, err := q.ClaimDueMutationJobs(ctx, now, 10)
	if err != nil {
		t.Fatalf("ClaimDueMutationJobs: %v", err)
	}
	if len(claimed) != 2 || claimed[0].ID != "j1" || claimed[1].ID != "j3" {
		t.Fatalf("claimed = %+v, want j1 and j3", claimed)
	}
	if claimed[0].Attempts != 1 || claimed[0].State != domain.MutationJobRunning {
		t.Fatalf("claimed job fields = %+v", claimed[0])
	}

	// Move j1 to a future retry; j2 must remain blocked until j1 is terminal.
	claimed[0].State = domain.MutationJobRetry
	claimed[0].LastError = "unavailable"
	claimed[0].NextAttemptAt = now.Add(time.Minute)
	if err := q.UpdateMutationJob(ctx, &claimed[0]); err != nil {
		t.Fatalf("UpdateMutationJob retry: %v", err)
	}
	if err := q.UpdateMutationJob(ctx, &claimed[1]); err != nil {
		t.Fatalf("UpdateMutationJob j3: %v", err)
	}
	due, err := q.ClaimDueMutationJobs(ctx, now.Add(2*time.Minute), 10)
	if err != nil {
		t.Fatalf("ClaimDueMutationJobs retry: %v", err)
	}
	if len(due) != 1 || due[0].ID != "j1" {
		t.Fatalf("due after retry = %+v, want only j1", due)
	}
	claimed[0].State = domain.MutationJobSucceeded
	if err := q.UpdateMutationJob(ctx, &claimed[0]); err != nil {
		t.Fatalf("UpdateMutationJob succeeded: %v", err)
	}
	due, err = q.ClaimDueMutationJobs(ctx, now.Add(3*time.Minute), 10)
	if err != nil {
		t.Fatalf("ClaimDueMutationJobs after success: %v", err)
	}
	if len(due) != 1 || due[0].ID != "j2" {
		t.Fatalf("due after j1 success = %+v, want j2", due)
	}
}

func TestMutationQueueRequestLookupResolveFollowingAndDelete(t *testing.T) {
	ctx := testCtx(t)
	st := openTestSQLite(t)
	q := st.MutationJobs()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	jobs := []domain.MutationJob{
		{ID: "a", RequestID: "req1", RequestHash: "h", MailboxID: "mb1", MessageID: "m1", ProviderID: "p1",
			Op: "read", State: domain.MutationJobPending, NextAttemptAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: "b", RequestID: "req1", RequestHash: "h", MailboxID: "mb1", MessageID: "m2", ProviderID: "p2",
			Op: "read", State: domain.MutationJobPending, NextAttemptAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: "c", RequestID: "req1", RequestHash: "h", MailboxID: "mb1", MessageID: "m1", ProviderID: "p1",
			Op: "flag", State: domain.MutationJobPending, NextAttemptAt: now, CreatedAt: now, UpdatedAt: now},
	}
	if err := q.EnqueueMutationJobs(ctx, jobs); err != nil {
		t.Fatalf("EnqueueMutationJobs: %v", err)
	}
	found, err := q.ListMutationJobsByRequest(ctx, "req1")
	if err != nil || len(found) != 3 || found[0].ID != "a" || found[2].ID != "c" {
		t.Fatalf("ListMutationJobsByRequest = %+v err=%v", found, err)
	}
	n, err := q.ResolveFollowingMutationJobs(ctx, "mb1", "p1", jobs[0].Seq,
		domain.MutationJobSuperseded, "stale_reference", now)
	if err != nil || n != 1 {
		t.Fatalf("ResolveFollowing n=%d err=%v, want 1", n, err)
	}
	got, err := q.GetMutationJob(ctx, "c")
	if err != nil || got.State != domain.MutationJobSuperseded || got.LastError != "stale_reference" {
		t.Fatalf("follower after resolve = %+v err=%v", got, err)
	}
	if err := q.DeleteMutationJobsByMailbox(ctx, "mb1"); err != nil {
		t.Fatalf("DeleteMutationJobsByMailbox: %v", err)
	}
	remaining, err := q.ListMutationJobs(ctx, domain.MutationQueueQuery{MailboxID: "mb1", IncludeTerminal: true})
	if err != nil || len(remaining) != 0 {
		t.Fatalf("remaining after delete = %+v err=%v", remaining, err)
	}
}
