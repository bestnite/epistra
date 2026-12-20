package graph

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestSearchCcAttachmentKQLAndOData(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/me/messages" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		jsonReply(200, `{"value":[]}`)(w, r)
	})
	p := srv.provider(time.Now())
	since := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	before := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)

	// Text search uses KQL with cc: and hasAttachments:true; unread/flagged
	// remain reported as unsupported.
	res, err := p.Search(context.Background(), domain.SearchQuery{
		From: "alice@example.com", To: "bob@example.com", Cc: "carol@example.com",
		Subject: "quarter report", Text: "hello world", HasAttachment: true,
		Since: since, Before: before, UnreadOnly: true, FlaggedOnly: true, Limit: 10,
	})
	if err != nil {
		t.Fatalf("Search KQL all: %v", err)
	}
	reqs := srv.requests()
	if len(reqs) != 1 {
		t.Fatalf("KQL all requests = %+v", reqs)
	}
	q := reqs[0].Query
	search := q.Get("$search")
	if search == "" || q.Get("$filter") != "" || q.Get("$orderby") != "" || q.Get("$top") != "10" {
		t.Fatalf("KQL all query = %v", q)
	}
	for _, want := range []string{
		"from:alice@example.com", "to:bob@example.com", "cc:carol@example.com",
		`subject:\"quarter report\"`, `\"hello world\"`, "hasAttachments:true",
		"received>=2026-01-02", "received<=2026-03-04",
	} {
		if !strings.Contains(search, want) {
			t.Errorf("KQL all $search %q missing %q", search, want)
		}
	}
	if strings.Contains(search, " OR ") {
		t.Errorf("KQL all $search unexpectedly ORed: %q", search)
	}
	if !res.Partial || len(res.Unsupported) != 2 || res.Warning == "" {
		t.Fatalf("KQL all metadata = partial:%v unsupported:%v warning:%q", res.Partial, res.Unsupported, res.Warning)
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
		t.Fatalf("KQL all unsupported = %v, want unreadOnly and flaggedOnly", res.Unsupported)
	}

	// matchAny joins text conditions with OR inside a parenthesized group so
	// dates and attachment filters stay conjunctive.
	srv.resetRequests()
	res, err = p.Search(context.Background(), domain.SearchQuery{
		From: "alice@example.com", To: "bob@example.com", Cc: "carol@example.com",
		Subject: "project plan", Text: "hello world", HasAttachment: true,
		MatchAny: true, Since: since, Before: before, Limit: 10,
	})
	if err != nil {
		t.Fatalf("Search KQL any: %v", err)
	}
	reqs = srv.requests()
	if len(reqs) != 1 {
		t.Fatalf("KQL any requests = %+v", reqs)
	}
	search = reqs[0].Query.Get("$search")
	wantSearch := `"(from:alice@example.com OR to:bob@example.com OR cc:carol@example.com OR subject:\"project plan\" OR \"hello world\") received>=2026-01-02 received<=2026-03-04 hasAttachments:true"`
	if search != wantSearch {
		t.Errorf("KQL any $search = %q, want %q", search, wantSearch)
	}
	if res.Partial || len(res.Unsupported) != 0 || res.Warning != "" {
		t.Fatalf("KQL any metadata = %+v", res)
	}

	// Pure status/date/attachment search uses OData $filter and supports
	// hasAttachments eq true.
	srv.resetRequests()
	res, err = p.Search(context.Background(), domain.SearchQuery{
		Since: since, Before: before, UnreadOnly: true, FlaggedOnly: true,
		HasAttachment: true, Limit: 50,
	})
	if err != nil {
		t.Fatalf("Search OData: %v", err)
	}
	reqs = srv.requests()
	if len(reqs) != 1 {
		t.Fatalf("OData requests = %+v", reqs)
	}
	q = reqs[0].Query
	wantFilter := "receivedDateTime ge 2026-01-02T00:00:00Z and receivedDateTime lt 2026-03-04T00:00:00Z and isRead eq false and flag/flagStatus eq 'flagged' and hasAttachments eq true"
	if got := q.Get("$filter"); got != wantFilter {
		t.Errorf("OData $filter = %q, want %q", got, wantFilter)
	}
	if q.Get("$search") != "" || q.Get("$orderby") != "receivedDateTime desc" || q.Get("$top") != "25" {
		t.Errorf("OData query = %v", q)
	}
	if res.Partial || len(res.Unsupported) != 0 || res.Warning != "" {
		t.Fatalf("OData metadata = %+v", res)
	}

	// Attachment-only status search also stays on the OData path.
	srv.resetRequests()
	_, err = p.Search(context.Background(), domain.SearchQuery{HasAttachment: true, UnreadOnly: true})
	if err != nil {
		t.Fatalf("Search OData attachment only: %v", err)
	}
	q = srv.requests()[0].Query
	if got := q.Get("$filter"); got != "isRead eq false and hasAttachments eq true" {
		t.Errorf("attachment-only $filter = %q", got)
	}
	if q.Get("$search") != "" {
		t.Errorf("attachment-only unexpectedly used $search: %v", q)
	}
}

