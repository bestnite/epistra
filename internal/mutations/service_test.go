package mutations

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/store"
)

type fakeProvider struct {
	domain.Provider
	kind string
	caps domain.CapabilitySet

	mu     sync.Mutex
	calls  []string
	errs   []error
	closed int
}

func (p *fakeProvider) Kind() string { return p.kind }
func (p *fakeProvider) Capabilities(context.Context) (domain.CapabilitySet, error) {
	return p.caps, nil
}
func (p *fakeProvider) Mutate(_ context.Context, providerID string, m domain.Mutation) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, m.Op+":"+providerID)
	if len(p.errs) > 0 {
		err := p.errs[0]
		p.errs = p.errs[1:]
		return err
	}
	return nil
}
func (p *fakeProvider) Close() error {
	p.mu.Lock()
	p.closed++
	p.mu.Unlock()
	return nil
}
func (p *fakeProvider) snapshot() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

type testSource struct {
	mu        sync.Mutex
	providers map[string]domain.Provider
	calls     int
}

func (s *testSource) ForMailbox(_ context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if p := s.providers[mb.ID]; p != nil {
		return p, nil
	}
	return nil, errors.New("missing provider")
}

type mutationTestEnv struct {
	st       domain.Store
	svc      *Service
	provider *fakeProvider
	source   *testSource
	events   *events.Broker
	now      time.Time
	msgID    string
}

