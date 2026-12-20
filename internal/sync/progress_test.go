package sync

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestSyncProgressTracksBaselinePagesAndClears(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderIMAP), "imap.example.test")
	fp := &fakeProvider{
		kind: string(domain.ProviderIMAP),
		folders: []domain.Folder{{
			ID: "fld_mb_inbox", MailboxID: "mb", ProviderID: "INBOX", Name: "Inbox",
			Role: domain.FolderInbox, TotalCount: 4, CountsKnown: true,
		}},
	}
	env.setProvider("mb", fp)

	var duringList *domain.SyncProgress
	fp.listFoldersHook = func(context.Context) ([]domain.Folder, error) {
		duringList = env.sched.Progress("mb")
		return fp.folders, nil
	}
	now := env.clock.Now()
	var duringSecondPage *domain.SyncProgress
	var statusDuringRun []MailboxStatus
	fp.syncHook = func(_ context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		switch req.PageToken {
		case "":
			return domain.SyncPageResult{
				Events: []domain.SyncEvent{
					{Kind: domain.SyncEventBaseline, Message: msgMeta("m1", "a@example.test", "One", now.Add(-time.Minute), "INBOX")},
					{Kind: domain.SyncEventBaseline, Message: msgMeta("m2", "b@example.test", "Two", now.Add(-2*time.Minute), "INBOX")},
					{Kind: domain.SyncEventBaseline, Message: msgMeta("m3", "c@example.test", "Three", now.Add(-3*time.Minute), "INBOX")},
				},
				NextPageToken: "p2",
			}, nil
		case "p2":
			duringSecondPage = env.sched.Progress("mb")
			statuses, err := env.sched.Status(context.Background())
			if err != nil {
				t.Errorf("Status: %v", err)
			} else {
				statusDuringRun = statuses
			}
			return domain.SyncPageResult{
				Events: []domain.SyncEvent{
					{Kind: domain.SyncEventBaseline, Message: msgMeta("m4", "d@example.test", "Four", now.Add(-4*time.Minute), "INBOX")},
				},
				Done:            true,
				CompletedCursor: json.RawMessage(`"boundary-1"`),
			}, nil
		default:
			t.Fatalf("unexpected page token %q", req.PageToken)
			return domain.SyncPageResult{}, nil
		}
	}

	res := env.trigger("mb")
	if !res.Started {
		t.Fatalf("trigger result = %+v", res)
	}
	if duringList == nil || duringList.Phase != ProgressPreparing || duringList.Total != 0 {
		t.Fatalf("progress during folder listing = %+v", duringList)
	}
	if duringSecondPage == nil || duringSecondPage.Phase != ProgressBaseline ||
		duringSecondPage.Processed != 3 || duringSecondPage.Pages != 1 || duringSecondPage.Total != 4 {
		t.Fatalf("progress on second baseline page = %+v", duringSecondPage)
	}
	if len(statusDuringRun) != 1 || !statusDuringRun[0].Running || statusDuringRun[0].Progress == nil ||
		statusDuringRun[0].Progress.Pages != 1 || statusDuringRun[0].Progress.Processed != 3 {
		t.Fatalf("status progress during run = %+v", statusDuringRun)
	}
	if got := env.sched.Progress("mb"); got != nil {
		t.Fatalf("progress after finish = %+v", got)
	}
	statuses, err := env.sched.Status(context.Background())
	if err != nil {
		t.Fatalf("Status after finish: %v", err)
	}
	if len(statuses) != 1 || statuses[0].Running || statuses[0].Progress != nil {
		t.Fatalf("status after finish = %+v", statuses)
	}
}

func TestSyncProgressTracksIncrementalChecks(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderIMAP), "imap.example.test")
	fp := env.providers.get("mb")
	setBoundary(fp, "b1")
	baselineNow(t, env, "mb")

	var seen *domain.SyncProgress
	now := env.clock.Now()
	setSyncHook(fp, func(_ context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if req.Baseline {
			t.Fatalf("unexpected baseline request: %+v", req)
		}
		seen = env.sched.Progress("mb")
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{
				{Kind: domain.SyncEventArrival, Message: msgMeta("new1", "a@example.test", "New", now, "INBOX")},
			},
			Done:            true,
			CompletedCursor: json.RawMessage(`"b1"`),
		}, nil
	})
	env.trigger("mb")
	if seen == nil || seen.Phase != ProgressIncremental || seen.Processed != 0 || seen.Pages != 0 || seen.Total != 0 {
		t.Fatalf("progress during incremental check = %+v", seen)
	}
	if got := env.sched.Progress("mb"); got != nil {
		t.Fatalf("progress after incremental check = %+v", got)
	}
}

