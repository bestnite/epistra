package gmail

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

func listOlderFixtureMessage(id string, at time.Time, labels string) string {
	return fmt.Sprintf(`{"id":%q,"threadId":"t","labelIds":%s,"internalDate":"%d","payload":{"headers":[{"name":"Subject","value":%q}]}}`,
		id, labels, at.UnixMilli(), "subject-"+id)
}

func TestListOlderUsesNextTokenWithoutExtraMetadata(t *testing.T) {
	srv := newGmailTestServer(t)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var listCalls atomic.Int32
	var metadataCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			listCalls.Add(1)
			q := r.URL.Query()
			if q.Get("maxResults") != "3" || q.Get("pageToken") != "" {
				t.Errorf("list query = %v", q)
			}
			jsonReply(http.StatusOK, `{"messages":[{"id":"m1"},{"id":"m2"},{"id":"m3"}],"nextPageToken":"older-page"}`)(w, r)
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			metadataCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, base.Add(-time.Duration(metadataCalls.Load())*time.Minute), `["INBOX"]`))(w, r)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.String())
			http.NotFound(w, r)
		}
	})
	page, err := srv.provider(time.Time{}).ListOlder(context.Background(), domain.ListOlderQuery{FolderID: "INBOX", Limit: 3})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 3 || !page.HasMore {
		t.Fatalf("ListOlder page = %+v, want 3 messages and HasMore", page)
	}
	if metadataCalls.Load() != 3 || listCalls.Load() != 1 {
		t.Fatalf("metadata requests = %d, list requests = %d, want 3 and 1", metadataCalls.Load(), listCalls.Load())
	}
}

func TestListOlderFullPageWithoutNextTokenIsExhausted(t *testing.T) {
	srv := newGmailTestServer(t)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var metadataCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			if r.URL.Query().Get("maxResults") != "2" {
				t.Errorf("list query = %v", r.URL.Query())
			}
			jsonReply(http.StatusOK, `{"messages":[{"id":"m1"},{"id":"m2"}]}`)(w, r)
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			metadataCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, base.Add(-time.Duration(metadataCalls.Load())*time.Minute), `["INBOX"]`))(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	page, err := srv.provider(time.Time{}).ListOlder(context.Background(), domain.ListOlderQuery{FolderID: "INBOX", Limit: 2})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 2 || page.HasMore {
		t.Fatalf("ListOlder page = %+v, want full page and HasMore=false", page)
	}
	if metadataCalls.Load() != 2 {
		t.Fatalf("metadata requests = %d, want 2", metadataCalls.Load())
	}
}

func TestListOlderStopsAtExtraInPageCandidateWithoutFetchingIt(t *testing.T) {
	srv := newGmailTestServer(t)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var metadataCalls atomic.Int32
	var fetched sync.Map
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			jsonReply(http.StatusOK, `{"messages":[{"id":"m1"},{"id":"m2"},{"id":"m3"}]}`)(w, r)
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			metadataCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			fetched.Store(id, true)
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, base.Add(-time.Duration(metadataCalls.Load())*time.Minute), `["INBOX"]`))(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	page, err := srv.provider(time.Time{}).ListOlder(context.Background(), domain.ListOlderQuery{FolderID: "INBOX", Limit: 2})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 2 || !page.HasMore {
		t.Fatalf("ListOlder page = %+v, want 2 messages and HasMore", page)
	}
	if _, ok := fetched.Load("m3"); ok || metadataCalls.Load() != 2 {
		t.Fatalf("metadata requests = %d, m3 fetched = %v, want only 2 requests", metadataCalls.Load(), ok)
	}
}

func TestListOlderRequestsOnlyRemainingGapOnBoundaryDay(t *testing.T) {
	srv := newGmailTestServer(t)
	boundary := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var listCalls atomic.Int32
	var metadataCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			listCalls.Add(1)
			q := r.URL.Query()
			if q.Get("q") != "before:2026/03/11 is:unread" {
				t.Errorf("q = %q", q.Get("q"))
			}
			switch listCalls.Load() {
			case 1:
				if q.Get("maxResults") != "3" || q.Get("pageToken") != "" {
					t.Errorf("first list query = %v", q)
				}
				jsonReply(http.StatusOK, `{"messages":[{"id":"late"},{"id":"b1"},{"id":"b2"}],"nextPageToken":"p2"}`)(w, r)
			case 2:
				if q.Get("maxResults") != "1" || q.Get("pageToken") != "p2" {
					t.Errorf("second list query = %v", q)
				}
				jsonReply(http.StatusOK, `{"messages":[{"id":"b3"}]}`)(w, r)
			default:
				t.Errorf("unexpected extra list request %d", listCalls.Load())
				http.NotFound(w, r)
			}
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			metadataCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			at := boundary.Add(-time.Hour)
			if id == "late" {
				at = boundary.Add(time.Hour)
			} else if id == "b1" {
				at = boundary
			} else if id == "b2" {
				at = boundary.Add(-30 * time.Minute)
			} else if id == "b3" {
				at = boundary.Add(-90 * time.Minute)
			}
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, at, `["INBOX","UNREAD"]`))(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	page, err := srv.provider(time.Time{}).ListOlder(context.Background(), domain.ListOlderQuery{
		FolderID: "INBOX", Before: boundary, UnreadOnly: true, Limit: 3,
	})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 3 || page.HasMore {
		t.Fatalf("ListOlder page = %+v, want 3 messages and exhausted", page)
	}
	want := []string{"b1", "b2", "b3"}
	for i, id := range want {
		if page.Messages[i].ProviderID != id {
			t.Fatalf("messages = %+v, want order %v", page.Messages, want)
		}
	}
	if metadataCalls.Load() != 4 || listCalls.Load() != 2 {
		t.Fatalf("metadata = %d, list = %d, want 4 and 2", metadataCalls.Load(), listCalls.Load())
	}
}

