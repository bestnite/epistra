package gmail

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestSearchCcAttachmentAndMatchAnyQuery(t *testing.T) {
	srv := newGmailTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/messages" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		jsonReply(http.StatusOK, `{"messages":[]}`)(w, r)
	})
	p := srv.provider(time.Now())
	since := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	before := time.Date(2026, 2, 3, 1, 0, 0, 0, time.UTC)

	// Default all-match mode keeps cc and has:attachment as AND terms.
	res, err := p.Search(context.Background(), domain.SearchQuery{
		From: "alice@example.com", To: "bob@example.com", Cc: "carol@example.com",
		Subject: "quarter report", Text: "hello world", HasAttachment: true,
		Since: since, Before: before, UnreadOnly: true, FlaggedOnly: true,
		FolderIDs: []string{"INBOX"}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("Search all: %v", err)
	}
	if res.Partial || len(res.Unsupported) != 0 {
		t.Fatalf("all metadata = %+v", res)
	}
	reqs := srv.requests()
	if len(reqs) != 1 {
		t.Fatalf("all requests = %+v", reqs)
	}
	q := reqs[0].Query.Get("q")
	if got := reqs[0].Query.Get("labelIds"); got != "INBOX" {
		t.Errorf("labelIds = %q, want INBOX", got)
	}
	if strings.Contains(q, "{") {
		t.Errorf("all-mode q unexpectedly grouped: %q", q)
	}
	for _, want := range []string{
		`from:"alice@example.com"`, `to:"bob@example.com"`, `cc:"carol@example.com"`,
		`subject:"quarter report"`, `"hello world"`, "has:attachment",
		"since:2026/01/02", "before:2026/02/03", "is:unread", "is:starred",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("all-mode q %q missing %q", q, want)
		}
	}

	// matchAny groups only the text conditions in Gmail OR braces; dates,
	// flags, attachment and folder scope stay conjunctive.
	srv.resetRequests()
	res, err = p.Search(context.Background(), domain.SearchQuery{
		From: "alice@example.com", To: "bob@example.com", Cc: "carol@example.com",
		Subject: "quarter report", Text: "hello world", HasAttachment: true,
		MatchAny: true, Since: since, Before: before, UnreadOnly: true, FlaggedOnly: true,
		FolderIDs: []string{"INBOX"}, Limit: 10,
	})
	if err != nil {
		t.Fatalf("Search any: %v", err)
	}
	reqs = srv.requests()
	if len(reqs) != 1 {
		t.Fatalf("any requests = %+v", reqs)
	}
	q = reqs[0].Query.Get("q")
	group := `{from:"alice@example.com" to:"bob@example.com" cc:"carol@example.com" subject:"quarter report" "hello world"}`
	if !strings.Contains(q, group) {
		t.Errorf("any-mode q = %q, want group %q", q, group)
	}
	if strings.Count(q, "{") != 1 || strings.Count(q, "}") != 1 {
		t.Errorf("any-mode q braces = %q", q)
	}
	for _, want := range []string{"has:attachment", "since:2026/01/02", "before:2026/02/03", "is:unread", "is:starred"} {
		if !strings.Contains(q, want) {
			t.Errorf("any-mode q %q missing %q", q, want)
		}
	}
	if got := reqs[0].Query.Get("labelIds"); got != "INBOX" {
		t.Errorf("any-mode labelIds = %q, want INBOX", got)
	}
	// Everything outside the OR group must be AND scope.
	if idx := strings.Index(q, "}"); idx < 0 || !strings.Contains(q[idx:], "has:attachment") ||
		!strings.Contains(q[idx:], "since:2026/01/02") || !strings.Contains(q[idx:], "is:unread") ||
		!strings.Contains(q[idx:], "is:starred") {
		t.Errorf("any-mode conjunction terms not outside OR group: %q", q)
	}

	// A single text condition in matchAny mode needs no OR group.
	srv.resetRequests()
	_, err = p.Search(context.Background(), domain.SearchQuery{Subject: "hello", MatchAny: true})
	if err != nil {
		t.Fatalf("Search any single: %v", err)
	}
	q = srv.requests()[0].Query.Get("q")
	if q != `subject:"hello"` {
		t.Errorf("any single q = %q, want subject-only term", q)
	}

	// Quotes and backslashes are escaped inside every term, including the OR
	// group.
	srv.resetRequests()
	_, err = p.Search(context.Background(), domain.SearchQuery{
		From: `Al "ice"`, Text: `a\b`, MatchAny: true,
	})
	if err != nil {
		t.Fatalf("Search escaped: %v", err)
	}
	q = srv.requests()[0].Query.Get("q")
	wantEscaped := `{from:"Al \"ice\"" "a\\b"}`
	if !strings.Contains(q, wantEscaped) {
		t.Errorf("escaped q = %q, want %q", q, wantEscaped)
	}
}
