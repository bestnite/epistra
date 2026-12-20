package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"mail/internal/domain"
)

func insertConditionMessage(t *testing.T, e *mailTestEnv, mailboxID, providerID, subject, fromName, fromAddr, snippet string, to []domain.Address, size int64, hasAttachment, unread, flagged bool, received time.Time) string {
	t.Helper()
	id := domain.MessageID(mailboxID, providerID)
	meta := &domain.MessageMeta{
		ID:             id,
		MailboxID:      mailboxID,
		ProviderID:     providerID,
		Subject:        subject,
		FromName:       fromName,
		FromAddress:    fromAddr,
		To:             to,
		Snippet:        snippet,
		ReceivedAt:     received,
		DateHeader:     received,
		Unread:         unread,
		Flagged:        flagged,
		HasAttachments: hasAttachment,
		Size:           size,
		CachedAt:       received,
	}
	if err := e.core.Store.Messages().UpsertMessage(e.ctx, meta); err != nil {
		t.Fatalf("UpsertMessage %s: %v", providerID, err)
	}
	return id
}

func TestSearchLocalConditions(t *testing.T) {
	e := newMailTestEnv(t)
	e.insertMailbox("mb_cond", "imap", domain.MailboxActive, domain.ProviderConfig{})
	owner := []domain.Address{{Name: "Owner", Email: "owner@example.com"}}
	base := time.Date(2025, 5, 1, 12, 0, 0, 0, time.UTC)
	m1 := insertConditionMessage(t, e, "mb_cond", "c1", "Quarter report", "Alice Smith", "alice@example.com", "budget", owner, 500, true, true, false, base)
	m2 := insertConditionMessage(t, e, "mb_cond", "c2", "Lunch plans", "Bob", "bob@example.org", "menu", owner, 2000, false, false, true, base.Add(24*time.Hour))
	m3 := insertConditionMessage(t, e, "mb_cond", "c3", "Invoice", "Alice Smith", "alice@example.com", "receipt", owner, 10000, true, false, false, base.Add(48*time.Hour))

	search := func(label string, conditions []domain.SearchCondition, matchAny bool) []string {
		t.Helper()
		raw, err := json.Marshal(conditions)
		if err != nil {
			t.Fatalf("marshal conditions: %v", err)
		}
		q := url.Values{"conditions": {string(raw)}}
		if matchAny {
			q.Set("match", "any")
		}
		status, _, body := mailTestQueryGet(t, e, "/api/search/local", q)
		mailTestWantStatus(t, label, status, http.StatusOK, body)
		doc := mailTestJSON(t, label, body)
		rows, _ := doc["messages"].([]any)
		ids := make([]string, 0, len(rows))
		for _, rawRow := range rows {
			ids = append(ids, mailTestObj(t, label+" row", rawRow)["id"].(string))
		}
		return ids
	}
	want := func(label string, got []string, expected ...string) {
		t.Helper()
		if fmt.Sprint(got) != fmt.Sprint(expected) {
			t.Fatalf("%s ids = %v, want %v", label, got, expected)
		}
	}

	want("subject contains", search("subject contains", []domain.SearchCondition{{Field: "subject", Op: "contains", Value: "report"}}, false), m1)
	want("subject not_contains", search("subject not_contains", []domain.SearchCondition{{Field: "subject", Op: "not_contains", Value: "report"}}, false), m3, m2)
	want("subject begins_with", search("subject begins_with", []domain.SearchCondition{{Field: "subject", Op: "begins_with", Value: "in"}}, false), m3)
	want("subject ends_with", search("subject ends_with", []domain.SearchCondition{{Field: "subject", Op: "ends_with", Value: "report"}}, false), m1)
	want("subject equals", search("subject equals", []domain.SearchCondition{{Field: "subject", Op: "equals", Value: "lunch plans"}}, false), m2)
	want("from equals", search("from equals", []domain.SearchCondition{{Field: "from", Op: "equals", Value: "alice@example.com"}}, false), m3, m1)
	want("date before", search("date before", []domain.SearchCondition{{Field: "date", Op: "before", Value: "2025-05-02"}}, false), m1)
	want("date after", search("date after", []domain.SearchCondition{{Field: "date", Op: "after", Value: "2025-05-01"}}, false), m3, m2)
	want("size larger", search("size larger", []domain.SearchCondition{{Field: "size", Op: "larger", Value: "1000"}}, false), m3, m2)
	want("size smaller", search("size smaller", []domain.SearchCondition{{Field: "size", Op: "smaller", Value: "1000"}}, false), m1)
	want("unread is", search("unread is", []domain.SearchCondition{{Field: "unread", Op: "is"}}, false), m1)
	want("unread is_not", search("unread is_not", []domain.SearchCondition{{Field: "unread", Op: "is_not"}}, false), m3, m2)
	want("flagged is", search("flagged is", []domain.SearchCondition{{Field: "flagged", Op: "is"}}, false), m2)
	want("attachment is", search("attachment is", []domain.SearchCondition{{Field: "attachment", Op: "is"}}, false), m3, m1)
	want("all conditions", search("all conditions", []domain.SearchCondition{
		{Field: "from", Op: "contains", Value: "alice"},
		{Field: "subject", Op: "not_contains", Value: "quarter"},
	}, false), m3)
	want("any conditions", search("any conditions", []domain.SearchCondition{
		{Field: "subject", Op: "contains", Value: "lunch"},
		{Field: "flagged", Op: "is"},
	}, true), m2)

	raw := `[{"field":"body","op":"contains","value":"secret"}]`
	status, _, body := mailTestQueryGet(t, e, "/api/search/local", url.Values{"conditions": {raw}})
	mailTestWantStatus(t, "local body condition", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "local body condition", mailTestJSON(t, "local body condition", body)); !fields["conditions[0]"] {
		t.Fatalf("local body condition fields = %#v", fields)
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"bad json", `not-json`},
		{"bad field", `[{"field":"unknown","op":"contains","value":"x"}]`},
		{"bad op", `[{"field":"subject","op":"before","value":"x"}]`},
		{"empty value", `[{"field":"subject","op":"contains","value":" "}]`},
		{"bad date", `[{"field":"date","op":"before","value":"not-a-date"}]`},
		{"bad size", `[{"field":"size","op":"larger","value":"-1"}]`},
	} {
		status, _, body := mailTestQueryGet(t, e, "/api/search/local", url.Values{"conditions": {tc.raw}})
		mailTestWantStatus(t, tc.name, status, http.StatusUnprocessableEntity, body)
	}
}

