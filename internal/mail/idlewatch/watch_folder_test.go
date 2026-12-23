package idlewatch

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
)

// fakeIMAP is a scripted single-mailbox IMAP server. Flags push updates are
// delivered by the test through push(), while mailbox state changes are made
// with the set* helpers and only become visible to probes.
type fakeIMAP struct {
	t         *testing.T
	ln        net.Listener
	condstore bool

	mu              sync.Mutex
	conn            net.Conn
	connections     int
	commands        []string
	idleTag         string
	numMessages     uint32
	unseen          uint32
	uidNext         uint32
	uidValidity     uint32
	highestModSeq   uint64
	rejectCondStore bool
	statusFail      bool
	selectFail      bool

	idled chan struct{}
}

func newFakeIMAP(t *testing.T, condstore bool) (*fakeIMAP, *tls.Config) {
	t.Helper()
	serverTLS := testTLS(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &fakeIMAP{
		t: t, ln: ln, condstore: condstore,
		numMessages: 1, unseen: 0, uidNext: 10, uidValidity: 700, highestModSeq: 10,
		idled: make(chan struct{}, 16),
	}
	pool := x509.NewCertPool()
	cert, err := x509.ParseCertificate(serverTLS.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	pool.AddCert(cert)
	clientTLS := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: "127.0.0.1"}
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		if s.conn != nil {
			_ = s.conn.Close()
		}
		s.mu.Unlock()
	})
	go s.serve()
	return s, clientTLS
}

func (s *fakeIMAP) port() int {
	return s.ln.Addr().(*net.TCPAddr).Port
}

func (s *fakeIMAP) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.connections++
		s.conn = conn
		s.mu.Unlock()
		go s.serveConn(conn)
	}
}

func (s *fakeIMAP) write(raw string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		_, _ = s.conn.Write([]byte(raw))
	}
}

func (s *fakeIMAP) record(rest string) {
	s.mu.Lock()
	s.commands = append(s.commands, rest)
	s.mu.Unlock()
}

func (s *fakeIMAP) serveConn(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		if s.conn == conn {
			s.conn = nil
		}
		s.mu.Unlock()
	}()
	s.write("* OK fake IMAP ready\r\n")
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.EqualFold(line, "DONE") {
			s.mu.Lock()
			tag := s.idleTag
			s.idleTag = ""
			s.mu.Unlock()
			if tag != "" {
				s.write(tag + " OK idle done\r\n")
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		tag, cmd := fields[0], strings.ToUpper(fields[1])
		rest := strings.TrimSpace(strings.TrimPrefix(line, tag))
		s.record(rest)
		switch cmd {
		case "CAPABILITY":
			caps := "IMAP4rev1 IDLE"
			if s.condstore {
				caps += " CONDSTORE"
			}
			s.write("* CAPABILITY " + caps + "\r\n" + tag + " OK capability\r\n")
		case "LOGIN":
			s.write(tag + " OK logged in\r\n")
		case "EXAMINE", "SELECT":
			withCondStore := strings.Contains(strings.ToUpper(line), "CONDSTORE")
			s.mu.Lock()
			rejected := withCondStore && (!s.condstore || s.rejectCondStore || s.selectFail)
			if !withCondStore && s.selectFail {
				rejected = true
			}
			s.mu.Unlock()
			if rejected {
				s.write(tag + " NO select rejected\r\n")
				continue
			}
			s.write(s.selectResponse(tag, withCondStore))
		case "STATUS":
			mailbox := unquoteMailbox(fields[2])
			s.mu.Lock()
			fail := s.statusFail
			resp := fmt.Sprintf("* STATUS %s (MESSAGES %d UNSEEN %d UIDNEXT %d UIDVALIDITY %d)\r\n",
				mailbox, s.numMessages, s.unseen, s.uidNext, s.uidValidity)
			s.mu.Unlock()
			if fail {
				s.write(tag + " NO status failed\r\n")
				continue
			}
			s.write(resp + tag + " OK status\r\n")
		case "IDLE":
			s.mu.Lock()
			s.idleTag = tag
			s.mu.Unlock()
			s.write("+ idling\r\n")
			select {
			case s.idled <- struct{}{}:
			default:
			}
		case "LOGOUT":
			s.write("* BYE bye\r\n" + tag + " OK logout\r\n")
			return
		default:
			s.write(tag + " OK\r\n")
		}
	}
}

func (s *fakeIMAP) selectResponse(tag string, withCondStore bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "* %d EXISTS\r\n", s.numMessages)
	fmt.Fprintf(&b, "* OK [UIDVALIDITY %d] ok\r\n", s.uidValidity)
	fmt.Fprintf(&b, "* OK [UIDNEXT %d] ok\r\n", s.uidNext)
	if withCondStore {
		fmt.Fprintf(&b, "* OK [HIGHESTMODSEQ %d] ok\r\n", s.highestModSeq)
	}
	fmt.Fprintf(&b, "%s OK [READ-ONLY] selected\r\n", tag)
	return b.String()
}

