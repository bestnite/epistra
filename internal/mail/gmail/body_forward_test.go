package gmail

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestFetchBodyBodyOnlyIsForwardSafe(t *testing.T) {
	srv := newGmailTestServer(t)
	b64 := base64.RawURLEncoding.EncodeToString
	payload := fmt.Sprintf(`{
		"id":"m1",
		"payload":{
			"mimeType":"multipart/alternative",
			"headers":[
				{"name":"From","value":"sender@example.com"},
				{"name":"To","value":"owner@example.com"},
				{"name":"Subject","value":"Body only"}
			],
			"parts":[
				{"partId":"0","mimeType":"text/plain","headers":[{"name":"Content-Type","value":"text/plain; charset=UTF-8"}],"body":{"data":"%s"}},
				{"partId":"1","mimeType":"text/html","headers":[{"name":"Content-Type","value":"text/html; charset=UTF-8"}],"body":{"data":"%s"}}
			]
		}
	}`, b64([]byte("plain body")), b64([]byte(`<p>html body</p>`)))
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/messages/m1" || r.URL.Query().Get("format") != "full" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
			return
		}
		jsonReply(http.StatusOK, payload)(w, r)
	})
	p := srv.provider(time.Now())
	bc, err := p.FetchBody(context.Background(), "m1")
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if bc.Complete || !bc.ForwardSafe {
		t.Fatalf("body-only body = complete=%v forwardSafe=%v, want partial forward-safe", bc.Complete, bc.ForwardSafe)
	}
	if len(bc.Attachments) != 0 || len(srv.requests()) != 1 {
		t.Fatalf("attachments=%d requests=%d, want 0 and 1", len(bc.Attachments), len(srv.requests()))
	}
}

func TestFetchBodyForwardRequiresUnambiguousBodyParts(t *testing.T) {
	const text = `{"mimeType":"text/plain","body":{"data":"Ym9keQ"}}`
	for _, tc := range []struct{ name, payload string }{
		{"nested message", `{"mimeType":"multipart/mixed","parts":[{"mimeType":"message/rfc822","filename":"note.eml","parts":[` + text + `]}]}`},
		{"attached multipart", `{"mimeType":"multipart/alternative","headers":[{"name":"Content-Disposition","value":"attachment"}],"parts":[` + text + `]}`},
		{"duplicate text", `{"mimeType":"multipart/alternative","parts":[` + text + `,` + text + `]}`},
		{"truncated text", `{"mimeType":"text/plain","body":{"size":12,"data":"Ym9keQ"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGmailTestServer(t)
			srv.setHandler(jsonReply(http.StatusOK, `{"id":"m1","payload":`+tc.payload+`}`))
			bc, err := srv.provider(time.Now()).FetchBody(context.Background(), "m1")
			if err != nil || bc.Complete || bc.ForwardSafe {
				t.Fatalf("expected display-only MIME, complete=%v forwardSafe=%v err=%v", bc.Complete, bc.ForwardSafe, err)
			}
		})
	}
}

func TestFetchBodyAttachmentIsNotForwardSafe(t *testing.T) {
	srv := newGmailTestServer(t)
	b64 := base64.RawURLEncoding.EncodeToString
	payload := fmt.Sprintf(`{
		"id":"m1",
		"payload":{
			"mimeType":"multipart/mixed",
			"headers":[{"name":"Subject","value":"With attachment"}],
			"parts":[
				{"partId":"0","mimeType":"text/plain","headers":[{"name":"Content-Type","value":"text/plain; charset=UTF-8"}],"body":{"data":"%s"}},
				{"partId":"1","mimeType":"application/pdf","filename":"report.pdf","headers":[
					{"name":"Content-Type","value":"application/pdf"},
					{"name":"Content-Disposition","value":"attachment; filename=\"report.pdf\""}
				],"body":{"attachmentId":"a1","size":9}}
			]
		}
	}`, b64([]byte("body")))
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/messages/m1" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
			return
		}
		jsonReply(http.StatusOK, payload)(w, r)
	})
	p := srv.provider(time.Now())
	bc, err := p.FetchBody(context.Background(), "m1")
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if bc.Complete || bc.ForwardSafe {
		t.Fatalf("body with attachment = complete=%v forwardSafe=%v, want partial unsafe", bc.Complete, bc.ForwardSafe)
	}
	if len(bc.Attachments) != 1 || bc.Attachments[0].Ref != "a1" {
		t.Fatalf("attachments = %+v", bc.Attachments)
	}
}

func TestFetchBodyUnknownPartIsNotForwardSafe(t *testing.T) {
	srv := newGmailTestServer(t)
	b64 := base64.RawURLEncoding.EncodeToString
	payload := fmt.Sprintf(`{
		"id":"m1",
		"payload":{
			"mimeType":"multipart/mixed",
			"headers":[{"name":"Subject","value":"Unknown leaf"}],
			"parts":[
				{"partId":"0","mimeType":"text/plain","headers":[{"name":"Content-Type","value":"text/plain; charset=UTF-8"}],"body":{"data":"%s"}},
				{"partId":"1","mimeType":"text/calendar","headers":[
					{"name":"Content-Type","value":"text/calendar; charset=UTF-8"},
					{"name":"Content-Disposition","value":"inline"}
				],"body":{"data":"%s"}}
			]
		}
	}`, b64([]byte("body")), b64([]byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")))
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/messages/m1" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
			return
		}
		jsonReply(http.StatusOK, payload)(w, r)
	})
	p := srv.provider(time.Now())
	bc, err := p.FetchBody(context.Background(), "m1")
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if bc.Complete || bc.ForwardSafe {
		t.Fatalf("body with dropped unknown part = complete=%v forwardSafe=%v, want partial unsafe", bc.Complete, bc.ForwardSafe)
	}
	if len(bc.Attachments) != 0 {
		t.Fatalf("attachments = %+v, want empty (absence of metadata must not imply safe)", bc.Attachments)
	}
}

func TestFetchBodyEmbeddedRawInlineImageIsNotForwardSafe(t *testing.T) {
	srv := newGmailTestServer(t)
	b64 := base64.RawURLEncoding.EncodeToString
	payload := fmt.Sprintf(`{
		"id":"m1",
		"payload":{
			"mimeType":"multipart/related",
			"headers":[{"name":"Subject","value":"Raw inline image"}],
			"parts":[
				{"partId":"0","mimeType":"text/html","headers":[{"name":"Content-Type","value":"text/html; charset=UTF-8"}],"body":{"data":"%s"}},
				{"partId":"1","mimeType":"image/png","headers":[
					{"name":"Content-Type","value":"image/png"},
					{"name":"Content-ID","value":"<inline1>"},
					{"name":"Content-Disposition","value":"inline"}
				],"body":{"data":"%s"}}
			]
		}
	}`, b64([]byte(`<p><img src="cid:inline1"></p>`)), b64([]byte("inline-image-bytes")))
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/messages/m1" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
			return
		}
		jsonReply(http.StatusOK, payload)(w, r)
	})
	p := srv.provider(time.Now())
	bc, err := p.FetchBody(context.Background(), "m1")
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if bc.Complete || bc.ForwardSafe {
		t.Fatalf("body with unextracted inline image = complete=%v forwardSafe=%v, want partial unsafe", bc.Complete, bc.ForwardSafe)
	}
}
