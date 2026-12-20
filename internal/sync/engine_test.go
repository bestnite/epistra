package sync

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/notifications"
)

func setSyncHook(p *fakeProvider, fn func(context.Context, domain.SyncPageRequest) (domain.SyncPageResult, error)) {
	p.mu.Lock()
	p.syncHook = fn
	p.mu.Unlock()
}

func setBoundary(p *fakeProvider, b string) {
	raw, _ := json.Marshal(b)
	p.mu.Lock()
	p.boundary = raw
	p.mu.Unlock()
}

func setListHook(p *fakeProvider, fn func(context.Context, string, string, int) (domain.MessagePage, error)) {
	p.mu.Lock()
	p.listHook = fn
	p.mu.Unlock()
}

func mustRaw(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func baselineNow(t *testing.T, env *syncEnv, mailboxID string) *domain.SyncState {
	t.Helper()
	res := env.trigger(mailboxID)
	if !res.Started {
		t.Fatalf("baseline trigger not started: %+v", res)
	}
	st := env.inboxState(mailboxID)
	if st == nil || !st.BaselineDone {
		t.Fatalf("baseline not done: %+v", st)
	}
	return st
}

func TestBaselineBoundaryPersistedBeforeListingAndNoAlerts(t *testing.T) {
	env := newSyncEnv(t)
	mb := env.addMailbox("mb", string(domain.ProviderGmail), "")
	dst := env.addDestination("dst", true)
	env.settings.setGlobal("notifications.fallbackDestinationIds", []string{dst.ID})
	fp := env.providers.get("mb")
	now := env.clock.Now()
	setBoundary(fp, "hist_1")

	seenBaselineReq := false
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if !req.Baseline || string(req.State) != `"hist_1"` || req.Scope != "inbox" || req.FolderID != "INBOX" {
			t.Fatalf("unexpected baseline request: %+v", req)
		}
		seenBaselineReq = true
		// The captured boundary must already be durable before listing pages.
		st := env.inboxState("mb")
		if st == nil || st.Cursor != `"hist_1"` || st.BaselineDone || st.FolderID != "INBOX" {
			t.Fatalf("boundary not persisted before listing: %+v", st)
		}
		m1 := msgMeta("m1", "alice@example.org", "Recent unread", now.Add(-time.Minute), "INBOX")
		m2 := msgMeta("m2", "bob@example.org", "Delivery event during baseline", now.Add(-30*time.Second), "INBOX")
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{
				{Kind: domain.SyncEventBaseline, Message: m1},
				// Even an adapter arrival event during baseline must stay silent.
				{Kind: domain.SyncEventArrival, Message: m2},
			},
			Done:            true,
			CompletedCursor: json.RawMessage(`"ignored_baseline_cursor"`),
		}, nil
	})

	env.trigger("mb")
	if !seenBaselineReq {
		t.Fatal("baseline listing did not run")
	}
	st := env.inboxState("mb")
	if st.Cursor != `"hist_1"` {
		t.Fatalf("cursor=%q want captured boundary", st.Cursor)
	}
	if !st.BaselineDone || st.FailureCount != 0 || st.LastError != "" || st.PossibleGap {
		t.Fatalf("final baseline state=%+v", st)
	}
	if !st.LastSuccessAt.Equal(now) || !st.NextRunAt.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("schedule after baseline: last=%v next=%v", st.LastSuccessAt, st.NextRunAt)
	}
	if st.FolderID != "INBOX" {
		t.Fatalf("state folderID=%q", st.FolderID)
	}
	_, boundaries, syncs, _ := fp.counts()
	if boundaries != 1 || syncs != 1 {
		t.Fatalf("provider calls boundaries=%d syncs=%d", boundaries, syncs)
	}
	reqs := fp.syncRequests()
	if len(reqs) != 1 || reqs[0].State == nil {
		t.Fatalf("requests=%+v", reqs)
	}

	msgs := env.messages("mb")
	if len(msgs) != 2 {
		t.Fatalf("cached messages=%d", len(msgs))
	}
	for _, pid := range []string{"m1", "m2"} {
		id := domain.MessageID(mb.ID, pid)
		m, ok := msgs[id]
		if !ok {
			t.Fatalf("message %s not cached with deterministic id", pid)
		}
		if !m.Unread {
			t.Fatalf("flags not cached for %s", pid)
		}
		rec := env.arrival(mb.ID, pid)
		if rec.Kind != "baseline" || rec.Decision != "baseline" || len(rec.NotificationJobIDs) != 0 {
			t.Fatalf("ledger %s=%+v", pid, rec)
		}
	}
	if len(env.jobs()) != 0 {
		t.Fatalf("baseline generated jobs: %d", len(env.jobs()))
	}
	folders, _ := env.store.Folders().ListFolders(context.Background(), mb.ID)
	if len(folders) != 1 || folders[0].ProviderID != "INBOX" || folders[0].Role != domain.FolderInbox {
		t.Fatalf("folders=%+v", folders)
	}
}

