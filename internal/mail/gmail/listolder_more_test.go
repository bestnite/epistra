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
		case r.URL.Path == "/gmail/v1/users/me/messages" && r.URL.Query().Get("pageToken") == "":
			listCalls.Add(1)
			q := r.URL.Query()
			if q.Get("maxResults") != "3" || q.Get("pageToken") != "" {
				t.Errorf("first list query = %v", q)
			}
			jsonReply(http.StatusOK, `{"messages":[{"id":"m1"},{"id":"m2"},{"id":"m3"}],"nextPageToken":"older-page"}`)(w, r)
		case r.URL.Path == "/gmail/v1/users/me/messages" && r.URL.Query().Get("pageToken") == "older-page":
			listCalls.Add(1)
			q := r.URL.Query()
			if q.Get("maxResults") != "1" {
				t.Errorf("probe list query = %v", q)
			}
			jsonReply(http.StatusOK, `{"messages":[{"id":"m4"}]}`)(w, r)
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
	if metadataCalls.Load() != 3 || listCalls.Load() != 2 {
		t.Fatalf("metadata requests = %d, list requests = %d, want 3 and 2", metadataCalls.Load(), listCalls.Load())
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

func TestListOlderRemainingCandidatesAllFilteredIsExhausted(t *testing.T) {
	srv := newGmailTestServer(t)
	boundary := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var listCalls atomic.Int32
	var metadataCalls atomic.Int32
	at := map[string]time.Time{
		"a": boundary.Add(-time.Minute),
		"b": boundary.Add(-2 * time.Minute),
		"c": boundary.Add(-3 * time.Minute),
		"d": boundary.Add(time.Hour),
	}
	labels := map[string]string{
		"a": `["INBOX","UNREAD"]`,
		"b": `["INBOX","UNREAD"]`,
		"c": `["INBOX"]`,
		"d": `["INBOX","UNREAD"]`,
	}
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			listCalls.Add(1)
			jsonReply(http.StatusOK, `{"messages":[{"id":"a"},{"id":"b"},{"id":"c"},{"id":"d"}]}`)(w, r)
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			metadataCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, at[id], labels[id]))(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	page, err := srv.provider(time.Time{}).ListOlder(context.Background(), domain.ListOlderQuery{
		FolderID: "INBOX", Before: boundary, UnreadOnly: true, Limit: 2,
	})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 2 || page.Messages[0].ProviderID != "a" || page.Messages[1].ProviderID != "b" {
		t.Fatalf("ListOlder messages = %+v", page.Messages)
	}
	if page.HasMore {
		t.Fatal("ListOlder HasMore = true, want false when all remaining candidates are filtered")
	}
	if metadataCalls.Load() != 4 || listCalls.Load() != 1 {
		t.Fatalf("metadata requests = %d, list requests = %d, want 4 and 1", metadataCalls.Load(), listCalls.Load())
	}
}

func TestListOlderProbeStopsAtFirstValidExtraWithoutOverfetch(t *testing.T) {
	srv := newGmailTestServer(t)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var metadataCalls atomic.Int32
	var fetched sync.Map
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			jsonReply(http.StatusOK, `{"messages":[
				{"id":"m1"},{"id":"m2"},{"id":"m3"},{"id":"m4"},
				{"id":"m5"},{"id":"m6"},{"id":"m7"},{"id":"m8"}
			]}`)(w, r)
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			metadataCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			fetched.Store(id, true)
			labels := `["INBOX","UNREAD"]`
			if id == "m3" {
				labels = `["INBOX"]`
			}
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, base.Add(-time.Minute), labels))(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	page, err := srv.provider(time.Time{}).ListOlder(context.Background(), domain.ListOlderQuery{
		FolderID: "INBOX", UnreadOnly: true, Limit: 2,
	})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 2 || !page.HasMore {
		t.Fatalf("ListOlder page = %+v, want 2 messages and HasMore", page)
	}
	if metadataCalls.Load() != 4 {
		t.Fatalf("metadata requests = %d, want 4 (m1, m2, filtered m3, valid m4 only)", metadataCalls.Load())
	}
	for _, id := range []string{"m5", "m6", "m7", "m8"} {
		if _, ok := fetched.Load(id); ok {
			t.Fatalf("probe fetched %s after finding valid extra candidate m4", id)
		}
	}
}

