package compose

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"

	"mail/internal/domain"
	"mail/internal/settings"
)

func b64Lines(data []byte) string {
	enc := base64.StdEncoding.EncodeToString(data)
	var b strings.Builder
	for i := 0; i < len(enc); i += 76 {
		end := i + 76
		if end > len(enc) {
			end = len(enc)
		}
		b.WriteString(enc[i:end])
		b.WriteString("\r\n")
	}
	return b.String()
}

func buildRawMessage(subject, from, to, cc, replyTo, msgID, refs, date string, parts ...string) []byte {
	var b strings.Builder
	b.WriteString("From: " + from + "\r\n")
	if to != "" {
		b.WriteString("To: " + to + "\r\n")
	}
	if cc != "" {
		b.WriteString("Cc: " + cc + "\r\n")
	}
	if replyTo != "" {
		b.WriteString("Reply-To: " + replyTo + "\r\n")
	}
	if subject != "" {
		b.WriteString("Subject: " + subject + "\r\n")
	}
	if msgID != "" {
		b.WriteString("Message-ID: " + msgID + "\r\n")
	}
	if refs != "" {
		b.WriteString("References: " + refs + "\r\n")
	}
	if date != "" {
		b.WriteString("Date: " + date + "\r\n")
	}
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString(strings.Join(parts, ""))
	return []byte(b.String())
}

func multipartEntity(subtype, boundary string, parts ...string) string {
	var b strings.Builder
	b.WriteString("Content-Type: multipart/" + subtype + "; boundary=\"" + boundary + "\"\r\n\r\n")
	for _, p := range parts {
		b.WriteString("--" + boundary + "\r\n")
		b.WriteString(p)
		b.WriteString("\r\n")
	}
	b.WriteString("--" + boundary + "--\r\n")
	return b.String()
}

func textEntity(ct, body string) string {
	return "Content-Type: " + ct + "; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n" + body
}

func imageEntity(cid, filename string, data []byte) string {
	return "Content-Type: image/png\r\nContent-Transfer-Encoding: base64\r\nContent-ID: <" + cid + ">\r\nContent-Disposition: inline; filename=\"" + filename + "\"\r\n\r\n" + b64Lines(data)
}

func attachmentEntity(ct, filename string, data []byte) string {
	return "Content-Type: " + ct + "; name=\"" + filename + "\"\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=\"" + filename + "\"\r\n\r\n" + b64Lines(data)
}

func basicAltMessage() []byte {
	alt := multipartEntity("alternative", "alt1",
		textEntity("text/plain", "original plain\r\nsecond line"),
		textEntity("text/html", `<p>original <strong>html</strong></p><ul><li>one</li><li>two</li></ul><table><tr><td>cell</td></tr></table>`),
	)
	return buildRawMessage("Hello", "Alice <alice@example.com>", "Me <me@example.org>, Bob <bob@example.com>",
		"Carol <carol@example.com>, me@example.org, bob@example.com", "Support <support@example.org>",
		"<orig123@example.com>", "<root@example.com>", "Mon, 02 Mar 2026 09:00:00 +0000", alt)
}