func TestSearchConditionsKQLAndOData(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		jsonReply(200, `{"value":[]}`)(w, r)
	})
	p := srv.provider(time.Now())

	res, err := p.Search(context.Background(), domain.SearchQuery{
		Conditions: []domain.SearchCondition{
			{Field: domain.SearchFieldSubject, Op: domain.SearchOpContains, Value: "invoice"},
			{Field: domain.SearchFieldFrom, Op: domain.SearchOpContains, Value: "alice"},
			{Field: domain.SearchFieldDate, Op: domain.SearchOpBefore, Value: "2025-05-02"},
			{Field: domain.SearchFieldSize, Op: domain.SearchOpLarger, Value: "1000"},
			{Field: domain.SearchFieldAttachment, Op: domain.SearchOpIs},
		},
	})
	if err != nil {
		t.Fatalf("Search KQL conditions: %v", err)
	}
	if res.Partial || len(res.Unsupported) != 0 {
		t.Fatalf("KQL conditions metadata = %+v", res)
	}
	q := srv.requests()[0].Query
	search := q.Get("$search")
	for _, want := range []string{
		"subject:invoice", "from:alice", "received<2025-05-02", "size:1001..", "hasAttachments:true",
	} {
		if !strings.Contains(search, want) {
			t.Errorf("KQL conditions $search %q missing %q", search, want)
		}
	}

	srv.resetRequests()
	_, err = p.Search(context.Background(), domain.SearchQuery{
		MatchAny: true,
		Conditions: []domain.SearchCondition{
			{Field: domain.SearchFieldSubject, Op: domain.SearchOpContains, Value: "invoice"},
			{Field: domain.SearchFieldFrom, Op: domain.SearchOpContains, Value: "alice"},
		},
	})
	if err != nil {
		t.Fatalf("Search KQL any conditions: %v", err)
	}
	search = srv.requests()[0].Query.Get("$search")
	if !strings.Contains(search, "(subject:invoice OR from:alice)") {
		t.Errorf("KQL any conditions $search = %q", search)
	}

	srv.resetRequests()
	res, err = p.Search(context.Background(), domain.SearchQuery{
		Conditions: []domain.SearchCondition{
			{Field: domain.SearchFieldSubject, Op: domain.SearchOpContains, Value: "invoice"},
			{Field: domain.SearchFieldUnread, Op: domain.SearchOpIs},
		},
	})
	if err != nil {
		t.Fatalf("Search KQL unsupported conditions: %v", err)
	}
	if !res.Partial || len(res.Unsupported) != 1 || res.Unsupported[0] != "unread:is" {
		t.Fatalf("KQL unsupported = %+v", res)
	}

	srv.resetRequests()
	res, err = p.Search(context.Background(), domain.SearchQuery{
		Conditions: []domain.SearchCondition{
			{Field: domain.SearchFieldUnread, Op: domain.SearchOpIs},
			{Field: domain.SearchFieldAttachment, Op: domain.SearchOpIs},
			{Field: domain.SearchFieldDate, Op: domain.SearchOpAfter, Value: "2025-05-01"},
		},
	})
	if err != nil {
		t.Fatalf("Search OData conditions: %v", err)
	}
	if res.Partial || len(res.Unsupported) != 0 {
		t.Fatalf("OData conditions metadata = %+v", res)
	}
	q = srv.requests()[0].Query
	wantFilter := "isRead eq false and hasAttachments eq true and receivedDateTime ge 2025-05-02T00:00:00Z"
	if got := q.Get("$filter"); got != wantFilter {
		t.Errorf("OData conditions $filter = %q, want %q", got, wantFilter)
	}
	if q.Get("$search") != "" {
		t.Errorf("OData conditions unexpectedly used $search: %v", q)
	}

	srv.resetRequests()
	res, err = p.Search(context.Background(), domain.SearchQuery{
		Conditions: []domain.SearchCondition{
			{Field: domain.SearchFieldSubject, Op: domain.SearchOpContains, Value: "invoice"},
			{Field: domain.SearchFieldBody, Op: domain.SearchOpEquals, Value: "exact"},
		},
	})
	if err != nil {
		t.Fatalf("Search KQL unsupported op: %v", err)
	}
	if !res.Partial || len(res.Unsupported) != 1 || res.Unsupported[0] != "body:equals" {
		t.Fatalf("KQL unsupported op = %+v", res)
	}

	srv.resetRequests()
	res, err = p.Search(context.Background(), domain.SearchQuery{
		Conditions: []domain.SearchCondition{{Field: domain.SearchFieldSize, Op: domain.SearchOpLarger, Value: "1000"}},
	})
	if err != nil {
		t.Fatalf("Search OData size condition: %v", err)
	}
	if !res.Partial || len(res.Unsupported) != 1 || res.Unsupported[0] != "size:larger" {
		t.Fatalf("OData size conditions = %+v", res)
	}
}
