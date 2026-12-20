package api

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestSearchLocalPaginationOmitsUnknownTotal(t *testing.T) {
	e := newMailTestEnv(t)
	e.insertMailbox("mb_search", "imap", domain.MailboxActive, domain.ProviderConfig{})
	base := time.Date(2025, 4, 1, 12, 0, 0, 0, time.UTC)
	ids := make([]string, 0, 3)
	for i := 0; i < 3; i++ {
		ids = append(ids, e.addMessage(
			"mb_search", fmt.Sprintf("m%d", i), fmt.Sprintf("Invoice %d", i),
			"Alice", "alice@example.com", "owner@example.com", nil,
			base.Add(time.Duration(i)*time.Minute), true, false,
		))
	}

	status, _, body := mailTestQueryGet(t, e, "/api/search/local", url.Values{"q": {"invoice"}})
	mailTestWantStatus(t, "search local complete", status, http.StatusOK, body)
	doc := mailTestJSON(t, "search local complete", body)
	if got := len(doc["messages"].([]any)); got != 3 {
		t.Fatalf("search local complete messages = %d, want 3", got)
	}
	if doc["total"] != float64(3) {
		t.Fatalf("search local complete total = %#v, want 3", doc["total"])
	}
	if _, ok := doc["nextCursor"]; ok {
		t.Fatalf("search local complete reported nextCursor: %#v", doc)
	}

	query := url.Values{"q": {"invoice"}, "limit": {"1"}}
	var gotIDs []string
	for page := 0; page < 3; page++ {
		status, _, body = mailTestQueryGet(t, e, "/api/search/local", query)
		mailTestWantStatus(t, fmt.Sprintf("search local page %d", page+1), status, http.StatusOK, body)
		doc = mailTestJSON(t, fmt.Sprintf("search local page %d", page+1), body)
		rows := doc["messages"].([]any)
		if len(rows) != 1 {
			t.Fatalf("search local page %d messages = %d, want 1", page+1, len(rows))
		}
		gotIDs = append(gotIDs, mailTestObj(t, "page row", rows[0])["id"].(string))
		if _, ok := doc["total"]; ok {
			t.Fatalf("search local page %d must not report a page-local total: %#v", page+1, doc)
		}
		next, hasNext := doc["nextCursor"].(map[string]any)
		if page < 2 {
			if !hasNext {
				t.Fatalf("search local page %d missing nextCursor: %#v", page+1, doc)
			}
			query = url.Values{
				"q":          {"invoice"},
				"limit":      {"1"},
				"beforeTime": {fmt.Sprint(next["beforeTime"])},
				"beforeId":   {fmt.Sprint(next["beforeId"])},
			}
		} else {
			if hasNext {
				t.Fatalf("search local last page reported nextCursor: %#v", doc)
			}
		}
		if page == 1 {
			beforeTime, err := time.Parse(time.RFC3339Nano, fmt.Sprint(next["beforeTime"]))
			if err != nil {
				t.Fatalf("parse nextCursor beforeTime: %v", err)
			}
			query = url.Values{
				"q":      {"invoice"},
				"limit":  {"1"},
				"cursor": {encodeLocalSearchCursor(beforeTime, fmt.Sprint(next["beforeId"]))},
			}
		}
	}
	wantIDs := []string{ids[2], ids[1], ids[0]}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Fatalf("search local page order = %#v, want %#v", gotIDs, wantIDs)
		}
	}
}

func TestSearchLocalScanLimitReturnsContinuationCursor(t *testing.T) {
	e := newMailTestEnv(t)
	e.insertMailbox("mb_scan", "imap", domain.MailboxActive, domain.ProviderConfig{})
	base := time.Date(2025, 4, 1, 12, 0, 0, 0, time.UTC)
	msgs := make([]domain.MessageMeta, 0, mailMaxScanRows+1)
	for i := 0; i <= mailMaxScanRows; i++ {
		providerID := fmt.Sprintf("scan-%04d", i)
		received := base.Add(-time.Duration(i) * time.Minute)
		fromAddr := "bulk@example.com"
		if i == mailMaxScanRows {
			fromAddr = "needle@example.com"
		}
		msgs = append(msgs, domain.MessageMeta{
			ID:          domain.MessageID("mb_scan", providerID),
			MailboxID:   "mb_scan",
			ProviderID:  providerID,
			Subject:     "Bulk invoice",
			FromName:    "Sender",
			FromAddress: fromAddr,
			To:          []domain.Address{{Name: "Owner", Email: "owner@example.com"}},
			Snippet:     "snippet",
			ReceivedAt:  received,
			DateHeader:  received,
			Size:        1234,
			CachedAt:    received,
		})
	}
	if err := e.core.Store.Messages().UpsertMessages(e.ctx, msgs); err != nil {
		t.Fatalf("UpsertMessages: %v", err)
	}

	query := url.Values{"q": {"bulk"}, "from": {"needle@example.com"}}
	status, _, body := mailTestQueryGet(t, e, "/api/search/local", query)
	mailTestWantStatus(t, "search local scan cap page 1", status, http.StatusOK, body)
	doc := mailTestJSON(t, "search local scan cap page 1", body)
	if got := len(doc["messages"].([]any)); got != 0 {
		t.Fatalf("search local scan cap page 1 messages = %d, want 0", got)
	}
	if _, ok := doc["total"]; ok {
		t.Fatalf("search local scan cap page 1 must not report total: %#v", doc)
	}
	next, ok := doc["nextCursor"].(map[string]any)
	if !ok {
		t.Fatalf("search local scan cap page 1 missing continuation cursor: %#v", doc)
	}
	lastScanID := domain.MessageID("mb_scan", fmt.Sprintf("scan-%04d", mailMaxScanRows-1))
	if fmt.Sprint(next["beforeId"]) != lastScanID {
		t.Fatalf("search local scan cap cursor beforeId = %#v, want %q", next["beforeId"], lastScanID)
	}

	query = url.Values{
		"q":          {"bulk"},
		"from":       {"needle@example.com"},
		"beforeTime": {fmt.Sprint(next["beforeTime"])},
		"beforeId":   {fmt.Sprint(next["beforeId"])},
	}
	status, _, body = mailTestQueryGet(t, e, "/api/search/local", query)
	mailTestWantStatus(t, "search local scan cap page 2", status, http.StatusOK, body)
	doc = mailTestJSON(t, "search local scan cap page 2", body)
	rows := doc["messages"].([]any)
	if len(rows) != 1 {
		t.Fatalf("search local scan cap page 2 messages = %d, want 1: %#v", len(rows), doc)
	}
	wantID := domain.MessageID("mb_scan", fmt.Sprintf("scan-%04d", mailMaxScanRows))
	if mailTestObj(t, "scan cap match", rows[0])["id"] != wantID {
		t.Fatalf("search local scan cap page 2 row = %#v, want %q", rows[0], wantID)
	}
	if _, ok := doc["nextCursor"]; ok {
		t.Fatalf("search local scan cap page 2 reported nextCursor: %#v", doc)
	}
	if _, ok := doc["total"]; ok {
		t.Fatalf("search local scan cap page 2 must not report total: %#v", doc)
	}
}
