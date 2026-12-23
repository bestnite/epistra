package imap

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"

	"mail/internal/domain"
)

type batchStoreRecorder struct {
	mu    sync.Mutex
	sizes []int
}

func (r *batchStoreRecorder) record(numSet imap.NumSet) {
	size := 0
	switch set := numSet.(type) {
	case imap.UIDSet:
		for _, rng := range set {
			if rng.Stop == 0 {
				size++
			} else {
				size += int(rng.Stop - rng.Start + 1)
			}
		}
	case imap.SeqSet:
		for _, rng := range set {
			if rng.Stop == 0 {
				size++
			} else {
				size += int(rng.Stop - rng.Start + 1)
			}
		}
	}
	r.mu.Lock()
	r.sizes = append(r.sizes, size)
	r.mu.Unlock()
}

func (r *batchStoreRecorder) snapshot() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.sizes...)
}

type countingIMAPSession struct {
	*testIMAPSession
	rec *batchStoreRecorder
}

func (s *countingIMAPSession) Store(w *imapserver.FetchWriter, numSet imap.NumSet, flags *imap.StoreFlags, options *imap.StoreOptions) error {
	s.rec.record(numSet)
	return s.testIMAPSession.Store(w, numSet, flags, options)
}

func startCountingIMAPServer(t *testing.T, b *testIMAPBackend, rec *batchStoreRecorder, move bool) *testIMAPServer {
	t.Helper()
	serverTLS, caCert := testTLSConfigs(t)
	caps := imap.CapSet{
		imap.CapIMAP4rev1:  {},
		imap.CapSpecialUse: {},
		imap.CapUIDPlus:    {},
	}
	if move {
		caps[imap.CapMove] = struct{}{}
	}
	b.mu.Lock()
	b.caps = caps
	b.mu.Unlock()
	options := &imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			b.mu.Lock()
			b.sessionsOpened++
			b.mu.Unlock()
			return &countingIMAPSession{testIMAPSession: &testIMAPSession{backend: b}, rec: rec}, &imapserver.GreetingData{}, nil
		},
		Caps: caps,
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen imap: %v", err)
	}
	ln = tls.NewListener(ln, serverTLS)
	srv := imapserver.New(options)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	addr := ln.Addr().(*net.TCPAddr)
	return &testIMAPServer{backend: b, srv: srv, host: "127.0.0.1", port: addr.Port, mode: "tls", ca: caCert}
}

func TestMutateBatchFlagOpsUseOneUIDStore(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 900)
	for i := 0; i < 3; i++ {
		b.addMessage("INBOX", testMsgSpec{Subject: "flag batch", FromEmail: "a@example.org"})
	}
	rec := &batchStoreRecorder{}
	srv := startCountingIMAPServer(t, b, rec, true)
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
	bm, ok := p.(domain.BatchMutator)
	if !ok {
		t.Fatal("IMAP provider does not implement BatchMutator")
	}
	ids := []string{
		encodeProviderID("INBOX", 900, 1),
		encodeProviderID("INBOX", 900, 2),
		encodeProviderID("INBOX", 900, 3),
	}
	for _, tc := range []struct {
		op      string
		seen    bool
		flagged bool
	}{
		{"read", true, false},
		{"unread", false, false},
		{"flag", false, true},
		{"unflag", false, false},
	} {
		results, err := bm.MutateBatch(ctx, ids, domain.Mutation{Op: tc.op})
		if err != nil {
			t.Fatalf("MutateBatch(%s): %v", tc.op, err)
		}
		for j, result := range results {
			if result != nil {
				t.Fatalf("MutateBatch(%s) result[%d] = %v", tc.op, j, result)
			}
		}
		for uid := imap.UID(1); uid <= 3; uid++ {
			flags := b.flagsOf("INBOX", uid)
			if got := hasFlag(flags, imap.FlagSeen); got != tc.seen {
				t.Fatalf("%s uid %d seen = %v, want %v (flags=%v)", tc.op, uid, got, tc.seen, flags)
			}
			if got := hasFlag(flags, imap.FlagFlagged); got != tc.flagged {
				t.Fatalf("%s uid %d flagged = %v, want %v (flags=%v)", tc.op, uid, got, tc.flagged, flags)
			}
		}
	}
	sizes := rec.snapshot()
	if len(sizes) != 4 {
		t.Fatalf("STORE commands = %v, want 4 single commands", sizes)
	}
	for i, size := range sizes {
		if size != 3 {
			t.Fatalf("STORE[%d] UID count = %d, want 3", i, size)
		}
	}
	logins, opened, _, _, _, _ := b.counters()
	if logins != 1 || opened != 1 {
		t.Fatalf("logins=%d opened=%d, want 1/1 session reuse", logins, opened)
	}
}

