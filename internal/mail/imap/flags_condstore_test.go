package imap

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"mail/internal/domain"
)

// condStoreTestMessage is one message in the scripted CONDSTORE test server.
type condStoreTestMessage struct {
	uid    imap.UID
	flags  []imap.Flag
	modSeq uint64
}

// condStoreTestState is a minimal IMAP server backend that understands the
// CONDSTORE responses go-imap's test server does not implement: SELECT
// (CONDSTORE), HIGHESTMODSEQ and UID FETCH ... CHANGEDSINCE.
type condStoreTestState struct {
	mu                    sync.Mutex
	uidValidity           uint32
	uidNext               imap.UID
	highestModSeq         uint64
	msgs                  []*condStoreTestMessage
	noModSeq              bool
	rejectCondStoreSelect bool
	rejectChangedSince    bool
	failNextFetch         bool
	blockFetchStarted     chan struct{}
	blockFetchRelease     chan struct{}
	commands              []string
	selectCalls           int
	searchCalls           int
	fetchCalls            int
	changedFetchCalls     int
	statusCalls           int
}

func newCondStoreTestState(uidValidity uint32) *condStoreTestState {
	return &condStoreTestState{uidValidity: uidValidity, uidNext: 1}
}

func (s *condStoreTestState) nextModSeqLocked() uint64 {
	s.highestModSeq++
	return s.highestModSeq
}

func (s *condStoreTestState) addMessage(flags ...imap.Flag) imap.UID {
	s.mu.Lock()
	defer s.mu.Unlock()
	uid := s.uidNext
	s.uidNext++
	s.msgs = append(s.msgs, &condStoreTestMessage{
		uid:    uid,
		flags:  append([]imap.Flag(nil), flags...),
		modSeq: s.nextModSeqLocked(),
	})
	return uid
}

func (s *condStoreTestState) setFlags(uid imap.UID, flags ...imap.Flag) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, msg := range s.msgs {
		if msg.uid != uid {
			continue
		}
		msg.flags = append([]imap.Flag(nil), flags...)
		msg.modSeq = s.nextModSeqLocked()
		return true
	}
	return false
}

func (s *condStoreTestState) removeMessage(uid imap.UID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, msg := range s.msgs {
		if msg.uid != uid {
			continue
		}
		s.msgs = append(s.msgs[:i], s.msgs[i+1:]...)
		s.nextModSeqLocked()
		return true
	}
	return false
}

func (s *condStoreTestState) setUIDValidity(validity uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uidValidity = validity
}

func (s *condStoreTestState) setNoModSeq(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noModSeq = enabled
}

func (s *condStoreTestState) setRejectCondStoreSelect(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectCondStoreSelect = enabled
}

func (s *condStoreTestState) setRejectChangedSince(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectChangedSince = enabled
}

func (s *condStoreTestState) setFailNextFetch(enabled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failNextFetch = enabled
}

func (s *condStoreTestState) resetCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = nil
	s.selectCalls = 0
	s.searchCalls = 0
	s.fetchCalls = 0
	s.changedFetchCalls = 0
	s.statusCalls = 0
}

func (s *condStoreTestState) counts() (selects, searches, fetches, changedFetches int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.selectCalls, s.searchCalls, s.fetchCalls, s.changedFetchCalls
}

func (s *condStoreTestState) statusCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statusCalls
}

func (s *condStoreTestState) commandLog() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

func (s *condStoreTestState) recordCommandLocked(name string) {
	s.commands = append(s.commands, name)
	switch name {
	case "SELECT", "EXAMINE":
		s.selectCalls++
	case "UID SEARCH":
		s.searchCalls++
	case "UID FETCH":
		s.fetchCalls++
	case "STATUS":
		s.statusCalls++
	}
}

type condStoreTestServer struct {
	state *condStoreTestState
	ln    net.Listener
	mu    sync.Mutex
	conns map[net.Conn]bool
}

