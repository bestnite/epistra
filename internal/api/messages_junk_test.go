package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/domain"
	"mail/internal/mail/factory"
)

func TestMutationSupportedJunkCapability(t *testing.T) {
	caps := domain.CapabilitySet{Flags: true, Junk: false, Archive: true, Trash: true, Move: true, Labels: true}
	for _, op := range []string{"junk", "not_junk"} {
		if mutationSupported(caps, op) {
			t.Fatalf("mutationSupported(%s) = true without caps.Junk", op)
		}
	}
	if !mutationSupported(caps, "read") || !mutationSupported(caps, "flag") {
		t.Fatal("flag operations must not depend on caps.Junk")
	}
	caps.Junk = true
	caps.Flags = false
	for _, op := range []string{"junk", "not_junk"} {
		if !mutationSupported(caps, op) {
			t.Fatalf("mutationSupported(%s) = false with caps.Junk", op)
		}
	}
	if mutationSupported(caps, "read") || mutationSupported(caps, "flag") {
		t.Fatal("flag operations must still require caps.Flags")
	}
}

type recordedJunkRequest struct {
	Method string
	Path   string
	Body   string
}

func setMailTestOAuthAccessToken(t *testing.T, e *mailTestEnv, mailboxID string) {
	t.Helper()
	raw, err := json.Marshal(domain.OAuthSecret{AccessToken: "test-access-token", TokenType: "Bearer"})
	if err != nil {
		t.Fatalf("marshal oauth secret: %v", err)
	}
	sealed, err := e.core.Cipher.Seal(raw, "mailbox-credential:"+mailboxID)
	if err != nil {
		t.Fatalf("seal oauth secret: %v", err)
	}
	if err := e.core.Store.Mailboxes().PutCredential(e.ctx, &domain.MailboxCredential{
		MailboxID: mailboxID, Kind: "oauth", Ciphertext: sealed, UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
}

func mailTestMessageIDs(t *testing.T, body []byte) []string {
	t.Helper()
	doc := mailTestJSON(t, "messages list", body)
	raw, _ := doc["messages"].([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			if id, ok := m["id"].(string); ok {
				out = append(out, id)
			}
		}
	}
	return out
}

func TestMessagesMutateJunkAPI(t *testing.T) {
	e := newMailTestEnv(t)

	profile, err := e.rt.Bootstrap().Load()
	if err != nil || profile == nil {
		t.Fatalf("Load profile: profile=%v err=%v", profile, err)
	}
	if profile.OAuth == nil {
		profile.OAuth = map[string]bootstrap.OAuthClientConfig{}
	}
	for _, provider := range []string{"gmail", "graph"} {
		sealed, serr := e.core.Cipher.Seal([]byte(provider+"-client-secret"), "profile:oauth-client-secret:"+provider)
		if serr != nil {
			t.Fatalf("seal oauth client secret: %v", serr)
		}
		profile.OAuth[provider] = bootstrap.OAuthClientConfig{
			ClientID:           provider + "-client-id",
			ClientSecretCipher: sealed,
		}
	}
	if err := e.rt.Bootstrap().Save(profile); err != nil {
		t.Fatalf("Save profile: %v", err)
	}

	var mu sync.Mutex
	requests := map[string][]recordedJunkRequest{}
	record := func(r *http.Request, body string) {
		mu.Lock()
		defer mu.Unlock()
		requests[r.URL.Path] = append(requests[r.URL.Path], recordedJunkRequest{Method: r.Method, Path: r.URL.Path, Body: body})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/messages/fail/") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":500,"message":"provider failure","status":"INTERNAL"}}`))
			return
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/gmail/v1/users/me/messages/") &&
			strings.HasSuffix(r.URL.Path, "/modify") && r.Method == http.MethodPost:
			record(r, string(body))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"ok"}`))
		case r.URL.Path == "/gmail/v1/users/me/messages/batchModify" && r.Method == http.MethodPost:
			record(r, string(body))
			var batch struct {
				IDs []string `json:"ids"`
			}
			if err := json.Unmarshal(body, &batch); err != nil {
				t.Errorf("batchModify body: %v", err)
			}
			for _, id := range batch.IDs {
				if id == "fail" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"code":400,"message":"invalid message","status":"INVALID_ARGUMENT"}}`))
					return
				}
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/graph/v1.0/me/messages/") &&
			strings.HasSuffix(r.URL.Path, "/move") && r.Method == http.MethodPost:
			record(r, string(body))
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ok"}`))
		default:
			t.Errorf("unexpected provider request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	e.core.Factory = factory.New(factory.Deps{
		Store:        e.core.Store,
		Cipher:       e.core.Cipher,
		Bootstrap:    e.rt.Bootstrap(),
		HTTPClient:   srv.Client(),
		GmailBaseURL: srv.URL + "/gmail/v1",
		GraphBaseURL: srv.URL + "/graph/v1.0",
	})

	e.insertMailbox("mb_gjunk", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	e.insertMailbox("mb_rjunk", "graph", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	setMailTestOAuthAccessToken(t, e, "mb_gjunk")
	setMailTestOAuthAccessToken(t, e, "mb_rjunk")

	received := time.Now().UTC().Add(-time.Hour)
	g1 := e.addMessage("mb_gjunk", "g1", "Junk me", "Alice", "alice@example.com", "owner@example.com", nil, received, true, false)
	gfail := e.addMessage("mb_gjunk", "fail", "Provider failure", "Bob", "bob@example.com", "owner@example.com", nil, received, true, false)
	r1 := e.addMessage("mb_rjunk", "r1", "Graph junk", "Carol", "carol@example.com", "owner@example.com", nil, received, true, false)
	r2 := e.addMessage("mb_rjunk", "r2", "Graph not junk", "Dan", "dan@example.com", "owner@example.com", nil, received, true, false)

	// junk/not_junk are valid without folderId; a provider failure leaves the
	// cache row intact while a success deletes it immediately.
	status, _, body := e.do(http.MethodPost, "/api/messages/mutate",
		map[string]any{"ids": []string{g1, gfail}, "op": "junk"}, true, true)
	mailTestWantStatus(t, "mutate gmail junk", status, http.StatusOK, body)
	doc := mailTestJSON(t, "mutate gmail junk", body)
	results := doc["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("gmail junk results = %#v", doc)
	}
	ok0 := mailTestObj(t, "gmail junk ok", results[0])
	fail1 := mailTestObj(t, "gmail junk fail", results[1])
	if ok0["id"] != g1 || ok0["ok"] != true {
		t.Fatalf("gmail junk success result = %#v", ok0)
	}
	if fail1["id"] != gfail || fail1["ok"] != false || fail1["error"] == "" || fail1["error"] == "unsupported" || fail1["unsupported"] == true {
		t.Fatalf("gmail junk failure result = %#v", fail1)
	}
	if _, gerr := e.core.Store.Messages().GetMessage(e.ctx, g1); !errors.Is(gerr, domain.ErrNotFound) {
		t.Fatalf("junked message cache lookup error = %v, want ErrNotFound", gerr)
	}
	if _, gerr := e.core.Store.Messages().GetMessage(e.ctx, gfail); gerr != nil {
		t.Fatalf("failed junk message must remain cached: %v", gerr)
	}
	status, _, body = e.do(http.MethodGet, "/api/messages?mailboxId=mb_gjunk&folderRole=all", nil, true, false)
	mailTestWantStatus(t, "list after gmail junk", status, http.StatusOK, body)
	listed := strings.Join(mailTestMessageIDs(t, body), ",")
	if strings.Contains(listed, g1) || !strings.Contains(listed, gfail) {
		t.Fatalf("list after gmail junk = %q, want failed message only", listed)
	}

	mu.Lock()
	g1Reqs := append([]recordedJunkRequest(nil), requests["/gmail/v1/users/me/messages/g1/modify"]...)
	mu.Unlock()
	if len(g1Reqs) != 1 {
		t.Fatalf("gmail junk requests = %#v", g1Reqs)
	}
	var gmailBody struct {
		Add    []string `json:"addLabelIds"`
		Remove []string `json:"removeLabelIds"`
	}
	if err := json.Unmarshal([]byte(g1Reqs[0].Body), &gmailBody); err != nil {
		t.Fatalf("gmail junk body JSON: %v", err)
	}
	if strings.Join(gmailBody.Add, ",") != "SPAM" || strings.Join(gmailBody.Remove, ",") != "INBOX" {
		t.Fatalf("gmail junk body = %s, want add SPAM remove INBOX", g1Reqs[0].Body)
	}
	mu.Lock()
	batchReqs := append([]recordedJunkRequest(nil), requests["/gmail/v1/users/me/messages/batchModify"]...)
	mu.Unlock()
	if len(batchReqs) != 1 {
		t.Fatalf("gmail batchModify requests = %#v, want 1", batchReqs)
	}
	var gmailBatch struct {
		IDs    []string `json:"ids"`
		Add    []string `json:"addLabelIds"`
		Remove []string `json:"removeLabelIds"`
	}
	if err := json.Unmarshal([]byte(batchReqs[0].Body), &gmailBatch); err != nil {
		t.Fatalf("gmail batchModify body JSON: %v", err)
	}
	if strings.Join(gmailBatch.IDs, ",") != "g1,fail" {
		t.Fatalf("gmail batchModify ids = %v, want g1,fail", gmailBatch.IDs)
	}
	if strings.Join(gmailBatch.Add, ",") != "SPAM" || strings.Join(gmailBatch.Remove, ",") != "INBOX" {
		t.Fatalf("gmail batchModify body = %s, want add SPAM remove INBOX", batchReqs[0].Body)
	}

	status, _, body = e.do(http.MethodPost, "/api/messages/mutate",
		map[string]any{"ids": []string{r1}, "op": "junk"}, true, true)
	mailTestWantStatus(t, "mutate graph junk", status, http.StatusOK, body)
	doc = mailTestJSON(t, "mutate graph junk", body)
	if r := mailTestObj(t, "graph junk result", doc["results"].([]any)[0]); r["ok"] != true {
		t.Fatalf("graph junk result = %#v", r)
	}

	status, _, body = e.do(http.MethodPost, "/api/messages/mutate",
		map[string]any{"ids": []string{r2}, "op": "not_junk"}, true, true)
	mailTestWantStatus(t, "mutate graph not_junk", status, http.StatusOK, body)
	doc = mailTestJSON(t, "mutate graph not_junk", body)
	if r := mailTestObj(t, "graph not_junk result", doc["results"].([]any)[0]); r["ok"] != true {
		t.Fatalf("graph not_junk result = %#v", r)
	}
	for _, id := range []string{r1, r2} {
		if _, gerr := e.core.Store.Messages().GetMessage(e.ctx, id); !errors.Is(gerr, domain.ErrNotFound) {
			t.Fatalf("graph junked message cache lookup error = %v, want ErrNotFound", gerr)
		}
	}
	status, _, body = e.do(http.MethodGet, "/api/messages?mailboxId=mb_rjunk&folderRole=all", nil, true, false)
	mailTestWantStatus(t, "list after graph junk", status, http.StatusOK, body)
	if listed := mailTestMessageIDs(t, body); len(listed) != 0 {
		t.Fatalf("list after graph junk = %v, want empty", listed)
	}

	mu.Lock()
	r1Reqs := append([]recordedJunkRequest(nil), requests["/graph/v1.0/me/messages/r1/move"]...)
	r2Reqs := append([]recordedJunkRequest(nil), requests["/graph/v1.0/me/messages/r2/move"]...)
	mu.Unlock()
	if len(r1Reqs) != 1 || r1Reqs[0].Body != `{"destinationId":"junkemail"}` {
		t.Fatalf("graph junk requests = %#v", r1Reqs)
	}
	if len(r2Reqs) != 1 || r2Reqs[0].Body != `{"destinationId":"inbox"}` {
		t.Fatalf("graph not_junk requests = %#v", r2Reqs)
	}
}
