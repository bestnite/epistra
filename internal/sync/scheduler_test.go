package sync

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestSettingsIntervalInheritanceAndDueRecompute(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("a", string(domain.ProviderGmail), "")
	env.addMailbox("b", string(domain.ProviderGmail), "")
	env.settings.setGlobal("sync.intervalMinutes", 5)
	env.settings.setMailbox("a", "sync.intervalMinutes", 1)
	t0 := env.clock.Now()

	env.trigger("a")
	env.trigger("b")
	stA := env.inboxState("a")
	stB := env.inboxState("b")
	if !stA.NextRunAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("a next run=%v want %v", stA.NextRunAt, t0.Add(time.Minute))
	}
	if !stB.NextRunAt.Equal(t0.Add(5 * time.Minute)) {
		t.Fatalf("b next run=%v want %v", stB.NextRunAt, t0.Add(5*time.Minute))
	}
	pa := env.providers.get("a")
	pb := env.providers.get("b")
	_, _, syncA, _ := pa.counts()
	_, _, syncB, _ := pb.counts()
	if syncA != 1 || syncB != 1 {
		t.Fatalf("baseline sync calls a=%d b=%d", syncA, syncB)
	}

	// Advance 2 minutes: only the 1-minute mailbox is due.
	env.clock.Advance(2 * time.Minute)
	rep := env.runDue()
	if rep.Due != 1 || rep.Started != 1 || rep.Succeeded != 1 {
		t.Fatalf("2m report=%+v", rep)
	}
	_, _, syncA, _ = pa.counts()
	_, _, syncB, _ = pb.counts()
	if syncA != 2 || syncB != 1 {
		t.Fatalf("unexpected sync calls a=%d b=%d", syncA, syncB)
	}
	stA = env.inboxState("a")
	if !stA.LastSuccessAt.Equal(t0.Add(2*time.Minute)) || !stA.NextRunAt.Equal(t0.Add(3*time.Minute)) {
		t.Fatalf("a after due run=%+v", stA)
	}

	// Global 5 -> 15 minutes must not affect the 1-minute mailbox override, and
	// recomputes due times immediately without restarting or syncing anything.
	env.settings.setGlobal("sync.intervalMinutes", 15)
	if err := env.sched.SettingsChanged(context.Background()); err != nil {
		t.Fatalf("SettingsChanged: %v", err)
	}
	_, _, syncA, _ = pa.counts()
	_, _, syncB, _ = pb.counts()
	if syncA != 2 || syncB != 1 {
		t.Fatalf("SettingsChanged launched provider calls: a=%d b=%d", syncA, syncB)
	}
	stA = env.inboxState("a")
	stB = env.inboxState("b")
	if !stB.NextRunAt.Equal(t0.Add(15 * time.Minute)) {
		t.Fatalf("b inherited interval not recomputed: next=%v want %v", stB.NextRunAt, t0.Add(15*time.Minute))
	}
	if !stA.NextRunAt.Equal(t0.Add(3 * time.Minute)) {
		t.Fatalf("a override not preserved: next=%v want %v", stA.NextRunAt, t0.Add(3*time.Minute))
	}

	statuses, err := env.sched.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses=%+v", statuses)
	}
	byID := map[string]MailboxStatus{}
	for _, s := range statuses {
		byID[s.MailboxID] = s
	}
	if byID["a"].EffectiveIntervalSeconds != 60 || byID["b"].EffectiveIntervalSeconds != 900 {
		t.Fatalf("effective intervals a=%d b=%d", byID["a"].EffectiveIntervalSeconds, byID["b"].EffectiveIntervalSeconds)
	}
	if !byID["b"].NextRunAt.Equal(t0.Add(15 * time.Minute)) {
		t.Fatalf("status b next run=%v", byID["b"].NextRunAt)
	}

	// At 4m only a (override 1m) runs; b must wait for the recomputed 15m.
	env.clock.Advance(2 * time.Minute) // t0+4m
	rep = env.runDue()
	if rep.Started != 1 {
		t.Fatalf("at 4m report=%+v", rep)
	}
	_, _, syncA, _ = pa.counts()
	_, _, syncB, _ = pb.counts()
	if syncA != 3 || syncB != 1 {
		t.Fatalf("at 4m sync calls a=%d b=%d", syncA, syncB)
	}
	env.clock.Advance(11 * time.Minute) // t0+15m
	rep = env.runDue()
	if rep.Started != 2 {
		t.Fatalf("at 15m report=%+v", rep)
	}
	stB = env.inboxState("b")
	if !stB.LastSuccessAt.Equal(t0.Add(15*time.Minute)) || !stB.NextRunAt.Equal(t0.Add(30*time.Minute)) {
		t.Fatalf("b after inherited interval run=%+v", stB)
	}
}

