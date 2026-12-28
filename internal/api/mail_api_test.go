package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"mail/internal/app"
	"mail/internal/bootstrap"
	"mail/internal/domain"
)

type mailTestEnv struct {
	t        *testing.T
	ctx      context.Context
	rt       *app.Runtime
	core     *app.Core
	srv      *httptest.Server
	client   *http.Client
	token    string
	csrf     string
	password string
}

func newMailTestEnv(t *testing.T) *mailTestEnv {
	t.Helper()
	ctx := context.Background()
	out := &bytes.Buffer{}
	rt, err := app.NewRuntime(ctx, app.Options{
		ConfigDir: t.TempDir(),
		Version:   "test-version",
		Stdout:    out,
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	failed := true
	defer func() {
		if failed {
			_ = rt.Close()
		}
	}()
	m := regexp.MustCompile(`Mail setup code: (\S+) \(expires `).FindStringSubmatch(out.String())
	if len(m) != 2 {
		t.Fatalf("setup code missing from output: %q", out.String())
	}
	rawSetup, err := rt.LocalAuth().UnlockSetup(ctx, m[1], "127.0.0.1")
	if err != nil {
		t.Fatalf("UnlockSetup: %v", err)
	}
	setupSess, err := rt.LocalAuth().SetupSession(ctx, rawSetup)
	if err != nil {
		t.Fatalf("SetupSession: %v", err)
	}
	password := "correct-horse-battery"
	if err := rt.LocalAuth().SetSetupPassword(ctx, setupSess.ID, password); err != nil {
		t.Fatalf("SetSetupPassword: %v", err)
	}
	if _, err := rt.LocalAuth().SetSetupMasterKey(ctx, setupSess.ID, "generate", ""); err != nil {
		t.Fatalf("SetSetupMasterKey: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	dataDir := filepath.Join(t.TempDir(), "data")
	val, err := rt.SetupValidate(ctx, setupSess.ID, app.SetupValidateRequest{
		Listener:      bootstrap.ListenerConfig{Host: "127.0.0.1", Port: port},
		PublicBaseURL: "https://mail.example.test",
		DataDir:       dataDir,
		Database:      bootstrap.DBConfig{SQLitePath: filepath.Join(dataDir, "mail.db")},
	})
	if err != nil || val == nil || !val.OK {
		t.Fatalf("SetupValidate: val=%+v err=%v", val, err)
	}
	if err := rt.SetupActivate(ctx, setupSess.ID); err != nil {
		t.Fatalf("SetupActivate: %v", err)
	}
	rt.SetPaused(true)
	core, err := rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	sess, rawToken, err := core.Auth.Login(ctx, password, "127.0.0.1", "mail-api-test")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if err := core.Auth.Reauth(ctx, sess, password); err != nil {
		t.Fatalf("Reauth: %v", err)
	}
	srv := httptest.NewServer(NewServer(rt).Handler())
	failed = false
	t.Cleanup(func() {
		srv.Close()
		_ = rt.Close()
	})
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &mailTestEnv{
		t: t, ctx: ctx, rt: rt, core: core, srv: srv, client: client,
		token: rawToken, csrf: sess.CSRF, password: password,
	}
}

func (e *mailTestEnv) expireFresh(t *testing.T) {
	t.Helper()
	sess, err := e.core.Auth.Authenticate(e.ctx, e.token)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	sess.FreshUntil = time.Now().Add(-time.Minute)
	if err := e.core.Store.Sessions().UpdateSession(e.ctx, sess); err != nil {
		t.Fatalf("expire fresh auth: %v", err)
	}
}

func (e *mailTestEnv) do(method, target string, body any, withCookie, withCSRF bool) (int, http.Header, []byte) {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(e.ctx, method, e.srv.URL+target, reader)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if withCookie {
		req.Header.Set("Cookie", SessionCookieName+"="+e.token)
	}
	if withCSRF {
		req.Header.Set("X-CSRF-Token", e.csrf)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, target, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, resp.Header, data
}

func mailTestWantStatus(t *testing.T, label string, got, want int, body []byte) {
	t.Helper()
	if got != want {
		preview := string(body)
		if len(preview) > 800 {
			preview = preview[:800]
		}
		t.Fatalf("%s: status = %d, want %d; body=%s", label, got, want, preview)
	}
}

func mailTestJSON(t *testing.T, label string, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%s: invalid JSON %q: %v", label, string(body), err)
	}
	return out
}

func mailTestArray(t *testing.T, label string, body []byte) []any {
	t.Helper()
	var out []any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%s: invalid JSON array %q: %v", label, string(body), err)
	}
	return out
}

func mailTestObj(t *testing.T, label string, raw any) map[string]any {
	t.Helper()
	m, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("%s: not an object: %#v", label, raw)
	}
	return m
}

func mailTestFieldNames(t *testing.T, label string, doc map[string]any) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	errs, _ := doc["errors"].([]any)
	for _, raw := range errs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if field, ok := m["field"].(string); ok {
			out[field] = true
		}
	}
	return out
}

