package compose

import (
	"context"
	"strings"
	"testing"

	"mail/internal/domain"
	"mail/internal/settings"
)

const fullDocSample = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<title>Title</title>
<style>.card { color: #123456; } p { font-family: Georgia; }</style>
</head>
<body class="mail-body">
<div class="card" style="padding: 12px">Hello <strong>bold</strong></div>
<p><img data-upload-id="OLD" alt="Logo" class="inline-logo"></p>
<img src="https://cdn.example/ext.png" alt="External">
<script>alert("bad")</script>
</body>
</html>`

func TestFullHTMLDocumentDraftPreserved(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	img := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "logo.png", "image/png", true)
	doc := strings.ReplaceAll(fullDocSample, "OLD", img.ID)

	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Mode:      ModeRich,
		Subject:   "Full doc",
		BodyHTML:  doc,
	})
	if err != nil {
		t.Fatal(err)
	}
	// No signature configured: the complete document is stored verbatim.
	if d.BodyHTML != doc {
		t.Fatalf("CreateDraft altered full document:\n got: %s\nwant: %s", d.BodyHTML, doc)
	}
	if len(d.InlineUploadIDs) != 1 || d.InlineUploadIDs[0] != img.ID {
		t.Fatalf("inline uploads from full document = %+v", d.InlineUploadIDs)
	}

	updatedDoc := strings.Replace(doc, "Hello <strong>bold</strong>", "Updated <em>text</em>", 1)
	updated, err := env.svc.UpdateDraft(ctx, d.ID, d.Version, DraftInput{
		MailboxID: "mb1",
		Mode:      ModeRich,
		Subject:   "Full doc",
		BodyHTML:  updatedDoc,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.BodyHTML != updatedDoc {
		t.Fatalf("UpdateDraft altered full document:\n got: %s", updated.BodyHTML)
	}
	got, _, err := env.svc.GetDraft(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.BodyHTML != updatedDoc {
		t.Fatalf("stored full document changed: %s", got.BodyHTML)
	}
}

func TestHTMLUploadIDsFindsFullDocumentImages(t *testing.T) {
	doc := `<html><head><style>.x{}</style></head><body><img data-upload-id="up-1" alt="a"><p><img data-upload-id="up-2"></p></body></html>`
	ids := htmlUploadIDs(doc)
	if len(ids) != 2 || ids[0] != "up-1" || ids[1] != "up-2" {
		t.Fatalf("htmlUploadIDs(full doc) = %+v", ids)
	}
	// Fragment semantics stay unchanged.
	fragIDs := htmlUploadIDs(`<p><img data-upload-id="up-3"></p>`)
	if len(fragIDs) != 1 || fragIDs[0] != "up-3" {
		t.Fatalf("htmlUploadIDs(fragment) = %+v", fragIDs)
	}
}

func TestComposeBodyInsertionForFullDocument(t *testing.T) {
	doc := `<!DOCTYPE html><html lang="en"><head><style>p{color:red}</style></head><BODY><p>Body</p></BODY></html>`
	sig := `<div data-mail-signature="auto" class="mail-signature-block">SIG</div>`
	quote := `<p>QUOTE</p>`
	got, text := composeBodyWithSignature(ModeRich, doc, "", sig, quote, "")
	if text != "" {
		t.Fatalf("rich body text = %q", text)
	}
	if !strings.Contains(got, `<html lang="en">`) || !strings.Contains(got, `<style>p{color:red}</style>`) {
		t.Fatalf("head/style lost: %s", got)
	}
	bodyIdx := strings.Index(got, "Body")
	sigIdx := strings.Index(got, "SIG")
	quoteIdx := strings.Index(got, "QUOTE")
	closeIdx := strings.Index(strings.ToLower(got), "</body>")
	if bodyIdx < 0 || sigIdx < bodyIdx || quoteIdx < sigIdx || closeIdx < quoteIdx {
		t.Fatalf("sections out of order or after </body>: %s", got)
	}
	if !strings.Contains(got, "QUOTE</p></BODY>") {
		t.Fatalf("insertion not directly before </body>: %s", got)
	}

	// Missing </body> falls back to </html>.
	noBodyClose := `<html><body><p>Body</p></html>`
	got2, _ := composeBodyWithSignature(ModeRich, noBodyClose, "", sig, quote, "")
	if strings.Index(got2, "QUOTE") > strings.Index(got2, "</html>") || strings.Index(got2, "QUOTE") < 0 {
		t.Fatalf("fallback should insert before </html>: %s", got2)
	}
	// Missing closing tags appends at the end.
	noClose := `<html><body><p>Body</p>`
	got3, _ := composeBodyWithSignature(ModeRich, noClose, "", sig, "", "")
	if !strings.HasPrefix(got3, noClose) || !strings.HasSuffix(got3, sig) {
		t.Fatalf("fallback append failed: %s", got3)
	}
	// Fragment path still unchanged.
	frag, _ := composeBodyWithSignature(ModeRich, `<p>Body</p>`, "", sig, quote, "")
	if frag != "<p>Body</p>\n"+sig+"\n"+quote {
		t.Fatalf("fragment composition changed: %q", frag)
	}
}

func TestFullHTMLDocumentCreateDraftSignatureBeforeBodyClose(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	env.settings.setGlobal(t, settings.KeySignature, map[string]any{
		"html": "<p>SIG</p>",
		"text": "SIG",
	})
	ctx := context.Background()
	doc := `<!doctype html><html><head><style>.x{color:red}</style></head><body><p>Body</p></body></html>`
	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModeRich, Subject: "s", BodyHTML: doc})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(d.BodyHTML, `<head><style>.x{color:red}</style></head>`) {
		t.Fatalf("head/style lost: %s", d.BodyHTML)
	}
	sigIdx := strings.Index(d.BodyHTML, "SIG")
	closeIdx := strings.Index(strings.ToLower(d.BodyHTML), "</body>")
	if sigIdx < 0 || closeIdx < 0 || sigIdx > closeIdx {
		t.Fatalf("signature not before </body>: %s", d.BodyHTML)
	}
	if !strings.HasPrefix(d.BodyHTML, `<!doctype html>`) {
		t.Fatalf("doctype casing lost: %s", d.BodyHTML)
	}
}

func TestRemapUploadIDsInFullDocumentPreservesMarkup(t *testing.T) {
	doc := strings.ReplaceAll(fullDocSample, "OLD", "old-id")
	out, err := remapUploadIDsInHTML(doc, map[string]string{"old-id": "new-id"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`<!doctype html>`, `<html lang="zh-CN">`, `<head>`,
		`<style>.card { color: #123456; } p { font-family: Georgia; }</style>`,
		`<body class="mail-body">`, `data-upload-id="new-id"`,
		`<img src="https://cdn.example/ext.png" alt="External">`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("remapped full document missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "old-id") {
		t.Fatalf("old upload id survived: %s", out)
	}
	// Fragment path still uses the parsed-node replacement.
	frag, err := remapUploadIDsInHTML(`<p><img data-upload-id="old-id"></p>`, map[string]string{"old-id": "new-id"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(frag, `data-upload-id="new-id"`) {
		t.Fatalf("fragment remap failed: %s", frag)
	}
}

func TestConvertPreviewFullHTMLDocument(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	img := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "logo.png", "image/png", true)
	doc := strings.ReplaceAll(fullDocSample, "OLD", img.ID)

	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModeRich, Subject: "s", BodyHTML: doc})
	if err != nil {
		t.Fatal(err)
	}

	// rich -> rich returns the document verbatim, head/style included.
	rich, err := env.svc.ConvertPreview(ctx, d.ID, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if rich.HTML != d.BodyHTML {
		t.Fatalf("rich preview altered full document:\n%s", rich.HTML)
	}
	if !strings.Contains(rich.Text, "Hello") || strings.Contains(rich.Text, "alert") || strings.Contains(rich.Text, "color: #123456") {
		t.Fatalf("rich preview text wrong: %q", rich.Text)
	}

	// rich -> plain extracts body text and formatting stats, ignoring head/style/script.
	plain, err := env.svc.ConvertPreview(ctx, d.ID, ModePlain)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plain.Text, "Hello bold") {
		t.Fatalf("plain preview missing body text: %q", plain.Text)
	}
	for _, bad := range []string{"alert", "color: #123456", "font-family", "<style", "<html"} {
		if strings.Contains(plain.Text, bad) {
			t.Errorf("plain preview leaked %q: %q", bad, plain.Text)
		}
	}
	foundBold := false
	for _, lf := range plain.LostFormatting {
		if lf.Feature == "bold" && lf.Count == 1 {
			foundBold = true
		}
	}
	if !foundBold {
		t.Fatalf("lost formatting = %+v", plain.LostFormatting)
	}
	if len(plain.InlineImages) != 1 || plain.InlineImages[0].UploadID != img.ID {
		t.Fatalf("inline images = %+v", plain.InlineImages)
	}
	if got := plainFromHTML(doc); !strings.Contains(got, "Hello bold") || strings.Contains(got, "color: #123456") || strings.Contains(got, "alert") {
		t.Fatalf("plainFromHTML(full doc) = %q", got)
	}
}

