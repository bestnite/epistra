package reader

import (
	"encoding/base64"
	"strings"
	"testing"
)

var testPNG, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func hostileRelatedRaw() []byte {
	html := `<html><head><title>Ignored title</title>
<base href="https://evil.example/">
<link rel="preload" href="https://cdn.example/preload.js">
<meta http-equiv="refresh" content="0;url=https://evil.example">
<style>@import url("https://evil.example/x.css"); body{background:url(https://evil.example/bg.png)}</style>
<script>alert("xss")</script>
</head><body background="https://evil.example/bg.jpg">
<h1>Digest</h1>
<div style="background:url(https://evil.example/bg2.png)" onclick="alert(1)" id="x" class="c">
<p>See <a href="https://bank.example/login">https://evil.example/</a> and <a href="https://safe.example/page?q=1">safe page</a>.</p>
<p>Call <a href="mailto:list@example.com?subject=help">mail</a> or <a href="javascript:alert(1)">bad link</a>.</p>
<p>Numeric: <a href="http://2130706433/admin">login</a></p>
<iframe src="https://evil.example/frame"></iframe>
<form action="https://evil.example/post"><input name="p" value="secret"><button>Go</button></form>
<svg><script>alert(2)</script><a xlink:href="https://evil.example/svg">svg</a></svg>
<math><mi>x</mi></math>
<template><script>alert(3)</script></template>
<noscript><img src="https://evil.example/noscript.png"></noscript>
<video poster="https://evil.example/poster.jpg" src="https://evil.example/v.mp4"><source src="https://evil.example/v2.mp4"></video>
<audio src="https://evil.example/a.mp3"></audio>
<picture><source srcset="https://cdn.example/pic.webp 1x"><img src="https://cdn.example/pic.png" srcset="https://cdn.example/pic2.png 2x" alt="Hero"></picture>
<img src="https://track.example/open?token=SECRET" alt="Tracker" onerror="alert(4)" width="1" height="1">
<p>Logo: <img src="cid:logo@example" alt="Logo"></p>
<p>Missing: <img src="cid:missing@example" alt="Missing Logo"></p>
<p>Bad: <img src="cid:bad@example" alt="Bad Logo"></p>
<table border="1" style="width:100%"><tr><th colspan="2">Head</th></tr><tr><td>Cell <b>bold</b></td><td>Other</td></tr></table>
<blockquote><p>Quoted <a href="https://quoted.example/unsubscribe">unsubscribe</a> <img src="https://quoted.example/pixel.gif" alt="Quoted pixel"></p></blockquote>
</div>
</body></html>`
	var b strings.Builder
	b.WriteString("From: =?UTF-8?Q?Newsletter?= <news@example.com>\r\n")
	b.WriteString("To: me@example.org\r\n")
	b.WriteString("Subject: Weekly digest\r\n")
	b.WriteString("Date: Tue, 15 Apr 2025 10:30:00 +0800\r\n")
	b.WriteString("Message-ID: <digest@example.com>\r\n")
	b.WriteString("List-ID: Digest <digest.example.com>\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: multipart/related; boundary=\"rel\"; type=\"text/html\"\r\n\r\n")
	b.WriteString("--rel\r\nContent-Type: text/html; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n")
	b.WriteString(html)
	b.WriteString("\r\n--rel\r\nContent-Type: image/png; name=\"logo.png\"\r\nContent-ID: <logo@example>\r\nContent-Disposition: inline; filename=\"logo.png\"\r\nContent-Transfer-Encoding: base64\r\n\r\n")
	b.WriteString(base64.StdEncoding.EncodeToString(testPNG))
	b.WriteString("\r\n--rel\r\nContent-Type: image/png; name=\"bad.png\"\r\nContent-ID: <bad@example>\r\nContent-Disposition: inline; filename=\"bad.png\"\r\nContent-Transfer-Encoding: base64\r\n\r\n")
	b.WriteString(b64("<html>not a png</html>"))
	b.WriteString("\r\n--rel--\r\n")
	return []byte(b.String())
}

