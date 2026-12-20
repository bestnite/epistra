package compose

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"testing"

	"mail/internal/domain"
	"mail/internal/settings"
)

type mimeNode struct {
	header      textproto.MIMEHeader
	mediaType   string
	params      map[string]string
	decodedBody []byte
	children    []*mimeNode
}

func parseMIMENode(t *testing.T, raw []byte) *mimeNode {
	t.Helper()
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("read message: %v\n%s", err, raw)
	}
	return parseMIMEPart(t, textproto.MIMEHeader(msg.Header), msg.Body)
}

func parseMIMEPart(t *testing.T, header textproto.MIMEHeader, body io.Reader) *mimeNode {
	t.Helper()
	ct := header.Get("Content-Type")
	if ct == "" {
		ct = "text/plain"
	}
	mt, params, err := mime.ParseMediaType(ct)
	if err != nil {
		t.Fatalf("parse content-type %q: %v", ct, err)
	}
	n := &mimeNode{header: header, mediaType: mt, params: params}
	if strings.HasPrefix(mt, "multipart/") {
		boundary := params["boundary"]
		if boundary == "" {
			t.Fatalf("multipart %s missing boundary", mt)
		}
		mr := multipart.NewReader(body, boundary)
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("next part: %v", err)
			}
			partRaw, err := io.ReadAll(part)
			if err != nil {
				t.Fatal(err)
			}
			// Re-wrap part headers and body for recursive parsing.
			var buf bytes.Buffer
			for k, vals := range part.Header {
				for _, v := range vals {
					buf.WriteString(k + ": " + v + "\r\n")
				}
			}
			buf.WriteString("\r\n")
			buf.Write(partRaw)
			n.children = append(n.children, parseMIMENode(t, buf.Bytes()))
		}
		return n
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	cte := strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding")))
	switch cte {
	case "quoted-printable":
		dec, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(raw)))
		if err != nil {
			t.Fatalf("qp decode: %v", err)
		}
		n.decodedBody = dec
	case "base64":
		clean := strings.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, string(raw))
		dec, err := base64.StdEncoding.DecodeString(clean)
		if err != nil {
			t.Fatalf("base64 decode: %v", err)
		}
		n.decodedBody = dec
	default:
		n.decodedBody = raw
	}
	return n
}

func decodeHeaderWord(t *testing.T, v string) string {
	t.Helper()
	dec := new(mime.WordDecoder)
	out, err := dec.DecodeHeader(v)
	if err != nil {
		t.Fatalf("decode header %q: %v", v, err)
	}
	return out
}

func findHeaderRaw(t *testing.T, raw []byte, name string) string {
	t.Helper()
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return msg.Header.Get(name)
}

