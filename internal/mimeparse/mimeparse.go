// Package mimeparse parses raw RFC 5322/MIME messages offline. It never
// fetches, renders or executes anything; callers receive decoded text, inert
// metadata and stable part identifiers (p1, p2, ...) suitable for URLs.
package mimeparse

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/mail"
	"net/textproto"
	"strings"
	"time"

	"github.com/emersion/go-message"
	_ "github.com/emersion/go-message/charset" // registers the charset decoder

	"mail/internal/domain"
)

const (
	defaultMaxRawBytes      = 25 << 20 // 25 MiB raw message bound
	defaultMaxParts         = 500
	defaultMaxDepth         = 20
	defaultMaxPartBytes     = 32 << 20
	defaultMaxTotalBytes    = 64 << 20
	defaultMaxHeaderBytes   = 1 << 20
	defaultMaxHeaderEntries = 2000
)

// Header is one ordered top-level header field. Value is decoded for display
// (RFC 2047), RawValue is the unfolded raw field value used for exact header
// evidence checks such as List-Unsubscribe-Post. Both are inert text.
type Header struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	RawValue string `json:"-"`
}

// Part describes one leaf MIME part. PartID is stable for a given raw message.
type Part struct {
	PartID      string `json:"partId"`
	Filename    string `json:"filename,omitempty"`
	ContentType string `json:"contentType"`
	Disposition string `json:"disposition,omitempty"`
	ContentID   string `json:"contentId,omitempty"`
	Size        int64  `json:"size"`
	Inline      bool   `json:"inline"`
}

// Parsed is the decoded, offline view of one raw message.
type Parsed struct {
	Subject     string
	From        *domain.Address
	ReplyTo     string
	To          []domain.Address
	Cc          []domain.Address
	MessageID   string
	ListID      string
	Date        time.Time
	ReceivedAt  time.Time
	Headers     []Header
	Text        string
	HTML        string
	Parts       []Part
	TextPartID  string
	HTMLPartID  string
	RawSize     int64
	ContentType string
}

// Options bounds parsing work for hostile input. Zero values use defaults.
type Options struct {
	MaxRawBytes   int64
	MaxParts      int
	MaxDepth      int
	MaxPartBytes  int64
	MaxTotalBytes int64
	MaxHeaderSize int64
}

// DefaultOptions returns the default hard bounds.
func DefaultOptions() Options {
	return Options{
		MaxRawBytes:   defaultMaxRawBytes,
		MaxParts:      defaultMaxParts,
		MaxDepth:      defaultMaxDepth,
		MaxPartBytes:  defaultMaxPartBytes,
		MaxTotalBytes: defaultMaxTotalBytes,
		MaxHeaderSize: defaultMaxHeaderBytes,
	}
}

func (o Options) normalize() Options {
	d := DefaultOptions()
	if o.MaxRawBytes <= 0 {
		o.MaxRawBytes = d.MaxRawBytes
	}
	if o.MaxParts <= 0 {
		o.MaxParts = d.MaxParts
	}
	if o.MaxDepth <= 0 {
		o.MaxDepth = d.MaxDepth
	}
	if o.MaxPartBytes <= 0 {
		o.MaxPartBytes = d.MaxPartBytes
	}
	if o.MaxTotalBytes <= 0 {
		o.MaxTotalBytes = d.MaxTotalBytes
	}
	if o.MaxHeaderSize <= 0 {
		o.MaxHeaderSize = d.MaxHeaderSize
	}
	return o
}

// Parse parses raw. An optional fallback receipt time may be supplied (the
// two-argument form is also used by callers built against the architecture
// contract); without it ReceivedAt falls back to the Date header. Parse never
// performs network or filesystem access.
func Parse(raw []byte, fallbackReceivedAt ...time.Time) (*Parsed, error) {
	var fb time.Time
	if len(fallbackReceivedAt) > 0 {
		fb = fallbackReceivedAt[0]
	}
	return ParseWithOptions(raw, fb, DefaultOptions())
}

