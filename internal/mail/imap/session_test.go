package imap

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"mail/internal/domain"
)

func sessionSearchIDs(t *testing.T, ctx context.Context, p domain.Provider, folder string) []string {
	t.Helper()
	page, err := p.Search(ctx, domain.SearchQuery{
		MailboxID: "mb_test",
		FolderIDs: []string{folder},
		Limit:     50,
	})
	if err != nil {
		t.Fatalf("Search(%s): %v", folder, err)
	}
	ids := make([]string, 0, len(page.Messages))
	for _, msg := range page.Messages {
		ids = append(ids, msg.ProviderID)
	}
	return ids
}

func TestBeginSessionReusesOneLoginAcrossReadsAndMutations(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 910)
	b.addMailbox("Archive", 911)
	b.addMailbox("Trash", 912)
	for i := 0; i < 3; i++ {
		b.addMessage("INBOX", testMsgSpec{Subject: "message", FromEmail: "a@example.org"})
	}
	srv := startTestIMAPServer(t, b, "tls", true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()

	sp, ok := p.(domain.SessionProvider)
	if !ok {
		t.Fatal("IMAP provider does not implement SessionProvider")
	}
	release, err := sp.BeginSession(ctx)
	if err != nil {
		t.Fatalf("BeginSession: %v", err)
	}
	defer release()
	if _, err := sp.BeginSession(ctx); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("repeat BeginSession err = %v, want ErrConflict", err)
	}

	ids := sessionSearchIDs(t, ctx, p, "INBOX")
	if len(ids) != 3 {
		t.Fatalf("search ids = %d, want 3", len(ids))
	}
	caps, err := p.Capabilities(ctx)
	if err != nil || !caps.Move {
		t.Fatalf("Capabilities err=%v caps=%+v", err, caps)
	}
	bf, ok := p.(domain.BodyFetcher)
	if !ok {
		t.Fatal("IMAP provider does not implement BodyFetcher")
	}
	body, err := bf.FetchBody(ctx, ids[0])
	if err != nil || len(body.Raw) == 0 {
		t.Fatalf("FetchBody err=%v raw=%d", err, len(body.Raw))
	}
	raw, err := p.FetchRaw(ctx, ids[0])
	if err != nil || len(raw) == 0 {
		t.Fatalf("FetchRaw err=%v raw=%d", err, len(raw))
	}
	// The test server returns the raw fixture for a numbered section.
	part, _, err := p.FetchAttachment(ctx, ids[0], "1|8bit")
	if err != nil || !bytes.Equal(part, raw) {
		t.Fatalf("FetchAttachment err=%v bytes=%d, want %d", err, len(part), len(raw))
	}
	ref, err := decodeProviderID(ids[0])
	if err != nil {
		t.Fatalf("decodeProviderID: %v", err)
	}
	if _, err := p.FetchRaw(ctx, encodeProviderID(ref.Folder, ref.UIDValidity+1, imap.UID(ref.UID))); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stale UIDVALIDITY err = %v, want ErrNotFound", err)
	}
	if _, err := p.FetchRaw(ctx, ids[0]); err != nil {
		t.Fatalf("FetchRaw after stale reference: %v", err)
	}

	for _, id := range ids[1:] {
		for _, op := range []string{"read", "unread", "flag", "unflag"} {
			if err := p.Mutate(ctx, id, domain.Mutation{Op: op}); err != nil {
				t.Fatalf("Mutate(%s): %v", op, err)
			}
		}
	}
	if err := p.Mutate(ctx, ids[0], domain.Mutation{Op: "move", FolderID: "Archive"}); err != nil {
		t.Fatalf("move to Archive: %v", err)
	}
	archived := sessionSearchIDs(t, ctx, p, "Archive")
	if len(archived) != 1 {
		t.Fatalf("archived ids = %d, want 1", len(archived))
	}
	if err := p.Mutate(ctx, archived[0], domain.Mutation{Op: "move", FolderID: "Trash"}); err != nil {
		t.Fatalf("move to Trash: %v", err)
	}
	if got := sessionSearchIDs(t, ctx, p, "Trash"); len(got) != 1 {
		t.Fatalf("trash ids = %d, want 1", len(got))
	}
	if _, err := p.Capabilities(ctx); err != nil {
		t.Fatalf("second Capabilities: %v", err)
	}

	logins, opened, _, expunges, copies, moves := b.counters()
	if logins != 1 || opened != 1 {
		t.Fatalf("logins=%d opened=%d, want 1/1", logins, opened)
	}
	if expunges != 0 || copies != 0 || moves != 2 {
		t.Fatalf("expunges=%d copies=%d moves=%d, want 0/0/2", expunges, copies, moves)
	}
	release()
	release()
	waitFor(t, 2*time.Second, func() bool {
		_, _, closed, _, _, _ := b.counters()
		return closed >= opened
	}, "session logout after idempotent release")
}

