package gmail

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/domain"
)

func searchListJSON(n int) string {
	refs := make([]string, n)
	for i := range refs {
		refs[i] = fmt.Sprintf(`{"id":"m%d"}`, i+1)
	}
	return `{"messages":[` + strings.Join(refs, ",") + `],"nextPageToken":"search-page-3"}`
}

func searchMetadataJSON(id string) string {
	return fmt.Sprintf(`{"id":%q,"labelIds":["INBOX"],"internalDate":"1700000000000","payload":{"headers":[{"name":"Subject","value":%q}]}}`,
		id, "Subject "+id)
}

func TestSearchFetchesMetadataConcurrentlyInOrder(t *testing.T) {
	srv := newGmailTestServer(t)
	var mu sync.Mutex
	active, peak := 0, 0
	var metadataCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gmail/v1/users/me/messages" {
			q := r.URL.Query()
			if q.Get("maxResults") != "25" || q.Get("pageToken") != "search-page-2" {
				t.Errorf("search list query = %v", q)
			}
			jsonReply(http.StatusOK, searchListJSON(25))(w, r)
			return
		}
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/") {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
		if r.URL.Query().Get("format") != "metadata" {
			t.Errorf("metadata query = %s", r.URL.RawQuery)
		}
		metadataCalls.Add(1)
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
		jsonReply(http.StatusOK, searchMetadataJSON(id))(w, r)
	})

	p := srv.provider(time.Now())
	res, err := p.Search(context.Background(), domain.SearchQuery{
		From: "alice@example.com", Limit: 50, PageToken: "search-page-2",
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if res.NextPageToken != "search-page-3" || len(res.Messages) != 25 {
		t.Fatalf("Search result = %+v", res)
	}
	for i, msg := range res.Messages {
		want := fmt.Sprintf("m%d", i+1)
		if msg.ProviderID != want || msg.Subject != "Subject "+want {
			t.Fatalf("messages[%d] = id %q subject %q, want %q in listing order", i, msg.ProviderID, msg.Subject, want)
		}
	}
	mu.Lock()
	gotPeak := peak
	mu.Unlock()
	if gotPeak < 2 || gotPeak > metadataFetchConcurrency {
		t.Errorf("metadata concurrency peak = %d, want 2..%d", gotPeak, metadataFetchConcurrency)
	}
	reqs := srv.requests()
	if len(reqs) != 26 || metadataCalls.Load() != 25 {
		t.Fatalf("requests = %d, metadata = %d, want 26/25", len(reqs), metadataCalls.Load())
	}
	assertBearer(t, reqs)
}

func TestSearchMetadataFailureCancelsRemainingFetches(t *testing.T) {
	srv := newGmailTestServer(t)
	var metadataCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gmail/v1/users/me/messages" {
			jsonReply(http.StatusOK, searchListJSON(25))(w, r)
			return
		}
		if r.URL.Query().Get("format") != "metadata" {
			t.Errorf("metadata query = %s", r.URL.RawQuery)
		}
		if metadataCalls.Add(1) == 1 {
			jsonReply(http.StatusInternalServerError,
				`{"error":{"code":500,"message":"backend failed","status":"INTERNAL"}}`)(w, r)
			return
		}
		// Do not free another worker slot before the first error arrives.
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
			t.Error("metadata request was not canceled")
		}
	})

	p := srv.provider(time.Now())
	_, err := p.Search(context.Background(), domain.SearchQuery{Subject: "report"})
	if !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("Search error = %v, want ErrUnavailable", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError {
		t.Fatalf("Search API error = %#v, want HTTP 500", err)
	}
	if got := metadataCalls.Load(); got < 1 || got > metadataFetchConcurrency {
		t.Errorf("metadata requests = %d, want 1..%d after cancellation", got, metadataFetchConcurrency)
	}
	if got := len(srv.requests()); got > metadataFetchConcurrency+1 {
		t.Errorf("requests = %d, want <= %d after cancellation", got, metadataFetchConcurrency+1)
	}
}

func TestSearchEmptyListingReturnsNonNilMessages(t *testing.T) {
	srv := newGmailTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/messages" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		jsonReply(http.StatusOK, `{"messages":[{"id":""},{"id":"   "}],"nextPageToken":"next-empty"}`)(w, r)
	})
	p := srv.provider(time.Now())
	res, err := p.Search(context.Background(), domain.SearchQuery{Subject: "missing"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if res.Messages == nil || len(res.Messages) != 0 || res.NextPageToken != "next-empty" {
		t.Fatalf("Search empty result = %+v", res)
	}
	if got := len(srv.requests()); got != 1 {
		t.Fatalf("requests = %d, want only the listing request", got)
	}
}