// ParseAt is Parse with a caller-supplied fallback receipt time.
func ParseAt(raw []byte, fallbackReceivedAt time.Time) (*Parsed, error) {
	return ParseWithOptions(raw, fallbackReceivedAt, DefaultOptions())
}

// ParseWithOptions parses raw bounded by opts.
func ParseWithOptions(raw []byte, fallbackReceivedAt time.Time, opts Options) (*Parsed, error) {
	opts = opts.normalize()
	if len(raw) == 0 {
		return nil, domain.Errorf(domain.ErrInvalid, "empty message")
	}
	if int64(len(raw)) > opts.MaxRawBytes {
		return nil, domain.Errorf(domain.ErrTooLarge, "message exceeds raw size limit")
	}

	ent, err := message.ReadWithOptions(bytes.NewReader(raw), &message.ReadOptions{MaxHeaderBytes: opts.MaxHeaderSize})
	if ent == nil {
		if err != nil && headerTooLarge(err) {
			return nil, domain.Errorf(domain.ErrTooLarge, "message header exceeds size limit")
		}
		// Malformed header block: parse tolerantly from the raw bytes.
		return parseFallback(raw, fallbackReceivedAt, opts)
	}
	// Unknown charset/transfer errors still yield a usable entity.
	if err != nil && !message.IsUnknownCharset(err) && !message.IsUnknownEncoding(err) {
		return parseFallback(raw, fallbackReceivedAt, opts)
	}

	p, err := parseEntity(ent, raw, fallbackReceivedAt, opts)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func headerTooLarge(err error) bool {
	return err != nil && strings.Contains(err.Error(), "header exceeds maximum size")
}

// ParseEntity is an internal alias kept for readability.
func parseEntity(ent *message.Entity, raw []byte, fallbackReceivedAt time.Time, opts Options) (*Parsed, error) {
	p := &Parsed{RawSize: int64(len(raw))}
	collectHeaders(ent, p)
	fillParsedFromHeaders(p, p.Headers, fallbackReceivedAt)

	// Root content type.
	if ct, params, err := ent.Header.ContentType(); err == nil {
		p.ContentType = strings.ToLower(strings.TrimSpace(ct))
		if p.ContentType == "" {
			p.ContentType = "text/plain"
		}
		_ = params
	} else {
		p.ContentType = "text/plain"
	}

	st := &walkState{opts: opts}
	root, err := buildNode(ent, 0, st)
	if err != nil {
		return nil, err
	}

	htmlLeaf, textLeaf := selectBodies(root)
	if htmlLeaf != nil && len(htmlLeaf.data) > 0 {
		p.HTML = toValidUTF8(htmlLeaf.data)
		p.HTMLPartID = htmlLeaf.id
	}
	if textLeaf != nil && len(textLeaf.data) > 0 {
		p.Text = toValidUTF8(textLeaf.data)
		p.TextPartID = textLeaf.id
	}
	p.Parts = make([]Part, 0, len(st.leaves))
	for _, lf := range st.leaves {
		if lf.leaf != nil {
			p.Parts = append(p.Parts, lf.leaf.part)
		}
	}
	return p, nil
}

func collectHeaders(ent *message.Entity, p *Parsed) {
	fields := ent.Header.Fields()
	n := 0
	for fields.Next() {
		n++
		if n > defaultMaxHeaderEntries {
			break
		}
		name := fields.Key()
		rawVal := fields.Value()
		val, err := fields.Text()
		if err != nil {
			val = rawVal
		}
		if len(val) > 16<<10 {
			val = val[:16<<10]
		}
		if len(rawVal) > 64<<10 {
			rawVal = rawVal[:64<<10]
		}
		p.Headers = append(p.Headers, Header{
			Name:     name,
			Value:    domain.StripControlChars(val),
			RawValue: rawVal,
		})
	}
}

// fillParsedFromHeaders derives address, subject, id and date fields from the
// ordered top-level headers.
func fillParsedFromHeaders(p *Parsed, headers []Header, fallbackReceivedAt time.Time) {
	firstRaw := func(names ...string) string {
		for _, want := range names {
			for _, h := range headers {
				if strings.EqualFold(h.Name, want) {
					return h.RawValue
				}
			}
		}
		return ""
	}
	firstDisplay := func(name string) string {
		for _, h := range headers {
			if strings.EqualFold(h.Name, name) {
				return h.Value
			}
		}
		return ""
	}

	p.Subject = domain.StripControlChars(firstDisplay("Subject"))

	if raw := firstRaw("From"); raw != "" {
		if addr, ok := parseFirstAddress(raw); ok {
			p.From = &addr
		}
	}
	if raw := firstRaw("Reply-To"); raw != "" {
		if addr, ok := parseFirstAddress(raw); ok {
			p.ReplyTo = addr.Email
		}
	}
	if raw := firstRaw("To"); raw != "" {
		p.To = parseAddressList(raw)
	}
	if raw := firstRaw("Cc"); raw != "" {
		p.Cc = parseAddressList(raw)
	}
	p.MessageID = cleanMessageID(firstRaw("Message-Id", "Message-ID"))
	p.ListID = ExtractListID(firstRaw("List-ID"))

	if raw := strings.TrimSpace(firstRaw("Date")); raw != "" {
		if t, err := mail.ParseDate(raw); err == nil {
			p.Date = t
		}
	}
	if !fallbackReceivedAt.IsZero() {
		p.ReceivedAt = fallbackReceivedAt
	} else {
		p.ReceivedAt = p.Date
	}
}

func parseFirstAddress(raw string) (domain.Address, bool) {
	if addr, err := domain.ParseAddress(raw); err == nil {
		return addr, true
	}
	if list, err := domain.ParseAddressList(raw); err == nil && len(list) > 0 {
		return list[0], true
	}
	return domain.Address{}, false
}

func parseAddressList(raw string) []domain.Address {
	list, err := domain.ParseAddressList(raw)
	if err == nil {
		return list
	}
	return nil
}

func cleanMessageID(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	if i := strings.IndexByte(v, '<'); i >= 0 {
		if j := strings.IndexByte(v[i:], '>'); j > 0 {
			inner := strings.TrimSpace(v[i+1 : i+j])
			inner = strings.Map(func(r rune) rune {
				if r < 0x20 || r == 0x7f || r == ' ' || r == '\t' {
					return -1
				}
				return r
			}, inner)
			if inner != "" {
				return "<" + inner + ">"
			}
		}
	}
	if strings.ContainsAny(v, " \t\r\n<>") {
		return ""
	}
	if len(v) > 900 {
		return ""
	}
	return v
}

// ExtractListID returns the exact list identifier from a List-ID header value,
// stripping an optional display phrase and angle brackets. It returns "" when
// the header is missing or malformed. The identifier is lowercased.
func ExtractListID(value string) string {
	id, ok := ParseListID(value)
	if !ok {
		return ""
	}
	return id
}

// ParseListID parses a List-ID header value as defined by RFC 2919.
func ParseListID(value string) (string, bool) {
	v := strings.TrimSpace(value)
	if v == "" {
		return "", false
	}
	if i := strings.IndexByte(v, '<'); i >= 0 {
		if strings.Contains(v[:i], ">") {
			return "", false
		}
		rest := v[i+1:]
		j := strings.IndexByte(rest, '>')
		if j < 0 {
			return "", false
		}
		inner := strings.TrimSpace(rest[:j])
		tail := strings.TrimSpace(rest[j+1:])
		if tail != "" || inner == "" || strings.ContainsAny(inner, "<> \t\r\n") {
			return "", false
		}
		return strings.ToLower(inner), true
	}
	if strings.ContainsAny(v, "<> \t\r\n") {
		return "", false
	}
	return strings.ToLower(v), true
}

// HeaderValues returns all decoded top-level header values matching name
// (case-insensitive), in message order.
func (p *Parsed) HeaderValues(name string) []string {
	var out []string
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, name) {
			out = append(out, h.Value)
		}
	}
	return out
}

