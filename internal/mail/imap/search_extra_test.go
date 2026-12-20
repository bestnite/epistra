package imap

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"mail/internal/domain"
)

func flattenSearchCriteria(c imap.SearchCriteria) []imap.SearchCriteria {
	if len(c.Or) == 0 {
		return []imap.SearchCriteria{c}
	}
	out := make([]imap.SearchCriteria, 0)
	for _, pair := range c.Or {
		out = append(out, flattenSearchCriteria(pair[0])...)
		out = append(out, flattenSearchCriteria(pair[1])...)
	}
	return out
}

func searchCriteriaLabels(c imap.SearchCriteria) []string {
	out := make([]string, 0, len(c.Header)+len(c.Text)+len(c.Body))
	for _, h := range c.Header {
		out = append(out, strings.ToLower(h.Key)+":"+h.Value)
	}
	for _, t := range c.Text {
		out = append(out, "text:"+t)
	}
	for _, b := range c.Body {
		out = append(out, "body:"+b)
	}
	return out
}

func hasCriteriaFlag(flags []imap.Flag, want imap.Flag) bool {
	for _, f := range flags {
		if f == want {
			return true
		}
	}
	return false
}

func TestBuildSearchCriteriaCcMatchAnyAndAttachment(t *testing.T) {
	// Cc maps to the Cc header.
	c := buildSearchCriteria(domain.SearchQuery{Cc: "carol@example.com"})
	if len(c.Header) != 1 || c.Header[0].Key != "Cc" || c.Header[0].Value != "carol@example.com" {
		t.Fatalf("cc criteria headers = %+v", c.Header)
	}
	if len(c.Or) != 0 {
		t.Fatalf("cc criteria unexpectedly ORed: %+v", c.Or)
	}

	feb := time.Date(2025, 2, 1, 12, 0, 0, 0, time.UTC)
	mar := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)

	// Default all-match keeps every text condition conjunctive.
	c = buildSearchCriteria(domain.SearchQuery{
		From: "alice", To: "bob", Cc: "carol", Subject: "invoice", Text: "payment",
		Since: feb, Before: mar, UnreadOnly: true, FlaggedOnly: true,
	})
	if len(c.Or) != 0 {
		t.Fatalf("all criteria unexpectedly ORed: %+v", c.Or)
	}
	headerLabels := make([]string, 0, len(c.Header))
	for _, h := range c.Header {
		headerLabels = append(headerLabels, strings.ToLower(h.Key)+":"+h.Value)
	}
	wantHeaders := []string{"from:alice", "to:bob", "cc:carol", "subject:invoice"}
	if len(headerLabels) != len(wantHeaders) {
		t.Fatalf("all headers = %v, want %v", headerLabels, wantHeaders)
	}
	for i := range wantHeaders {
		if headerLabels[i] != wantHeaders[i] {
			t.Fatalf("all headers = %v, want %v", headerLabels, wantHeaders)
		}
	}
	if len(c.Text) != 1 || c.Text[0] != "payment" || len(c.Body) != 0 {
		t.Fatalf("all text/body = %v/%v", c.Text, c.Body)
	}
	if !c.Since.Equal(feb) || !c.Before.Equal(mar) {
		t.Fatalf("all dates = %v/%v", c.Since, c.Before)
	}
	if !hasCriteriaFlag(c.Flag, imap.FlagFlagged) || !hasCriteriaFlag(c.NotFlag, imap.FlagSeen) {
		t.Fatalf("all flags = %v/%v", c.Flag, c.NotFlag)
	}

	// Body selector is preserved outside OR mode too.
	c = buildSearchCriteria(domain.SearchQuery{Text: "gamma", Body: true})
	if len(c.Body) != 1 || c.Body[0] != "gamma" || len(c.Text) != 0 {
		t.Fatalf("body criteria = text:%v body:%v", c.Text, c.Body)
	}

	// matchAny builds a nested OR tree over the five text conditions while
	// dates and flags stay top-level (AND) constraints.
	c = buildSearchCriteria(domain.SearchQuery{
		From: "alice", To: "bob", Cc: "carol", Subject: "invoice", Text: "payment",
		MatchAny: true, Since: feb, Before: mar, UnreadOnly: true, FlaggedOnly: true,
	})
	if len(c.Header) != 0 || len(c.Text) != 0 || len(c.Body) != 0 {
		t.Fatalf("any top-level text fields = headers:%+v text:%v body:%v", c.Header, c.Text, c.Body)
	}
	if len(c.Or) == 0 {
		t.Fatal("any criteria missing OR group")
	}
	if !c.Since.Equal(feb) || !c.Before.Equal(mar) {
		t.Fatalf("any dates = %v/%v, want ANDed top-level dates", c.Since, c.Before)
	}
	if !hasCriteriaFlag(c.Flag, imap.FlagFlagged) || !hasCriteriaFlag(c.NotFlag, imap.FlagSeen) {
		t.Fatalf("any flags = %v/%v, want ANDed top-level flags", c.Flag, c.NotFlag)
	}
	leaves := flattenSearchCriteria(*c)
	if len(leaves) != 5 {
		t.Fatalf("any OR leaves = %d, want 5: %+v", len(leaves), leaves)
	}
	gotLabels := make(map[string]bool, len(leaves))
	for _, leaf := range leaves {
		labels := searchCriteriaLabels(leaf)
		if len(labels) != 1 {
			t.Fatalf("OR leaf has %d conditions, want 1: %+v", len(labels), leaf)
		}
		gotLabels[labels[0]] = true
	}
	for _, want := range []string{"from:alice", "to:bob", "cc:carol", "subject:invoice", "text:payment"} {
		if !gotLabels[want] {
			t.Errorf("any OR leaves missing %q: %v", want, gotLabels)
		}
	}

	// Two conditions use a single OR pair; one condition needs no OR.
	c = buildSearchCriteria(domain.SearchQuery{From: "alice", Cc: "carol", MatchAny: true})
	if len(c.Or) != 1 || len(flattenSearchCriteria(*c)) != 2 {
		t.Fatalf("two-condition OR = %+v", c.Or)
	}
	c = buildSearchCriteria(domain.SearchQuery{From: "alice", MatchAny: true})
	if len(c.Or) != 0 || len(c.Header) != 1 || c.Header[0].Key != "From" {
		t.Fatalf("single-condition any = %+v", c)
	}
	c = buildSearchCriteria(domain.SearchQuery{MatchAny: true, UnreadOnly: true})
	if len(c.Or) != 0 || !hasCriteriaFlag(c.NotFlag, imap.FlagSeen) {
		t.Fatalf("no-text any = %+v", c)
	}

	// Body selector survives inside an OR group.
	c = buildSearchCriteria(domain.SearchQuery{Cc: "carol", Text: "gamma", Body: true, MatchAny: true})
	leaves = flattenSearchCriteria(*c)
	gotLabels = make(map[string]bool, len(leaves))
	for _, leaf := range leaves {
		for _, label := range searchCriteriaLabels(leaf) {
			gotLabels[label] = true
		}
	}
	if !gotLabels["cc:carol"] || !gotLabels["body:gamma"] || gotLabels["text:gamma"] {
		t.Fatalf("body OR labels = %v", gotLabels)
	}
}

