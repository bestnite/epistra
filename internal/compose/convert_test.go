package compose

import (
	"context"
	"strings"
	"testing"

	"mail/internal/domain"
)

func TestConvertPreviewRichToPlain(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	img := uploadBytes(t, env, "mb1", makePNG(t, 2, 3), "logo.png", "image/png", true)
	att := uploadBytes(t, env, "mb1", []byte("pdf"), "doc.pdf", "application/pdf", false)

	body := `<h1>Title</h1>` +
		`<p style="color: #ff0000; font-size: 12px; text-align: center">Hello <strong>bold</strong> <em>it</em> <u>u</u> <s>s</s> <a href="https://example.com/x">link</a></p>` +
		`<ul><li>one</li><li>two</li></ul>` +
		`<ol><li>first</li><li>second</li></ol>` +
		`<blockquote><p>quoted</p></blockquote>` +
		`<table><tr><th>H1</th><th>H2</th></tr><tr><td>a</td><td>b</td></tr></table>` +
		`<p><img data-upload-id="` + img.ID + `" alt="Logo"> <img src="https://tracker.example/p.png" alt="Remote"></p>` +
		`<script>alert("bad")</script>`

	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Subject: "S", BodyHTML: body, AttachmentIDs: []string{att.ID}})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := env.svc.ConvertPreview(ctx, d.ID, ModePlain)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Mode != ModePlain || preview.HTML != "" {
		t.Fatalf("preview mode/html = %q/%q", preview.Mode, preview.HTML)
	}
	for _, want := range []string{
		"Title", "Hello bold it u s link <https://example.com/x>",
		"- one", "- two", "1. first", "2. second",
		"> quoted", "H1 | H2", "a | b", "Logo", "Remote",
	} {
		if !strings.Contains(preview.Text, want) {
			t.Errorf("converted text missing %q:\n%s", want, preview.Text)
		}
	}
	if strings.Contains(preview.Text, "alert") {
		t.Errorf("script leaked into text: %s", preview.Text)
	}
	lost := map[string]int{}
	for _, lf := range preview.LostFormatting {
		lost[lf.Feature] = lf.Count
	}
	for _, feature := range []string{"bold", "italic", "underline", "strikethrough", "heading", "textColor", "fontSize", "alignment", "table"} {
		if lost[feature] != 1 {
			t.Errorf("lost %s = %d, want 1 (all=%+v)", feature, lost[feature], lost)
		}
	}
	if len(preview.InlineImages) != 1 {
		t.Fatalf("inlineImages = %+v", preview.InlineImages)
	}
	ii := preview.InlineImages[0]
	if ii.UploadID != img.ID || ii.Filename != "logo.png" || ii.Size != int64(len(makePNG(t, 2, 3))) || !ii.Available {
		t.Fatalf("inline image preview = %+v", ii)
	}
	// Existing attachments come first, then inline image candidates.
	if len(preview.MovedAttachmentIDs) != 2 || preview.MovedAttachmentIDs[0] != att.ID || preview.MovedAttachmentIDs[1] != img.ID {
		t.Fatalf("movedAttachmentIds = %+v", preview.MovedAttachmentIDs)
	}
	// No state change.
	after, _, _ := env.svc.GetDraft(ctx, d.ID)
	if after.Version != d.Version || after.Mode != ModeRich || after.BodyHTML != d.BodyHTML {
		t.Fatalf("ConvertPreview mutated draft: %+v", after)
	}
}

func TestConvertPreviewPlainToRichLiteral(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	text := "Hello <b>not bold</b>\n<script>alert(1)</script>\n\nSecond & third"
	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModePlain, BodyText: text})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := env.svc.ConvertPreview(ctx, d.ID, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Mode != ModeRich || preview.Text != text {
		t.Fatalf("preview = %+v", preview)
	}
	if strings.Contains(preview.HTML, "<b>") || strings.Contains(preview.HTML, "<script>") {
		t.Fatalf("text interpreted as HTML: %s", preview.HTML)
	}
	for _, want := range []string{"&lt;b&gt;not bold&lt;/b&gt;", "&lt;script&gt;alert(1)&lt;/script&gt;", "<br>", "Second &amp; third"} {
		if !strings.Contains(preview.HTML, want) {
			t.Errorf("html missing %q: %s", want, preview.HTML)
		}
	}
	if len(preview.LostFormatting) != 0 || len(preview.InlineImages) != 0 {
		t.Fatalf("unexpected loss/inline: %+v %+v", preview.LostFormatting, preview.InlineImages)
	}
	after, _, _ := env.svc.GetDraft(ctx, d.ID)
	if after.Mode != ModePlain || after.BodyText != text || after.Version != 1 {
		t.Fatalf("ConvertPreview mutated draft: %+v", after)
	}
	// Invalid target.
	_, err = env.svc.ConvertPreview(ctx, d.ID, "html")
	if err == nil || findFieldError(t, err, "to") == nil {
		t.Fatalf("invalid target err = %v", err)
	}
	_, err = env.svc.ConvertPreview(ctx, "dr_missing", ModeRich)
	if err == nil {
		t.Fatal("expected not found")
	}
}

func TestHTMLToTextDetails(t *testing.T) {
	cases := []struct {
		name string
		html string
		want []string
		not  []string
	}{
		{
			name: "links and images",
			html: `<p><a href="https://a.example/x">site</a> <a href="mailto:list@example.org">mail</a> <img data-upload-id="x" alt="Diagram"></p>`,
			want: []string{"site <https://a.example/x>", "mail <mailto:list@example.org>", "Diagram"},
		},
		{
			name: "nested lists",
			html: `<ul><li>outer<ul><li>inner</li></ul></li></ul><ol><li>one</li><li>two</li></ol>`,
			want: []string{"- outer", "- inner", "1. one", "2. two"},
		},
		{
			name: "quote table",
			html: `<blockquote><p>q1</p><p>q2</p></blockquote><table><thead><tr><th>A</th><th>B</th></tr></thead><tbody><tr><td>1</td><td>2</td></tr></tbody></table>`,
			want: []string{"> q1", "> q2", "A | B", "1 | 2"},
		},
		{
			name: "active content ignored",
			html: `<p>ok</p><script>alert(1)</script><style>.x{color:red}</style><form><input value="x"></form>`,
			want: []string{"ok"},
			not:  []string{"alert", "color:red", "form"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := htmlToText(sanitizeRichHTML(tc.html))
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("text missing %q:\n%s", w, got)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(got, n) {
					t.Errorf("text unexpectedly contains %q:\n%s", n, got)
				}
			}
		})
	}
}