func startCondStoreTestServer(t *testing.T, state *condStoreTestState) *testIMAPServer {
	t.Helper()
	serverTLS, caCert := testTLSConfigs(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("listen condstore imap: %v", err)
	}
	s := &condStoreTestServer{state: state, ln: ln, conns: make(map[net.Conn]bool)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns[conn] = true
			s.mu.Unlock()
			go s.serve(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		for conn := range s.conns {
			_ = conn.Close()
		}
		s.mu.Unlock()
	})
	addr := ln.Addr().(*net.TCPAddr)
	return &testIMAPServer{host: "127.0.0.1", port: addr.Port, mode: "tls", ca: caCert}
}

func (s *condStoreTestServer) serve(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	fmt.Fprintf(w, "* OK [CAPABILITY %s] ready\r\n", s.state.capabilityLine())
	if err := w.Flush(); err != nil {
		return
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		tag, rest, ok := strings.Cut(line, " ")
		if !ok {
			fmt.Fprintf(w, "* BAD malformed command\r\n")
			_ = w.Flush()
			continue
		}
		if s.handleCommand(w, tag, rest) {
			_ = w.Flush()
			return
		}
		if err := w.Flush(); err != nil {
			return
		}
	}
}

func (s *condStoreTestState) capabilityLine() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.noModSeq {
		return "IMAP4rev1 UIDPLUS"
	}
	return "IMAP4rev1 UIDPLUS CONDSTORE"
}