func TestCreateFromMessageReplyRespectsReplyTo(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	env.addMailbox(t, "mb2", "other@example.org", "Other", domain.ProviderGmail)
	p := &fakeProvider{raw: map[string][]byte{"p1": basicAltMessage()}}
	env.providers.set("mb1", p)
	ctx := context.Background()

	d, err := env.svc.CreateFromMessage(ctx, "", domain.MessageID("mb1", "p1"), ActionReply, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if d.MailboxID != "mb1" || d.Mode != ModeRich || d.Subject != "Re: Hello" {
		t.Fatalf("draft header fields = %+v", d)
	}
	if len(d.To) != 1 || d.To[0].Email != "support@example.org" {
		t.Fatalf("reply To should respect Reply-To: %+v", d.To)
	}
	if len(d.Cc) != 0 || len(d.Bcc) != 0 {
		t.Fatalf("reply must not add Cc/Bcc: cc=%+v bcc=%+v", d.Cc, d.Bcc)
	}
	if d.InReplyTo != "<orig123@example.com>" {
		t.Fatalf("InReplyTo = %q", d.InReplyTo)
	}
	if d.References != "<root@example.com> <orig123@example.com>" {
		t.Fatalf("References = %q", d.References)
	}
	if d.SignatureAuto {
		t.Fatal("no signature configured, SignatureAuto must be false")
	}
	if !strings.Contains(d.BodyHTML, "<strong>html</strong>") || !strings.Contains(d.BodyHTML, "<blockquote>") {
		t.Fatalf("rich quote lost formatting: %s", d.BodyHTML)
	}
	if !strings.Contains(d.BodyHTML, "<ul>") || !strings.Contains(d.BodyHTML, "<table>") {
		t.Fatalf("rich quote lost lists/tables: %s", d.BodyHTML)
	}
	if d.QuoteText == "" || !strings.Contains(d.QuoteText, "> original html") || !strings.Contains(d.QuoteText, "> - one") {
		t.Fatalf("QuoteText = %q", d.QuoteText)
	}
	if !strings.Contains(d.BodyHTML, "On Mon, 02 Mar 2026 09:00:00 +0000, Alice &lt;alice@example.com&gt; wrote:") {
		t.Fatalf("missing attribution: %s", d.BodyHTML)
	}
	if len(p.sent) != 0 {
		t.Fatal("CreateFromMessage must never call Send")
	}
}

func TestCreateFromMessageReplyAllDedupesAndStripsOwn(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	env.addMailbox(t, "mb2", "other@example.org", "Other", domain.ProviderGmail)
	p := &fakeProvider{raw: map[string][]byte{"p1": basicAltMessage()}}
	env.providers.set("mb1", p)
	ctx := context.Background()

	d, err := env.svc.CreateFromMessage(ctx, "mb1", domain.MessageID("mb1", "p1"), ActionReplyAll, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.To) != 1 || d.To[0].Email != "support@example.org" {
		t.Fatalf("reply-all To = %+v", d.To)
	}
	// Cc: Bob + Carol only; own me@example.org stripped; bob deduped; no Bcc.
	if len(d.Cc) != 2 || d.Cc[0].Email != "bob@example.com" || d.Cc[1].Email != "carol@example.com" {
		t.Fatalf("reply-all Cc = %+v", d.Cc)
	}
	if len(d.Bcc) != 0 {
		t.Fatalf("reply-all must never auto-add Bcc: %+v", d.Bcc)
	}

	// other@example.org is also an own address and must be stripped.
	raw := buildRawMessage("Hi", "Alice <alice@example.com>", "me@example.org, other@example.org, bob@example.com",
		"other@example.org, dave@example.com", "", "<m2@example.com>", "", "Mon, 02 Mar 2026 09:00:00 +0000",
		multipartEntity("alternative", "a2", textEntity("text/plain", "body"), textEntity("text/html", "<p>body</p>")))
	p.raw["p2"] = raw
	d2, err := env.svc.CreateFromMessage(ctx, "mb1", domain.MessageID("mb1", "p2"), ActionReplyAll, ModePlain)
	if err != nil {
		t.Fatal(err)
	}
	if len(d2.To) != 1 || d2.To[0].Email != "alice@example.com" {
		t.Fatalf("To = %+v", d2.To)
	}
	if len(d2.Cc) != 2 || d2.Cc[0].Email != "bob@example.com" || d2.Cc[1].Email != "dave@example.com" {
		t.Fatalf("Cc = %+v", d2.Cc)
	}
	// Re: prefix not duplicated.
	p.raw["p3"] = buildRawMessage("Re: Already", "a@example.com", "me@example.org", "", "", "<m3@example.com>", "", "", textEntity("text/plain", "x"))
	d3, err := env.svc.CreateFromMessage(ctx, "mb1", domain.MessageID("mb1", "p3"), ActionReply, ModePlain)
	if err != nil {
		t.Fatal(err)
	}
	if d3.Subject != "Re: Already" {
		t.Fatalf("subject = %q", d3.Subject)
	}
}

func TestCreateFromMessageSignatureOnceBeforeQuote(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	p := &fakeProvider{raw: map[string][]byte{"p1": basicAltMessage()}}
	env.providers.set("mb1", p)
	ctx := context.Background()

	// Signature with a global inline image snapshot.
	logo := uploadBytes(t, env, GlobalMailbox, makePNG(t, 2, 2), "logo.png", "image/png", true)
	env.settings.setGlobal(t, settings.KeySignature, map[string]any{
		"html":            `<p>Signature <img data-upload-id="` + logo.ID + `" alt="Logo"></p>`,
		"text":            "Plain Signature",
		"inlineUploadIds": []string{logo.ID},
	})
	d, err := env.svc.CreateFromMessage(ctx, "mb1", domain.MessageID("mb1", "p1"), ActionReply, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if !d.SignatureAuto {
		t.Fatal("SignatureAuto should be true")
	}
	if strings.Count(d.BodyHTML, "Signature") != 1 {
		t.Fatalf("signature not inserted once: %s", d.BodyHTML)
	}
	sigIdx := strings.Index(d.BodyHTML, "Signature")
	quoteIdx := strings.Index(d.BodyHTML, "wrote:")
	if sigIdx < 0 || quoteIdx < 0 || sigIdx > quoteIdx {
		t.Fatalf("signature must be before quote: %s", d.BodyHTML)
	}
	// Signature image snapshot: new owned upload with rewritten data-upload-id.
	if len(d.InlineUploadIDs) != 1 || d.InlineUploadIDs[0] == logo.ID {
		t.Fatalf("signature image not snapshotted: %+v", d.InlineUploadIDs)
	}
	if !strings.Contains(d.BodyHTML, `data-upload-id="`+d.InlineUploadIDs[0]+`"`) {
		t.Fatalf("signature html not rewritten: %s", d.BodyHTML)
	}
	snap, err := env.svc.UploadInfo(ctx, d.InlineUploadIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if snap.MailboxID != "mb1" || snap.DraftID != d.ID || !snap.Inline || snap.Filename != "logo.png" {
		t.Fatalf("snapshot upload = %+v", snap)
	}
	// Editing the signature afterwards does not change the stored draft.
	env.settings.setGlobal(t, settings.KeySignature, map[string]any{"html": "<p>Changed</p>", "text": "Changed", "inlineUploadIds": []string{}})
	got, uploads, err := env.svc.GetDraft(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.BodyHTML, "Signature") || strings.Contains(got.BodyHTML, "Changed") {
		t.Fatalf("draft changed with signature setting: %s", got.BodyHTML)
	}
	if len(uploads) != 1 || uploads[0].ID != snap.ID {
		t.Fatalf("draft uploads metadata = %+v", uploads)
	}

	// Plain mode uses the text signature once before the "> " quoted text.
	dPlain, err := env.svc.CreateFromMessage(ctx, "mb1", domain.MessageID("mb1", "p1"), ActionReply, ModePlain)
	if err != nil {
		t.Fatal(err)
	}
	if dPlain.BodyHTML != "" || !dPlain.SignatureAuto {
		t.Fatalf("plain draft = %+v", dPlain)
	}
	if strings.Count(dPlain.BodyText, "Changed") != 1 {
		t.Fatalf("plain signature count: %q", dPlain.BodyText)
	}
	if !strings.HasPrefix(dPlain.BodyText, "Changed\n\nOn ") || !strings.Contains(dPlain.BodyText, "\n> original plain") {
		t.Fatalf("plain body ordering = %q", dPlain.BodyText)
	}
}

func TestCreateFromMessageQuoteRepliesDisabled(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	p := &fakeProvider{raw: map[string][]byte{"p1": basicAltMessage()}}
	env.providers.set("mb1", p)
	env.settings.setGlobal(t, settings.KeyQuoteReplies, false)
	ctx := context.Background()
	d, err := env.svc.CreateFromMessage(ctx, "mb1", domain.MessageID("mb1", "p1"), ActionReply, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(d.BodyHTML, "blockquote") || strings.Contains(d.BodyHTML, "original") {
		t.Fatalf("quote should be omitted when compose.quoteReplies=false: %s", d.BodyHTML)
	}
}

func TestCreateFromMessagePlainQuoting(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	p := &fakeProvider{raw: map[string][]byte{"p1": basicAltMessage()}}
	env.providers.set("mb1", p)
	ctx := context.Background()
	d, err := env.svc.CreateFromMessage(ctx, "mb1", domain.MessageID("mb1", "p1"), ActionReply, ModePlain)
	if err != nil {
		t.Fatal(err)
	}
	if d.Mode != ModePlain || d.BodyHTML != "" {
		t.Fatalf("draft = %+v", d)
	}
	if !strings.Contains(d.BodyText, "On Mon, 02 Mar 2026 09:00:00 +0000, Alice <alice@example.com> wrote:\n> original plain\n> second line") {
		t.Fatalf("plain quoting = %q", d.BodyText)
	}
	// Plain quote ignores rich HTML formatting and images.
	if strings.Contains(d.BodyText, "<strong>") || strings.Contains(d.BodyText, "<blockquote>") {
		t.Fatalf("HTML leaked into plain quote: %q", d.BodyText)
	}
}

func TestCreateFromMessageForwardAttachmentsAndImages(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	logo := makePNG(t, 3, 3)
	pdf := []byte("%PDF-1.4 fake report")
	htmlBody := `<h2>Report</h2>
<p>See <img src="cid:logo1" alt="Logo"> and <img src="https://tracker.example/pixel.png" alt="Tracker"> and <img src="cid:missing" alt="Missing">.</p>
<p><a href="https://example.com/page">Example link</a> <a href="javascript:alert(1)">bad</a></p>
<ul><li>alpha</li><li>beta</li></ul>
<table><tr><th>Name</th><td>Value</td></tr></table>
<script>alert("x")</script><style>body{background:url(https://tracker.example/x)}</style>
<form action="https://evil.example"><input name="x"></form>
<img src="cid:logo1" alt="Logo again">
`
	related := multipartEntity("related", "rel1",
		textEntity("text/html", htmlBody),
		imageEntity("logo1", "logo.png", logo),
	)
	mixed := multipartEntity("mixed", "mix1",
		related,
		attachmentEntity("application/pdf", "report.pdf", pdf),
	)
	raw := buildRawMessage("=?UTF-8?B?5L2g5aW9?=", "Alice <alice@example.com>", "me@example.org", "", "", "<fwd1@example.com>", "<old@example.com>", "Mon, 02 Mar 2026 09:00:00 +0000", mixed)
	p := &fakeProvider{raw: map[string][]byte{"p1": raw}}
	env.providers.set("mb1", p)

	d, err := env.svc.CreateFromMessage(ctx, "", domain.MessageID("mb1", "p1"), ActionForward, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if d.Subject != "Fwd: 你好" {
		t.Fatalf("decoded subject = %q", d.Subject)
	}
	if len(d.To) != 0 || len(d.Cc) != 0 || len(d.Bcc) != 0 {
		t.Fatalf("forward must leave recipients empty: %+v %+v %+v", d.To, d.Cc, d.Bcc)
	}
	if d.InReplyTo != "" || d.References != "" {
		t.Fatalf("forward must not set reply references: %q %q", d.InReplyTo, d.References)
	}
	// Safe formatting, links, lists and tables survive; active/remote removed.
	for _, want := range []string{"<h2>Report</h2>", `<a href="https://example.com/page">Example link</a>`, "<ul>", "<li>alpha</li>", "<table>", "<th>Name</th>", "blockquote"} {
		if !strings.Contains(d.BodyHTML, want) {
			t.Errorf("quoted HTML missing %q: %s", want, d.BodyHTML)
		}
	}
	for _, bad := range []string{"script", "alert(", "style", "tracker.example", "javascript:", "<form", "cid:logo1", "cid:missing", "data:image"} {
		if strings.Contains(d.BodyHTML, bad) {
			t.Errorf("quoted HTML retained forbidden %q: %s", bad, d.BodyHTML)
		}
	}
	// Remote/missing images replaced by alt text; embedded image copied once.
	if !strings.Contains(d.BodyHTML, "Tracker") || !strings.Contains(d.BodyHTML, "Missing") {
		t.Fatalf("remote/missing image alt text missing: %s", d.BodyHTML)
	}
	if strings.Count(d.BodyHTML, `data-upload-id="`) != 2 {
		t.Fatalf("both references to the embedded image should remain: %s", d.BodyHTML)
	}
	if len(d.InlineUploadIDs) != 1 {
		t.Fatalf("InlineUploadIDs = %+v", d.InlineUploadIDs)
	}
	imgUp, err := env.svc.UploadInfo(ctx, d.InlineUploadIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if !imgUp.Inline || imgUp.Filename != "logo.png" || imgUp.ContentType != "image/png" || imgUp.DraftID != d.ID || imgUp.Size != int64(len(logo)) {
		t.Fatalf("quoted image upload = %+v", imgUp)
	}
	// Forwarded ordinary attachment is copied into a draft upload.
	if len(d.AttachmentIDs) != 1 {
		t.Fatalf("AttachmentIDs = %+v", d.AttachmentIDs)
	}
	attUp, err := env.svc.UploadInfo(ctx, d.AttachmentIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if attUp.Inline || attUp.Filename != "report.pdf" || attUp.ContentType != "application/pdf" || attUp.Size != int64(len(pdf)) {
		t.Fatalf("forwarded attachment upload = %+v", attUp)
	}
	content, err := env.svc.GetUploadContent(ctx, attUp.ID)
	if err == nil {
		_ = content.Reader.Close()
		t.Fatal("attachment upload must not be served inline")
	}
}

func TestCreateFromMessageHostileHTMLFallbackAndEscaping(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	// Text-only message with HTML-like content: fallback quote must be escaped.
	rawText := buildRawMessage("Plain", "Alice <alice@example.com>", "me@example.org", "", "", "<t1@example.com>", "", "",
		textEntity("text/plain", "<script>alert(1)</script> & <b>not bold</b>"))
	p := &fakeProvider{raw: map[string][]byte{"p1": rawText}}
	env.providers.set("mb1", p)
	d, err := env.svc.CreateFromMessage(ctx, "mb1", domain.MessageID("mb1", "p1"), ActionReply, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(d.BodyHTML, "<script") || strings.Contains(d.BodyHTML, "<b>") {
		t.Fatalf("plain text interpreted as HTML: %s", d.BodyHTML)
	}
	if !strings.Contains(d.BodyHTML, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("escaped fallback missing: %s", d.BodyHTML)
	}

	// Hostile HTML body: sanitizer keeps safe content only.
	hostile := `<html><head><style>p{color:red}</style></head><body onload="x()">
<p style="color: #112233; background: url(javascript:alert(1)); text-align: center" onclick="evil()">Hello <b>bold</b></p>
<a href="https://ok.example/path" onmouseover="x">ok</a>
<a href="javascript:alert(1)">bad</a>
<img src="https://tracker.example/p.png" alt="Pixel">
<form action="https://phish.example"><input value="secret"></form>
<script>alert("bad")</script>
</body></html>`
	rawHTML := buildRawMessage("HTML", "Alice <alice@example.com>", "me@example.org", "", "", "<h1@example.com>", "", "",
		multipartEntity("alternative", "ha", textEntity("text/plain", "fallback text"), textEntity("text/html", hostile)))
	p.raw["p2"] = rawHTML
	d2, err := env.svc.CreateFromMessage(ctx, "mb1", domain.MessageID("mb1", "p2"), ActionReply, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"onclick", "onmouseover", "onload", "javascript:", "phish.example", "secret", "<script", "<form", "<style", "tracker.example"} {
		if strings.Contains(d2.BodyHTML, bad) {
			t.Errorf("hostile HTML retained %q: %s", bad, d2.BodyHTML)
		}
	}
	for _, good := range []string{"Hello <b>bold</b>", `href="https://ok.example/path"`, "Pixel", "color: #112233", "text-align: center"} {
		if !strings.Contains(d2.BodyHTML, good) {
			t.Errorf("safe content missing %q: %s", good, d2.BodyHTML)
		}
	}
}

func TestCreateFromMessageNewAndErrors(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	env.addMailbox(t, "mb2", "other@example.org", "Other", domain.ProviderGmail)
	ctx := context.Background()

	// New without mailbox or default is a validation error requiring selection.
	_, err := env.svc.CreateFromMessage(ctx, "", "", ActionNew, ModeRich)
	if err == nil || findFieldError(t, err, "mailboxId") == nil {
		t.Fatalf("err = %v, want mailboxId validation", err)
	}
	// Default mailbox resolves.
	env.settings.setGlobal(t, settings.KeyDefaultMailbox, "mb2")
	env.settings.setGlobal(t, settings.KeySignature, map[string]any{"html": "<p>Sig</p>", "text": "Sig", "inlineUploadIds": []string{}})
	d, err := env.svc.CreateFromMessage(ctx, "", "", ActionNew, "")
	if err != nil {
		t.Fatal(err)
	}
	wantSig := `<div data-mail-signature="auto" class="mail-signature-block"><p>Sig</p></div>`
	if d.MailboxID != "mb2" || !d.SignatureAuto || d.BodyHTML != wantSig || d.Subject != "" {
		t.Fatalf("new draft = %+v", d)
	}
	// Explicit mailbox overrides default.
	d2, err := env.svc.CreateFromMessage(ctx, "mb1", "", ActionNew, ModePlain)
	if err != nil {
		t.Fatal(err)
	}
	if d2.MailboxID != "mb1" || d2.Mode != ModePlain || d2.BodyText != "Sig" || d2.BodyHTML != "" {
		t.Fatalf("new plain draft = %+v", d2)
	}

	// Invalid action, mode, message id, mailbox mismatch.
	if _, err := env.svc.CreateFromMessage(ctx, "mb1", "", "bogus", ""); err == nil || findFieldError(t, err, "action") == nil {
		t.Fatalf("bad action err = %v", err)
	}
	if _, err := env.svc.CreateFromMessage(ctx, "mb1", "", ActionNew, "html"); err == nil || findFieldError(t, err, "mode") == nil {
		t.Fatalf("bad mode err = %v", err)
	}
	p := &fakeProvider{raw: map[string][]byte{"p1": basicAltMessage()}}
	env.providers.set("mb1", p)
	if _, err := env.svc.CreateFromMessage(ctx, "mb1", "not-an-id", ActionReply, ""); err == nil || findFieldError(t, err, "messageId") == nil {
		t.Fatalf("bad message id err = %v", err)
	}
	mid := domain.MessageID("mb1", "p1")
	if _, err := env.svc.CreateFromMessage(ctx, "mb2", mid, ActionReply, ""); err == nil || findFieldError(t, err, "mailboxId") == nil {
		t.Fatalf("mailbox mismatch err = %v", err)
	}
	// Provider fetch failure surfaces as an error.
	p.raw = map[string][]byte{}
	if _, err := env.svc.CreateFromMessage(ctx, "mb1", mid, ActionReply, ""); err == nil {
		t.Fatal("expected fetch error")
	}
	if _, _, err := env.svc.GetDraft(ctx, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("empty id err = %v", err)
	}
	_ = fmt.Sprintf("%s", d.ID)
}