// RawHeaderValues returns all unfolded raw top-level header values matching
// name (case-insensitive), in message order.
func (p *Parsed) RawHeaderValues(name string) []string {
	var out []string
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, name) {
			out = append(out, h.RawValue)
		}
	}
	return out
}

// RawHeader returns the first unfolded raw top-level value for name.
func (p *Parsed) RawHeader(name string) string {
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.RawValue
		}
	}
	return ""
}

// --- MIME tree walker ---

type walkState struct {
	opts   Options
	count  int
	total  int64
	leaves []*node
	nextID int
}

type leafInfo struct {
	id        string
	part      Part
	mediaType string
	data      []byte
}

type node struct {
	mediaType string
	params    map[string]string
	disp      string
	cid       string
	filename  string
	leaf      *leafInfo
	children  []*node
}

func buildNode(e *message.Entity, depth int, st *walkState) (*node, error) {
	mediaType, params, _ := e.Header.ContentType()
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" {
		mediaType = "text/plain"
	}
	disp, dparams, _ := e.Header.ContentDisposition()
	disp = strings.ToLower(strings.TrimSpace(disp))
	filename := dparams["filename"]
	if filename == "" {
		filename = params["name"]
	}
	filename = cleanFilename(filename)
	cid := cleanContentID(e.Header.Get("Content-Id"))
	if cid == "" {
		cid = cleanContentID(e.Header.Get("Content-ID"))
	}

	if strings.HasPrefix(mediaType, "multipart/") {
		if depth >= st.opts.MaxDepth {
			return nil, domain.Errorf(domain.ErrTooLarge, "MIME nesting exceeds depth limit")
		}
		n := &node{mediaType: mediaType, params: params, disp: disp, cid: cid, filename: filename}
		mr := e.MultipartReader()
		if mr == nil {
			return n, nil
		}
		defer mr.Close()
		for {
			childEnt, err := mr.NextPart()
			if childEnt == nil {
				if err == io.EOF || err == nil {
					break
				}
				if message.IsUnknownCharset(err) || message.IsUnknownEncoding(err) {
					continue
				}
				// Malformed or truncated multipart: keep what was parsed.
				break
			}
			child, cerr := buildNode(childEnt, depth+1, st)
			if cerr != nil {
				return nil, cerr
			}
			if child != nil {
				n.children = append(n.children, child)
			}
			if err != nil && !(message.IsUnknownCharset(err) || message.IsUnknownEncoding(err)) {
				// Entity was returned with an unknown-charset/encoding
				// warning; other errors arrive on the next NextPart call.
				_ = err
			}
		}
		return n, nil
	}

	st.count++
	if st.count > st.opts.MaxParts {
		return nil, domain.Errorf(domain.ErrTooLarge, "message has too many MIME parts")
	}
	st.nextID++
	id := fmt.Sprintf("p%d", st.nextID)

	data, err := readLimited(e.Body, st.opts.MaxPartBytes)
	if err != nil {
		return nil, err
	}
	st.total += int64(len(data))
	if st.total > st.opts.MaxTotalBytes {
		return nil, domain.Errorf(domain.ErrTooLarge, "decoded message exceeds size limit")
	}

	if disp == "" {
		if filename != "" {
			disp = "attachment"
		} else {
			disp = "inline"
		}
	}
	inline := disp != "attachment"
	part := Part{
		PartID:      id,
		Filename:    filename,
		ContentType: mediaType,
		Disposition: disp,
		ContentID:   cid,
		Size:        int64(len(data)),
		Inline:      inline,
	}
	lf := &leafInfo{id: id, part: part, mediaType: mediaType, data: data}
	n := &node{
		mediaType: mediaType,
		params:    params,
		disp:      disp,
		cid:       cid,
		filename:  filename,
		leaf:      lf,
	}
	st.leaves = append(st.leaves, n)
	return n, nil
}

