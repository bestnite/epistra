package mimeparse

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

var png1x1, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestParseAlternativeEncodedHeadersAndQP(t *testing.T) {
	raw := "From: =?UTF-8?Q?Alice_=C3=84?= <Alice@Example.COM>\r\n" +
		"To: Bob <bob@example.org>, carol@example.org\r\n" +
		"Cc: dave@example.org\r\n" +
		"Reply-To: reply@example.org\r\n" +
		"Subject: =?UTF-8?B?5rWL6K+V5Li76aKY?= =?UTF-8?Q?_Hello?=\r\n" +
		"Date: Tue, 15 Apr 2025 10:30:00 +0800\r\n" +
		"Message-ID: <msg-123@example.com>\r\n" +
		"List-ID: Example Announcements <Announce.Example.COM>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/alternative; boundary=\"alt\"\r\n" +
		"\r\n" +
		"--alt\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: quoted-printable\r\n" +
		"\r\n" +
		"Caf=C3=A9 meeting at 3pm =\r\n" +
		"sharp\r\n" +
		"--alt\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		b64("<p>Hello <b>HTML</b></p>") + "\r\n" +
		"--alt--\r\n"

	if _, err := Parse([]byte(raw), time.Date(2025, 4, 15, 4, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("two-argument Parse: %v", err)
	}
	p, err := ParseAt([]byte(raw), time.Date(2025, 4, 15, 4, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("ParseAt: %v", err)
	}
	if p.Subject != "测试主题 Hello" {
		t.Errorf("subject = %q", p.Subject)
	}
	if p.From == nil || p.From.Name != "Alice Ä" || p.From.Email != "Alice@example.com" {
		t.Errorf("from = %+v", p.From)
	}
	if len(p.To) != 2 || p.To[0].Email != "bob@example.org" || p.To[1].Email != "carol@example.org" {
		t.Errorf("to = %+v", p.To)
	}
	if len(p.Cc) != 1 || p.Cc[0].Email != "dave@example.org" {
		t.Errorf("cc = %+v", p.Cc)
	}
	if p.ReplyTo != "reply@example.org" {
		t.Errorf("reply-to = %q", p.ReplyTo)
	}
	if p.MessageID != "<msg-123@example.com>" {
		t.Errorf("message-id = %q", p.MessageID)
	}
	if p.ListID != "announce.example.com" {
		t.Errorf("list-id = %q", p.ListID)
	}
	if !p.Date.Equal(time.Date(2025, 4, 15, 2, 30, 0, 0, time.UTC)) {
		t.Errorf("date = %v", p.Date)
	}
	if !p.ReceivedAt.Equal(time.Date(2025, 4, 15, 4, 0, 0, 0, time.UTC)) {
		t.Errorf("received = %v", p.ReceivedAt)
	}
	if strings.TrimSpace(p.Text) != "Café meeting at 3pm sharp" {
		t.Errorf("text = %q", p.Text)
	}
	if p.HTML != "<p>Hello <b>HTML</b></p>" {
		t.Errorf("html = %q", p.HTML)
	}
	if p.TextPartID != "p1" || p.HTMLPartID != "p2" {
		t.Errorf("part ids = text %q html %q", p.TextPartID, p.HTMLPartID)
	}
	if len(p.Parts) != 2 || p.Parts[0].PartID != "p1" || p.Parts[1].PartID != "p2" {
		t.Fatalf("parts = %+v", p.Parts)
	}
	// Top-level headers are ordered and include the raw bytes; body headers are excluded.
	if len(p.Headers) == 0 || p.Headers[0].Name != "From" {
		t.Errorf("headers start = %+v", p.Headers)
	}
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, "Content-Transfer-Encoding") {
			t.Errorf("part header leaked into top-level headers: %+v", h)
		}
	}
}