func TestSanitizeHostileHTMLAndRemotePlaceholders(t *testing.T) {
	e := newTestEnv(t, hostileRelatedRaw(), baseCaps())
	d := e.detail("html")
	v := d.Viewer
	htmlOut := v.HTML

	// Active and remote-fetching constructs are stripped.
	forbidden := []string{
		"<script", "alert(", "onerror", "onclick", "javascript:", "<iframe", "<form", "<input", "<button",
		"<svg", "<math", "<template", "<noscript", "<video", "<audio", "<source", "<link", "<base", "<meta",
		"<style", "@import", "url(", "background=", "srcset", "Ignored title", "evil.example/x.css",
		"evil.example/bg", "evil.example/frame", "evil.example/post", "evil.example/poster",
		"evil.example/v.mp4", "evil.example/a.mp3", "evil.example/noscript.png", "evil.example/svg",
		"track.example", "SECRET", "cdn.example/pic.png", "quoted.example/pixel.gif",
	}
	for _, bad := range forbidden {
		if strings.Contains(htmlOut, bad) {
			t.Errorf("sanitized HTML still contains %q\n%s", bad, htmlOut)
		}
	}
	// No href survives in HTML; links are placeholders.
	if strings.Contains(htmlOut, "href=") {
		t.Errorf("sanitized HTML contains href: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, `<img data-mail-image-id="1" alt="Hero">`) {
		t.Errorf("missing hero placeholder: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, `<img data-mail-image-id="2" alt="Tracker" width="1" height="1">`) {
		t.Errorf("missing tracker placeholder: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, `<img data-mail-image-id="3" alt="Quoted pixel">`) {
		t.Errorf("missing quoted placeholder: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, `<a data-mail-link-id="1">https://evil.example/</a>`) {
		t.Errorf("mismatch link placeholder wrong: %s", htmlOut)
	}
	if strings.Contains(htmlOut, "Go") || strings.Contains(htmlOut, `value="secret"`) {
		t.Errorf("form content leaked: %s", htmlOut)
	}
	// Inline cid image becomes a validated data URI.
	if !strings.Contains(htmlOut, `src="data:image/png;base64,`+base64.StdEncoding.EncodeToString(testPNG)+`"`) {
		t.Errorf("inline cid png missing from HTML: %s", htmlOut)
	}
	if strings.Contains(htmlOut, "cid:") {
		t.Errorf("cid reference leaked: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, "Missing Logo") || !strings.Contains(htmlOut, "Bad Logo") {
		t.Errorf("missing/invalid cid alt text lost: %s", htmlOut)
	}
	if strings.Count(htmlOut, "<img") != 4 { // 2 remote, 1 quoted remote, 1 embedded png
		t.Errorf("unexpected img count in HTML: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, `<th colspan="2">Head</th>`) {
		t.Errorf("table structure lost: %s", htmlOut)
	}
	if !strings.Contains(htmlOut, `<table style="width: 100%;" border="1">`) {
		t.Errorf("safe table presentation lost: %s", htmlOut)
	}
	if strings.Contains(htmlOut, "evil.example/bg2") || strings.Contains(htmlOut, " class=") || strings.Contains(htmlOut, ` id="`) {
		t.Errorf("hostile style or identity attributes survived: %s", htmlOut)
	}

	// Simplified view drops images and styling but keeps structure and safe links.
	simplified := v.SimplifiedHTML
	if strings.Contains(simplified, "<img") || strings.Contains(simplified, "data:image") {
		t.Errorf("simplified HTML contains images: %s", simplified)
	}
	if strings.Contains(simplified, "href=") || strings.Contains(simplified, " style=") || strings.Contains(simplified, " class=") ||
		strings.Contains(simplified, ` id="`) || strings.Contains(simplified, " border=") {
		t.Errorf("simplified HTML contains presentation attributes: %s", simplified)
	}
	if !strings.Contains(simplified, `<a data-mail-link-id="1">`) || !strings.Contains(simplified, `<a data-mail-link-id="2">`) {
		t.Errorf("simplified HTML lost link placeholders: %s", simplified)
	}
	if !strings.Contains(simplified, "<table>") || !strings.Contains(simplified, `<th colspan="2">Head</th>`) {
		t.Errorf("simplified HTML lost table structure: %s", simplified)
	}
	if !strings.Contains(simplified, "<h1>Digest</h1>") {
		t.Errorf("simplified HTML lost heading: %s", simplified)
	}

	// Links array: invalid schemes removed; mismatch/numeric/userinfo flagged.
	if len(v.Links) != 5 {
		t.Fatalf("links = %+v", v.Links)
	}
	l1 := v.Links[0]
	if l1.ID != 1 || l1.ActualHost != "bank.example" || !l1.HostMismatch || l1.DisplayHost != "evil.example" || !l1.Suspicious {
		t.Errorf("mismatch link = %+v", l1)
	}
	l2 := v.Links[1]
	if l2.ID != 2 || l2.ActualHost != "safe.example" || l2.DisplayHost != "" || l2.HostMismatch || l2.Suspicious || l2.Scheme != "https" {
		t.Errorf("safe link = %+v", l2)
	}
	if l2.Href != "https://safe.example/page?q=1" || l2.Text != "safe page" {
		t.Errorf("safe link href/text = %+v", l2)
	}
	l3 := v.Links[2]
	if l3.Scheme != "mailto" || l3.ActualHost != "" || l3.Suspicious || l3.Href != "mailto:list@example.com?subject=help" {
		t.Errorf("mailto link = %+v", l3)
	}
	l4 := v.Links[3]
	if l4.ID != 4 || !l4.NumericHost || !l4.Suspicious || l4.ActualHost != "2130706433" {
		t.Errorf("numeric link = %+v", l4)
	}
	l5 := v.Links[4]
	if l5.ID != 5 || l5.ActualHost != "quoted.example" || l5.Href != "https://quoted.example/unsubscribe" {
		t.Errorf("quoted link = %+v", l5)
	}
	// "bad link" (javascript:) was unwrapped, not linked.
	for _, l := range v.Links {
		if strings.Contains(l.Href, "javascript") {
			t.Errorf("javascript href survived: %+v", l)
		}
	}
	if !strings.Contains(htmlOut, "bad link") {
		t.Errorf("anchor text for dropped javascript link should remain")
	}

	// Remote policy: default block; blocked URLs never exposed.
	if !v.Remote.Blocked || v.Remote.DefaultPolicy != "block" {
		t.Errorf("remote = %+v", v.Remote)
	}
	if len(v.Remote.Images) != 3 {
		t.Fatalf("remote images = %+v", v.Remote.Images)
	}
	for _, img := range v.Remote.Images {
		if !img.Blocked || img.URL != "" {
			t.Errorf("blocked image leaked URL or not blocked: %+v", img)
		}
	}
	if v.Remote.Images[2].Reason != "quoted" {
		t.Errorf("quoted image reason = %q", v.Remote.Images[2].Reason)
	}
	if len(v.Remote.Sites) != 3 {
		t.Fatalf("sites = %+v", v.Remote.Sites)
	}
	for _, site := range v.Remote.Sites {
		if site.Count != 1 || site.Host == "" || strings.Contains(site.Origin, "/x") || site.Decision != "block" {
			t.Errorf("site = %+v", site)
		}
	}
	if v.Remote.Sites[0].Host != "cdn.example" || v.Remote.Sites[1].Host != "track.example" || v.Remote.Sites[2].Host != "quoted.example" {
		t.Errorf("site hosts = %+v", v.Remote.Sites)
	}
	if v.Remote.Sites[2].Eligible {
		t.Errorf("quoted site should not be eligible: %+v", v.Remote.Sites[2])
	}

	// Plain text is derived from sanitized HTML and never carries remote URLs.
	if !strings.Contains(v.PlainText, "Digest") || !strings.Contains(v.PlainText, "safe page") {
		t.Errorf("plain text = %q", v.PlainText)
	}
	for _, bad := range []string{"track.example", "SECRET", "bank.example", "evil.example/x.css", "cdn.example"} {
		if strings.Contains(v.PlainText, bad) {
			t.Errorf("plain text leaked %q: %s", bad, v.PlainText)
		}
	}

	// Top-level headers only, ordered, inert.
	foundSubject := false
	for _, h := range v.Headers {
		if strings.EqualFold(h.Name, "Content-Id") {
			t.Errorf("part header leaked into viewer headers: %+v", h)
		}
		if h.Name == "Subject" {
			foundSubject = true
			if h.Value != "Weekly digest" {
				t.Errorf("subject header = %q", h.Value)
			}
		}
	}
	if !foundSubject || v.Headers[0].Name != "From" {
		t.Errorf("headers = %+v", v.Headers)
	}

	// Metadata and attachments.
	if d.Message.MailboxName != "Personal" || d.Message.MailboxEmail != "me@example.org" || d.Message.Cached {
		t.Errorf("message info = %+v", d.Message)
	}
	if d.Message.ListID != "digest.example.com" || d.Message.Subject != "Weekly digest" {
		t.Errorf("message meta = %+v", d.Message.MessageMeta)
	}
	if d.Message.FromAddress != "news@example.com" || d.Message.FromName != "Newsletter" {
		t.Errorf("from meta = %+v", d.Message.MessageMeta)
	}
	foundInline := false
	for _, a := range v.Attachments {
		if a.PartID == "p2" && a.Inline && a.Filename == "logo.png" && a.ContentType == "image/png" {
			foundInline = true
		}
		if a.PartID == "p1" {
			t.Errorf("body part listed as attachment: %+v", a)
		}
	}
	if !foundInline {
		t.Errorf("inline image attachment metadata missing: %+v", v.Attachments)
	}

	// Passive processing must not touch the network, mark read, write cache or
	// call DKIM. The only provider use is FetchRaw/Capabilities.
	if e.poster.count() != 0 || e.dkimCount() != 0 || e.sender.count() != 0 {
		t.Errorf("passive Detail triggered network/dkim/send: poster=%d dkim=%d sender=%d", e.poster.count(), e.dkimCount(), e.sender.count())
	}
	if e.store.messageWrite != 0 || e.store.flagUpdates != 0 || e.provider.mutates != 0 {
		t.Errorf("passive Detail mutated store/provider: writes=%d flags=%d mutates=%d", e.store.messageWrite, e.store.flagUpdates, e.provider.mutates)
	}
	if e.provider.fetches != 1 {
		t.Errorf("provider FetchRaw calls = %d", e.provider.fetches)
	}
}

func TestSanitizePreservesSafePresentationAndDropsActiveCSS(t *testing.T) {
	html := `<html><body bgcolor="#f4f4f4" style="margin: 0; padding: 0; background-image: url(https://track.example/bg.png)">
<center><table width="600" align="center" border="0" cellpadding="0" cellspacing="0" bgcolor="#ffffff" style="width: 600px; border-collapse: collapse; font-family: &quot;Segoe UI&quot;, Arial, sans-serif;">
<tr><td width="240" align="left" valign="top" bgcolor="#1b2838" style="width: 240px; padding: 12px 16px; color: #123456; line-height: 1.5; text-align: center; border: 0; background: #ffffff url(https://track.example/pixel.png); position: fixed; behavior: url(x.htc); width: expression(alert(1));">
<a href="https://store.steampowered.com/account/history/" style="color: #66c0f4; text-decoration: none;">History</a>
<img src="https://cdn.example/logo.png" width="176" height="44" alt="Steam" style="display: block; border: 0; width: 176px; height: 44px;">
<font color="#c7d5e0" face="Arial" size="3">Receipt</font>
</td></tr></table></center></body></html>`
	raw := []byte("From: Steam <noreply@example.com>\r\nTo: me@example.org\r\nSubject: Receipt\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + html)
	e := newTestEnv(t, raw, baseCaps())
	d := e.detail("html")
	out := d.Viewer.HTML

	for _, want := range []string{
		`<div style="margin: 0; padding: 0; background-color: #f4f4f4;">`,
		`<table style="width: 600px; border-collapse: collapse; font-family: &#34;Segoe UI&#34;, Arial, sans-serif;" align="center" width="600" bgcolor="#ffffff" border="0" cellpadding="0" cellspacing="0">`,
		`<td style="width: 240px; padding: 12px 16px; color: #123456; line-height: 1.5; text-align: center; border: 0;" align="left" valign="top" width="240" bgcolor="#1b2838">`,
		`<a data-mail-link-id="1" style="color: #66c0f4; text-decoration: none;">History</a>`,
		`<img data-mail-image-id="1" alt="Steam" style="display: block; border: 0; width: 176px; height: 44px;" width="176" height="44">`,
		`<font color="#c7d5e0" face="Arial" size="3">Receipt</font>`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	for _, bad := range []string{
		"track.example", "url(", "expression", "behavior", "position:", "background-image", "href=", ` class="`, ` id="`, "onclick",
	} {
		if strings.Contains(out, bad) {
			t.Errorf("unsafe content %q survived: %s", bad, out)
		}
	}
	// Simplified view still strips every presentation attribute.
	if strings.Contains(d.Viewer.SimplifiedHTML, " style=") || strings.Contains(d.Viewer.SimplifiedHTML, " width=") ||
		strings.Contains(d.Viewer.SimplifiedHTML, " bgcolor=") || strings.Contains(d.Viewer.SimplifiedHTML, " align=") {
		t.Errorf("simplified view kept presentation: %s", d.Viewer.SimplifiedHTML)
	}
}

func TestSanitizeNoRemoteImagesAndTextViews(t *testing.T) {
	raw := []byte("From: sender@example.com\r\nTo: me@example.org\r\nSubject: Plain hello\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello\nworld\r\n")
	e := newTestEnv(t, raw, baseCaps())
	e.settings.setStr("mb1", "reading.mode", "text")
	d := e.detail("")
	if d.Viewer.SelectedMode != "text" {
		t.Errorf("selected mode = %q", d.Viewer.SelectedMode)
	}
	if len(d.Viewer.Modes) != 3 || d.Viewer.Modes[0] != "html" || d.Viewer.Modes[1] != "simplified" || d.Viewer.Modes[2] != "text" {
		t.Errorf("modes = %+v", d.Viewer.Modes)
	}
	if d.Viewer.HTML != "<p>Hello<br>world</p>" || d.Viewer.SimplifiedHTML != d.Viewer.HTML {
		t.Errorf("text-only HTML views = %q / %q", d.Viewer.HTML, d.Viewer.SimplifiedHTML)
	}
	if !strings.Contains(d.Viewer.PlainText, "Hello") || !strings.Contains(d.Viewer.PlainText, "world") {
		t.Errorf("plain text = %q", d.Viewer.PlainText)
	}
	if d.Viewer.Remote.Blocked || len(d.Viewer.Remote.Images) != 0 || len(d.Viewer.Remote.Sites) != 0 {
		t.Errorf("text-only remote = %+v", d.Viewer.Remote)
	}
	if d.Viewer.CanDownloadEML != true {
		t.Errorf("canDownloadEml = %v", d.Viewer.CanDownloadEML)
	}
	// Explicit mode overrides the setting without persisting it.
	d2 := e.detail("simplified")
	if d2.Viewer.SelectedMode != "simplified" {
		t.Errorf("requested mode = %q", d2.Viewer.SelectedMode)
	}
	if got, _ := e.settings.String(nil, "mb1", "reading.mode"); got != "text" {
		t.Errorf("reading.mode changed to %q", got)
	}
}

func TestSanitizeTextOnlyEscapesMarkupAndKeepsParagraphs(t *testing.T) {
	raw := []byte("From: sender@example.com\r\nTo: me@example.org\r\nSubject: Plain markup\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" +
		"First <script>alert(1)</script> & line\r\nsecond line\r\n\r\nNext paragraph\r\n")
	e := newTestEnv(t, raw, baseCaps())
	d := e.detail("")
	want := "<p>First &lt;script&gt;alert(1)&lt;/script&gt; &amp; line<br>second line</p>\n<p>Next paragraph</p>"
	if d.Viewer.HTML != want {
		t.Errorf("html = %q, want %q", d.Viewer.HTML, want)
	}
	if d.Viewer.SimplifiedHTML != want {
		t.Errorf("simplified html = %q, want %q", d.Viewer.SimplifiedHTML, want)
	}
	if strings.Contains(d.Viewer.HTML, "<script>") {
		t.Errorf("plain text markup was interpreted: %s", d.Viewer.HTML)
	}
	if !strings.Contains(d.Viewer.PlainText, "First <script>alert(1)</script> & line") {
		t.Errorf("plain text = %q", d.Viewer.PlainText)
	}
}

func TestSimplifiedViewDropsHiddenAndEmptyLayout(t *testing.T) {
	html := `<html><body>
<div style="display:none;font-size:1px">We have a few more exciting updates for you this year! <a href="https://hidden.example/preheader">open</a></div>
<div>Visible intro</div>
<div>&#x034f; &#x200c; &nbsp; &#x200c; &nbsp;</div>
<table><tr><td>&nbsp;</td><td>&nbsp;</td></tr><tr><td><br></td></tr><tr><td><p>Real cell</p></td></tr></table>
<div><span></span><p></p><ul><li> </li></ul></div>
<p>Line one<br><br><br>Line two<br></p>
<p>Kept <span style="visibility:hidden">ghost1</span><span aria-hidden="true">ghost2</span><span hidden>ghost3</span></p>
<a href="https://visible.example/page">Visible link</a>
</body></html>`
	raw := []byte("From: sender@example.com\r\nTo: me@example.org\r\nSubject: Layout\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + html)
	e := newTestEnv(t, raw, baseCaps())
	d := e.detail("html")
	simplified := d.Viewer.SimplifiedHTML

	if strings.Contains(simplified, "exciting updates") || strings.Contains(simplified, "hidden.example") {
		t.Errorf("hidden preheader leaked into simplified view: %s", simplified)
	}
	for _, bad := range []string{"ghost1", "ghost2", "ghost3", "\u00a0", "\u034f", "\u200c"} {
		if strings.Contains(simplified, bad) {
			t.Errorf("simplified view kept invisible content %q: %s", bad, simplified)
		}
	}
	for _, want := range []string{"Visible intro", "Real cell", "Line one<br>Line two", "Kept", "Visible link"} {
		if !strings.Contains(simplified, want) {
			t.Errorf("simplified view lost %q: %s", want, simplified)
		}
	}
	if strings.Count(simplified, "<tr>") != 1 {
		t.Errorf("empty table rows survived: %s", simplified)
	}
	if strings.Contains(simplified, "<span></span>") || strings.Contains(simplified, "<p></p>") {
		t.Errorf("empty containers survived: %s", simplified)
	}
	if !strings.Contains(simplified, `<a data-mail-link-id="2">Visible link</a>`) {
		t.Errorf("simplified link numbering drifted from full view: %s", simplified)
	}
	if !strings.Contains(d.Viewer.HTML, "exciting updates") {
		t.Errorf("full view should keep hidden markup: %s", d.Viewer.HTML)
	}
}

func TestSanitizeLinkHeuristics(t *testing.T) {
	html := `<p>
<a href="https://example.com/x">https://example.com/x</a>
<a href="https://evil.example/login">https://bank.example/</a>
<a href="http://127.0.0.1/admin">127.0.0.1</a>
<a href="https://user@good.example/">good.example</a>
<a href="mailto:help@example.com">help@example.com</a>
<a href="//proto.example/path">proto.example</a>
</p>`
	raw := []byte("From: sender@example.com\r\nTo: me@example.org\r\nSubject: Links\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + html)
	e := newTestEnv(t, raw, baseCaps())
	d := e.detail("html")
	links := d.Viewer.Links
	if len(links) != 6 {
		t.Fatalf("links = %+v", links)
	}
	if links[0].HostMismatch || links[0].Suspicious || links[0].DisplayHost != "example.com" || links[0].ActualHost != "example.com" {
		t.Errorf("same-host link = %+v", links[0])
	}
	if !links[1].HostMismatch || !links[1].Suspicious || links[1].DisplayHost != "bank.example" || links[1].ActualHost != "evil.example" {
		t.Errorf("mismatch link = %+v", links[1])
	}
	if !links[2].NumericHost || !links[2].Suspicious || links[2].DisplayHost != "127.0.0.1" {
		t.Errorf("numeric link = %+v", links[2])
	}
	if !links[3].Suspicious || !links[3].HostMismatch && links[3].ActualHost != "good.example" {
		t.Errorf("userinfo link = %+v", links[3])
	}
	if links[4].Scheme != "mailto" || links[4].Suspicious || links[4].HostMismatch {
		t.Errorf("mailto link = %+v", links[4])
	}
	if links[5].Href != "https://proto.example/path" || links[5].ActualHost != "proto.example" || links[5].DisplayHost != "proto.example" {
		t.Errorf("protocol-relative link = %+v", links[5])
	}
}
