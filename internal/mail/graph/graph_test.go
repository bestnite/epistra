package graph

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

type graphTestServer struct {
	t       *testing.T
	server  *httptest.Server
	mu      sync.Mutex
	reqs    []recordedRequest
	handler http.HandlerFunc
}

func newGraphTestServer(t *testing.T) *graphTestServer {
	t.Helper()
	s := &graphTestServer{t: t}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := recordedRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.Query(),
			Header: r.Header.Clone(),
			Body:   body,
		}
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

func (s *graphTestServer) setHandler(fn http.HandlerFunc) {
	s.mu.Lock()
	s.handler = fn
	s.mu.Unlock()
}

func (s *graphTestServer) requests() []recordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]recordedRequest, len(s.reqs))
	copy(out, s.reqs)
	return out
}

func (s *graphTestServer) resetRequests() {
	s.mu.Lock()
	s.reqs = nil
	s.mu.Unlock()
}

type testProvider struct {
	*Provider
	server     *graphTestServer
	tokenCalls *atomic.Int32
}

func (s *graphTestServer) provider(now time.Time) *testProvider {
	var calls atomic.Int32
	p := New(Config{
		MailboxID:  "mb_g",
		Email:      "owner@example.com",
		BaseURL:    s.server.URL + "/v1.0",
		HTTPClient: s.server.Client(),
		TokenSource: func(ctx context.Context) (string, error) {
			calls.Add(1)
			return "graph-token", nil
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

func assertGraphHeaders(t *testing.T, reqs []recordedRequest) {
	t.Helper()
	for _, r := range reqs {
		if got := r.Header.Get("Authorization"); got != "Bearer graph-token" {
			t.Errorf("%s %s Authorization = %q", r.Method, r.Path, got)
		}
		if got := r.Header.Get("Prefer"); got != `IdType="ImmutableId"` {
			t.Errorf("%s %s Prefer = %q", r.Method, r.Path, got)
		}
	}
}

func TestListFoldersBFSRolesCountsPagingAndPrefer(t *testing.T) {
	srv := newGraphTestServer(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/v1.0/me/mailFolders":
			if q.Get("$top") != "100" {
				t.Errorf("top folder query = %v", q)
			}
			if q.Get("$skiptoken") == "" {
				if q.Get("$select") != "" {
					t.Errorf("top folder select = %v", q)
				}
				jsonReply(200, fmt.Sprintf(`{"value":[
					{"id":"f-inbox","displayName":"Inbox","wellKnownName":"inbox","totalItemCount":10,"unreadItemCount":2},
					{"id":"f-projects","displayName":"Projects"}
				],"@odata.nextLink":"%s/v1.0/me/mailFolders?$top=100&$skiptoken=p2"}`, srv.server.URL))(w, r)
				return
			}
			if q.Get("$skiptoken") != "p2" {
				t.Errorf("skiptoken = %q", q.Get("$skiptoken"))
			}
			jsonReply(200, `{"value":[
				{"id":"f-archive","displayName":"Archive","wellKnownName":"archive","totalItemCount":4,"unreadItemCount":1},
				{"id":"f-junk","displayName":"Junk Email","wellKnownName":"junkemail","totalItemCount":2,"unreadItemCount":1},
				{"id":"f-trash","displayName":"Deleted Items","wellKnownName":"deleteditems","totalItemCount":3,"unreadItemCount":0},
				{"id":"f-sent","displayName":"Sent Items","wellKnownName":"sentitems","totalItemCount":5,"unreadItemCount":0},
				{"id":"f-drafts","displayName":"Drafts","wellKnownName":"drafts","totalItemCount":1,"unreadItemCount":1}
			]}`)(w, r)
		case strings.HasSuffix(r.URL.Path, "/childFolders"):
			if q.Get("$select") != "" || q.Get("$top") != "100" {
				t.Errorf("child folder query = %v", q)
			}
			switch r.URL.Path {
			case "/v1.0/me/mailFolders/f-inbox/childFolders":
				jsonReply(200, `{"value":[{"id":"c-personal","displayName":"Personal","parentFolderId":"f-inbox","totalItemCount":6,"unreadItemCount":1}]}`)(w, r)
			case "/v1.0/me/mailFolders/f-projects/childFolders":
				jsonReply(200, `{"value":[{"id":"c-alpha","displayName":"Alpha Child","parentFolderId":"f-projects"}]}`)(w, r)
			default:
				jsonReply(200, `{"value":[]}`)(w, r)
			}
		default:
			t.Errorf("unexpected %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(now)
	folders, err := p.ListFolders(context.Background())
	if err != nil {
		t.Fatalf("ListFolders: %v", err)
	}
	type wantFolder struct {
		providerID  string
		name        string
		role        domain.FolderRole
		parentID    string
		total       int
		unread      int
		countsKnown bool
	}
	want := []wantFolder{
		{"f-archive", "Archive", domain.FolderArchive, "", 4, 1, true},
		{"f-trash", "Deleted Items", domain.FolderTrash, "", 3, 0, true},
		{"f-drafts", "Drafts", domain.FolderDrafts, "", 1, 1, true},
		{"f-inbox", "Inbox", domain.FolderInbox, "", 10, 2, true},
		{"f-junk", "Junk Email", domain.FolderJunk, "", 2, 1, true},
		{"f-projects", "Projects", domain.FolderOther, "", 0, 0, false},
		{"f-sent", "Sent Items", domain.FolderSent, "", 5, 0, true},
		{"c-alpha", "Alpha Child", domain.FolderOther, stableFolderID("mb_g", "f-projects"), 0, 0, false},
		{"c-personal", "Personal", domain.FolderOther, stableFolderID("mb_g", "f-inbox"), 6, 1, true},
	}
	if len(folders) != len(want) {
		t.Fatalf("len(folders) = %d, want %d: %+v", len(folders), len(want), folders)
	}
	for i, w := range want {
		f := folders[i]
		if f.ProviderID != w.providerID || f.Name != w.name || f.Role != w.role ||
			f.ParentID != w.parentID || f.TotalCount != w.total || f.UnreadCount != w.unread ||
			f.CountsKnown != w.countsKnown || f.SortOrder != i || f.MailboxID != "mb_g" {
			t.Errorf("folder[%d] = %+v, want %+v", i, f, w)
		}
		expectedID := stableFolderID("mb_g", w.providerID)
		if f.ID != expectedID {
			t.Errorf("folder[%d].ID = %q, want %q", i, f.ID, expectedID)
		}
		if !f.UpdatedAt.Equal(now) {
			t.Errorf("folder[%d].UpdatedAt = %v", i, f.UpdatedAt)
		}
	}
	reqs := srv.requests()
	if len(reqs) != 11 {
		t.Fatalf("folder requests = %d, want 11", len(reqs))
	}
	assertGraphHeaders(t, reqs)
	for _, r := range reqs {
		if r.Method != http.MethodGet {
			t.Fatalf("folder listing issued %s", r.Method)
		}
	}
}

func TestMessageSelectOmitsPropertiesGraphRejects(t *testing.T) {
	for _, field := range strings.Split(messageSelect, ",") {
		if strings.TrimSpace(field) == "size" {
			t.Fatalf("messageSelect must not request size: Graph v1.0 rejects it")
		}
	}
}

func TestListFoldersRejectsForeignNextLink(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		jsonReply(200, `{"value":[],"@odata.nextLink":"https://evil.example/v1.0/me/mailFolders"}`)(w, r)
	})
	p := srv.provider(time.Now())
	if _, err := p.ListFolders(context.Background()); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("foreign nextLink error = %v, want ErrUnavailable", err)
	}
	if n := len(srv.requests()); n != 1 {
		t.Fatalf("requests = %d, want 1 (foreign link must not be followed)", n)
	}
}

func TestBaselineSyncQueryPagingMappingAndBoundary(t *testing.T) {
	srv := newGraphTestServer(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	boundary := json.RawMessage(`{"scanStart":"2026-12-20T10:00:00Z"}`)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/me/mailFolders/f-inbox/messages" {
			t.Errorf("unexpected path %s?%s", r.URL.Path, r.URL.RawQuery)
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("$top") != "50" {
			t.Errorf("baseline query = %v", q)
		}
		if q.Get("$skiptoken") == "" {
			if q.Get("$orderby") != "receivedDateTime desc" ||
				!strings.Contains(q.Get("$select"), "internetMessageHeaders") || q.Get("$select") != messageSelect {
				t.Errorf("baseline query = %v", q)
			}
			if q.Get("$filter") != "" || q.Get("$search") != "" {
				t.Errorf("baseline used filter/search: %v", q)
			}
		}
		if q.Get("$skiptoken") == "" {
			jsonReply(200, fmt.Sprintf(`{"value":[
				{
					"id":"m1","conversationId":"c1","subject":"Quarterly report",
					"from":{"emailAddress":{"name":"Alice Example","address":"alice@example.com"}},
					"toRecipients":[{"emailAddress":{"name":"Bob","address":"bob@example.com"}}],
					"ccRecipients":[{"emailAddress":{"name":"","address":"carol@example.com"}}],
					"replyTo":[{"emailAddress":{"name":"Reply","address":"reply@example.com"}}],
					"receivedDateTime":"2026-12-20T09:30:00Z","sentDateTime":"2026-12-20T09:29:00Z",
					"isRead":false,"hasAttachments":true,"flag":{"flagStatus":"flagged"},
					"bodyPreview":"Preview text","size":1234,"parentFolderId":"f-inbox",
					"internetMessageHeaders":[{"name":"X-Other","value":"x"},{"name":"List-ID","value":"Mailing List <list.example.com>"}]
				},
				{
					"id":"m2","conversationId":"c2","subject":"Read one",
					"from":{"emailAddress":{"name":"Carol","address":"carol@example.com"}},
					"toRecipients":[],"ccRecipients":[],"replyTo":[],
					"receivedDateTime":"2026-12-20T09:00:00.1234567Z","sentDateTime":"",
					"isRead":true,"hasAttachments":false,"flag":{"flagStatus":"notFlagged"},
					"bodyPreview":"Second","size":22,"parentFolderId":"f-inbox"
				}
			],"@odata.nextLink":"%s/v1.0/me/mailFolders/f-inbox/messages?$top=50&$skiptoken=page2"}`, srv.server.URL))(w, r)
			return
		}
		if q.Get("$skiptoken") != "page2" {
			t.Errorf("skiptoken = %q", q.Get("$skiptoken"))
		}
		jsonReply(200, `{"value":[
			{
				"id":"m3","conversationId":"c3","subject":"Page two",
				"from":{"emailAddress":{"name":"Dave","address":"dave@example.com"}},
				"receivedDateTime":"2026-12-19T08:00:00Z","sentDateTime":"2026-12-19T07:59:00Z",
				"isRead":false,"hasAttachments":false,"flag":null,"bodyPreview":"Third","size":33,
				"parentFolderId":"f-inbox","internetMessageHeaders":[{"name":"list-id","value":"plain-list@example.com"}]
			},
			{
				"id":"m4","conversationId":"c4","subject":"No received time",
				"receivedDateTime":"","isRead":false
			}
		]}`)(w, r)
	})
	p := srv.provider(now)
	req := domain.SyncPageRequest{
		Scope: "inbox", FolderID: "f-inbox", Baseline: true,
		State: boundary, Now: now,
	}
	page1, err := p.SyncPage(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncPage baseline page1: %v", err)
	}
	if page1.Done || page1.NextPageToken == "" || len(page1.CompletedCursor) != 0 || len(page1.Events) != 2 {
		t.Fatalf("baseline page1 = %+v", page1)
	}
	m1 := page1.Events[0].Message
	if page1.Events[0].Kind != domain.SyncEventBaseline || m1 == nil {
		t.Fatalf("event[0] = %+v", page1.Events[0])
	}
	if m1.ID != domain.MessageID("mb_g", "m1") || m1.ProviderID != "m1" || m1.ThreadID != "c1" ||
		m1.MailboxID != "mb_g" || m1.Subject != "Quarterly report" ||
		m1.FromName != "Alice Example" || m1.FromAddress != "alice@example.com" || m1.ReplyTo != "reply@example.com" ||
		len(m1.To) != 1 || m1.To[0].Name != "Bob" || m1.To[0].Email != "bob@example.com" ||
		len(m1.Cc) != 1 || m1.Cc[0].Email != "carol@example.com" ||
		m1.ListID != "list.example.com" || m1.Snippet != "Preview text" ||
		m1.Size != 1234 || m1.HasAttachments != true || m1.Unread != true || m1.Flagged != true ||
		m1.Junk || m1.Phishing || strings.Join(m1.FolderIDs, ",") != "f-inbox" {
		t.Fatalf("m1 meta = %+v", m1)
	}
	if !m1.ReceivedAt.Equal(time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)) ||
		!m1.DateHeader.Equal(time.Date(2026, 12, 20, 9, 29, 0, 0, time.UTC)) {
		t.Fatalf("m1 times: received=%v date=%v", m1.ReceivedAt, m1.DateHeader)
	}
	m2 := page1.Events[1].Message
	if m2.Unread || m2.Flagged || m2.ListID != "" || m2.ReplyTo != "" || m2.HasAttachments ||
		!m2.ReceivedAt.Equal(time.Date(2026, 12, 20, 9, 0, 0, 123456700, time.UTC)) || !m2.DateHeader.IsZero() {
		t.Fatalf("m2 meta = %+v", m2)
	}

	req.PageToken = page1.NextPageToken
	page2, err := p.SyncPage(context.Background(), req)
	if err != nil {
		t.Fatalf("SyncPage baseline page2: %v", err)
	}
	if !page2.Done || page2.NextPageToken != "" || len(page2.Events) != 1 {
		t.Fatalf("baseline page2 = %+v", page2)
	}
	m3 := page2.Events[0].Message
	if m3 == nil || m3.ProviderID != "m3" || m3.ListID != "plain-list@example.com" || !m3.Unread || m3.Flagged {
		t.Fatalf("m3 meta = %+v", m3)
	}
	if !bytes.Equal(page2.CompletedCursor, boundary) {
		t.Fatalf("CompletedCursor = %s, want boundary %s", page2.CompletedCursor, boundary)
	}
	reqs := srv.requests()
	assertGraphHeaders(t, reqs)
	for _, r := range reqs {
		if r.Method != http.MethodGet {
			t.Fatalf("baseline sync issued %s", r.Method)
		}
	}
}

func TestIncrementalSyncWindowOverlapCursorAndInboxResolutionCache(t *testing.T) {
	srv := newGraphTestServer(t)
	now := time.Date(2026, 12, 20, 10, 5, 0, 0, time.UTC)
	scanStart := "2026-12-20T10:00:00.5Z"
	var inboxHits atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/mailFolders/inbox":
			inboxHits.Add(1)
			if r.URL.Query().Get("$select") != "id" {
				t.Errorf("inbox select = %q", r.URL.RawQuery)
			}
			jsonReply(200, `{"id":"f-inbox-immutable"}`)(w, r)
		case "/v1.0/me/mailFolders/f-inbox-immutable/messages":
			q := r.URL.Query()
			if q.Get("$skiptoken") == "" {
				wantFilter := "receivedDateTime ge 2026-12-20T09:55:00.5Z"
				if q.Get("$filter") != wantFilter {
					t.Errorf("incremental filter = %q, want %q", q.Get("$filter"), wantFilter)
				}
				if q.Get("$orderby") != "receivedDateTime desc" || q.Get("$top") != "50" || q.Get("$select") != messageSelect {
					t.Errorf("incremental query = %v", q)
				}
				jsonReply(200, fmt.Sprintf(`{"value":[
					{"id":"m-new","conversationId":"c1","subject":"New","receivedDateTime":"2026-12-20T09:58:00Z","sentDateTime":"2026-12-20T09:57:00Z","isRead":false,"bodyPreview":"new","size":1},
					{"id":"m-new","conversationId":"c1","subject":"New","receivedDateTime":"2026-12-20T09:58:00Z","isRead":false},
					{"id":"m-old","conversationId":"c2","subject":"Old","receivedDateTime":"2026-12-20T09:50:00Z","isRead":false},
					{"id":"m-bad","subject":"Bad time","receivedDateTime":"not-a-time"}
				],"@odata.nextLink":"%s/v1.0/me/mailFolders/f-inbox-immutable/messages?$top=50&$skiptoken=next2"}`, srv.server.URL))(w, r)
				return
			}
			if q.Get("$skiptoken") != "next2" {
				t.Errorf("skiptoken = %q", q.Get("$skiptoken"))
			}
			jsonReply(200, `{"value":[
				{"id":"m-page2","conversationId":"c3","subject":"Second page","receivedDateTime":"2026-12-20T10:01:00Z","sentDateTime":"2026-12-20T10:00:00Z","isRead":true,"bodyPreview":"page2","size":2}
			]}`)(w, r)
		default:
			t.Errorf("unexpected %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(now)
	req := domain.SyncPageRequest{
		Scope: "inbox", FolderID: "", Baseline: false,
		State: json.RawMessage(fmt.Sprintf(`{"scanStart":%q}`, scanStart)),
		Now:   now, Overlap: 5 * time.Minute,
	}
	page1, err := p.SyncPage(context.Background(), req)
	if err != nil {
		t.Fatalf("incremental page1: %v", err)
	}
	if page1.Done || page1.NextPageToken == "" || len(page1.CompletedCursor) != 0 || len(page1.Events) != 1 {
		t.Fatalf("incremental page1 = %+v", page1)
	}
	ev := page1.Events[0]
	if ev.Kind != domain.SyncEventArrival || ev.Reason != "received_window" || ev.Message == nil ||
		ev.Message.ProviderID != "m-new" || strings.Join(ev.Message.FolderIDs, ",") != "f-inbox-immutable" {
		t.Fatalf("incremental event = %+v msg=%+v", ev, ev.Message)
	}
	req.PageToken = page1.NextPageToken
	page2, err := p.SyncPage(context.Background(), req)
	if err != nil {
		t.Fatalf("incremental page2: %v", err)
	}
	if !page2.Done || page2.NextPageToken != "" || len(page2.Events) != 1 ||
		page2.Events[0].Message.ProviderID != "m-page2" {
		t.Fatalf("incremental page2 = %+v", page2)
	}
	var cur scanCursor
	if err := json.Unmarshal(page2.CompletedCursor, &cur); err != nil {
		t.Fatalf("unmarshal CompletedCursor: %v", err)
	}
	if cur.ScanStart != "2026-12-20T10:05:00Z" {
		t.Fatalf("CompletedCursor scanStart = %q, want req.Now UTC", cur.ScanStart)
	}
	// A second run resolves inbox from the provider cache.
	srv.resetRequests()
	inboxHits.Store(0)
	if _, err := p.SyncPage(context.Background(), req); err != nil {
		t.Fatalf("second incremental run: %v", err)
	}
	if inboxHits.Load() != 0 {
		t.Fatalf("inbox resolution was not cached: hits=%d", inboxHits.Load())
	}

	// Invalid cursor requests a rebuild without touching the network.
	srv.resetRequests()
	rebuilt, err := p.SyncPage(context.Background(), domain.SyncPageRequest{Baseline: false, State: json.RawMessage(`{}`)})
	if err != nil || !rebuilt.NeedRebuild || rebuilt.RebuildReason != "invalid_cursor" {
		t.Fatalf("invalid cursor result = %+v err=%v", rebuilt, err)
	}
	if len(srv.requests()) != 0 {
		t.Fatal("invalid cursor made a network request")
	}
	assertGraphHeaders(t, srv.requests())
}

func TestCaptureBoundaryFormat(t *testing.T) {
	srv := newGraphTestServer(t)
	now := time.Date(2026, 12, 20, 10, 11, 12, 345678900, time.UTC)
	p := srv.provider(now)
	raw, err := p.CaptureBoundary(context.Background(), "")
	if err != nil {
		t.Fatalf("CaptureBoundary: %v", err)
	}
	var cur scanCursor
	if err := json.Unmarshal(raw, &cur); err != nil {
		t.Fatalf("boundary JSON: %v (%s)", err, raw)
	}
	if cur.ScanStart != "2026-12-20T10:11:12.3456789Z" {
		t.Fatalf("scanStart = %q", cur.ScanStart)
	}
	if len(srv.requests()) != 0 {
		t.Fatal("CaptureBoundary made a network request")
	}
}

func TestListFolderPageUsesImmutablePreferAndNextLink(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/mailFolders/inbox":
			jsonReply(200, `{"id":"f-inbox"}`)(w, r)
		case "/v1.0/me/mailFolders/f-inbox/messages":
			q := r.URL.Query()
			if q.Get("$skiptoken") == "" {
				if q.Get("$top") != "25" || q.Get("$orderby") != "receivedDateTime desc" || q.Get("$select") != messageSelect {
					t.Errorf("list query = %v", q)
				}
				jsonReply(200, fmt.Sprintf(`{"value":[
					{"id":"m1","subject":"One","receivedDateTime":"2026-12-20T09:00:00Z","sentDateTime":"2026-12-20T08:59:00Z","isRead":false,"bodyPreview":"one","size":10}
				],"@odata.nextLink":"%s/v1.0/me/mailFolders/f-inbox/messages?$top=25&$skiptoken=np"}`, srv.server.URL))(w, r)
				return
			}
			if q.Get("$skiptoken") != "np" {
				t.Errorf("skiptoken = %q", q.Get("$skiptoken"))
			}
			jsonReply(200, `{"value":[{"id":"m2","subject":"Two","receivedDateTime":"2026-12-20T08:00:00Z","isRead":true,"bodyPreview":"two","size":20}]}`)(w, r)
		default:
			t.Errorf("unexpected %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Now())
	page, err := p.ListFolderPage(context.Background(), "", "", 0)
	if err != nil {
		t.Fatalf("ListFolderPage: %v", err)
	}
	if len(page.Messages) != 1 || page.Messages[0].ProviderID != "m1" || page.CountsKnown ||
		page.NextPageToken == "" {
		t.Fatalf("ListFolderPage page = %+v", page)
	}
	page2, err := p.ListFolderPage(context.Background(), "", page.NextPageToken, 500)
	if err != nil {
		t.Fatalf("ListFolderPage page2: %v", err)
	}
	if len(page2.Messages) != 1 || page2.Messages[0].ProviderID != "m2" || page2.NextPageToken != "" {
		t.Fatalf("ListFolderPage page2 = %+v", page2)
	}
	reqs := srv.requests()
	for _, r := range reqs {
		if r.Method != http.MethodGet {
			t.Fatalf("ListFolderPage issued %s %s", r.Method, r.Path)
		}
	}
	assertGraphHeaders(t, reqs)
}

func TestListArchivePageAppliesReceivedDateTimeFilter(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/mailFolders/inbox":
			jsonReply(200, `{"id":"f-inbox"}`)(w, r)
		case "/v1.0/me/mailFolders/f-inbox/messages":
			if got := r.URL.Query().Get("$filter"); got != "receivedDateTime ge 2026-01-02T03:04:05Z" {
				t.Errorf("archive list $filter = %q", got)
			}
			jsonReply(200, `{"value":[
				{"id":"m1","subject":"One","receivedDateTime":"2026-01-03T09:00:00Z","sentDateTime":"2026-01-03T08:59:00Z","isRead":false,"bodyPreview":"one","size":10}
			]}`)(w, r)
		default:
			t.Errorf("unexpected %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Now())
	since := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	page, err := p.ListArchivePage(context.Background(), "", "", 0, since)
	if err != nil {
		t.Fatalf("ListArchivePage: %v", err)
	}
	if len(page.Messages) != 1 || page.Messages[0].ProviderID != "m1" {
		t.Fatalf("ListArchivePage page = %+v", page)
	}
}

func TestSearchKQLFilterOnlyAndUnsupportedReporting(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/mailFolders/f-inbox/messages", "/v1.0/me/messages":
			jsonReply(200, fmt.Sprintf(`{"value":[
				{"id":"s1","conversationId":"cs1","subject":"Result","receivedDateTime":"2026-12-20T09:00:00Z","sentDateTime":"2026-12-20T08:59:00Z","isRead":false,"bodyPreview":"r","size":5,"parentFolderId":"f-inbox"}
			],"@odata.nextLink":"%s/v1.0/me/messages?$skiptoken=next"}`, srv.server.URL))(w, r)
		default:
			t.Errorf("unexpected %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Now())
	since := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	before := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)

	// Text/from/to/subject search uses $search and reports flag filters it
	// cannot combine.
	srv.resetRequests()
	res, err := p.Search(context.Background(), domain.SearchQuery{
		From: "alice@example.com", To: "bob@example.com", Subject: "project plan", Text: "hello world",
		Since: since, Before: before, UnreadOnly: true, FlaggedOnly: true,
		FolderIDs: []string{"f-inbox"}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("Search KQL: %v", err)
	}
	reqs := srv.requests()
	if len(reqs) != 1 || reqs[0].Path != "/v1.0/me/mailFolders/f-inbox/messages" {
		t.Fatalf("KQL search requests = %+v", reqs)
	}
	q := reqs[0].Query
	search := q.Get("$search")
	if search == "" || q.Get("$filter") != "" || q.Get("$orderby") != "" || q.Get("$top") != "10" {
		t.Fatalf("KQL search query = %v", q)
	}
	if !strings.HasPrefix(search, `"`) || !strings.HasSuffix(search, `"`) {
		t.Errorf("$search not quoted: %q", search)
	}
	for _, want := range []string{"from:alice@example.com", "to:bob@example.com", "subject:", "received>=2026-01-02", "received<=2026-03-04"} {
		if !strings.Contains(search, want) {
			t.Errorf("$search %q missing %q", search, want)
		}
	}
	if !res.Partial || len(res.Unsupported) != 2 || res.Warning == "" {
		t.Fatalf("KQL unsupported reporting = partial:%v unsupported:%v warning:%q", res.Partial, res.Unsupported, res.Warning)
	}
	hasUnread, hasFlagged := false, false
	for _, u := range res.Unsupported {
		if u == "unreadOnly" {
			hasUnread = true
		}
		if u == "flaggedOnly" {
			hasFlagged = true
		}
	}
	if !hasUnread || !hasFlagged {
		t.Fatalf("unsupported = %v, want unreadOnly and flaggedOnly", res.Unsupported)
	}
	if len(res.Messages) != 1 || res.Messages[0].ProviderID != "s1" || res.NextPageToken == "" ||
		strings.Join(res.Messages[0].FolderIDs, ",") != "f-inbox" {
		t.Fatalf("KQL search result = %+v", res)
	}

	// Filter-only query translates flags and dates to OData $filter with no
	// $search, and clamps the page size.
	srv.resetRequests()
	res, err = p.Search(context.Background(), domain.SearchQuery{
		Since: since, Before: before, UnreadOnly: true, FlaggedOnly: true, Limit: 50,
	})
	if err != nil {
		t.Fatalf("Search filter-only: %v", err)
	}
	reqs = srv.requests()
	if len(reqs) != 1 || reqs[0].Path != "/v1.0/me/messages" {
		t.Fatalf("filter search requests = %+v", reqs)
	}
	q = reqs[0].Query
	filter := q.Get("$filter")
	wantFilter := "receivedDateTime ge 2026-01-02T00:00:00Z and receivedDateTime lt 2026-03-04T00:00:00Z and isRead eq false and flag/flagStatus eq 'flagged'"
	if filter != wantFilter {
		t.Errorf("$filter = %q, want %q", filter, wantFilter)
	}
	if q.Get("$search") != "" || q.Get("$orderby") != "receivedDateTime desc" || q.Get("$top") != "25" {
		t.Errorf("filter-only query = %v", q)
	}
	if res.Partial || len(res.Unsupported) != 0 || res.Warning != "" {
		t.Fatalf("filter-only metadata = %+v", res)
	}

	// Multiple folders are reported as unsupported scope, not silently
	// ignored; the remaining search filter still runs over /me/messages.
	srv.resetRequests()
	res, err = p.Search(context.Background(), domain.SearchQuery{
		Subject: "hello", FolderIDs: []string{"f1", "f2"}, Limit: 5,
	})
	if err != nil {
		t.Fatalf("Search multi-folder: %v", err)
	}
	reqs = srv.requests()
	if len(reqs) != 1 || reqs[0].Path != "/v1.0/me/messages" {
		t.Fatalf("multi-folder search requests = %+v", reqs)
	}
	if reqs[0].Query.Get("$search") == "" || !strings.Contains(reqs[0].Query.Get("$search"), "subject:") {
		t.Errorf("multi-folder search $search = %q", reqs[0].Query.Get("$search"))
	}
	if !res.Partial || len(res.Unsupported) != 1 || res.Unsupported[0] != "folderIds" || res.Warning == "" {
		t.Fatalf("multi-folder unsupported reporting = %+v", res)
	}

	// Search results outside a single folder scope use parentFolderId.
	if got := strings.Join(res.Messages[0].FolderIDs, ","); got != "f-inbox" {
		t.Errorf("multi-folder result FolderIDs = %q, want parentFolderId f-inbox", got)
	}

	// Foreign nextLink tokens are rejected before sending the bearer token.
	beforeCount := len(srv.requests())
	if _, err := p.Search(context.Background(), domain.SearchQuery{
		Text: "x", PageToken: "https://evil.example/v1.0/me/messages",
	}); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("foreign page token error = %v, want ErrUnavailable", err)
	}
	if len(srv.requests()) != beforeCount {
		t.Fatal("foreign page token was followed")
	}
	assertGraphHeaders(t, srv.requests())
}

func TestFetchRawAndUnsupportedAttachment(t *testing.T) {
	srv := newGraphTestServer(t)
	rawMIME := []byte("From: sender@example.com\r\nSubject: Raw MIME\r\n\r\nHello")
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/messages/m1/$value":
			if r.Method != http.MethodGet {
				t.Errorf("$value method = %s", r.Method)
			}
			w.Header().Set("Content-Type", "message/rfc822")
			w.WriteHeader(200)
			_, _ = w.Write(rawMIME)
		case "/v1.0/me/messages/missing/$value":
			jsonReply(404, `{"error":{"code":"ErrorItemNotFound","message":"The specified object was not found in the store."}}`)(w, r)
		case "/v1.0/me/messages/m1/attachments/a1/$value":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("abc"))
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
		t.Fatalf("missing FetchRaw error = %v, want ErrNotFound", err)
	}
	if data, _, err := p.FetchAttachment(context.Background(), "m1", "a1"); err != nil || string(data) != "abc" {
		t.Fatalf("FetchAttachment = %q, %v", data, err)
	}
	reqs := srv.requests()
	assertGraphHeaders(t, reqs)
	for _, r := range reqs {
		if r.Method != http.MethodGet {
			t.Fatalf("FetchRaw issued %s", r.Method)
		}
	}
}

func TestMutatePATCHMoveAndUnsupportedLabels(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1.0/me/mailFolders/archive" && r.Method == http.MethodGet:
			jsonReply(200, `{"id":"f-archive-immutable"}`)(w, r)
		case r.URL.Path == "/v1.0/me/messages/m1" && r.Method == http.MethodPatch:
			jsonReply(200, `{"id":"m1"}`)(w, r)
		case r.URL.Path == "/v1.0/me/messages/m1/move" && r.Method == http.MethodPost:
			jsonReply(201, `{"id":"m1"}`)(w, r)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Now())
	cases := []struct {
		name     string
		mut      domain.Mutation
		method   string
		path     string
		wantBody string
	}{
		{"read", domain.Mutation{Op: "read"}, "PATCH", "/v1.0/me/messages/m1", `{"isRead":true}`},
		{"unread", domain.Mutation{Op: "unread"}, "PATCH", "/v1.0/me/messages/m1", `{"isRead":false}`},
		{"flag", domain.Mutation{Op: "flag"}, "PATCH", "/v1.0/me/messages/m1", `{"flag":{"flagStatus":"flagged"}}`},
		{"unflag", domain.Mutation{Op: "unflag"}, "PATCH", "/v1.0/me/messages/m1", `{"flag":{"flagStatus":"notFlagged"}}`},
		{"archive", domain.Mutation{Op: "archive"}, "POST", "/v1.0/me/messages/m1/move", `{"destinationId":"archive"}`},
		{"trash", domain.Mutation{Op: "trash"}, "POST", "/v1.0/me/messages/m1/move", `{"destinationId":"deleteditems"}`},
		{"junk", domain.Mutation{Op: "junk"}, "POST", "/v1.0/me/messages/m1/move", `{"destinationId":"junkemail"}`},
		{"not_junk", domain.Mutation{Op: "not_junk"}, "POST", "/v1.0/me/messages/m1/move", `{"destinationId":"inbox"}`},
		{"move id", domain.Mutation{Op: "move", FolderID: "f-dest"}, "POST", "/v1.0/me/messages/m1/move", `{"destinationId":"f-dest"}`},
		{"move well-known", domain.Mutation{Op: "move", FolderID: "archive"}, "POST", "/v1.0/me/messages/m1/move", `{"destinationId":"f-archive-immutable"}`},
		{"move well-known cached", domain.Mutation{Op: "move", FolderID: "archive"}, "POST", "/v1.0/me/messages/m1/move", `{"destinationId":"f-archive-immutable"}`},
	}
	for _, tc := range cases {
		srv.resetRequests()
		if err := p.Mutate(context.Background(), "m1", tc.mut); err != nil {
			t.Fatalf("Mutate(%s): %v", tc.name, err)
		}
		reqs := srv.requests()
		if tc.name == "move well-known cached" {
			if len(reqs) != 1 {
				t.Fatalf("cached well-known move requests = %+v", reqs)
			}
		} else if tc.name == "move well-known" {
			if len(reqs) != 2 || reqs[0].Path != "/v1.0/me/mailFolders/archive" || reqs[0].Method != http.MethodGet {
				t.Fatalf("well-known resolution requests = %+v", reqs)
			}
			reqs = reqs[1:]
		}
		last := reqs[len(reqs)-1]
		if last.Method != tc.method || last.Path != tc.path || string(last.Body) != tc.wantBody {
			t.Errorf("Mutate(%s) = %s %s body=%s, want %s %s body=%s",
				tc.name, last.Method, last.Path, last.Body, tc.method, tc.path, tc.wantBody)
		}
		if ct := last.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("Mutate(%s) content-type = %q", tc.name, ct)
		}
	}
	srv.resetRequests()
	for _, op := range []string{"add_label", "remove_label"} {
		err := p.Mutate(context.Background(), "m1", domain.Mutation{Op: op, FolderID: "Label_1"})
		if !errors.Is(err, domain.ErrUnsupported) {
			t.Errorf("Mutate(%s) error = %v, want ErrUnsupported", op, err)
		}
	}
	if err := p.Mutate(context.Background(), "m1", domain.Mutation{Op: "delete"}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("unknown op error = %v, want ErrInvalid", err)
	}
	if err := p.Mutate(context.Background(), "m1", domain.Mutation{Op: "move"}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("move without folder error = %v, want ErrInvalid", err)
	}
	if len(srv.requests()) != 0 {
		t.Fatal("unsupported/invalid mutations made network requests")
	}
	for _, r := range srv.requests() {
		if r.Method == http.MethodDelete {
			t.Fatal("adapter attempted a permanent delete")
		}
	}
	_ = srv
}

