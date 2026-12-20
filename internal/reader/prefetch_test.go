package reader

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"mail/internal/domain"
	"mail/internal/files"
	"mail/internal/settings"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPrefetchPartialBodyMetadataAndImagePolicy(t *testing.T) {
	raw := []byte("From: Sender <sender@example.com>\r\n" +
		"To: Owner <owner@example.com>\r\n" +
		"Subject: Prefetch\r\n" +
		"Message-ID: <prefetch@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n" +
		"\r\n" +
		`<p>Hello <img src="https://img.example/a.png"></p>`)
	e := newTestEnv(t, nil, baseCaps())
	e.cacheMeta(false, false)
	e.provider.body = &domain.BodyContent{
		Raw: raw,
		Attachments: []domain.AttachmentInfo{{
			Ref: "att-ref-1", Filename: "report.pdf", ContentType: "application/pdf", Size: 1234,
		}},
		Complete: false,
	}
	fs, err := files.New(t.TempDir())
	if err != nil {
		t.Fatalf("files.New: %v", err)
	}
	e.svc.cfg.ImageFiles = fs
	e.svc.cfg.ImageClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "img.example" {
			t.Errorf("unexpected image URL %s", req.URL)
		}
		header := make(http.Header)
		header.Set("Content-Type", "image/png")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(bytes.NewReader(testPNG)),
			Request:    req,
		}, nil
	})}
	e.svc = NewService(e.svc.cfg)
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "allow")
	e.urlValidate = func(raw string) (string, error) { return "img.example", nil }

	n, err := e.svc.Prefetch(context.Background(), "mb1", e.msgID, "prov1")
	if err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	if n <= 0 {
		t.Fatalf("Prefetch bytes = %d", n)
	}
	detail := e.detail("html")
	if !strings.Contains(detail.Viewer.HTML, "data-mail-image-id=") {
		t.Fatalf("viewer HTML = %s", detail.Viewer.HTML)
	}
	foundAttachment := false
	for _, att := range detail.Viewer.Attachments {
		if att.PartID == "c1" && att.Filename == "report.pdf" && att.ContentType == "application/pdf" {
			foundAttachment = true
		}
	}
	if !foundAttachment {
		t.Fatalf("partial attachment metadata missing: %+v", detail.Viewer.Attachments)
	}
	var imageID int
	cached := false
	for _, img := range detail.Viewer.Remote.Images {
		if img.URL == "https://img.example/a.png" {
			imageID = img.ID
			cached = img.Cached
		}
	}
	if imageID == 0 || !cached {
		t.Fatalf("remote image cached=%v id=%d images=%+v", cached, imageID, detail.Viewer.Remote.Images)
	}
	data, contentType, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, imageID)
	if err != nil {
		t.Fatalf("CachedRemoteImage: %v", err)
	}
	if contentType != "image/png" || !bytes.Equal(data, testPNG) {
		t.Fatalf("cached image content type=%q len=%d", contentType, len(data))
	}
	// Persisted privacy changes take effect on serving.
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "block")
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, imageID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("blocked image err = %v, want ErrNotFound", err)
	}
	// Clearing content cache also removes prefetched images.
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "allow")
	removed, err := e.svc.ClearContentCache(context.Background(), "mb1")
	if err != nil || removed < 1 {
		t.Fatalf("ClearContentCache = %d, %v", removed, err)
	}
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, imageID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("cleared image err = %v, want ErrNotFound", err)
	}
}

func TestPrefetchBodyOnlyPartialAllowsSenderDKIMCheck(t *testing.T) {
	reduced := []byte("From: Sender <sender@example.com>\r\n" +
		"To: Owner <owner@example.com>\r\n" +
		"Subject: Prefetch\r\n" +
		"Message-ID: <prefetch@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		`<p>Hello <img src="https://img.example/a.png"></p>`)
	full := append([]byte("DKIM-Signature: v=1; a=rsa-sha256; d=example.com; s=test; bh=x; b=y\r\n"), reduced...)
	e := newTestEnv(t, full, baseCaps())
	e.cacheMeta(false, false)
	e.provider.body = &domain.BodyContent{Raw: reduced, Complete: false}
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "block")
	e.settings.addException("", domain.PrivacyException{
		Type: "sender_domain", Value: "example.com", Decision: "allow",
	})
	e.urlValidate = func(raw string) (string, error) { return "img.example", nil }

	if _, err := e.svc.Prefetch(context.Background(), "mb1", e.msgID, "prov1"); err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	if e.dkimCount() == 0 {
		t.Fatal("body-only partial prefetch should compute DKIM evidence for sender allow")
	}
	e.provider.mu.Lock()
	fetches := e.provider.fetches
	e.provider.mu.Unlock()
	if fetches != 2 {
		t.Fatalf("provider fetches = %d, want body fetch plus on-demand raw verification", fetches)
	}
}