func TestBuildConditionCriteriaAndUnsupported(t *testing.T) {
	c, unsupported := buildSearchCriteriaWithUnsupported(domain.SearchQuery{
		Conditions: []domain.SearchCondition{
			{Field: domain.SearchFieldSubject, Op: domain.SearchOpNotContains, Value: "invoice"},
			{Field: domain.SearchFieldDate, Op: domain.SearchOpAfter, Value: "2025-05-01"},
			{Field: domain.SearchFieldSize, Op: domain.SearchOpLarger, Value: "1000"},
			{Field: domain.SearchFieldUnread, Op: domain.SearchOpIs},
			{Field: domain.SearchFieldFlagged, Op: domain.SearchOpIsNot},
			{Field: domain.SearchFieldSubject, Op: domain.SearchOpEquals, Value: "exact"},
			{Field: domain.SearchFieldAttachment, Op: domain.SearchOpIs},
		},
	})
	if len(unsupported) != 2 {
		t.Fatalf("unsupported = %v, want subject:equals and attachment:is", unsupported)
	}
	if unsupported[0] != "subject:equals" || unsupported[1] != "attachment:is" {
		t.Fatalf("unsupported = %v", unsupported)
	}
	if len(c.Not) != 1 || len(c.Not[0].Header) != 1 || c.Not[0].Header[0].Key != "Subject" {
		t.Fatalf("not_contains criteria = %+v", c.Not)
	}
	wantSince := time.Date(2025, 5, 2, 0, 0, 0, 0, time.UTC)
	if !c.Since.Equal(wantSince) {
		t.Fatalf("after date since = %v, want %v", c.Since, wantSince)
	}
	if c.Larger != 1000 {
		t.Fatalf("larger = %d, want 1000", c.Larger)
	}
	if !hasCriteriaFlag(c.NotFlag, imap.FlagSeen) || !hasCriteriaFlag(c.NotFlag, imap.FlagFlagged) {
		t.Fatalf("condition flags = %v/%v", c.Flag, c.NotFlag)
	}

	orCriteria, _ := buildSearchCriteriaWithUnsupported(domain.SearchQuery{
		MatchAny: true,
		Conditions: []domain.SearchCondition{
			{Field: domain.SearchFieldFrom, Op: domain.SearchOpContains, Value: "alice"},
			{Field: domain.SearchFieldSubject, Op: domain.SearchOpContains, Value: "report"},
		},
	})
	if len(orCriteria.Or) == 0 {
		t.Fatalf("matchAny conditions missing OR group: %+v", orCriteria)
	}
	leaves := flattenSearchCriteria(*orCriteria)
	if len(leaves) != 2 {
		t.Fatalf("matchAny leaves = %d, want 2: %+v", len(leaves), leaves)
	}
	labels := map[string]bool{}
	for _, leaf := range leaves {
		for _, label := range searchCriteriaLabels(leaf) {
			labels[label] = true
		}
	}
	if !labels["from:alice"] || !labels["subject:report"] {
		t.Fatalf("matchAny labels = %v", labels)
	}
}

