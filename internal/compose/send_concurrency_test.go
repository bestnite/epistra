package compose

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/domain"
)

type sendActorKey struct{}

// createGate pauses CreateAttempt for the tagged request after SendDraft or
// RetryAttempt has finished its state checks. Combined with the provider
// blocking hook it makes the check/insert race deterministic instead of
// relying on scheduler timing.
type createGate struct {
	created chan struct{}
	release chan struct{}
}

type gatedAttemptRepo struct {
	domain.AttemptRepo
	mu    sync.Mutex
	gates map[string]*createGate
}

func (g *gatedAttemptRepo) CreateAttempt(ctx context.Context, a *domain.SendAttempt) error {
	actor, _ := ctx.Value(sendActorKey{}).(string)
	if actor != "" {
		g.mu.Lock()
		gate := g.gates[actor]
		g.mu.Unlock()
		if gate != nil {
			select {
			case gate.created <- struct{}{}:
			default:
			}
			<-gate.release
		}
	}
	return g.AttemptRepo.CreateAttempt(ctx, a)
}

type gatedStore struct {
	*fakeStore
	attempts domain.AttemptRepo
}

func (s *gatedStore) Attempts() domain.AttemptRepo { return s.attempts }

func installCreateGates(env *testEnv, actors ...string) map[string]*createGate {
	gates := make(map[string]*createGate, len(actors))
	for _, actor := range actors {
		gates[actor] = &createGate{
			created: make(chan struct{}, 1),
			release: make(chan struct{}),
		}
	}
	env.svc.store = &gatedStore{
		fakeStore: env.store,
		attempts: &gatedAttemptRepo{
			AttemptRepo: env.store,
			gates:       gates,
		},
	}
	return gates
}

func actorCtx(actor string) context.Context {
	return context.WithValue(context.Background(), sendActorKey{}, actor)
}

type sendOutcome struct {
	attempt *domain.SendAttempt
	err     error
}

func awaitSend(t *testing.T, ch <-chan sendOutcome, what string) sendOutcome {
	t.Helper()
	select {
	case o := <-ch:
		return o
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not finish", what)
		return sendOutcome{}
	}
}

func awaitGate(t *testing.T, gate *createGate, what string) {
	t.Helper()
	select {
	case <-gate.created:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s never reached CreateAttempt", what)
	}
}

// gateReached reports whether the gated request reached CreateAttempt within
// the window. With the revision lock held it must stay blocked before its
// checks instead of reaching the insert point.
func gateReached(gate *createGate, d time.Duration) bool {
	select {
	case <-gate.created:
		return true
	case <-time.After(d):
		return false
	}
}

func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s never happened", what)
	}
}

