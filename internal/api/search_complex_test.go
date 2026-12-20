package api

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func insertLocalSearchMessage(t *testing.T, e *mailTestEnv, mailboxID, providerID, subject, fromName, fromAddr, snippet string, to, cc []domain.Address, hasAttachment, unread, flagged bool, received time.Time) string {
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
		Cc:             cc,
		Snippet:        snippet,
		ReceivedAt:     received,
		DateHeader:     received,
		Unread:         unread,
		Flagged:        flagged,
		HasAttachments: hasAttachment,
		Size:           1234,
		CachedAt:       received,
	}
	if err := e.core.Store.Messages().UpsertMessage(e.ctx, meta); err != nil {
		t.Fatalf("UpsertMessage %s: %v", providerID, err)
	}
	return id
}

func TestSearchLocalCcAttachmentAndMatchModes(t *testing.T) {
	e := newMailTestEnv(t)
	e.insertMailbox("mb_local", "imap", domain.MailboxActive, domain.ProviderConfig{})
	base := time.Date(2025, 5, 1, 12, 0, 0, 0, time.UTC)
	owner := []domain.Address{{Name: "Owner", Email: "owner@example.com"}}
	add := func(providerID, subject, fromName, fromAddr, snippet string, cc []domain.Address, hasAttachment, unread, flagged bool, offset time.Duration) string {
		return insertLocalSearchMessage(t, e, "mb_local", providerID, subject, fromName, fromAddr, snippet, owner, cc, hasAttachment, unread, flagged, base.Add(offset))
	}
	m1 := add("local1", "Quarter report", "Alice", "alice@example.com", "budget notes",
		[]domain.Address{{Name: "Carol", Email: "carol@example.com"}}, true, true, false, 3*time.Minute)
	m2 := add("local2", "Lunch plans", "Bob", "bob@example.org", "menu ideas",
		[]domain.Address{{Name: "Dave", Email: "dave@example.com"}}, false, false, true, 2*time.Minute)
	m3 := add("local3", "Invoice", "Alice", "alice@example.com", "receipt scanned",
		[]domain.Address{{Name: "Erin", Email: "erin@example.com"}}, true, false, false, time.Minute)
	m4 := add("local4", "Newsletter", "Carol", "carol@example.com", "weekly digest",
		[]domain.Address{{Name: "Owner", Email: "owner@example.com"}}, false, true, false, 0)

	get := func(label string, q url.Values) (map[string]any, []string) {
		t.Helper()
		status, _, body := mailTestQueryGet(t, e, "/api/search/local", q)
		mailTestWantStatus(t, label, status, http.StatusOK, body)
		doc := mailTestJSON(t, label, body)
		rawRows, _ := doc["messages"].([]any)
		ids := make([]string, 0, len(rawRows))
		for _, raw := range rawRows {
			ids = append(ids, mailTestObj(t, label+" row", raw)["id"].(string))
		}
		return doc, ids
	}
	wantIDs := func(label string, got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s ids = %v, want %v", label, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s ids = %v, want %v", label, got, want)
			}
		}
	}

	_, ids := get("cc email", url.Values{"cc": {"carol@example.com"}})
	wantIDs("cc email", ids, m1)
	_, ids = get("cc name", url.Values{"cc": {"carol"}})
	wantIDs("cc name", ids, m1)
	_, ids = get("attachment", url.Values{"attachment": {"true"}})
	wantIDs("attachment", ids, m1, m3)
	_, ids = get("cc and attachment", url.Values{"cc": {"carol@example.com"}, "attachment": {"true"}})
	wantIDs("cc and attachment", ids, m1)

	// Default match=all keeps every text condition conjunctive.
	_, ids = get("all from+subject", url.Values{"from": {"alice"}, "subject": {"invoice"}})
	wantIDs("all from+subject", ids, m3)
	_, ids = get("all q+from", url.Values{"q": {"invoice"}, "from": {"alice"}})
	wantIDs("all q+from", ids, m3)
	_, ids = get("all q+from mismatch", url.Values{"q": {"receipt"}, "from": {"bob"}})
	wantIDs("all q+from mismatch", ids)
	_, ids = get("explicit all", url.Values{"from": {"alice"}, "subject": {"invoice"}, "match": {"all"}})
	wantIDs("explicit all", ids, m3)

	// match=any applies OR across text conditions, without using the store's
	// q prefilter, while non-text filters remain AND.
	doc, ids := get("any from+subject", url.Values{"from": {"alice"}, "subject": {"Lunch"}, "match": {"any"}})
	wantIDs("any from+subject", ids, m1, m2, m3)
	if doc["total"] != float64(3) {
		t.Fatalf("any total = %#v, want 3", doc["total"])
	}
	_, ids = get("any from+subject carol", url.Values{"from": {"carol"}, "subject": {"Lunch"}, "match": {"any"}})
	wantIDs("any from+subject carol", ids, m2, m4)
	_, ids = get("any from+subject+attachment", url.Values{
		"from": {"alice"}, "subject": {"Lunch"}, "match": {"any"}, "attachment": {"true"},
	})
	wantIDs("any from+subject+attachment", ids, m1, m3)
	_, ids = get("any cc+q", url.Values{
		"cc": {"carol@example.com"}, "q": {"invoice"}, "match": {"any"},
	})
	wantIDs("any cc+q", ids, m1, m3)
	_, ids = get("any q snippet+from", url.Values{
		"q": {"receipt"}, "from": {"bob"}, "match": {"any"},
	})
	wantIDs("any q snippet+from", ids, m2, m3)
	_, ids = get("any unread+from+subject", url.Values{
		"unread": {"true"}, "from": {"alice"}, "subject": {"bogus"}, "match": {"any"},
	})
	wantIDs("any unread+from+subject", ids, m1)
	_, ids = get("any since+from+subject", url.Values{
		"since": {"2025-05-01T12:02:30Z"}, "from": {"bob"}, "subject": {"quarter"}, "match": {"any"},
	})
	wantIDs("any since+from+subject", ids, m1)

	// match=any keeps cursor pagination and total semantics intact.
	query := url.Values{"from": {"alice"}, "subject": {"Lunch"}, "match": {"any"}, "limit": {"1"}}
	pageIDs := make([]string, 0, 3)
	for page := 0; page < 3; page++ {
		status, _, body := mailTestQueryGet(t, e, "/api/search/local", query)
		mailTestWantStatus(t, "any page", status, http.StatusOK, body)
		doc = mailTestJSON(t, "any page", body)
		rows := doc["messages"].([]any)
		if len(rows) != 1 {
			t.Fatalf("any page %d rows = %d, want 1: %#v", page+1, len(rows), doc)
		}
		pageIDs = append(pageIDs, mailTestObj(t, "any page row", rows[0])["id"].(string))
		if _, ok := doc["total"]; ok {
			t.Fatalf("any page %d must not report total: %#v", page+1, doc)
		}
		next, hasNext := doc["nextCursor"].(map[string]any)
		if page < 2 {
			if !hasNext {
				t.Fatalf("any page %d missing nextCursor: %#v", page+1, doc)
			}
			query = url.Values{
				"from":       {"alice"},
				"subject":    {"Lunch"},
				"match":      {"any"},
				"limit":      {"1"},
				"beforeTime": {fmt.Sprint(next["beforeTime"])},
				"beforeId":   {fmt.Sprint(next["beforeId"])},
			}
		} else if hasNext {
			t.Fatalf("any last page reported nextCursor: %#v", doc)
		}
	}
	wantIDs("any pages", pageIDs, m1, m2, m3)

	status, _, body := mailTestQueryGet(t, e, "/api/search/local", url.Values{"match": {"bogus"}})
	mailTestWantStatus(t, "search local bad match", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "search local bad match", mailTestJSON(t, "search local bad match", body)); !fields["match"] {
		t.Fatalf("search local bad match fields = %#v", fields)
	}
	status, _, body = mailTestQueryGet(t, e, "/api/search/local", url.Values{"cc": {"bad\x01cc"}})
	mailTestWantStatus(t, "search local bad cc", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "search local bad cc", mailTestJSON(t, "search local bad cc", body)); !fields["cc"] {
		t.Fatalf("search local bad cc fields = %#v", fields)
	}
}