func unquoteMailbox(raw string) string {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		if u, err := strconv.Unquote(raw); err == nil {
			return u
		}
		return strings.Trim(raw, `"`)
	}
	return raw
}

func (s *fakeIMAP) push(raw string) { s.write(raw) }

func (s *fakeIMAP) setHighestModSeq(v uint64) {
	s.mu.Lock()
	s.highestModSeq = v
	s.mu.Unlock()
}

func (s *fakeIMAP) setUnseen(v uint32) {
	s.mu.Lock()
	s.unseen = v
	s.mu.Unlock()
}

func (s *fakeIMAP) setNumMessages(v uint32) {
	s.mu.Lock()
	s.numMessages = v
	s.mu.Unlock()
}

func (s *fakeIMAP) setStatusFail(v bool) {
	s.mu.Lock()
	s.statusFail = v
	s.mu.Unlock()
}

func (s *fakeIMAP) setSelectFail(v bool) {
	s.mu.Lock()
	s.selectFail = v
	s.mu.Unlock()
}

func (s *fakeIMAP) setRejectCondStore(v bool) {
	s.mu.Lock()
	s.rejectCondStore = v
	s.mu.Unlock()
}

func (s *fakeIMAP) commandCount(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.commands {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (s *fakeIMAP) exactCommandCount(cmd string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.commands {
		if c == cmd {
			n++
		}
	}
	return n
}

func (s *fakeIMAP) connectionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connections
}

func startFolderWatch(t *testing.T, srv *fakeIMAP, clientTLS *tls.Config, target Target) (context.CancelFunc, <-chan error, chan time.Time) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	notified := make(chan time.Time, 32)
	done := make(chan error, 1)
	go func() {
		done <- WatchFolder(ctx, Config{
			Host: "127.0.0.1", Port: srv.port(), TLSMode: "tls",
			Username: "alice@example.org", Password: "secret", TLSConfig: clientTLS,
		}, target, func() { notified <- time.Now() })
	}()
	t.Cleanup(cancel)
	return cancel, done, notified
}

func waitIdled(t *testing.T, srv *fakeIMAP) {
	t.Helper()
	select {
	case <-srv.idled:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher did not enter IDLE")
	}
}

func waitNotify(t *testing.T, notified <-chan time.Time) {
	t.Helper()
	select {
	case <-notified:
	case <-time.After(2 * time.Second):
		t.Fatal("expected notification did not arrive")
	}
}

func assertNoNotify(t *testing.T, notified <-chan time.Time, dur time.Duration) {
	t.Helper()
	timer := time.NewTimer(dur)
	defer timer.Stop()
	select {
	case <-notified:
		t.Fatal("unexpected notification")
	case <-timer.C:
	}
}

func assertCanceledExit(t *testing.T, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("WatchFolder returned %v after cancel, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WatchFolder did not stop after cancel")
	}
}

func TestWatchFolderProbeDetectsCondStoreChange(t *testing.T) {
	srv, clientTLS := newFakeIMAP(t, true)
	cancel, done, notified := startFolderWatch(t, srv, clientTLS, Target{Folder: "Archive", ProbeEvery: 40 * time.Millisecond})
	waitIdled(t, srv)
	if got := srv.commandCount(`EXAMINE "Archive" (CONDSTORE)`); got < 1 {
		t.Fatalf("initial select must use CONDSTORE, commands=%d", got)
	}
	srv.setHighestModSeq(42)
	waitNotify(t, notified)
	deadline := time.Now().Add(2 * time.Second)
	for srv.commandCount(`EXAMINE "Archive" (CONDSTORE)`) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := srv.commandCount(`EXAMINE "Archive" (CONDSTORE)`); got < 3 {
		t.Fatalf("expected repeated probes on the same connection, got %d selects", got)
	}
	assertNoNotify(t, notified, 250*time.Millisecond)
	if got := srv.commandCount("FETCH"); got != 0 {
		t.Fatalf("probe must not send FETCH, got %d", got)
	}
	if got := srv.connectionCount(); got != 1 {
		t.Fatalf("probe must reuse the connection, got %d connections", got)
	}
	assertCanceledExit(t, cancel, done)
}