func (state *condStoreTestState) handleCommandLocked(w *bufio.Writer, tag, rest string) (logOut bool) {
	upper := strings.ToUpper(rest)
	fields := strings.Fields(upper)
	kind := ""
	if len(fields) == 0 {
		kind = ""
	} else if fields[0] == "UID" && len(fields) > 1 {
		kind = "UID " + fields[1]
	} else {
		kind = fields[0]
	}
	if kind == "LOGOUT" {
		state.mu.Lock()
		state.commands = append(state.commands, "LOGOUT")
		state.mu.Unlock()
		fmt.Fprintf(w, "* BYE logging out\r\n%s OK LOGOUT completed\r\n", tag)
		return true
	}
	if kind == "CAPABILITY" {
		state.mu.Lock()
		state.commands = append(state.commands, "CAPABILITY")
		state.mu.Unlock()
		fmt.Fprintf(w, "* CAPABILITY %s\r\n%s OK CAPABILITY completed\r\n", state.capabilityLine(), tag)
		return false
	}
	if kind == "LOGIN" {
		state.mu.Lock()
		state.commands = append(state.commands, "LOGIN")
		state.mu.Unlock()
		fmt.Fprintf(w, "%s OK [CAPABILITY %s] logged in\r\n", tag, state.capabilityLine())
		return false
	}
	if kind == "NOOP" {
		state.mu.Lock()
		state.commands = append(state.commands, "NOOP")
		state.mu.Unlock()
		fmt.Fprintf(w, "%s OK NOOP completed\r\n", tag)
		return false
	}
	if kind == "SELECT" || kind == "EXAMINE" {
		state.mu.Lock()
		state.recordCommandLocked(kind)
		condStoreOption := strings.Contains(upper, "(CONDSTORE)")
		reject := state.rejectCondStoreSelect && condStoreOption
		state.mu.Unlock()
		if reject {
			fmt.Fprintf(w, "%s BAD Unknown command\r\n", tag)
			return false
		}
		state.mu.Lock()
		var msgs []*condStoreTestMessage
		for _, m := range state.msgs {
			cp := *m
			cp.flags = append([]imap.Flag(nil), m.flags...)
			msgs = append(msgs, &cp)
		}
		validity := state.uidValidity
		uidNext := state.uidNext
		highest := state.highestModSeq
		noModSeq := state.noModSeq
		rejectCondStoreSelect := state.rejectCondStoreSelect
		state.mu.Unlock()
		// A server that rejects the CONDSTORE select option exposes no
		// revision on the fallback plain SELECT.
		if rejectCondStoreSelect && !condStoreOption {
			highest = 0
		}
		fmt.Fprintf(w, "* %d EXISTS\r\n", len(msgs))
		fmt.Fprintf(w, "* OK [UIDVALIDITY %d] UIDs valid\r\n", validity)
		fmt.Fprintf(w, "* OK [UIDNEXT %d] Predicted next UID\r\n", uint32(uidNext))
		fmt.Fprintf(w, "* FLAGS (\\Seen \\Flagged \\Deleted \\Answered \\Draft)\r\n")
		fmt.Fprintf(w, "* OK [PERMANENTFLAGS (\\Seen \\Flagged \\Deleted \\Answered \\Draft \\*)] Permanent flags\r\n")
		if noModSeq {
			fmt.Fprintf(w, "* OK [NOMODSEQ] No mod sequence\r\n")
		} else if highest > 0 {
			fmt.Fprintf(w, "* OK [HIGHESTMODSEQ %d] Highest\r\n", highest)
		}
		fmt.Fprintf(w, "%s OK [READ-ONLY] completed\r\n", tag)
		return false
	}
	if kind == "STATUS" {
		state.mu.Lock()
		state.recordCommandLocked(kind)
		total := len(state.msgs)
		unseen := 0
		for _, m := range state.msgs {
			if !hasFlag(m.flags, imap.FlagSeen) {
				unseen++
			}
		}
		state.mu.Unlock()
		fmt.Fprintf(w, "* STATUS \"INBOX\" (MESSAGES %d UNSEEN %d)\r\n", total, unseen)
		fmt.Fprintf(w, "%s OK STATUS completed\r\n", tag)
		return false
	}
	if kind == "UID SEARCH" {
		state.mu.Lock()
		state.recordCommandLocked(kind)
		criteria := ""
		if len(rest) > len("UID SEARCH") {
			criteria = strings.ToUpper(strings.TrimSpace(rest[len("UID SEARCH"):]))
		}
		var uids []imap.UID
		for _, m := range state.msgs {
			if strings.Contains(criteria, "UNSEEN") && hasFlag(m.flags, imap.FlagSeen) {
				continue
			}
			if strings.Contains(criteria, "FLAGGED") && !hasFlag(m.flags, imap.FlagFlagged) {
				continue
			}
			uids = append(uids, m.uid)
		}
		state.mu.Unlock()
		var b strings.Builder
		b.WriteString("* SEARCH")
		for _, uid := range uids {
			fmt.Fprintf(&b, " %d", uint32(uid))
		}
		b.WriteString("\r\n")
		fmt.Fprintf(w, "%s%s OK SEARCH completed\r\n", b.String(), tag)
		return false
	}
	if kind == "UID FETCH" {
		state.mu.Lock()
		state.recordCommandLocked(kind)
		changedSince, changed := parseChangedSince(upper)
		if changed {
			state.changedFetchCalls++
		}
		if changed && state.rejectChangedSince {
			state.mu.Unlock()
			fmt.Fprintf(w, "%s BAD Unknown command\r\n", tag)
			return false
		}
		fail := state.failNextFetch
		if fail {
			state.failNextFetch = false
		}
		started := state.blockFetchStarted
		release := state.blockFetchRelease
		state.mu.Unlock()
		if started != nil {
			select {
			case started <- struct{}{}:
			default:
			}
		}
		if release != nil {
			<-release
		}
		if fail {
			fmt.Fprintf(w, "%s NO internal failure\r\n", tag)
			return false
		}
		upperRest := strings.ToUpper(rest[len("UID FETCH "):])
		space := strings.IndexByte(upperRest, ' ')
		if space < 0 {
			fmt.Fprintf(w, "%s BAD missing fetch items\r\n", tag)
			return false
		}
		setPart := upperRest[:space]
		itemPart := upperRest[space+1:]
		state.mu.Lock()
		msgs := append([]*condStoreTestMessage(nil), state.msgs...)
		validity := state.uidValidity
		_ = validity
		state.mu.Unlock()
		maxUID := imap.UID(0)
		if len(msgs) > 0 {
			maxUID = msgs[len(msgs)-1].uid
		}
		want := parseUIDSet(setPart, maxUID)
		for idx, m := range msgs {
			if !want[m.uid] {
				continue
			}
			if changed && m.modSeq <= changedSince {
				continue
			}
			flags := make([]string, 0, len(m.flags))
			for _, f := range m.flags {
				flags = append(flags, string(f))
			}
			line := fmt.Sprintf("* %d FETCH (UID %d FLAGS (%s)", idx+1, uint32(m.uid), strings.Join(flags, " "))
			if strings.Contains(itemPart, "MODSEQ") {
				line += fmt.Sprintf(" MODSEQ (%d)", m.modSeq)
			}
			fmt.Fprintf(w, "%s)\r\n", line)
		}
		fmt.Fprintf(w, "%s OK FETCH completed\r\n", tag)
		return false
	}
	state.mu.Lock()
	state.commands = append(state.commands, "UNKNOWN "+kind)
	state.mu.Unlock()
	fmt.Fprintf(w, "%s BAD Unknown command\r\n", tag)
	return false
}

