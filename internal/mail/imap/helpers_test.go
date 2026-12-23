package imap

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime"
	"net"
	netmail "net/mail"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"mail/internal/domain"
)

func testTLSConfigs(t *testing.T) (*tls.Config, *x509.Certificate) {
	t.Helper()
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ca key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "mail test ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca cert: %v", err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	serverCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{leafDER, caDER},
			PrivateKey:  leafKey,
		}},
	}
	return serverCfg, caCert
}

func testClientTLS(certs ...*x509.Certificate) *tls.Config {
	pool := x509.NewCertPool()
	for _, cert := range certs {
		if cert != nil {
			pool.AddCert(cert)
		}
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
}

// ---------------------------------------------------------------------------
// In-memory IMAP test server
// ---------------------------------------------------------------------------

type testIMAPBackend struct {
	mu      sync.Mutex
	user    string
	pass    string
	caps    imap.CapSet
	boxes   map[string]*testMailbox
	boxList []string

	loginAttempts  int
	sessionsOpened int
	sessionsClosed int
	expungeCalls   int
	copyCalls      int
	moveCalls      int
	failStatus     map[string]bool
	eventLog       []string
	searchCalls    int
	fetchCalls     int

	blockFetchStarted chan struct{}
	blockFetchRelease chan struct{}
}

type testMailbox struct {
	name        string
	delim       rune
	attrs       []imap.MailboxAttr
	uidValidity uint32
	uidNext     imap.UID
	msgs        []*testIMAPMessage
}

type testIMAPMessage struct {
	uid          imap.UID
	flags        []imap.Flag
	internalDate time.Time
	raw          []byte
	envelope     *imap.Envelope
	bodyStruct   imap.BodyStructure
}

type testAddr struct {
	Name  string
	Email string
}

type testMsgSpec struct {
	Subject       string
	FromName      string
	FromEmail     string
	To            []testAddr
	Cc            []testAddr
	ReplyTo       string
	ListIDHeader  string
	Date          time.Time
	InternalDate  time.Time
	Flags         []imap.Flag
	Raw           []byte
	BodyText      string
	HasAttachment bool
}

func newTestIMAPBackend() *testIMAPBackend {
	return &testIMAPBackend{
		user:       "alice@example.org",
		pass:       "imap-secret",
		boxes:      make(map[string]*testMailbox),
		failStatus: make(map[string]bool),
	}
}

func (b *testIMAPBackend) addMailbox(name string, uidValidity uint32, attrs ...imap.MailboxAttr) *testMailbox {
	b.mu.Lock()
	defer b.mu.Unlock()
	box := &testMailbox{
		name:        name,
		delim:       '/',
		attrs:       append([]imap.MailboxAttr(nil), attrs...),
		uidValidity: uidValidity,
		uidNext:     1,
	}
	b.boxes[name] = box
	b.boxList = append(b.boxList, name)
	return box
}

func splitEmail(email string) (string, string) {
	email = strings.TrimSpace(email)
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return email, ""
	}
	return email[:at], email[at+1:]
}

func imapAddrs(list []testAddr) []imap.Address {
	if len(list) == 0 {
		return nil
	}
	out := make([]imap.Address, 0, len(list))
	for _, a := range list {
		mb, host := splitEmail(a.Email)
		out = append(out, imap.Address{Name: a.Name, Mailbox: mb, Host: host})
	}
	return out
}

func formatTestAddrs(list []testAddr) string {
	parts := make([]string, 0, len(list))
	for _, a := range list {
		if a.Name != "" {
			parts = append(parts, fmt.Sprintf("%s <%s>", a.Name, a.Email))
		} else {
			parts = append(parts, a.Email)
		}
	}
	return strings.Join(parts, ", ")
}