func TestMIMERichMultipartStructureAndSanitization(t *testing.T) {
	env := newTestEnv(t)
	mb := env.addMailbox(t, "mb1", "me@example.org", "测试 用户", domain.ProviderGmail)
	ctx := context.Background()

	one := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "one.png", "image/png", true)
	two := uploadBytes(t, env, "mb1", makeJPEG(t), "two.jpg", "image/jpeg", true)
	unused := uploadBytes(t, env, "mb1", makePNG(t, 3, 3), "unused.png", "image/png", true)

	html := `<p onclick="evil()">Hello <strong>bold</strong> <a href="https://example.com/x" onmouseover="x">link</a> ` +
		`<a href="mailto:list@example.org">mail</a> <a href="javascript:alert(1)">bad</a></p>` +
		`<ul><li>alpha</li><li>beta</li></ul>` +
		`<blockquote><p>quoted</p></blockquote>` +
		`<table><tr><th>H</th><td>V</td></tr></table>` +
		`<p><img data-upload-id="` + one.ID + `" alt="One"><img data-upload-id="` + two.ID + `" alt=""></p>` +
		`<img src="https://tracker.example/pixel.png" alt="Tracker">` +
		`<script>alert("bad")</script><style>p{color:red}</style><form action="https://evil.example"><input></form>`

	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:       "mb1",
		Subject:         "你好 report",
		To:              []domain.Address{{Name: "Alice", Email: "alice@example.com"}},
		Cc:              []domain.Address{{Email: "copy@example.com"}},
		Bcc:             []domain.Address{{Email: "secret-bcc@example.com"}},
		ReplyTo:         "reply@example.com",
		InReplyTo:       "<prev@example.com>",
		References:      "<root@example.com> <prev@example.com>",
		BodyHTML:        html,
		InlineUploadIDs: []string{unused.ID},
	})
	if err != nil {
		t.Fatal(err)
	}

	built, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now)
	if err != nil {
		t.Fatal(err)
	}
	raw := built.frozen.Raw
	rawStr := string(raw)

	// Bcc never appears in raw headers or body.
	if rawContainsHeader(rawStr, "Bcc") || strings.Contains(rawStr, "secret-bcc@example.com") {
		t.Fatal("Bcc leaked into raw message")
	}
	if built.frozen.Bcc == nil || len(built.frozen.Bcc) != 1 || built.frozen.Bcc[0].Email != "secret-bcc@example.com" {
		t.Fatalf("Bcc envelope missing from frozen: %+v", built.frozen.Bcc)
	}
	// No browser/private references in outgoing message.
	for _, bad := range []string{"data-upload-id", "/api/uploads/", one.StorageKey, two.StorageKey, "tracker.example", "alert(", "onclick", "onmouseover"} {
		if strings.Contains(rawStr, bad) {
			t.Errorf("raw message contains %q", bad)
		}
	}
	// Headers.
	subjectRaw := findHeaderRaw(t, raw, "Subject")
	if !strings.Contains(subjectRaw, "=?UTF-8?") && !strings.Contains(strings.ToLower(subjectRaw), "=?utf-8?") {
		t.Errorf("subject not RFC 2047 encoded: %q", subjectRaw)
	}
	if got := decodeHeaderWord(t, subjectRaw); got != "你好 report" {
		t.Errorf("decoded subject = %q", got)
	}
	fromRaw := findHeaderRaw(t, raw, "From")
	fromAddr, err := mail.ParseAddress(fromRaw)
	if err != nil {
		t.Fatalf("parse From %q: %v", fromRaw, err)
	}
	if fromAddr.Name != "测试 用户" || fromAddr.Address != "me@example.org" {
		t.Errorf("From = %+v", fromAddr)
	}
	if !strings.Contains(fromRaw, "=?UTF-8?") && !strings.Contains(strings.ToLower(fromRaw), "=?utf-8?") {
		t.Errorf("From display name not encoded: %q", fromRaw)
	}
	if findHeaderRaw(t, raw, "To") != "Alice <alice@example.com>" {
		t.Errorf("To = %q", findHeaderRaw(t, raw, "To"))
	}
	if findHeaderRaw(t, raw, "Cc") != "<copy@example.com>" {
		t.Errorf("Cc = %q", findHeaderRaw(t, raw, "Cc"))
	}
	if findHeaderRaw(t, raw, "Reply-To") != "<reply@example.com>" {
		t.Errorf("Reply-To = %q", findHeaderRaw(t, raw, "Reply-To"))
	}
	if findHeaderRaw(t, raw, "In-Reply-To") != "<prev@example.com>" || findHeaderRaw(t, raw, "References") != "<root@example.com> <prev@example.com>" {
		t.Errorf("thread headers wrong")
	}
	if !strings.HasPrefix(built.frozen.MessageID, "<msg_") || !strings.HasSuffix(built.frozen.MessageID, "@example.org>") {
		t.Errorf("Message-ID = %q", built.frozen.MessageID)
	}
	if findHeaderRaw(t, raw, "Date") == "" || findHeaderRaw(t, raw, "MIME-Version") != "1.0" {
		t.Errorf("missing Date/MIME-Version")
	}

	// Structure: mixed? no. alternative[text/plain, related[text/html, images...]].
	root := parseMIMENode(t, raw)
	if root.mediaType != "multipart/alternative" {
		t.Fatalf("top media type = %q", root.mediaType)
	}
	if len(root.children) != 2 {
		t.Fatalf("alternative children = %d, want 2", len(root.children))
	}
	textNode := root.children[0]
	if textNode.mediaType != "text/plain" {
		t.Fatalf("first alternative = %q, want text/plain first", textNode.mediaType)
	}
	related := root.children[1]
	if related.mediaType != "multipart/related" {
		t.Fatalf("second alternative = %q, want multipart/related", related.mediaType)
	}
	if len(related.children) != 3 {
		t.Fatalf("related children = %d, want html + 2 referenced images (unused must be omitted)", len(related.children))
	}
	htmlNode := related.children[0]
	if htmlNode.mediaType != "text/html" {
		t.Fatalf("related first = %q", htmlNode.mediaType)
	}
	htmlOut := string(htmlNode.decodedBody)
	for _, want := range []string{"<strong>bold</strong>", `href="https://example.com/x"`, `href="mailto:list@example.org"`, "<ul>", "<li>alpha</li>", "<blockquote>", "<table>", "Tracker", `alt="One"`} {
		if !strings.Contains(htmlOut, want) {
			t.Errorf("outgoing HTML missing %q:\n%s", want, htmlOut)
		}
	}
	for _, bad := range []string{"script", "javascript:", "onclick", "onmouseover", "tracker.example", "data-upload-id", "<form"} {
		if strings.Contains(htmlOut, bad) {
			t.Errorf("outgoing HTML retained %q:\n%s", bad, htmlOut)
		}
	}
	// CIDs are fresh, unique and match img src.
	cids := map[string]string{}
	imgCount := 0
	for _, img := range related.children[1:] {
		if img.mediaType != "image/png" && img.mediaType != "image/jpeg" {
			t.Errorf("inline part type = %q", img.mediaType)
		}
		cid := strings.Trim(img.header.Get("Content-ID"), "<>")
		if cid == "" || strings.Contains(cid, "data-upload-id") {
			t.Fatalf("bad Content-ID %q", cid)
		}
		if _, dup := cids[cid]; dup {
			t.Fatalf("duplicate Content-ID %q", cid)
		}
		if !strings.HasPrefix(cid, "up-") || !strings.Contains(cid, "@example.org") {
			t.Errorf("cid = %q", cid)
		}
		cids[cid] = img.mediaType
		if !strings.Contains(htmlOut, `src="cid:`+cid+`"`) {
			t.Errorf("html missing cid src for %q", cid)
		}
		if img.header.Get("Content-Disposition") == "" || !strings.HasPrefix(img.header.Get("Content-Disposition"), "inline") {
			t.Errorf("inline image disposition = %q", img.header.Get("Content-Disposition"))
		}
		imgCount++
	}
	if imgCount != 2 {
		t.Fatalf("inline image count = %d", imgCount)
	}
	// Empty alt defaulted to filename.
	if !strings.Contains(htmlOut, `alt="two.jpg"`) {
		t.Errorf("empty alt not defaulted to filename: %s", htmlOut)
	}
	// Text alternative preserves links, lists, quote markers, tables, alt text.
	textOut := string(textNode.decodedBody)
	for _, want := range []string{"Hello bold", "link <https://example.com/x>", "mail <mailto:list@example.org>", "- alpha", "- beta", "> quoted", "H | V", "One", "two.jpg", "Tracker"} {
		if !strings.Contains(textOut, want) {
			t.Errorf("text alternative missing %q:\n%s", want, textOut)
		}
	}
	// Frozen references only actually included uploads.
	if len(built.frozen.InlineUploadIDs) != 2 {
		t.Fatalf("frozen inline ids = %+v", built.frozen.InlineUploadIDs)
	}
}