func TestMailDuringBaselineAlertedOnIncremental(t *testing.T) {
	env := newSyncEnv(t)
	mb := env.addMailbox("mb", string(domain.ProviderGraph), "")
	dst := env.addDestination("dst", true)
	env.settings.setGlobal("notifications.fallbackDestinationIds", []string{dst.ID})
	fp := env.providers.get("mb")
	t0 := env.clock.Now()
	setBoundary(fp, "b0")
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if !req.Baseline {
			t.Fatalf("expected baseline request, got %+v", req)
		}
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{
				{Kind: domain.SyncEventBaseline, Message: msgMeta("old1", "list@example.org", "Already here", t0.Add(-time.Minute), "INBOX")},
			},
			Done: true,
		}, nil
	})
	env.trigger("mb")
	if len(env.jobs()) != 0 {
		t.Fatalf("baseline alerted")
	}

	// Mail that arrived while the baseline snapshot was being listed is replayed
	// by the next incremental sync and alerted exactly once.
	m2At := t0.Add(30 * time.Second)
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if req.Baseline || string(req.State) != `"b0"` {
			t.Fatalf("incremental request did not replay after boundary: %+v", req)
		}
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{
				{Kind: domain.SyncEventArrival, Message: msgMeta("new2", "sender@example.org", "Fresh mail", m2At, "INBOX"), Reason: "new"},
			},
			Done:            true,
			CompletedCursor: json.RawMessage(`"b1"`),
		}, nil
	})
	env.clock.Advance(5 * time.Minute)
	report := env.runDue()
	if report.Started != 1 || report.Succeeded != 1 {
		t.Fatalf("report=%+v", report)
	}
	oldRec := env.arrival(mb.ID, "old1")
	if oldRec.Kind != "baseline" || len(oldRec.NotificationJobIDs) != 0 {
		t.Fatalf("old baseline record changed: %+v", oldRec)
	}
	newRec := env.arrival(mb.ID, "new2")
	if newRec.Decision != notifications.DecisionFallback || len(newRec.NotificationJobIDs) != 1 {
		t.Fatalf("new arrival ledger=%+v", newRec)
	}
	jobs := env.jobs()
	if len(jobs) != 1 || jobs[0].DestinationID != dst.ID || jobs[0].EventID != notifications.EventID(mb.ID, "new2") {
		t.Fatalf("jobs=%+v", jobs)
	}
	st := env.inboxState("mb")
	if st.Cursor != `"b1"` || !st.LastSuccessAt.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("state after incremental=%+v", st)
	}
}