func buildTestRaw(spec testMsgSpec) []byte {
	var sb strings.Builder
	if spec.FromEmail != "" {
		if spec.FromName != "" {
			fmt.Fprintf(&sb, "From: %s <%s>\r\n", spec.FromName, spec.FromEmail)
		} else {
			fmt.Fprintf(&sb, "From: %s\r\n", spec.FromEmail)
		}
	}
	if len(spec.To) > 0 {
		fmt.Fprintf(&sb, "To: %s\r\n", formatTestAddrs(spec.To))
	}
	if len(spec.Cc) > 0 {
		fmt.Fprintf(&sb, "Cc: %s\r\n", formatTestAddrs(spec.Cc))
	}
	if spec.ReplyTo != "" {
		fmt.Fprintf(&sb, "Reply-To: %s\r\n", spec.ReplyTo)
	}
	if spec.Subject != "" {
		if isASCII(spec.Subject) {
			fmt.Fprintf(&sb, "Subject: %s\r\n", spec.Subject)
		} else {
			fmt.Fprintf(&sb, "Subject: %s\r\n", mime.BEncoding.Encode("utf-8", spec.Subject))
		}
	}
	if spec.ListIDHeader != "" {
		fmt.Fprintf(&sb, "List-ID: %s\r\n", spec.ListIDHeader)
	}
	date := spec.Date
	if date.IsZero() {
		date = time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	}
	fmt.Fprintf(&sb, "Date: %s\r\n", date.Format(time.RFC1123Z))
	fmt.Fprintf(&sb, "Message-ID: <test-%d@example.org>\r\n", date.UnixNano())
	sb.WriteString("MIME-Version: 1.0\r\n")
	sb.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	sb.WriteString("\r\n")
	body := spec.BodyText
	if body == "" {
		body = "hello body"
	}
	sb.WriteString(body)
	sb.WriteString("\r\n")
	return []byte(sb.String())
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func defaultTestBodyStructure(bodyLen int) imap.BodyStructure {
	return &imap.BodyStructureSinglePart{
		Type:     "text",
		Subtype:  "plain",
		Params:   map[string]string{"charset": "utf-8"},
		Encoding: "7bit",
		Size:     uint32(bodyLen),
		Text:     &imap.BodyStructureText{NumLines: 1},
		Extended: &imap.BodyStructureSinglePartExt{},
	}
}

func attachmentTestBodyStructure(bodyLen int) imap.BodyStructure {
	return &imap.BodyStructureMultiPart{
		Subtype: "mixed",
		Children: []imap.BodyStructure{
			defaultTestBodyStructure(bodyLen),
			&imap.BodyStructureSinglePart{
				Type:     "application",
				Subtype:  "pdf",
				Params:   map[string]string{"name": "report.pdf"},
				Encoding: "base64",
				Size:     1024,
				Extended: &imap.BodyStructureSinglePartExt{
					Disposition: &imap.BodyStructureDisposition{
						Value:  "attachment",
						Params: map[string]string{"filename": "report.pdf"},
					},
				},
			},
		},
		Extended: &imap.BodyStructureMultiPartExt{},
	}
}

func (b *testIMAPBackend) addMessage(folder string, spec testMsgSpec) imap.UID {
	b.mu.Lock()
	defer b.mu.Unlock()
	box, ok := b.boxes[folder]
	if !ok {
		panic("missing test mailbox " + folder)
	}
	uid := box.uidNext
	box.uidNext++
	raw := append([]byte(nil), spec.Raw...)
	if len(raw) == 0 {
		raw = buildTestRaw(spec)
	}
	date := spec.Date
	if date.IsZero() {
		date = time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	}
	internal := spec.InternalDate
	if internal.IsZero() {
		internal = date
	}
	env := &imap.Envelope{
		Date:    date,
		Subject: spec.Subject,
		From:    imapAddrs([]testAddr{{Name: spec.FromName, Email: spec.FromEmail}}),
		To:      imapAddrs(spec.To),
		Cc:      imapAddrs(spec.Cc),
	}
	if spec.FromEmail == "" {
		env.From = nil
	}
	if spec.ReplyTo != "" {
		rt := testAddr{Email: spec.ReplyTo}
		if addr, err := netmail.ParseAddress(spec.ReplyTo); err == nil {
			rt.Name = addr.Name
			rt.Email = addr.Address
		}
		env.ReplyTo = imapAddrs([]testAddr{rt})
	}
	bs := defaultTestBodyStructure(len(spec.BodyText))
	if spec.HasAttachment {
		bs = attachmentTestBodyStructure(len(spec.BodyText))
	}
	msg := &testIMAPMessage{
		uid:          uid,
		flags:        append([]imap.Flag(nil), spec.Flags...),
		internalDate: internal,
		raw:          raw,
		envelope:     env,
		bodyStruct:   bs,
	}
	box.msgs = append(box.msgs, msg)
	return uid
}

func (b *testIMAPBackend) addBulkMessages(folder string, count int) {
	if count <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	box, ok := b.boxes[folder]
	if !ok {
		panic("missing test mailbox " + folder)
	}
	base := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	raw := []byte("From: bulk@example.org\r\nSubject: bulk\r\n\r\nbody")
	bs := defaultTestBodyStructure(len(raw))
	for i := 0; i < count; i++ {
		uid := box.uidNext
		box.uidNext++
		box.msgs = append(box.msgs, &testIMAPMessage{
			uid:          uid,
			internalDate: base,
			raw:          raw,
			envelope:     &imap.Envelope{Subject: "bulk"},
			bodyStruct:   bs,
		})
	}
}

func (b *testIMAPBackend) setUIDValidity(folder string, validity uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.boxes[folder].uidValidity = validity
}

func (b *testIMAPBackend) setUIDNext(folder string, next imap.UID) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.boxes[folder].uidNext = next
}