func findMIMEPartByType(n *mimeNode, mediaType string) *mimeNode {
	if n.mediaType == mediaType {
		return n
	}
	for _, c := range n.children {
		if got := findMIMEPartByType(c, mediaType); got != nil {
			return got
		}
	}
	return nil
}

func TestMIMEFullHTMLDocumentSendPreservesHeadAndCid(t *testing.T) {
	env := newTestEnv(t)
	mb := env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	img := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "logo.png", "image/png", true)
	doc := strings.ReplaceAll(fullDocSample, "OLD", img.ID)

	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Mode:      ModeRich,
		Subject:   "Full doc",
		To:        []domain.Address{{Email: "alice@example.com"}},
		BodyHTML:  doc,
	})
	if err != nil {
		t.Fatal(err)
	}
	built, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now)
	if err != nil {
		t.Fatal(err)
	}
	root := parseMIMENode(t, built.frozen.Raw)
	if root.mediaType != "multipart/alternative" {
		t.Fatalf("top media type = %q", root.mediaType)
	}
	textPart := findMIMEPartByType(root, "text/plain")
	htmlPart := findMIMEPartByType(root, "text/html")
	if textPart == nil || htmlPart == nil {
		t.Fatalf("missing text/plain or text/html part")
	}
	htmlOut := string(htmlPart.decodedBody)
	for _, want := range []string{
		`<!doctype html>`, `<html lang="zh-CN">`, `<head>`,
		`<style>.card { color: #123456; } p { font-family: Georgia; }</style>`,
		`<body class="mail-body">`, `class="card"`, `padding: 12px`,
		`src="https://cdn.example/ext.png"`, `class="inline-logo"`,
		`src="cid:`, `<script>alert("bad")</script>`,
	} {
		if !strings.Contains(htmlOut, want) {
			t.Errorf("sent full document missing %q:\n%s", want, htmlOut)
		}
	}
	if strings.Contains(htmlOut, "data-upload-id") {
		t.Fatalf("data-upload-id leaked into sent document: %s", htmlOut)
	}
	related := findMIMEPartByType(root, "multipart/related")
	if related == nil {
		t.Fatalf("inline image did not produce multipart/related")
	}
	if findMIMEPartByType(related, "image/png") == nil {
		t.Fatalf("related part missing inline image")
	}
	// Plain alternative comes from the body only and ignores head/style/script.
	textOut := string(textPart.decodedBody)
	if !strings.Contains(textOut, "Hello bold") || !strings.Contains(textOut, "Logo") {
		t.Fatalf("plain alternative missing body text: %q", textOut)
	}
	for _, bad := range []string{"alert", "color: #123456", "font-family", "cdn.example"} {
		if strings.Contains(textOut, bad) {
			t.Errorf("plain alternative leaked %q: %q", bad, textOut)
		}
	}
	// Attachment/mixed path still works for a complete document.
	att := uploadBytes(t, env, "mb1", []byte("pdf-data"), "doc.pdf", "application/pdf", false)
	d.AttachmentIDs = []string{att.ID}
	built2, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now)
	if err != nil {
		t.Fatal(err)
	}
	if root2 := parseMIMENode(t, built2.frozen.Raw); root2.mediaType != "multipart/mixed" {
		t.Fatalf("attachment top media type = %q", root2.mediaType)
	}
}