func attemptCount(t *testing.T, env *testEnv, draftID string) int {
	t.Helper()
	attempts, err := env.store.ListAttempts(context.Background(), domain.AttemptQuery{DraftID: draftID, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return len(attempts)
}

func TestConcurrentSendDraftSameRevisionDeliversOnce(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	d := newSimpleDraft(t, env, "mb1", false)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	p := &fakeProvider{sendFn: func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
		startOnce.Do(func() { close(started) })
		<-release
		return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov-once"}, nil
	}}
	env.providers.set("mb1", p)
	gates := installCreateGates(env, "first", "second")

	resA := make(chan sendOutcome, 1)
	go func() {
		a, err := env.svc.SendDraft(actorCtx("first"), d.ID, 1, "key-first")
		resA <- sendOutcome{attempt: a, err: err}
	}()
	awaitGate(t, gates["first"], "first send")

	resB := make(chan sendOutcome, 1)
	go func() {
		b, err := env.svc.SendDraft(actorCtx("second"), d.ID, 1, "key-second")
		resB <- sendOutcome{attempt: b, err: err}
	}()
	// On the buggy path the second request passes all checks before the first
	// pending attempt is inserted and pauses at the gate. With the revision
	// lock it must still be waiting on the lock and never reach the gate.
	secondReached := gateReached(gates["second"], 300*time.Millisecond)
	close(gates["first"].release)

	awaitSignal(t, started, "first provider send")
	close(release)
	first := awaitSend(t, resA, "first send")
	if first.err != nil || first.attempt == nil || first.attempt.Status != AttemptAccepted {
		t.Fatalf("first send = %+v err=%v", first.attempt, first.err)
	}
	close(gates["second"].release)
	second := awaitSend(t, resB, "second send")

	if second.err == nil {
		t.Fatalf("second send succeeded (gate reached before lock = %v): %+v", secondReached, second.attempt)
	}
	var conflict *SendConflictError
	if !errors.As(second.err, &conflict) || conflict.Code != SendConflictRevisionAlreadyAttempted {
		t.Fatalf("second send err = %v, want revision_already_attempted", second.err)
	}
	if sends := len(p.sends()); sends != 1 {
		t.Fatalf("provider sends = %d, want 1", sends)
	}
	if n := attemptCount(t, env, d.ID); n != 1 {
		t.Fatalf("stored attempts = %d, want 1", n)
	}
}

func TestConcurrentSendDraftSameKeyReturnsOneAttempt(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	d := newSimpleDraft(t, env, "mb1", false)

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	p := &fakeProvider{sendFn: func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
		startOnce.Do(func() { close(started) })
		<-release
		return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov-same"}, nil
	}}
	env.providers.set("mb1", p)

	resA := make(chan sendOutcome, 1)
	go func() {
		a, err := env.svc.SendDraft(context.Background(), d.ID, 1, "key-same")
		resA <- sendOutcome{attempt: a, err: err}
	}()
	awaitSignal(t, started, "first provider send")

	resB := make(chan sendOutcome, 1)
	go func() {
		b, err := env.svc.SendDraft(context.Background(), d.ID, 1, "key-same")
		resB <- sendOutcome{attempt: b, err: err}
	}()
	close(release)
	first := awaitSend(t, resA, "first send")
	second := awaitSend(t, resB, "second send")

	if first.err != nil || first.attempt == nil {
		t.Fatalf("first send = %+v err=%v", first.attempt, first.err)
	}
	if second.err != nil || second.attempt == nil {
		t.Fatalf("second send = %+v err=%v", second.attempt, second.err)
	}
	if second.attempt.ID != first.attempt.ID || second.attempt.Status != AttemptAccepted {
		t.Fatalf("same-key replay = %+v, first = %+v", second.attempt, first.attempt)
	}
	if sends := len(p.sends()); sends != 1 {
		t.Fatalf("provider sends = %d, want 1", sends)
	}
	if n := attemptCount(t, env, d.ID); n != 1 {
		t.Fatalf("stored attempts = %d, want 1", n)
	}
}