func (b *testIMAPBackend) flagsOf(folder string, uid imap.UID) []imap.Flag {
	b.mu.Lock()
	defer b.mu.Unlock()
	box := b.boxes[folder]
	for _, m := range box.msgs {
		if m.uid == uid {
			return append([]imap.Flag(nil), m.flags...)
		}
	}
	return nil
}

func (b *testIMAPBackend) messageExists(folder string, uid imap.UID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	box := b.boxes[folder]
	if box == nil {
		return false
	}
	for _, m := range box.msgs {
		if m.uid == uid {
			return true
		}
	}
	return false
}

func (b *testIMAPBackend) mailboxMessages(folder string) []*testIMAPMessage {
	b.mu.Lock()
	defer b.mu.Unlock()
	box := b.boxes[folder]
	if box == nil {
		return nil
	}
	out := make([]*testIMAPMessage, len(box.msgs))
	copy(out, box.msgs)
	return out
}

func (b *testIMAPBackend) counters() (logins, opened, closed, expunges, copies, moves int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.loginAttempts, b.sessionsOpened, b.sessionsClosed, b.expungeCalls, b.copyCalls, b.moveCalls
}

func (b *testIMAPBackend) commandCounts() (search, fetch int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.searchCalls, b.fetchCalls
}

type testIMAPServer struct {
	backend *testIMAPBackend
	srv     *imapserver.Server
	host    string
	port    int
	mode    string
	ca      *x509.Certificate
}

func startTestIMAPServer(t *testing.T, b *testIMAPBackend, mode string, move bool) *testIMAPServer {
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
			return &testIMAPSession{backend: b}, &imapserver.GreetingData{}, nil
		},
		Caps: caps,
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen imap: %v", err)
	}
	if mode == "starttls" {
		options.TLSConfig = serverTLS
	} else if mode == "tls" {
		ln = tls.NewListener(ln, serverTLS)
	}
	srv := imapserver.New(options)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	addr := ln.Addr().(*net.TCPAddr)
	return &testIMAPServer{backend: b, srv: srv, host: "127.0.0.1", port: addr.Port, mode: mode, ca: caCert}
}

type testIMAPSession struct {
	backend  *testIMAPBackend
	selected string
}

func (s *testIMAPSession) Close() error {
	s.backend.mu.Lock()
	s.backend.sessionsClosed++
	s.backend.mu.Unlock()
	return nil
}

func (s *testIMAPSession) Login(username, password string) error {
	s.backend.mu.Lock()
	s.backend.loginAttempts++
	s.backend.mu.Unlock()
	if username != s.backend.user || password != s.backend.pass {
		return imapserver.ErrAuthFailed
	}
	return nil
}

func (s *testIMAPSession) Select(mailbox string, options *imap.SelectOptions) (*imap.SelectData, error) {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	box, ok := s.backend.boxes[mailbox]
	if !ok {
		return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Mailbox does not exist"}
	}
	s.selected = mailbox
	unseen := 0
	for _, m := range box.msgs {
		if !hasFlag(m.flags, imap.FlagSeen) {
			unseen++
		}
	}
	_ = unseen
	return &imap.SelectData{
		Flags:          []imap.Flag{imap.FlagSeen, imap.FlagFlagged, imap.FlagDeleted, imap.FlagAnswered, imap.FlagDraft},
		PermanentFlags: []imap.Flag{imap.FlagSeen, imap.FlagFlagged, imap.FlagDeleted, imap.FlagAnswered, imap.FlagDraft},
		NumMessages:    uint32(len(box.msgs)),
		UIDValidity:    box.uidValidity,
		UIDNext:        box.uidNext,
		ReadOnly:       options != nil && options.ReadOnly,
	}, nil
}