func TestMIMERichWithAttachmentsMixed(t *testing.T) {
	env := newTestEnv(t)
	mb := env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	img := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "pic.png", "image/png", true)
	pdfData := []byte("%PDF-1.4 attachment body")
	att := uploadBytes(t, env, "mb1", pdfData, "doc.pdf", "application/pdf", false)
	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:     "mb1",
		Subject:       "With files",
		To:            []domain.Address{{Email: "a@example.com"}},
		BodyHTML:      `<p>Body <img data-upload-id="` + img.ID + `" alt="Pic"></p>`,
		AttachmentIDs: []string{att.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	built, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now)
	if err != nil {
		t.Fatal(err)
	}
	root := parseMIMENode(t, built.frozen.Raw)
	if root.mediaType != "multipart/mixed" {
		t.Fatalf("top = %q, want multipart/mixed", root.mediaType)
	}
	if len(root.children) != 2 {
		t.Fatalf("mixed children = %d, want 2", len(root.children))
	}
	alt := root.children[0]
	if alt.mediaType != "multipart/alternative" || len(alt.children) != 2 || alt.children[0].mediaType != "text/plain" || alt.children[1].mediaType != "multipart/related" {
		t.Fatalf("unexpected mixed body structure")
	}
	attNode := root.children[1]
	if attNode.mediaType != "application/pdf" {
		t.Fatalf("attachment type = %q", attNode.mediaType)
	}
	if disp := attNode.header.Get("Content-Disposition"); !strings.HasPrefix(disp, "attachment") || !strings.Contains(disp, "doc.pdf") {
		t.Errorf("attachment disposition = %q", disp)
	}
	if !bytes.Equal(attNode.decodedBody, pdfData) {
		t.Fatalf("attachment bytes mismatch: %q", attNode.decodedBody)
	}
	if built.frozen.AttachmentUploadIDs[0] != att.ID || len(built.frozen.InlineUploadIDs) != 1 {
		t.Fatalf("frozen upload ids wrong")
	}
}