func TestOperationsWithoutBeginSessionUseSeparateLogins(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 920)
	b.addMessage("INBOX", testMsgSpec{Subject: "legacy", FromEmail: "a@example.org"})
	srv := startTestIMAPServer(t, b, "tls", true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()

	if _, err := p.Capabilities(ctx); err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	ids := sessionSearchIDs(t, ctx, p, "INBOX")
	if len(ids) != 1 {
		t.Fatalf("search ids = %d, want 1", len(ids))
	}
	if _, err := p.FetchRaw(ctx, ids[0]); err != nil {
		t.Fatalf("FetchRaw: %v", err)
	}
	if err := p.Mutate(ctx, ids[0], domain.Mutation{Op: "read"}); err != nil {
		t.Fatalf("Mutate: %v", err)
	}
	logins, opened, _, _, _, _ := b.counters()
	if logins != 4 || opened != 4 {
		t.Fatalf("logins=%d opened=%d, want 4/4", logins, opened)
	}
	waitFor(t, 2*time.Second, func() bool {
		_, _, closed, _, _, _ := b.counters()
		return closed >= 4
	}, "per-operation connections closed")
}

func TestBeginSessionSerializesConcurrentOperations(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 930)
	for i := 0; i < 6; i++ {
		b.addMessage("INBOX", testMsgSpec{Subject: "concurrent", FromEmail: "a@example.org"})
	}
	srv := startTestIMAPServer(t, b, "tls", true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()

	sp := p.(domain.SessionProvider)
	release, err := sp.BeginSession(ctx)
	if err != nil {
		t.Fatalf("BeginSession: %v", err)
	}
	defer release()
	ids := sessionSearchIDs(t, ctx, p, "INBOX")
	if len(ids) != 6 {
		t.Fatalf("search ids = %d, want 6", len(ids))
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(ids))
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				if err := p.Mutate(ctx, id, domain.Mutation{Op: "flag"}); err != nil {
					errCh <- err
					return
				}
				if _, err := p.FetchRaw(ctx, id); err != nil {
					errCh <- err
					return
				}
				if err := p.Mutate(ctx, id, domain.Mutation{Op: "unflag"}); err != nil {
					errCh <- err
					return
				}
			}
		}(id)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent operation: %v", err)
	}
	logins, opened, _, _, _, _ := b.counters()
	if logins != 1 || opened != 1 {
		t.Fatalf("logins=%d opened=%d, want 1/1", logins, opened)
	}
}