func (s *testIMAPSession) Create(string, *imap.CreateOptions) error {
	return &imap.Error{Type: imap.StatusResponseTypeBad, Text: "unsupported"}
}
func (s *testIMAPSession) Delete(string) error {
	return &imap.Error{Type: imap.StatusResponseTypeBad, Text: "unsupported"}
}
func (s *testIMAPSession) Rename(string, string, *imap.RenameOptions) error {
	return &imap.Error{Type: imap.StatusResponseTypeBad, Text: "unsupported"}
}
func (s *testIMAPSession) Subscribe(string) error {
	return &imap.Error{Type: imap.StatusResponseTypeBad, Text: "unsupported"}
}
func (s *testIMAPSession) Unsubscribe(string) error {
	return &imap.Error{Type: imap.StatusResponseTypeBad, Text: "unsupported"}
}

func (s *testIMAPSession) List(w *imapserver.ListWriter, ref string, patterns []string, options *imap.ListOptions) error {
	s.backend.mu.Lock()
	var boxes []*testMailbox
	for _, name := range s.backend.boxList {
		boxes = append(boxes, s.backend.boxes[name])
	}
	s.backend.mu.Unlock()
	for _, box := range boxes {
		match := len(patterns) == 0
		for _, pattern := range patterns {
			if imapserver.MatchList(box.name, box.delim, ref, pattern) {
				match = true
				break
			}
		}
		if !match {
			continue
		}
		data := &imap.ListData{
			Attrs:   append([]imap.MailboxAttr(nil), box.attrs...),
			Delim:   box.delim,
			Mailbox: box.name,
		}
		if err := w.WriteList(data); err != nil {
			return err
		}
	}
	return nil
}

func (s *testIMAPSession) Status(mailbox string, options *imap.StatusOptions) (*imap.StatusData, error) {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	if s.backend.failStatus[mailbox] {
		return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Text: "status unavailable"}
	}
	box, ok := s.backend.boxes[mailbox]
	if !ok {
		return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Mailbox does not exist"}
	}
	num := uint32(len(box.msgs))
	unseen := uint32(0)
	for _, m := range box.msgs {
		if !hasFlag(m.flags, imap.FlagSeen) {
			unseen++
		}
	}
	return &imap.StatusData{
		Mailbox:     mailbox,
		NumMessages: &num,
		NumUnseen:   &unseen,
		UIDNext:     box.uidNext,
		UIDValidity: box.uidValidity,
	}, nil
}

func (s *testIMAPSession) Append(mailbox string, r imap.LiteralReader, options *imap.AppendOptions) (*imap.AppendData, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	box, ok := s.backend.boxes[mailbox]
	if !ok {
		return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeTryCreate, Text: "Mailbox does not exist"}
	}
	uid := box.uidNext
	box.uidNext++
	msg := &testIMAPMessage{
		uid:          uid,
		flags:        append([]imap.Flag(nil), options.Flags...),
		internalDate: options.Time,
		raw:          append([]byte(nil), raw...),
		envelope:     &imap.Envelope{},
		bodyStruct:   defaultTestBodyStructure(len(raw)),
	}
	if msg.internalDate.IsZero() {
		msg.internalDate = time.Now().UTC()
	}
	box.msgs = append(box.msgs, msg)
	return &imap.AppendData{UIDValidity: box.uidValidity, UID: uid}, nil
}

func (s *testIMAPSession) Poll(*imapserver.UpdateWriter, bool) error { return nil }
func (s *testIMAPSession) Idle(*imapserver.UpdateWriter, <-chan struct{}) error {
	return nil
}
func (s *testIMAPSession) Unselect() error {
	s.selected = ""
	return nil
}
func (s *testIMAPSession) Expunge(w *imapserver.ExpungeWriter, uids *imap.UIDSet) error {
	s.backend.mu.Lock()
	s.backend.expungeCalls++
	s.backend.mu.Unlock()
	return nil
}

func hasFlag(flags []imap.Flag, want imap.Flag) bool {
	for _, f := range flags {
		if strings.EqualFold(string(f), string(want)) {
			return true
		}
	}
	return false
}

func uidSetContains(set imap.UIDSet, uid imap.UID) bool {
	for _, r := range set {
		if uid >= r.Start && (r.Stop == 0 || uid <= r.Stop) {
			return true
		}
	}
	return false
}

