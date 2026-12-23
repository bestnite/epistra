package graph

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestFetchBodyBodyOnlyIsForwardSafe(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/me/messages/m1" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
			return
		}
		jsonReply(200, `{
			"id":"m1","subject":"Body only","hasAttachments":false,
			"from":{"emailAddress":{"name":"Sender","address":"sender@example.com"}},
			"toRecipients":[{"emailAddress":{"name":"Owner","address":"owner@example.com"}}],
			"receivedDateTime":"2026-02-01T10:00:00Z",
			"body":{"contentType":"text","content":"only body"}
		}`)(w, r)
	})
	p := srv.provider(time.Now())
	bc, err := p.FetchBody(context.Background(), "m1")
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if bc.Complete || !bc.ForwardSafe {
		t.Fatalf("body-only graph body = complete=%v forwardSafe=%v, want partial forward-safe", bc.Complete, bc.ForwardSafe)
	}
	if len(bc.Attachments) != 0 || len(srv.requests()) != 1 {
		t.Fatalf("attachments=%d requests=%d, want 0 and 1", len(bc.Attachments), len(srv.requests()))
	}
}

func TestFetchBodyUncertainContentFallsBackForForward(t *testing.T) {
	for _, tc := range []struct{ name, fields string }{
		{"embedded CID", `"hasAttachments":false,"body":{"contentType":"html","content":"<img src='CiD:image1'>"}`},
		{"related MIME", `"hasAttachments":false,"internetMessageHeaders":[{"name":"Content-Type","value":"multipart/related; boundary=x"}],"body":{"contentType":"html","content":"hello"}`},
		{"missing attachment flag", `"body":{"contentType":"text","content":"hello"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGraphTestServer(t)
			srv.setHandler(jsonReply(200, `{"id":"m1",`+tc.fields+`}`))
			bc, err := srv.provider(time.Now()).FetchBody(context.Background(), "m1")
			if err != nil || bc.Complete || bc.ForwardSafe || len(srv.requests()) != 1 {
				t.Fatalf("expected display only, got complete=%v forwardSafe=%v err=%v", bc.Complete, bc.ForwardSafe, err)
			}
		})
	}
}

func TestFetchBodyAttachmentIsNotForwardSafe(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/messages/m1":
			jsonReply(200, `{
				"id":"m1","subject":"With attachment","hasAttachments":true,
				"receivedDateTime":"2026-02-01T10:00:00Z",
				"body":{"contentType":"html","content":"<p>hello</p>"}
			}`)(w, r)
		case "/v1.0/me/messages/m1/attachments":
			jsonReply(200, `{"value":[
				{"id":"file1","name":"secret.pdf","contentType":"application/pdf","size":999,"isInline":false}
			]}`)(w, r)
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
	if bc.Complete || bc.ForwardSafe {
		t.Fatalf("body with attachment = complete=%v forwardSafe=%v, want partial unsafe", bc.Complete, bc.ForwardSafe)
	}
	if len(bc.Attachments) != 1 || bc.Attachments[0].Ref != "file1" {
		t.Fatalf("attachments = %+v", bc.Attachments)
	}
}

func TestFetchBodyUnexplainedAttachmentsAreNotForwardSafe(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/messages/m1":
			jsonReply(200, `{
				"id":"m1","subject":"Flagged attachment","hasAttachments":true,
				"receivedDateTime":"2026-02-01T10:00:00Z",
				"body":{"contentType":"html","content":"<p>hello</p>"}
			}`)(w, r)
		case "/v1.0/me/messages/m1/attachments":
			jsonReply(200, `{"value":[]}`)(w, r)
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
	if bc.Complete || bc.ForwardSafe {
		t.Fatalf("hasAttachments with empty list = complete=%v forwardSafe=%v, want partial unsafe", bc.Complete, bc.ForwardSafe)
	}
	if len(bc.Attachments) != 0 {
		t.Fatalf("attachments = %+v, want empty", bc.Attachments)
	}
}

func TestFetchBodyInlineOnlyFetchesCompleteOriginal(t *testing.T) {
	srv := newGraphTestServer(t)
	raw := "From: sender@example.com\r\nTo: owner@example.com\r\nSubject: Inline only\r\n" +
		"Content-Type: multipart/related; boundary=b1\r\n\r\n" +
		"--b1\r\nContent-Type: text/html\r\n\r\n<p><img src=\"cid:cid1\"></p>\r\n" +
		"--b1\r\nContent-Type: image/png\r\nContent-ID: <cid1>\r\nContent-Disposition: inline; filename=\"inline.png\"\r\n\r\ninline\r\n" +
		"--b1--\r\n"
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/messages/m1":
			jsonReply(200, `{
				"id":"m1","subject":"Inline only","hasAttachments":true,
				"receivedDateTime":"2026-02-01T10:00:00Z",
				"body":{"contentType":"html","content":"<p><img src=\"cid:cid1\"></p>"}
			}`)(w, r)
		case "/v1.0/me/messages/m1/attachments":
			jsonReply(200, `{"value":[
				{"id":"in1","name":"inline.png","contentType":"image/png","size":6,"isInline":true,"contentId":"cid1"}
			]}`)(w, r)
		case "/v1.0/me/messages/m1/$value":
			_, _ = w.Write([]byte(raw))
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
	if !bc.Complete || bc.ForwardSafe {
		t.Fatalf("inline-only graph body = complete=%v forwardSafe=%v, want complete original only", bc.Complete, bc.ForwardSafe)
	}
	if string(bc.Raw) != raw {
		t.Fatalf("raw = %q, want original", string(bc.Raw))
	}
	if len(srv.requests()) == 0 {
		t.Fatal("expected requests")
	}
}