func (s *condStoreTestServer) handleCommand(w *bufio.Writer, tag, rest string) bool {
	return s.state.handleCommandLocked(w, tag, rest)
}

func parseChangedSince(upper string) (uint64, bool) {
	i := strings.Index(upper, "CHANGEDSINCE")
	if i < 0 {
		return 0, false
	}
	tail := strings.TrimSpace(upper[i+len("CHANGEDSINCE"):])
	tail = strings.TrimLeft(tail, "( ")
	end := strings.IndexAny(tail, " )")
	if end >= 0 {
		tail = tail[:end]
	}
	v, err := strconv.ParseUint(tail, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseUIDSet(set string, maxUID imap.UID) map[imap.UID]bool {
	out := make(map[imap.UID]bool)
	for _, part := range strings.Split(set, ",") {
		startStr, stopStr, hasRange := strings.Cut(part, ":")
		start, ok := parseUIDToken(startStr, maxUID)
		if !ok {
			continue
		}
		if !hasRange {
			out[start] = true
			continue
		}
		stop, ok := parseUIDToken(stopStr, maxUID)
		if !ok || stop < start {
			continue
		}
		for uid := start; uid <= stop; uid++ {
			out[uid] = true
			if uid == ^imap.UID(0) {
				break
			}
		}
	}
	return out
}

func parseUIDToken(token string, maxUID imap.UID) (imap.UID, bool) {
	token = strings.TrimSpace(token)
	if token == "*" {
		if maxUID == 0 {
			return 0, false
		}
		return maxUID, true
	}
	v, err := strconv.ParseUint(token, 10, 32)
	if err != nil || v == 0 {
		return 0, false
	}
	return imap.UID(v), true
}

func condStoreConditional(t *testing.T, p domain.Provider) interface {
	FolderFlagSnapshotIfChanged(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error)
} {
	t.Helper()
	c, ok := p.(interface {
		FolderFlagSnapshotIfChanged(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error)
	})
	if !ok {
		t.Fatal("imap adapter does not implement conditional flag snapshot")
	}
	return c
}

func snapshotByProvider(snapshot domain.FolderFlagSnapshot) map[string]domain.MessageFlagState {
	out := make(map[string]domain.MessageFlagState, len(snapshot.Flags))
	for _, f := range snapshot.Flags {
		out[f.ProviderID] = f
	}
	return out
}

func TestFolderFlagSnapshotIfChangedCondStoreSkipsUnchangedAndFetchesDelta(t *testing.T) {
	state := newCondStoreTestState(801)
	uid1 := state.addMessage()
	uid2 := state.addMessage(imap.FlagSeen, imap.FlagFlagged)
	srv := startCondStoreTestServer(t, state)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	conditional := condStoreConditional(t, p)
	ctx := context.Background()

	state.resetCounts()
	snapshot, version, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", "", false)
	if err != nil || !changed || version == "" || len(snapshot.Flags) != 2 {
		t.Fatalf("initial snapshot = %+v version=%q changed=%v err=%v", snapshot, version, changed, err)
	}
	if !snapshot.CountsKnown || snapshot.TotalCount != 2 || snapshot.UnreadCount != 1 {
		t.Fatalf("initial counts = %+v", snapshot)
	}
	if !strings.HasPrefix(version, condStoreVersionPrefix) {
		t.Fatalf("version = %q, want CONDSTORE version", version)
	}
	_, searches, fetches, changedFetches := state.counts()
	if searches != 1 || fetches != 1 || changedFetches != 0 {
		t.Fatalf("initial commands selects/search/fetch/changed = %d/%d/%d/%d, %v", 1, searches, fetches, changedFetches, state.commandLog())
	}

	// Unchanged folder: only the SELECT/EXAMINE is sent.
	state.resetCounts()
	snapshot, version2, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version, false)
	if err != nil || changed || version2 != version || len(snapshot.Flags) != 0 {
		t.Fatalf("unchanged snapshot = %+v version=%q changed=%v err=%v", snapshot, version2, changed, err)
	}
	selects, searches, fetches, changedFetches := state.counts()
	if selects != 1 || searches != 0 || fetches != 0 || changedFetches != 0 {
		t.Fatalf("unchanged commands select/search/fetch/changed = %d/%d/%d/%d, %v", selects, searches, fetches, changedFetches, state.commandLog())
	}

	// Star-only change: one CHANGEDSINCE FETCH returns only that message.
	state.setFlags(uid1, imap.FlagFlagged)
	state.resetCounts()
	snapshot, version3, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version, false)
	if err != nil || !changed || version3 == version {
		t.Fatalf("star change snapshot=%+v version=%q changed=%v err=%v", snapshot, version3, changed, err)
	}
	selects, searches, fetches, changedFetches = state.counts()
	if selects != 1 || searches != 0 || fetches != 1 || changedFetches != 1 || state.statusCount() != 1 {
		t.Fatalf("star change commands select/search/fetch/changed/status = %d/%d/%d/%d/%d, %v", selects, searches, fetches, changedFetches, state.statusCount(), state.commandLog())
	}
	got := snapshotByProvider(snapshot)
	if len(got) != 1 {
		t.Fatalf("delta snapshot = %+v, want one changed message", snapshot.Flags)
	}
	star := got[encodeProviderID("INBOX", 801, uid1)]
	if !star.Unread || !star.Flagged {
		t.Fatalf("star change = %+v", star)
	}
	if !snapshot.CountsKnown || snapshot.TotalCount != 2 || snapshot.UnreadCount != 1 {
		t.Fatalf("delta snapshot counts = %+v", snapshot)
	}

	// Read-only change: also detected through CHANGEDSINCE.
	state.setFlags(uid2, imap.FlagSeen)
	state.resetCounts()
	snapshot, version4, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version3, false)
	if err != nil || !changed || version4 == version3 {
		t.Fatalf("read change snapshot=%+v version=%q changed=%v err=%v", snapshot, version4, changed, err)
	}
	got = snapshotByProvider(snapshot)
	read := got[encodeProviderID("INBOX", 801, uid2)]
	if read.Unread || read.Flagged {
		t.Fatalf("read change = %+v", read)
	}
	_, searches, fetches, changedFetches = state.counts()
	if searches != 0 || fetches != 1 || changedFetches != 1 || state.statusCount() != 1 {
		t.Fatalf("read change searches/fetch/changed/status = %d/%d/%d/%d, %v", searches, fetches, changedFetches, state.statusCount(), state.commandLog())
	}
	if !snapshot.CountsKnown || snapshot.TotalCount != 2 || snapshot.UnreadCount != 1 {
		t.Fatalf("read change counts = %+v", snapshot)
	}
}