func seqSetContains(set imap.SeqSet, num uint32) bool {
	for _, r := range set {
		if num >= r.Start && (r.Stop == 0 || num <= r.Stop) {
			return true
		}
	}
	return false
}

func numSetContains(set imap.NumSet, seq uint32, uid imap.UID) bool {
	switch v := set.(type) {
	case imap.UIDSet:
		return uidSetContains(v, uid)
	case imap.SeqSet:
		return seqSetContains(v, seq)
	}
	return false
}

func rawParts(msg *testIMAPMessage) (netmail.Header, string) {
	parsed, err := netmail.ReadMessage(bytes.NewReader(msg.raw))
	if err != nil {
		return netmail.Header{}, string(msg.raw)
	}
	body, _ := io.ReadAll(parsed.Body)
	return parsed.Header, string(body)
}

func (s *testIMAPSession) Search(kind imapserver.NumKind, criteria *imap.SearchCriteria, options *imap.SearchOptions) (*imap.SearchData, error) {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.searchCalls++
	box, ok := s.backend.boxes[s.selected]
	if !ok {
		return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Text: "no mailbox selected"}
	}
	uidSet := imap.UIDSet{}
	seqSet := imap.SeqSet{}
	for idx, msg := range box.msgs {
		seq := uint32(idx + 1)
		if !testMessageMatches(msg, seq, criteria) {
			continue
		}
		if kind == imapserver.NumKindUID {
			uidSet.AddNum(msg.uid)
		} else {
			seqSet.AddNum(seq)
		}
	}
	if kind == imapserver.NumKindUID {
		return &imap.SearchData{All: uidSet}, nil
	}
	return &imap.SearchData{All: seqSet}, nil
}

func testMessageMatches(msg *testIMAPMessage, seq uint32, criteria *imap.SearchCriteria) bool {
	if criteria == nil {
		return true
	}
	for _, set := range criteria.UID {
		if !uidSetContains(set, msg.uid) {
			return false
		}
	}
	for _, set := range criteria.SeqNum {
		if !seqSetContains(set, seq) {
			return false
		}
	}
	headers, body := rawParts(msg)
	// Subject in test fixtures may be encoded-word; decode for search tests.
	for _, h := range criteria.Header {
		val := headers.Get(h.Key)
		decoded, err := new(mime.WordDecoder).DecodeHeader(val)
		if err == nil {
			val = decoded
		}
		if !strings.Contains(strings.ToLower(val), strings.ToLower(h.Value)) {
			return false
		}
	}
	for _, needle := range criteria.Text {
		if !strings.Contains(strings.ToLower(string(msg.raw)), strings.ToLower(needle)) {
			return false
		}
	}
	for _, needle := range criteria.Body {
		if !strings.Contains(strings.ToLower(body), strings.ToLower(needle)) {
			return false
		}
	}
	if !criteria.Since.IsZero() {
		d := dateOnlyUTC(msg.internalDate)
		since := dateOnlyUTC(criteria.Since)
		if d.Before(since) {
			return false
		}
	}
	if !criteria.Before.IsZero() {
		d := dateOnlyUTC(msg.internalDate)
		before := dateOnlyUTC(criteria.Before)
		if !d.Before(before) {
			return false
		}
	}
	for _, flag := range criteria.Flag {
		if !hasFlag(msg.flags, flag) {
			return false
		}
	}
	for _, flag := range criteria.NotFlag {
		if hasFlag(msg.flags, flag) {
			return false
		}
	}
	return true
}