func TestListOlderProbeNextPageWithFilters(t *testing.T) {
	srv := newGmailTestServer(t)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var listCalls atomic.Int32
	var metadataCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			call := listCalls.Add(1)
			q := r.URL.Query()
			switch call {
			case 1:
				if q.Get("maxResults") != "2" || q.Get("pageToken") != "" {
					t.Errorf("first list query = %v", q)
				}
				jsonReply(http.StatusOK, `{"messages":[{"id":"a"},{"id":"b"}],"nextPageToken":"p2"}`)(w, r)
			case 2:
				if q.Get("maxResults") != "1" || q.Get("pageToken") != "p2" {
					t.Errorf("probe list query = %v", q)
				}
				jsonReply(http.StatusOK, `{"messages":[{"id":"c"}]}`)(w, r)
			default:
				t.Errorf("unexpected list request %d", call)
				http.NotFound(w, r)
			}
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			metadataCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, base.Add(-time.Minute), `["INBOX","UNREAD"]`))(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	page, err := srv.provider(time.Time{}).ListOlder(context.Background(), domain.ListOlderQuery{
		FolderID: "INBOX", UnreadOnly: true, Limit: 2,
	})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 2 || !page.HasMore {
		t.Fatalf("ListOlder page = %+v, want 2 messages and HasMore", page)
	}
	if metadataCalls.Load() != 3 || listCalls.Load() != 2 {
		t.Fatalf("metadata requests = %d, list requests = %d, want 3 and 2", metadataCalls.Load(), listCalls.Load())
	}
}

func TestListOlderProbeDeadlineKeepsPartialPage(t *testing.T) {
	srv := newGmailTestServer(t)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var metadataCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gmail/v1/users/me/messages" {
			jsonReply(http.StatusOK, `{"messages":[{"id":"a"},{"id":"b"},{"id":"c"}]}`)(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/") {
			http.NotFound(w, r)
			return
		}
		metadataCalls.Add(1)
		id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
		if id == "c" {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		at := base
		if id == "b" {
			at = base.Add(-time.Minute)
		}
		jsonReply(http.StatusOK, listOlderFixtureMessage(id, at, `["INBOX","UNREAD"]`))(w, r)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	page, err := srv.provider(time.Time{}).ListOlder(ctx, domain.ListOlderQuery{
		FolderID: "INBOX", UnreadOnly: true, Limit: 2,
	})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 2 || page.Messages[0].ProviderID != "a" || page.Messages[1].ProviderID != "b" || !page.HasMore {
		t.Fatalf("ListOlder page = %+v, want a,b with HasMore", page)
	}
	if metadataCalls.Load() != 3 {
		t.Fatalf("metadata requests = %d, want 3 (probe c must be attempted and time out)", metadataCalls.Load())
	}
}

func gmailRecordedCost(req recordedRequest) int {
	return gmailRequestCost(req.Method, strings.TrimPrefix(req.Path, "/gmail/v1"), req.Query)
}

func TestListOlderProbeUsesServerDateWindowAndFilters(t *testing.T) {
	srv := newGmailTestServer(t)
	boundary := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var listCalls atomic.Int32
	var metadataCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			call := listCalls.Add(1)
			q := r.URL.Query()
			switch call {
			case 1:
				if q.Get("maxResults") != "2" || q.Get("pageToken") != "" {
					t.Errorf("first list query = %v", q)
				}
				if got := q.Get("q"); got != "before:2026/03/11 is:unread" {
					t.Errorf("first list q = %q", got)
				}
				jsonReply(http.StatusOK, `{"messages":[{"id":"a"},{"id":"b"}],"nextPageToken":"p2"}`)(w, r)
			case 2:
				if q.Get("maxResults") != "1" || q.Get("pageToken") != "" {
					t.Errorf("probe list query = %v", q)
				}
				if got := q.Get("q"); got != "before:2026/03/10 is:unread" {
					t.Errorf("probe list q = %q, want date-windowed server filter", got)
				}
				if q.Get("labelIds") != "INBOX" {
					t.Errorf("probe labelIds = %q", q.Get("labelIds"))
				}
				jsonReply(http.StatusOK, `{"messages":[{"id":"older"}]}`)(w, r)
			default:
				t.Errorf("unexpected list request %d: %v", call, q)
				http.NotFound(w, r)
			}
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			metadataCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			at := boundary.Add(-time.Hour)
			if id == "older" {
				at = boundary.Add(-24 * time.Hour)
			}
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, at, `["INBOX","UNREAD"]`))(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	page, err := srv.provider(time.Time{}).ListOlder(context.Background(), domain.ListOlderQuery{
		FolderID: "INBOX", Before: boundary, UnreadOnly: true, Limit: 2,
	})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 2 || !page.HasMore {
		t.Fatalf("ListOlder page = %+v, want full page and HasMore", page)
	}
	if listCalls.Load() != 2 || metadataCalls.Load() != 3 {
		t.Fatalf("list = %d, metadata = %d, want 2 and 3 (no p2 scan)", listCalls.Load(), metadataCalls.Load())
	}
}