func TestWatchFolderProbeDeduplicatesPush(t *testing.T) {
	srv, clientTLS := newFakeIMAP(t, true)
	cancel, done, notified := startFolderWatch(t, srv, clientTLS, Target{Folder: "INBOX", ProbeEvery: 250 * time.Millisecond})
	waitIdled(t, srv)
	// The same change is announced both by a unilateral FETCH and by the
	// mailbox version read by the next probe; only one notify is allowed.
	srv.setHighestModSeq(55)
	srv.push("* 1 FETCH (FLAGS (\\Seen))\r\n")
	waitNotify(t, notified)
	assertNoNotify(t, notified, 600*time.Millisecond)
	if got := srv.commandCount("EXAMINE INBOX (CONDSTORE)"); got < 3 {
		t.Fatalf("expected probe to run after push, got %d selects", got)
	}
	if got := srv.connectionCount(); got != 1 {
		t.Fatalf("push and probe must share one connection, got %d", got)
	}
	assertCanceledExit(t, cancel, done)
}

func TestWatchFolderProbeUsesStatusWithoutCondStore(t *testing.T) {
	srv, clientTLS := newFakeIMAP(t, false)
	cancel, done, notified := startFolderWatch(t, srv, clientTLS, Target{Folder: "", ProbeEvery: 40 * time.Millisecond})
	waitIdled(t, srv)
	if srv.commandCount("STATUS INBOX") < 1 {
		t.Fatal("baseline STATUS was not sent for a non-CONDSTORE server")
	}
	if got := srv.commandCount("EXAMINE INBOX (CONDSTORE)"); got != 0 {
		t.Fatalf("CONDSTORE select must not be sent when unsupported, got %d", got)
	}
	srv.setUnseen(3)
	waitNotify(t, notified)
	deadline := time.Now().Add(2 * time.Second)
	for srv.commandCount("STATUS INBOX") < 4 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	assertNoNotify(t, notified, 250*time.Millisecond)
	if got := srv.commandCount("FETCH"); got != 0 {
		t.Fatalf("STATUS probe must not send FETCH, got %d", got)
	}
	if got := srv.connectionCount(); got != 1 {
		t.Fatalf("STATUS probe must reuse the connection, got %d connections", got)
	}
	assertCanceledExit(t, cancel, done)
}

func TestWatchFolderCondStoreRejectedFallsBack(t *testing.T) {
	srv, clientTLS := newFakeIMAP(t, true)
	srv.setRejectCondStore(true)
	cancel, done, notified := startFolderWatch(t, srv, clientTLS, Target{Folder: "Archive", ProbeEvery: 40 * time.Millisecond})
	waitIdled(t, srv)
	if srv.commandCount(`EXAMINE "Archive" (CONDSTORE)`) != 1 {
		t.Fatal("expected one rejected CONDSTORE select before fallback")
	}
	if srv.exactCommandCount(`EXAMINE "Archive"`) < 1 {
		t.Fatal("plain read-only SELECT fallback was not sent")
	}
	if srv.commandCount(`STATUS "Archive"`) < 1 {
		t.Fatal("fallback must establish a STATUS baseline")
	}
	srv.setNumMessages(2)
	waitNotify(t, notified)
	assertNoNotify(t, notified, 250*time.Millisecond)
	if got := srv.connectionCount(); got != 1 {
		t.Fatalf("fallback probe must reuse the connection, got %d connections", got)
	}
	assertCanceledExit(t, cancel, done)
}

func TestWatchFolderProbeErrorsAreNormalized(t *testing.T) {
	t.Run("status", func(t *testing.T) {
		srv, clientTLS := newFakeIMAP(t, false)
		_, done, _ := startFolderWatch(t, srv, clientTLS, Target{Folder: "INBOX", ProbeEvery: 40 * time.Millisecond})
		waitIdled(t, srv)
		srv.setStatusFail(true)
		select {
		case err := <-done:
			if !errors.Is(err, domain.ErrUnavailable) {
				t.Fatalf("STATUS probe error = %v, want ErrUnavailable", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("watch did not return after STATUS probe error")
		}
	})
	t.Run("select", func(t *testing.T) {
		srv, clientTLS := newFakeIMAP(t, true)
		_, done, _ := startFolderWatch(t, srv, clientTLS, Target{Folder: "INBOX", ProbeEvery: 40 * time.Millisecond})
		waitIdled(t, srv)
		srv.setSelectFail(true)
		select {
		case err := <-done:
			if !errors.Is(err, domain.ErrUnavailable) {
				t.Fatalf("SELECT probe error = %v, want ErrUnavailable", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("watch did not return after SELECT probe error")
		}
	})
}

func TestWatchFolderCancelWhileProbing(t *testing.T) {
	srv, clientTLS := newFakeIMAP(t, false)
	cancel, done, notified := startFolderWatch(t, srv, clientTLS, Target{Folder: "INBOX", ProbeEvery: 30 * time.Millisecond})
	waitIdled(t, srv)
	time.Sleep(100 * time.Millisecond)
	select {
	case <-notified:
		t.Fatal("no-change probes must not notify")
	default:
	}
	assertCanceledExit(t, cancel, done)
}