func TestInitialStaggerAndDueComputation(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("m1", string(domain.ProviderGmail), "")
	env.addMailbox("m2", string(domain.ProviderGmail), "")
	t0 := env.clock.Now()
	rep := env.runDue()
	if rep.Due != 1 || rep.Started != 1 {
		t.Fatalf("staggered first pass report=%+v", rep)
	}
	p1 := env.providers.get("m1")
	p2 := env.providers.get("m2")
	_, _, s1, _ := p1.counts()
	_, _, s2, _ := p2.counts()
	if s1 != 1 || s2 != 0 {
		t.Fatalf("staggered sync calls m1=%d m2=%d", s1, s2)
	}
	statuses, err := env.sched.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range statuses {
		if st.MailboxID == "m2" && !st.NextRunAt.Equal(t0.Add(2*time.Second)) {
			t.Fatalf("m2 staggered next run=%v want %v", st.NextRunAt, t0.Add(2*time.Second))
		}
	}
	env.clock.Advance(time.Second)
	rep = env.runDue()
	if rep.Due != 0 || rep.Started != 0 {
		t.Fatalf("1s report=%+v", rep)
	}
	env.clock.Advance(time.Second)
	rep = env.runDue()
	if rep.Due != 1 || rep.Started != 1 {
		t.Fatalf("2s report=%+v", rep)
	}
	_, _, s1, _ = p1.counts()
	_, _, s2, _ = p2.counts()
	if s1 != 1 || s2 != 1 {
		t.Fatalf("after stagger sync calls m1=%d m2=%d", s1, s2)
	}
}