func TestFolderFlagSnapshotIfChangedCondStoreForceInvalidVersionAndUIDValidity(t *testing.T) {
	state := newCondStoreTestState(802)
	uid1 := state.addMessage()
	_ = state.addMessage(imap.FlagSeen)
	srv := startCondStoreTestServer(t, state)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	conditional := condStoreConditional(t, p)
	ctx := context.Background()

	_, version, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", "", false)
	if err != nil || !changed {
		t.Fatalf("initial snapshot changed=%v err=%v", changed, err)
	}

	// A version from another folder must not skip this folder's changes.
	state.resetCounts()
	snapshot, otherVersion, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "Archive", version, false)
	if err != nil || !changed || otherVersion == version || len(snapshot.Flags) != 2 {
		t.Fatalf("folder switch changed=%v version=%q snap=%+v err=%v", changed, otherVersion, snapshot, err)
	}
	_, searches, fetches, changedFetches := state.counts()
	if searches != 1 || fetches != 1 || changedFetches != 0 {
		t.Fatalf("folder switch searches/fetches/changed = %d/%d/%d, %v", searches, fetches, changedFetches, state.commandLog())
	}

	// Force rescans even when the version matches.
	state.resetCounts()
	snapshot, forcedVersion, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version, true)
	if err != nil || !changed || forcedVersion != version || !snapshot.CountsKnown {
		t.Fatalf("forced snapshot changed=%v version=%q snap=%+v err=%v", changed, forcedVersion, snapshot, err)
	}
	_, searches, fetches, _ = state.counts()
	if searches != 1 || fetches != 1 {
		t.Fatalf("forced scan searches/fetches = %d/%d, want full scan %v", searches, fetches, state.commandLog())
	}

	// Missing or unparsable versions must not skip changes.
	for _, since := range []string{"", "garbage", "v1:legacyhash"} {
		state.resetCounts()
		_, _, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", since, false)
		if err != nil || !changed {
			t.Fatalf("since=%q changed=%v err=%v", since, changed, err)
		}
		_, searches, fetches, _ = state.counts()
		if searches != 1 || fetches != 1 {
			t.Fatalf("since=%q full scan searches/fetches = %d/%d, %v", since, searches, fetches, state.commandLog())
		}
	}

	// UIDVALIDITY changes invalidate the stored CONDSTORE revision.
	state.setUIDValidity(999)
	state.setFlags(uid1, imap.FlagFlagged)
	state.resetCounts()
	snapshot, nextVersion, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version, false)
	if err != nil || !changed || nextVersion == version || len(snapshot.Flags) != 2 {
		t.Fatalf("uidvalidity change changed=%v version=%q snap=%+v err=%v", changed, nextVersion, snapshot, err)
	}
	_, searches, fetches, changedFetches = state.counts()
	if searches != 1 || fetches != 1 || changedFetches != 0 {
		t.Fatalf("uidvalidity change searches/fetches/changed = %d/%d/%d, %v", searches, fetches, changedFetches, state.commandLog())
	}
}

