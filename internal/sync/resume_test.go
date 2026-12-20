package sync

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestUnfinishedBaselineResumesOnStartup(t *testing.T) {
	ctx := context.Background()
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderGmail), "")
	fp := env.providers.get("mb")
	setBoundary(fp, "b0")
	fail := true
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if fail {
			return domain.SyncPageResult{}, errors.New("temporary provider failure")
		}
		return domain.SyncPageResult{Done: true, CompletedCursor: append(json.RawMessage(nil), req.State...)}, nil
	})
	if _, err := env.sched.TriggerInbox(ctx, "mb"); err == nil {
		t.Fatal("expected initial baseline failure")
	}
	st := env.inboxState("mb")
	if st == nil || st.BaselineDone {
		t.Fatalf("failed baseline state = %+v", st)
	}
	if !st.NextRunAt.After(env.clock.Now()) {
		t.Fatalf("failed baseline should be in backoff, next run = %v", st.NextRunAt)
	}
	if _, ok, _ := metaGet(ctx, env.store.Meta(), runningKey("mb")); ok {
		t.Fatal("terminal failure left a running marker")
	}

	fail = false
	env.clock.Advance(time.Minute)
	env.sched.resumeInterrupted(ctx)
	st = env.inboxState("mb")
	if st == nil || !st.NextRunAt.Equal(env.clock.Now()) {
		t.Fatalf("startup did not make unfinished baseline due: %+v", st)
	}
	rep := env.runDue()
	if rep.Due != 1 || rep.Started != 1 || rep.Succeeded != 1 {
		t.Fatalf("startup resume report = %+v", rep)
	}
	st = env.inboxState("mb")
	if st == nil || !st.BaselineDone || !st.NextRunAt.Equal(env.clock.Now().Add(5*time.Minute)) {
		t.Fatalf("baseline did not complete after startup resume: %+v", st)
	}
}

func TestInterruptedRunMarkerResumesOnStartup(t *testing.T) {
	ctx := context.Background()
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderGmail), "")
	fp := env.providers.get("mb")
	setBoundary(fp, "b0")
	baselineNow(t, env, "mb")
	if _, ok, _ := metaGet(ctx, env.store.Meta(), runningKey("mb")); ok {
		t.Fatal("completed baseline left a running marker")
	}
	env.clock.Advance(time.Minute)

	mb, err := env.store.Mailboxes().GetMailbox(ctx, "mb")
	if err != nil {
		t.Fatalf("GetMailbox: %v", err)
	}
	started := make(chan struct{})
	var startedOnce sync.Once
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		startedOnce.Do(func() { close(started) })
		<-ctx.Done()
		return domain.SyncPageResult{}, ctx.Err()
	})
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		_ = env.sched.execMailboxRun(runCtx, mb)
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("sync run did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled sync run did not return")
	}
	if _, ok, _ := metaGet(ctx, env.store.Meta(), runningKey("mb")); !ok {
		t.Fatal("interrupted run did not keep its running marker")
	}
	st := env.inboxState("mb")
	if st == nil || !st.NextRunAt.After(env.clock.Now()) {
		t.Fatalf("interrupted run state = %+v", st)
	}

	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		return domain.SyncPageResult{Done: true, CompletedCursor: append(json.RawMessage(nil), req.State...)}, nil
	})
	env.sched.resumeInterrupted(ctx)
	st = env.inboxState("mb")
	if st == nil || !st.NextRunAt.Equal(env.clock.Now()) {
		t.Fatalf("startup did not make interrupted run due: %+v", st)
	}
	rep := env.runDue()
	if rep.Due != 1 || rep.Started != 1 || rep.Succeeded != 1 {
		t.Fatalf("startup resume report = %+v", rep)
	}
	if _, ok, _ := metaGet(ctx, env.store.Meta(), runningKey("mb")); ok {
		t.Fatal("terminal run left a running marker")
	}
}
