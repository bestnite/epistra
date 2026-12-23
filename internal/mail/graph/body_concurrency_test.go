package graph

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

func TestFetchBodyEmbeddedImagesConcurrentOrderAndCap(t *testing.T) {
	srv := newGraphTestServer(t)
	var mu sync.Mutex
	active, peak := 0, 0
	var attachmentCalls atomic.Int32
	var unexpected atomic.Bool
	var embedded strings.Builder
	for i := 1; i <= 5; i++ {
		if i > 1 {
			embedded.WriteString(",")
		}
		embedded.WriteString(fmt.Sprintf(`{"id":"in%d","name":"img%d.png","contentType":"image/png","size":24,"isInline":true,"contentId":"cid%d"}`, i, i, i))
	}
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1.0/me/messages/m1":
			html := `<p>body <img src="cid:cid1"><img src="cid:cid2"><img src="cid:cid3"><img src="cid:cid4"><img src="cid:cid5"></p>`
			jsonReply(200, fmt.Sprintf(`{"id":"m1","subject":"Graph inline concurrency","hasAttachments":true,"receivedDateTime":"2026-02-01T10:00:00Z","body":{"contentType":"html","content":%q}}`, html))(w, r)
		case r.URL.Path == "/v1.0/me/messages/m1/attachments":
			jsonReply(200, fmt.Sprintf(`{"value":[%s,{"id":"file1","name":"doc.pdf","contentType":"application/pdf","size":999,"isInline":false}]}`, embedded.String()))(w, r)
		case strings.HasPrefix(r.URL.Path, "/v1.0/me/messages/m1/attachments/") && strings.HasSuffix(r.URL.Path, "/$value"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1.0/me/messages/m1/attachments/"), "/$value")
			if id == "file1" {
				unexpected.Store(true)
				http.NotFound(w, r)
				return
			}
			var n int
			fmt.Sscanf(id, "in%d", &n)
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
			_, _ = w.Write([]byte(fmt.Sprintf("graph-inline-image-%02d-payload", n)))
		default:
			http.NotFound(w, r)
		}
	})
	bc, err := srv.provider(time.Now()).FetchBody(context.Background(), "m1")
	if err != nil {
		t.Fatalf("FetchBody: %v", err)
	}
	if unexpected.Load() {
		t.Fatal("FetchBody downloaded the ordinary attachment")
	}
	if len(bc.Attachments) != 1 || bc.Attachments[0].Ref != "file1" {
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
		data := []byte(fmt.Sprintf("graph-inline-image-%02d-payload", i))
		needle := base64.StdEncoding.EncodeToString(data)
		idx := strings.Index(raw, needle)
		if idx < 0 {
			t.Fatalf("embedded image %d payload missing from reduced MIME", i)
		}
		if idx <= last {
			t.Fatalf("embedded image %d out of order: index %d <= %d", i, idx, last)
		}
		last = idx
	}
}