func TestFolderFlagSnapshotIfChangedCondStoreFallsBackWithoutModSeq(t *testing.T) {
	state := newCondStoreTestState(803)
	uid1 := state.addMessage()
	uid2 := state.addMessage()
	state.setNoModSeq(true)
	srv := startCondStoreTestServer(t, state)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	conditional := condStoreConditional(t, p)
	ctx := context.Background()

	snapshot, version, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", "", false)
	if err != nil || !changed || len(snapshot.Flags) != 2 {
		t.Fatalf("nomodseq initial snapshot=%+v version=%q changed=%v err=%v", snapshot, version, changed, err)
	}
	if strings.HasPrefix(version, condStoreVersionPrefix) {
		t.Fatalf("nomodseq version = %q, want exact hash", version)
	}
	// Simulate equal-count unread swap: uid1 becomes read, uid2 unread. A weak
	// UNSEEN count would miss this; the exact fallback must detect it.
	state.setFlags(uid1, imap.FlagSeen)
	state.setFlags(uid2)
	state.resetCounts()
	snapshot, version2, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version, false)
	if err != nil || !changed || version2 == version {
		t.Fatalf("nomodseq swap snapshot=%+v version=%q changed=%v err=%v", snapshot, version2, changed, err)
	}
	got := snapshotByProvider(snapshot)
	if got[encodeProviderID("INBOX", 803, uid1)].Unread || !got[encodeProviderID("INBOX", 803, uid2)].Unread {
		t.Fatalf("nomodseq swap flags = %+v", got)
	}
	_, searches, fetches, _ := state.counts()
	if searches != 3 || fetches != 1 {
		t.Fatalf("nomodseq changed fallback searches/fetches = %d/%d, want 3/1 (two version SEARCH + full scan) %v", searches, fetches, state.commandLog())
	}
	state.resetCounts()
	_, version3, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version2, false)
	if err != nil || changed || version3 != version2 {
		t.Fatalf("nomodseq unchanged changed=%v version=%q err=%v", changed, version3, err)
	}
	_, searches, fetches, _ = state.counts()
	if searches != 2 || fetches != 0 {
		t.Fatalf("nomodseq unchanged searches/fetches = %d/%d, want 2/0 %v", searches, fetches, state.commandLog())
	}
}

