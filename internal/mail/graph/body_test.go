package graph

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/mimeparse"
)

func TestFetchBodySkipsAttachmentPayloads(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/messages/m1":
			jsonReply(200, `{
				"id":"m1","subject":"Graph mixed","hasAttachments":true,
				"from":{"emailAddress":{"name":"Sender","address":"sender@example.com"}},
				"toRecipients":[{"emailAddress":{"name":"Owner","address":"owner@example.com"}}],
				"receivedDateTime":"2026-02-01T10:00:00Z",
				"internetMessageHeaders":[{"name":"Message-ID","value":"<m1@example.com>"},{"name":"List-ID","value":"<list.example.com>"}],
				"body":{"contentType":"html","content":"<p>Hello <img src=\"cid:cid1\"></p>"}
			}`)(w, r)
		case "/v1.0/me/messages/m1/attachments":
			jsonReply(200, `{"value":[
				{"id":"in1","name":"inline.png","contentType":"image/png","size":18,"isInline":true,"contentId":"cid1"},
				{"id":"file1","name":"secret.pdf","contentType":"application/pdf","size":999,"isInline":false}
			]}`)(w, r)
		case "/v1.0/me/messages/m1/attachments/in1/$value":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("inline-image-bytes"))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Now())
	bc, err := p.FetchBody(context.Background(), "m1")
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if bc.Complete {
		t.Fatal("expected partial body")
	}
	if len(bc.Attachments) != 1 || bc.Attachments[0].Ref != "file1" || bc.Attachments[0].Filename != "secret.pdf" {
		t.Fatalf("attachments = %+v", bc.Attachments)
	}
	parsed, err := mimeparse.Parse(bc.Raw)
	if err != nil {
		t.Fatalf("parse reduced MIME: %v", err)
	}
	if parsed.Subject != "Graph mixed" || !strings.Contains(parsed.HTML, "cid:cid1") {
		t.Fatalf("parsed = %+v", parsed)
	}
	for _, req := range srv.requests() {
		if strings.Contains(req.Path, "/attachments/file1/$value") {
			t.Fatal("FetchBody downloaded a downloadable attachment")
		}
	}
}
