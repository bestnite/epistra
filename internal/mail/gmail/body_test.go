package gmail

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/mimeparse"
)

func TestFetchBodyDownloadsOnlyInlineImagesAndMetadata(t *testing.T) {
	srv := newGmailTestServer(t)
	b64 := base64.RawURLEncoding.EncodeToString
	html := b64([]byte(`<p>hello <img src="cid:cid1"></p>`))
	inline := b64([]byte("inline-image-bytes"))
	payload := fmt.Sprintf(`{
		"id":"m1",
		"payload":{
			"mimeType":"multipart/mixed",
			"headers":[
				{"name":"From","value":"sender@example.com"},
				{"name":"To","value":"owner@example.com"},
				{"name":"Subject","value":"Mixed body"},
				{"name":"Message-ID","value":"<m1@example.com>"},
				{"name":"Content-Type","value":"multipart/mixed; boundary=orig"}
			],
			"parts":[
				{"partId":"0","mimeType":"multipart/alternative","parts":[
					{"partId":"0.0","mimeType":"text/plain","headers":[{"name":"Content-Type","value":"text/plain; charset=UTF-8"}],"body":{"data":"%s"}},
					{"partId":"0.1","mimeType":"text/html","headers":[{"name":"Content-Type","value":"text/html; charset=UTF-8"}],"body":{"data":"%s"}}
				]},
				{"partId":"1","mimeType":"image/png","filename":"inline.png","headers":[
					{"name":"Content-Type","value":"image/png"},
					{"name":"Content-ID","value":"<cid1>"},
					{"name":"Content-Disposition","value":"inline; filename=\"inline.png\""}
				],"body":{"attachmentId":"b1","size":18}},
				{"partId":"2","mimeType":"application/pdf","filename":"secret.pdf","headers":[
					{"name":"Content-Type","value":"application/pdf"},
					{"name":"Content-Disposition","value":"attachment; filename=\"secret.pdf\""}
				],"body":{"attachmentId":"a1","size":999}}
			]
		}
	}`, b64([]byte("plain body")), html)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gmail/v1/users/me/messages/m1":
			if r.URL.Query().Get("format") != "full" {
				t.Errorf("format = %q", r.URL.Query().Get("format"))
			}
			jsonReply(http.StatusOK, payload)(w, r)
		case "/gmail/v1/users/me/messages/m1/attachments/b1":
			jsonReply(http.StatusOK, fmt.Sprintf(`{"data":"%s","size":18}`, inline))(w, r)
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
		t.Fatal("FetchBody with attachments must be partial")
	}
	if len(bc.Attachments) != 1 {
		t.Fatalf("attachments = %+v", bc.Attachments)
	}
	if bc.Attachments[0].Ref != "a1" || bc.Attachments[0].Filename != "secret.pdf" || bc.Attachments[0].ContentType != "application/pdf" {
		t.Fatalf("attachment metadata = %+v", bc.Attachments[0])
	}
	if strings.Contains(string(bc.Raw), "secret.pdf\r\n") && strings.Contains(string(bc.Raw), "application/pdf") {
		if strings.Contains(string(bc.Raw), "JVBERi") {
			t.Fatal("attachment payload leaked into reduced MIME")
		}
	}
	parsed, err := mimeparse.Parse(bc.Raw)
	if err != nil {
		t.Fatalf("parse reduced MIME: %v", err)
	}
	if !strings.Contains(parsed.HTML, "cid:cid1") || parsed.Subject != "Mixed body" {
		t.Fatalf("parsed body = %+v", parsed)
	}
	for _, req := range srv.requests() {
		if strings.Contains(req.Path, "/attachments/a1") {
			t.Fatal("FetchBody downloaded an ordinary attachment")
		}
	}
}

func TestFetchBodyBodyOnlyUsesSingleRequest(t *testing.T) {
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
				{"partId":"0","mimeType":"text/html","headers":[{"name":"Content-Type","value":"text/html; charset=UTF-8"}],"body":{"data":"%s"}}
			]
		}
	}`, b64([]byte(`<p>only body</p>`)))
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
	if bc.Complete || len(bc.Attachments) != 0 {
		t.Fatalf("body-only message must be partial without attachments: %+v", bc)
	}
	parsed, err := mimeparse.Parse(bc.Raw)
	if err != nil {
		t.Fatalf("parse reduced MIME: %v", err)
	}
	if parsed.Subject != "Body only" || !strings.Contains(parsed.HTML, "only body") {
		t.Fatalf("parsed body = %+v", parsed)
	}
	if len(srv.requests()) != 1 {
		t.Fatalf("body-only FetchBody issued %d requests, want 1", len(srv.requests()))
	}
}