func TestSearchProvidersValidatesConditions(t *testing.T) {
	e := newMailTestEnv(t)
	post := func(label string, conditions []map[string]any) (int, []byte) {
		t.Helper()
		status, _, body := e.do(http.MethodPost, "/api/search/providers", map[string]any{
			"mailboxes": []map[string]any{{"mailboxId": "mb_missing"}},
			"query":     map[string]any{"conditions": conditions},
		}, true, true)
		return status, body
	}
	status, body := post("invalid condition", []map[string]any{{"field": "subject", "op": "before", "value": "x"}})
	mailTestWantStatus(t, "providers conditions invalid op", status, http.StatusUnprocessableEntity, body)
	fields := mailTestFieldNames(t, "providers conditions invalid op", mailTestJSON(t, "providers conditions invalid op", body))
	if !fields["query.conditions[0]"] {
		t.Fatalf("providers conditions fields = %#v", fields)
	}
	status, body = post("valid conditions", []map[string]any{
		{"field": "subject", "op": "contains", "value": "invoice"},
		{"field": "date", "op": "after", "value": "2025-05-01"},
		{"field": "unread", "op": "is"},
	})
	mailTestWantStatus(t, "providers conditions accepted", status, http.StatusOK, body)
	doc := mailTestJSON(t, "providers conditions accepted", body)
	groups := doc["results"].([]any)
	if len(groups) != 1 || mailTestObj(t, "provider group", groups[0])["code"] != "not_found" {
		t.Fatalf("providers conditions accepted body = %#v", doc)
	}
}
