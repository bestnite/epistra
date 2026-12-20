package api

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestMessagesThreadedListAndFlatSearch(t *testing.T) {
	e := newMailTestEnv(t)
	e.insertMailbox("mb_t", "imap", domain.MailboxActive, domain.ProviderConfig{})
	e.addFolder("mb_t", "fld_t_inbox", "INBOX", "Inbox T", domain.FolderInbox, true)
	base := time.Date(2025, 4, 1, 12, 0, 0, 0, time.UTC)

	add := func(providerID, subject, msgID, replyTo string, received time.Time, unread bool) string {
		id := domain.MessageID("mb_t", providerID)
		m := &domain.MessageMeta{
			ID: id, MailboxID: "mb_t", ProviderID: providerID, FolderIDs: []string{"fld_t_inbox"},
			Subject: subject, FromAddress: "alice@example.com", Snippet: "snippet " + subject,
			ReceivedAt: received, DateHeader: received, Unread: unread, CachedAt: received,
			MessageIDHeader: msgID, InReplyToHeader: replyTo,
		}
		if err := e.core.Store.Messages().UpsertMessage(e.ctx, m); err != nil {
			t.Fatalf("UpsertMessage: %v", err)
		}
		return id
	}
	root := add("m1", "Project update", "<root@example.com>", "", base, false)
	reply := add("m2", "Re: Project update", "<reply@example.com>", "<root@example.com>", base.Add(time.Hour), true)
	other := add("m3", "Lunch", "<lunch@example.com>", "", base.Add(30*time.Minute), false)

	status, _, body := mailTestQueryGet(t, e, "/api/messages", url.Values{
		"mailboxId": {"mb_t"}, "folderId": {"fld_t_inbox"}, "threaded": {"true"}, "limit": {"1"},
	})
	mailTestWantStatus(t, "threaded page 1", status, http.StatusOK, body)
	doc := mailTestJSON(t, "threaded page 1", body)
	threads, ok := doc["threads"].([]any)
	if !ok || len(threads) != 1 {
		t.Fatalf("threaded page 1 threads = %#v", doc["threads"])
	}
	thread := mailTestObj(t, "thread 1", threads[0])
	if thread["latestId"] != reply || thread["messageCount"].(float64) != 2 || thread["threadKey"] == "" {
		t.Fatalf("thread 1 = %#v", thread)
	}
	if thread["unreadCount"].(float64) != 1 || thread["key"] == "" {
		t.Fatalf("thread 1 counts = %#v", thread)
	}
	members := thread["messages"].([]any)
	if len(members) != 2 || mailTestObj(t, "member 0", members[0])["id"] != root ||
		mailTestObj(t, "member 1", members[1])["id"] != reply {
		t.Fatalf("thread members = %#v", members)
	}
	cursor := mailTestObj(t, "thread cursor", doc["nextCursor"])
	status, _, body = mailTestQueryGet(t, e, "/api/messages", url.Values{
		"mailboxId": {"mb_t"}, "folderId": {"fld_t_inbox"}, "threaded": {"true"}, "limit": {"1"},
		"beforeTime": {fmt.Sprint(cursor["beforeTime"])}, "beforeId": {fmt.Sprint(cursor["beforeId"])},
	})
	mailTestWantStatus(t, "threaded page 2", status, http.StatusOK, body)
	doc = mailTestJSON(t, "threaded page 2", body)
	threads = doc["threads"].([]any)
	if len(threads) != 1 || mailTestObj(t, "thread 2", threads[0])["latestId"] != other {
		t.Fatalf("threaded page 2 = %#v", doc)
	}
	// The threaded response keeps the boundary cursor so the client can ask
	// for older provider pages with fallback=true.
	cursor = mailTestObj(t, "thread cursor 2", doc["nextCursor"])
	status, _, body = mailTestQueryGet(t, e, "/api/messages", url.Values{
		"mailboxId": {"mb_t"}, "folderId": {"fld_t_inbox"}, "threaded": {"true"}, "limit": {"1"},
		"beforeTime": {fmt.Sprint(cursor["beforeTime"])}, "beforeId": {fmt.Sprint(cursor["beforeId"])},
	})
	mailTestWantStatus(t, "threaded page 3", status, http.StatusOK, body)
	doc = mailTestJSON(t, "threaded page 3", body)
	if got, ok := doc["threads"].([]any); ok && len(got) != 0 {
		t.Fatalf("threaded page 3 = %#v", got)
	}
	if _, exists := doc["nextCursor"]; exists {
		t.Fatalf("empty threaded page nextCursor = %#v", doc["nextCursor"])
	}

	// Flat list keeps its existing shape when threaded is omitted.
	status, _, body = mailTestQueryGet(t, e, "/api/messages", url.Values{
		"mailboxId": {"mb_t"}, "folderId": {"fld_t_inbox"},
	})
	mailTestWantStatus(t, "flat list", status, http.StatusOK, body)
	doc = mailTestJSON(t, "flat list", body)
	if got := doc["messages"].([]any); len(got) != 3 {
		t.Fatalf("flat messages = %d", len(got))
	}
	if _, exists := doc["threads"]; exists {
		t.Fatalf("flat list unexpectedly threaded: %#v", doc)
	}

	// Local search remains one row per matching message even though rows carry
	// a threadKey for the list view.
	status, _, body = mailTestQueryGet(t, e, "/api/search/local", url.Values{"q": {"Project update"}})
	mailTestWantStatus(t, "local search", status, http.StatusOK, body)
	doc = mailTestJSON(t, "local search", body)
	if got := doc["messages"].([]any); len(got) != 2 {
		t.Fatalf("local search messages = %#v", doc["messages"])
	}
	if _, exists := doc["threads"]; exists {
		t.Fatalf("local search unexpectedly grouped: %#v", doc)
	}
	for i, raw := range doc["messages"].([]any) {
		row := mailTestObj(t, fmt.Sprintf("search row %d", i), raw)
		if row["threadKey"] == nil || row["threadKey"] == "" {
			t.Fatalf("search row missing threadKey: %#v", row)
		}
	}
}