func TestAPIErrorMappingAndSanitization(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/v1.0/me/messages/status")
		status, err := strconv.Atoi(rest)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Retry-After", "7")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":{"code":"Error%d","message":"failed for secret-user@example.com via https://secret.example/path?token=abc with Bearer topsecret","innerError":{"requestId":"x"}}}`, status)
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
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status {
			t.Errorf("status %d is not typed APIError: %v", tc.status, err)
			continue
		}
		if tc.status == 429 && apiErr.RetryAfter() != 7*time.Second {
			t.Errorf("RetryAfter = %v", apiErr.RetryAfter())
		}
		if (tc.status == 429 || tc.status == 503) && !apiErr.Temporary() {
			t.Errorf("status %d not Temporary", tc.status)
		}
		msg := err.Error()
		for _, secret := range []string{"secret-user@example.com", "secret.example", "topsecret", "token=abc"} {
			if strings.Contains(msg, secret) {
				t.Errorf("status %d error leaked %q: %v", tc.status, secret, err)
			}
		}
	}
}

func TestSendMIMEBccAcceptedRejectedAndUnknown(t *testing.T) {
	srv := newGraphTestServer(t)
	var mu sync.Mutex
	var sendCalls int
	var sendStatus int
	var sendBody string
	var sendLocation string
	var captured []byte
	var blockCh chan struct{}
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/me/sendMail" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Errorf("send Content-Type = %q, want text/plain", ct)
		}
		mu.Lock()
		sendCalls++
		status := sendStatus
		body := sendBody
		loc := sendLocation
		block := blockCh
		mu.Unlock()
		if block != nil {
			<-block
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read send body: %v", err)
			return
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Errorf("send body is not standard base64: %v body=%q", err, raw)
			http.Error(w, "bad base64", http.StatusBadRequest)
			return
		}
		mu.Lock()
		captured = decoded
		mu.Unlock()
		if status == 0 {
			status = http.StatusAccepted
		}
		if loc != "" {
			w.Header().Set("Location", loc)
		}
		if body != "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(status)
		if body != "" {
			_, _ = io.WriteString(w, body)
		}
	})
	p := srv.provider(time.Now())
	raw := []byte("From: owner@example.com\r\nTo: to@example.com\r\nSubject: Hi\r\n\r\nbody text")
	original := append([]byte(nil), raw...)
	mu.Lock()
	sendLocation = "https://graph.example/v1.0/me/messages/sent-imm-1"
	mu.Unlock()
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
	if res.Status != domain.SendAccepted || res.ProviderMessageID != "sent-imm-1" {
		t.Fatalf("Send result = %+v", res)
	}
	if !bytes.Equal(raw, original) {
		t.Fatal("Send mutated the original raw slice")
	}
	mu.Lock()
	submitted := append([]byte(nil), captured...)
	mu.Unlock()
	wantInsert := "Subject: Hi\r\nBcc: secret@example.com, direct@example.com\r\n\r\nbody text"
	if !bytes.Contains(submitted, []byte(wantInsert)) {
		t.Fatalf("submitted MIME Bcc placement wrong:\n%s", submitted)
	}
	if bytes.Count(bytes.ToLower(submitted), []byte("bcc:")) != 1 {
		t.Fatalf("submitted MIME has duplicate Bcc headers:\n%s", submitted)
	}
	// Existing lowercase bcc header is preserved and not duplicated.
	withBcc := []byte("From: owner@example.com\nTo: to@example.com\nbcc: existing@example.com\nSubject: Hi\n\nbody")
	mu.Lock()
	sendLocation = ""
	mu.Unlock()
	mu.Lock()
	sendStatus = 0
	sendBody = ""
	mu.Unlock()
	if res, err := p.Send(context.Background(), domain.OutgoingMessage{
		Bcc: []domain.Address{{Email: "extra@example.com"}}, Raw: withBcc,
	}); err != nil || res.Status != domain.SendAccepted {
		t.Fatalf("Send with existing bcc = %+v err=%v", res, err)
	}
	mu.Lock()
	submitted = append([]byte(nil), captured...)
	mu.Unlock()
	if !bytes.Equal(submitted, withBcc) {
		t.Fatalf("existing Bcc raw was modified:\n%s", submitted)
	}
	assertGraphHeaders(t, srv.requests())

	// 400/413/5xx responses are rejected with sanitized errors.
	for _, status := range []int{400, 413, 500} {
		mu.Lock()
		sendStatus = status
		sendBody = `{"error":{"code":"ErrorInvalidRecipients","message":"secret-user@example.com topsecret token"}}`
		mu.Unlock()
		res, err := p.Send(context.Background(), domain.OutgoingMessage{Raw: raw})
		if err != nil {
			t.Fatalf("Send HTTP %d returned error: %v", status, err)
		}
		if res.Status != domain.SendRejected || res.Error == "" || !strings.Contains(res.Error, fmt.Sprint(status)) {
			t.Fatalf("Send HTTP %d result = %+v", status, res)
		}
		for _, secret := range []string{"secret-user", "topsecret", "token"} {
			if strings.Contains(res.Error, secret) {
				t.Fatalf("Send HTTP %d leaked %q in %q", status, secret, res.Error)
			}
		}
	}

	// Size check rejects before any network request.
	mu.Lock()
	sendCalls = 0
	sendStatus = 0
	sendBody = ""
	mu.Unlock()
	p.maxSendBytes = 16
	res, err = p.Send(context.Background(), domain.OutgoingMessage{Raw: raw})
	if !errors.Is(err, domain.ErrTooLarge) || res.Status != domain.SendRejected {
		t.Fatalf("oversized Send = %+v err=%v", res, err)
	}
	if sendCalls != 0 {
		t.Fatal("oversized send reached the server")
	}
	p.maxSendBytes = maxSendBytes
	if _, err := p.Send(context.Background(), domain.OutgoingMessage{}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("empty raw send error = %v", err)
	}
	if res, err := p.Send(context.Background(), domain.OutgoingMessage{
		Raw: raw, Bcc: []domain.Address{{Email: "bad\r\nBcc: evil@example.com"}},
	}); !errors.Is(err, domain.ErrInvalid) || res.Status != domain.SendRejected {
		t.Fatalf("bad bcc send = %+v err=%v", res, err)
	}

	// Timeout while waiting for the provider response is unknown.
	mu.Lock()
	blockCh = make(chan struct{})
	sendCalls = 0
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
	if sendCalls != 1 {
		t.Errorf("timeout send calls = %d, want 1 (no automatic retry)", sendCalls)
	}
	close(blockCh)
	blockCh = nil
	mu.Unlock()
	reqs := srv.requests()
	for i := range reqs {
		if reqs[i].Method == http.MethodPost && reqs[i].Path == "/v1.0/me/sendMail" {
			if ct := reqs[i].Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
				t.Errorf("send request content-type = %q", ct)
			}
		}
	}
}

func TestSendEOFIsUnknown(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("cannot hijack")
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

func TestCapabilitiesAndTokenSanitization(t *testing.T) {
	srv := newGraphTestServer(t)
	p := srv.provider(time.Now())
	if p.Kind() != "graph" {
		t.Fatalf("Kind = %q", p.Kind())
	}
	caps, err := p.Capabilities(context.Background())
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	want := domain.CapabilitySet{
		Provider: "graph", Labels: false, Move: true, Archive: true, Trash: true, Junk: true, Flags: true,
		Search: true, BodySearch: true, OneClickUnsubscribe: true, ReadReceipts: true,
		RawDownload: true, MaxSendBytes: 3 << 20,
	}
	if caps != want {
		t.Fatalf("Capabilities = %+v, want %+v", caps, want)
	}
	p.tokenSource = func(ctx context.Context) (string, error) {
		return "", errors.New("super-secret-token-value")
	}
	_, err = p.ListFolders(context.Background())
	if !errors.Is(err, domain.ErrUnauthorized) || strings.Contains(err.Error(), "super-secret-token-value") {
		t.Fatalf("token source error = %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestListOlderFiltersBoundaryFlagsAndFollowsNextLink(t *testing.T) {
	srv := newGraphTestServer(t)
	boundary := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/me/mailFolders/f-inbox/messages" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("$skiptoken") == "" {
			if q.Get("$filter") != "receivedDateTime le 2026-03-10T12:00:00Z and isRead eq false" {
				t.Errorf("ListOlder $filter = %q", q.Get("$filter"))
			}
			if q.Get("$orderby") != "receivedDateTime desc" || q.Get("$top") != "3" || q.Get("$select") != messageSelect {
				t.Errorf("ListOlder query = %v", q)
			}
			next := fmt.Sprintf("%s/v1.0/me/mailFolders/f-inbox/messages?$skiptoken=p2", srv.server.URL)
			jsonReply(200, fmt.Sprintf(`{"value":[
				{"id":"m1","subject":"Newer","receivedDateTime":"2026-03-10T13:00:00Z","isRead":false},
				{"id":"m2","subject":"At boundary","receivedDateTime":"2026-03-10T12:00:00Z","isRead":false}
			],"@odata.nextLink":%q}`, next))(w, r)
			return
		}
		if q.Get("$skiptoken") != "p2" {
			t.Errorf("skiptoken = %q", q.Get("$skiptoken"))
		}
		jsonReply(200, `{"value":[
			{"id":"m3","subject":"Older one","receivedDateTime":"2026-03-10T11:00:00Z","isRead":false},
			{"id":"m4","subject":"Older two","receivedDateTime":"2026-03-10T10:00:00Z","isRead":false}
		]}`)(w, r)
	})
	p := srv.provider(time.Time{})
	page, err := p.ListOlder(context.Background(), domain.ListOlderQuery{
		FolderID:   "f-inbox",
		Before:     boundary,
		UnreadOnly: true,
		Limit:      2,
	})
	if err != nil {
		t.Fatalf("ListOlder: %v", err)
	}
	if len(page.Messages) != 2 || page.Messages[0].ProviderID != "m2" || page.Messages[1].ProviderID != "m3" {
		t.Fatalf("ListOlder messages = %+v", page.Messages)
	}
	if !page.HasMore {
		t.Fatal("ListOlder should report the extra older message")
	}
	reqs := srv.requests()
	if len(reqs) != 2 {
		t.Fatalf("ListOlder requests = %d", len(reqs))
	}
	for _, r := range reqs {
		if r.Method != http.MethodGet {
			t.Fatalf("ListOlder issued %s %s", r.Method, r.Path)
		}
	}
	assertGraphHeaders(t, reqs)
}