func TestStartInboxReturnsImmediatelyAndCoalesces(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderIMAP), "imap.example.test")
	fp := env.providers.get("mb")
	setBoundary(fp, "b1")

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	setSyncHook(fp, func(_ context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return domain.SyncPageResult{Done: true, CompletedCursor: json.RawMessage(`"b1"`)}, nil
	})

	res, err := env.sched.StartInbox(context.Background(), "mb")
	if err != nil || !res.Started || res.Coalesced {
		t.Fatalf("StartInbox = %+v, %v", res, err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("background sync did not enter the provider")
	}
	if p := env.sched.Progress("mb"); p == nil || p.Phase != ProgressBaseline {
		t.Fatalf("progress while blocked in provider = %+v", p)
	}
	res2, err := env.sched.StartInbox(context.Background(), "mb")
	if err != nil || !res2.Coalesced || res2.Started {
		t.Fatalf("second StartInbox = %+v, %v", res2, err)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for env.sched.Progress("mb") != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if p := env.sched.Progress("mb"); p != nil {
		t.Fatalf("progress after background finish = %+v", p)
	}
	st := env.inboxState("mb")
	if st == nil || !st.BaselineDone {
		t.Fatalf("baseline state after async run = %+v", st)
	}
}

func TestStartRebuildQueuesAsyncAndReportsRebuildProgress(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderIMAP), "imap.example.test")
	fp := env.providers.get("mb")
	setBoundary(fp, "b1")
	baselineNow(t, env, "mb")

	setBoundary(fp, "b2")
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var phaseAtPage *domain.SyncProgress
	setSyncHook(fp, func(_ context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if !req.Baseline || string(req.State) != `"b2"` {
			t.Fatalf("unexpected rebuild request: %+v", req)
		}
		phaseAtPage = env.sched.Progress("mb")
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return domain.SyncPageResult{Done: true}, nil
	})

	res, err := env.sched.StartRebuild(context.Background(), "mb")
	if err != nil || !res.Started || res.Coalesced {
		t.Fatalf("StartRebuild = %+v, %v", res, err)
	}
	if !env.sched.Running("mb") {
		t.Fatal("mailbox not reported running right after queueing the rebuild")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("queued rebuild did not reach the provider")
	}
	if phaseAtPage == nil || phaseAtPage.Phase != ProgressRebuild {
		t.Fatalf("progress during rebuild = %+v", phaseAtPage)
	}
	dup, err := env.sched.StartRebuild(context.Background(), "mb")
	if err != nil || !dup.Coalesced || dup.Started {
		t.Fatalf("duplicate StartRebuild = %+v, %v", dup, err)
	}
	if !env.sched.Running("mb") {
		t.Fatal("mailbox not reported running during rebuild")
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for env.sched.Progress("mb") != nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if p := env.sched.Progress("mb"); p != nil {
		t.Fatalf("progress after rebuild = %+v", p)
	}
	if env.sched.Running("mb") {
		t.Fatal("mailbox still reported running after rebuild")
	}
	st := env.inboxState("mb")
	if st == nil || !st.BaselineDone || !st.PossibleGap || st.GapNote != "user_rebuild" || st.Cursor != `"b2"` {
		t.Fatalf("state after rebuild = %+v", st)
	}
	if _, _, syncs, _ := fp.counts(); syncs != 2 {
		t.Fatalf("provider sync calls = %d, want baseline + single rebuild", syncs)
	}
}

func TestStartRebuildWaitsBehindInFlightRunAndCoalesces(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderIMAP), "imap.example.test")
	fp := env.providers.get("mb")
	setBoundary(fp, "b1")
	baselineNow(t, env, "mb")
	setBoundary(fp, "b2")

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	baselineSeen := make(chan *domain.SyncProgress, 1)
	setSyncHook(fp, func(_ context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if !req.Baseline {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
			return domain.SyncPageResult{
				Events: []domain.SyncEvent{{Kind: domain.SyncEventArrival, Message: msgMeta("m1", "a@example.test", "One", env.clock.Now().Add(-time.Second), "INBOX")}},
				Done:   true, CompletedCursor: json.RawMessage(`"c1"`),
			}, nil
		}
		select {
		case baselineSeen <- env.sched.Progress("mb"):
		default:
		}
		return domain.SyncPageResult{Done: true}, nil
	})

	res, err := env.sched.StartInbox(context.Background(), "mb")
	if err != nil || !res.Started || res.Coalesced {
		t.Fatalf("StartInbox = %+v, %v", res, err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("incremental run did not reach the provider")
	}
	rb, err := env.sched.StartRebuild(context.Background(), "mb")
	if err != nil || !rb.Started || rb.Coalesced {
		t.Fatalf("StartRebuild behind active run = %+v, %v", rb, err)
	}
	if !env.sched.Running("mb") {
		t.Fatal("mailbox not running while rebuild is queued")
	}
	dup, err := env.sched.StartRebuild(context.Background(), "mb")
	if err != nil || !dup.Coalesced || dup.Started {
		t.Fatalf("duplicate queued StartRebuild = %+v, %v", dup, err)
	}

	close(release)
	select {
	case p := <-baselineSeen:
		if p == nil || p.Phase != ProgressRebuild {
			t.Fatalf("progress when queued rebuild starts = %+v", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued rebuild did not start after the in-flight run")
	}
	deadline := time.Now().Add(2 * time.Second)
	for (env.sched.Running("mb") || env.sched.Progress("mb") != nil) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if env.sched.Running("mb") || env.sched.Progress("mb") != nil {
		t.Fatal("rebuild did not finish")
	}
	st := env.inboxState("mb")
	if st == nil || !st.BaselineDone || !st.PossibleGap || st.GapNote != "user_rebuild" || st.Cursor != `"b2"` {
		t.Fatalf("state after queued rebuild = %+v", st)
	}
	if _, _, syncs, _ := fp.counts(); syncs != 3 {
		t.Fatalf("provider sync calls = %d, want baseline + incremental + single rebuild", syncs)
	}
}