func TestMutateBatchFlagChunksUIDSet(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 901)
	b.addBulkMessages("INBOX", 501)
	rec := &batchStoreRecorder{}
	srv := startCountingIMAPServer(t, b, rec, true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	bm := p.(domain.BatchMutator)
	ids := make([]string, 501)
	for i := range ids {
		ids[i] = encodeProviderID("INBOX", 901, imap.UID(i+1))
	}
	results, err := bm.MutateBatch(ctx, ids, domain.Mutation{Op: "flag"})
	if err != nil {
		t.Fatalf("MutateBatch: %v", err)
	}
	for i, result := range results {
		if result != nil {
			t.Fatalf("result[%d] = %v", i, result)
		}
	}
	sizes := rec.snapshot()
	if len(sizes) != 2 || sizes[0] != imapBatchFlagChunk || sizes[1] != 1 {
		t.Fatalf("STORE sizes = %v, want [%d 1]", sizes, imapBatchFlagChunk)
	}
	for _, uid := range []imap.UID{1, 500, 501} {
		if !hasFlag(b.flagsOf("INBOX", uid), imap.FlagFlagged) {
			t.Fatalf("uid %d flag not set", uid)
		}
	}
}

func TestMutateBatchFlagIsolatesStaleAndInvalidRefs(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 902)
	b.addMailbox("Archive", 903)
	b.addMessage("INBOX", testMsgSpec{Subject: "inbox one", FromEmail: "a@example.org"})
	b.addMessage("INBOX", testMsgSpec{Subject: "inbox two", FromEmail: "a@example.org"})
	b.addMessage("Archive", testMsgSpec{Subject: "archive one", FromEmail: "a@example.org"})
	rec := &batchStoreRecorder{}
	srv := startCountingIMAPServer(t, b, rec, true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	bm := p.(domain.BatchMutator)
	ids := []string{
		encodeProviderID("INBOX", 902, 1),
		encodeProviderID("INBOX", 999, 2),
		"not-a-valid-ref",
		encodeProviderID("Archive", 903, 1),
	}
	results, err := bm.MutateBatch(ctx, ids, domain.Mutation{Op: "read"})
	if err != nil {
		t.Fatalf("MutateBatch: %v", err)
	}
	if len(results) != 4 {
		t.Fatalf("results = %v", results)
	}
	if results[0] != nil || results[3] != nil {
		t.Fatalf("valid results = %v / %v", results[0], results[3])
	}
	if !errors.Is(results[1], domain.ErrNotFound) {
		t.Fatalf("stale result = %v, want ErrNotFound", results[1])
	}
	if !errors.Is(results[2], domain.ErrNotFound) {
		t.Fatalf("invalid result = %v, want ErrNotFound", results[2])
	}
	if !hasFlag(b.flagsOf("INBOX", 1), imap.FlagSeen) {
		t.Fatal("valid INBOX message was not marked seen")
	}
	if hasFlag(b.flagsOf("INBOX", 2), imap.FlagSeen) {
		t.Fatal("stale-reference INBOX message was modified")
	}
	if !hasFlag(b.flagsOf("Archive", 1), imap.FlagSeen) {
		t.Fatal("Archive message was not marked seen")
	}
	if sizes := rec.snapshot(); len(sizes) != 2 || sizes[0] != 1 || sizes[1] != 1 {
		t.Fatalf("STORE sizes = %v, want one per folder with 1 UID", sizes)
	}
}

func TestMutateBatchNonFlagFallsBackPerMessage(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 910)
	b.addMailbox("Archive", 911)
	b.addMailbox("Trash", 912)
	b.addMessage("INBOX", testMsgSpec{Subject: "move one", FromEmail: "a@example.org"})
	b.addMessage("INBOX", testMsgSpec{Subject: "move two", FromEmail: "a@example.org"})
	rec := &batchStoreRecorder{}
	srv := startCountingIMAPServer(t, b, rec, true)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	sp := p.(domain.SessionProvider)
	release, err := sp.BeginSession(ctx)
	if err != nil {
		t.Fatalf("BeginSession: %v", err)
	}
	defer release()
	bm := p.(domain.BatchMutator)
	ids := []string{
		encodeProviderID("INBOX", 910, 1),
		encodeProviderID("INBOX", 910, 2),
	}
	results, err := bm.MutateBatch(ctx, ids, domain.Mutation{Op: "move", FolderID: "Archive"})
	if err != nil {
		t.Fatalf("MutateBatch move: %v", err)
	}
	if len(results) != 2 || results[0] != nil || results[1] != nil {
		t.Fatalf("move results = %v", results)
	}
	if sizes := rec.snapshot(); len(sizes) != 0 {
		t.Fatalf("STORE commands during move = %v, want none", sizes)
	}
	_, _, _, _, _, moves := b.counters()
	if moves != 2 {
		t.Fatalf("move calls = %d, want 2 per-message fallback", moves)
	}
	if archived := b.mailboxMessages("Archive"); len(archived) != 2 {
		t.Fatalf("archived messages = %d, want 2", len(archived))
	}

	results, err = bm.MutateBatch(ctx, []string{ids[0], "bad-ref"}, domain.Mutation{Op: "add_label", FolderID: "x"})
	if err != nil {
		t.Fatalf("MutateBatch labels: %v", err)
	}
	if !errors.Is(results[0], domain.ErrUnsupported) {
		t.Fatalf("label result = %v, want ErrUnsupported", results[0])
	}
	if !errors.Is(results[1], domain.ErrNotFound) {
		t.Fatalf("invalid ref result = %v, want ErrNotFound", results[1])
	}
	logins, opened, _, _, _, _ := b.counters()
	if logins != 1 || opened != 1 {
		t.Fatalf("logins=%d opened=%d, want one reused session", logins, opened)
	}
}