func TestManualCoalescingSingleFlight(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderGmail), "")
	dst := env.addDestination("dst", true)
	env.settings.setGlobal("notifications.fallbackDestinationIds", []string{dst.ID})
	fp := env.providers.get("mb")
	setBoundary(fp, "b0")
	baselineNow(t, env, "mb")
	env.clock.Advance(5 * time.Minute)

	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return domain.SyncPageResult{Done: true, CompletedCursor: req.State}, nil
	})

	type triggerOutcome struct {
		res TriggerResult
		err error
	}
	firstCh := make(chan triggerOutcome, 1)
	go func() {
		res, err := env.sched.TriggerInbox(context.Background(), "mb")
		firstCh <- triggerOutcome{res: res, err: err}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("leader run did not enter provider")
	}

	followerCh := make(chan triggerOutcome, 1)
	go func() {
		res, err := env.sched.TriggerInbox(context.Background(), "mb")
		followerCh <- triggerOutcome{res: res, err: err}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for env.sched.coalescedWaiters("mb") < 1 {
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("follower did not join in-flight run")
		}
		runtime.Gosched()
	}

	// A scheduled pass must coalesce with the in-flight manual run and return
	// without starting a second provider call.
	rep := env.runDue()
	if rep.Started != 0 || rep.Coalesced != 1 {
		close(release)
		t.Fatalf("scheduled pass did not coalesce: %+v", rep)
	}
	_, _, syncCalls, _ := fp.counts()
	if syncCalls != 2 { // baseline page + blocked incremental page
		close(release)
		t.Fatalf("overlapping provider calls: %d", syncCalls)
	}
	if env.sched.coalescedWaiters("mb") < 1 {
		close(release)
		t.Fatal("coalesced waiter lost")
	}

	close(release)
	select {
	case out := <-firstCh:
		if out.err != nil || !out.res.Started || out.res.Coalesced {
			t.Fatalf("leader result=%+v err=%v", out.res, out.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not finish")
	}
	select {
	case out := <-followerCh:
		if out.err != nil || !out.res.Coalesced || out.res.Started {
			t.Fatalf("follower result=%+v err=%v", out.res, out.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("follower did not finish")
	}
	_, _, syncCalls, _ = fp.counts()
	if syncCalls != 2 {
		t.Fatalf("total incremental sync calls=%d", syncCalls)
	}
	if env.sched.coalescedWaiters("mb") != 0 || env.sched.isRunning("mb") {
		t.Fatal("run state not cleaned up")
	}
	if st := env.inboxState("mb"); !st.LastSuccessAt.Equal(env.clock.Now()) {
		t.Fatalf("run did not complete: %+v", st)
	}
}

type concTracker struct {
	mu         sync.Mutex
	active     int
	hostActive map[string]int
	mailActive map[string]int
	maxTotal   int
	maxHost    map[string]int
	maxMailbox map[string]int
}

func newConcTracker() *concTracker {
	return &concTracker{hostActive: map[string]int{}, mailActive: map[string]int{}, maxHost: map[string]int{}, maxMailbox: map[string]int{}}
}

func (c *concTracker) enter(mailbox, host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active++
	c.hostActive[host]++
	c.mailActive[mailbox]++
	if c.active > c.maxTotal {
		c.maxTotal = c.active
	}
	if c.hostActive[host] > c.maxHost[host] {
		c.maxHost[host] = c.hostActive[host]
	}
	if c.mailActive[mailbox] > c.maxMailbox[mailbox] {
		c.maxMailbox[mailbox] = c.mailActive[mailbox]
	}
}

func (c *concTracker) leave(mailbox, host string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active--
	c.hostActive[host]--
	c.mailActive[mailbox]--
}

func TestConcurrencyCapsGlobalAndPerHost(t *testing.T) {
	env := newSyncEnv(t)
	env.settings.setGlobal("limits.maxConcurrentRequests", 2)
	env.settings.setGlobal("limits.maxPerHost", 1)
	env.addMailbox("a1", string(domain.ProviderIMAP), "host-a")
	env.addMailbox("a2", string(domain.ProviderIMAP), "host-a")
	env.addMailbox("b1", string(domain.ProviderIMAP), "host-b")

	tracker := newConcTracker()
	entered := make(chan string, 8)
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	releaseByHost := map[string]chan struct{}{"host-a": releaseA, "host-b": releaseB}
	hostById := map[string]string{"a1": "host-a", "a2": "host-a", "b1": "host-b"}
	for id, host := range hostById {
		id, host := id, host
		fp := env.providers.get(id)
		setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
			tracker.enter(id, host)
			entered <- id
			select {
			case <-releaseByHost[host]:
			case <-ctx.Done():
				tracker.leave(id, host)
				return domain.SyncPageResult{}, ctx.Err()
			}
			tracker.leave(id, host)
			return domain.SyncPageResult{Done: true, CompletedCursor: req.State}, nil
		})
	}

	type out struct {
		id  string
		res TriggerResult
		err error
	}
	outs := make(chan out, 3)
	start := make(chan struct{})
	for _, id := range []string{"a1", "a2", "b1"} {
		id := id
		go func() {
			<-start
			res, err := env.sched.TriggerInbox(context.Background(), id)
			outs <- out{id: id, res: res, err: err}
		}()
	}
	close(start)

	// Only two runs may be active: one on host-a and b1 on host-b.
	first := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case id := <-entered:
			first[id] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for concurrency entries (got %v)", first)
		}
	}
	if !first["b1"] || !(first["a1"] || first["a2"]) {
		t.Fatalf("unexpected first two entrants: %v", first)
	}
	tracker.mu.Lock()
	if tracker.active != 2 || tracker.hostActive["host-a"] != 1 || tracker.hostActive["host-b"] != 1 {
		t.Fatalf("caps violated while blocked: active=%d hosts=%v", tracker.active, tracker.hostActive)
	}
	tracker.mu.Unlock()

	// Release host-a: the other host-a mailbox must enter next, never both at once.
	close(releaseA)
	var third string
	select {
	case third = <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("waiting host-a mailbox never entered after release")
	}
	if third == "b1" || !(third == "a1" || third == "a2") || first[third] {
		t.Fatalf("unexpected third entrant %q (first=%v)", third, first)
	}
	close(releaseB)

	for i := 0; i < 3; i++ {
		select {
		case o := <-outs:
			if o.err != nil || !o.res.Started {
				t.Fatalf("trigger %s result=%+v err=%v", o.id, o.res, o.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for trigger results (got %d)", i)
		}
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.maxTotal > 2 {
		t.Fatalf("global cap exceeded: max active=%d", tracker.maxTotal)
	}
	if tracker.maxTotal != 2 {
		t.Fatalf("global cap not utilized: max active=%d", tracker.maxTotal)
	}
	if tracker.maxHost["host-a"] != 1 || tracker.maxHost["host-b"] != 1 {
		t.Fatalf("per-host caps: %v", tracker.maxHost)
	}
	for id, n := range tracker.maxMailbox {
		if n > 1 {
			t.Fatalf("mailbox %s ran concurrently %d times", id, n)
		}
	}
	for _, id := range []string{"a1", "a2", "b1"} {
		_, _, calls, _ := env.providers.get(id).counts()
		if calls != 1 {
			t.Fatalf("mailbox %s ran %d times", id, calls)
		}
	}
}

type retryHintError struct{ d time.Duration }

func (e retryHintError) Error() string             { return "upstream says slow down" }
func (e retryHintError) RetryAfter() time.Duration { return e.d }

func TestBackoffRetryHintsAndManualRefresh(t *testing.T) {
	ctx := context.Background()

	t.Run("exponential backoff and manual refresh ignores it", func(t *testing.T) {
		env := newSyncEnv(t)
		env.addMailbox("mb", string(domain.ProviderGmail), "")
		fp := env.providers.get("mb")
		setBoundary(fp, "b0")
		fail := true
		secretErr := errors.New("provider failed at https://secret.example/cursor=abc token=xyz")
		setSyncHook(fp, func(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
			if fail {
				return domain.SyncPageResult{}, secretErr
			}
			return domain.SyncPageResult{Done: true}, nil
		})
		_, err := env.sched.TriggerInbox(ctx, "mb")
		if err == nil {
			t.Fatal("expected baseline failure")
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "https://") || strings.Contains(err.Error(), "cursor") {
			t.Fatalf("error leaked provider detail: %q", err.Error())
		}
		if !errors.Is(err, domain.ErrUnavailable) {
			t.Fatalf("error should unwrap to ErrUnavailable: %v", err)
		}
		now := env.clock.Now()
		st := env.inboxState("mb")
		if st == nil || st.Cursor != `"b0"` || st.BaselineDone {
			t.Fatalf("boundary not persisted before failed listing: %+v", st)
		}
		if st.FailureCount != 1 || st.LastError != "provider_error" || !st.NextRunAt.Equal(now.Add(5*time.Minute)) {
			t.Fatalf("failure state=%+v", st)
		}
		_, boundaries, syncs, _ := fp.counts()
		if boundaries != 1 || syncs != 1 {
			t.Fatalf("calls boundaries=%d syncs=%d", boundaries, syncs)
		}

		env.clock.Advance(4 * time.Minute)
		rep := env.runDue()
		if rep.Due != 0 || rep.Started != 0 {
			t.Fatalf("retried before backoff elapsed: %+v", rep)
		}
		_, _, syncs, _ = fp.counts()
		if syncs != 1 {
			t.Fatalf("provider called during backoff: %d", syncs)
		}
		env.clock.Advance(time.Minute)
		rep = env.runDue()
		if rep.Failed != 1 {
			t.Fatalf("second failure report=%+v", rep)
		}
		now = env.clock.Now()
		st = env.inboxState("mb")
		if st.FailureCount != 2 || !st.NextRunAt.Equal(now.Add(10*time.Minute)) || st.LastError != "provider_error" {
			t.Fatalf("second failure state=%+v", st)
		}
		_, _, syncs, _ = fp.counts()
		if syncs != 2 {
			t.Fatalf("sync calls=%d", syncs)
		}

		fail = false
		env.clock.Advance(10 * time.Minute)
		rep = env.runDue()
		if rep.Succeeded != 1 {
			t.Fatalf("recovery report=%+v", rep)
		}
		now = env.clock.Now()
		st = env.inboxState("mb")
		if !st.BaselineDone || st.FailureCount != 0 || st.LastError != "" || st.Cursor != `"b0"` || !st.NextRunAt.Equal(now.Add(5*time.Minute)) {
			t.Fatalf("recovered baseline state=%+v", st)
		}

		// One incremental failure sets backoff; an explicit manual refresh runs
		// immediately without waiting for NextRunAt.
		env.clock.Advance(5 * time.Minute)
		fail = true
		rep = env.runDue()
		if rep.Failed != 1 {
			t.Fatalf("incremental failure report=%+v", rep)
		}
		fail = false
		env.clock.Advance(10 * time.Second)
		res := env.trigger("mb")
		if !res.Started || res.Coalesced || res.Skipped {
			t.Fatalf("manual refresh result=%+v", res)
		}
		now = env.clock.Now()
		st = env.inboxState("mb")
		if st.FailureCount != 0 || st.LastError != "" || !st.LastSuccessAt.Equal(now) || !st.NextRunAt.Equal(now.Add(5*time.Minute)) {
			t.Fatalf("manual refresh state=%+v", st)
		}
	})

	t.Run("provider retry hint honored and capped", func(t *testing.T) {
		env := newSyncEnv(t)
		env.addMailbox("mb", string(domain.ProviderGraph), "")
		fp := env.providers.get("mb")
		fp.captureErr = retryHintError{d: 90 * time.Second}
		_, err := env.sched.TriggerInbox(ctx, "mb")
		if err == nil {
			t.Fatal("expected capture failure")
		}
		now := env.clock.Now()
		st := env.inboxState("mb")
		if st == nil || st.FailureCount != 1 || st.LastError != "provider_error" || !st.NextRunAt.Equal(now.Add(90*time.Second)) {
			t.Fatalf("retry hint state=%+v", st)
		}
		if st.FolderID != "INBOX" {
			t.Fatalf("folder id not recorded after folder resolution: %+v", st)
		}
		env.clock.Advance(90 * time.Second)
		fp.captureErr = retryHintError{d: 2 * time.Hour}
		rep := env.runDue()
		if rep.Failed != 1 {
			t.Fatalf("second hint failure report=%+v", rep)
		}
		now = env.clock.Now()
		st = env.inboxState("mb")
		if st.FailureCount != 2 || !st.NextRunAt.Equal(now.Add(time.Hour)) {
			t.Fatalf("hint cap not applied: %+v", st)
		}
	})

	t.Run("provider factory error then recovery", func(t *testing.T) {
		env := newSyncEnv(t)
		env.addMailbox("mb", string(domain.ProviderGmail), "")
		fp := env.providers.get("mb")
		env.providers.mu.Lock()
		env.providers.factoryErr["mb"] = errors.New("oauth refresh failed")
		env.providers.mu.Unlock()
		_, err := env.sched.TriggerInbox(ctx, "mb")
		if err == nil {
			t.Fatal("expected factory failure")
		}
		now := env.clock.Now()
		st := env.inboxState("mb")
		if st == nil || st.FailureCount != 1 || st.LastError != "provider_error" || !st.NextRunAt.Equal(now.Add(5*time.Minute)) {
			t.Fatalf("factory failure state=%+v", st)
		}
		env.providers.mu.Lock()
		delete(env.providers.factoryErr, "mb")
		env.providers.mu.Unlock()
		env.clock.Advance(5 * time.Minute)
		rep := env.runDue()
		if rep.Succeeded != 1 || rep.Failed != 0 {
			t.Fatalf("factory retry report=%+v", rep)
		}
		now = env.clock.Now()
		st = env.inboxState("mb")
		if st == nil || !st.BaselineDone || st.FailureCount != 0 || st.LastError != "" || !st.NextRunAt.Equal(now.Add(5*time.Minute)) {
			t.Fatalf("recovered state=%+v", st)
		}
		states, err := env.store.SyncStates().ListSyncStates(ctx, "mb")
		if err != nil {
			t.Fatal(err)
		}
		inboxRows := 0
		for _, row := range states {
			if row.Scope == "inbox" {
				inboxRows++
			}
		}
		if inboxRows != 1 {
			t.Fatalf("stale inbox state rows=%d: %+v", inboxRows, states)
		}
		_, _, calls, _ := fp.counts()
		if calls != 1 {
			t.Fatalf("provider calls after recovery=%d", calls)
		}
	})

	t.Run("inactive mailboxes skipped and pause gate", func(t *testing.T) {
		env := newSyncEnv(t)
		active := env.addMailbox("active", string(domain.ProviderGmail), "")
		_ = active
		env.addMailbox("paused", string(domain.ProviderGmail), "")
		env.addMailbox("reauth", string(domain.ProviderGmail), "")
		env.addMailbox("errstate", string(domain.ProviderGmail), "")
		env.store.with(func(d *fakeData) {
			d.mailboxes["paused"].State = domain.MailboxPaused
			d.mailboxes["reauth"].State = domain.MailboxNeedsReauth
			d.mailboxes["errstate"].State = domain.MailboxError
		})
		rep := env.runDue()
		if rep.Due != 1 || rep.Started != 1 || rep.Succeeded != 1 {
			t.Fatalf("initial run report=%+v", rep)
		}
		for _, id := range []string{"paused", "reauth", "errstate"} {
			_, _, calls, _ := env.providers.get(id).counts()
			if calls != 0 {
				t.Fatalf("inactive mailbox %s was synced", id)
			}
		}
		for id, reason := range map[string]string{"paused": "paused", "reauth": "needs_reauth", "errstate": "error"} {
			res, err := env.sched.TriggerInbox(ctx, id)
			if err != nil {
				t.Fatalf("trigger %s err=%v", id, err)
			}
			if !res.Skipped || res.Started || res.Reason != reason {
				t.Fatalf("trigger %s result=%+v", id, res)
			}
			_, _, calls, _ := env.providers.get(id).counts()
			if calls != 0 {
				t.Fatalf("manual trigger synced inactive mailbox %s", id)
			}
		}
		env.sched.opts.Paused = func() bool { return true }
		env.clock.Advance(5 * time.Minute)
		rep = env.runDue()
		if !rep.Paused || rep.Started != 0 {
			t.Fatalf("paused run report=%+v", rep)
		}
		res := env.trigger("active")
		if !res.Skipped || res.Reason != "paused" {
			t.Fatalf("paused trigger result=%+v", res)
		}
		env.sched.opts.Paused = nil
		env.clock.Advance(time.Second)
		rep = env.runDue()
		if rep.Paused || rep.Started != 1 {
			t.Fatalf("resumed run report=%+v", rep)
		}
	})
}

type fakeAuthMarker struct {
	mu    sync.Mutex
	calls []string
}

func (m *fakeAuthMarker) MarkNeedsReauth(ctx context.Context, mailboxID string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, mailboxID)
	return true, nil
}

func (m *fakeAuthMarker) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func TestUnauthorizedFailureInvokesAuthMarkerAndOtherErrorsDoNot(t *testing.T) {
	env := newSyncEnv(t)
	env.addMailbox("mb", string(domain.ProviderGmail), "")
	marker := &fakeAuthMarker{}
	env.sched.opts.AuthFailures = marker
	fp := env.providers.get("mb")
	fp.captureErr = domain.Errorf(domain.ErrUnauthorized, "expired")
	rep := env.runDue()
	if rep.Failed != 1 {
		t.Fatalf("unauthorized run report = %+v", rep)
	}
	if marker.count() != 1 || marker.calls[0] != "mb" {
		t.Fatalf("auth marker calls = %+v, want [mb]", marker.calls)
	}
	st := env.inboxState("mb")
	if st == nil || st.LastError != "unauthorized" {
		t.Fatalf("sync state after unauthorized = %+v", st)
	}

	fp.captureErr = errors.New("temporary network failure")
	_, _ = env.sched.TriggerInbox(context.Background(), "mb")
	if marker.count() != 1 {
		t.Fatalf("non-auth failure invoked auth marker: %+v", marker.calls)
	}
}