func TestMIMEFragmentSendStillSanitizes(t *testing.T) {
	env := newTestEnv(t)
	mb := env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	frag := `<p class="x" style="font-family: Georgia" onclick="evil()">Hi <script>alert(1)</script><img src="https://tracker.example/p.png"></p>`
	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Mode:      ModeRich,
		Subject:   "frag",
		To:        []domain.Address{{Email: "alice@example.com"}},
		BodyHTML:  frag,
	})
	if err != nil {
		t.Fatal(err)
	}
	built, err := env.svc.buildOutgoingMessage(ctx, mb, d, env.now)
	if err != nil {
		t.Fatal(err)
	}
	root := parseMIMENode(t, built.frozen.Raw)
	htmlPart := findMIMEPartByType(root, "text/html")
	if htmlPart == nil {
		t.Fatal("missing text/html part")
	}
	htmlOut := string(htmlPart.decodedBody)
	if strings.Contains(htmlOut, "alert") || strings.Contains(htmlOut, "onclick") ||
		strings.Contains(htmlOut, "tracker.example") || strings.Contains(htmlOut, `class="x"`) ||
		strings.Contains(htmlOut, "font-family") {
		t.Fatalf("fragment sanitization regressed: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, "Hi") {
		t.Fatalf("fragment content lost: %s", htmlOut)
	}
}