func TestArrivalDedupeOnReplayAndCrashBetweenPages(t *testing.T) {
	env := newSyncEnv(t)
	mb := env.addMailbox("mb", string(domain.ProviderGmail), "")
	dst := env.addDestination("dst", true)
	env.settings.setGlobal("notifications.fallbackDestinationIds", []string{dst.ID})
	fp := env.providers.get("mb")
	t0 := env.clock.Now()
	setBoundary(fp, "b0")
	baselineNow(t, env, "mb")

	failNext := true
	m3At := t0.Add(4 * time.Minute)
	m4At := t0.Add(4*time.Minute + 30*time.Second)
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if req.Baseline || string(req.State) != `"b0"` {
			t.Fatalf("unexpected request %+v", req)
		}
		switch req.PageToken {
		case "":
			return domain.SyncPageResult{
				Events: []domain.SyncEvent{
					{Kind: domain.SyncEventArrival, Message: msgMeta("m3", "a@example.org", "Page one", m3At, "INBOX")},
				},
				NextPageToken: "p2",
			}, nil
		case "p2":
			if failNext {
				failNext = false
				return domain.SyncPageResult{}, errors.New("network broke between pages")
			}
			return domain.SyncPageResult{
				Events: []domain.SyncEvent{
					{Kind: domain.SyncEventArrival, Message: msgMeta("m3", "a@example.org", "Page one", m3At, "INBOX")},
					{Kind: domain.SyncEventArrival, Message: msgMeta("m4", "b@example.org", "Page two", m4At, "INBOX")},
				},
				Done:            true,
				CompletedCursor: json.RawMessage(`"c2"`),
			}, nil
		default:
			t.Fatalf("unexpected page token %q", req.PageToken)
			return domain.SyncPageResult{}, nil
		}
	})

	// First attempt: page one commits cache + ledger + job, page two fails so
	// the cursor stays at the old boundary and backoff is recorded.
	env.clock.Advance(5 * time.Minute)
	report := env.runDue()
	if report.Failed != 1 || report.Started != 1 {
		t.Fatalf("failure report=%+v", report)
	}
	st := env.inboxState("mb")
	if st.Cursor != `"b0"` || st.FailureCount != 1 || st.LastError != "provider_error" {
		t.Fatalf("state after page failure=%+v", st)
	}
	if !st.LastSuccessAt.Equal(t0) {
		t.Fatalf("LastSuccessAt advanced on failure: %v", st.LastSuccessAt)
	}
	if !st.NextRunAt.Equal(t0.Add(5*time.Minute + 5*time.Minute)) {
		t.Fatalf("backoff NextRunAt=%v", st.NextRunAt)
	}
	m3Rec := env.arrival(mb.ID, "m3")
	if m3Rec.Decision != notifications.DecisionFallback || len(m3Rec.NotificationJobIDs) != 1 {
		t.Fatalf("m3 ledger=%+v", m3Rec)
	}
	if len(env.jobs()) != 1 {
		t.Fatalf("jobs after first attempt=%d", len(env.jobs()))
	}
	if _, err := env.store.Arrivals().GetArrivalByProviderID(context.Background(), mb.ID, "m4"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("m4 should not be ledgered yet: %v", err)
	}

	// Retry replay: page one repeats m3, which is deduped by the arrival ledger;
	// page two commits m4 and the completed cursor.
	env.clock.Advance(5 * time.Minute)
	report = env.runDue()
	if report.Succeeded != 1 || report.Failed != 0 {
		t.Fatalf("retry report=%+v", report)
	}
	st = env.inboxState("mb")
	if st.Cursor != `"c2"` || st.FailureCount != 0 || st.LastError != "" {
		t.Fatalf("state after retry=%+v", st)
	}
	if !st.LastSuccessAt.Equal(t0.Add(10*time.Minute)) || !st.NextRunAt.Equal(t0.Add(15*time.Minute)) {
		t.Fatalf("schedule after retry=%+v", st)
	}
	if env.arrival(mb.ID, "m3").ID != m3Rec.ID {
		t.Fatal("replay replaced the m3 ledger row")
	}
	m4Rec := env.arrival(mb.ID, "m4")
	if m4Rec.Decision != notifications.DecisionFallback || len(m4Rec.NotificationJobIDs) != 1 {
		t.Fatalf("m4 ledger=%+v", m4Rec)
	}
	jobs := env.jobs()
	if len(jobs) != 2 {
		t.Fatalf("jobs after retry=%d", len(jobs))
	}
	perProvider := map[string]int{}
	for _, job := range jobs {
		_, pid, err := domain.ParseMessageID(job.MessageID)
		if err != nil {
			t.Fatal(err)
		}
		perProvider[pid]++
	}
	if perProvider["m3"] != 1 || perProvider["m4"] != 1 {
		t.Fatalf("duplicate jobs created on replay: %v", perProvider)
	}
	_, _, syncs, _ := fp.counts()
	if syncs != 5 { // baseline 1 + two incremental runs with 2 pages each
		t.Fatalf("sync page calls=%d", syncs)
	}
}

