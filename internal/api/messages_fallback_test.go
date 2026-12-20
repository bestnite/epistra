package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/domain"
	"mail/internal/mail/factory"
)

func TestMessagesListFallbackServesCacheThenProviders(t *testing.T) {
	e := newMailTestEnv(t)
	profile, err := e.rt.Bootstrap().Load()
	if err != nil || profile == nil {
		t.Fatalf("Load profile: profile=%v err=%v", profile, err)
	}
	if profile.OAuth == nil {
		profile.OAuth = map[string]bootstrap.OAuthClientConfig{}
	}
	sealed, err := e.core.Cipher.Seal([]byte("gmail-client-secret"), "profile:oauth-client-secret:gmail")
	if err != nil {
		t.Fatalf("seal oauth client secret: %v", err)
	}
	profile.OAuth["gmail"] = bootstrap.OAuthClientConfig{
		ClientID:           "gmail-client-id",
		ClientSecretCipher: sealed,
	}
	if err := e.rt.Bootstrap().Save(profile); err != nil {
		t.Fatalf("Save profile: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	providerMsgs := map[string]struct {
		at      time.Time
		subject string
		labels  string
	}{
		"p1": {now.Add(-3 * time.Hour), "Provider older 1", `["INBOX","UNREAD"]`},
		"p2": {now.Add(-4 * time.Hour), "Provider older 2", `["INBOX","UNREAD"]`},
	}
	var mu sync.Mutex
	var listQueries []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/gmail/v1/users/me/messages" && r.Method == http.MethodGet:
			mu.Lock()
			listQueries = append(listQueries, r.URL.Query())
			mu.Unlock()
			_, _ = w.Write([]byte(`{"messages":[{"id":"p1"},{"id":"p2"}]}`))
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/") && r.Method == http.MethodGet:
			id := strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/")
			m, ok := providerMsgs[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			body := fmt.Sprintf(`{"id":%q,"threadId":"t-%s","labelIds":%s,"internalDate":"%d","payload":{"headers":[{"name":"Subject","value":%q},{"name":"From","value":"Provider <%s@example.com>"}]}}`,
				id, id, m.labels, m.at.UnixMilli(), m.subject, id)
			_, _ = w.Write([]byte(body))
		default:
			t.Errorf("unexpected provider request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	e.core.Factory = factory.New(factory.Deps{
		Store:        e.core.Store,
		Cipher:       e.core.Cipher,
		Bootstrap:    e.rt.Bootstrap(),
		HTTPClient:   srv.Client(),
		GmailBaseURL: srv.URL + "/gmail/v1",
	})

	e.insertMailbox("mb_g", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	setMailTestOAuthAccessToken(t, e, "mb_g")
	e.addFolder("mb_g", "fld_g_inbox", "INBOX", "Inbox", domain.FolderInbox, true)
	c1 := e.addMessage("mb_g", "c1", "Cached 1", "Alice", "alice@example.com", "owner@example.com",
		[]string{"fld_g_inbox"}, now.Add(-time.Hour), false, false)
	c2 := e.addMessage("mb_g", "c2", "Cached 2", "Bob", "bob@example.com", "owner@example.com",
		[]string{"fld_g_inbox"}, now.Add(-2*time.Hour), false, false)

	query := func(extra map[string]string) url.Values {
		values := url.Values{
			"mailboxId":  {"mb_g"},
			"folderRole": {"inbox"},
			"limit":      {"1"},
			"fallback":   {"true"},
		}
		for k, v := range extra {
			values.Set(k, v)
		}
		return values
	}
	listCalls := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(listQueries)
	}

	// Page 1 is fully served from the cache: the provider is not contacted.
	status, _, body := mailTestQueryGet(t, e, "/api/messages", query(nil))
	mailTestWantStatus(t, "fallback page 1", status, http.StatusOK, body)
	doc := mailTestJSON(t, "fallback page 1", body)
	if ids := mailTestMessageIDs(t, body); len(ids) != 1 || ids[0] != c1 {
		t.Fatalf("page 1 ids = %v", ids)
	}
	if doc["source"] != "cache" || doc["exhausted"] == true {
		t.Fatalf("page 1 source/exhausted = %v / %v", doc["source"], doc["exhausted"])
	}
	cursor1 := mailTestObj(t, "page 1 cursor", doc["nextCursor"])
	if listCalls() != 0 {
		t.Fatalf("cache page unexpectedly called provider %d times", listCalls())
	}

	// Page 2 exhausts the cache and extends it from Gmail in the same request.
	status, _, body = mailTestQueryGet(t, e, "/api/messages", query(map[string]string{
		"beforeTime": fmt.Sprint(cursor1["beforeTime"]),
		"beforeId":   fmt.Sprint(cursor1["beforeId"]),
	}))
	mailTestWantStatus(t, "fallback page 2", status, http.StatusOK, body)
	doc = mailTestJSON(t, "fallback page 2", body)
	if ids := mailTestMessageIDs(t, body); len(ids) != 1 || ids[0] != c2 {
		t.Fatalf("page 2 ids = %v", ids)
	}
	if doc["source"] != "provider" {
		t.Fatalf("page 2 source = %v", doc["source"])
	}
	if listCalls() != 1 {
		t.Fatalf("page 2 provider list calls = %d, want 1", listCalls())
	}
	mu.Lock()
	q2 := listQueries[0]
	mu.Unlock()
	if q2.Get("labelIds") != "INBOX" || !strings.HasPrefix(q2.Get("q"), "before:") {
		t.Fatalf("page 2 provider query = %v", q2)
	}
	// Both provider rows were cached so the next page needs no network.
	if _, present := doc["nextCursor"]; !present {
		t.Fatalf("page 2 missing nextCursor: %#v", doc)
	}

	// Page 3 serves the first provider row from cache without another call.
	status, _, body = mailTestQueryGet(t, e, "/api/messages", query(map[string]string{
		"beforeTime": formatNanoTime(now.Add(-2 * time.Hour)),
		"beforeId":   c2,
	}))
	mailTestWantStatus(t, "fallback page 3", status, http.StatusOK, body)
	if ids := mailTestMessageIDs(t, body); len(ids) != 1 || ids[0] != domain.MessageID("mb_g", "p1") {
		t.Fatalf("page 3 ids = %v", ids)
	}
	if listCalls() != 1 {
		t.Fatalf("page 3 provider calls = %d, want 1", listCalls())
	}

	// Page 4 reaches the end of the provider history and reports exhaustion.
	status, _, body = mailTestQueryGet(t, e, "/api/messages", query(map[string]string{
		"beforeTime": formatNanoTime(providerMsgs["p1"].at),
		"beforeId":   domain.MessageID("mb_g", "p1"),
	}))
	mailTestWantStatus(t, "fallback page 4", status, http.StatusOK, body)
	doc = mailTestJSON(t, "fallback page 4", body)
	if doc["exhausted"] != true {
		t.Fatalf("page 4 exhausted = %v", doc["exhausted"])
	}
	if ids := mailTestMessageIDs(t, body); len(ids) != 1 || ids[0] != domain.MessageID("mb_g", "p2") {
		t.Fatalf("page 4 ids = %v", ids)
	}
	if listCalls() != 2 {
		t.Fatalf("page 4 provider calls = %d, want 2", listCalls())
	}

	// Unified Inbox reports a needs-reauth mailbox as a partial failure rather
	// than silently treating the list as complete.
	e.insertMailbox("mb_reauth", "gmail", domain.MailboxNeedsReauth, domain.ProviderConfig{SentPolicy: "provider"})
	setMailTestOAuthAccessToken(t, e, "mb_reauth")
	e.addFolder("mb_reauth", "fld_r_inbox", "INBOX", "Inbox", domain.FolderInbox, true)
	e.addMessage("mb_reauth", "r1", "Reauth cached", "Carol", "carol@example.net", "owner@example.com",
		[]string{"fld_r_inbox"}, now.Add(-30*time.Minute), false, false)
	status, _, body = mailTestQueryGet(t, e, "/api/messages", url.Values{
		"folderRole": {"inbox"},
		"limit":      {"10"},
		"fallback":   {"true"},
	})
	mailTestWantStatus(t, "fallback unified partial", status, http.StatusOK, body)
	doc = mailTestJSON(t, "fallback unified partial", body)
	if doc["exhausted"] == true {
		t.Fatalf("unified partial failure must not mark the list exhausted")
	}
	errs, _ := doc["providerErrors"].([]any)
	if len(errs) != 1 {
		t.Fatalf("providerErrors = %#v", doc["providerErrors"])
	}
	errObj := mailTestObj(t, "provider error", errs[0])
	if errObj["mailboxId"] != "mb_reauth" || errObj["error"] != "reauthorization_required" {
		t.Fatalf("provider error entry = %#v", errObj)
	}
	ids := mailTestMessageIDs(t, body)
	joined := strings.Join(ids, ",")
	for _, want := range []string{c1, c2, domain.MessageID("mb_g", "p1"), domain.MessageID("mb_g", "p2")} {
		if !strings.Contains(joined, want) {
			t.Fatalf("unified ids %v missing %s", ids, want)
		}
	}
}

func formatNanoTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}