func TestListOlderFetchesMetadataConcurrentlyInOrder(t *testing.T) {
	srv := newGmailTestServer(t)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	active, peak := 0, 0
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gmail/v1/users/me/messages" {
			jsonReply(http.StatusOK, `{"messages":[{"id":"m1"},{"id":"m2"},{"id":"m3"},{"id":"m4"},{"id":"m5"},{"id":"m6"}]}`)(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/") {
			http.NotFound(w, r)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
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
		var n int
		fmt.Sscanf(id, "m%d", &n)
		jsonReply(http.StatusOK, listOlderFixtureMessage(id, base.Add(-time.Duration(n)*time.Minute), `["INBOX"]`))(w, r)
	})
	page, err := srv.provider(time.Time{}).ListOlder(context.Background(), domain.ListOlderQuery{FolderID: "INBOX", Limit: 6})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 6 || page.HasMore {
		t.Fatalf("ListOlder page = %+v, want 6 messages", page)
	}
	for i, m := range page.Messages {
		if want := fmt.Sprintf("m%d", i+1); m.ProviderID != want {
			t.Fatalf("messages[%d] = %q, want %q", i, m.ProviderID, want)
		}
	}
	mu.Lock()
	got := peak
	mu.Unlock()
	if got < 2 || got > metadataFetchConcurrency {
		t.Fatalf("metadata concurrency peak = %d, want 2..%d", got, metadataFetchConcurrency)
	}
}

func TestListOlderReturnsPartialPageOnDeadline(t *testing.T) {
	srv := newGmailTestServer(t)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gmail/v1/users/me/messages" {
			jsonReply(http.StatusOK, `{"messages":[{"id":"m1"},{"id":"m2"},{"id":"m3"},{"id":"m4"}]}`)(w, r)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
		if id == "m1" {
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, base, `["INBOX"]`))(w, r)
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	page, err := srv.provider(time.Time{}).ListOlder(ctx, domain.ListOlderQuery{FolderID: "INBOX", Limit: 4})
	if err != nil {
		t.Fatalf("ListOlder error = %v, want partial page", err)
	}
	if len(page.Messages) != 1 || page.Messages[0].ProviderID != "m1" || !page.HasMore {
		t.Fatalf("ListOlder page = %+v, want m1 with HasMore", page)
	}
}

func TestListOlderStopsBeforeQuotaExhaustedDeadline(t *testing.T) {
	srv := newGmailTestServer(t)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var metadataCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gmail/v1/users/me/messages" {
			jsonReply(http.StatusOK, `{"messages":[{"id":"m1"},{"id":"m2"},{"id":"m3"},{"id":"m4"},{"id":"m5"}]}`)(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/") {
			http.NotFound(w, r)
			return
		}
		n := metadataCalls.Add(1)
		id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
		jsonReply(http.StatusOK, listOlderFixtureMessage(id, base.Add(-time.Duration(n)*time.Minute), `["INBOX"]`))(w, r)
	})
	p := New(Config{
		MailboxID:   "mb_test",
		Email:       "owner@example.com",
		BaseURL:     srv.server.URL + "/gmail/v1",
		HTTPClient:  srv.server.Client(),
		TokenSource: func(context.Context) (string, error) { return "test-token", nil },
		Now:         func() time.Time { return time.Time{} },
		Quota:       newQuotaLimiter(1, 100),
	}).(*Provider)
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	page, err := p.ListOlder(ctx, domain.ListOlderQuery{FolderID: "INBOX", Limit: 5})
	if err != nil {
		t.Fatalf("ListOlder error = %v, want partial page", err)
	}
	if len(page.Messages) != 4 || !page.HasMore {
		t.Fatalf("ListOlder page = %+v, want 4 messages and HasMore", page)
	}
	if metadataCalls.Load() != 4 {
		t.Fatalf("metadata requests = %d, want 4 (fifth must be skipped as over budget)", metadataCalls.Load())
	}
}