func dateOnlyUTC(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

func sectionBytes(msg *testIMAPMessage, section *imap.FetchItemBodySection) []byte {
	if section == nil {
		return msg.raw
	}
	headerEnd := bytes.Index(msg.raw, []byte("\r\n\r\n"))
	if headerEnd < 0 {
		headerEnd = bytes.Index(msg.raw, []byte("\n\n"))
	}
	if headerEnd < 0 {
		headerEnd = len(msg.raw)
	}
	headerBlock := msg.raw[:headerEnd]
	if section.Specifier == imap.PartSpecifierHeader {
		if len(section.HeaderFields) == 0 {
			return append(append([]byte(nil), headerBlock...), []byte("\r\n\r\n")...)
		}
		want := make(map[string]bool, len(section.HeaderFields))
		for _, f := range section.HeaderFields {
			want[strings.ToLower(f)] = true
		}
		var out bytes.Buffer
		lines := strings.Split(strings.ReplaceAll(string(headerBlock), "\r\n", "\n"), "\n")
		for _, line := range lines {
			if line == "" {
				continue
			}
			if colon := strings.IndexByte(line, ':'); colon > 0 {
				if want[strings.ToLower(strings.TrimSpace(line[:colon]))] {
					out.WriteString(line)
					out.WriteString("\r\n")
				}
			}
		}
		out.WriteString("\r\n")
		return out.Bytes()
	}
	if section.Specifier == imap.PartSpecifierNone && len(section.Part) == 0 {
		return append([]byte(nil), msg.raw...)
	}
	return append([]byte(nil), msg.raw...)
}

func (s *testIMAPSession) Fetch(w *imapserver.FetchWriter, numSet imap.NumSet, options *imap.FetchOptions) error {
	if s.backend.blockFetchStarted != nil {
		select {
		case s.backend.blockFetchStarted <- struct{}{}:
		default:
		}
	}
	if s.backend.blockFetchRelease != nil {
		<-s.backend.blockFetchRelease
	}
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.fetchCalls++
	box, ok := s.backend.boxes[s.selected]
	if !ok {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Text: "no mailbox selected"}
	}
	if options == nil {
		options = &imap.FetchOptions{}
	}
	for idx, msg := range box.msgs {
		seq := uint32(idx + 1)
		if !numSetContains(numSet, seq, msg.uid) {
			continue
		}
		markSeen := false
		for _, section := range options.BodySection {
			if section != nil && !section.Peek {
				markSeen = true
			}
		}
		if markSeen && !hasFlag(msg.flags, imap.FlagSeen) {
			msg.flags = append(msg.flags, imap.FlagSeen)
		}
		resp := w.CreateMessage(seq)
		if options.UID || func() bool { _, ok := numSet.(imap.UIDSet); return ok }() {
			resp.WriteUID(msg.uid)
		}
		if options.Flags {
			resp.WriteFlags(append([]imap.Flag(nil), msg.flags...))
		}
		if options.InternalDate {
			resp.WriteInternalDate(msg.internalDate)
		}
		if options.RFC822Size {
			resp.WriteRFC822Size(int64(len(msg.raw)))
		}
		if options.Envelope {
			env := msg.envelope
			if env == nil {
				env = &imap.Envelope{}
			}
			resp.WriteEnvelope(env)
		}
		if options.BodyStructure != nil {
			bs := msg.bodyStruct
			if bs == nil {
				bs = defaultTestBodyStructure(len(msg.raw))
			}
			if options.BodyStructure.Extended {
				switch v := bs.(type) {
				case *imap.BodyStructureSinglePart:
					if v.Extended == nil {
						v.Extended = &imap.BodyStructureSinglePartExt{}
					}
				case *imap.BodyStructureMultiPart:
					if v.Extended == nil {
						v.Extended = &imap.BodyStructureMultiPartExt{}
					}
				}
			}
			resp.WriteBodyStructure(bs)
		}
		for _, section := range options.BodySection {
			data := sectionBytes(msg, section)
			wc := resp.WriteBodySection(section, int64(len(data)))
			if _, err := wc.Write(data); err != nil {
				return err
			}
			if err := wc.Close(); err != nil {
				return err
			}
		}
		if err := resp.Close(); err != nil {
			return err
		}
	}
	return nil
}

