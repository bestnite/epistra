package flagsrefresh

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/mutationgen"
)

func TestRefreshFolderSkipsStaleSnapshotAfterMutation(t *testing.T) {
	ctx := context.Background()
	st, mb := seedRefreshMailbox(t)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	prov := newConditionalFakeProvider()
	calls := 0
	prov.setHook(func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error) {
		calls++
		if calls == 1 {
			if err := mutationgen.Bump(ctx, st, mb.ID); err != nil {
				t.Fatalf("Bump: %v", err)
			}
			return changedSnapshot(), "v1", true, nil
		}
		return changedSnapshot(), "v2", true, nil
	})
	providers := newTestProviders()
	providers.set(mb.ID, prov)
	broker := events.New()
	changes, stop := broker.Subscribe()
	defer stop()
	svc := New(Options{Store: st, Providers: providers, Events: broker, Now: func() time.Time { return now }})

	res, err := svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
	if err != nil {
		t.Fatalf("stale RefreshFolder: %v", err)
	}
	if res.Changed || res.Version != "" {
		t.Fatalf("stale result = %+v, want unchanged with old empty version", res)
	}
	m1, err := st.Messages().GetMessage(ctx, "m1")
	if err != nil || !m1.Unread || m1.Flagged {
		t.Fatalf("stale snapshot overwrote flags: %+v err=%v", m1, err)
	}
	if _, err := st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX")); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stale snapshot stored a flag version: err=%v", err)
	}
	if got := collectEvents(changes); len(got) != 0 {
		t.Fatalf("stale refresh emitted events: %+v", got)
	}

	res, err = svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
	if err != nil {
		t.Fatalf("retry RefreshFolder: %v", err)
	}
	if !res.Changed || res.Version != "v2" {
		t.Fatalf("retry result = %+v, want changed v2", res)
	}
	assertChangedOnce(t, st, mb.ID)
	if version, err := st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX")); err != nil || version != "v2" {
		t.Fatalf("stored version = %q err=%v, want v2", version, err)
	}
	if got := collectEvents(changes); len(got) != 1 {
		t.Fatalf("events after retry = %+v, want one", got)
	}
}

func TestRefreshFolderWaiterRetriesAfterStaleSharedCall(t *testing.T) {
	ctx := context.Background()
	st, mb := seedRefreshMailbox(t)
	prov := newConditionalFakeProvider()
	providers := newTestProviders()
	providers.set(mb.ID, prov)
	broker := events.New()
	changes, stop := broker.Subscribe()
	defer stop()
	svc := New(Options{Store: st, Providers: providers, Events: broker})

	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	prov.setHook(func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			close(entered)
			<-release
			return changedSnapshot(), "v1", true, nil
		}
		return changedSnapshot(), "v2", true, nil
	})

	type outcome struct {
		res Result
		err error
	}
	leaderCh := make(chan outcome, 1)
	go func() {
		res, err := svc.RefreshFolder(context.Background(), mb.ID, "INBOX", false)
		leaderCh <- outcome{res: res, err: err}
	}()
	<-entered
	if err := mutationgen.Bump(ctx, st, mb.ID); err != nil {
		t.Fatalf("Bump: %v", err)
	}
	waiterCh := make(chan outcome, 1)
	go func() {
		res, err := svc.RefreshFolder(ctx, mb.ID, "INBOX", false)
		waiterCh <- outcome{res: res, err: err}
	}()
	time.Sleep(50 * time.Millisecond)
	if got, _, _ := prov.stats(); got != 1 {
		t.Fatalf("provider calls before release = %d, want 1", got)
	}
	close(release)

	leader := <-leaderCh
	if leader.err != nil {
		t.Fatalf("leader err: %v", leader.err)
	}
	if leader.res.Changed || leader.res.Version != "" {
		t.Fatalf("leader stale result = %+v, want skipped", leader.res)
	}
	waiter := <-waiterCh
	if waiter.err != nil {
		t.Fatalf("waiter err: %v", waiter.err)
	}
	if !waiter.res.Changed || waiter.res.Version != "v2" {
		t.Fatalf("waiter result = %+v, want changed v2", waiter.res)
	}
	if got, _, _ := prov.stats(); got != 2 {
		t.Fatalf("provider calls after retry = %d, want 2", got)
	}
	if version, err := st.Meta().Get(ctx, wantVersionKey(mb.ID, "INBOX")); err != nil || version != "v2" {
		t.Fatalf("stored version = %q err=%v, want v2", version, err)
	}
	if got := collectEvents(changes); len(got) != 1 {
		t.Fatalf("events = %+v, want one", got)
	}
}