func TestConcurrentSendDraftDifferentDraftsDoNotBlock(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	d1 := newSimpleDraft(t, env, "mb1", false)
	d2 := newSimpleDraft(t, env, "mb1", false)

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	p := &fakeProvider{sendFn: func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov-ok"}, nil
	}}
	env.providers.set("mb1", p)

	resA := make(chan sendOutcome, 1)
	go func() {
		a, err := env.svc.SendDraft(context.Background(), d1.ID, 1, "key-d1")
		resA <- sendOutcome{attempt: a, err: err}
	}()
	awaitSignal(t, started, "first draft provider send")

	resB := make(chan sendOutcome, 1)
	go func() {
		b, err := env.svc.SendDraft(context.Background(), d2.ID, 1, "key-d2")
		resB <- sendOutcome{attempt: b, err: err}
	}()
	select {
	case second := <-resB:
		if second.err != nil || second.attempt == nil || second.attempt.Status != AttemptAccepted {
			t.Fatalf("second draft send = %+v err=%v", second.attempt, second.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("send of another draft was blocked by the in-flight draft")
	}
	if sends := len(p.sends()); sends != 2 {
		t.Fatalf("provider sends while first draft still in flight = %d, want 2", sends)
	}
	close(release)
	first := awaitSend(t, resA, "first draft send")
	if first.err != nil || first.attempt == nil || first.attempt.Status != AttemptAccepted {
		t.Fatalf("first draft send = %+v err=%v", first.attempt, first.err)
	}
}

func TestConcurrentRetryAttemptSameRevisionDeliversOnce(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	d := newSimpleDraft(t, env, "mb1", false)

	var calls atomic.Int32
	p := &fakeProvider{sendFn: func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
		if calls.Add(1) == 1 {
			return domain.SendResult{Status: domain.SendRejected, Error: "550 rejected"}, nil
		}
		return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov-retry"}, nil
	}}
	env.providers.set("mb1", p)
	orig, err := env.svc.SendDraft(context.Background(), d.ID, 1, "key-orig")
	if err != nil || orig.Status != AttemptRejected {
		t.Fatalf("original send = %+v err=%v", orig, err)
	}

	gates := installCreateGates(env, "retry-1", "retry-2")
	res1 := make(chan sendOutcome, 1)
	go func() {
		a, err := env.svc.RetryAttempt(actorCtx("retry-1"), orig.ID, "retry-key-1", false)
		res1 <- sendOutcome{attempt: a, err: err}
	}()
	awaitGate(t, gates["retry-1"], "first retry")

	res2 := make(chan sendOutcome, 1)
	go func() {
		a, err := env.svc.RetryAttempt(actorCtx("retry-2"), orig.ID, "retry-key-2", false)
		res2 <- sendOutcome{attempt: a, err: err}
	}()
	// On the buggy path both retries pass the state checks before either
	// pending retry attempt is inserted. The loser is expected to sit behind
	// the revision lock instead of reaching the insert point.
	secondReached := gateReached(gates["retry-2"], 300*time.Millisecond)

	close(gates["retry-1"].release)
	first := awaitSend(t, res1, "first retry")
	if first.err != nil || first.attempt == nil || first.attempt.Status != AttemptAccepted || first.attempt.RetryOf != orig.ID {
		t.Fatalf("first retry = %+v err=%v", first.attempt, first.err)
	}
	close(gates["retry-2"].release)
	second := awaitSend(t, res2, "second retry")

	if second.err == nil {
		t.Fatalf("second retry succeeded (gate reached before lock = %v): %+v", secondReached, second.attempt)
	}
	var conflict *SendConflictError
	if !errors.As(second.err, &conflict) || conflict.Code != SendConflictAttemptAccepted {
		t.Fatalf("second retry err = %v, want attempt_accepted", second.err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("provider sends = %d, want 2 (original rejected + one retry)", got)
	}
	if n := attemptCount(t, env, d.ID); n != 2 {
		t.Fatalf("stored attempts = %d, want 2", n)
	}
}

func TestConcurrentRetryAttemptAndSendDraftSameRevision(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	d := newSimpleDraft(t, env, "mb1", false)

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	p := &fakeProvider{sendFn: func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
		if calls.Add(1) == 1 {
			return domain.SendResult{Status: domain.SendRejected, Error: "550 rejected"}, nil
		}
		close(started)
		<-release
		return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov-retry"}, nil
	}}
	env.providers.set("mb1", p)
	orig, err := env.svc.SendDraft(context.Background(), d.ID, 1, "key-orig")
	if err != nil || orig.Status != AttemptRejected {
		t.Fatalf("original send = %+v err=%v", orig, err)
	}

	gates := installCreateGates(env, "retry")
	resRetry := make(chan sendOutcome, 1)
	go func() {
		a, err := env.svc.RetryAttempt(actorCtx("retry"), orig.ID, "retry-key", false)
		resRetry <- sendOutcome{attempt: a, err: err}
	}()
	awaitGate(t, gates["retry"], "retry")
	close(gates["retry"].release)
	awaitSignal(t, started, "retry provider send")

	resSend := make(chan sendOutcome, 1)
	go func() {
		a, err := env.svc.SendDraft(context.Background(), d.ID, 1, "key-send")
		resSend <- sendOutcome{attempt: a, err: err}
	}()
	close(release)
	retry := awaitSend(t, resRetry, "retry")
	if retry.err != nil || retry.attempt == nil || retry.attempt.Status != AttemptAccepted {
		t.Fatalf("retry = %+v err=%v", retry.attempt, retry.err)
	}
	send := awaitSend(t, resSend, "send during retry")
	var conflict *SendConflictError
	if !errors.As(send.err, &conflict) || conflict.Code != SendConflictRevisionAlreadyAttempted {
		t.Fatalf("send during retry err = %v, want revision_already_attempted", send.err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("provider sends = %d, want 2", got)
	}
	if n := attemptCount(t, env, d.ID); n != 2 {
		t.Fatalf("stored attempts = %d, want 2", n)
	}
}
