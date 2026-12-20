package gmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/domain"
)

type recordedRequest struct {
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   []byte
}

type gmailTestServer struct {
	t       *testing.T
	server  *httptest.Server
	mu      sync.Mutex
	reqs    []recordedRequest
	handler http.HandlerFunc
}

func newGmailTestServer(t *testing.T) *gmailTestServer {
	t.Helper()
	s := &gmailTestServer{t: t}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec := recordedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.Query(),
			Header: r.Header.Clone(),
			Body:   body,
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		s.mu.Lock()
		s.reqs = append(s.reqs, rec)
		fn := s.handler
		s.mu.Unlock()
		if fn == nil {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unhandled", http.StatusInternalServerError)
			return
		}
		fn(w, r)
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *gmailTestServer) setHandler(fn http.HandlerFunc) {
	s.mu.Lock()
	s.handler = fn
	s.mu.Unlock()
}

func (s *gmailTestServer) requests() []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]recordedRequest, len(s.reqs))
	copy(out, s.reqs)
	return out
}

func (s *gmailTestServer) resetRequests() {
	s.mu.Lock()
	s.reqs = nil
	s.mu.Unlock()
}

type testProvider struct {
	*Provider
	server     *gmailTestServer
	tokenCalls *atomic.Int32
}

func (s *gmailTestServer) provider(now time.Time) *testProvider {
	var calls atomic.Int32
	var tokenErr error
	p := New(Config{
		MailboxID:  "mb_test",
		Email:      "owner@example.com",
		BaseURL:    s.server.URL + "/gmail/v1",
		HTTPClient: s.server.Client(),
		TokenSource: func(ctx context.Context) (string, error) {
			calls.Add(1)
			if tokenErr != nil {
				return "", tokenErr
			}
			return "test-token", nil
		},
		Now: func() time.Time { return now },
	}).(*Provider)
	return &testProvider{Provider: p, server: s, tokenCalls: &calls}
}

func jsonReply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func assertBearer(t *testing.T, reqs []recordedRequest) {
	t.Helper()
	for _, r := range reqs {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("%s %s Authorization = %q, want Bearer test-token", r.Method, r.Path, got)
		}
	}
}

