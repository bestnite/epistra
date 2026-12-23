package gmail

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchBodyInlineImagesConcurrentOrderAndCap(t *testing.T) {
	srv := newGmailTestServer(t)
	b64 := base64.RawURLEncoding.EncodeToString
	var payload strings.Builder
	payload.WriteString(`{"id":"m1","payload":{"mimeType":"multipart/mixed","headers":[{"name":"From","value":"sender@example.com"},{"name":"To","value":"owner@example.com"},{"name":"Subject","value":"Inline concurrency"}],"parts":[`)
	payload.WriteString(fmt.Sprintf(`{"partId":"0","mimeType":"multipart/alternative","parts":[{"partId":"0.0","mimeType":"text/plain","headers":[{"name":"Content-Type","value":"text/plain; charset=UTF-8"}],"body":{"data":%q}},{"partId":"0.1","mimeType":"text/html","headers":[{"name":"Content-Type","value":"text/html; charset=UTF-8"}],"body":{"data":%q}}]},`,
		b64([]byte("plain body")), b64([]byte(`<p>body <img src="cid:cid1"><img src="cid:cid2"><img src="cid:cid3"><img src="cid:cid4"><img src="cid:cid5"></p>`))))
	payload.WriteString(`{"partId":"file","mimeType":"application/pdf","filename":"doc.pdf","headers":[{"name":"Content-Type","value":"application/pdf"},{"name":"Content-Disposition","value":"attachment; filename=\"doc.pdf\""}],"body":{"attachmentId":"a-file","size":999}}`)
	for i := 1; i <= 5; i++ {
		payload.WriteString(fmt.Sprintf(`,{"partId":"p%d","mimeType":"image/png","filename":"img%d.png","headers":[{"name":"Content-Type","value":"image/png"},{"name":"Content-ID","value":"<cid%d>"},{"name":"Content-Disposition","value":"inline; filename=\"img%d.png\""}],"body":{"attachmentId":"b%d","size":24}}`, i, i, i, i, i))
	}
	payload.WriteString(`]}}`)

	var mu sync.Mutex
	active, peak := 0, 0
	var attachmentCalls atomic.Int32
	var unexpected atomic.Bool
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages/m1":
			jsonReply(http.StatusOK, payload.String())(w, r)
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/m1/attachments/"):
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/m1/attachments/")
			if id == "a-file" {
				unexpected.Store(true)
				http.NotFound(w, r)
				return
			}
			n := int(id[1] - '0')
			attachmentCalls.Add(1)
			mu.Lock()
			active++
			if active > peak {
				peak = active
			}
			mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			mu.Lock()
			active--
			mu.Unlock()
			data := []byte(fmt.Sprintf("inline-image-%02d-payload", n))
			jsonReply(http.StatusOK, fmt.Sprintf(`{"data":%q,"size":%d}`, b64(data), len(data)))(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	bc, err := srv.provider(time.Time{}).FetchBody(context.Background(), "m1")
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if unexpected.Load() {
		t.Fatal("FetchBody downloaded the ordinary attachment")
	}
	if len(bc.Attachments) != 1 || bc.Attachments[0].Ref != "a-file" || bc.Attachments[0].Filename != "doc.pdf" {
		t.Fatalf("attachments = %+v", bc.Attachments)
	}
	if attachmentCalls.Load() != 5 {
		t.Fatalf("inline attachment requests = %d, want 5", attachmentCalls.Load())
	}
	mu.Lock()
	gotPeak := peak
	mu.Unlock()
	if gotPeak < 2 || gotPeak > attachmentFetchConcurrency {
		t.Fatalf("inline fetch concurrency peak = %d, want 2..%d", gotPeak, attachmentFetchConcurrency)
	}
	raw := string(bc.Raw)
	last := -1
	for i := 1; i <= 5; i++ {
		data := []byte(fmt.Sprintf("inline-image-%02d-payload", i))
		needle := base64.StdEncoding.EncodeToString(data)
		idx := strings.Index(raw, needle)
		if idx < 0 {
			t.Fatalf("inline image %d payload missing from reduced MIME", i)
		}
		if idx <= last {
			t.Fatalf("inline image %d out of order: index %d <= %d", i, idx, last)
		}
		last = idx
	}
}