func TestBeginSessionCancellationAbortsSharedSocket(t *testing.T) {
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 940)
	uid := b.addMessage("INBOX", testMsgSpec{Subject: "blocking", FromEmail: "a@example.org"})
	started := make(chan struct{}, 1)
	unblockCh := make(chan struct{})
	b.blockFetchStarted = started
	b.blockFetchRelease = unblockCh
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(unblockCh) }) }
	defer unblock()

	srv := startTestIMAPServer(t, b, "tls", true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	sp := p.(domain.SessionProvider)
	scopeCtx, cancelScope := context.WithCancel(context.Background())
	defer cancelScope()
	release, err := sp.BeginSession(scopeCtx)
	if err != nil {
		t.Fatalf("BeginSession: %v", err)
	}
	defer release()

	pid := encodeProviderID("INBOX", 940, uid)
	result := make(chan error, 1)
	go func() {
		_, err := p.FetchRaw(context.Background(), pid)
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("FETCH did not reach the server")
	}
	cancelScope()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("FetchRaw succeeded after cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("FetchRaw did not abort after cancellation")
	}
	unblock()

	if _, err := p.FetchRaw(context.Background(), pid); err == nil {
		t.Fatal("FetchRaw succeeded on a canceled session")
	}
	releaseDone := make(chan struct{})
	go func() {
		release()
		close(releaseDone)
	}()
	select {
	case <-releaseDone:
	case <-time.After(2 * time.Second):
		t.Fatal("release hung after cancellation")
	}
	logins, opened, _, _, _, _ := b.counters()
	if logins != 1 || opened != 1 {
		t.Fatalf("logins=%d opened=%d, want 1/1", logins, opened)
	}
	waitFor(t, 2*time.Second, func() bool {
		_, _, closed, _, _, _ := b.counters()
		return closed >= 1
	}, "canceled session closed")
}

func TestSessionRecoversForNextItemAfterCancellation(t *testing.T) {
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 941)
	uid := b.addMessage("INBOX", testMsgSpec{Subject: "blocked", FromEmail: "a@example.org"})
	started := make(chan struct{}, 1)
	resume := make(chan struct{})
	b.blockFetchStarted, b.blockFetchRelease = started, resume
	srv := startTestIMAPServer(t, b, "tls", true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	ctx := context.Background()
	release, err := domain.BeginProviderSession(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	item, cancel := context.WithCancel(ctx)
	defer cancel()
	pid := encodeProviderID("INBOX", 941, uid)
	done := make(chan error, 1)
	go func() {
		_, err := p.FetchRaw(item, pid)
		done <- err
	}()
	select {
	case <-started:
		cancel()
	case <-time.After(2 * time.Second):
		close(resume)
		t.Fatal("FETCH did not start")
	}
	select {
	case err = <-done:
		close(resume)
	case <-time.After(2 * time.Second):
		close(resume)
		t.Fatal("canceled FETCH did not return")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled fetch: %v", err)
	}
	if err := p.Mutate(ctx, pid, domain.Mutation{Op: "flag"}); err != nil {
		t.Fatalf("next item after canceled fetch: %v", err)
	}
	if n, _, _, _, _, _ := b.counters(); n != 2 {
		t.Fatalf("logins = %d, want one replacement connection", n)
	}
}

func TestBeginSessionCloseFallbackAndCanceledStart(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 950)
	srv := startTestIMAPServer(t, b, "tls", true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	sp := p.(domain.SessionProvider)

	release, err := sp.BeginSession(ctx)
	if err != nil {
		t.Fatalf("BeginSession: %v", err)
	}
	if _, err := p.Capabilities(ctx); err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool {
		_, opened, closed, _, _, _ := b.counters()
		return opened == 1 && closed >= 1
	}, "Close fallback logout")
	release()
	release()

	b2 := newTestIMAPBackend()
	b2.addMailbox("INBOX", 951)
	srv2 := startTestIMAPServer(t, b2, "tls", true)
	p2 := mustProvider(t, testConfig(srv2, nil, "server"))
	defer p2.Close()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p2.(domain.SessionProvider).BeginSession(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("BeginSession canceled err = %v, want context.Canceled", err)
	}
	logins, opened, _, _, _, _ := b2.counters()
	if logins != 0 || opened != 0 {
		t.Fatalf("canceled start logins=%d opened=%d, want 0/0", logins, opened)
	}
}
