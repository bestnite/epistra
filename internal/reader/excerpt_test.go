package reader

import (
	"context"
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