func TestOldMailMovedBackFlagOnlyAndCatchUpAge(t *testing.T) {
	env := newSyncEnv(t)
	mb := env.addMailbox("mb", string(domain.ProviderGmail), "")
	dst := env.addDestination("dst", true)
	env.settings.setGlobal("notifications.fallbackDestinationIds", []string{dst.ID})
	fp := env.providers.get("mb")
	setBoundary(fp, "b0")
	baselineNow(t, env, "mb")

	// Phase A: long downtime beyond the catch-up window.
	env.clock.Advance(31 * time.Hour)
	now := env.clock.Now()
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if req.Baseline {
			t.Fatalf("unexpected baseline")
		}
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{
				{Kind: domain.SyncEventArrival, Reason: "moved-back", Message: msgMeta("p_reason", "a@example.org", "Moved back", now.Add(-time.Minute), "INBOX")},
				{Kind: domain.SyncEventArrival, Reason: "flags_only", Message: msgMeta("p_flag", "a@example.org", "Flag only", now.Add(-time.Minute), "INBOX")},
				{Kind: domain.SyncEventArrival, Message: msgMeta("p_catch", "a@example.org", "Too old for catch-up", now.Add(-30*time.Hour), "INBOX")},
				{Kind: domain.SyncEventArrival, Message: msgMeta("p_ok", "a@example.org", "Inside catch-up", now.Add(-23*time.Hour), "INBOX")},
				{Kind: domain.SyncEventUpdate, Message: msgMeta("u1", "a@example.org", "Flags update", now.Add(-2*time.Hour), "INBOX")},
			},
			Done:            true,
			CompletedCursor: json.RawMessage(`"cA"`),
		}, nil
	})
	report := env.runDue()
	if report.Succeeded != 1 {
		t.Fatalf("phase A report=%+v", report)
	}
	for pid, wantKind := range map[string]string{"p_reason": "old", "p_flag": "old", "p_catch": "old"} {
		rec := env.arrival(mb.ID, pid)
		if rec.Kind != wantKind || rec.Decision != notifications.DecisionOld || len(rec.NotificationJobIDs) != 0 {
			t.Fatalf("%s ledger=%+v", pid, rec)
		}
	}
	okRec := env.arrival(mb.ID, "p_ok")
	if okRec.Decision != notifications.DecisionFallback || len(okRec.NotificationJobIDs) != 1 {
		t.Fatalf("p_ok ledger=%+v", okRec)
	}
	if _, err := env.store.Arrivals().GetArrivalByProviderID(context.Background(), mb.ID, "u1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("flag update created arrival ledger row: %v", err)
	}
	if m, ok := env.messages("mb")[domain.MessageID(mb.ID, "u1")]; !ok || m.Subject != "Flags update" {
		t.Fatalf("update event not cached: %+v", m)
	}
	if len(env.jobs()) != 1 {
		t.Fatalf("phase A jobs=%d", len(env.jobs()))
	}
	st := env.inboxState("mb")
	if st.Cursor != `"cA"` || !st.LastSuccessAt.Equal(now) {
		t.Fatalf("phase A state=%+v", st)
	}

	// Phase B: previous successful boundary excludes old mail moved back into
	// Inbox even though it is recent enough for catch-up; removes only touch cache.
	env.clock.Advance(5 * time.Hour)
	now2 := env.clock.Now()
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{
				{Kind: domain.SyncEventArrival, Message: msgMeta("p_boundary", "a@example.org", "Before previous boundary", now2.Add(-6*time.Hour), "INBOX")},
				{Kind: domain.SyncEventArrival, Message: msgMeta("p_fresh", "a@example.org", "Fresh after boundary", now2.Add(-10*time.Minute), "INBOX")},
				{Kind: domain.SyncEventRemove, ProviderID: "u1"},
				{Kind: domain.SyncEventRemove, ProviderID: "p_ok", FolderIDs: []string{"INBOX"}},
			},
			Done:            true,
			CompletedCursor: json.RawMessage(`"cB"`),
		}, nil
	})
	report = env.runDue()
	if report.Succeeded != 1 {
		t.Fatalf("phase B report=%+v", report)
	}
	mbRec := env.arrival(mb.ID, "p_boundary")
	if mbRec.Kind != "old" || mbRec.Decision != notifications.DecisionOld || len(mbRec.NotificationJobIDs) != 0 {
		t.Fatalf("boundary-stale ledger=%+v", mbRec)
	}
	freshRec := env.arrival(mb.ID, "p_fresh")
	if freshRec.Decision != notifications.DecisionFallback || len(freshRec.NotificationJobIDs) != 1 {
		t.Fatalf("fresh ledger=%+v", freshRec)
	}
	if len(env.jobs()) != 2 {
		t.Fatalf("total jobs=%d want 2", len(env.jobs()))
	}
	msgs := env.messages("mb")
	if _, ok := msgs[domain.MessageID(mb.ID, "u1")]; ok {
		t.Fatal("remove without folder ids did not delete cache row")
	}
	if _, ok := msgs[domain.MessageID(mb.ID, "p_ok")]; ok {
		t.Fatal("remove from last folder did not delete cache row")
	}
	// Arrival ledger survives cache removal.
	if rec := env.arrival(mb.ID, "p_ok"); len(rec.NotificationJobIDs) != 1 || rec.Decision != notifications.DecisionFallback {
		t.Fatalf("ledger lost after cache removal: %+v", rec)
	}
	if _, ok := msgs[domain.MessageID(mb.ID, "p_fresh")]; !ok {
		t.Fatal("fresh arrival not cached")
	}
}