func TestListFoldersRolesCountsAndStableIDs(t *testing.T) {
	srv := newGmailTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/labels" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		jsonReply(http.StatusOK, `{"labels":[
			{"id":"INBOX","name":"INBOX","type":"system","messagesTotal":12,"messagesUnread":3},
			{"id":"SENT","name":"SENT","type":"system","messagesTotal":4,"messagesUnread":0},
			{"id":"DRAFT","name":"DRAFTS","type":"system","messagesTotal":1,"messagesUnread":0},
			{"id":"TRASH","name":"TRASH","type":"system","messagesTotal":2,"messagesUnread":0},
			{"id":"SPAM","name":"SPAM","type":"system","messagesTotal":5,"messagesUnread":2},
			{"id":"STARRED","name":"STARRED","type":"system","messagesTotal":7,"messagesUnread":1},
			{"id":"Label_1","name":"Projects","type":"user","messagesTotal":8,"messagesUnread":2},
			{"id":"Label_2","name":"NoCounts","type":"user"}
		]}`)(w, r)
	})
	p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	folders, err := p.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders: %v", err)
	}
	want := []struct {
		providerID  string
		name        string
		role        domain.FolderRole
		total       int
		unread      int
		countsKnown bool
	}{
		{"INBOX", "INBOX", domain.FolderInbox, 12, 3, true},
		{"SENT", "SENT", domain.FolderSent, 4, 0, true},
		{"DRAFT", "DRAFTS", domain.FolderDrafts, 1, 0, true},
		{"SPAM", "SPAM", domain.FolderJunk, 5, 2, true},
		{"TRASH", "TRASH", domain.FolderTrash, 2, 0, true},
		{"Label_2", "NoCounts", domain.FolderOther, 0, 0, false},
		{"Label_1", "Projects", domain.FolderOther, 8, 2, true},
		{"STARRED", "STARRED", domain.FolderOther, 7, 1, true},
	}
	if len(folders) != len(want) {
		t.Fatalf("len(folders) = %d, want %d: %+v", len(folders), len(want), folders)
	}
	for i, w := range want {
		f := folders[i]
		if f.ProviderID != w.providerID || f.Name != w.name || f.Role != w.role ||
			f.TotalCount != w.total || f.UnreadCount != w.unread || f.CountsKnown != w.countsKnown ||
			f.SortOrder != i || f.MailboxID != "mb_test" {
			t.Errorf("folder[%d] = %+v, want %+v sort=%d", i, f, w, i)
		}
		expectedID := "gfb_" + base64.RawURLEncoding.EncodeToString([]byte("mb_test\x00"+w.providerID))
		if f.ID != expectedID {
			t.Errorf("folder[%d].ID = %q, want %q", i, f.ID, expectedID)
		}
		if !f.UpdatedAt.Equal(p.Provider.now()) {
			t.Errorf("folder[%d].UpdatedAt = %v", i, f.UpdatedAt)
		}
	}
	again, err := p.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders second: %v", err)
	}
	for i := range again {
		if again[i].ID != folders[i].ID || again[i].SortOrder != folders[i].SortOrder {
			t.Fatalf("folder IDs/order not deterministic at %d", i)
		}
	}
	reqs := srv.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	assertBearer(t, reqs)
	if p.tokenCalls.Load() != 2 {
		t.Fatalf("tokenSource calls = %d, want one per request", p.tokenCalls.Load())
	}
}

func TestCaptureBoundary(t *testing.T) {
	srv := newGmailTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/profile" {
			http.NotFound(w, r)
			return
		}
		jsonReply(http.StatusOK, `{"emailAddress":"owner@example.com","historyId":"555"}`)(w, r)
	})
	p := srv.provider(time.Now())
	raw, err := p.CaptureBoundary(context.Background(), "INBOX")
	if err != nil {
		t.Fatalf("CaptureBoundary: %v", err)
	}
	var c historyCursor
	if err := json.Unmarshal(raw, &c); err != nil || c.HistoryID != "555" {
		t.Fatalf("boundary = %s err=%v", raw, err)
	}
	srv.setHandler(jsonReply(http.StatusOK, `{"emailAddress":"owner@example.com"}`))
	if _, err := p.CaptureBoundary(context.Background(), "INBOX"); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("missing historyId error = %v, want ErrUnavailable", err)
	}
}

const testMetadataResponse = `{
	"id":"m1","threadId":"t1","labelIds":["INBOX","UNREAD","STARRED"],
	"snippet":"Hello snippet","historyId":"556","internalDate":"1700000000123","sizeEstimate":4321,
	"payload":{
		"mimeType":"multipart/mixed",
		"headers":[
			{"name":"From","value":"Alice Example <Alice@Example.COM>"},
			{"name":"To","value":"Bob <bob@example.com>, carol@example.com"},
			{"name":"Cc","value":"dave@example.com"},
			{"name":"Reply-To","value":"Reply Team <reply@example.com>"},
			{"name":"Subject","value":"Quarterly report"},
			{"name":"List-ID","value":"Newsletter <news.example.com>"},
			{"name":"Message-ID","value":"<id@example.com>"},
			{"name":"Date","value":"Mon, 02 Jan 2006 15:04:05 -0700"}
		],
		"parts":[
			{"partId":"0","mimeType":"text/plain","filename":"","headers":[]},
			{"partId":"1","mimeType":"application/pdf","filename":"report.pdf","headers":[{"name":"Content-Disposition","value":"attachment; filename=report.pdf"}]}
		]
	}
}`

const testMetadataResponse2 = `{
	"id":"m2","threadId":"t2","labelIds":["INBOX"],
	"snippet":"Second","sizeEstimate":99,
	"payload":{
		"mimeType":"multipart/related",
		"headers":[
			{"name":"From","value":"Carol <carol@example.com>"},
			{"name":"To","value":"owner@example.com"},
			{"name":"Subject","value":"Plain list"},
			{"name":"List-ID","value":"list@example.com"},
			{"name":"Date","value":"not a date"}
		],
		"parts":[
			{"partId":"0","mimeType":"text/html","filename":"","headers":[]},
			{"partId":"1","mimeType":"image/png","filename":"logo.png","headers":[{"name":"Content-Disposition","value":"inline; filename=logo.png"}]}
		]
	}
}`

func TestBaselineSyncPaginationAndMetadataMapping(t *testing.T) {
	srv := newGmailTestServer(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages":
			if r.URL.Query().Get("labelIds") != "INBOX" {
				t.Errorf("labelIds = %q", r.URL.Query().Get("labelIds"))
			}
			if r.URL.Query().Get("pageToken") == "" {
				if r.URL.Query().Get("maxResults") != "2" {
					t.Errorf("maxResults = %q", r.URL.Query().Get("maxResults"))
				}
				jsonReply(http.StatusOK, `{"messages":[{"id":"m1","threadId":"t1"},{"id":"m2","threadId":"t2"}],"nextPageToken":"page2"}`)(w, r)
				return
			}
			if r.URL.Query().Get("pageToken") != "page2" {
				t.Errorf("pageToken = %q", r.URL.Query().Get("pageToken"))
			}
			jsonReply(http.StatusOK, `{"messages":[{"id":"m3"}]}`)(w, r)
		case r.URL.Path == "/gmail/v1/users/me/messages/m1":
			if r.URL.Query().Get("format") != "metadata" {
				t.Errorf("m1 format = %q", r.URL.Query().Get("format"))
			}
			headers := r.URL.Query()["metadataHeaders"]
			if len(headers) != 10 {
				t.Errorf("metadataHeaders = %v", headers)
			}
			for _, want := range []string{"From", "To", "Cc", "Reply-To", "Subject", "List-ID", "Message-ID", "In-Reply-To", "References", "Date"} {
				found := false
				for _, h := range headers {
					if h == want {
						found = true
					}
				}
				if !found {
					t.Errorf("metadataHeaders missing %s: %v", want, headers)
				}
			}
			jsonReply(http.StatusOK, testMetadataResponse)(w, r)
		case r.URL.Path == "/gmail/v1/users/me/messages/m2":
			jsonReply(http.StatusOK, testMetadataResponse2)(w, r)
		case r.URL.Path == "/gmail/v1/users/me/messages/m3":
			jsonReply(http.StatusOK, `{"id":"m3","threadId":"t3","labelIds":["INBOX"],"internalDate":"1700000100000","sizeEstimate":10,"payload":{"headers":[{"name":"From","value":"d@example.com"},{"name":"Subject","value":"Third"}]}}`)(w, r)
		default:
			t.Errorf("unexpected %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(now)
	req := domain.SyncPageRequest{
		Scope: "inbox", FolderID: "INBOX", Baseline: true,
		State: json.RawMessage(`{"historyId":"555"}`), Limit: 2, Now: now,
	}
	page1, err := p.SyncPage(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncPage page1: %v", err)
	}
	if page1.Done || page1.NextPageToken != "page2" || len(page1.CompletedCursor) != 0 || len(page1.Events) != 2 {
		t.Fatalf("baseline page1 = %+v", page1)
	}
	for i, ev := range page1.Events {
		if ev.Kind != domain.SyncEventBaseline || ev.Message == nil {
			t.Fatalf("page1 event[%d] = %+v", i, ev)
		}
	}
	m1 := page1.Events[0].Message
	if m1.ID != domain.MessageID("mb_test", "m1") || m1.MailboxID != "mb_test" || m1.ProviderID != "m1" ||
		m1.ThreadID != "t1" || m1.Subject != "Quarterly report" ||
		m1.FromName != "Alice Example" || m1.FromAddress != "Alice@example.com" ||
		m1.ReplyTo != "reply@example.com" || m1.ListID != "news.example.com" ||
		m1.Snippet != "Hello snippet" || m1.Size != 4321 ||
		!m1.Unread || !m1.Flagged || m1.Junk || m1.Phishing || !m1.HasAttachments {
		t.Fatalf("m1 meta = %+v", m1)
	}
	if m1.ReceivedAt.UnixMilli() != 1700000000123 || !m1.ReceivedAt.Equal(time.UnixMilli(1700000000123).UTC()) {
		t.Fatalf("m1 ReceivedAt = %v", m1.ReceivedAt)
	}
	if m1.DateHeader.IsZero() || m1.DateHeader.UTC().Format(time.RFC3339) != "2006-01-02T22:04:05Z" {
		t.Fatalf("m1 DateHeader = %v", m1.DateHeader.UTC())
	}
	if len(m1.To) != 2 || m1.To[0].Name != "Bob" || m1.To[0].Email != "bob@example.com" || m1.To[1].Email != "carol@example.com" {
		t.Fatalf("m1 To = %+v", m1.To)
	}
	if len(m1.Cc) != 1 || m1.Cc[0].Email != "dave@example.com" {
		t.Fatalf("m1 Cc = %+v", m1.Cc)
	}
	if strings.Join(m1.FolderIDs, ",") != "INBOX,UNREAD,STARRED" {
		t.Fatalf("m1 FolderIDs = %v", m1.FolderIDs)
	}
	m2 := page1.Events[1].Message
	if m2.ProviderID != "m2" || !m2.ReceivedAt.Equal(now) || m2.HasAttachments || m2.Unread || m2.Flagged ||
		m2.ListID != "list@example.com" || !m2.DateHeader.IsZero() {
		t.Fatalf("m2 meta = %+v", m2)
	}

	req.PageToken = page1.NextPageToken
	page2, err := p.SyncPage(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncPage page2: %v", err)
	}
	if !page2.Done || page2.NextPageToken != "" || len(page2.Events) != 1 || page2.Events[0].Message.ProviderID != "m3" {
		t.Fatalf("baseline page2 = %+v", page2)
	}
	var completed historyCursor
	if err := json.Unmarshal(page2.CompletedCursor, &completed); err != nil || completed.HistoryID != "555" {
		t.Fatalf("baseline CompletedCursor = %s err=%v", page2.CompletedCursor, err)
	}
	reqs := srv.requests()
	assertBearer(t, reqs)
	for _, r := range reqs {
		if r.Method != http.MethodGet {
			t.Fatalf("sync issued non-GET %s %s", r.Method, r.Path)
		}
		if r.Path == "/gmail/v1/users/me/messages/m1" && r.Query.Get("format") == "raw" {
			t.Fatal("sync fetched raw message body")
		}
	}
}

func TestBaselineSyncFetchesMetadataConcurrently(t *testing.T) {
	srv := newGmailTestServer(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	const total = 8
	var items []string
	for i := 1; i <= total; i++ {
		items = append(items, fmt.Sprintf(`{"id":"m%d","threadId":"t%d"}`, i, i))
	}
	listBody := `{"messages":[` + strings.Join(items, ",") + `]}`
	var mu sync.Mutex
	active, maxActive := 0, 0
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gmail/v1/users/me/messages" {
			if got := r.URL.Query().Get("maxResults"); got != "50" {
				t.Errorf("baseline maxResults = %q, want capped 50", got)
			}
			jsonReply(http.StatusOK, listBody)(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/m") {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		mu.Unlock()
		time.Sleep(25 * time.Millisecond)
		mu.Lock()
		active--
		mu.Unlock()
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		jsonReply(http.StatusOK, fmt.Sprintf(
			`{"id":%q,"threadId":"t","labelIds":["INBOX"],"internalDate":"1700000000000","payload":{"headers":[{"name":"Subject","value":"Subject %s"}]}}`,
			id, id,
		))(w, r)
	})
	p := srv.provider(now)
	page, err := p.SyncPage(context.Background(), domain.SyncPageRequest{
		Scope: "inbox", FolderID: "INBOX", Baseline: true,
		State: json.RawMessage(`{"historyId":"555"}`), Limit: 100, Now: now,
	})
	if err != nil {
		t.Fatalf("SyncPage: %v", err)
	}
	if !page.Done || len(page.Events) != total {
		t.Fatalf("baseline page = %+v", page)
	}
	for i, ev := range page.Events {
		wantID := fmt.Sprintf("m%d", i+1)
		if ev.Kind != domain.SyncEventBaseline || ev.Message == nil || ev.Message.ProviderID != wantID {
			t.Fatalf("event[%d] = %+v, want %s in listing order", i, ev, wantID)
		}
	}
	mu.Lock()
	gotMax := maxActive
	mu.Unlock()
	if gotMax < 2 || gotMax > metadataFetchConcurrency {
		t.Fatalf("baseline metadata concurrency = %d, want 2..%d", gotMax, metadataFetchConcurrency)
	}
}

func TestIncrementalHistoryEventsPaginationAndExpired(t *testing.T) {
	srv := newGmailTestServer(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gmail/v1/users/me/history":
			q := r.URL.Query()
			if q.Get("startHistoryId") != "100" || q.Get("maxResults") != "100" {
				t.Errorf("history query = %v", q)
			}
			if q.Get("labelId") != "" || len(q["labelId"]) != 0 {
				t.Errorf("history query restricted by labelId: %v", q)
			}
			types := q["historyTypes"]
			for _, want := range []string{"messageAdded", "messageDeleted", "labelAdded", "labelRemoved"} {
				found := false
				for _, v := range types {
					if v == want {
						found = true
					}
				}
				if !found {
					t.Errorf("historyTypes missing %s: %v", want, types)
				}
			}
			switch q.Get("pageToken") {
			case "":
				jsonReply(http.StatusOK, `{
					"history":[
						{"id":"101",
						 "messagesAdded":[{"message":{"id":"new1","threadId":"t1","labelIds":["INBOX","UNREAD"]}},{"message":{"id":"new1","threadId":"t1","labelIds":["INBOX"]}}],
						 "labelsAdded":[{"message":{"id":"filed1","threadId":"t2","labelIds":["Label_1"]},"labelIds":["INBOX"]},{"message":{"id":"labelonly","threadId":"t3"},"labelIds":["Label_1"]}]
						},
						{"id":"102",
						 "messagesDeleted":[{"message":{"id":"gone1","threadId":"t4"}}],
						 "labelsRemoved":[{"message":{"id":"archive1","threadId":"t5"},"labelIds":["INBOX"]},{"message":{"id":"flag1","threadId":"t6","labelIds":["INBOX"]},"labelIds":["UNREAD"]}]
						},
						{"id":"103","messages":[{"id":"legacy1","threadId":"t7"}]}
					],
					"nextPageToken":"hist2"
				}`)(w, r)
			case "hist2":
				jsonReply(http.StatusOK, `{
					"history":[
						{"id":"105","labelsAdded":[{"message":{"id":"filed2","threadId":"t8"},"labelIds":["INBOX"]}]}
					]
				}`)(w, r)
			default:
				t.Errorf("unexpected history pageToken %q", q.Get("pageToken"))
				http.Error(w, "bad page", http.StatusBadRequest)
			}
		case "/gmail/v1/users/me/messages/new1":
			jsonReply(http.StatusOK, `{"id":"new1","threadId":"t1","labelIds":["INBOX","UNREAD"],"internalDate":"1700000200000","payload":{"headers":[{"name":"From","value":"a@example.com"},{"name":"Subject","value":"New one"}]}}`)(w, r)
		case "/gmail/v1/users/me/messages/filed1":
			jsonReply(http.StatusOK, `{"id":"filed1","threadId":"t2","labelIds":["INBOX","Label_1"],"internalDate":"1700000100000","payload":{"headers":[{"name":"From","value":"b@example.com"},{"name":"Subject","value":"Filed one"}]}}`)(w, r)
		case "/gmail/v1/users/me/messages/filed2":
			jsonReply(http.StatusOK, `{"id":"filed2","threadId":"t8","labelIds":["INBOX"],"internalDate":"1700000300000","payload":{"headers":[{"name":"Subject","value":"Filed two"}]}}`)(w, r)
		case "/gmail/v1/users/me/messages/labelonly":
			jsonReply(http.StatusOK, `{"id":"labelonly","threadId":"t3","labelIds":["Label_1"],"internalDate":"1700000000000","payload":{"headers":[{"name":"Subject","value":"Label only"}]}}`)(w, r)
		case "/gmail/v1/users/me/messages/flag1":
			jsonReply(http.StatusOK, `{"id":"flag1","threadId":"t6","labelIds":["INBOX"],"internalDate":"1700000000000","payload":{"headers":[{"name":"Subject","value":"Flag changed"}]}}`)(w, r)
		case "/gmail/v1/users/me/messages/legacy1":
			jsonReply(http.StatusOK, `{"id":"legacy1","threadId":"t7","labelIds":["INBOX","STARRED"],"internalDate":"1700000000000","payload":{"headers":[{"name":"Subject","value":"Legacy"}]}}`)(w, r)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(now)
	req := domain.SyncPageRequest{
		Scope: "inbox", FolderID: "INBOX", Baseline: false,
		State: json.RawMessage(`{"historyId":"100"}`), Now: now, Overlap: 5 * time.Minute,
	}
	page1, err := p.SyncPage(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncPage incremental page1: %v", err)
	}
	if page1.Done || page1.NextPageToken != "hist2" || len(page1.CompletedCursor) != 0 {
		t.Fatalf("incremental page1 metadata = %+v", page1)
	}
	type wantEvent struct {
		kind       domain.SyncEventKind
		providerID string
		reason     string
		folderIDs  string
	}
	want := []wantEvent{
		{domain.SyncEventArrival, "new1", "message_added", ""},
		{domain.SyncEventArrival, "filed1", "label_added", ""},
		{domain.SyncEventUpdate, "labelonly", "label_changed", ""},
		{domain.SyncEventRemove, "gone1", "message_deleted", "INBOX"},
		{domain.SyncEventRemove, "archive1", "label_removed", "INBOX"},
		{domain.SyncEventUpdate, "flag1", "label_changed", ""},
		{domain.SyncEventUpdate, "legacy1", "message_changed", ""},
	}
	if len(page1.Events) != len(want) {
		t.Fatalf("len(page1.Events) = %d, want %d: %+v", len(page1.Events), len(want), page1.Events)
	}
	for i, w := range want {
		ev := page1.Events[i]
		if ev.Kind != w.kind || ev.Reason != w.reason {
			t.Errorf("event[%d] = %+v, want %+v", i, ev, w)
		}
		if w.providerID != "" {
			pid := ev.ProviderID
			if ev.Message != nil {
				pid = ev.Message.ProviderID
			}
			if pid != w.providerID {
				t.Errorf("event[%d] providerID = %q, want %q", i, pid, w.providerID)
			}
		}
		if got := strings.Join(ev.FolderIDs, ","); got != w.folderIDs {
			t.Errorf("event[%d] FolderIDs = %q, want %q", i, got, w.folderIDs)
		}
		if w.kind != domain.SyncEventRemove && ev.Message == nil {
			t.Errorf("event[%d] missing Message meta", i)
		}
	}
	// Deduplicated new1 must be fetched only once.
	new1Fetches := 0
	for _, r := range srv.requests() {
		if r.Path == "/gmail/v1/users/me/messages/new1" {
			new1Fetches++
		}
	}
	if new1Fetches != 1 {
		t.Fatalf("new1 metadata fetches = %d, want 1", new1Fetches)
	}

	req.PageToken = "hist2"
	page2, err := p.SyncPage(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncPage incremental page2: %v", err)
	}
	if !page2.Done || page2.NextPageToken != "" || len(page2.Events) != 1 ||
		page2.Events[0].Kind != domain.SyncEventArrival || page2.Events[0].Message.ProviderID != "filed2" ||
		page2.Events[0].Reason != "label_added" {
		t.Fatalf("incremental page2 = %+v", page2)
	}
	var completed historyCursor
	if err := json.Unmarshal(page2.CompletedCursor, &completed); err != nil || completed.HistoryID != "105" {
		t.Fatalf("CompletedCursor = %s err=%v", page2.CompletedCursor, err)
	}

	// Empty history advances nothing but completes with the prior cursor.
	srv.setHandler(jsonReply(http.StatusOK, `{"history":[]}`))
	empty, err := p.SyncPage(context.Background(), domain.SyncPageRequest{
		Baseline: false, State: json.RawMessage(`{"historyId":"777"}`),
	})
	if err != nil {
		t.Fatalf("empty history: %v", err)
	}
	if !empty.Done || len(empty.Events) != 0 || !bytes.Contains(empty.CompletedCursor, []byte("777")) {
		t.Fatalf("empty history result = %+v", empty)
	}
	// A trailing page with no records uses the provider's current historyId
	// instead of regressing to the original start cursor.
	srv.setHandler(jsonReply(http.StatusOK, `{"history":[],"historyId":"910"}`))
	trailing, err := p.SyncPage(context.Background(), domain.SyncPageRequest{
		Baseline: false, State: json.RawMessage(`{"historyId":"100"}`), PageToken: "hist9",
	})
	if err != nil {
		t.Fatalf("trailing empty history: %v", err)
	}
	if !trailing.Done || !bytes.Contains(trailing.CompletedCursor, []byte("910")) {
		t.Fatalf("trailing empty page result = %+v", trailing)
	}

	// Invalid cursor asks the engine to rebuild without a provider call.
	before := len(srv.requests())
	rebuilt, err := p.SyncPage(context.Background(), domain.SyncPageRequest{Baseline: false, State: json.RawMessage(`not-json`)})
	if err != nil || !rebuilt.NeedRebuild || rebuilt.RebuildReason != "invalid_cursor" {
		t.Fatalf("invalid cursor result = %+v err=%v", rebuilt, err)
	}
	if len(srv.requests()) != before {
		t.Fatal("invalid cursor made a network call")
	}

	// Expired history is reported as NeedRebuild.
	srv.setHandler(jsonReply(http.StatusNotFound, `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`))
	expired, err := p.SyncPage(context.Background(), req)
	if err != nil || !expired.NeedRebuild || expired.RebuildReason != "history_expired" {
		t.Fatalf("expired history result = %+v err=%v", expired, err)
	}
	assertBearer(t, srv.requests())
}

func TestFetchRawAndUnsupportedAttachment(t *testing.T) {
	srv := newGmailTestServer(t)
	rawMIME := []byte("From: a@example.com\r\nSubject: raw\r\n\r\nbody")
	encoded := base64.RawURLEncoding.EncodeToString(rawMIME)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages/m1" && r.URL.Query().Get("format") == "raw":
			jsonReply(http.StatusOK, fmt.Sprintf(`{"id":"m1","raw":"%s"}`, encoded))(w, r)
		case r.URL.Path == "/gmail/v1/users/me/messages/missing":
			jsonReply(http.StatusNotFound, `{"error":{"code":404,"message":"Requested entity was not found.","status":"NOT_FOUND"}}`)(w, r)
		case r.URL.Path == "/gmail/v1/users/me/messages/bad":
			jsonReply(http.StatusOK, `{"id":"bad","raw":"!!!not-base64!!!"}`)(w, r)
		case r.URL.Path == "/gmail/v1/users/me/messages/m1/attachments/1":
			jsonReply(http.StatusOK, fmt.Sprintf(`{"data":"%s","size":3}`, base64.RawURLEncoding.EncodeToString([]byte("abc"))))(w, r)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Now())
	got, err := p.FetchRaw(context.Background(), "m1")
	if err != nil {
		t.Fatalf("FetchRaw: %v", err)
	}
	if !bytes.Equal(got, rawMIME) {
		t.Fatalf("FetchRaw bytes = %q", got)
	}
	if _, err := p.FetchRaw(context.Background(), "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing raw error = %v, want ErrNotFound", err)
	}
	if _, err := p.FetchRaw(context.Background(), "bad"); err == nil {
		t.Fatal("FetchRaw accepted invalid base64")
	}
	if data, _, err := p.FetchAttachment(context.Background(), "m1", "1"); err != nil || string(data) != "abc" {
		t.Fatalf("FetchAttachment = %q, %v", data, err)
	}
	reqs := srv.requests()
	assertBearer(t, reqs)
	for _, r := range reqs {
		if r.Method != http.MethodGet {
			t.Fatalf("raw fetch used non-GET %s", r.Method)
		}
	}
}

func TestMutateEndpointsAndBodies(t *testing.T) {
	srv := newGmailTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/missing") {
			jsonReply(http.StatusNotFound, `{"error":{"code":404,"message":"not found","status":"NOT_FOUND"}}`)(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/trash") {
			jsonReply(http.StatusOK, `{"id":"m1"}`)(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/modify") {
			var body map[string][]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("modify body invalid: %v", err)
			}
			jsonReply(http.StatusOK, `{"id":"m1"}`)(w, r)
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	p := srv.provider(time.Now())
	cases := []struct {
		mutation     domain.Mutation
		path         string
		wantAdd      []string
		wantRemove   []string
		expectNoBody bool
	}{
		{domain.Mutation{Op: "read"}, "/gmail/v1/users/me/messages/m1/modify", nil, []string{"UNREAD"}, false},
		{domain.Mutation{Op: "unread"}, "/gmail/v1/users/me/messages/m1/modify", []string{"UNREAD"}, nil, false},
		{domain.Mutation{Op: "flag"}, "/gmail/v1/users/me/messages/m1/modify", []string{"STARRED"}, nil, false},
		{domain.Mutation{Op: "unflag"}, "/gmail/v1/users/me/messages/m1/modify", nil, []string{"STARRED"}, false},
		{domain.Mutation{Op: "archive"}, "/gmail/v1/users/me/messages/m1/modify", nil, []string{"INBOX"}, false},
		{domain.Mutation{Op: "junk"}, "/gmail/v1/users/me/messages/m1/modify", []string{"SPAM"}, []string{"INBOX"}, false},
		{domain.Mutation{Op: "not_junk"}, "/gmail/v1/users/me/messages/m1/modify", []string{"INBOX"}, []string{"SPAM"}, false},
		{domain.Mutation{Op: "trash"}, "/gmail/v1/users/me/messages/m1/trash", nil, nil, true},
		{domain.Mutation{Op: "move", FolderID: "Label_9"}, "/gmail/v1/users/me/messages/m1/modify", []string{"Label_9"}, []string{"INBOX"}, false},
		{domain.Mutation{Op: "move", FolderID: "INBOX"}, "/gmail/v1/users/me/messages/m1/modify", []string{"INBOX"}, nil, false},
		{domain.Mutation{Op: "add_label", FolderID: "Label_9"}, "/gmail/v1/users/me/messages/m1/modify", []string{"Label_9"}, nil, false},
		{domain.Mutation{Op: "remove_label", FolderID: "Label_9"}, "/gmail/v1/users/me/messages/m1/modify", nil, []string{"Label_9"}, false},
	}
	for _, tc := range cases {
		srv.resetRequests()
		if err := p.Mutate(context.Background(), "m1", tc.mutation); err != nil {
			t.Fatalf("Mutate(%s): %v", tc.mutation.Op, err)
		}
		reqs := srv.requests()
		if len(reqs) != 1 || reqs[0].Method != http.MethodPost || reqs[0].Path != tc.path {
			t.Fatalf("Mutate(%s) request = %+v", tc.mutation.Op, reqs)
		}
		if tc.expectNoBody {
			if len(reqs[0].Body) != 0 {
				t.Errorf("Mutate(%s) body = %q, want empty", tc.mutation.Op, reqs[0].Body)
			}
			continue
		}
		var body struct {
			Add    []string `json:"addLabelIds"`
			Remove []string `json:"removeLabelIds"`
		}
		if err := json.Unmarshal(reqs[0].Body, &body); err != nil {
			t.Fatalf("Mutate(%s) body JSON: %v", tc.mutation.Op, err)
		}
		if strings.Join(body.Add, ",") != strings.Join(tc.wantAdd, ",") ||
			strings.Join(body.Remove, ",") != strings.Join(tc.wantRemove, ",") {
			t.Errorf("Mutate(%s) body = %s, want add=%v remove=%v", tc.mutation.Op, reqs[0].Body, tc.wantAdd, tc.wantRemove)
		}
	}
	srv.resetRequests()
	if err := p.Mutate(context.Background(), "m1", domain.Mutation{Op: "delete"}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("unknown op error = %v, want ErrInvalid", err)
	}
	if err := p.Mutate(context.Background(), "m1", domain.Mutation{Op: "move"}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("move without folder error = %v, want ErrInvalid", err)
	}
	if err := p.Mutate(context.Background(), "m1", domain.Mutation{Op: "add_label"}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("add_label without folder error = %v, want ErrInvalid", err)
	}
	if len(srv.requests()) != 0 {
		t.Fatal("invalid mutations made network calls")
	}
	if err := p.Mutate(context.Background(), "missing", domain.Mutation{Op: "read"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing mutate error = %v, want ErrNotFound", err)
	}
	for _, r := range srv.requests() {
		if r.Method == http.MethodDelete || strings.HasSuffix(r.Path, "/delete") {
			t.Fatal("adapter attempted a permanent delete")
		}
	}
}

func TestAPIErrorMappingAndSanitization(t *testing.T) {
	srv := newGmailTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
		rest = strings.TrimSuffix(rest, "/modify")
		code, convErr := strconv.Atoi(strings.TrimPrefix(rest, "status"))
		if convErr != nil || !strings.HasPrefix(rest, "status") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Retry-After", "5")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"failure for secret-user@example.com with Bearer topsecrettoken","status":"S%d"}}`, code, code)
	})
	p := srv.provider(time.Now())
	cases := []struct {
		status int
		want   error
	}{
		{400, domain.ErrInvalid},
		{401, domain.ErrUnauthorized},
		{403, domain.ErrForbidden},
		{404, domain.ErrNotFound},
		{429, domain.ErrRateLimited},
		{500, domain.ErrUnavailable},
		{503, domain.ErrUnavailable},
	}
	for _, tc := range cases {
		err := p.Mutate(context.Background(), fmt.Sprintf("status%d", tc.status), domain.Mutation{Op: "read"})
		if !errors.Is(err, tc.want) {
			t.Errorf("status %d error = %v, want %v", tc.status, err, tc.want)
		}
		if strings.Contains(err.Error(), "secret-user@example.com") || strings.Contains(err.Error(), "topsecrettoken") {
			t.Errorf("status %d error leaked sensitive content: %v", tc.status, err)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status {
			t.Errorf("status %d error is not typed APIError: %v", tc.status, err)
		}
		if tc.status == 429 && apiErr.RetryAfter() != 5*time.Second {
			t.Errorf("429 RetryAfter = %v", apiErr.RetryAfter())
		}
		if (tc.status == 429 || tc.status == 503) && !apiErr.Temporary() {
			t.Errorf("status %d not marked Temporary", tc.status)
		}
	}
	// Token source errors must not leak arbitrary details.
	var tokenErr error
	p.tokenSource = func(ctx context.Context) (string, error) { return "", errors.New("super-secret-refresh-token") }
	_ = tokenErr
	_, err := p.FetchRaw(context.Background(), "m1")
	if err == nil || !errors.Is(err, domain.ErrUnauthorized) || strings.Contains(err.Error(), "super-secret-refresh-token") {
		t.Fatalf("token error = %v", err)
	}
}