func newMutationTestEnv(t *testing.T, kind string, caps domain.CapabilitySet) *mutationTestEnv {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "mail.db"), 2)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb1", Name: "Mailbox", Provider: domain.ProviderKind(kind), Email: "owner@example.test", State: domain.MailboxActive, CreatedAt: now, UpdatedAt: now}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	folders := []domain.Folder{
		{ID: "fld_inbox", MailboxID: "mb1", ProviderID: "INBOX", Name: "INBOX", Role: domain.FolderInbox, UnreadCount: 1, TotalCount: 1, CountsKnown: true, UpdatedAt: now},
		{ID: "fld_archive", MailboxID: "mb1", ProviderID: "Archive", Name: "Archive", Role: domain.FolderArchive, UnreadCount: 0, TotalCount: 0, CountsKnown: true, UpdatedAt: now},
	}
	if err := st.Folders().ReplaceFolders(ctx, "mb1", folders); err != nil {
		t.Fatalf("ReplaceFolders: %v", err)
	}
	msgID := domain.MessageID("mb1", "p1")
	if err := st.Messages().UpsertMessage(ctx, &domain.MessageMeta{
		ID: msgID, MailboxID: "mb1", ProviderID: "p1", FolderIDs: []string{"INBOX"},
		Subject: "subject", FromAddress: "sender@example.test", ReceivedAt: now,
		Unread: true, CachedAt: now,
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	provider := &fakeProvider{kind: kind, caps: caps}
	source := &testSource{providers: map[string]domain.Provider{"mb1": provider}}
	broker := events.New()
	env := &mutationTestEnv{st: st, provider: provider, source: source, events: broker, now: now, msgID: msgID}
	env.svc = New(Options{
		Store:     st,
		Providers: source,
		Events:    broker,
		Now:       func() time.Time { return env.now },
	})
	return env
}

func (e *mutationTestEnv) drainEvents() []events.Event {
	ch, cancel := e.events.Subscribe()
	defer cancel()
	out := []events.Event{}
	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func TestEnqueueReturnsWithoutProviderAndWorkerSettlesConfirmedState(t *testing.T) {
	ctx := context.Background()
	env := newMutationTestEnv(t, "gmail", domain.CapabilitySet{Flags: true, Move: true, Archive: true, Trash: true, Junk: true, Labels: true})
	ch, cancel := env.events.Subscribe()
	defer cancel()
	out, err := env.svc.Enqueue(ctx, Input{RequestID: "req-1", IDs: []string{env.msgID}, Op: "read"})
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if len(out.Results) != 1 || out.Results[0].Status != "queued" || out.Results[0].JobID == "" {
		t.Fatalf("enqueue results = %+v", out.Results)
	}
	if env.source.calls != 0 || len(env.provider.snapshot()) != 0 {
		t.Fatalf("enqueue touched provider: factory=%d calls=%v", env.source.calls, env.provider.snapshot())
	}
	if meta, err := env.st.Messages().GetMessage(ctx, env.msgID); err != nil || meta == nil || !meta.Unread {
		t.Fatalf("confirmed cache changed before provider success: meta=%+v err=%v", meta, err)
	}
	pending, err := env.svc.List(ctx, domain.MutationQueueQuery{MailboxID: "mb1"})
	if err != nil || len(pending) != 1 || pending[0].State != domain.MutationJobPending {
		t.Fatalf("pending jobs = %+v err=%v", pending, err)
	}

	if !env.svc.tick(ctx) {
		t.Fatal("tick did not process a due job")
	}
	if calls := env.provider.snapshot(); len(calls) != 1 || calls[0] != "read:p1" {
		t.Fatalf("provider calls = %v", calls)
	}
	if meta, err := env.st.Messages().GetMessage(ctx, env.msgID); err != nil || meta == nil || meta.Unread {
		t.Fatalf("message after read = %+v err=%v", meta, err)
	}
	folder, err := env.st.Folders().GetFolder(ctx, "mb1", "INBOX")
	if err != nil || folder.UnreadCount != 0 {
		t.Fatalf("INBOX after read = %+v err=%v", folder, err)
	}
	jobs, err := env.svc.List(ctx, domain.MutationQueueQuery{MailboxID: "mb1", IncludeTerminal: true})
	if err != nil || len(jobs) != 1 || jobs[0].State != domain.MutationJobSucceeded {
		t.Fatalf("jobs after tick = %+v err=%v", jobs, err)
	}
	select {
	case ev := <-ch:
		if ev.Kind != "mailbox-changed" || ev.Data["reason"] != "messages-changed" {
			t.Fatalf("event = %+v", ev)
		}
	default:
		t.Fatal("success did not publish an event")
	}
	// Repeating the same request id returns the same job rather than duplicating.
	again, err := env.svc.Enqueue(ctx, Input{RequestID: "req-1", IDs: []string{env.msgID}, Op: "read"})
	if err != nil || len(again.Results) != 1 || again.Results[0].JobID != out.Results[0].JobID {
		t.Fatalf("idempotent enqueue = %+v err=%v", again, err)
	}
	if _, err := env.svc.Enqueue(ctx, Input{RequestID: "req-1", IDs: []string{env.msgID}, Op: "flag"}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("request id reuse error = %v, want conflict", err)
	}
}

func TestWorkerRetriesTransientFailureThenSucceeds(t *testing.T) {
	ctx := context.Background()
	env := newMutationTestEnv(t, "gmail", domain.CapabilitySet{Flags: true})
	env.provider.errs = []error{domain.Errorf(domain.ErrUnavailable, "temporary")}
	if _, err := env.svc.Enqueue(ctx, Input{IDs: []string{env.msgID}, Op: "flag"}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	env.svc.tick(ctx)
	jobs, _ := env.svc.List(ctx, domain.MutationQueueQuery{MailboxID: "mb1", IncludeTerminal: true})
	if len(jobs) != 1 || jobs[0].State != domain.MutationJobRetry || jobs[0].Attempts != 1 {
		t.Fatalf("after transient failure = %+v", jobs)
	}
	if jobs[0].NextAttemptAt.IsZero() || !jobs[0].NextAttemptAt.After(env.now) {
		t.Fatalf("retry scheduled time = %v", jobs[0].NextAttemptAt)
	}
	if meta, err := env.st.Messages().GetMessage(ctx, env.msgID); err != nil || meta == nil || meta.Flagged {
		t.Fatalf("cache changed on failed mutation: %+v err=%v", meta, err)
	}
	env.now = env.now.Add(time.Hour)
	env.svc.tick(ctx)
	jobs, _ = env.svc.List(ctx, domain.MutationQueueQuery{MailboxID: "mb1", IncludeTerminal: true})
	if len(jobs) != 1 || jobs[0].State != domain.MutationJobSucceeded || jobs[0].Attempts != 2 {
		t.Fatalf("after retry = %+v", jobs)
	}
	if meta, err := env.st.Messages().GetMessage(ctx, env.msgID); err != nil || meta == nil || !meta.Flagged {
		t.Fatalf("message after retry = %+v err=%v", meta, err)
	}
}

func TestWorkerPermanentFailurePublishesFailureWithoutChangingCache(t *testing.T) {
	ctx := context.Background()
	env := newMutationTestEnv(t, "gmail", domain.CapabilitySet{Flags: true})
	ch, cancel := env.events.Subscribe()
	defer cancel()
	if _, err := env.svc.Enqueue(ctx, Input{IDs: []string{env.msgID}, Op: "read"}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	// Simulate an unsupported operation at execution time.
	env.provider.caps = domain.CapabilitySet{}
	env.svc.tick(ctx)
	jobs, _ := env.svc.List(ctx, domain.MutationQueueQuery{MailboxID: "mb1", IncludeTerminal: true})
	if len(jobs) != 1 || jobs[0].State != domain.MutationJobFailed || !jobs[0].Unsupported || jobs[0].LastError != "unsupported" {
		t.Fatalf("permanent failure job = %+v", jobs)
	}
	if meta, err := env.st.Messages().GetMessage(ctx, env.msgID); err != nil || meta == nil || !meta.Unread {
		t.Fatalf("cache changed on permanent failure: %+v err=%v", meta, err)
	}
	select {
	case ev := <-ch:
		if ev.Data["reason"] != "mutation-failed" || ev.Data["jobId"] != jobs[0].ID || ev.Data["error"] != "unsupported" {
			t.Fatalf("failure event = %+v", ev)
		}
	default:
		t.Fatal("permanent failure did not publish event")
	}
}

func TestWorkerOrderingAndIMAPMoveSupersedesFollowers(t *testing.T) {
	ctx := context.Background()
	env := newMutationTestEnv(t, "imap", domain.CapabilitySet{Flags: true, Move: true, Archive: true})
	if _, err := env.svc.Enqueue(ctx, Input{IDs: []string{env.msgID}, Op: "move", FolderID: "fld_archive"}); err != nil {
		t.Fatalf("enqueue move: %v", err)
	}
	if _, err := env.svc.Enqueue(ctx, Input{IDs: []string{env.msgID}, Op: "flag"}); err != nil {
		t.Fatalf("enqueue flag: %v", err)
	}
	env.svc.tick(ctx)
	calls := env.provider.snapshot()
	if len(calls) != 1 || calls[0] != "move:p1" {
		t.Fatalf("first tick calls = %v, want only move", calls)
	}
	jobs, _ := env.svc.List(ctx, domain.MutationQueueQuery{MailboxID: "mb1", IncludeTerminal: true})
	if len(jobs) != 2 || jobs[0].State != domain.MutationJobSucceeded || jobs[1].State != domain.MutationJobSuperseded {
		t.Fatalf("jobs after IMAP move = %+v", jobs)
	}
	if jobs[1].LastError != "stale_reference" {
		t.Fatalf("follower error = %q", jobs[1].LastError)
	}
	if _, err := env.st.Messages().GetMessage(ctx, env.msgID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("moved message still cached: %v", err)
	}
}

func TestRecoverInterruptedRetriesFlagsAndMarksIMAPMoveUnknown(t *testing.T) {
	ctx := context.Background()
	env := newMutationTestEnv(t, "imap", domain.CapabilitySet{Flags: true, Move: true})
	// Claim two jobs so they are running, then simulate a process restart.
	msg2 := domain.MessageID("mb1", "p2")
	if err := env.st.Messages().UpsertMessage(ctx, &domain.MessageMeta{
		ID: msg2, MailboxID: "mb1", ProviderID: "p2", FolderIDs: []string{"INBOX"},
		Subject: "second", FromAddress: "sender@example.test", ReceivedAt: env.now, Unread: true, CachedAt: env.now,
	}); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	if _, err := env.svc.Enqueue(ctx, Input{IDs: []string{env.msgID}, Op: "move", FolderID: "fld_archive"}); err != nil {
		t.Fatalf("enqueue move: %v", err)
	}
	if _, err := env.svc.Enqueue(ctx, Input{IDs: []string{msg2}, Op: "flag"}); err != nil {
		t.Fatalf("enqueue flag: %v", err)
	}
	if _, err := env.svc.Queue().ClaimDueMutationJobs(ctx, env.now, 10); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := env.svc.RecoverInterrupted(ctx); err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	jobs, _ := env.svc.List(ctx, domain.MutationQueueQuery{MailboxID: "mb1", IncludeTerminal: true})
	if len(jobs) != 2 {
		t.Fatalf("jobs after recovery = %+v", jobs)
	}
	if jobs[0].State != domain.MutationJobUnknown || jobs[0].LastError != "interrupted_unknown" {
		t.Fatalf("imap move recovery = %+v", jobs[0])
	}
	if jobs[1].State != domain.MutationJobRetry || jobs[1].LastError != "interrupted" {
		t.Fatalf("flag recovery = %+v", jobs[1])
	}
}