func TestRebuildExpiredHistoryAndManualCacheOperations(t *testing.T) {
	env := newSyncEnv(t)
	mb := env.addMailbox("mb", string(domain.ProviderGmail), "")
	dst := env.addDestination("dst", true)
	env.settings.setGlobal("notifications.fallbackDestinationIds", []string{dst.ID})
	fp := env.providers.get("mb")
	t0 := env.clock.Now()
	setBoundary(fp, "b0")

	// Baseline caches m1 silently.
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: msgMeta("m1", "a@example.org", "Baseline one", t0.Add(-time.Minute), "INBOX")}},
			Done:   true,
		}, nil
	})
	baselineNow(t, env, "mb")
	if len(env.jobs()) != 0 {
		t.Fatalf("baseline jobs=%d", len(env.jobs()))
	}

	// Incremental replay reports an expired history cursor: the engine rebuilds
	// silently from a fresh boundary and flags a possible notification gap.
	setBoundary(fp, "b_new")
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if !req.Baseline {
			return domain.SyncPageResult{NeedRebuild: true, RebuildReason: "History Expired!"}, nil
		}
		if string(req.State) != `"b_new"` {
			t.Fatalf("rebuild captured wrong boundary: %s", req.State)
		}
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{
				{Kind: domain.SyncEventBaseline, Message: msgMeta("m1", "a@example.org", "Baseline one", t0.Add(-time.Minute), "INBOX")},
				{Kind: domain.SyncEventArrival, Message: msgMeta("m2", "b@example.org", "During rebuild", env.clock.Now().Add(-time.Minute), "INBOX")},
			},
			Done:            true,
			CompletedCursor: json.RawMessage(`"ignored"`),
		}, nil
	})
	env.clock.Advance(5 * time.Minute)
	report := env.runDue()
	if report.Succeeded != 1 {
		t.Fatalf("rebuild report=%+v", report)
	}
	st := env.inboxState("mb")
	if !st.PossibleGap || st.GapNote != "history_expired" {
		t.Fatalf("gap flag missing: %+v", st)
	}
	if st.Cursor != `"b_new"` || !st.BaselineDone || st.FailureCount != 0 {
		t.Fatalf("state after rebuild=%+v", st)
	}
	msgs := env.messages("mb")
	if len(msgs) != 2 {
		t.Fatalf("rebuilt cache=%d", len(msgs))
	}
	if len(env.jobs()) != 0 {
		t.Fatalf("rebuild alerted on recent unread mail: %d jobs", len(env.jobs()))
	}
	if rec := env.arrival(mb.ID, "m1"); rec.Kind != "baseline" || rec.Decision != "baseline" {
		t.Fatalf("ledger m1 changed: %+v", rec)
	}
	if rec := env.arrival(mb.ID, "m2"); rec.Kind != "baseline" || rec.Decision != "baseline" || len(rec.NotificationJobIDs) != 0 {
		t.Fatalf("m2 rebuild ledger=%+v", rec)
	}

	// Later incremental arrival still alerts; gap stays flagged until acknowledged.
	now := env.clock.Now()
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if req.Baseline || string(req.State) != `"b_new"` {
			t.Fatalf("unexpected request after rebuild: %+v", req)
		}
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{{Kind: domain.SyncEventArrival, Message: msgMeta("m3", "c@example.org", "After rebuild", now.Add(-10*time.Second), "INBOX")}},
			Done:   true, CompletedCursor: json.RawMessage(`"c2"`),
		}, nil
	})
	env.clock.Advance(5 * time.Minute)
	env.runDue()
	if len(env.jobs()) != 1 {
		t.Fatalf("post-rebuild arrival jobs=%d", len(env.jobs()))
	}
	if !env.inboxState("mb").PossibleGap {
		t.Fatal("gap flag cleared automatically")
	}
	if err := env.sched.AcknowledgeGap(context.Background(), "mb"); err != nil {
		t.Fatal(err)
	}
	if st := env.inboxState("mb"); st.PossibleGap || st.GapNote != "" {
		t.Fatalf("gap not acknowledged: %+v", st)
	}

	// Manual RebuildCache clears metadata, flags user_rebuild and silently
	// re-baselines; ledger is preserved so nothing alerts.
	setBoundary(fp, "b_manual")
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if !req.Baseline || string(req.State) != `"b_manual"` {
			t.Fatalf("manual rebuild request=%+v", req)
		}
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: msgMeta("m4", "d@example.org", "Manual rebuild", env.clock.Now().Add(-time.Minute), "INBOX")}},
			Done:   true,
		}, nil
	})
	ledgerBefore := len(env.store.data.arrivals)
	jobsBefore := len(env.jobs())
	if err := env.sched.RebuildCache(context.Background(), "mb"); err != nil {
		t.Fatalf("RebuildCache: %v", err)
	}
	st = env.inboxState("mb")
	if !st.PossibleGap || st.GapNote != "user_rebuild" || st.Cursor != `"b_manual"` || !st.BaselineDone {
		t.Fatalf("manual rebuild state=%+v", st)
	}
	msgs = env.messages("mb")
	if len(msgs) != 1 {
		t.Fatalf("manual rebuild cache=%d", len(msgs))
	}
	if _, ok := msgs[domain.MessageID(mb.ID, "m4")]; !ok {
		t.Fatal("manual rebuild did not cache baseline event")
	}
	if len(env.jobs()) != jobsBefore {
		t.Fatalf("manual rebuild created alerts: %d vs %d", len(env.jobs()), jobsBefore)
	}
	if len(env.store.data.arrivals) != ledgerBefore+1 {
		t.Fatalf("ledger not preserved/extended correctly: %d -> %d", ledgerBefore, len(env.store.data.arrivals))
	}

	// ClearCache removes cache, folders and checkpoints but never the ledger,
	// drafts or uploads; the next sync simply re-baselines silently.
	if err := env.sched.ClearCache(context.Background(), "mb"); err != nil {
		t.Fatalf("ClearCache: %v", err)
	}
	if env.inboxState("mb") != nil {
		t.Fatal("ClearCache left sync state")
	}
	if len(env.messages("mb")) != 0 {
		t.Fatal("ClearCache left messages")
	}
	folders, _ := env.store.Folders().ListFolders(context.Background(), "mb")
	if len(folders) != 0 {
		t.Fatal("ClearCache left folders")
	}
	if len(env.store.data.arrivals) != ledgerBefore+1 || len(env.jobs()) != jobsBefore {
		t.Fatal("ClearCache touched ledger or jobs")
	}
	env.store.with(func(d *fakeData) {
		if !d.draftIDs["d1"] || !d.uploadIDs["u1"] {
			t.Fatal("drafts/uploads lost")
		}
	})

	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: msgMeta("m5", "e@example.org", "Refill after clear", env.clock.Now().Add(-30*time.Second), "INBOX")}},
			Done:   true,
		}, nil
	})
	env.clock.Advance(time.Minute)
	env.trigger("mb")
	st = env.inboxState("mb")
	if st == nil || !st.BaselineDone || st.PossibleGap || st.Cursor != `"b_manual"` {
		t.Fatalf("state after refill=%+v", st)
	}
	msgs = env.messages("mb")
	if len(msgs) != 1 {
		t.Fatalf("refill cache=%d", len(msgs))
	}
	if len(env.jobs()) != jobsBefore {
		t.Fatalf("clear refill alerted: %d", len(env.jobs())-jobsBefore)
	}
	if rec := env.arrival(mb.ID, "m5"); rec.Kind != "baseline" || len(rec.NotificationJobIDs) != 0 {
		t.Fatalf("m5 ledger=%+v", rec)
	}

	// A failed rebuild keeps the gap marker; the next successful baseline keeps it.
	setCaptureHook(fp, func(ctx context.Context, folderID string) (json.RawMessage, error) {
		return nil, errors.New("capture failed")
	})
	env.clock.Advance(5 * time.Minute)
	if err := env.sched.RebuildCache(context.Background(), "mb"); err == nil {
		t.Fatal("RebuildCache succeeded despite capture error")
	}
	if len(env.messages("mb")) != 0 {
		t.Fatal("failed rebuild left old cache")
	}
	st = env.inboxState("mb")
	if st == nil || !st.PossibleGap || st.GapNote != "user_rebuild" || st.BaselineDone || st.FailureCount != 1 {
		t.Fatalf("state after failed rebuild=%+v", st)
	}
	clearCaptureHook(fp)
	setBoundary(fp, "fresh")
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if !req.Baseline || string(req.State) != `"fresh"` {
			t.Fatalf("recovery request=%+v", req)
		}
		return domain.SyncPageResult{
			Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: msgMeta("m6", "f@example.org", "Recovered", env.clock.Now().Add(-10*time.Second), "INBOX")}},
			Done:   true,
		}, nil
	})
	env.clock.Advance(5 * time.Minute)
	report = env.runDue()
	if report.Succeeded != 1 {
		t.Fatalf("recovery report=%+v", report)
	}
	st = env.inboxState("mb")
	if !st.BaselineDone || !st.PossibleGap || st.GapNote != "user_rebuild" || st.Cursor != `"fresh"` {
		t.Fatalf("recovered state=%+v", st)
	}
	if len(env.jobs()) != jobsBefore {
		t.Fatalf("recovery alerted: %d", len(env.jobs())-jobsBefore)
	}
}