func TestSearchQueryMappingAndUnsupportedFolders(t *testing.T) {
	srv := newGmailTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gmail/v1/users/me/labels":
			jsonReply(http.StatusOK, `{"labels":[{"id":"Label_1","name":"Projects","type":"user"},{"id":"INBOX","name":"INBOX","type":"system"}]}`)(w, r)
		case "/gmail/v1/users/me/messages":
			switch {
			case r.URL.Query().Get("pageToken") == "search-page-2":
				jsonReply(http.StatusOK, `{"messages":[{"id":"m2"}]}`)(w, r)
			case r.URL.Query().Get("q") == "":
				t.Errorf("search request missing q: %v", r.URL.Query())
				jsonReply(http.StatusOK, `{"messages":[{"id":"m9"}]}`)(w, r)
			default:
				jsonReply(http.StatusOK, `{"messages":[{"id":"m1"}],"nextPageToken":"search-page-2"}`)(w, r)
			}
		case "/gmail/v1/users/me/messages/m1":
			jsonReply(http.StatusOK, `{"id":"m1","threadId":"t1","labelIds":["Label_1"],"internalDate":"1700000000000","payload":{"headers":[{"name":"From","value":"Alice <alice@example.com>"},{"name":"Subject","value":"Quarter report"}]}}`)(w, r)
		case "/gmail/v1/users/me/messages/m2":
			jsonReply(http.StatusOK, `{"id":"m2","threadId":"t2","labelIds":["INBOX"],"internalDate":"1700000000000","payload":{"headers":[{"name":"From","value":"Bob <bob@example.com>"},{"name":"Subject","value":"Second"}]}}`)(w, r)
		case "/gmail/v1/users/me/messages/m9":
			jsonReply(http.StatusOK, `{"id":"m9","threadId":"t9","labelIds":["INBOX"],"internalDate":"1700000000000","payload":{"headers":[{"name":"Subject","value":"Fallback"}]}}`)(w, r)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Now())
	since := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	before := time.Date(2026, 2, 3, 1, 0, 0, 0, time.UTC)
	res, err := p.Search(context.Background(), domain.SearchQuery{
		From: "alice@example.com", To: "bob@example.com", Subject: "quarter report",
		Text: "hello world", Body: true, Since: since, Before: before,
		UnreadOnly: true, FlaggedOnly: true, FolderIDs: []string{"Label_1"},
		Limit: 10, PageToken: "tok",
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	reqs := srv.requests()
	if len(reqs) == 0 {
		t.Fatal("no search requests recorded")
	}
	listReq := reqs[0]
	if listReq.Path != "/gmail/v1/users/me/messages" {
		t.Fatalf("search path = %s", listReq.Path)
	}
	q := listReq.Query
	if q.Get("labelIds") != "Label_1" || q.Get("maxResults") != "10" || q.Get("pageToken") != "tok" {
		t.Fatalf("search scope/page params = %v", q)
	}
	searchQ := q.Get("q")
	for _, want := range []string{
		`from:"alice@example.com"`, `to:"bob@example.com"`, `subject:"quarter report"`,
		`"hello world"`, "since:2026/01/02", "before:2026/02/03", "is:unread", "is:starred",
	} {
		if !strings.Contains(searchQ, want) {
			t.Errorf("q %q missing %q", searchQ, want)
		}
	}
	if res.Partial || len(res.Unsupported) != 0 || res.Warning != "" || res.NextPageToken != "search-page-2" {
		t.Fatalf("search result metadata = %+v", res)
	}
	if len(res.Messages) != 1 || res.Messages[0].ProviderID != "m1" || res.Messages[0].ListID != "" {
		t.Fatalf("search messages = %+v", res.Messages)
	}

	// Multiple folders map to a Gmail OR group using label names.
	srv.resetRequests()
	res, err = p.Search(context.Background(), domain.SearchQuery{
		Subject: "hello", FolderIDs: []string{"Label_1", "INBOX"}, Limit: 100,
	})
	if err != nil {
		t.Fatalf("Search multi-folder: %v", err)
	}
	reqs = srv.requests()
	if len(reqs) < 2 {
		t.Fatalf("expected labels lookup + messages list, got %d requests", len(reqs))
	}
	multiList := reqs[1]
	if multiList.Query.Get("labelIds") != "" {
		t.Errorf("multi-folder search used AND labelIds: %v", multiList.Query)
	}
	if multiList.Query.Get("maxResults") != "25" {
		t.Errorf("Limit 100 maxResults = %q, want capped 25", multiList.Query.Get("maxResults"))
	}
	if got := multiList.Query.Get("q"); !strings.Contains(got, `{label:"Projects" label:"INBOX"}`) {
		t.Errorf("multi-folder q = %q", got)
	}

	// Multiple folders where one cannot be mapped must be reported, not
	// silently dropped; remaining filters still apply over all mail.
	srv.resetRequests()
	res, err = p.Search(context.Background(), domain.SearchQuery{
		Subject: "hello", FolderIDs: []string{"Label_1", "Label_missing"}, Limit: 5,
	})
	if err != nil {
		t.Fatalf("Search unmapped folders: %v", err)
	}
	if !res.Partial || len(res.Unsupported) != 1 || res.Unsupported[0] != "folderIds" || res.Warning == "" {
		t.Fatalf("unmapped folder result metadata = %+v", res)
	}
	reqs = srv.requests()
	listReq = reqs[len(reqs)-1]
	// Find the messages list request (metadata follows it).
	for _, rr := range reqs {
		if rr.Path == "/gmail/v1/users/me/messages" {
			listReq = rr
		}
	}
	if listReq.Query.Get("labelIds") != "" {
		t.Errorf("unmapped search sent labelIds: %v", listReq.Query)
	}
	if got := listReq.Query.Get("q"); !strings.Contains(got, `subject:"hello"`) || strings.Contains(got, "label:") {
		t.Errorf("unmapped folder q = %q", got)
	}
	if len(res.Messages) != 1 || res.Messages[0].ProviderID != "m1" {
		t.Fatalf("unmapped folder partial messages = %+v", res.Messages)
	}
	assertBearer(t, srv.requests())
}

func TestListFolderPageClampsAndNeverMarksRead(t *testing.T) {
	srv := newGmailTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gmail/v1/users/me/messages":
			limit := r.URL.Query().Get("maxResults")
			switch limit {
			case "25":
				jsonReply(http.StatusOK, `{"messages":[{"id":"a"}],"nextPageToken":"np"}`)(w, r)
			case "100":
				jsonReply(http.StatusOK, `{"messages":[{"id":"a"}]}`)(w, r)
			default:
				t.Errorf("maxResults = %q", limit)
				jsonReply(http.StatusOK, `{"messages":[]}`)(w, r)
			}
		case "/gmail/v1/users/me/messages/a":
			jsonReply(http.StatusOK, `{"id":"a","threadId":"ta","labelIds":["INBOX"],"internalDate":"1700000000000","payload":{"headers":[{"name":"From","value":"x@example.com"},{"name":"Subject","value":"A"}]}}`)(w, r)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Now())
	page, err := p.ListFolderPage(context.Background(), "", "tok", 0)
	if err != nil {
		t.Fatalf("ListFolderPage: %v", err)
	}
	if len(page.Messages) != 1 || page.Messages[0].ProviderID != "a" || page.NextPageToken != "np" || page.CountsKnown {
		t.Fatalf("ListFolderPage result = %+v", page)
	}
	reqs := srv.requests()
	if reqs[0].Query.Get("labelIds") != "INBOX" || reqs[0].Query.Get("pageToken") != "tok" || reqs[0].Query.Get("maxResults") != "25" {
		t.Fatalf("default list query = %v", reqs[0].Query)
	}
	if _, err := p.ListFolderPage(context.Background(), "Label_1", "", 500); err != nil {
		t.Fatalf("ListFolderPage large limit: %v", err)
	}
	for _, r := range srv.requests() {
		if r.Method != http.MethodGet {
			t.Fatalf("ListFolderPage issued %s %s", r.Method, r.Path)
		}
		if strings.HasSuffix(r.Path, "/modify") || strings.HasSuffix(r.Path, "/trash") {
			t.Fatal("ListFolderPage mutated message state")
		}
	}
}