func TestListOlderProbeConvergesWhenAllCandidatesFiltered(t *testing.T) {
	srv := newGmailTestServer(t)
	boundary := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var listCalls atomic.Int32
	var metadataCalls atomic.Int32
	var skipPages atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			q := r.URL.Query()
			if q.Get("maxResults") == "2" {
				listCalls.Add(1)
				jsonReply(http.StatusOK, `{"messages":[{"id":"a"},{"id":"b"}],"nextPageToken":"p2"}`)(w, r)
				return
			}
			listCalls.Add(1)
			n := skipPages.Add(1)
			jsonReply(http.StatusOK, fmt.Sprintf(`{"messages":[{"id":"s%d"}],"nextPageToken":"sp%d"}`, n, n+1))(w, r)
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			metadataCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			labels := `["INBOX"]`
			if id == "a" || id == "b" {
				labels = `["INBOX","UNREAD"]`
			}
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, boundary.Add(-time.Hour), labels))(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	page, err := srv.provider(time.Time{}).ListOlder(context.Background(), domain.ListOlderQuery{
		FolderID: "INBOX", Before: boundary, UnreadOnly: true, Limit: 2,
	})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 2 || !page.HasMore {
		t.Fatalf("ListOlder page = %+v, want full page and conservative HasMore", page)
	}
	if got := listCalls.Load(); got != 1+gmailOlderProbeMaxListRequests {
		t.Fatalf("list requests = %d, want bounded at %d", got, 1+gmailOlderProbeMaxListRequests)
	}
	if got := metadataCalls.Load(); got > 2+gmailOlderProbeMaxMetadataRequests {
		t.Fatalf("metadata requests = %d, want at most %d", got, 2+gmailOlderProbeMaxMetadataRequests)
	}
	probeCost := 0
	for i, req := range srv.requests() {
		if i == 0 {
			continue // main list
		}
		if strings.HasPrefix(req.Path, "/gmail/v1/users/me/messages/") && (i == 1 || i == 2) {
			continue // main page metadata
		}
		probeCost += gmailRecordedCost(req)
	}
	if probeCost > gmailOlderProbeMaxQuotaUnits {
		t.Fatalf("probe quota cost = %d, want at most %d", probeCost, gmailOlderProbeMaxQuotaUnits)
	}
}

func TestListOlderProbeFilteredPagesConvergeToNoMore(t *testing.T) {
	srv := newGmailTestServer(t)
	boundary := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var listCalls atomic.Int32
	var metadataCalls atomic.Int32
	var skipCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			listCalls.Add(1)
			q := r.URL.Query()
			switch {
			case q.Get("maxResults") == "2":
				jsonReply(http.StatusOK, `{"messages":[{"id":"a"},{"id":"b"}],"nextPageToken":"p2"}`)(w, r)
			case q.Get("q") == "before:2026/03/10 is:unread":
				switch skipCalls.Add(1) {
				case 1:
					jsonReply(http.StatusOK, `{"messages":[{"id":"s1"}],"nextPageToken":"skip2"}`)(w, r)
				case 2:
					jsonReply(http.StatusOK, `{"messages":[{"id":"s2"}]}`)(w, r)
				default:
					t.Errorf("unexpected skip page %d", skipCalls.Load())
					http.NotFound(w, r)
				}
			case q.Get("pageToken") == "p2":
				jsonReply(http.StatusOK, `{"messages":[{"id":"b3"}]}`)(w, r)
			default:
				t.Errorf("unexpected list query = %v", q)
				http.NotFound(w, r)
			}
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			metadataCalls.Add(1)
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			labels := `["INBOX"]`
			if id == "a" || id == "b" {
				labels = `["INBOX","UNREAD"]`
			}
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, boundary.Add(-time.Hour), labels))(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	page, err := srv.provider(time.Time{}).ListOlder(context.Background(), domain.ListOlderQuery{
		FolderID: "INBOX", Before: boundary, UnreadOnly: true, Limit: 2,
	})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 2 || page.HasMore {
		t.Fatalf("ListOlder page = %+v, want full page and HasMore=false when probe exhausts all filtered pages", page)
	}
	if listCalls.Load() != 4 || metadataCalls.Load() != 5 {
		t.Fatalf("list = %d, metadata = %d, want 4 and 5", listCalls.Load(), metadataCalls.Load())
	}
}

func TestListOlderProbeListDeadlineKeepsPageAndConservativeHasMore(t *testing.T) {
	srv := newGmailTestServer(t)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	var probeLists atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			q := r.URL.Query()
			if q.Get("pageToken") == "" {
				jsonReply(http.StatusOK, `{"messages":[{"id":"a"},{"id":"b"}],"nextPageToken":"p2"}`)(w, r)
				return
			}
			probeLists.Add(1)
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"):
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			jsonReply(http.StatusOK, listOlderFixtureMessage(id, base.Add(-time.Minute), `["INBOX","UNREAD"]`))(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	page, err := srv.provider(time.Time{}).ListOlder(ctx, domain.ListOlderQuery{
		FolderID: "INBOX", UnreadOnly: true, Limit: 2,
	})
	if err != nil {
		t.Fatalf("ListOlder error = %v, want partial page", err)
	}
	if len(page.Messages) != 2 || !page.HasMore {
		t.Fatalf("ListOlder page = %+v, want a,b with HasMore", page)
	}
	if probeLists.Load() != 1 {
		t.Fatalf("probe list requests = %d, want 1 before deadline", probeLists.Load())
	}
}