func TestMIMERichNoInlineNoAttachments(t *testing.T) {
	env := newTestEnv(t)
	mb := env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Subject:   "Plain-alt",
		To:        []domain.Address{{Email: "a@example.com"}},
		BodyHTML:  `<p>Hi <em>there</em></p>`,
	})
	if err != nil {
		t.Fatal(err)
	}
	built, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now)
	if err != nil {
		t.Fatal(err)
	}
	// Default signature setting is empty so no signature injected at build time.
	root := parseMIMENode(t, built.frozen.Raw)
	if root.mediaType != "multipart/alternative" || len(root.children) != 2 {
		t.Fatalf("structure: %q children=%d", root.mediaType, len(root.children))
	}
	if root.children[0].mediaType != "text/plain" || root.children[1].mediaType != "text/html" {
		t.Fatalf("alternative children = %q, %q", root.children[0].mediaType, root.children[1].mediaType)
	}
	if !strings.Contains(string(root.children[0].decodedBody), "Hi there") {
		t.Errorf("text = %q", root.children[0].decodedBody)
	}
	if strings.Contains(string(root.children[1].decodedBody), "multipart") || len(built.frozen.InlineUploadIDs) != 0 {
		t.Errorf("unexpected related/inline")
	}
}

func TestMIMEPlainOnlyAndUnsubscribeUnsigned(t *testing.T) {
	env := newTestEnv(t)
	mb := env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	env.settings.setGlobal(t, settings.KeySignature, map[string]any{"html": "<p>HTML SIG</p>", "text": "Plain SIG", "inlineUploadIds": []string{}})

	// Plain draft with no attachment is a single text/plain part; the automatic
	// signature is inserted as plain text, never HTML.
	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Mode:      ModePlain,
		Subject:   "Plain",
		To:        []domain.Address{{Email: "a@example.com"}},
		BodyText:  "line one\n> quoted line\nline three",
	})
	if err != nil {
		t.Fatal(err)
	}
	built, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now)
	if err != nil {
		t.Fatal(err)
	}
	root := parseMIMENode(t, built.frozen.Raw)
	if root.mediaType != "text/plain" {
		t.Fatalf("plain top = %q", root.mediaType)
	}
	if len(root.children) != 0 {
		t.Fatalf("plain message has nested parts")
	}
	wantBody := "line one\n> quoted line\nline three\n\nPlain SIG"
	if got := strings.TrimSuffix(normalizeNewlines(string(root.decodedBody)), "\n"); got != wantBody {
		t.Fatalf("plain body = %q, want %q", got, wantBody)
	}
	if strings.Contains(string(built.frozen.Raw), "HTML SIG") || strings.Contains(string(built.frozen.Raw), "text/html") {
		t.Fatal("plain message received HTML signature or HTML")
	}

	// Plain with ordinary attachment wraps in multipart/mixed.
	att := uploadBytes(t, env, "mb1", []byte("plain attachment"), "note.txt", "text/plain", false)
	d2, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:     "mb1",
		Mode:          ModePlain,
		To:            []domain.Address{{Email: "a@example.com"}},
		BodyText:      "see attached",
		AttachmentIDs: []string{att.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	built2, err := env.svc.buildOutgoingMessage(ctx, mb, d2, env.now)
	if err != nil {
		t.Fatal(err)
	}
	root2 := parseMIMENode(t, built2.frozen.Raw)
	if root2.mediaType != "multipart/mixed" || len(root2.children) != 2 {
		t.Fatalf("plain+attachment structure = %q children=%d", root2.mediaType, len(root2.children))
	}
	if root2.children[0].mediaType != "text/plain" || strings.TrimSuffix(normalizeNewlines(string(root2.children[0].decodedBody)), "\n") != "see attached\n\nPlain SIG" {
		t.Fatalf("plain mixed text part wrong")
	}
	if root2.children[1].mediaType != "text/plain" || string(root2.children[1].decodedBody) != "plain attachment" {
		t.Fatalf("attachment part wrong: %q %q", root2.children[1].mediaType, root2.children[1].decodedBody)
	}

	// Unsubscribe draft is plain and never signed, even though a signature is set.
	id, err := env.svc.CreateUnsubscribeDraft(ctx, "mb1", "list@example.org", "unsubscribe", "unsubscribe")
	if err != nil {
		t.Fatal(err)
	}
	ud, _, err := env.svc.GetDraft(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	builtU, err := env.svc.buildOutgoingMessage(ctx, mb, ud, env.now)
	if err != nil {
		t.Fatal(err)
	}
	rootU := parseMIMENode(t, builtU.frozen.Raw)
	if rootU.mediaType != "text/plain" || strings.TrimSuffix(normalizeNewlines(string(rootU.decodedBody)), "\n") != "unsubscribe" {
		t.Fatalf("unsubscribe mime = %q %q", rootU.mediaType, rootU.decodedBody)
	}
	if strings.Contains(string(builtU.frozen.Raw), "Plain SIG") || strings.Contains(string(builtU.frozen.Raw), "HTML SIG") {
		t.Fatal("unsubscribe draft was signed")
	}
}

func TestMIMEMultipleImagesFreshCIDs(t *testing.T) {
	env := newTestEnv(t)
	mb := env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	img := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "one.png", "image/png", true)
	body := `<p><img data-upload-id="` + img.ID + `" alt="A"> <img data-upload-id="` + img.ID + `" alt="B"></p>`
	d, _ := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", To: []domain.Address{{Email: "a@example.com"}}, BodyHTML: body})
	b1, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now)
	if err != nil {
		t.Fatal(err)
	}
	r1 := parseMIMENode(t, b1.frozen.Raw).children[1]
	r2 := parseMIMENode(t, b2.frozen.Raw).children[1]
	if len(r1.children) != 2 || len(r2.children) != 2 {
		t.Fatalf("related parts wrong")
	}
	cid1 := strings.Trim(r1.children[1].header.Get("Content-ID"), "<>")
	cid2 := strings.Trim(r2.children[1].header.Get("Content-ID"), "<>")
	if cid1 == "" || cid2 == "" || cid1 == cid2 {
		t.Fatalf("Content-IDs must be fresh per message: %q vs %q", cid1, cid2)
	}
	html1 := string(r1.children[0].decodedBody)
	if strings.Count(html1, `src="cid:`+cid1+`"`) != 2 {
		t.Fatalf("both references should map to the same cid: %s", html1)
	}
	if !strings.Contains(html1, `alt="A"`) || !strings.Contains(html1, `alt="B"`) {
		t.Fatalf("alt text missing: %s", html1)
	}
}