func TestParseRelatedInlineImage(t *testing.T) {
	raw := "From: news@example.com\r\n" +
		"To: me@example.org\r\n" +
		"Subject: Logo\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/related; boundary=rel; type=\"text/html\"\r\n" +
		"\r\n" +
		"--rel\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		"<p>See <img src=\"cid:logo@example\" alt=\"Logo\"></p>\r\n" +
		"--rel\r\n" +
		"Content-Type: image/png; name=\"logo.png\"\r\n" +
		"Content-ID: <logo@example>\r\n" +
		"Content-Disposition: inline; filename=\"logo.png\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		b64(string(png1x1)) + "\r\n" +
		"--rel--\r\n"

	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.HTMLPartID != "p1" || !strings.Contains(p.HTML, "cid:logo@example") {
		t.Fatalf("html part = %q (%q)", p.HTMLPartID, p.HTML)
	}
	if len(p.Parts) != 2 {
		t.Fatalf("parts = %+v", p.Parts)
	}
	img := p.Parts[1]
	if img.PartID != "p2" || img.ContentType != "image/png" || img.ContentID != "logo@example" ||
		img.Filename != "logo.png" || img.Disposition != "inline" || !img.Inline || img.Size != int64(len(png1x1)) {
		t.Errorf("image part = %+v", img)
	}
	data, ct, name, disp, err := PartBytes([]byte(raw), "p2")
	if err != nil {
		t.Fatalf("PartBytes: %v", err)
	}
	if !bytes.Equal(data, png1x1) || ct != "image/png" || name != "logo.png" || disp != "inline" {
		t.Errorf("PartBytes = (%d bytes, %q, %q, %q)", len(data), ct, name, disp)
	}
	if _, _, _, _, err := PartBytes([]byte(raw), "p99"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing part error = %v", err)
	}
	if _, _, _, _, err := PartBytes([]byte(raw), "p1"); err != nil {
		t.Fatalf("PartBytes body: %v", err)
	}
}

func TestParseMixedWithAttachmentAndNestedRelatedAlternative(t *testing.T) {
	pdf := []byte("%PDF-1.4 fake attachment bytes")
	raw := "From: sender@example.com\r\n" +
		"To: rcpt@example.org\r\n" +
		"Subject: Report\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"outer\"\r\n" +
		"\r\n" +
		"--outer\r\n" +
		"Content-Type: multipart/related; boundary=\"rel\"\r\n" +
		"\r\n" +
		"--rel\r\n" +
		"Content-Type: multipart/alternative; boundary=\"alt\"\r\n" +
		"\r\n" +
		"--alt\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"plain body\r\n" +
		"--alt\r\n" +
		"Content-Type: text/html\r\n" +
		"\r\n" +
		"<p>html body <img src=\"cid:pic@x\"></p>\r\n" +
		"--alt--\r\n" +
		"--rel\r\n" +
		"Content-Type: image/jpeg\r\n" +
		"Content-ID: <pic@x>\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		b64("jpegdata") + "\r\n" +
		"--rel--\r\n" +
		"--outer\r\n" +
		"Content-Type: application/pdf; name=\"report.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		b64(string(pdf)) + "\r\n" +
		"--outer--\r\n"

	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Text != "plain body" || p.HTML != "<p>html body <img src=\"cid:pic@x\"></p>" {
		t.Errorf("bodies = text %q html %q", p.Text, p.HTML)
	}
	// Leaves in depth-first order: p1 plain, p2 html, p3 image, p4 pdf.
	if p.TextPartID != "p1" || p.HTMLPartID != "p2" {
		t.Errorf("selected = %q / %q", p.TextPartID, p.HTMLPartID)
	}
	if len(p.Parts) != 4 {
		t.Fatalf("parts = %+v", p.Parts)
	}
	if p.Parts[2].ContentID != "pic@x" || p.Parts[2].ContentType != "image/jpeg" {
		t.Errorf("inline part = %+v", p.Parts[2])
	}
	att := p.Parts[3]
	if att.PartID != "p4" || att.ContentType != "application/pdf" || att.Filename != "report.pdf" ||
		att.Disposition != "attachment" || att.Inline || att.Size != int64(len(pdf)) {
		t.Errorf("attachment = %+v", att)
	}
	got, ct, name, disp, err := PartBytes([]byte(raw), "p4")
	if err != nil || !bytes.Equal(got, pdf) || ct != "application/pdf" || name != "report.pdf" || disp != "attachment" {
		t.Errorf("attachment bytes = %q %q %q %q err=%v", got, ct, name, disp, err)
	}
}

func TestParseCharsetISO88591AndNestedMessage(t *testing.T) {
	raw := "From: a@example.com\r\n" +
		"Subject: Latin\r\n" +
		"Content-Type: text/plain; charset=iso-8859-1\r\n" +
		"Content-Transfer-Encoding: quoted-printable\r\n" +
		"\r\n" +
		"caf=E9\r\n"
	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if strings.TrimSpace(p.Text) != "café" {
		t.Errorf("text = %q", p.Text)
	}
	if p.HTMLPartID != "" || p.HTML != "" {
		t.Errorf("unexpected html: %q", p.HTML)
	}
}