func TestFolderFlagSnapshotIfChangedCondStoreExpungeOnlyAdvancesVersion(t *testing.T) {
	state := newCondStoreTestState(806)
	uid1 := state.addMessage()
	state.addMessage()
	srv := startCondStoreTestServer(t, state)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	conditional := condStoreConditional(t, p)
	ctx := context.Background()

	_, version, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", "", false)
	if err != nil || !changed || version == "" {
		t.Fatalf("initial snapshot changed=%v version=%q err=%v", changed, version, err)
	}
	if !state.removeMessage(uid1) {
		t.Fatal("failed to remove test message")
	}
	state.resetCounts()
	snapshot, nextVersion, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version, false)
	if err != nil || !changed || nextVersion == version || len(snapshot.Flags) != 0 {
		t.Fatalf("expunge-only snapshot=%+v changed=%v version=%q err=%v", snapshot, changed, nextVersion, err)
	}
	if !snapshot.CountsKnown || snapshot.TotalCount != 1 || snapshot.UnreadCount != 1 {
		t.Fatalf("expunge-only counts = %+v", snapshot)
	}
	_, searches, fetches, changedFetches := state.counts()
	if searches != 0 || fetches != 1 || changedFetches != 1 || state.statusCount() != 1 {
		t.Fatalf("expunge-only searches/fetches/changed/status = %d/%d/%d/%d, %v", searches, fetches, changedFetches, state.statusCount(), state.commandLog())
	}
	state.resetCounts()
	_, againVersion, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", nextVersion, false)
	if err != nil || changed || againVersion != nextVersion {
		t.Fatalf("post-expunge unchanged changed=%v version=%q err=%v", changed, againVersion, err)
	}
	_, searches, fetches, _ = state.counts()
	if searches != 0 || fetches != 0 {
		t.Fatalf("post-expunge unchanged searches/fetches = %d/%d, %v", searches, fetches, state.commandLog())
	}
}