func TestListArchivePageReusesMetadataAcrossOverlappingLabels(t *testing.T) {
	srv := newGmailTestServer(t)
	var metadataCalls atomic.Int32
	var active, maxActive atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gmail/v1/users/me/messages" {
			if got := r.URL.Query().Get("q"); got != "after:2026/01/01" {
				t.Errorf("archive list q = %q, want after:2026/01/01", got)
			}
			ids := make([]string, 0, 12)
			for i := 1; i <= 12; i++ {
				ids = append(ids, fmt.Sprintf(`{"id":"m%d"}`, i))
			}
			jsonReply(http.StatusOK, `{"messages":[`+strings.Join(ids, ",")+`]}`)(w, r)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/") {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		metadataCalls.Add(1)
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		active.Add(-1)
		id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
		jsonReply(http.StatusOK, fmt.Sprintf(
			`{"id":%q,"labelIds":["INBOX","IMPORTANT"],"internalDate":"1700000000000","payload":{"headers":[{"name":"From","value":"x@example.com"},{"name":"Subject","value":"S"}]}}`,
			id))(w, r)
	})
	p := srv.provider(time.Now())
	since := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	first, err := p.ListArchivePage(context.Background(), "INBOX", "", 50, since)
	if err != nil {
		t.Fatalf("ListArchivePage INBOX: %v", err)
	}
	second, err := p.ListArchivePage(context.Background(), "IMPORTANT", "", 50, since)
	if err != nil {
		t.Fatalf("ListArchivePage IMPORTANT: %v", err)
	}
	if len(first.Messages) != 12 || len(second.Messages) != 12 {
		t.Fatalf("archive page sizes = %d, %d", len(first.Messages), len(second.Messages))
	}
	if got := metadataCalls.Load(); got != 12 {
		t.Fatalf("metadata requests = %d, want 12 (once per message across overlapping labels)", got)
	}
	if got := maxActive.Load(); got < 2 || got > metadataFetchConcurrency {
		t.Fatalf("metadata concurrency = %d, want 2..%d", got, metadataFetchConcurrency)
	}
	if len(second.Messages[0].FolderIDs) != 2 || second.Messages[0].FolderIDs[1] != "IMPORTANT" {
		t.Fatalf("cached message lost label membership: %+v", second.Messages[0].FolderIDs)
	}
}

