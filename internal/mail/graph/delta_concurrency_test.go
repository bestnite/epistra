package graph

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestHeaderDeltaBackfillsConcurrentlyInOrder(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	srv := newGraphTestServer(t)
	var mu sync.Mutex
	active, peak := 0, 0
	var backfillCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1.0/me/mailFolders/F1/messages/delta" {
			base := fmt.Sprintf("http://%s/v1.0/me/mailFolders/F1/messages/delta", r.Host)
			body := `{"value":[
				{"id":"m1","isRead":true},
				{"id":"m2","conversationId":"c2","subject":"Complete","receivedDateTime":"2026-12-20T10:00:00Z","internetMessageHeaders":[{"name":"Message-ID","value":"<m2@example.com>"}]},
				{"id":"m3","@removed":{"reason":"deleted"}},
				{"id":"m4","isRead":true},
				{"id":"m5","isRead":true},
				{"id":"m6","isRead":true},
				{"id":"m7","isRead":true}
			],"@odata.deltaLink":"` + base + `?$deltatoken=next"}`
			jsonReply(http.StatusOK, body)(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/v1.0/me/messages/") {
			http.NotFound(w, r)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/v1.0/me/messages/")
		if r.URL.Query().Get("$select") == "" {
			t.Errorf("backfill for %s omitted $select", id)
		}
		backfillCalls.Add(1)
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
		jsonReply(200, fmt.Sprintf(`{"id":%q,"conversationId":"c-%s","subject":"Fetched %s","receivedDateTime":"2026-12-20T10:00:00Z","parentFolderId":"F1","internetMessageHeaders":[{"name":"Message-ID","value":"<`+`%s@example.com>"}]}`, id, id, id, id))(w, r)
	})
	p := srv.provider(now)
	res, err := p.SyncPage(context.Background(), domain.SyncPageRequest{
		Scope: domain.SyncScopeHeaders, FolderID: "F1", Baseline: false, Now: now,
	})
	if err != nil {
		t.Fatalf("SyncPage: %v", err)
	}
	if !res.Done || len(res.Events) != 7 {
		t.Fatalf("delta result = %+v", res)
	}
	want := []struct {
		id   string
		kind domain.SyncEventKind
	}{
		{"m1", domain.SyncEventUpdate},
		{"m2", domain.SyncEventUpdate},
		{"m3", domain.SyncEventRemove},
		{"m4", domain.SyncEventUpdate},
		{"m5", domain.SyncEventUpdate},
		{"m6", domain.SyncEventUpdate},
		{"m7", domain.SyncEventUpdate},
	}
	for i, w := range want {
		ev := res.Events[i]
		if ev.Kind != w.kind {
			t.Fatalf("event[%d].Kind = %q, want %q", i, ev.Kind, w.kind)
		}
		id := ev.ProviderID
		if ev.Message != nil {
			id = ev.Message.ProviderID
		}
		if id != w.id {
			t.Fatalf("event[%d] id = %q, want %q", i, id, w.id)
		}
	}
	if backfillCalls.Load() != 5 {
		t.Fatalf("backfill requests = %d, want 5", backfillCalls.Load())
	}
	mu.Lock()
	gotPeak := peak
	mu.Unlock()
	if gotPeak < 2 || gotPeak > deltaBackfillConcurrency {
		t.Fatalf("backfill concurrency peak = %d, want 2..%d", gotPeak, deltaBackfillConcurrency)
	}
}