func TestFolderFlagSnapshotIfChangedCondStoreRejectedSelectAndChangedSince(t *testing.T) {
	state := newCondStoreTestState(804)
	state.addMessage()
	state.addMessage(imap.FlagSeen)
	state.setRejectCondStoreSelect(true)
	srv := startCondStoreTestServer(t, state)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	conditional := condStoreConditional(t, p)
	ctx := context.Background()

	// The server advertises CONDSTORE but rejects SELECT (CONDSTORE); the
	// adapter retries SELECT and uses the exact fallback.
	snapshot, version, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", "", false)
	if err != nil || !changed || len(snapshot.Flags) != 2 {
		t.Fatalf("rejected select snapshot=%+v version=%q changed=%v err=%v", snapshot, version, changed, err)
	}
	if strings.HasPrefix(version, condStoreVersionPrefix) {
		t.Fatalf("version = %q, want exact hash when CONDSTORE select is unavailable", version)
	}
	// CONDSTORE select still rejects on later calls; unchanged exact hash only
	// costs the select retry and the two exact SEARCH commands.
	state.resetCounts()
	_, version2, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version, false)
	if err != nil || changed || version2 != version {
		t.Fatalf("rejected select unchanged changed=%v version=%q err=%v", changed, version2, err)
	}
	selects, searches, fetches, _ := state.counts()
	if selects != 2 || searches != 2 || fetches != 0 {
		t.Fatalf("rejected select commands select/search/fetch = %d/%d/%d, %v", selects, searches, fetches, state.commandLog())
	}

	state.setRejectCondStoreSelect(false)
	state.resetCounts()
	state.setRejectChangedSince(true)
	_, version3, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", "", false)
	if err != nil || !changed || version3 == "" {
		t.Fatalf("reject changedsince initial snapshot changed=%v version=%q err=%v", changed, version3, err)
	}
	state.setRejectChangedSince(true)
	state.setFlags(1, imap.FlagFlagged)
	state.resetCounts()
	snapshot, version4, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version3, false)
	if err != nil || !changed || version4 == version3 || len(snapshot.Flags) != 2 {
		t.Fatalf("reject changedsince delta snapshot=%+v version=%q changed=%v err=%v", snapshot, version4, changed, err)
	}
	_, searches, fetches, changedFetches := state.counts()
	if searches != 1 || fetches != 2 || changedFetches != 1 {
		t.Fatalf("reject changedsince searches/fetches/changed = %d/%d/%d, want fallback full scan %v", searches, fetches, changedFetches, state.commandLog())
	}
}

func TestFolderFlagSnapshotIfChangedCondStoreErrorsAndCancellation(t *testing.T) {
	state := newCondStoreTestState(805)
	state.addMessage()
	state.addMessage(imap.FlagSeen)
	srv := startCondStoreTestServer(t, state)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()
	conditional := condStoreConditional(t, p)
	ctx := context.Background()

	snapshot, version, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", "", false)
	if err != nil || !changed || version == "" || len(snapshot.Flags) != 2 {
		t.Fatalf("initial snapshot=%+v version=%q changed=%v err=%v", snapshot, version, changed, err)
	}

	// A failed CHANGEDSINCE request returns an error and no replacement
	// version so the caller keeps the old version and retries.
	state.setFlags(1, imap.FlagFlagged)
	state.setFailNextFetch(true)
	state.resetCounts()
	_, nextVersion, changed, err := conditional.FolderFlagSnapshotIfChanged(ctx, "INBOX", version, false)
	if err == nil || changed || nextVersion != "" {
		t.Fatalf("failed fetch changed=%v version=%q err=%v, want error and empty version", changed, nextVersion, err)
	}

	// A cancelled context aborts before any command reaches the server.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	state.resetCounts()
	_, nextVersion, changed, err = conditional.FolderFlagSnapshotIfChanged(cancelled, "INBOX", version, false)
	if !errors.Is(err, context.Canceled) || changed || nextVersion != "" {
		t.Fatalf("cancelled call changed=%v version=%q err=%v", changed, nextVersion, err)
	}
	_, searches, fetches, _ := state.counts()
	if searches != 0 || fetches != 0 {
		t.Fatalf("cancelled call issued searches/fetches = %d/%d", searches, fetches)
	}

	// A context timeout while CHANGEDSINCE FETCH is in flight must return and
	// must not report an unchanged version.
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	state.mu.Lock()
	state.blockFetchStarted = started
	state.blockFetchRelease = release
	state.mu.Unlock()
	defer close(release)
	timed, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	state.setFlags(2, imap.FlagFlagged)
	begin := time.Now()
	_, nextVersion, changed, err = conditional.FolderFlagSnapshotIfChanged(timed, "INBOX", version, false)
	if err == nil || changed || nextVersion != "" {
		t.Fatalf("timeout call changed=%v version=%q err=%v", changed, nextVersion, err)
	}
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Fatalf("timeout error = %v, want context deadline/canceled", err)
	}
	if elapsed := time.Since(begin); elapsed > 3*time.Second {
		t.Fatalf("timeout took %v", elapsed)
	}
}