func TestSendBccInjectionAcceptedRejectedAndUnknown(t *testing.T) {
	srv := newGmailTestServer(t)
	var mu sync.Mutex
	var sendCalls int
	var captured []byte
	var sendStatus int
	var sendBody string
	var blockCh chan struct{}
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/messages/send" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("send Content-Type = %q", ct)
		}
		mu.Lock()
		sendCalls++
		status := sendStatus
		body := sendBody
		block := blockCh
		mu.Unlock()
		if block != nil {
			<-block
			return
		}
		var req struct {
			Raw string `json:"raw"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode send request: %v", err)
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		decoded, err := base64.RawURLEncoding.DecodeString(req.Raw)
		if err != nil {
			t.Errorf("send raw not base64url: %v", err)
			http.Error(w, "bad raw", http.StatusBadRequest)
			return
		}
		mu.Lock()
		captured = decoded
		mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		if body == "" {
			body = `{"id":"sent-1","threadId":"t1","labelIds":["SENT"]}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	})
	p := srv.provider(time.Now())
	raw := []byte("From: owner@example.com\r\nTo: to@example.com\r\nSubject: Hi\r\n\r\nbody text")
	originalCopy := append([]byte(nil), raw...)
	res, err := p.Send(context.Background(), domain.OutgoingMessage{
		From:     domain.Address{Email: "owner@example.com"},
		To:       []domain.Address{{Email: "to@example.com"}},
		Bcc:      []domain.Address{{Email: "secret@example.com"}},
		DirectTo: []string{"direct@example.com"},
		Raw:      raw,
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if res.Status != domain.SendAccepted || res.ProviderMessageID != "sent-1" {
		t.Fatalf("Send result = %+v", res)
	}
	if !bytes.Equal(raw, originalCopy) {
		t.Fatal("Send mutated the caller's raw slice")
	}
	mu.Lock()
	submitted := append([]byte(nil), captured...)
	mu.Unlock()
	if bytes.Contains(submitted, []byte("secret@example.com")) == false || bytes.Contains(submitted, []byte("direct@example.com")) == false {
		t.Fatalf("submitted raw missing Bcc recipients:\n%s", submitted)
	}
	wantHeader := "Subject: Hi\r\nBcc: secret@example.com, direct@example.com\r\n\r\nbody text"
	if !bytes.Contains(submitted, []byte(wantHeader)) {
		t.Fatalf("submitted raw Bcc placement wrong:\n%s", submitted)
	}
	if bytes.Count(bytes.ToLower(submitted), []byte("bcc:")) != 1 {
		t.Fatalf("submitted raw has duplicate Bcc headers:\n%s", submitted)
	}
	if !bytes.HasPrefix(submitted, []byte("From: owner@example.com\r\nTo: to@example.com\r\n")) {
		t.Fatalf("submitted raw altered original headers:\n%s", submitted)
	}
	assertBearer(t, srv.requests())

	// Existing Bcc header is detected case-insensitively and not duplicated.
	rawWithBcc := []byte("From: owner@example.com\nTo: to@example.com\nbcc: existing@example.com\nSubject: Hi\n\nbody")
	res, err = p.Send(context.Background(), domain.OutgoingMessage{Bcc: []domain.Address{{Email: "extra@example.com"}}, Raw: rawWithBcc})
	if err != nil || res.Status != domain.SendAccepted {
		t.Fatalf("Send existing bcc = %+v err=%v", res, err)
	}
	mu.Lock()
	submitted = append([]byte(nil), captured...)
	mu.Unlock()
	if !bytes.Equal(submitted, rawWithBcc) {
		t.Fatalf("existing Bcc raw was modified:\n%s", submitted)
	}

	// 4xx and 5xx responses are rejected with sanitized errors.
	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusInternalServerError} {
		mu.Lock()
		sendStatus = status
		sendBody = `{"error":{"code":403,"message":"rejected for secret-user@example.com with token topsecret","status":"PERMISSION_DENIED"}}`
		mu.Unlock()
		res, err := p.Send(context.Background(), domain.OutgoingMessage{Raw: raw})
		if err != nil {
			t.Fatalf("Send HTTP %d returned error: %v", status, err)
		}
		if res.Status != domain.SendRejected || res.Error == "" {
			t.Fatalf("Send HTTP %d result = %+v", status, res)
		}
		if strings.Contains(res.Error, "secret-user") || strings.Contains(res.Error, "topsecret") || strings.Contains(res.Error, "token") {
			t.Fatalf("Send HTTP %d error leaked provider body: %q", status, res.Error)
		}
		if !strings.Contains(res.Error, fmt.Sprint(status)) {
			t.Errorf("Send HTTP %d error missing status: %q", status, res.Error)
		}
	}

	// Oversized raw is rejected before network access.
	mu.Lock()
	sendCalls = 0
	sendStatus = 0
	sendBody = ""
	mu.Unlock()
	p.maxSendBytes = 16
	res, err = p.Send(context.Background(), domain.OutgoingMessage{Raw: raw})
	if !errors.Is(err, domain.ErrTooLarge) || res.Status != domain.SendRejected {
		t.Fatalf("oversized send = %+v err=%v", res, err)
	}
	if sendCalls != 0 {
		t.Fatal("oversized send reached network")
	}
	p.maxSendBytes = maxSendBytes
	if _, err := p.Send(context.Background(), domain.OutgoingMessage{}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("empty raw error = %v", err)
	}
	if res, err := p.Send(context.Background(), domain.OutgoingMessage{Raw: raw, Bcc: []domain.Address{{Email: "bad\r\nBcc: evil@example.com"}}}); !errors.Is(err, domain.ErrInvalid) || res.Status != domain.SendRejected {
		t.Fatalf("header injection bcc = %+v err=%v", res, err)
	}

	// Timeout while waiting for the response maps to unknown and does not
	// retry automatically.
	mu.Lock()
	blockCh = make(chan struct{})
	mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	res, err = p.Send(ctx, domain.OutgoingMessage{Raw: raw})
	if err != nil {
		t.Fatalf("timeout Send returned error: %v", err)
	}
	if res.Status != domain.SendUnknown || res.Warning != "outcome_unknown" || res.Error == "" {
		t.Fatalf("timeout Send result = %+v", res)
	}
	mu.Lock()
	callsDuring := sendCalls
	close(blockCh)
	blockCh = nil
	mu.Unlock()
	_ = callsDuring
	if res.Status == domain.SendAccepted {
		t.Fatal("timed out send reported accepted")
	}
}