func (s *testIMAPSession) Store(w *imapserver.FetchWriter, numSet imap.NumSet, flags *imap.StoreFlags, options *imap.StoreOptions) error {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	box, ok := s.backend.boxes[s.selected]
	if !ok {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Text: "no mailbox selected"}
	}
	for idx, msg := range box.msgs {
		seq := uint32(idx + 1)
		if !numSetContains(numSet, seq, msg.uid) {
			continue
		}
		switch flags.Op {
		case imap.StoreFlagsSet:
			msg.flags = append([]imap.Flag(nil), flags.Flags...)
		case imap.StoreFlagsAdd:
			for _, f := range flags.Flags {
				if !hasFlag(msg.flags, f) {
					msg.flags = append(msg.flags, f)
				}
			}
		case imap.StoreFlagsDel:
			kept := msg.flags[:0]
			for _, f := range msg.flags {
				remove := false
				for _, del := range flags.Flags {
					if strings.EqualFold(string(f), string(del)) {
						remove = true
						break
					}
				}
				if !remove {
					kept = append(kept, f)
				}
			}
			msg.flags = kept
		}
		if !flags.Silent {
			resp := w.CreateMessage(seq)
			resp.WriteUID(msg.uid)
			resp.WriteFlags(append([]imap.Flag(nil), msg.flags...))
			if err := resp.Close(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *testIMAPSession) Copy(numSet imap.NumSet, dest string) (*imap.CopyData, error) {
	s.backend.mu.Lock()
	s.backend.copyCalls++
	s.backend.mu.Unlock()
	return nil, &imap.Error{Type: imap.StatusResponseTypeNo, Text: "COPY unsupported in test backend"}
}

func (s *testIMAPSession) Move(w *imapserver.MoveWriter, numSet imap.NumSet, dest string) error {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	s.backend.moveCalls++
	src, ok := s.backend.boxes[s.selected]
	if !ok {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Text: "no mailbox selected"}
	}
	dst, ok := s.backend.boxes[dest]
	if !ok {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Mailbox does not exist"}
	}
	srcSet := imap.UIDSet{}
	dstSet := imap.UIDSet{}
	remaining := make([]*testIMAPMessage, 0, len(src.msgs))
	for idx, msg := range src.msgs {
		seq := uint32(idx + 1)
		if !numSetContains(numSet, seq, msg.uid) {
			remaining = append(remaining, msg)
			continue
		}
		newUID := dst.uidNext
		dst.uidNext++
		cp := *msg
		cp.uid = newUID
		cp.flags = append([]imap.Flag(nil), msg.flags...)
		cp.raw = append([]byte(nil), msg.raw...)
		dst.msgs = append(dst.msgs, &cp)
		srcSet.AddNum(msg.uid)
		dstSet.AddNum(newUID)
	}
	src.msgs = remaining
	if len(srcSet) > 0 {
		if err := w.WriteCopyData(&imap.CopyData{
			UIDValidity: dst.uidValidity,
			SourceUIDs:  srcSet,
			DestUIDs:    dstSet,
		}); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// In-memory SMTP test server
// ---------------------------------------------------------------------------

type deliveredMail struct {
	From       string
	Recipients []string
	Raw        []byte
}

type testSMTPBackend struct {
	mu sync.Mutex

	user string
	pass string

	rcptErrs       map[string]*smtp.SMTPError
	failMail       *smtp.SMTPError
	dataErr        *smtp.SMTPError
	closeAfterData bool
	hangAfterData  time.Duration

	authAttempts   int
	authFailures   int
	sessionsOpened int
	sessionsClosed int
	dataCalls      int
	received       []deliveredMail
	delivered      []deliveredMail
}

func newTestSMTPBackend() *testSMTPBackend {
	return &testSMTPBackend{
		user:     "alice@example.org",
		pass:     "smtp-secret",
		rcptErrs: make(map[string]*smtp.SMTPError),
	}
}

func (b *testSMTPBackend) NoteSessionOpened() {
	b.mu.Lock()
	b.sessionsOpened++
	b.mu.Unlock()
}

func (b *testSMTPBackend) NewSession(c *smtp.Conn) (smtp.Session, error) {
	b.NoteSessionOpened()
	return &testSMTPSession{backend: b, conn: c.Conn()}, nil
}

func (b *testSMTPBackend) counters() (authAttempts, authFailures, opened, closed, dataCalls int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.authAttempts, b.authFailures, b.sessionsOpened, b.sessionsClosed, b.dataCalls
}

func (b *testSMTPBackend) deliveredMail() []deliveredMail {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]deliveredMail, len(b.delivered))
	copy(out, b.delivered)
	return out
}

func (b *testSMTPBackend) receivedMail() []deliveredMail {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]deliveredMail, len(b.received))
	copy(out, b.received)
	return out
}

type testSMTPSession struct {
	backend *testSMTPBackend
	conn    net.Conn
	from    string
	rcpts   []string
}

func (s *testSMTPSession) Reset() {
	s.from = ""
	s.rcpts = nil
}

func (s *testSMTPSession) Logout() error {
	s.backend.mu.Lock()
	s.backend.sessionsClosed++
	s.backend.mu.Unlock()
	return nil
}

func (s *testSMTPSession) AuthMechanisms() []string { return []string{"PLAIN"} }

func (s *testSMTPSession) Auth(mech string) (sasl.Server, error) {
	if !strings.EqualFold(mech, "PLAIN") {
		return nil, smtp.ErrAuthUnknownMechanism
	}
	s.backend.mu.Lock()
	s.backend.authAttempts++
	s.backend.mu.Unlock()
	return sasl.NewPlainServer(func(identity, username, password string) error {
		if username == s.backend.user && password == s.backend.pass {
			return nil
		}
		s.backend.mu.Lock()
		s.backend.authFailures++
		s.backend.mu.Unlock()
		return errors.New("invalid credentials")
	}), nil
}