func TestLocalMetaMatchesAllAnyAndFilters(t *testing.T) {
	base := time.Date(2025, 5, 1, 12, 0, 0, 0, time.UTC)
	meta := domain.MessageMeta{
		Subject:        "Quarter report",
		FromName:       "Alice Smith",
		FromAddress:    "alice@example.com",
		To:             []domain.Address{{Name: "Owner Name", Email: "owner@example.com"}},
		Cc:             []domain.Address{{Name: "Carol Cc", Email: "carol@example.com"}},
		Snippet:        "budget notes for spring",
		ReceivedAt:     base,
		Unread:         true,
		Flagged:        false,
		HasAttachments: true,
	}
	noAttachment := meta
	noAttachment.HasAttachments = false
	read := meta
	read.Unread = false
	flagged := meta
	flagged.Flagged = true

	cases := []struct {
		name   string
		meta   domain.MessageMeta
		filter localSearchFilter
		want   bool
	}{
		{"cc email", meta, localSearchFilter{cc: "carol@example.com", ccParsed: true}, true},
		{"cc email mismatch", meta, localSearchFilter{cc: "dave@example.com", ccParsed: true}, false},
		{"cc name unparsed", meta, localSearchFilter{cc: "carol cc"}, true},
		{"cc name parsed keeps email-only", meta, localSearchFilter{cc: "carol cc", ccParsed: true}, false},
		{"attachment true", meta, localSearchFilter{hasAttachment: true}, true},
		{"attachment missing", noAttachment, localSearchFilter{hasAttachment: true}, false},
		{"attachment unset", noAttachment, localSearchFilter{}, true},
		{"all conditions match", meta, localSearchFilter{from: "alice", subject: "report", text: "budget"}, true},
		{"all conditions one mismatch", meta, localSearchFilter{from: "alice", subject: "lunch"}, false},
		{"any conditions one matches", meta, localSearchFilter{from: "alice", subject: "lunch", matchAny: true}, true},
		{"any conditions none match", meta, localSearchFilter{from: "nobody", to: "nobody", cc: "nobody", subject: "nobody", text: "nobody", matchAny: true}, false},
		{"text from name", meta, localSearchFilter{text: "alice smith"}, true},
		{"text from address", meta, localSearchFilter{text: "alice@example.com"}, true},
		{"text to name", meta, localSearchFilter{text: "owner name"}, true},
		{"text to address", meta, localSearchFilter{text: "owner@example.com"}, true},
		{"text cc name", meta, localSearchFilter{text: "carol cc"}, true},
		{"text cc address", meta, localSearchFilter{text: "carol@example.com"}, true},
		{"text snippet", meta, localSearchFilter{text: "spring"}, true},
		{"text subject", meta, localSearchFilter{text: "quarter"}, true},
		{"text mismatch", meta, localSearchFilter{text: "nothing"}, false},
		{"unread filter pass", meta, localSearchFilter{unreadOnly: true}, true},
		{"unread filter fail", read, localSearchFilter{unreadOnly: true}, false},
		{"flagged filter fail", meta, localSearchFilter{flaggedOnly: true}, false},
		{"flagged filter pass", flagged, localSearchFilter{flaggedOnly: true}, true},
		{"since fail", meta, localSearchFilter{since: base.Add(time.Minute)}, false},
		{"since boundary pass", meta, localSearchFilter{since: base}, true},
		{"before fail", meta, localSearchFilter{before: base.Add(-time.Minute)}, false},
		{"before boundary pass", meta, localSearchFilter{before: base}, true},
		{"any still ands date", meta, localSearchFilter{from: "alice", text: "nobody", matchAny: true, since: base.Add(time.Minute)}, false},
		{"any still ands attachment", noAttachment, localSearchFilter{from: "alice", matchAny: true, hasAttachment: true}, false},
		{"from parsed email", meta, localSearchFilter{from: "alice@example.com", fromParsed: true}, true},
		{"from unparsed name", meta, localSearchFilter{from: "alice smith"}, true},
		{"to parsed email", meta, localSearchFilter{to: "owner@example.com", toParsed: true}, true},
		{"to name unparsed", meta, localSearchFilter{to: "owner name"}, true},
	}
	for _, tc := range cases {
		if got := localMetaMatches(tc.meta, tc.filter); got != tc.want {
			t.Errorf("%s: localMetaMatches = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSearchProvidersValidatesCc(t *testing.T) {
	e := newMailTestEnv(t)
	post := func(label string, query map[string]any) (int, []byte) {
		t.Helper()
		status, _, body := e.do(http.MethodPost, "/api/search/providers", map[string]any{
			"mailboxes": []map[string]any{{"mailboxId": "mb_missing"}},
			"query":     query,
		}, true, true)
		return status, body
	}
	status, body := post("bad cc control", map[string]any{"cc": "bad\x01cc"})
	mailTestWantStatus(t, "providers search bad cc", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "providers search bad cc", mailTestJSON(t, "providers search bad cc", body)); !fields["query.cc"] {
		t.Fatalf("providers search bad cc fields = %#v", fields)
	}
	status, body = post("long cc", map[string]any{"cc": strings.Repeat("a", mailMaxQueryLen+1)})
	mailTestWantStatus(t, "providers search long cc", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "providers search long cc", mailTestJSON(t, "providers search long cc", body)); !fields["query.cc"] {
		t.Fatalf("providers search long cc fields = %#v", fields)
	}
	status, body = post("valid new query fields", map[string]any{
		"cc": "carol@example.com", "hasAttachment": true, "matchAny": true,
	})
	mailTestWantStatus(t, "providers search accepted new fields", status, http.StatusOK, body)
	doc := mailTestJSON(t, "providers search accepted new fields", body)
	groups := doc["results"].([]any)
	if len(groups) != 1 || mailTestObj(t, "provider group", groups[0])["code"] != "not_found" {
		t.Fatalf("providers search accepted new fields body = %#v", doc)
	}
}