func TestParseMalformedMIMEIsTolerated(t *testing.T) {
	// A malformed header line makes go-message fail header parsing; the
	// tolerant fallback still extracts headers and body.
	raw := "From: Alice <alice@example.com>\r\n" +
		"Subject: Broken header\r\n" +
		"this line has no colon\r\n" +
		"Date: not a date\r\n" +
		"\r\n" +
		"plain body survives\r\n"
	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Subject != "Broken header" {
		t.Errorf("subject = %q", p.Subject)
	}
	if p.From == nil || p.From.Email != "alice@example.com" {
		t.Errorf("from = %+v", p.From)
	}
	if !strings.Contains(p.Text, "plain body survives") {
		t.Errorf("text = %q", p.Text)
	}
	if !p.Date.IsZero() {
		t.Errorf("date = %v", p.Date)
	}
}

func TestParseMalformedMultipartBoundary(t *testing.T) {
	raw := "From: a@example.com\r\n" +
		"Subject: Truncated\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=missing\r\n" +
		"\r\n" +
		"--wrong\r\n" +
		"Content-Type: text/plain\r\n" +
		"\r\n" +
		"unreachable\r\n"
	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse should tolerate broken multipart: %v", err)
	}
	if p.Subject != "Truncated" {
		t.Errorf("subject = %q", p.Subject)
	}
	if p.Text != "" || len(p.Parts) != 0 {
		t.Errorf("unexpected parts: %+v text=%q", p.Parts, p.Text)
	}
}

func TestParseHeaderOnlyMessage(t *testing.T) {
	raw := "From: a@example.com\r\nTo: b@example.org\r\nSubject: Only headers\r\n\r\n"
	p, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if p.Subject != "Only headers" || p.From == nil || p.From.Email != "a@example.com" {
		t.Errorf("parsed = %+v", p)
	}
	if p.Text != "" || p.HTML != "" || p.TextPartID != "" || p.HTMLPartID != "" {
		t.Errorf("unexpected body: text=%q html=%q", p.Text, p.HTML)
	}
	if len(p.Headers) != 3 || p.Headers[2].Name != "Subject" {
		t.Errorf("headers = %+v", p.Headers)
	}
}

func TestParseEmptyAndBounds(t *testing.T) {
	if _, err := Parse(nil); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("empty error = %v", err)
	}
	big := []byte(strings.Repeat("a", 2048))
	opts := DefaultOptions()
	opts.MaxRawBytes = 512
	if _, err := ParseWithOptions(big, time.Time{}, opts); !errors.Is(err, domain.ErrTooLarge) {
		t.Errorf("raw limit error = %v", err)
	}

	var b strings.Builder
	b.WriteString("From: a@example.com\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n")
	for i := 0; i < 6; i++ {
		b.WriteString("--x\r\nContent-Type: text/plain\r\n\r\npart\r\n")
	}
	b.WriteString("--x--\r\n")
	opts = DefaultOptions()
	opts.MaxParts = 3
	if _, err := ParseWithOptions([]byte(b.String()), time.Time{}, opts); !errors.Is(err, domain.ErrTooLarge) {
		t.Errorf("part limit error = %v", err)
	}

	// Depth limit: 4 nested multiparts.
	deep := "From: a@example.com\r\nContent-Type: multipart/mixed; boundary=b0\r\n\r\n" +
		"--b0\r\nContent-Type: multipart/mixed; boundary=b1\r\n\r\n" +
		"--b1\r\nContent-Type: multipart/mixed; boundary=b2\r\n\r\n" +
		"--b2\r\nContent-Type: text/plain\r\n\r\ndeep\r\n--b2--\r\n--b1--\r\n--b0--\r\n"
	opts = DefaultOptions()
	opts.MaxDepth = 2
	if _, err := ParseWithOptions([]byte(deep), time.Time{}, opts); !errors.Is(err, domain.ErrTooLarge) {
		t.Errorf("depth limit error = %v", err)
	}
	if _, err := Parse([]byte(deep)); err != nil {
		t.Errorf("deep parse within defaults: %v", err)
	}
}

func TestExtractListID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"<list.example.com>", "list.example.com"},
		{"Example List <List.Example.COM>", "list.example.com"},
		{"  just-id.example.org  ", "just-id.example.org"},
		{"<a@b> <c@d>", ""},
		{"No ID Here", ""},
		{"unclosed <id", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := ExtractListID(tc.in); got != tc.want {
			t.Errorf("ExtractListID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
