package reader

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestSenderAuthCacheOutcomeSafetyAndExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	nowFn := func() time.Time { return now }

	var rejected senderAuthCache
	calls := 0
	reject := func(context.Context) senderAuthOutcome {
		calls++
		return senderAuthRejected
	}
	for i := 0; i < 2; i++ {
		if rejected.evidence(context.Background(), nowFn, reject) {
			t.Fatal("rejected evidence unexpectedly verified")
		}
	}
	if calls != 2 {
		t.Fatalf("rejected evidence calls = %d, want 2 (must not cache)", calls)
	}

	var unknown senderAuthCache
	calls = 0
	uncertain := func(context.Context) senderAuthOutcome {
		calls++
		return senderAuthUnknown
	}
	for i := 0; i < 2; i++ {
		if unknown.evidence(context.Background(), nowFn, uncertain) {
			t.Fatal("unknown evidence unexpectedly verified")
		}
	}
	if calls != 2 {
		t.Fatalf("unknown evidence calls = %d, want 2 (must not cache)", calls)
	}

	var verified senderAuthCache
	calls = 0
	approve := func(context.Context) senderAuthOutcome {
		calls++
		return senderAuthVerified
	}
	if !verified.evidence(context.Background(), nowFn, approve) || calls != 1 {
		t.Fatalf("first verified evidence = calls %d", calls)
	}
	now = now.Add(senderAuthCacheTTL - time.Nanosecond)
	if !verified.evidence(context.Background(), nowFn, approve) || calls != 1 {
		t.Fatalf("cached evidence was not reused before expiry: calls %d", calls)
	}
	now = now.Add(time.Nanosecond)
	if !verified.evidence(context.Background(), nowFn, approve) || calls != 2 {
		t.Fatalf("expired evidence was reused: calls %d", calls)
	}
}

func TestSenderAuthCacheCoalescesConcurrentVerification(t *testing.T) {
	nowFn := func() time.Time { return time.Unix(1_700_000_000, 0) }
	var cache senderAuthCache
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	verify := func(context.Context) senderAuthOutcome {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return senderAuthVerified
	}

	const workers = 8
	results := make(chan bool, workers)
	for i := 0; i < workers; i++ {
		go func() {
			results <- cache.evidence(context.Background(), nowFn, verify)
		}()
	}
	<-started
	time.Sleep(20 * time.Millisecond)
	close(release)
	for i := 0; i < workers; i++ {
		if !<-results {
			t.Fatal("concurrent evidence check failed")
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent verify calls = %d, want 1", got)
	}
}

func TestSenderAuthCacheCancellationSafe(t *testing.T) {
	nowFn := func() time.Time { return time.Unix(1_700_000_000, 0) }

	// A canceled leader must not cache false or strand a live waiter.
	var cache senderAuthCache
	var calls atomic.Int32
	leaderStarted := make(chan struct{})
	verify := func(ctx context.Context) senderAuthOutcome {
		if calls.Add(1) == 1 {
			close(leaderStarted)
			<-ctx.Done()
			return senderAuthVerified
		}
		return senderAuthVerified
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderResult := make(chan bool, 1)
	go func() {
		leaderResult <- cache.evidence(leaderCtx, nowFn, verify)
	}()
	<-leaderStarted
	waiterResult := make(chan bool, 1)
	go func() {
		waiterResult <- cache.evidence(context.Background(), nowFn, verify)
	}()
	time.Sleep(20 * time.Millisecond)
	cancelLeader()
	if <-leaderResult {
		t.Fatal("canceled leader returned verified")
	}
	if !<-waiterResult {
		t.Fatal("waiter did not retry after canceled leader")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("verify calls after canceled leader = %d, want 2", got)
	}

	// Canceling a waiter does not cancel the shared flight.
	var shared senderAuthCache
	var sharedCalls atomic.Int32
	flightStarted := make(chan struct{})
	release := make(chan struct{})
	verifyShared := func(context.Context) senderAuthOutcome {
		if sharedCalls.Add(1) == 1 {
			close(flightStarted)
			<-release
		}
		return senderAuthVerified
	}
	sharedLeaderResult := make(chan bool, 1)
	go func() {
		sharedLeaderResult <- shared.evidence(context.Background(), nowFn, verifyShared)
	}()
	<-flightStarted
	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	sharedWaiterResult := make(chan bool, 1)
	go func() {
		sharedWaiterResult <- shared.evidence(waiterCtx, nowFn, verifyShared)
	}()
	time.Sleep(20 * time.Millisecond)
	cancelWaiter()
	if <-sharedWaiterResult {
		t.Fatal("canceled waiter returned verified")
	}
	close(release)
	if !<-sharedLeaderResult {
		t.Fatal("leader failed when waiter canceled")
	}
	if got := sharedCalls.Load(); got != 1 {
		t.Fatalf("shared verify calls = %d, want 1", got)
	}
}