func TestSearchCcAndUnsupportedAttachment(t *testing.T) {
	ctx := context.Background()
	b := newTestIMAPBackend()
	b.addMailbox("INBOX", 100)
	feb := time.Date(2025, 2, 1, 12, 0, 0, 0, time.UTC)
	b.addMessage("INBOX", testMsgSpec{
		Subject: "Invoice", FromEmail: "alice@example.org",
		To: []testAddr{{Email: "bob@example.org"}}, Cc: []testAddr{{Email: "carol@example.com"}},
		InternalDate: feb, BodyText: "payment",
	})
	b.addMessage("INBOX", testMsgSpec{
		Subject: "Invoice two", FromEmail: "alice@example.org",
		To: []testAddr{{Email: "bob@example.org"}}, Cc: []testAddr{{Email: "dave@example.com"}},
		InternalDate: feb, BodyText: "payment",
	})
	srv := startTestIMAPServer(t, b, "tls", false)
	p := mustProvider(t, testConfig(srv, nil, "server"))
	defer p.Close()

	res, err := p.Search(ctx, domain.SearchQuery{FolderIDs: []string{"INBOX"}, Cc: "carol@example.com", Limit: 10})
	if err != nil {
		t.Fatalf("cc search: %v", err)
	}
	if len(res.Messages) != 1 || res.Partial || len(res.Unsupported) != 0 || res.Warning != "" {
		t.Fatalf("cc search result = %+v", res)
	}

	// IMAP has no portable attachment filter: report it instead of dropping.
	res, err = p.Search(ctx, domain.SearchQuery{
		FolderIDs: []string{"INBOX"}, Cc: "carol@example.com", HasAttachment: true, Limit: 10,
	})
	if err != nil {
		t.Fatalf("attachment search: %v", err)
	}
	if len(res.Messages) != 1 || !res.Partial || len(res.Unsupported) != 1 || res.Unsupported[0] != "hasAttachment" {
		t.Fatalf("attachment search result = %+v", res)
	}

	// matchAny criteria encode as valid wire SEARCH syntax.
	res, err = p.Search(ctx, domain.SearchQuery{
		FolderIDs: []string{"INBOX"}, From: "alice", Cc: "carol", MatchAny: true, Limit: 10,
	})
	if err != nil {
		t.Fatalf("matchAny search: %v", err)
	}
	if res.Partial || len(res.Unsupported) != 0 {
		t.Fatalf("matchAny result metadata = %+v", res)
	}
}