func TestMIMEMultipleAttachmentsAndEncodedFilename(t *testing.T) {
	env := newTestEnv(t)
	mb := env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	a := uploadBytes(t, env, "mb1", []byte("AAA"), "a.bin", "application/octet-stream", false)
	b := uploadBytes(t, env, "mb1", []byte("BBB"), "报告 final.txt", "text/plain", false)
	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:     "mb1",
		Mode:          ModePlain,
		To:            []domain.Address{{Email: "a@example.com"}},
		BodyText:      "x",
		AttachmentIDs: []string{a.ID, b.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	built, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now)
	if err != nil {
		t.Fatal(err)
	}
	root := parseMIMENode(t, built.frozen.Raw)
	if root.mediaType != "multipart/mixed" || len(root.children) != 3 {
		t.Fatalf("structure = %q children=%d", root.mediaType, len(root.children))
	}
	names := []string{}
	for _, c := range root.children[1:] {
		_, params, err := mime.ParseMediaType(c.header.Get("Content-Disposition"))
		if err != nil {
			t.Fatalf("parse disposition: %v", err)
		}
		names = append(names, params["filename"])
	}
	if names[0] != "a.bin" || names[1] != "报告 final.txt" {
		t.Fatalf("filenames = %+v", names)
	}
}

func TestMIMEBuilderRejectsMissingUploadAtBuild(t *testing.T) {
	env := newTestEnv(t)
	mb := env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", To: []domain.Address{{Email: "a@example.com"}}, BodyHTML: "<p>x</p>"})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a corrupted stored draft referencing an upload that no longer exists.
	d.AttachmentIDs = []string{"upl_gone"}
	if _, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now); err == nil {
		t.Fatal("expected build error for missing upload")
	}
}