func readLimited(r io.Reader, max int64) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if int64(len(b)) > max {
		return nil, domain.Errorf(domain.ErrTooLarge, "MIME part exceeds size limit")
	}
	if err != nil && len(b) == 0 {
		// Tolerate decode errors on malformed input; return empty part.
		return nil, nil
	}
	return b, nil
}

func selectBodies(n *node) (htmlLeaf, textLeaf *leafInfo) {
	if n == nil {
		return nil, nil
	}
	if n.disp == "attachment" {
		return nil, nil
	}
	if n.leaf != nil {
		switch n.leaf.mediaType {
		case "text/html":
			return n.leaf, nil
		case "text/plain":
			return nil, n.leaf
		default:
			return nil, nil
		}
	}
	switch n.mediaType {
	case "multipart/alternative":
		var h, t *leafInfo
		for _, c := range n.children {
			ch, ct := selectBodies(c)
			if ch != nil {
				h = ch
			}
			if ct != nil {
				t = ct
			}
		}
		return h, t
	case "multipart/related":
		root := relatedRoot(n)
		return selectBodies(root)
	default:
		for _, c := range n.children {
			ch, ct := selectBodies(c)
			if ch != nil || ct != nil {
				return ch, ct
			}
		}
		return nil, nil
	}
}

func relatedRoot(n *node) *node {
	if n == nil || len(n.children) == 0 {
		return nil
	}
	if start := strings.TrimSpace(n.params["start"]); start != "" {
		want := cleanContentID(start)
		for _, c := range n.children {
			if strings.EqualFold(c.cid, want) {
				return c
			}
		}
	}
	return n.children[0]
}