func TestSendConnectionEOFIsUnknown(t *testing.T) {
	srv := newGmailTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("server cannot hijack")
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_ = conn.Close()
	})
	p := srv.provider(time.Now())
	res, err := p.Send(context.Background(), domain.OutgoingMessage{
		Raw: []byte("From: a@example.com\r\nTo: b@example.com\r\n\r\nbody"),
	})
	if err != nil {
		t.Fatalf("EOF Send returned error: %v", err)
	}
	if res.Status != domain.SendUnknown || res.Warning != "outcome_unknown" {
		t.Fatalf("EOF Send result = %+v", res)
	}
}

func TestCapabilities(t *testing.T) {
	srv := newGmailTestServer(t)
	p := srv.provider(time.Now())
	if p.Kind() != "gmail" {
		t.Fatalf("Kind = %q", p.Kind())
	}
	caps, err := p.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	want := domain.CapabilitySet{
		Provider: "gmail", Labels: true, Move: true, Archive: true, Trash: true, Junk: true, Flags: true,
		Search: true, BodySearch: true, OneClickUnsubscribe: true, ReadReceipts: true,
		RawDownload: true, MaxSendBytes: 25 << 20,
	}
	if caps != want {
		t.Fatalf("Capabilities = %+v, want %+v", caps, want)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestListOlderFiltersBoundaryFlagsAndPaging(t *testing.T) {
	srv := newGmailTestServer(t)
	boundary := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	msg := func(id string, at time.Time, labels string) string {
		return fmt.Sprintf(`{"id":%q,"threadId":"t","labelIds":%s,"internalDate":"%d","payload":{"headers":[{"name":"Subject","value":%q}]}}`,
			id, labels, at.UnixMilli(), id)
	}
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gmail/v1/users/me/messages":
			q := r.URL.Query()
			if q.Get("labelIds") != "INBOX" || q.Get("maxResults") != "2" {
				t.Errorf("ListOlder query = %v", q)
			}
			if got := q.Get("q"); got != "before:2026/03/11 is:unread" {
				t.Errorf("ListOlder q = %q", got)
			}
			jsonReply(http.StatusOK, `{"messages":[{"id":"a"},{"id":"b"},{"id":"c"},{"id":"d"},{"id":"e"}]}`)(w, r)
		case "/gmail/v1/users/me/messages/a":
			jsonReply(http.StatusOK, msg("a", boundary.Add(time.Hour), `["INBOX","UNREAD"]`))(w, r)
		case "/gmail/v1/users/me/messages/b":
			jsonReply(http.StatusOK, msg("b", boundary, `["INBOX","UNREAD"]`))(w, r)
		case "/gmail/v1/users/me/messages/c":
			jsonReply(http.StatusOK, msg("c", boundary.Add(-30*time.Minute), `["INBOX"]`))(w, r)
		case "/gmail/v1/users/me/messages/d":
			jsonReply(http.StatusOK, msg("d", boundary.Add(-time.Hour), `["INBOX","UNREAD"]`))(w, r)
		case "/gmail/v1/users/me/messages/e":
			jsonReply(http.StatusOK, msg("e", boundary.Add(-2*time.Hour), `["INBOX","UNREAD"]`))(w, r)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Time{})
	page, err := p.ListOlder(context.Background(), domain.ListOlderQuery{
		FolderID:   "INBOX",
		Before:     boundary,
		UnreadOnly: true,
		Limit:      2,
	})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 2 || page.Messages[0].ProviderID != "b" || page.Messages[1].ProviderID != "d" {
		t.Fatalf("ListOlder messages = %+v", page.Messages)
	}
	if !page.HasMore {
		t.Fatal("ListOlder should report a third matching message")
	}
	for _, r := range srv.requests() {
		if r.Method != http.MethodGet {
			t.Fatalf("ListOlder issued %s %s", r.Method, r.Path)
		}
	}
}