func setCaptureHook(p *fakeProvider, fn func(context.Context, string) (json.RawMessage, error)) {
	p.mu.Lock()
	p.captureHook = fn
	p.mu.Unlock()
}

func clearCaptureHook(p *fakeProvider) {
	p.mu.Lock()
	p.captureHook = nil
	p.mu.Unlock()
}

func TestFolderRefreshAndInboxResolution(t *testing.T) {
	env := newSyncEnv(t)
	mb := env.addMailbox("mb", string(domain.ProviderIMAP), "imap.example.test")
	fp := env.providers.get("mb")
	fp.mu.Lock()
	fp.folders = []domain.Folder{
		{ID: "f1", ProviderID: "Archive", Name: "Archive", Role: domain.FolderArchive},
		{ID: "f2", ProviderID: "FOLDER_INBOX", Name: "Inbox", Role: domain.FolderInbox},
	}
	fp.mu.Unlock()
	var currentInbox = "FOLDER_INBOX"
	var listErr error
	fp.listFoldersHook = func(ctx context.Context) ([]domain.Folder, error) {
		if listErr != nil {
			return nil, listErr
		}
		return []domain.Folder{
			{ID: "f2", ProviderID: currentInbox, Name: "Inbox", Role: domain.FolderInbox},
		}, nil
	}
	env.trigger("mb")
	st := env.inboxState("mb")
	if st.FolderID != "FOLDER_INBOX" || st.Cursor != `"b1"` {
		t.Fatalf("inbox not resolved by role: %+v", st)
	}
	if reqs := fp.syncRequests(); len(reqs) != 1 || reqs[0].FolderID != "FOLDER_INBOX" {
		t.Fatalf("sync used wrong folder id: %+v", reqs)
	}
	folders, _ := env.store.Folders().ListFolders(context.Background(), mb.ID)
	if len(folders) != 1 || folders[0].ProviderID != "FOLDER_INBOX" || folders[0].MailboxID != mb.ID {
		t.Fatalf("folders cache=%+v", folders)
	}
	_, _, _, _ = fp.counts()
	if fp.folderCalls != 1 {
		t.Fatalf("folder calls=%d", fp.folderCalls)
	}

	// Within the reconcile interval folders are not refreshed again.
	env.clock.Advance(2 * time.Minute)
	env.trigger("mb")
	if fp.folderCalls != 1 {
		t.Fatalf("folders refreshed too eagerly: %d", fp.folderCalls)
	}

	// Periodic folder refresh failure falls back to the cached Inbox.
	env.clock.Advance(61 * time.Minute)
	listErr = errors.New("temporary folder listing failure")
	env.trigger("mb")
	if fp.folderCalls != 2 {
		t.Fatalf("stale folders not refreshed: %d", fp.folderCalls)
	}
	if st := env.inboxState("mb"); st == nil || !st.BaselineDone {
		t.Fatalf("sync failed despite cached inbox: %+v", st)
	}

	// Once the inbox folder provider id changes, the engine rebuilds silently
	// and flags the inbox change as a possible gap.
	listErr = nil
	currentInbox = "NEW_INBOX"
	setBoundary(fp, "b_new")
	env.clock.Advance(61 * time.Minute)
	env.trigger("mb")
	st = env.inboxState("mb")
	if st.FolderID != "NEW_INBOX" || !st.PossibleGap || st.GapNote != "inbox_changed" || st.Cursor != `"b_new"` {
		t.Fatalf("inbox change rebuild state=%+v", st)
	}

	// Missing inbox folder is reported as a sanitized failure category.
	env2 := newSyncEnv(t)
	env2.addMailbox("mb2", string(domain.ProviderGmail), "")
	fp2 := env2.providers.get("mb2")
	fp2.mu.Lock()
	fp2.folders = []domain.Folder{{ID: "x", ProviderID: "Other", Name: "Other", Role: domain.FolderOther}}
	fp2.mu.Unlock()
	_, err := env2.sched.TriggerInbox(context.Background(), "mb2")
	if err == nil || !strings.Contains(err.Error(), "inbox_missing") {
		t.Fatalf("missing inbox err=%v", err)
	}
	if st := env2.inboxState("mb2"); st == nil || st.LastError != "inbox_missing" || st.FailureCount != 1 {
		t.Fatalf("missing inbox state=%+v", st)
	}
}

func TestReconcileSchedule(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderGmail), "")
	fp := env.providers.get("mb")
	setBoundary(fp, "b0")
	baselineNow(t, env, "mb")

	var reconciles []bool
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		if req.Baseline {
			t.Fatalf("unexpected baseline")
		}
		reconciles = append(reconciles, req.Reconcile)
		return domain.SyncPageResult{Done: true, CompletedCursor: req.State}, nil
	})
	env.clock.Advance(5 * time.Minute)
	env.runDue() // first incremental: no reconcile marker -> reconcile pass
	env.clock.Advance(5 * time.Minute)
	env.runDue() // within reconciliation interval -> no reconcile
	env.clock.Advance(61 * time.Minute)
	env.runDue() // interval elapsed -> reconcile again
	if len(reconciles) != 3 || !reconciles[0] || reconciles[1] || !reconciles[2] {
		t.Fatalf("reconcile flags=%v want [true false true]", reconciles)
	}
}