func cleanContentID(raw string) string {
	v := strings.TrimSpace(raw)
	v = strings.TrimPrefix(v, "<")
	v = strings.TrimSuffix(v, ">")
	return strings.TrimSpace(v)
}

func cleanFilename(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			continue
		}
		switch r {
		case '/', '\\':
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func toValidUTF8(b []byte) string {
	s := strings.ToValidUTF8(string(b), "\uFFFD")
	return strings.ReplaceAll(s, "\x00", "")
}

// --- PartBytes ---

// PartBytes returns the decoded bytes and metadata of one leaf part.
func PartBytes(raw []byte, partID string) (data []byte, contentType, filename, disposition string, err error) {
	return PartBytesWithOptions(raw, partID, DefaultOptions())
}

// PartBytesWithOptions is PartBytes with explicit bounds.
func PartBytesWithOptions(raw []byte, partID string, opts Options) (data []byte, contentType, filename, disposition string, err error) {
	opts = opts.normalize()
	if len(raw) == 0 {
		return nil, "", "", "", domain.Errorf(domain.ErrInvalid, "empty message")
	}
	if int64(len(raw)) > opts.MaxRawBytes {
		return nil, "", "", "", domain.Errorf(domain.ErrTooLarge, "message exceeds raw size limit")
	}
	ent, rerr := message.ReadWithOptions(bytes.NewReader(raw), &message.ReadOptions{MaxHeaderBytes: opts.MaxHeaderSize})
	if ent == nil {
		if rerr != nil && headerTooLarge(rerr) {
			return nil, "", "", "", domain.Errorf(domain.ErrTooLarge, "message header exceeds size limit")
		}
		// Tolerant fallback: expose the body as p1.
		if partID == "p1" {
			_, body := splitHeaderBody(raw)
			return body, "text/plain", "", "inline", nil
		}
		return nil, "", "", "", domain.Errorf(domain.ErrNotFound, "MIME part not found")
	}
	st := &walkState{opts: opts}
	if _, err := buildNode(ent, 0, st); err != nil {
		return nil, "", "", "", err
	}
	for _, leaf := range st.leaves {
		if leaf.leaf == nil {
			continue
		}
		if leaf.leaf.id == partID {
			part := leaf.leaf.part
			out := make([]byte, len(leaf.leaf.data))
			copy(out, leaf.leaf.data)
			return out, part.ContentType, part.Filename, part.Disposition, nil
		}
	}
	return nil, "", "", "", domain.Errorf(domain.ErrNotFound, "MIME part not found")
}

// --- Tolerant fallback for malformed MIME ---

func parseFallback(raw []byte, fallbackReceivedAt time.Time, opts Options) (*Parsed, error) {
	headerPart, bodyPart := splitHeaderBody(raw)
	if int64(len(headerPart)) > opts.MaxHeaderSize {
		return nil, domain.Errorf(domain.ErrTooLarge, "message header exceeds size limit")
	}
	if int64(len(raw)) > opts.MaxRawBytes {
		return nil, domain.Errorf(domain.ErrTooLarge, "message exceeds raw size limit")
	}
	headers := parseTolerantHeaders(headerPart)
	p := &Parsed{
		RawSize:     int64(len(raw)),
		Headers:     headers,
		ContentType: "text/plain",
	}
	fillParsedFromHeaders(p, headers, fallbackReceivedAt)

	if ct := strings.ToLower(strings.TrimSpace(firstHeaderRaw(headers, "Content-Type"))); ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); err == nil {
			p.ContentType = strings.ToLower(mt)
		}
	}
	if len(bodyPart) > 0 {
		text := toValidUTF8(bodyPart)
		p.Text = text
		p.TextPartID = "p1"
		part := Part{
			PartID:      "p1",
			ContentType: "text/plain",
			Disposition: "inline",
			Size:        int64(len(bodyPart)),
			Inline:      true,
		}
		if !strings.HasPrefix(p.ContentType, "multipart/") {
			part.ContentType = p.ContentType
		}
		p.Parts = []Part{part}
	}
	return p, nil
}