func (e *mailTestEnv) insertMailbox(id, provider string, state domain.MailboxState, cfg domain.ProviderConfig) *domain.Mailbox {
	e.t.Helper()
	if id == "" {
		id = domain.NewID("mb")
	}
	now := time.Now().UTC()
	mb := &domain.Mailbox{
		ID:          id,
		Name:        "Mailbox " + id,
		Provider:    domain.ProviderKind(provider),
		Email:       id + "@example.test",
		DisplayName: "Mailbox " + id,
		SortOrder:   0,
		Config:      cfg,
		State:       state,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := e.core.Store.Mailboxes().CreateMailbox(e.ctx, mb); err != nil {
		e.t.Fatalf("CreateMailbox: %v", err)
	}
	plain, _ := json.Marshal(domain.OAuthSecret{RefreshToken: "test-refresh"})
	sealed, err := e.core.Cipher.Seal(plain, "mailbox-credential:"+id)
	if err != nil {
		e.t.Fatalf("seal test credential: %v", err)
	}
	kind := "oauth"
	if provider == "imap" {
		kind = "imap_smtp"
	}
	if err := e.core.Store.Mailboxes().PutCredential(e.ctx, &domain.MailboxCredential{
		MailboxID: id, Kind: kind, Ciphertext: sealed, UpdatedAt: now,
	}); err != nil {
		e.t.Fatalf("PutCredential: %v", err)
	}
	return mb
}

func (e *mailTestEnv) addFolder(mailboxID, id, providerID, name string, role domain.FolderRole, countsKnown bool) {
	e.t.Helper()
	now := time.Now().UTC()
	existing, err := e.core.Store.Folders().ListFolders(e.ctx, mailboxID)
	if err != nil {
		e.t.Fatalf("ListFolders: %v", err)
	}
	existing = append(existing, domain.Folder{
		ID: id, MailboxID: mailboxID, ProviderID: providerID, Name: name, Role: role,
		CountsKnown: countsKnown, SortOrder: len(existing), UpdatedAt: now,
	})
	if err := e.core.Store.Folders().ReplaceFolders(e.ctx, mailboxID, existing); err != nil {
		e.t.Fatalf("ReplaceFolders: %v", err)
	}
}

func (e *mailTestEnv) addMessage(mailboxID, providerID, subject, fromName, fromAddr, toAddr string, folders []string, received time.Time, unread, flagged bool) string {
	e.t.Helper()
	id := domain.MessageID(mailboxID, providerID)
	meta := &domain.MessageMeta{
		ID:          id,
		MailboxID:   mailboxID,
		ProviderID:  providerID,
		FolderIDs:   folders,
		Subject:     subject,
		FromName:    fromName,
		FromAddress: fromAddr,
		To:          []domain.Address{{Name: "Owner", Email: toAddr}},
		Snippet:     "snippet " + subject,
		ReceivedAt:  received,
		DateHeader:  received,
		Unread:      unread,
		Flagged:     flagged,
		Size:        1234,
		CachedAt:    received,
	}
	if err := e.core.Store.Messages().UpsertMessage(e.ctx, meta); err != nil {
		e.t.Fatalf("UpsertMessage: %v", err)
	}
	return id
}

func mailTestQueryGet(t *testing.T, e *mailTestEnv, path string, q url.Values) (int, http.Header, []byte) {
	t.Helper()
	target := path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	return e.do(http.MethodGet, target, nil, true, false)
}

func TestMailAPIConnectionsAndOAuthFlows(t *testing.T) {
	e := newMailTestEnv(t)

	status, _, body := e.do(http.MethodGet, "/api/connections", nil, false, false)
	mailTestWantStatus(t, "connections no cookie", status, http.StatusUnauthorized, body)

	status, _, body = e.do(http.MethodGet, "/api/connections", nil, true, false)
	mailTestWantStatus(t, "connections get", status, http.StatusOK, body)
	doc := mailTestJSON(t, "connections get", body)
	providers := mailTestObj(t, "providers", doc["providers"])
	gmail := mailTestObj(t, "gmail view", providers["gmail"])
	if gmail["configured"] != false || gmail["hasSecret"] != false {
		t.Fatalf("initial gmail view = %#v", gmail)
	}
	if got := gmail["callbackUrl"]; got != "https://mail.example.test/api/oauth/callback/gmail" {
		t.Fatalf("gmail callbackUrl = %#v", got)
	}
	graph := mailTestObj(t, "graph view", providers["graph"])
	if graph["callbackUrl"] != "https://mail.example.test/api/oauth/callback/outlook" {
		t.Fatalf("graph callbackUrl = %#v", graph)
	}
	if mbs, ok := doc["mailboxes"].([]any); !ok || len(mbs) != 0 {
		t.Fatalf("connections mailboxes = %#v", doc["mailboxes"])
	}

	status, _, body = e.do(http.MethodPut, "/api/connections/gmail", map[string]any{"clientId": "cid", "clientSecret": "csecret-123"}, true, false)
	mailTestWantStatus(t, "put connection no csrf", status, http.StatusForbidden, body)

	status, _, body = e.do(http.MethodPut, "/api/connections/gmail", map[string]any{"clientId": "", "clientSecret": ""}, true, true)
	mailTestWantStatus(t, "put connection invalid", status, http.StatusUnprocessableEntity, body)
	fields := mailTestFieldNames(t, "put connection invalid", mailTestJSON(t, "put invalid", body))
	if !fields["clientId"] || !fields["clientSecret"] {
		t.Fatalf("put connection invalid fields = %#v", fields)
	}

	status, _, body = e.do(http.MethodPut, "/api/connections/gmail", map[string]any{"clientId": "cid", "clientSecret": "csecret-123"}, true, true)
	mailTestWantStatus(t, "put connection gmail", status, http.StatusOK, body)
	if strings.Contains(string(body), "csecret-123") {
		t.Fatalf("put connection response leaked client secret")
	}
	doc = mailTestJSON(t, "put connection gmail", body)
	if doc["provider"] != "gmail" || doc["configured"] != true ||
		doc["callbackUrl"] != "https://mail.example.test/api/oauth/callback/gmail" {
		t.Fatalf("put connection gmail response = %#v", doc)
	}

	status, _, body = e.do(http.MethodGet, "/api/connections", nil, true, false)
	mailTestWantStatus(t, "connections get after put", status, http.StatusOK, body)
	if strings.Contains(string(body), "csecret-123") {
		t.Fatalf("connections response leaked client secret")
	}
	doc = mailTestJSON(t, "connections after put", body)
	gmail = mailTestObj(t, "gmail after put", mailTestObj(t, "providers", doc["providers"])["gmail"])
	if gmail["configured"] != true || gmail["hasSecret"] != true || gmail["clientId"] != "cid" {
		t.Fatalf("gmail view after put = %#v", gmail)
	}

	status, _, body = e.do(http.MethodPost, "/api/connections/gmail/authorize", map[string]any{}, true, false)
	mailTestWantStatus(t, "authorize no csrf", status, http.StatusForbidden, body)
	status, _, body = e.do(http.MethodPost, "/api/connections/gmail/authorize", map[string]any{}, true, true)
	mailTestWantStatus(t, "authorize gmail", status, http.StatusOK, body)
	doc = mailTestJSON(t, "authorize gmail", body)
	authURL, _ := doc["authorizeUrl"].(string)
	if !strings.HasPrefix(authURL, "https://accounts.google.com/") || !strings.Contains(authURL, "code_challenge_method=S256") {
		t.Fatalf("authorize gmail url = %q", authURL)
	}
	status, _, body = e.do(http.MethodPost, "/api/connections/graph/authorize", map[string]any{}, true, true)
	mailTestWantStatus(t, "authorize unconfigured graph", status, http.StatusUnprocessableEntity, body)

	// OAuth callback redirects only to a fixed local settings route.
	status, hdr, body := e.do(http.MethodGet, "/api/oauth/callback/gmail", nil, false, false)
	mailTestWantStatus(t, "callback no session", status, http.StatusFound, body)
	if hdr.Get("Cache-Control") != "no-store" {
		t.Fatalf("callback Cache-Control = %q", hdr.Get("Cache-Control"))
	}
	loc, err := url.Parse(hdr.Get("Location"))
	if err != nil || loc.Path != "/settings/connections" {
		t.Fatalf("callback no session Location = %q err=%v", hdr.Get("Location"), err)
	}
	if loc.Query().Get("oauth") != "error" || loc.Query().Get("provider") != "gmail" || loc.Query().Get("reason") != "session" {
		t.Fatalf("callback no session query = %#v", loc.Query())
	}
	deniedQuery := url.Values{}
	deniedQuery.Set("error", " access_denied\x00 ")
	deniedQuery.Set("error_description", "User\x00 denied\r\nby\tadmin")
	deniedQuery.Set("state", "st")
	deniedQuery.Set("code", "cd")
	status, hdr, _ = mailTestQueryGet(t, e, "/api/oauth/callback/gmail", deniedQuery)
	mailTestWantStatus(t, "callback provider denied", status, http.StatusFound, nil)
	location := hdr.Get("Location")
	loc, err = url.Parse(location)
	if err != nil || loc.IsAbs() || loc.Host != "" || loc.Scheme != "" || loc.Path != "/settings/connections" {
		t.Fatalf("callback provider denied off-site or invalid Location = %q err=%v", location, err)
	}
	denied := loc.Query()
	if denied.Get("oauth") != "error" || denied.Get("provider") != "gmail" ||
		denied.Get("reason") != "provider_denied" || denied.Get("providerError") != "access_denied" ||
		denied.Get("providerDetail") != "User denied by admin" {
		t.Fatalf("callback provider denied query = %#v (Location = %q)", denied, location)
	}
	if strings.ContainsAny(location, "\x00\r\n\t") || mailHasControl(location) {
		t.Fatalf("callback provider denied Location contains control chars = %q", location)
	}
	longQuery := url.Values{}
	longQuery.Set("error", strings.Repeat("x", 150))
	longQuery.Set("error_description", strings.Repeat("é", 520))
	status, hdr, _ = mailTestQueryGet(t, e, "/api/oauth/callback/gmail", longQuery)
	mailTestWantStatus(t, "callback provider long error", status, http.StatusFound, nil)
	loc, err = url.Parse(hdr.Get("Location"))
	if err != nil || loc.IsAbs() || loc.Path != "/settings/connections" {
		t.Fatalf("callback provider long error Location = %q err=%v", hdr.Get("Location"), err)
	}
	longQ := loc.Query()
	if got := longQ.Get("providerError"); got != strings.Repeat("x", 100) {
		t.Fatalf("callback providerError len = %d, want 100", utf8.RuneCountInString(got))
	}
	if got := longQ.Get("providerDetail"); !utf8.ValidString(got) || got != strings.Repeat("é", 500) {
		t.Fatalf("callback providerDetail len = %d valid=%v", utf8.RuneCountInString(got), utf8.ValidString(got))
	}
	status, hdr, _ = e.do(http.MethodGet, "/api/oauth/callback/graph?state=bogus&code=bogus", nil, true, false)
	mailTestWantStatus(t, "callback invalid state", status, http.StatusFound, nil)
	loc, _ = url.Parse(hdr.Get("Location"))
	if loc.Query().Get("reason") != "invalid_state" || loc.Query().Get("provider") != "graph" {
		t.Fatalf("callback invalid state Location = %q", hdr.Get("Location"))
	}
	status, hdr, _ = e.do(http.MethodGet, "/api/oauth/callback/outlook?state=bogus&code=bogus", nil, true, false)
	mailTestWantStatus(t, "callback outlook invalid state", status, http.StatusFound, nil)
	loc, _ = url.Parse(hdr.Get("Location"))
	if loc.Query().Get("reason") != "invalid_state" || loc.Query().Get("provider") != "graph" {
		t.Fatalf("callback outlook invalid state Location = %q", hdr.Get("Location"))
	}
	status, hdr, _ = e.do(http.MethodGet, "/api/oauth/callback/other", nil, true, false)
	mailTestWantStatus(t, "callback unknown provider", status, http.StatusFound, nil)
	loc, _ = url.Parse(hdr.Get("Location"))
	if loc.Query().Get("provider") != "unknown" || loc.Query().Get("reason") != "invalid_provider" {
		t.Fatalf("callback unknown provider Location = %q", hdr.Get("Location"))
	}

	status, _, body = e.do(http.MethodDelete, "/api/connections/gmail", nil, true, false)
	mailTestWantStatus(t, "delete connection no csrf", status, http.StatusForbidden, body)
	status, _, body = e.do(http.MethodDelete, "/api/connections/gmail", nil, true, true)
	mailTestWantStatus(t, "delete connection", status, http.StatusOK, body)
	doc = mailTestJSON(t, "delete connection", body)
	if doc["ok"] != true {
		t.Fatalf("delete connection response = %#v", doc)
	}
	status, _, body = e.do(http.MethodGet, "/api/connections", nil, true, false)
	mailTestWantStatus(t, "connections after delete", status, http.StatusOK, body)
	doc = mailTestJSON(t, "connections after delete", body)
	gmail = mailTestObj(t, "gmail after delete", mailTestObj(t, "providers", doc["providers"])["gmail"])
	if gmail["configured"] != false || gmail["hasSecret"] != false || gmail["clientId"] != "" {
		t.Fatalf("gmail view after delete = %#v", gmail)
	}
	status, _, body = e.do(http.MethodPost, "/api/connections/gmail/authorize", map[string]any{}, true, true)
	mailTestWantStatus(t, "authorize after delete", status, http.StatusUnprocessableEntity, body)
}

func TestMailAPIMailboxViewsFoldersSyncPatchPauseResumeReconnect(t *testing.T) {
	e := newMailTestEnv(t)
	imapCfg := domain.ProviderConfig{
		IMAP:       &domain.IMAPConfig{Host: "imap.example.test", Port: 993, TLSMode: "tls", Username: "u", SentPolicy: "server"},
		SMTP:       &domain.SMTPConfig{Host: "smtp.example.test", Port: 465, TLSMode: "tls", Username: "u"},
		SentPolicy: "server",
	}
	imapMB := e.insertMailbox("mb_imap", "imap", domain.MailboxActive, imapCfg)
	gmailMB := e.insertMailbox("mb_gmail", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	e.insertMailbox("mb_graph", "graph", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	e.addFolder(imapMB.ID, "fld_imap_inbox", "INBOX", "Inbox", domain.FolderInbox, true)
	e.addFolder(imapMB.ID, "fld_imap_sent", "Sent", "Sent", domain.FolderSent, false)
	e.addFolder(gmailMB.ID, "fld_gmail_inbox", "INBOX", "Inbox", domain.FolderInbox, true)

	status, _, body := e.do(http.MethodGet, "/api/mailboxes", nil, false, false)
	mailTestWantStatus(t, "mailboxes no cookie", status, http.StatusUnauthorized, body)
	status, _, body = e.do(http.MethodGet, "/api/mailboxes", nil, true, false)
	mailTestWantStatus(t, "mailboxes list", status, http.StatusOK, body)
	list := mailTestArray(t, "mailboxes list", body)
	if len(list) != 3 {
		t.Fatalf("mailboxes list len = %d", len(list))
	}
	byID := map[string]map[string]any{}
	for _, raw := range list {
		item := mailTestObj(t, "mailbox item", raw)
		byID[item["id"].(string)] = item
	}
	imapView := byID["mb_imap"]
	if imapView == nil || imapView["hasCredential"] != true || imapView["possibleGap"] != false {
		t.Fatalf("imap mailbox view = %#v", imapView)
	}
	if folders, ok := imapView["folders"].([]any); !ok || len(folders) != 2 {
		t.Fatalf("imap view folders = %#v", imapView["folders"])
	}
	if _, ok := imapView["sync"].([]any); !ok {
		t.Fatalf("imap view sync = %#v", imapView["sync"])
	}

	status, _, body = e.do(http.MethodGet, "/api/mailboxes/mb_imap", nil, true, false)
	mailTestWantStatus(t, "mailbox get", status, http.StatusOK, body)
	if doc := mailTestJSON(t, "mailbox get", body); doc["id"] != "mb_imap" || doc["provider"] != "imap" {
		t.Fatalf("mailbox get = %#v", doc)
	}
	status, _, body = e.do(http.MethodGet, "/api/mailboxes/mb_missing", nil, true, false)
	mailTestWantStatus(t, "mailbox get missing", status, http.StatusNotFound, body)

	status, _, body = e.do(http.MethodGet, "/api/mailboxes/mb_imap/sync", nil, true, false)
	mailTestWantStatus(t, "mailbox sync", status, http.StatusOK, body)
	doc := mailTestJSON(t, "mailbox sync", body)
	if doc["mailboxId"] != "mb_imap" || doc["paused"] != true || doc["possibleGap"] != false {
		t.Fatalf("mailbox sync body = %#v", doc)
	}
	if states, ok := doc["states"].([]any); !ok || len(states) != 0 {
		t.Fatalf("mailbox sync states = %#v", doc["states"])
	}

	status, _, body = e.do(http.MethodGet, "/api/mailboxes/mb_imap/folders", nil, true, false)
	mailTestWantStatus(t, "mailbox folders", status, http.StatusOK, body)
	doc = mailTestJSON(t, "mailbox folders", body)
	if folders, ok := doc["folders"].([]any); !ok || len(folders) != 2 || doc["countsKnown"] != false {
		t.Fatalf("mailbox folders body = %#v", doc)
	}

	status, _, body = e.do(http.MethodPatch, "/api/mailboxes/mb_imap", map[string]any{
		"name":          "Renamed IMAP",
		"displayName":   "Renamed Display",
		"sortOrder":     7,
		"sentPolicy":    "append",
		"sentFolderId":  "Sent",
		"folderMapping": map[string]string{"inbox": "fld_imap_inbox", "sent": "Sent"},
	}, true, false)
	mailTestWantStatus(t, "mailbox patch no csrf", status, http.StatusForbidden, body)
	status, _, body = e.do(http.MethodPatch, "/api/mailboxes/mb_imap", map[string]any{
		"name":          "Renamed IMAP",
		"displayName":   "Renamed Display",
		"sortOrder":     7,
		"sentPolicy":    "append",
		"sentFolderId":  "Sent",
		"folderMapping": map[string]string{"inbox": "fld_imap_inbox", "sent": "Sent"},
	}, true, true)
	mailTestWantStatus(t, "mailbox patch imap", status, http.StatusOK, body)
	doc = mailTestJSON(t, "mailbox patch imap", body)
	if doc["name"] != "Renamed IMAP" || doc["displayName"] != "Renamed Display" || doc["sortOrder"] != float64(7) {
		t.Fatalf("patched mailbox identity = %#v", doc)
	}
	cfg := mailTestObj(t, "patched config", doc["config"])
	imapSection := mailTestObj(t, "patched imap config", cfg["imap"])
	if imapSection["sentPolicy"] != "append" || imapSection["sentFolderId"] != "Sent" {
		t.Fatalf("patched imap config = %#v", imapSection)
	}
	mapping := mailTestObj(t, "patched mapping", cfg["folderMapping"])
	if mapping["inbox"] != "INBOX" || mapping["sent"] != "Sent" {
		t.Fatalf("patched folderMapping = %#v", mapping)
	}

	status, _, body = e.do(http.MethodPatch, "/api/mailboxes/mb_imap", map[string]any{"sentPolicy": "provider"}, true, true)
	mailTestWantStatus(t, "mailbox patch imap bad policy", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "bad policy", mailTestJSON(t, "bad policy", body)); !fields["sentPolicy"] {
		t.Fatalf("bad policy fields = %#v", fields)
	}
	status, _, body = e.do(http.MethodPatch, "/api/mailboxes/mb_imap", map[string]any{"folderMapping": map[string]string{"spam": "Junk"}}, true, true)
	mailTestWantStatus(t, "mailbox patch bad mapping role", status, http.StatusUnprocessableEntity, body)
	status, _, body = e.do(http.MethodPatch, "/api/mailboxes/mb_gmail", map[string]any{"sentPolicy": "server"}, true, true)
	mailTestWantStatus(t, "mailbox patch oauth bad policy", status, http.StatusUnprocessableEntity, body)
	status, _, body = e.do(http.MethodPatch, "/api/mailboxes/mb_gmail", map[string]any{"folderMapping": map[string]string{"inbox": "INBOX"}}, true, true)
	mailTestWantStatus(t, "mailbox patch oauth mapping", status, http.StatusUnprocessableEntity, body)
	status, _, body = e.do(http.MethodPatch, "/api/mailboxes/mb_gmail", map[string]any{"name": "Gmail Renamed", "sentPolicy": "provider", "folderMapping": map[string]string{}}, true, true)
	mailTestWantStatus(t, "mailbox patch oauth", status, http.StatusOK, body)

	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_gmail/pause", nil, true, false)
	mailTestWantStatus(t, "pause no csrf", status, http.StatusForbidden, body)
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_gmail/pause", nil, true, true)
	mailTestWantStatus(t, "pause", status, http.StatusOK, body)
	if doc := mailTestJSON(t, "pause", body); doc["state"] != "paused" {
		t.Fatalf("pause state = %#v", doc)
	}
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_gmail/resume", nil, true, true)
	mailTestWantStatus(t, "resume", status, http.StatusOK, body)
	if doc := mailTestJSON(t, "resume", body); doc["state"] != "active" {
		t.Fatalf("resume state = %#v", doc)
	}
	gmailMB.State = domain.MailboxNeedsReauth
	gmailMB.UpdatedAt = time.Now().UTC()
	if err := e.core.Store.Mailboxes().UpdateMailbox(e.ctx, gmailMB); err != nil {
		t.Fatalf("UpdateMailbox needs_reauth: %v", err)
	}
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_gmail/resume", nil, true, true)
	mailTestWantStatus(t, "resume needs reauth", status, http.StatusConflict, body)
	if doc := mailTestJSON(t, "resume needs reauth", body); doc["title"] != "auth_required" {
		t.Fatalf("resume needs reauth body = %#v", doc)
	}

	// Reconnect: OAuth returns an authorize URL, IMAP reactivates.
	status, _, body = e.do(http.MethodPut, "/api/connections/gmail", map[string]any{"clientId": "cid", "clientSecret": "s3cr3t"}, true, true)
	mailTestWantStatus(t, "configure gmail for reconnect", status, http.StatusOK, body)
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_gmail/reconnect", nil, true, true)
	mailTestWantStatus(t, "reconnect gmail", status, http.StatusOK, body)
	doc = mailTestJSON(t, "reconnect gmail", body)
	if doc["ok"] != true {
		t.Fatalf("reconnect gmail ok = %#v", doc)
	}
	if u, _ := doc["authorizeUrl"].(string); !strings.HasPrefix(u, "https://accounts.google.com/") {
		t.Fatalf("reconnect gmail authorizeUrl = %#v", doc["authorizeUrl"])
	}
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_graph/reconnect", nil, true, true)
	mailTestWantStatus(t, "reconnect unconfigured graph", status, http.StatusUnprocessableEntity, body)

	imapMB.State = domain.MailboxError
	imapMB.LastError = "connection failed"
	imapMB.StatusMessage = "last failure"
	imapMB.UpdatedAt = time.Now().UTC()
	if err := e.core.Store.Mailboxes().UpdateMailbox(e.ctx, imapMB); err != nil {
		t.Fatalf("UpdateMailbox imap error: %v", err)
	}
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_imap/reconnect", nil, true, true)
	mailTestWantStatus(t, "reconnect imap", status, http.StatusOK, body)
	doc = mailTestJSON(t, "reconnect imap", body)
	if doc["ok"] != true || doc["state"] != "active" || doc["id"] != "mb_imap" {
		t.Fatalf("reconnect imap body = %#v", doc)
	}
	if _, exists := doc["lastError"]; exists {
		t.Fatalf("reconnect imap did not clear lastError: %#v", doc)
	}

	// Cache clearing removes cached messages, folders and sync state.
	e.addMessage("mb_imap", "clear1", "Clear me", "Alice", "alice@example.com", "owner@example.com",
		[]string{"fld_imap_inbox"}, time.Now().UTC(), true, false)
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_imap/clear-cache", nil, true, false)
	mailTestWantStatus(t, "clear cache no csrf", status, http.StatusForbidden, body)
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_imap/clear-cache", nil, true, true)
	mailTestWantStatus(t, "clear cache", status, http.StatusOK, body)
	if doc := mailTestJSON(t, "clear cache", body); doc["ok"] != true {
		t.Fatalf("clear cache body = %#v", doc)
	}
	clearedFolders, err := e.core.Store.Folders().ListFolders(e.ctx, "mb_imap")
	if err != nil || len(clearedFolders) != 0 {
		t.Fatalf("folders after clear cache = %#v err=%v", clearedFolders, err)
	}
	if _, err := e.core.Store.Messages().GetMessage(e.ctx, domain.MessageID("mb_imap", "clear1")); err == nil {
		t.Fatalf("message survived clear cache")
	}

	// Manual refresh is rejected while maintenance pauses background workers.
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_imap/refresh", nil, true, true)
	mailTestWantStatus(t, "refresh paused", status, http.StatusConflict, body)
	if doc := mailTestJSON(t, "refresh paused", body); doc["title"] != "workers_paused" {
		t.Fatalf("refresh paused body = %#v", doc)
	}
}

func validLocalMailboxBody() map[string]any {
	return map[string]any{
		"name":        "Probe Mailbox",
		"email":       "probe@example.test",
		"displayName": "Probe",
		"imap": map[string]any{
			"host": "127.0.0.1", "port": 1, "tlsMode": "tls",
			"username": "imap-user", "password": "super-secret-password",
		},
		"smtp": map[string]any{
			"host": "127.0.0.1", "port": 1, "tlsMode": "starttls",
			"username": "", "reuseImapCredentials": true,
		},
	}
}

func TestMailAPIMailboxProbesAndCreateHelper(t *testing.T) {
	e := newMailTestEnv(t)

	status, _, body := e.do(http.MethodPost, "/api/mailboxes/test", map[string]any{}, true, false)
	mailTestWantStatus(t, "mailboxes test no csrf", status, http.StatusForbidden, body)

	status, _, body = e.do(http.MethodPost, "/api/mailboxes/test", map[string]any{
		"imap": map[string]any{"host": "", "port": 0, "tlsMode": "plain", "username": "", "password": ""},
		"smtp": map[string]any{"host": "", "port": 70000, "tlsMode": "none", "username": "", "password": ""},
	}, true, true)
	mailTestWantStatus(t, "mailboxes test invalid", status, http.StatusUnprocessableEntity, body)
	fields := mailTestFieldNames(t, "mailboxes test invalid", mailTestJSON(t, "mailboxes test invalid", body))
	for _, want := range []string{"imap.host", "imap.port", "imap.tlsMode", "imap.username", "imap.password", "smtp.host", "smtp.port", "smtp.tlsMode", "smtp.username", "smtp.password"} {
		if !fields[want] {
			t.Fatalf("mailboxes test invalid missing field %q in %#v", want, fields)
		}
	}

	status, _, body = e.do(http.MethodPost, "/api/mailboxes/test", validLocalMailboxBody(), true, true)
	mailTestWantStatus(t, "mailboxes test unreachable", status, http.StatusOK, body)
	if strings.Contains(string(body), "super-secret-password") {
		t.Fatalf("mailboxes test response leaked password")
	}
	doc := mailTestJSON(t, "mailboxes test unreachable", body)
	imapRes := mailTestObj(t, "test imap", doc["imap"])
	smtpRes := mailTestObj(t, "test smtp", doc["smtp"])
	if imapRes["ok"] != false || smtpRes["ok"] != false {
		t.Fatalf("unreachable probe results = imap:%#v smtp:%#v", imapRes, smtpRes)
	}
	if s, _ := imapRes["error"].(string); s == "" {
		t.Fatalf("incoming test error missing: %#v", imapRes)
	}
	if s, _ := smtpRes["error"].(string); s == "" {
		t.Fatalf("outgoing test error missing: %#v", smtpRes)
	}
	badEmail := validLocalMailboxBody()
	badEmail["email"] = "not-an-email"
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/test", badEmail, true, true)
	mailTestWantStatus(t, "mailboxes test invalid email", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "mailboxes test invalid email", mailTestJSON(t, "bad email test", body)); !fields["email"] {
		t.Fatalf("mailboxes test invalid email fields = %#v", fields)
	}

	status, _, body = e.do(http.MethodPost, "/api/mailboxes", validLocalMailboxBody(), true, true)
	mailTestWantStatus(t, "mailbox create probe failure", status, http.StatusUnprocessableEntity, body)
	if strings.Contains(string(body), "super-secret-password") {
		t.Fatalf("mailbox create failure leaked password")
	}
	fields = mailTestFieldNames(t, "mailbox create probe failure", mailTestJSON(t, "create failure", body))
	if !fields["imap"] || !fields["smtp"] {
		t.Fatalf("mailbox create probe failure fields = %#v", fields)
	}
	mailboxes, err := e.core.Store.Mailboxes().ListMailboxes(e.ctx)
	if err != nil {
		t.Fatalf("ListMailboxes: %v", err)
	}
	if len(mailboxes) != 0 {
		t.Fatalf("failed probes still created a mailbox: %#v", mailboxes)
	}
	status, _, body = e.do(http.MethodPost, "/api/mailboxes", map[string]any{"email": "bad"}, true, true)
	mailTestWantStatus(t, "mailbox create validation", status, http.StatusUnprocessableEntity, body)
	fields = mailTestFieldNames(t, "mailbox create validation", mailTestJSON(t, "create validation", body))
	if !fields["email"] || !fields["imap"] || !fields["smtp"] {
		t.Fatalf("mailbox create validation fields = %#v", fields)
	}

	// The persistence step is exercised directly with successful probe results
	// because the probe TLS handshakes require real provider certificates.
	form, formFields := normalizeMailboxInput(&mailboxInputBody{
		Name: "Created IMAP", Email: "created@example.test", DisplayName: "Created",
		IMAP:       &mailboxImapInput{Host: "imap.example.test", Port: 993, TLSMode: "tls", Username: "imap-user", Password: "imap-secret"},
		SMTP:       &mailboxSmtpInput{Host: "smtp.example.test", Port: 587, TLSMode: "starttls", Username: "smtp-user", Password: "smtp-secret"},
		SentPolicy: "server",
	}, true)
	if len(formFields) > 0 {
		t.Fatalf("normalize valid form: %#v", formFields)
	}
	probes := probeResults{
		IMAP: imapProbeResult{OK: true, Folders: []probeFolder{{ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true}}},
		SMTP: smtpProbeResult{OK: true},
	}
	mb, err := createIMAPMailboxFromProbes(e.ctx, e.core, form, probes)
	if err != nil {
		t.Fatalf("createIMAPMailboxFromProbes: %v", err)
	}
	stored, err := e.core.Store.Mailboxes().GetMailbox(e.ctx, mb.ID)
	if err != nil {
		t.Fatalf("GetMailbox after create: %v", err)
	}
	if stored.State != domain.MailboxActive || stored.Provider != domain.ProviderIMAP || stored.Email != "created@example.test" {
		t.Fatalf("stored mailbox = %#v", stored)
	}
	cred, err := e.core.Store.Mailboxes().GetCredential(e.ctx, mb.ID)
	if err != nil {
		t.Fatalf("GetCredential after create: %v", err)
	}
	if cred.Kind != "imap_smtp" {
		t.Fatalf("credential kind = %q", cred.Kind)
	}
	plain, err := e.core.Cipher.Open(cred.Ciphertext, "mailbox-credential:"+mb.ID)
	if err != nil {
		t.Fatalf("credential AAD/cipher mismatch: %v", err)
	}
	var secret domain.IMAPSMTPSecret
	if err := json.Unmarshal(plain, &secret); err != nil {
		t.Fatalf("decode credential: %v", err)
	}
	if secret.IMAPPassword != "imap-secret" || secret.SMTPPassword != "smtp-secret" {
		t.Fatalf("stored secret mismatch")
	}
	folders, err := e.core.Store.Folders().ListFolders(e.ctx, mb.ID)
	if err != nil {
		t.Fatalf("ListFolders after create: %v", err)
	}
	if len(folders) != 1 || folders[0].ProviderID != "INBOX" {
		t.Fatalf("folders after create = %#v", folders)
	}
	if len(folders[0].ID) == 0 || !strings.HasPrefix(folders[0].ID, "fld_") {
		t.Fatalf("folder ID = %q", folders[0].ID)
	}
	view, err := buildMailboxView(e.ctx, e.core, stored)
	if err != nil {
		t.Fatalf("buildMailboxView: %v", err)
	}
	if !view.HasCredential || !view.InitialSync || len(view.Folders) != 1 {
		t.Fatalf("created mailbox view = %#v", view)
	}
}

func TestMailAPIMailboxDeleteBlockersAndCleanup(t *testing.T) {
	e := newMailTestEnv(t)
	e.insertMailbox("mb_keep", "imap", domain.MailboxActive, domain.ProviderConfig{
		IMAP: &domain.IMAPConfig{Host: "imap.example.test", Port: 993, TLSMode: "tls", Username: "u"},
	})
	imapCfg := domain.ProviderConfig{
		IMAP: &domain.IMAPConfig{Host: "imap.example.test", Port: 993, TLSMode: "tls", Username: "u"},
		SMTP: &domain.SMTPConfig{Host: "smtp.example.test", Port: 465, TLSMode: "tls", Username: "u"},
	}
	e.insertMailbox("mb_del", "imap", domain.MailboxActive, imapCfg)
	e.addFolder("mb_del", "fld_del_inbox", "INBOX", "Inbox", domain.FolderInbox, true)
	msgID := e.addMessage("mb_del", "p1", "To delete", "Alice", "alice@example.com", "owner@example.com",
		[]string{"fld_del_inbox"}, time.Now().UTC(), true, false)
	now := time.Now().UTC()
	if err := e.core.Store.Drafts().CreateDraft(e.ctx, &domain.Draft{
		ID: "dr_block", MailboxID: "mb_del", Version: 1, Mode: "rich", Subject: "Blocked draft",
		To: []domain.Address{}, Cc: []domain.Address{}, Bcc: []domain.Address{},
		Status: "draft", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if err := e.core.Store.Settings().Put(e.ctx, &domain.Setting{
		Scope: "mailbox", OwnerID: "mb_del", Key: "appearance.theme", Value: `"dark"`, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("Put setting: %v", err)
	}
	if err := e.core.Store.Rules().CreateRule(e.ctx, &domain.Rule{
		ID: "rule_del", Position: 0, Enabled: true, MailboxID: "mb_del",
		MatchFromAddresses: []string{"alice@example.com"}, Action: "mute",
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateRule: %v", err)
	}

	status, _, body := e.do(http.MethodDelete, "/api/mailboxes/mb_del", nil, true, false)
	mailTestWantStatus(t, "delete no csrf", status, http.StatusForbidden, body)
	status, _, body = e.do(http.MethodDelete, "/api/mailboxes/mb_del", nil, true, true)
	mailTestWantStatus(t, "delete blocked", status, http.StatusConflict, body)
	doc := mailTestJSON(t, "delete blocked", body)
	if doc["title"] != "mailbox_busy" || doc["draftCount"] != float64(1) || doc["unresolvedAttempts"] != float64(0) {
		t.Fatalf("delete blocked body = %#v", doc)
	}
	if _, err := e.core.Store.Mailboxes().GetMailbox(e.ctx, "mb_del"); err != nil {
		t.Fatalf("blocked delete removed mailbox: %v", err)
	}

	status, _, body = e.do(http.MethodDelete, "/api/mailboxes/mb_del?force=true&discard=true", nil, true, true)
	mailTestWantStatus(t, "delete forced", status, http.StatusOK, body)
	if doc := mailTestJSON(t, "delete forced", body); doc["ok"] != true {
		t.Fatalf("delete forced body = %#v", doc)
	}
	if _, err := e.core.Store.Mailboxes().GetMailbox(e.ctx, "mb_del"); err == nil {
		t.Fatalf("mailbox still exists after forced delete")
	}
	if _, err := e.core.Store.Mailboxes().GetCredential(e.ctx, "mb_del"); err == nil {
		t.Fatalf("credential still exists after delete")
	}
	if _, err := e.core.Store.Folders().GetFolder(e.ctx, "mb_del", "INBOX"); err == nil {
		t.Fatalf("folder still exists after delete")
	}
	if _, err := e.core.Store.Messages().GetMessage(e.ctx, msgID); err == nil {
		t.Fatalf("message still exists after delete")
	}
	if _, err := e.core.Store.Drafts().GetDraft(e.ctx, "dr_block"); err == nil {
		t.Fatalf("draft still exists after forced delete")
	}
	if _, err := e.core.Store.Settings().Get(e.ctx, "mailbox", "mb_del", "appearance.theme"); err == nil {
		t.Fatalf("mailbox setting still exists after delete")
	}
	if _, err := e.core.Store.Rules().GetRule(e.ctx, "rule_del"); err == nil {
		t.Fatalf("targeted rule still exists after delete")
	}
	if _, err := e.core.Store.Mailboxes().GetMailbox(e.ctx, "mb_keep"); err != nil {
		t.Fatalf("other mailbox was affected by delete: %v", err)
	}

	// Unresolved attempt blocks deletion too.
	e.insertMailbox("mb_attempt", "imap", domain.MailboxActive, imapCfg)
	if err := e.core.Store.Attempts().CreateAttempt(e.ctx, &domain.SendAttempt{
		ID: "att_pending", MailboxID: "mb_attempt", DraftID: "dr_x", DraftVersion: 1,
		IdempotencyKey: "idem-pending", Status: "pending", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateAttempt: %v", err)
	}
	status, _, body = e.do(http.MethodDelete, "/api/mailboxes/mb_attempt", nil, true, true)
	mailTestWantStatus(t, "delete unresolved", status, http.StatusConflict, body)
	doc = mailTestJSON(t, "delete unresolved", body)
	if doc["title"] != "mailbox_busy" || doc["unresolvedAttempts"] != float64(1) {
		t.Fatalf("delete unresolved body = %#v", doc)
	}
	status, _, body = e.do(http.MethodDelete, "/api/mailboxes/mb_attempt?force=true&discard=true", nil, true, true)
	mailTestWantStatus(t, "delete unresolved forced", status, http.StatusOK, body)
}

func TestMailAPIMessagesCacheSearchMutateRawAndProviders(t *testing.T) {
	e := newMailTestEnv(t)
	e.insertMailbox("mb_a", "imap", domain.MailboxActive, domain.ProviderConfig{})
	e.insertMailbox("mb_b", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	e.insertMailbox("mb_reauth", "gmail", domain.MailboxNeedsReauth, domain.ProviderConfig{SentPolicy: "provider"})
	e.addFolder("mb_a", "fld_a_inbox", "INBOX", "Inbox A", domain.FolderInbox, true)
	e.addFolder("mb_a", "fld_a_archive", "Archive", "Archive A", domain.FolderArchive, true)
	e.addFolder("mb_b", "fld_b_inbox", "INBOX", "Inbox B", domain.FolderInbox, true)
	e.addFolder("mb_reauth", "fld_r_inbox", "INBOX", "Inbox R", domain.FolderInbox, true)

	base := time.Date(2025, 3, 10, 12, 0, 0, 0, time.UTC)
	mA1 := e.addMessage("mb_a", "a1", "Invoice 42", "Alice", "alice@example.com", "owner@example.com",
		[]string{"fld_a_inbox"}, base.Add(3*time.Hour), true, true)
	mA2 := e.addMessage("mb_a", "a2", "Lunch plans", "Bob", "bob@example.org", "owner@example.com",
		[]string{"fld_a_inbox"}, base.Add(2*time.Hour), true, false)
	mA3 := e.addMessage("mb_a", "a3", "Invoice archived", "Alice", "alice@example.com", "owner@example.com",
		[]string{"fld_a_archive"}, base.Add(1*time.Hour), false, false)
	mB1 := e.addMessage("mb_b", "b1", "Invoice B", "Carol", "carol@example.net", "owner@example.com",
		[]string{"fld_b_inbox"}, base.Add(150*time.Minute), true, false)
	mR1 := e.addMessage("mb_reauth", "r1", "Needs reauth", "Dan", "dan@example.com", "owner@example.com",
		[]string{"fld_r_inbox"}, base.Add(90*time.Minute), true, false)

	status, _, body := e.do(http.MethodGet, "/api/messages", nil, false, false)
	mailTestWantStatus(t, "messages list no cookie", status, http.StatusUnauthorized, body)
	status, _, body = e.do(http.MethodGet, "/api/messages?folderId=fld_a_inbox", nil, true, false)
	mailTestWantStatus(t, "messages list folder without mailbox", status, http.StatusUnprocessableEntity, body)
	if fields := mailTestFieldNames(t, "folder without mailbox", mailTestJSON(t, "folder without mailbox", body)); !fields["folderId"] {
		t.Fatalf("folder without mailbox fields = %#v", fields)
	}
	status, _, body = e.do(http.MethodGet, "/api/messages?folderRole=inbox&filter=bogus", nil, true, false)
	mailTestWantStatus(t, "messages list bad filter", status, http.StatusUnprocessableEntity, body)

	status, _, body = mailTestQueryGet(t, e, "/api/messages", url.Values{"folderRole": {"inbox"}, "limit": {"2"}})
	mailTestWantStatus(t, "messages inbox page 1", status, http.StatusOK, body)
	doc := mailTestJSON(t, "messages inbox page 1", body)
	if doc["source"] != "cache" {
		t.Fatalf("messages source = %#v", doc["source"])
	}
	msgs := mailTestObj(t, "messages array", map[string]any{"m": doc["messages"]})["m"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages inbox page 1 len = %d", len(msgs))
	}
	first := mailTestObj(t, "first row", msgs[0])
	second := mailTestObj(t, "second row", msgs[1])
	if first["id"] != mA1 || first["mailboxName"] != "Mailbox mb_a" || first["mailboxEmail"] != "mb_a@example.test" {
		t.Fatalf("first inbox row = %#v", first)
	}
	if second["id"] != mB1 {
		t.Fatalf("second inbox row = %#v", second)
	}
	cursor := mailTestObj(t, "nextCursor", doc["nextCursor"])
	if cursor["beforeTime"] == "" || cursor["beforeId"] != mB1 {
		t.Fatalf("nextCursor = %#v", cursor)
	}
	status, _, body = mailTestQueryGet(t, e, "/api/messages", url.Values{
		"folderRole": {"inbox"}, "limit": {"2"},
		"beforeTime": {fmt.Sprint(cursor["beforeTime"])}, "beforeId": {mB1},
	})
	mailTestWantStatus(t, "messages inbox page 2", status, http.StatusOK, body)
	doc = mailTestJSON(t, "messages inbox page 2", body)
	msgs = doc["messages"].([]any)
	if len(msgs) != 2 || mailTestObj(t, "page2 row 1", msgs[0])["id"] != mA2 || mailTestObj(t, "page2 row 2", msgs[1])["id"] != mR1 {
		t.Fatalf("messages inbox page 2 = %#v", doc)
	}
	if _, exists := doc["nextCursor"]; exists {
		t.Fatalf("last page should not have nextCursor: %#v", doc)
	}

	status, _, body = mailTestQueryGet(t, e, "/api/messages", url.Values{"mailboxId": {"mb_a"}, "folderId": {"fld_a_inbox"}})
	mailTestWantStatus(t, "messages mailbox folder", status, http.StatusOK, body)
	doc = mailTestJSON(t, "messages mailbox folder", body)
	if got := doc["messages"].([]any); len(got) != 2 {
		t.Fatalf("mailbox folder messages = %d", len(got))
	}
	status, _, body = mailTestQueryGet(t, e, "/api/messages", url.Values{"mailboxId": {"mb_a"}, "folderRole": {"all"}})
	mailTestWantStatus(t, "messages mailbox all roles", status, http.StatusOK, body)
	doc = mailTestJSON(t, "messages mailbox all roles", body)
	if got := doc["messages"].([]any); len(got) != 3 {
		t.Fatalf("mailbox all roles messages = %d", len(got))
	}
	status, _, body = mailTestQueryGet(t, e, "/api/messages", url.Values{"folderRole": {"inbox"}, "filter": {"flagged"}})
	mailTestWantStatus(t, "messages flagged", status, http.StatusOK, body)
	doc = mailTestJSON(t, "messages flagged", body)
	if got := doc["messages"].([]any); len(got) != 1 || mailTestObj(t, "flagged row", got[0])["id"] != mA1 {
		t.Fatalf("flagged messages = %#v", doc)
	}
	status, _, body = mailTestQueryGet(t, e, "/api/messages", url.Values{"folderRole": {"inbox"}, "q": {"invoice"}})
	mailTestWantStatus(t, "messages q", status, http.StatusOK, body)
	doc = mailTestJSON(t, "messages q", body)
	if got := doc["messages"].([]any); len(got) != 2 {
		t.Fatalf("q invoice results = %#v", doc)
	}

	// Local metadata search.
	status, _, body = mailTestQueryGet(t, e, "/api/search/local", url.Values{"q": {"invoice"}})
	mailTestWantStatus(t, "search local q", status, http.StatusOK, body)
	doc = mailTestJSON(t, "search local q", body)
	if got := doc["messages"].([]any); len(got) != 3 {
		t.Fatalf("search local q results = %#v", doc)
	}
	status, _, body = mailTestQueryGet(t, e, "/api/search/local", url.Values{"mailboxId": {"mb_a"}, "from": {"alice@example.com"}})
	mailTestWantStatus(t, "search local from", status, http.StatusOK, body)
	doc = mailTestJSON(t, "search local from", body)
	if got := doc["messages"].([]any); len(got) != 2 {
		t.Fatalf("search local from results = %#v", doc)
	}
	status, _, body = mailTestQueryGet(t, e, "/api/search/local", url.Values{
		"subject": {"lunch"}, "since": {"2025-03-10"}, "before": {"2025-03-10"},
	})
	mailTestWantStatus(t, "search local date bounds", status, http.StatusOK, body)
	doc = mailTestJSON(t, "search local date bounds", body)
	if got := doc["messages"].([]any); len(got) != 1 || mailTestObj(t, "lunch row", got[0])["id"] != mA2 {
		t.Fatalf("search local date bounds = %#v", doc)
	}
	status, _, body = mailTestQueryGet(t, e, "/api/search/local", url.Values{"unread": {"true"}, "flagged": {"true"}})
	mailTestWantStatus(t, "search local flags", status, http.StatusOK, body)
	doc = mailTestJSON(t, "search local flags", body)
	if got := doc["messages"].([]any); len(got) != 1 || mailTestObj(t, "flag row", got[0])["id"] != mA1 {
		t.Fatalf("search local flags = %#v", doc)
	}
	status, _, body = mailTestQueryGet(t, e, "/api/search/local", url.Values{"since": {"not-a-date"}})
	mailTestWantStatus(t, "search local bad since", status, http.StatusUnprocessableEntity, body)
	status, _, body = mailTestQueryGet(t, e, "/api/search/local", url.Values{"q": {"invoice"}, "limit": {"1"}})
	mailTestWantStatus(t, "search local limit", status, http.StatusOK, body)
	doc = mailTestJSON(t, "search local limit", body)
	if got := doc["messages"].([]any); len(got) != 1 {
		t.Fatalf("search local limit len = %d", len(got))
	}
	if _, ok := doc["nextCursor"].(map[string]any); !ok {
		t.Fatalf("search local limit missing nextCursor: %#v", doc)
	}

	// Mutations: validation, CSRF, per-message isolation without network.
	status, _, body = e.do(http.MethodPost, "/api/messages/mutate", map[string]any{"ids": []string{mA1}, "op": "read"}, true, false)
	mailTestWantStatus(t, "mutate no csrf", status, http.StatusForbidden, body)
	status, _, body = e.do(http.MethodPost, "/api/messages/mutate", map[string]any{"ids": []string{}, "op": "read"}, true, true)
	mailTestWantStatus(t, "mutate empty ids", status, http.StatusUnprocessableEntity, body)
	status, _, body = e.do(http.MethodPost, "/api/messages/mutate", map[string]any{"ids": []string{mA1}, "op": "bogus"}, true, true)
	mailTestWantStatus(t, "mutate bad op", status, http.StatusUnprocessableEntity, body)
	status, _, body = e.do(http.MethodPost, "/api/messages/mutate", map[string]any{"ids": []string{mA1}, "op": "move"}, true, true)
	mailTestWantStatus(t, "mutate move no folder", status, http.StatusUnprocessableEntity, body)
	status, _, body = e.do(http.MethodPost, "/api/messages/mutate", map[string]any{"ids": []string{mR1, "not-a-message-id"}, "op": "read"}, true, true)
	mailTestWantStatus(t, "mutate per-message", status, http.StatusOK, body)
	doc = mailTestJSON(t, "mutate per-message", body)
	results := doc["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("mutate results = %#v", doc)
	}
	r0 := mailTestObj(t, "mutate r0", results[0])
	r1 := mailTestObj(t, "mutate r1", results[1])
	if r0["id"] != mR1 || r0["ok"] != false || r0["error"] != "reauthorization_required" {
		t.Fatalf("mutate reauth result = %#v", r0)
	}
	if r1["id"] != "not-a-message-id" || r1["ok"] != false || r1["error"] != "invalid_message_id" {
		t.Fatalf("mutate invalid id result = %#v", r1)
	}

	// Message detail and raw routes with no provider network.
	status, _, body = e.do(http.MethodGet, "/api/messages/"+mR1, nil, false, false)
	mailTestWantStatus(t, "message detail no cookie", status, http.StatusUnauthorized, body)
	status, _, body = e.do(http.MethodGet, "/api/messages/not-a-message-id", nil, true, false)
	mailTestWantStatus(t, "message detail bad id", status, http.StatusNotFound, body)
	status, _, body = e.do(http.MethodGet, "/api/messages/"+mR1+"?mode=bogus", nil, true, false)
	mailTestWantStatus(t, "message detail bad mode", status, http.StatusUnprocessableEntity, body)
	status, _, body = e.do(http.MethodGet, "/api/messages/"+mR1, nil, true, false)
	mailTestWantStatus(t, "message detail needs reauth", status, http.StatusConflict, body)
	doc = mailTestJSON(t, "message detail needs reauth", body)
	if doc["title"] != "reauthorization_required" {
		t.Fatalf("detail needs reauth body = %#v", doc)
	}

	status, hdr, body := e.do(http.MethodGet, "/api/messages/"+mR1+"/eml", nil, false, false)
	mailTestWantStatus(t, "eml no cookie", status, http.StatusUnauthorized, body)
	if ct := hdr.Get("Content-Type"); !strings.Contains(ct, "json") {
		t.Fatalf("eml error content type = %q", ct)
	}
	status, _, body = e.do(http.MethodGet, "/api/messages/not-a-message-id/eml", nil, true, false)
	mailTestWantStatus(t, "eml bad id", status, http.StatusNotFound, body)
	status, _, body = e.do(http.MethodGet, "/api/messages/"+mR1+"/eml", nil, true, false)
	mailTestWantStatus(t, "eml needs reauth", status, http.StatusConflict, body)
	status, _, body = e.do(http.MethodGet, "/api/messages/"+mR1+"/attachments/p1", nil, true, false)
	mailTestWantStatus(t, "attachment needs reauth", status, http.StatusConflict, body)
	status, _, body = e.do(http.MethodGet, "/api/messages/"+mR1+"/attachments/bad.part", nil, true, false)
	mailTestWantStatus(t, "attachment bad part", status, http.StatusUnprocessableEntity, body)
	if doc := mailTestJSON(t, "attachment bad part", body); doc["title"] != "invalid_part_id" {
		t.Fatalf("attachment bad part body = %#v", doc)
	}

	// Provider search validation and per-mailbox failure isolation.
	status, _, body = e.do(http.MethodPost, "/api/search/providers", map[string]any{}, true, false)
	mailTestWantStatus(t, "providers search no csrf", status, http.StatusForbidden, body)
	status, _, body = e.do(http.MethodPost, "/api/search/providers", map[string]any{"mailboxes": []any{}}, true, true)
	mailTestWantStatus(t, "providers search no mailboxes", status, http.StatusUnprocessableEntity, body)
	status, _, body = e.do(http.MethodPost, "/api/search/providers", map[string]any{
		"mailboxes": []map[string]any{{"mailboxId": "mb_reauth"}},
		"query":     map[string]any{"since": "bad-date"},
	}, true, true)
	mailTestWantStatus(t, "providers search bad since", status, http.StatusUnprocessableEntity, body)
	status, _, body = e.do(http.MethodPost, "/api/search/providers", map[string]any{
		"mailboxes": []map[string]any{{"mailboxId": "mb_reauth"}},
		"query":     map[string]any{"text": "hello"},
	}, true, true)
	mailTestWantStatus(t, "providers search reauth", status, http.StatusOK, body)
	doc = mailTestJSON(t, "providers search reauth", body)
	groups := doc["results"].([]any)
	if len(groups) != 1 {
		t.Fatalf("providers search groups = %#v", doc)
	}
	g0 := mailTestObj(t, "provider group 0", groups[0])
	if g0["status"] != "error" || g0["code"] != "reauthorization_required" || g0["mailboxId"] != "mb_reauth" {
		t.Fatalf("provider reauth group = %#v", g0)
	}
	if msgs, ok := g0["messages"].([]any); !ok || len(msgs) != 0 {
		t.Fatalf("provider reauth messages = %#v", g0["messages"])
	}
	status, _, body = e.do(http.MethodPost, "/api/search/providers", map[string]any{
		"mailboxes": []map[string]any{{"mailboxId": "mb_missing"}, {"mailboxId": "mb_reauth"}},
		"query":     map[string]any{"text": "hello"},
	}, true, true)
	mailTestWantStatus(t, "providers search isolated failures", status, http.StatusOK, body)
	doc = mailTestJSON(t, "providers search isolated failures", body)
	groups = doc["results"].([]any)
	if len(groups) != 2 {
		t.Fatalf("providers search isolated groups = %#v", doc)
	}
	if mailTestObj(t, "missing group", groups[0])["code"] != "not_found" {
		t.Fatalf("provider missing group = %#v", groups[0])
	}
	if mailTestObj(t, "reauth group", groups[1])["code"] != "reauthorization_required" {
		t.Fatalf("provider reauth group = %#v", groups[1])
	}
	many := make([]map[string]any, 0, 21)
	for i := 0; i < 21; i++ {
		many = append(many, map[string]any{"mailboxId": fmt.Sprintf("mb_%d", i)})
	}
	status, _, body = e.do(http.MethodPost, "/api/search/providers", map[string]any{"mailboxes": many}, true, true)
	mailTestWantStatus(t, "providers search too many", status, http.StatusUnprocessableEntity, body)
	_ = mA3
}

func TestMailboxBatchViewsMatchSingleReads(t *testing.T) {
	e := newMailTestEnv(t)
	now := time.Now().UTC()
	e.insertMailbox("mb_batch_a", "imap", domain.MailboxActive, domain.ProviderConfig{})
	e.insertMailbox("mb_batch_b", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	e.insertMailbox("mb_batch_c", "imap", domain.MailboxActive, domain.ProviderConfig{})
	e.addFolder("mb_batch_a", "fld_batch_a1", "INBOX", "Inbox", domain.FolderInbox, true)
	e.addFolder("mb_batch_a", "fld_batch_a2", "Sent", "Sent", domain.FolderSent, false)
	e.addFolder("mb_batch_b", "fld_batch_b1", "INBOX", "Inbox", domain.FolderInbox, true)
	// Replace one credential with bytes the cipher cannot open: mailbox list
	// views only need credential existence.
	if err := e.core.Store.Mailboxes().PutCredential(e.ctx, &domain.MailboxCredential{
		MailboxID: "mb_batch_b", Kind: "oauth", Ciphertext: "not-decryptable", UpdatedAt: now,
	}); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	for _, st := range []domain.SyncState{
		{MailboxID: "mb_batch_a", Scope: "inbox", FolderID: "INBOX", BaselineDone: true, LastSuccessAt: now, PossibleGap: true, GapNote: "gap", UpdatedAt: now},
		{MailboxID: "mb_batch_a", Scope: "folder", FolderID: "Sent", UpdatedAt: now},
		{MailboxID: "mb_batch_b", Scope: "folder", FolderID: "INBOX", LastError: "warn", UpdatedAt: now},
	} {
		st := st
		if err := e.core.Store.SyncStates().PutSyncState(e.ctx, &st); err != nil {
			t.Fatalf("PutSyncState: %v", err)
		}
	}

	mailboxes, err := e.core.Store.Mailboxes().ListMailboxes(e.ctx)
	if err != nil {
		t.Fatalf("ListMailboxes: %v", err)
	}
	bulk, err := buildMailboxViews(e.ctx, e.core, mailboxes)
	if err != nil {
		t.Fatalf("buildMailboxViews: %v", err)
	}
	if len(bulk) != len(mailboxes) {
		t.Fatalf("bulk views = %d, want %d", len(bulk), len(mailboxes))
	}
	for i := range mailboxes {
		single, err := buildMailboxView(e.ctx, e.core, &mailboxes[i])
		if err != nil {
			t.Fatalf("buildMailboxView(%s): %v", mailboxes[i].ID, err)
		}
		gotJSON, _ := json.Marshal(bulk[i])
		wantJSON, _ := json.Marshal(single)
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("bulk view %s = %s, want %s", mailboxes[i].ID, gotJSON, wantJSON)
		}
	}
	if !bulk[0].HasCredential || len(bulk[0].Folders) != 2 || len(bulk[0].Sync) != 2 || !bulk[0].PossibleGap {
		t.Fatalf("bulk mb_batch_a = %+v", bulk[0])
	}
	if len(bulk[2].Folders) != 0 || bulk[2].Folders == nil {
		t.Fatalf("bulk mb_batch_c folders = %#v", bulk[2].Folders)
	}
	empty, err := buildMailboxViews(e.ctx, e.core, nil)
	if err != nil || len(empty) != 0 || empty == nil {
		t.Fatalf("buildMailboxViews(nil) = %#v, err=%v", empty, err)
	}
}