func (s *testSMTPSession) Mail(from string, opts *smtp.MailOptions) error {
	s.backend.mu.Lock()
	fail := s.backend.failMail
	s.backend.mu.Unlock()
	if fail != nil {
		return fail
	}
	s.from = from
	return nil
}

func (s *testSMTPSession) Rcpt(to string, opts *smtp.RcptOptions) error {
	s.backend.mu.Lock()
	fail := s.backend.rcptErrs[to]
	s.backend.mu.Unlock()
	if fail != nil {
		return fail
	}
	s.rcpts = append(s.rcpts, to)
	return nil
}

func (s *testSMTPSession) Data(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	b := s.backend
	b.mu.Lock()
	b.dataCalls++
	entry := deliveredMail{
		From:       s.from,
		Recipients: append([]string(nil), s.rcpts...),
		Raw:        append([]byte(nil), raw...),
	}
	b.received = append(b.received, entry)
	closeNow := b.closeAfterData
	dataErr := b.dataErr
	hang := b.hangAfterData
	if !closeNow && hang == 0 && dataErr == nil {
		b.delivered = append(b.delivered, entry)
	}
	b.mu.Unlock()

	if closeNow {
		_ = s.conn.Close()
		return nil
	}
	if hang > 0 {
		time.Sleep(hang)
		return nil
	}
	if dataErr != nil {
		return dataErr
	}
	return nil
}

type testSMTPServer struct {
	backend *testSMTPBackend
	srv     *smtp.Server
	host    string
	port    int
	mode    string
	ca      *x509.Certificate
}

func startTestSMTPServer(t *testing.T, b *testSMTPBackend, mode string) *testSMTPServer {
	t.Helper()
	serverTLS, caCert := testTLSConfigs(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen smtp: %v", err)
	}
	srv := smtp.NewServer(b)
	srv.Domain = "localhost"
	srv.MaxMessageBytes = 30 << 20
	srv.ReadTimeout = 5 * time.Second
	srv.WriteTimeout = 5 * time.Second
	serveLn := ln
	if mode == "starttls" {
		srv.TLSConfig = serverTLS
	} else if mode == "tls" {
		srv.TLSConfig = nil
		serveLn = tls.NewListener(ln, serverTLS)
	} else {
		srv.TLSConfig = nil
	}
	go func() { _ = srv.Serve(serveLn) }()
	t.Cleanup(func() { _ = srv.Close() })
	addr := ln.Addr().(*net.TCPAddr)
	return &testSMTPServer{backend: b, srv: srv, host: "127.0.0.1", port: addr.Port, mode: mode, ca: caCert}
}

// testConfig builds a valid adapter configuration pointing at the in-process
// test servers. Tests may mutate the returned Config before calling New.
func testConfig(imapSrv *testIMAPServer, smtpSrv *testSMTPServer, sentPolicy string) Config {
	cfg := Config{
		MailboxID: "mb_test",
		Email:     "alice@example.org",
		Config: domain.ProviderConfig{
			IMAP: &domain.IMAPConfig{
				Host:       imapSrv.host,
				Port:       imapSrv.port,
				TLSMode:    imapSrv.mode,
				Username:   "alice@example.org",
				SentPolicy: "server",
			},
			SMTP: &domain.SMTPConfig{
				Host:     "127.0.0.1",
				Port:     587,
				TLSMode:  "starttls",
				Username: "alice@example.org",
			},
			SentPolicy: sentPolicy,
		},
		Secrets: domain.IMAPSMTPSecret{
			IMAPPassword: "imap-secret",
			SMTPPassword: "smtp-secret",
		},
		Timeout: 3 * time.Second,
	}
	var certs []*x509.Certificate
	if imapSrv != nil {
		certs = append(certs, imapSrv.ca)
	}
	if smtpSrv != nil {
		cfg.Config.SMTP.Host = smtpSrv.host
		cfg.Config.SMTP.Port = smtpSrv.port
		cfg.Config.SMTP.TLSMode = smtpSrv.mode
		certs = append(certs, smtpSrv.ca)
	}
	cfg.TLSConfig = testClientTLS(certs...)
	return cfg
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", msg)
}
