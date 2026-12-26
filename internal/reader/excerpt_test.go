package reader

import (
	"context"
	"strings"
	"testing"
)

func TestExcerptReturnsSanitizedPlainText(t *testing.T) {
	raw := []byte("From: Alice <alice@example.com>\r\n" +
		"To: me@example.org\r\n" +
		"Subject: Hello\r\n" +
		"Date: Tue, 15 Apr 2025 10:30:00 +0800\r\n" +
		"Message-ID: <hello@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n\r\n" +
		"<html><body><p>Hello <b>world</b></p><script>alert(1)</script></body></html>")
	env := newTestEnv(t, raw, baseCaps())
	got, err := env.svc.Excerpt(context.Background(), env.msgID)
	if err != nil {
		t.Fatalf("Excerpt: %v", err)
	}
	if got != "Hello world" {
		t.Fatalf("Excerpt = %q, want %q", got, "Hello world")
	}
	if _, err := env.svc.Excerpt(context.Background(), "bad-id"); err == nil {
		t.Fatal("invalid message id accepted")
	}
}

func TestExcerptHTMLReturnsSourceForNotificationSanitizer(t *testing.T) {
	raw := []byte("From: Alice <alice@example.com>\r\n" +
		"To: me@example.org\r\n" +
		"Subject: Hello\r\n" +
		"Date: Tue, 15 Apr 2025 10:30:00 +0800\r\n" +
		"Message-ID: <hello@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n\r\n" +
		"<html><body><p>Hello <b>world</b> <a href=\"https://example.org\">site</a></p></body></html>")
	env := newTestEnv(t, raw, baseCaps())
	got, err := env.svc.ExcerptHTML(context.Background(), env.msgID)
	if err != nil {
		t.Fatalf("ExcerptHTML: %v", err)
	}
	if !strings.Contains(got, "<b>world</b>") || !strings.Contains(got, `href="https://example.org"`) {
		t.Fatalf("ExcerptHTML = %q", got)
	}
	if _, err := env.svc.ExcerptHTML(context.Background(), "bad-id"); err == nil {
		t.Fatal("invalid message id accepted")
	}

	plainRaw := []byte("From: Alice <alice@example.com>\r\n" +
		"To: me@example.org\r\n" +
		"Subject: Plain\r\n" +
		"Date: Tue, 15 Apr 2025 10:30:00 +0800\r\n" +
		"Message-ID: <plain@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n\r\n" +
		"Only text body")
	plainEnv := newTestEnv(t, plainRaw, baseCaps())
	got, err = plainEnv.svc.ExcerptHTML(context.Background(), plainEnv.msgID)
	if err != nil {
		t.Fatalf("ExcerptHTML text-only: %v", err)
	}
	if got != "" {
		t.Fatalf("text-only ExcerptHTML = %q, want empty", got)
	}
}