func splitHeaderBody(raw []byte) (headerPart, bodyPart []byte) {
	for _, sep := range [][]byte{[]byte("\r\n\r\n"), []byte("\n\n"), []byte("\r\r")} {
		if i := bytes.Index(raw, sep); i >= 0 {
			return raw[:i], raw[i+len(sep):]
		}
	}
	// No blank line: if every line looks like a header, the whole input is
	// headers. Otherwise treat it as body text with no headers.
	lines := bytes.SplitN(raw, []byte("\n"), 2)
	if bytes.Contains(lines[0], []byte(":")) {
		return raw, nil
	}
	return nil, raw
}

func parseTolerantHeaders(headerPart []byte) []Header {
	if len(headerPart) == 0 {
		return nil
	}
	lines := strings.Split(strings.ReplaceAll(string(headerPart), "\r\n", "\n"), "\n")
	var out []Header
	var currentName, currentRaw string
	flush := func() {
		if currentName == "" {
			return
		}
		rawVal := strings.TrimSpace(currentRaw)
		val := rawVal
		if dec, err := decodeWords(rawVal); err == nil {
			val = dec
		}
		out = append(out, Header{
			Name:     textproto.CanonicalMIMEHeaderKey(currentName),
			Value:    domain.StripControlChars(val),
			RawValue: rawVal,
		})
		currentName, currentRaw = "", ""
	}
	for _, line := range lines {
		if line == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if currentName != "" {
				currentRaw += " " + strings.TrimSpace(line)
			}
			continue
		}
		idx := strings.IndexByte(line, ':')
		if idx <= 0 {
			continue
		}
		name := strings.TrimSpace(line[:idx])
		if name == "" || strings.ContainsAny(name, " \t") {
			continue
		}
		flush()
		currentName = name
		currentRaw = strings.TrimSpace(line[idx+1:])
	}
	flush()
	if len(out) > defaultMaxHeaderEntries {
		out = out[:defaultMaxHeaderEntries]
	}
	return out
}

func decodeWords(s string) (string, error) {
	dec := mime.WordDecoder{CharsetReader: message.CharsetReader}
	return dec.DecodeHeader(s)
}

func firstHeaderRaw(headers []Header, name string) string {
	for _, h := range headers {
		if strings.EqualFold(h.Name, name) {
			return h.RawValue
		}
	}
	return ""
}

// ErrNotFound is re-exported for callers that do not import domain.
var ErrNotFound = errors.New("not found")
