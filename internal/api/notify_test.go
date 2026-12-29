package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"mail/internal/app"
	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/notifications"
	"mail/internal/settings"
	"mail/internal/store"
)

const notifyTestPassword = "correct horse battery staple"

type notifyTestFixture struct {
	t        *testing.T
	ctx      context.Context
	rt       *app.Runtime
	core     *app.Core
	httpSrv  *httptest.Server
	password string
	mailbox  *domain.Mailbox
	token    string
	csrf     string
	session  *domain.Session
}

func newNotifyTestFixture(t *testing.T) *notifyTestFixture {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	dbPath := filepath.Join(tmp, "mail.db")
	const installationID = "inst_notify_test"

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	passwordHash, err := crypto.HashPassword(notifyTestPassword)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	bs := bootstrap.NewStore(cfgDir)
	if err := bs.SaveMasterKey(key); err != nil {
		t.Fatalf("save master key: %v", err)
	}
	st, err := store.OpenSQLite(ctx, dbPath, 2)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		_ = st.Close()
		t.Fatalf("migrate: %v", err)
	}
	if err := st.Meta().Set(ctx, "installation_id", installationID); err != nil {
		_ = st.Close()
		t.Fatalf("set installation id: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close seed store: %v", err)
	}
	profile := &bootstrap.Profile{
		Version:        1,
		InstallationID: installationID,
		SetupComplete:  true,
		SetupDisabled:  true,
		InitializedAt:  time.Now().UTC(),
		Listener:       bootstrap.ListenerConfig{Host: "127.0.0.1", Port: 18080},
		PublicBaseURL:  "https://mail.example.test",
		DataDir:        dataDir,
		Database:       bootstrap.DBConfig{SQLitePath: dbPath},
		PasswordHash:   passwordHash,
		RecoveryHash:   "test-recovery-hash",
	}
	if err := bs.Save(profile); err != nil {
		t.Fatalf("save profile: %v", err)
	}
	rt, err := app.NewRuntime(ctx, app.Options{
		ConfigDir: cfgDir,
		Timeout:   5 * time.Second,
		Stdout:    io.Discard,
	})
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if !rt.Ready() {
		t.Fatalf("runtime not ready: initError=%q", rt.InitError())
	}
	rt.SetPaused(true)
	core, err := rt.Core()
	if err != nil {
		t.Fatalf("runtime core: %v", err)
	}
	now := time.Now().UTC()
	mb := &domain.Mailbox{
		ID:          "mb_notify_main",
		Name:        "Personal",
		Provider:    domain.ProviderGmail,
		Email:       "owner@example.test",
		DisplayName: "Owner",
		State:       domain.MailboxActive,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := core.Store.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("create mailbox: %v", err)
	}
	httpSrv := httptest.NewTLSServer(NewServer(rt).Handler())
	t.Cleanup(httpSrv.Close)

	f := &notifyTestFixture{
		t:        t,
		ctx:      ctx,
		rt:       rt,
		core:     core,
		httpSrv:  httpSrv,
		password: notifyTestPassword,
		mailbox:  mb,
	}
	f.loginAgain(t)
	return f
}

func (f *notifyTestFixture) loginAgain(t *testing.T) {
	t.Helper()
	sess, raw, err := f.core.Auth.Login(f.ctx, f.password, "127.0.0.1", "notify-test")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	f.session = sess
	f.token = raw
	f.csrf = sess.CSRF
}

func (f *notifyTestFixture) makeFresh(t *testing.T) {
	t.Helper()
	if err := f.core.Auth.Reauth(f.ctx, f.session, f.password); err != nil {
		t.Fatalf("reauth: %v", err)
	}
}

func (f *notifyTestFixture) request(client *http.Client, method, target, token, csrf string, body any) (int, http.Header, []byte) {
	f.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			f.t.Fatalf("%s %s marshal: %v", method, target, err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, f.httpSrv.URL+target, reader)
	if err != nil {
		f.t.Fatalf("%s %s request: %v", method, target, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Cookie", SessionCookieName+"="+token)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if client == nil {
		client = f.httpSrv.Client()
	}
	resp, err := client.Do(req)
	if err != nil {
		f.t.Fatalf("%s %s: %v", method, target, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatalf("%s %s read response: %v", method, target, err)
	}
	return resp.StatusCode, resp.Header, data
}

func (f *notifyTestFixture) get(path string) (int, http.Header, []byte) {
	return f.request(f.httpSrv.Client(), http.MethodGet, path, f.token, "", nil)
}

func (f *notifyTestFixture) mutate(method, path string, body any) (int, http.Header, []byte) {
	return f.request(f.httpSrv.Client(), method, path, f.token, f.csrf, body)
}

func (f *notifyTestFixture) mutateNoCSRF(method, path string, body any) (int, http.Header, []byte) {
	return f.request(f.httpSrv.Client(), method, path, f.token, "", body)
}

func (f *notifyTestFixture) anon(method, path string, body any) (int, http.Header, []byte) {
	return f.request(f.httpSrv.Client(), method, path, "", "", body)
}

func (f *notifyTestFixture) noRedirectClient() *http.Client {
	c := *f.httpSrv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &c
}

func (f *notifyTestFixture) allowEndpoint(service, rawURL string) {
	f.t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		f.t.Fatalf("parse endpoint URL %q: %v", rawURL, err)
	}
	port := 443
	if p := u.Port(); p != "" {
		port, err = strconv.Atoi(p)
		if err != nil {
			f.t.Fatalf("parse endpoint port: %v", err)
		}
	}
	_, err = f.rt.Bootstrap().Update(func(p *bootstrap.Profile) error {
		p.PrivateAllowlist = append(p.PrivateAllowlist, bootstrap.AllowEntry{
			Service: service, Host: u.Hostname(), Port: port,
		})
		return nil
	})
	if err != nil {
		f.t.Fatalf("update allowlist: %v", err)
	}
}

func (f *notifyTestFixture) addDestination(d *domain.Destination) *domain.Destination {
	f.t.Helper()
	if d.ID == "" {
		d.ID = domain.NewID("dst")
	}
	if d.PrivacyMax == "" {
		d.PrivacyMax = notifications.PrivacySubject
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now().UTC()
	}
	if d.UpdatedAt.IsZero() {
		d.UpdatedAt = d.CreatedAt
	}
	if d.Fingerprint == "" {
		d.Fingerprint = notifications.Fingerprint(d)
	}
	if err := f.core.Store.Destinations().CreateDestination(f.ctx, d); err != nil {
		f.t.Fatalf("create destination %q: %v", d.ID, err)
	}
	return d
}

func (f *notifyTestFixture) addRule(r *domain.Rule) *domain.Rule {
	f.t.Helper()
	if r.ID == "" {
		r.ID = domain.NewID("rule")
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	if r.UpdatedAt.IsZero() {
		r.UpdatedAt = r.CreatedAt
	}
	if err := f.core.Store.Rules().CreateRule(f.ctx, r); err != nil {
		f.t.Fatalf("create rule %q: %v", r.ID, err)
	}
	return r
}

func (f *notifyTestFixture) setGlobalSettings(values map[string]any) {
	f.t.Helper()
	raw := make(map[string]json.RawMessage, len(values))
	for key, value := range values {
		b, err := json.Marshal(value)
		if err != nil {
			f.t.Fatalf("marshal setting %s: %v", key, err)
		}
		raw[key] = b
	}
	if err := f.core.Settings.Set(f.ctx, settings.ScopeGlobal, "global", raw); err != nil {
		f.t.Fatalf("set global settings: %v", err)
	}
}

func notifyTestTLSServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	ts.Config.ErrorLog = log.New(io.Discard, "", 0)
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts
}

func notifyTestDecode(t *testing.T, label string, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%s: invalid JSON %q: %v", label, string(body), err)
	}
	return out
}

func notifyTestExpect(t *testing.T, label string, got, want int, body []byte) {
	t.Helper()
	if got != want {
		preview := string(body)
		if len(preview) > 900 {
			preview = preview[:900]
		}
		t.Fatalf("%s: status = %d, want %d; body=%s", label, got, want, preview)
	}
}

func notifyTestStr(t *testing.T, label string, doc map[string]any, key string) string {
	t.Helper()
	v, ok := doc[key].(string)
	if !ok {
		t.Fatalf("%s: %q is not a string: %#v", label, key, doc[key])
	}
	return v
}

func notifyTestBool(t *testing.T, label string, doc map[string]any, key string) bool {
	t.Helper()
	v, ok := doc[key].(bool)
	if !ok {
		t.Fatalf("%s: %q is not a bool: %#v", label, key, doc[key])
	}
	return v
}

func notifyTestNum(t *testing.T, label string, doc map[string]any, key string) int {
	t.Helper()
	v, ok := doc[key].(float64)
	if !ok {
		t.Fatalf("%s: %q is not a number: %#v", label, key, doc[key])
	}
	return int(v)
}

func notifyTestMap(t *testing.T, label string, doc map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := doc[key].(map[string]any)
	if !ok {
		t.Fatalf("%s: %q is not an object: %#v", label, key, doc[key])
	}
	return v
}

func notifyTestArray(t *testing.T, label string, doc map[string]any, key string) []any {
	t.Helper()
	v, ok := doc[key].([]any)
	if !ok {
		t.Fatalf("%s: %q is not an array: %#v", label, key, doc[key])
	}
	return v
}

func notifyTestFieldErrors(t *testing.T, label string, body []byte) map[string]string {
	t.Helper()
	doc := notifyTestDecode(t, label, body)
	raw, _ := doc["errors"].([]any)
	out := map[string]string{}
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		field, _ := m["field"].(string)
		msg, _ := m["message"].(string)
		if field != "" {
			if _, exists := out[field]; !exists {
				out[field] = msg
			}
		}
	}
	return out
}

func notifyTestErrorCode(t *testing.T, label string, body []byte) string {
	t.Helper()
	doc := notifyTestDecode(t, label, body)
	if code, _ := doc["code"].(string); code != "" {
		return code
	}
	title, _ := doc["title"].(string)
	return title
}

func notifyTestStringSlice(t *testing.T, label string, value any) []string {
	t.Helper()
	raw, ok := value.([]any)
	if !ok {
		t.Fatalf("%s: value is not an array: %#v", label, value)
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("%s: array item is not a string: %#v", label, item)
		}
		out = append(out, s)
	}
	return out
}

func TestNotifyDestinationsAPI(t *testing.T) {
	f := newNotifyTestFixture(t)
	target := notifyTestTLSServer(t)
	f.allowEndpoint(notifications.KindWebhook, target.URL)
	f.allowEndpoint(notifications.KindNtfy, target.URL)
	targetHost, err := url.Parse(target.URL)
	if err != nil {
		t.Fatalf("parse target URL: %v", err)
	}

	// Authentication and CSRF gates.
	status, _, body := f.anon(http.MethodGet, "/api/notifications/destinations", nil)
	notifyTestExpect(t, "list unauth", status, http.StatusUnauthorized, body)
	status, _, body = f.get("/api/notifications/destinations")
	notifyTestExpect(t, "list empty", status, http.StatusOK, body)
	if list := notifyTestArray(t, "list empty", notifyTestDecode(t, "list empty", body), "destinations"); len(list) != 0 {
		t.Fatalf("initial destinations = %#v", list)
	}
	status, _, body = f.mutateNoCSRF(http.MethodPost, "/api/notifications/destinations", map[string]any{
		"name": "No CSRF", "kind": "ntfy", "enabled": true, "privacyMax": "generic", "endpoint": target.URL, "topic": "x",
	})
	notifyTestExpect(t, "create no csrf", status, http.StatusForbidden, body)
	if code := notifyTestErrorCode(t, "create no csrf", body); code != "csrf_invalid" {
		t.Fatalf("create no csrf code = %q", code)
	}

	// Creating an ntfy destination without a secret works on a non-fresh
	// session; no secret values are ever echoed.
	ntfyBody := map[string]any{
		"name": "Phone", "kind": "ntfy", "enabled": true, "privacyMax": "mailbox",
		"endpoint": target.URL, "topic": "alerts", "priority": 4,
		"titleFormat": "{mailbox_label}", "clickLink": true,
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations", ntfyBody)
	notifyTestExpect(t, "create ntfy", status, http.StatusOK, body)
	ntfyDoc := notifyTestDecode(t, "create ntfy", body)
	ntfyID := notifyTestStr(t, "create ntfy", ntfyDoc, "id")
	if !strings.HasPrefix(ntfyID, "dst_") || notifyTestStr(t, "create ntfy", ntfyDoc, "kind") != "ntfy" ||
		!notifyTestBool(t, "create ntfy", ntfyDoc, "enabled") || notifyTestBool(t, "create ntfy", ntfyDoc, "hasToken") ||
		notifyTestBool(t, "create ntfy", ntfyDoc, "hasSecret") {
		t.Fatalf("ntfy view = %#v", ntfyDoc)
	}
	if strings.Contains(string(body), target.URL) || strings.Contains(string(body), "endpoint\"") {
		t.Fatalf("create ntfy response leaked endpoint: %s", body)
	}
	if notifyTestStr(t, "create ntfy", ntfyDoc, "endpointHost") != targetHost.Host ||
		notifyTestStr(t, "create ntfy", ntfyDoc, "topic") != "alerts" ||
		notifyTestNum(t, "create ntfy", ntfyDoc, "priority") != 4 ||
		notifyTestStr(t, "create ntfy", ntfyDoc, "titleFormat") != "{mailbox_label}" ||
		!notifyTestBool(t, "create ntfy", ntfyDoc, "clickLink") {
		t.Fatalf("ntfy fields = %#v", ntfyDoc)
	}
	notices := notifyTestStringSlice(t, "create ntfy notices", ntfyDoc["notices"])
	if len(notices) != 1 || notices[0] != notifications.NoticeNtfyTopicNotAccessControl {
		t.Fatalf("ntfy notices = %#v", notices)
	}
	for _, forbidden := range []string{"secretCiphertext", "ciphertext", `"token"`, `"secret"`, `"header"`} {
		if strings.Contains(string(body), forbidden) {
			t.Fatalf("create ntfy response contains forbidden %q: %s", forbidden, body)
		}
	}

	// Setting a webhook secret requires fresh authentication.
	webhookBody := map[string]any{
		"name": "Hook", "kind": "webhook", "enabled": true, "privacyMax": "sender",
		"endpoint": target.URL + "/hook", "secret": "whsec_initial", "header": "X-Hook-Auth",
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations", webhookBody)
	notifyTestExpect(t, "create webhook secret stale", status, http.StatusForbidden, body)
	if code := notifyTestErrorCode(t, "create webhook secret stale", body); code != "reauth_required" {
		t.Fatalf("stale fresh code = %q", code)
	}
	if strings.Contains(string(body), "whsec_initial") || strings.Contains(string(body), "X-Hook-Auth") {
		t.Fatalf("fresh-auth error leaked secret input: %s", body)
	}
	f.makeFresh(t)
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations", webhookBody)
	notifyTestExpect(t, "create webhook fresh", status, http.StatusOK, body)
	hookDoc := notifyTestDecode(t, "create webhook fresh", body)
	hookID := notifyTestStr(t, "create webhook fresh", hookDoc, "id")
	if !notifyTestBool(t, "create webhook fresh", hookDoc, "hasSecret") || !notifyTestBool(t, "create webhook fresh", hookDoc, "hasToken") {
		t.Fatalf("webhook secret flags = %#v", hookDoc)
	}
	if strings.Contains(string(body), "whsec_initial") || strings.Contains(string(body), "X-Hook-Auth") ||
		strings.Contains(string(body), "secretCiphertext") {
		t.Fatalf("webhook response leaked secret material: %s", body)
	}
	stored, err := f.core.Store.Destinations().GetDestination(f.ctx, hookID)
	if err != nil {
		t.Fatalf("load stored webhook: %v", err)
	}
	if stored.SecretCiphertext == "" {
		t.Fatal("stored webhook secret ciphertext is empty")
	}
	plain, err := f.core.Cipher.Open(stored.SecretCiphertext, notifications.SecretAAD(hookID))
	if err != nil {
		t.Fatalf("decrypt stored webhook secret: %v", err)
	}
	var storedSec domain.DestinationSecret
	if err := json.Unmarshal(plain, &storedSec); err != nil {
		t.Fatalf("decode stored webhook secret: %v", err)
	}
	if storedSec.Token != "whsec_initial" || storedSec.Header != "X-Hook-Auth" {
		t.Fatalf("stored webhook secret = %#v", storedSec)
	}

	// Validation errors map to field names and reject unsafe targets.
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations", map[string]any{
		"name": "", "kind": "smtp", "enabled": true, "privacyMax": "bogus",
	})
	notifyTestExpect(t, "create invalid basics", status, http.StatusUnprocessableEntity, body)
	fields := notifyTestFieldErrors(t, "create invalid basics", body)
	for _, field := range []string{"name", "kind", "privacyMax"} {
		if _, ok := fields[field]; !ok {
			t.Fatalf("create invalid basics missing field %q: %#v", field, fields)
		}
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations", map[string]any{
		"name": "Bad target", "kind": "webhook", "enabled": true, "privacyMax": "generic",
		"endpoint": "https://127.0.0.1:9/hook",
	})
	notifyTestExpect(t, "create blocked endpoint", status, http.StatusUnprocessableEntity, body)
	fields = notifyTestFieldErrors(t, "create blocked endpoint", body)
	if _, ok := fields["endpoint"]; !ok {
		t.Fatalf("blocked endpoint errors = %#v", fields)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations", map[string]any{
		"name": "Bad ntfy", "kind": "ntfy", "enabled": true, "privacyMax": "generic",
		"endpoint": target.URL, "topic": "bad topic", "priority": 9, "titleFormat": "{body}",
	})
	notifyTestExpect(t, "create invalid ntfy fields", status, http.StatusUnprocessableEntity, body)
	fields = notifyTestFieldErrors(t, "create invalid ntfy fields", body)
	for _, field := range []string{"topic", "priority", "titleFormat"} {
		if _, ok := fields[field]; !ok {
			t.Fatalf("invalid ntfy missing field %q: %#v", field, fields)
		}
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations", map[string]any{
		"name": "Reserved header", "kind": "webhook", "enabled": true, "privacyMax": "generic",
		"endpoint": target.URL + "/hook", "secret": "s", "header": "Authorization",
	})
	notifyTestExpect(t, "create reserved header", status, http.StatusUnprocessableEntity, body)
	if fields = notifyTestFieldErrors(t, "create reserved header", body); fields["header"] == "" {
		t.Fatalf("reserved header errors = %#v", fields)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations", map[string]any{
		"name": "Header only", "kind": "webhook", "enabled": true, "privacyMax": "generic",
		"endpoint": target.URL + "/hook", "header": "X-Only",
	})
	notifyTestExpect(t, "create header only", status, http.StatusUnprocessableEntity, body)
	if fields = notifyTestFieldErrors(t, "create header only", body); fields["header"] == "" {
		t.Fatalf("header only errors = %#v", fields)
	}

	// Non-secret update works without fresh auth; endpoint change requires it.
	f.loginAgain(t)
	status, _, body = f.mutate(http.MethodPut, "/api/notifications/destinations/"+hookID, map[string]any{
		"name": "Hook Renamed", "enabled": false,
	})
	notifyTestExpect(t, "update non-secret stale", status, http.StatusOK, body)
	updatedDoc := notifyTestDecode(t, "update non-secret stale", body)
	if notifyTestStr(t, "update non-secret stale", updatedDoc, "name") != "Hook Renamed" ||
		notifyTestBool(t, "update non-secret stale", updatedDoc, "enabled") ||
		!notifyTestBool(t, "update non-secret stale", updatedDoc, "hasSecret") {
		t.Fatalf("updated non-secret view = %#v", updatedDoc)
	}
	newEndpoint := target.URL + "/hook2"
	status, _, body = f.mutate(http.MethodPut, "/api/notifications/destinations/"+hookID, map[string]any{
		"name": "Hook Renamed", "kind": "webhook", "enabled": true, "privacyMax": "sender",
		"endpoint": newEndpoint,
	})
	notifyTestExpect(t, "update endpoint stale", status, http.StatusForbidden, body)
	if code := notifyTestErrorCode(t, "update endpoint stale", body); code != "reauth_required" {
		t.Fatalf("update endpoint stale code = %q", code)
	}
	f.makeFresh(t)
	status, _, body = f.mutate(http.MethodPut, "/api/notifications/destinations/"+hookID, map[string]any{
		"name": "Hook Renamed", "kind": "webhook", "enabled": true, "privacyMax": "sender",
		"endpoint": newEndpoint,
	})
	notifyTestExpect(t, "update endpoint fresh", status, http.StatusOK, body)
	if strings.Contains(string(body), newEndpoint) || strings.Contains(string(body), `"endpoint"`) {
		t.Fatalf("update endpoint response leaked endpoint: %s", body)
	}
	renamed, err := f.core.Store.Destinations().GetDestination(f.ctx, hookID)
	if err != nil {
		t.Fatalf("load renamed webhook: %v", err)
	}
	if renamed.Endpoint != newEndpoint {
		t.Fatalf("endpoint was not updated: %q want %q", renamed.Endpoint, newEndpoint)
	}
	if renamed.Fingerprint != notifications.Fingerprint(renamed) {
		t.Fatalf("fingerprint not recomputed: %q", renamed.Fingerprint)
	}
	if renamed.SecretCiphertext == "" {
		t.Fatal("non-secret update dropped stored secret")
	}

	// Dedicated secret endpoint: fresh auth mandatory for set, rotate, header
	// and revoke.
	f.loginAgain(t)
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/"+hookID+"/secret", map[string]any{
		"secret": "whsec_stale",
	})
	notifyTestExpect(t, "secret stale", status, http.StatusForbidden, body)
	if code := notifyTestErrorCode(t, "secret stale", body); code != "reauth_required" {
		t.Fatalf("secret stale code = %q", code)
	}
	f.makeFresh(t)
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/"+hookID+"/secret", map[string]any{
		"secret": "whsec_rotated", "header": "X-Rot",
	})
	notifyTestExpect(t, "secret rotate", status, http.StatusOK, body)
	if strings.Contains(string(body), "whsec_rotated") || strings.Contains(string(body), "X-Rot") {
		t.Fatalf("secret rotate leaked: %s", body)
	}
	stored, err = f.core.Store.Destinations().GetDestination(f.ctx, hookID)
	if err != nil {
		t.Fatalf("load rotated secret dest: %v", err)
	}
	plain, err = f.core.Cipher.Open(stored.SecretCiphertext, notifications.SecretAAD(hookID))
	if err != nil {
		t.Fatalf("open rotated secret: %v", err)
	}
	storedSec = domain.DestinationSecret{}
	if err := json.Unmarshal(plain, &storedSec); err != nil {
		t.Fatalf("decode rotated secret: %v", err)
	}
	if storedSec.Token != "whsec_rotated" || storedSec.Header != "X-Rot" {
		t.Fatalf("rotated secret = %#v", storedSec)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/"+hookID+"/secret", map[string]any{
		"header": "X-Only",
	})
	notifyTestExpect(t, "secret header only", status, http.StatusOK, body)
	stored, _ = f.core.Store.Destinations().GetDestination(f.ctx, hookID)
	plain, _ = f.core.Cipher.Open(stored.SecretCiphertext, notifications.SecretAAD(hookID))
	storedSec = domain.DestinationSecret{}
	_ = json.Unmarshal(plain, &storedSec)
	if storedSec.Token != "whsec_rotated" || storedSec.Header != "X-Only" {
		t.Fatalf("header-only secret update = %#v", storedSec)
	}
	for _, tc := range []struct {
		label string
		body  map[string]any
		field string
	}{
		{"secret reserved header", map[string]any{"secret": "x", "header": "Title"}, "header"},
		{"secret clear conflict", map[string]any{"clear": true, "secret": "x"}, "clear"},
		{"secret missing value", map[string]any{}, "secret"},
		{"secret ntfy header", map[string]any{"token": "tk", "header": "X-Ntfy"}, "header"},
	} {
		destID := hookID
		if tc.label == "secret ntfy header" {
			destID = ntfyID
		}
		status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/"+destID+"/secret", tc.body)
		notifyTestExpect(t, tc.label, status, http.StatusUnprocessableEntity, body)
		if fields = notifyTestFieldErrors(t, tc.label, body); fields[tc.field] == "" {
			t.Fatalf("%s missing field %q: %#v", tc.label, tc.field, fields)
		}
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/"+ntfyID+"/secret", map[string]any{
		"token": "tk_phone",
	})
	notifyTestExpect(t, "ntfy token set", status, http.StatusOK, body)
	if !notifyTestBool(t, "ntfy token set", notifyTestDecode(t, "ntfy token set", body), "hasToken") {
		t.Fatalf("ntfy token flag = %s", body)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/"+hookID+"/secret", map[string]any{
		"clear": true,
	})
	notifyTestExpect(t, "secret clear", status, http.StatusOK, body)
	clearedDoc := notifyTestDecode(t, "secret clear", body)
	if notifyTestBool(t, "secret clear", clearedDoc, "hasSecret") || notifyTestBool(t, "secret clear", clearedDoc, "hasToken") {
		t.Fatalf("secret clear flags = %#v", clearedDoc)
	}
	stored, _ = f.core.Store.Destinations().GetDestination(f.ctx, hookID)
	if stored.SecretCiphertext != "" {
		t.Fatal("cleared secret ciphertext is still stored")
	}

	// Explicit synthetic test send does not create jobs or ledger rows; a
	// self-signed local TLS target fails with a sanitized category.
	jobsBefore, err := f.core.Store.Jobs().ListJobs(f.ctx, domain.JobQuery{Limit: 200})
	if err != nil {
		t.Fatalf("list jobs before test send: %v", err)
	}
	arrivalsBefore, err := f.core.Store.Arrivals().ListArrivals(f.ctx, "", 200)
	if err != nil {
		t.Fatalf("list arrivals before test send: %v", err)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/"+ntfyID+"/test", nil)
	notifyTestExpect(t, "test destination", status, http.StatusOK, body)
	testDoc := notifyTestDecode(t, "test destination", body)
	if notifyTestBool(t, "test destination", testDoc, "ok") {
		t.Fatalf("self-signed target unexpectedly succeeded: %s", body)
	}
	if notifyTestStr(t, "test destination", testDoc, "error") == "" {
		t.Fatalf("test destination missing sanitized error: %s", body)
	}
	if strings.Contains(string(body), "127.0.0.1") || strings.Contains(string(body), "tk_phone") ||
		strings.Contains(string(body), "http") {
		t.Fatalf("test destination leaked target or secret: %s", body)
	}
	jobsAfter, _ := f.core.Store.Jobs().ListJobs(f.ctx, domain.JobQuery{Limit: 200})
	arrivalsAfter, _ := f.core.Store.Arrivals().ListArrivals(f.ctx, "", 200)
	if len(jobsAfter) != len(jobsBefore) || len(arrivalsAfter) != len(arrivalsBefore) {
		t.Fatalf("test send wrote jobs/arrivals: jobs %d->%d arrivals %d->%d",
			len(jobsBefore), len(jobsAfter), len(arrivalsBefore), len(arrivalsAfter))
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/dst_missing/test", nil)
	notifyTestExpect(t, "test missing destination", status, http.StatusNotFound, body)

	// Delete requires fresh auth, cancels pending jobs and removes the row.
	now := time.Now().UTC()
	hookForJob, _ := f.core.Store.Destinations().GetDestination(f.ctx, hookID)
	pending := &domain.NotificationJob{
		ID: "job_del_pending", EventID: "evt_del_pending", DestinationID: hookID,
		MailboxID: f.mailbox.ID, MessageID: domain.MessageID(f.mailbox.ID, "pdel"),
		Status: "pending", Attempts: 0, MaxAttempts: 3, NextAttemptAt: now,
		PrivacyLevel: notifications.PrivacySender, AllowedFields: []string{"mailbox_label"},
		Payload:      json.RawMessage(`{"event_id":"evt_del_pending","type":"new_mail"}`),
		EndpointHash: notifications.Fingerprint(hookForJob),
		CreatedAt:    now, UpdatedAt: now,
	}
	if inserted, err := f.core.Store.Jobs().CreateJob(f.ctx, pending); err != nil || !inserted {
		t.Fatalf("create pending job: inserted=%v err=%v", inserted, err)
	}
	f.loginAgain(t)
	status, _, body = f.mutate(http.MethodDelete, "/api/notifications/destinations/"+hookID, nil)
	notifyTestExpect(t, "delete stale", status, http.StatusForbidden, body)
	if code := notifyTestErrorCode(t, "delete stale", body); code != "reauth_required" {
		t.Fatalf("delete stale code = %q", code)
	}
	f.makeFresh(t)
	status, _, body = f.mutate(http.MethodDelete, "/api/notifications/destinations/"+hookID, nil)
	notifyTestExpect(t, "delete fresh", status, http.StatusOK, body)
	delDoc := notifyTestDecode(t, "delete fresh", body)
	if !notifyTestBool(t, "delete fresh", delDoc, "ok") || notifyTestNum(t, "delete fresh", delDoc, "canceledJobs") != 1 {
		t.Fatalf("delete response = %#v", delDoc)
	}
	if _, err := f.core.Store.Destinations().GetDestination(f.ctx, hookID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleted destination still readable: %v", err)
	}
	canceledJob, err := f.core.Store.Jobs().GetJob(f.ctx, "job_del_pending")
	if err != nil {
		t.Fatalf("load canceled job: %v", err)
	}
	if canceledJob.Status != "canceled" || canceledJob.LastError != "destination_removed" {
		t.Fatalf("canceled job = %#v", canceledJob)
	}
	status, _, body = f.mutate(http.MethodDelete, "/api/notifications/destinations/"+hookID, nil)
	notifyTestExpect(t, "delete missing", status, http.StatusNotFound, body)
}

func TestNotifyDestinationDeletePrunesFallbackSettings(t *testing.T) {
	f := newNotifyTestFixture(t)
	keep := f.addDestination(&domain.Destination{
		ID: "dst_fallback_keep", Name: "Keep", Kind: notifications.KindNtfy, Enabled: true,
		PrivacyMax: notifications.PrivacySubject, Endpoint: "https://ntfy.example", Topic: "alerts",
	})
	drop := f.addDestination(&domain.Destination{
		ID: "dst_fallback_drop", Name: "Drop", Kind: notifications.KindNtfy, Enabled: true,
		PrivacyMax: notifications.PrivacySubject, Endpoint: "https://ntfy.example", Topic: "drop",
	})
	other := &domain.Mailbox{
		ID: "mb_notify_other", Name: "Other", Provider: domain.ProviderGmail,
		Email: "other@example.test", State: domain.MailboxActive,
	}
	if err := f.core.Store.Mailboxes().CreateMailbox(f.ctx, other); err != nil {
		t.Fatalf("create other mailbox: %v", err)
	}
	setFallback := func(scope settings.Scope, owner string, ids []string) {
		t.Helper()
		raw, err := json.Marshal(ids)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.core.Settings.Set(f.ctx, scope, owner, map[string]json.RawMessage{
			settings.KeyNotifyFallback: raw,
		}); err != nil {
			t.Fatalf("set %s %s fallback: %v", scope, owner, err)
		}
	}
	setFallback(settings.ScopeGlobal, "global", []string{drop.ID, keep.ID})
	setFallback(settings.ScopeMailbox, f.mailbox.ID, []string{keep.ID, drop.ID})
	setFallback(settings.ScopeMailbox, other.ID, []string{keep.ID})

	f.makeFresh(t)
	status, _, body := f.mutate(http.MethodDelete, "/api/notifications/destinations/"+drop.ID, nil)
	notifyTestExpect(t, "delete referenced destination", status, http.StatusOK, body)

	globalIDs, err := f.core.Settings.Strings(f.ctx, "", settings.KeyNotifyFallback)
	if err != nil || !slices.Equal(globalIDs, []string{keep.ID}) {
		t.Fatalf("global fallback after delete = %v, err=%v", globalIDs, err)
	}
	mailboxIDs, err := f.core.Settings.Strings(f.ctx, f.mailbox.ID, settings.KeyNotifyFallback)
	if err != nil || !slices.Equal(mailboxIDs, []string{keep.ID}) {
		t.Fatalf("mailbox fallback after delete = %v, err=%v", mailboxIDs, err)
	}
	otherIDs, err := f.core.Settings.Strings(f.ctx, other.ID, settings.KeyNotifyFallback)
	if err != nil || !slices.Equal(otherIDs, []string{keep.ID}) {
		t.Fatalf("unrelated fallback after delete = %v, err=%v", otherIDs, err)
	}

	raw, err := json.Marshal([]string{keep.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.core.Settings.Set(f.ctx, settings.ScopeGlobal, "global", map[string]json.RawMessage{
		settings.KeyNotifyFallback: raw,
	}); err != nil {
		t.Fatalf("save fallback after delete: %v", err)
	}
}

func TestNotifyRulesAPI(t *testing.T) {
	f := newNotifyTestFixture(t)
	status, _, body := f.mutate(http.MethodPost, "/api/notifications/rules", map[string]any{
		"action": "mute", "matchFromAddresses": []string{"stale@example.org"},
	})
	notifyTestExpect(t, "create rule without fresh", status, http.StatusForbidden, body)
	if code := notifyTestErrorCode(t, "create rule without fresh", body); code != "reauth_required" {
		t.Fatalf("create rule without fresh code = %q", code)
	}
	f.makeFresh(t)
	hook := f.addDestination(&domain.Destination{
		ID: "dst_rules_hook", Name: "Rules Hook", Kind: notifications.KindWebhook,
		Enabled: true, PrivacyMax: notifications.PrivacySubject, Endpoint: "https://hook.example/rules",
	})

	status, _, body = f.get("/api/notifications/rules")
	notifyTestExpect(t, "list empty rules", status, http.StatusOK, body)
	if rules := notifyTestArray(t, "list empty rules", notifyTestDecode(t, "list empty rules", body), "rules"); len(rules) != 0 {
		t.Fatalf("initial rules = %#v", rules)
	}
	status, _, body = f.mutateNoCSRF(http.MethodPost, "/api/notifications/rules", map[string]any{
		"action": "mute", "matchFromAddresses": []string{"newsletter@example.org"},
	})
	notifyTestExpect(t, "create rule no csrf", status, http.StatusForbidden, body)

	invalidCases := []struct {
		label string
		rule  map[string]any
		field string
	}{
		{"display name address", map[string]any{"enabled": true, "action": "mute", "matchFromAddresses": []string{"News <news@example.org>"}}, "matchFromAddresses"},
		{"invalid address", map[string]any{"enabled": true, "action": "mute", "matchFromAddresses": []string{"not-an-email"}}, "matchFromAddresses"},
		{"public suffix domain", map[string]any{"enabled": true, "action": "mute", "matchFromDomains": []string{"com"}}, "matchFromDomains"},
		{"empty subject", map[string]any{"enabled": true, "action": "mute", "matchSubjectContains": []string{"  "}}, "matchSubjectContains"},
		{"invalid list id", map[string]any{"enabled": true, "action": "mute", "matchListIds": []string{"has space"}}, "matchListIds"},
		{"notify no destination", map[string]any{"enabled": true, "action": "notify", "matchSubjectContains": []string{"invoice"}}, "targets"},
		{"notify unknown destination", map[string]any{"enabled": true, "action": "notify", "matchSubjectContains": []string{"invoice"}, "destinationIds": []string{"dst_unknown"}}, "targets"},
		{"mute with destination", map[string]any{"enabled": true, "action": "mute", "matchSubjectContains": []string{"x"}, "destinationIds": []string{hook.ID}}, "targets"},
		{"unknown mailbox", map[string]any{"enabled": true, "action": "mute", "mailboxId": "mb_unknown", "matchSubjectContains": []string{"x"}}, "mailboxId"},
		{"bad action", map[string]any{"enabled": true, "action": "discard", "matchSubjectContains": []string{"x"}}, "action"},
	}
	for _, tc := range invalidCases {
		status, _, body = f.mutate(http.MethodPost, "/api/notifications/rules", tc.rule)
		notifyTestExpect(t, tc.label, status, http.StatusUnprocessableEntity, body)
		fields := notifyTestFieldErrors(t, tc.label, body)
		if fields[tc.field] == "" {
			t.Fatalf("%s missing field %q: %#v", tc.label, tc.field, fields)
		}
	}

	// Create rule A: mute newsletter sender; addresses are normalized and
	// matcher arrays are always present in the response.
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/rules", map[string]any{
		"enabled": true, "action": "mute", "matchFromAddresses": []string{"Newsletter@Example.ORG"},
	})
	notifyTestExpect(t, "create rule A", status, http.StatusOK, body)
	ruleA := notifyTestDecode(t, "create rule A", body)
	idA := notifyTestStr(t, "create rule A", ruleA, "id")
	if !strings.HasPrefix(idA, "rule_") || notifyTestNum(t, "create rule A", ruleA, "position") != 1 ||
		!notifyTestBool(t, "create rule A", ruleA, "enabled") {
		t.Fatalf("rule A = %#v", ruleA)
	}
	if addrs := notifyTestStringSlice(t, "rule A addresses", ruleA["matchFromAddresses"]); len(addrs) != 1 || addrs[0] != "newsletter@example.org" {
		t.Fatalf("rule A normalized addresses = %#v", addrs)
	}
	for _, key := range []string{"matchFromDomains", "matchListIds", "matchSubjectContains"} {
		if arr, ok := ruleA[key].([]any); !ok || len(arr) != 0 {
			t.Fatalf("rule A %s = %#v (want empty array)", key, ruleA[key])
		}
	}

	// Create rule B omitting enabled (defaults true) with a List-ID display
	// phrase that is stored as its exact identifier.
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/rules", map[string]any{
		"action": "notify", "matchFromDomains": []string{"Example.ORG"},
		"matchSubjectContains": []string{"Invoice"}, "matchListIds": []string{"News <list.example.org>"},
		"destinationIds": []string{hook.ID},
	})
	notifyTestExpect(t, "create rule B", status, http.StatusOK, body)
	ruleB := notifyTestDecode(t, "create rule B", body)
	idB := notifyTestStr(t, "create rule B", ruleB, "id")
	if notifyTestNum(t, "create rule B", ruleB, "position") != 2 || !notifyTestBool(t, "create rule B", ruleB, "enabled") {
		t.Fatalf("rule B = %#v", ruleB)
	}
	if lists := notifyTestStringSlice(t, "rule B list ids", ruleB["matchListIds"]); len(lists) != 1 || lists[0] != "list.example.org" {
		t.Fatalf("rule B list ids = %#v", lists)
	}
	if domains := notifyTestStringSlice(t, "rule B domains", ruleB["matchFromDomains"]); len(domains) != 1 || domains[0] != "example.org" {
		t.Fatalf("rule B domains = %#v", domains)
	}

	status, _, body = f.mutate(http.MethodPost, "/api/notifications/rules", map[string]any{
		"enabled": false, "action": "notify", "matchSubjectContains": []string{"receipt"},
		"destinationIds": []string{hook.ID},
	})
	notifyTestExpect(t, "create rule C", status, http.StatusOK, body)
	ruleC := notifyTestDecode(t, "create rule C", body)
	idC := notifyTestStr(t, "create rule C", ruleC, "id")
	if notifyTestNum(t, "create rule C", ruleC, "position") != 3 || notifyTestBool(t, "create rule C", ruleC, "enabled") {
		t.Fatalf("rule C = %#v", ruleC)
	}

	status, _, body = f.get("/api/notifications/rules")
	notifyTestExpect(t, "list three rules", status, http.StatusOK, body)
	rules := notifyTestArray(t, "list three rules", notifyTestDecode(t, "list three rules", body), "rules")
	if len(rules) != 3 {
		t.Fatalf("rules len = %d", len(rules))
	}
	gotIDs := make([]string, 0, 3)
	for _, raw := range rules {
		gotIDs = append(gotIDs, raw.(map[string]any)["id"].(string))
	}
	if strings.Join(gotIDs, ",") != strings.Join([]string{idA, idB, idC}, ",") {
		t.Fatalf("initial rule order = %v", gotIDs)
	}

	// Reorder uses the static /order route, not /rules/{id}.
	status, _, body = f.mutate(http.MethodPut, "/api/notifications/rules/order", map[string]any{
		"ids": []string{idC, idA, idB},
	})
	notifyTestExpect(t, "reorder rules", status, http.StatusOK, body)
	orderDoc := notifyTestDecode(t, "reorder rules", body)
	ordered := notifyTestArray(t, "reorder rules", orderDoc, "rules")
	if !notifyTestBool(t, "reorder rules", orderDoc, "ok") || len(ordered) != 3 {
		t.Fatalf("reorder response = %#v", orderDoc)
	}
	for i, wantID := range []string{idC, idA, idB} {
		entry := ordered[i].(map[string]any)
		if entry["id"] != wantID || int(entry["position"].(float64)) != i {
			t.Fatalf("reordered[%d] = %#v, want id=%s pos=%d", i, entry, wantID, i)
		}
	}
	status, _, body = f.get("/api/notifications/rules")
	notifyTestExpect(t, "list reordered", status, http.StatusOK, body)
	rules = notifyTestArray(t, "list reordered", notifyTestDecode(t, "list reordered", body), "rules")
	if len(rules) != 3 || rules[0].(map[string]any)["id"] != idC || rules[1].(map[string]any)["id"] != idA {
		t.Fatalf("persisted order = %#v", rules)
	}
	for _, bad := range [][]string{
		{idC, idA},
		{idC, idA, idB, idC},
		{idC, idA, "rule_unknown"},
	} {
		status, _, body = f.mutate(http.MethodPut, "/api/notifications/rules/order", map[string]any{"ids": bad})
		notifyTestExpect(t, "bad reorder", status, http.StatusUnprocessableEntity, body)
		if fields := notifyTestFieldErrors(t, "bad reorder", body); fields["ids"] == "" {
			t.Fatalf("bad reorder errors = %#v", fields)
		}
	}

	// Update preserves id/position and replaces matcher lists.
	status, _, body = f.mutate(http.MethodPut, "/api/notifications/rules/"+idA, map[string]any{
		"enabled": false, "action": "mute", "mailboxId": f.mailbox.ID,
		"matchSubjectContains": []string{"Alert"},
	})
	notifyTestExpect(t, "update rule A", status, http.StatusOK, body)
	updatedA := notifyTestDecode(t, "update rule A", body)
	if updatedA["id"] != idA || int(updatedA["position"].(float64)) != 1 || notifyTestBool(t, "update rule A", updatedA, "enabled") ||
		notifyTestStr(t, "update rule A", updatedA, "mailboxId") != f.mailbox.ID {
		t.Fatalf("updated rule A = %#v", updatedA)
	}
	if addrs := notifyTestStringSlice(t, "updated rule A addresses", updatedA["matchFromAddresses"]); len(addrs) != 0 {
		t.Fatalf("updated rule A addresses not cleared: %#v", addrs)
	}
	if subjects := notifyTestStringSlice(t, "updated rule A subjects", updatedA["matchSubjectContains"]); len(subjects) != 1 || subjects[0] != "Alert" {
		t.Fatalf("updated rule A subjects = %#v", subjects)
	}
	status, _, body = f.mutate(http.MethodPut, "/api/notifications/rules/"+idA, map[string]any{
		"enabled": true, "action": "notify", "matchSubjectContains": []string{"x"},
	})
	notifyTestExpect(t, "update rule invalid notify", status, http.StatusUnprocessableEntity, body)

	status, _, body = f.mutate(http.MethodDelete, "/api/notifications/rules/"+idC, nil)
	notifyTestExpect(t, "delete rule C", status, http.StatusOK, body)
	if !notifyTestBool(t, "delete rule C", notifyTestDecode(t, "delete rule C", body), "ok") {
		t.Fatalf("delete rule C = %s", body)
	}
	status, _, body = f.mutate(http.MethodDelete, "/api/notifications/rules/rule_missing", nil)
	notifyTestExpect(t, "delete missing rule", status, http.StatusNotFound, body)
	status, _, body = f.get("/api/notifications/rules")
	notifyTestExpect(t, "list after delete", status, http.StatusOK, body)
	if rules = notifyTestArray(t, "list after delete", notifyTestDecode(t, "list after delete", body), "rules"); len(rules) != 2 {
		t.Fatalf("rules after delete = %#v", rules)
	}
}

func TestNotifyDestinationCreateDefaultsToFullDisclosure(t *testing.T) {
	f := newNotifyTestFixture(t)
	target := notifyTestTLSServer(t)
	f.allowEndpoint(notifications.KindWebhook, target.URL)
	status, _, body := f.mutate(http.MethodPost, "/api/notifications/destinations", map[string]any{
		"name": "Default hook", "kind": "webhook", "enabled": true, "endpoint": target.URL + "/hook",
	})
	notifyTestExpect(t, "create default", status, http.StatusOK, body)
	doc := notifyTestDecode(t, "create default", body)
	if got := notifyTestStr(t, "create default", doc, "privacyMax"); got != notifications.PrivacyFull {
		t.Fatalf("default privacyMax = %q, want %q", got, notifications.PrivacyFull)
	}
}

func TestNotifyPreviewDestinationFullIncludesRecipientAndUsesSubjectTitle(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	fields := notifyPreviewFields{
		mailboxLabel: "Personal",
		from:         "Alice <alice@example.org>",
		to:           "owner@example.test",
		subject:      "Quarterly report",
	}
	hook := &domain.Destination{ID: "hook", Name: "Hook", Kind: notifications.KindWebhook, PrivacyMax: notifications.PrivacyFull}
	sel, pp := notifyPreviewDestination(notifications.RoutingTarget{Destination: hook, PrivacyMax: hook.PrivacyMax}, fields, "evt_preview", now)
	if sel.PrivacyMax != notifications.PrivacyFull || pp == nil || pp.Payload["to"] != "owner@example.test" || pp.Payload["subject"] != "Quarterly report" {
		t.Fatalf("full webhook preview = %#v / %#v", sel, pp)
	}
	if _, ok := pp.Payload["body_excerpt"]; ok {
		t.Fatalf("preview fabricated body excerpt: %#v", pp.Payload)
	}
	phone := &domain.Destination{ID: "phone", Name: "Phone", Kind: notifications.KindNtfy, PrivacyMax: notifications.PrivacyFull}
	sel, pp = notifyPreviewDestination(notifications.RoutingTarget{Destination: phone, PrivacyMax: phone.PrivacyMax}, fields, "evt_preview", now)
	if pp == nil || pp.Title != "Quarterly report" || !strings.Contains(pp.Body, "To: owner@example.test") {
		t.Fatalf("full ntfy preview = %#v / %#v", sel, pp)
	}
}

func TestNotifyPreviewDestinationFullIncludesVerificationSubject(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	fields := notifyPreviewFields{
		mailboxLabel:      "Personal",
		from:              "X <info@x.com>",
		to:                "nite@nite07.com",
		subject:           "284692 is your X verification code",
		subjectSuppressed: true,
	}
	full := &domain.Destination{ID: "tg", Name: "Telegram", Kind: notifications.KindTelegram, PrivacyMax: notifications.PrivacyFull, Format: notifications.FormatPlain}
	sel, pp := notifyPreviewDestination(notifications.RoutingTarget{Destination: full, PrivacyMax: full.PrivacyMax}, fields, "evt_preview", now)
	if pp == nil || pp.Title != "284692 is your X verification code" ||
		strings.Join(sel.AllowedFields, ",") != "mailbox_label,from,to,subject" {
		t.Fatalf("full verification preview = %#v / %#v", sel, pp)
	}
	subject := &domain.Destination{ID: "hook", Name: "Hook", Kind: notifications.KindWebhook, PrivacyMax: notifications.PrivacySubject}
	sel, pp = notifyPreviewDestination(notifications.RoutingTarget{Destination: subject, PrivacyMax: subject.PrivacyMax}, fields, "evt_preview", now)
	if pp == nil || pp.Payload["subject"] != nil || strings.Contains(sel.Title, "284692") {
		t.Fatalf("subject-level verification preview leaked subject: %#v / %#v", sel, pp)
	}
}

func TestNotifyRulePreviewAPI(t *testing.T) {
	f := newNotifyTestFixture(t)
	f.addDestination(&domain.Destination{
		ID: "dst_hook", Name: "Ops Hook", Kind: notifications.KindWebhook, Enabled: true,
		PrivacyMax: notifications.PrivacySubject, Endpoint: "https://hook.example/a",
	})
	f.addDestination(&domain.Destination{
		ID: "dst_phone", Name: "Phone", Kind: notifications.KindNtfy, Enabled: true,
		PrivacyMax: notifications.PrivacyMailbox, Endpoint: "https://ntfy.example", Topic: "alerts", Priority: 3,
	})
	f.addDestination(&domain.Destination{
		ID: "dst_off", Name: "Disabled Hook", Kind: notifications.KindWebhook, Enabled: false,
		PrivacyMax: notifications.PrivacySubject, Endpoint: "https://hook.example/off",
	})
	f.addDestination(&domain.Destination{
		ID: "dst_fb", Name: "Fallback", Kind: notifications.KindWebhook, Enabled: true,
		PrivacyMax: notifications.PrivacyMailbox, Endpoint: "https://hook.example/fb",
	})
	f.addRule(&domain.Rule{
		ID: "rule_mute", Position: 1, Enabled: true,
		MatchFromAddresses: []string{"newsletter@example.org"}, Action: "mute",
	})
	f.addRule(&domain.Rule{
		ID: "rule_invoice", Position: 2, Enabled: true,
		MatchFromDomains: []string{"example.org"}, MatchSubject: []string{"invoice"},
		Action: "notify", Targets: domain.RuleTargetsFromIDs([]string{"dst_hook", "dst_off"}),
	})
	f.setGlobalSettings(map[string]any{
		settings.KeyNotifyEnabled:    true,
		settings.KeyNotifyUnreadOnly: true,
		settings.KeyNotifyCatchUp:    24,
		settings.KeyNotifyFallback:   []string{"dst_fb"},
		settings.KeySensitiveReauth:  true,
	})

	jobsBefore, _ := f.core.Store.Jobs().ListJobs(f.ctx, domain.JobQuery{Limit: 200})
	arrivalsBefore, _ := f.core.Store.Arrivals().ListArrivals(f.ctx, "", 200)
	rulesBefore, _ := f.core.Store.Rules().ListRules(f.ctx)
	destsBefore, _ := f.core.Store.Destinations().ListDestinations(f.ctx)

	preview := func(label string, payload map[string]any) map[string]any {
		t.Helper()
		status, _, body := f.mutate(http.MethodPost, "/api/notifications/rules/preview", payload)
		notifyTestExpect(t, label, status, http.StatusOK, body)
		return notifyTestDecode(t, label, body)
	}
	event := func(mut map[string]any) map[string]any {
		base := map[string]any{
			"mailboxId": f.mailbox.ID,
			"from":      "Billing <billing@example.org>",
			"subject":   "Invoice ready",
			"unread":    true,
		}
		for k, v := range mut {
			base[k] = v
		}
		return base
	}

	// CSRF and input validation.
	status, _, body := f.mutateNoCSRF(http.MethodPost, "/api/notifications/rules/preview", map[string]any{"event": event(nil)})
	notifyTestExpect(t, "preview no csrf", status, http.StatusForbidden, body)
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/rules/preview", map[string]any{
		"event": map[string]any{"mailboxId": "", "from": "x@example.org"},
	})
	notifyTestExpect(t, "preview missing mailbox", status, http.StatusUnprocessableEntity, body)
	if fields := notifyTestFieldErrors(t, "preview missing mailbox", body); fields["mailboxId"] == "" {
		t.Fatalf("preview missing mailbox errors = %#v", fields)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/rules/preview", map[string]any{
		"event": map[string]any{"mailboxId": f.mailbox.ID, "from": "not-an-address"},
	})
	notifyTestExpect(t, "preview bad from", status, http.StatusUnprocessableEntity, body)
	if fields := notifyTestFieldErrors(t, "preview bad from", body); fields["from"] == "" {
		t.Fatalf("preview bad from errors = %#v", fields)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/rules/preview", map[string]any{
		"ruleId": "rule_missing", "event": event(nil),
	})
	notifyTestExpect(t, "preview missing rule", status, http.StatusNotFound, body)

	// 1. A new candidate rule matching the event is overridden by the earlier
	// rule_invoice; the winning rule's selected/skipped targets and payload
	// preview are shown.
	doc := preview("preview overridden candidate", map[string]any{
		"rule": map[string]any{
			"enabled": true, "action": "notify", "matchFromAddresses": []string{"billing@example.org"},
			"destinationIds": []string{"dst_hook"},
		},
		"event": event(nil),
	})
	if notifyTestStr(t, "preview overridden candidate", doc, "decision") != "notify" {
		t.Fatalf("overridden decision = %#v", doc)
	}
	deciding := notifyTestMap(t, "preview overridden candidate", doc, "decidingRule")
	if deciding["id"] != "rule_invoice" || int(deciding["position"].(float64)) != 2 {
		t.Fatalf("overridden decidingRule = %#v", deciding)
	}
	over := notifyTestMap(t, "preview overridden candidate", doc, "wouldBeOverriddenBy")
	if over["id"] != "rule_invoice" || over["action"] != "notify" {
		t.Fatalf("overridden wouldBeOverriddenBy = %#v", over)
	}
	selected := notifyTestArray(t, "preview overridden candidate", doc, "selectedDestinations")
	if len(selected) != 1 {
		t.Fatalf("overridden selected len = %d: %#v", len(selected), selected)
	}
	selHook := selected[0].(map[string]any)
	if selHook["id"] != "dst_hook" || selHook["name"] != "Ops Hook" || selHook["privacyMax"] != "subject" {
		t.Fatalf("overridden selected[0] = %#v", selHook)
	}
	allowed := notifyTestStringSlice(t, "overridden allowedFields", selHook["allowedFields"])
	if strings.Join(allowed, ",") != "mailbox_label,from,subject" {
		t.Fatalf("overridden allowedFields = %#v", allowed)
	}
	skipped := notifyTestArray(t, "preview overridden candidate", doc, "skippedTargets")
	if len(skipped) != 1 || skipped[0].(map[string]any)["id"] != "dst_off" || skipped[0].(map[string]any)["reason"] != "disabled" {
		t.Fatalf("overridden skippedTargets = %#v", skipped)
	}
	payloadPreview := notifyTestMap(t, "preview overridden candidate", doc, "payloadPreview")
	payload := notifyTestMap(t, "preview overridden candidate payload", payloadPreview, "payload")
	if payload["mailbox_label"] != "Personal" || payload["subject"] != "Invoice ready" ||
		payload["from"] != "Billing <billing@example.org>" || payload["version"] != "1" || payload["type"] != "new_mail" {
		t.Fatalf("overridden payloadPreview payload = %#v", payload)
	}
	if notifyTestBool(t, "preview overridden candidate", doc, "subjectSuppressed") {
		t.Fatalf("non-sensitive subject flagged suppressed: %#v", doc)
	}

	// 2. Pure current-state preview: the first matching mute rule ends
	// evaluation before the invoice rule.
	doc = preview("preview current mute", map[string]any{
		"event": event(map[string]any{"from": "Newsletter@Example.ORG"}),
	})
	if notifyTestStr(t, "preview current mute", doc, "decision") != "mute" {
		t.Fatalf("current mute decision = %#v", doc)
	}
	if deciding = notifyTestMap(t, "preview current mute", doc, "decidingRule"); deciding["id"] != "rule_mute" {
		t.Fatalf("current mute decidingRule = %#v", deciding)
	}
	if selected = notifyTestArray(t, "preview current mute", doc, "selectedDestinations"); len(selected) != 0 {
		t.Fatalf("mute selected = %#v", selected)
	}
	if skipped = notifyTestArray(t, "preview current mute", doc, "skippedTargets"); len(skipped) != 0 {
		t.Fatalf("mute skipped = %#v", skipped)
	}
	if _, exists := doc["wouldBeOverriddenBy"]; exists {
		t.Fatalf("current mute unexpectedly has wouldBeOverriddenBy: %#v", doc)
	}

	// 3. A list-ID candidate with no List-ID on the event does not broaden to
	// the sender; fallback applies and listIdUnavailable is flagged.
	doc = preview("preview list id unavailable", map[string]any{
		"rule": map[string]any{
			"enabled": true, "action": "mute", "matchListIds": []string{"news.example.org"},
		},
		"event": event(map[string]any{"from": "someone@unrelated.test", "subject": "hello"}),
	})
	if notifyTestStr(t, "preview list id unavailable", doc, "decision") != "notify" {
		t.Fatalf("listId fallback decision = %#v", doc)
	}
	if !notifyTestBool(t, "preview list id unavailable", doc, "listIdUnavailable") {
		t.Fatalf("listIdUnavailable not set: %#v", doc)
	}
	if _, exists := doc["decidingRule"]; exists {
		t.Fatalf("fallback preview should not report decidingRule: %#v", doc)
	}
	selected = notifyTestArray(t, "preview list id unavailable", doc, "selectedDestinations")
	if len(selected) != 1 || selected[0].(map[string]any)["id"] != "dst_fb" {
		t.Fatalf("fallback selected = %#v", selected)
	}
	fallbackSel := selected[0].(map[string]any)
	if allowed = notifyTestStringSlice(t, "fallback allowedFields", fallbackSel["allowedFields"]); strings.Join(allowed, ",") != "mailbox_label" {
		t.Fatalf("fallback allowedFields = %#v", allowed)
	}
	if payloadPreview = notifyTestMap(t, "preview list id unavailable", doc, "payloadPreview"); payloadPreview["payload"] != nil {
		payload = notifyTestMap(t, "preview list id unavailable payload", payloadPreview, "payload")
		if _, hasFrom := payload["from"]; hasFrom {
			t.Fatalf("mailbox-privacy payload leaked from: %#v", payload)
		}
		if payload["mailbox_label"] != "Personal" {
			t.Fatalf("fallback payload = %#v", payload)
		}
	}

	// 4. A new candidate rule with no higher-priority match is the deciding
	// rule and reports its computed end position.
	doc = preview("preview candidate deciding mute", map[string]any{
		"rule": map[string]any{
			"enabled": true, "action": "mute", "matchFromAddresses": []string{"someone@other.test"},
		},
		"event": event(map[string]any{"from": "someone@other.test", "subject": "hello"}),
	})
	if notifyTestStr(t, "preview candidate deciding mute", doc, "decision") != "mute" {
		t.Fatalf("candidate mute decision = %#v", doc)
	}
	if deciding = notifyTestMap(t, "preview candidate deciding mute", doc, "decidingRule"); deciding["action"] != "mute" ||
		int(deciding["position"].(float64)) != 3 || deciding["id"] != nil {
		t.Fatalf("candidate decidingRule = %#v", deciding)
	}
	if _, exists := doc["wouldBeOverriddenBy"]; exists {
		t.Fatalf("unoverridden candidate has wouldBeOverriddenBy: %#v", doc)
	}

	// 5. Privacy intersection, verification-code subject suppression, disabled
	// and missing skipped targets.
	doc = preview("preview suppression privacy", map[string]any{
		"rule": map[string]any{
			"enabled": true, "action": "notify", "matchFromDomains": []string{"example.org"},
			"destinationIds": []string{"dst_hook", "dst_phone", "dst_off", "dst_missing"},
		},
		"event": event(map[string]any{
			"from": "alerts@example.org", "subject": "Your Google verification code is 123456",
		}),
	})
	if notifyTestStr(t, "preview suppression privacy", doc, "decision") != "notify" ||
		!notifyTestBool(t, "preview suppression privacy", doc, "subjectSuppressed") {
		t.Fatalf("suppression preview = %#v", doc)
	}
	selected = notifyTestArray(t, "preview suppression privacy", doc, "selectedDestinations")
	if len(selected) != 2 {
		t.Fatalf("suppression selected len = %d: %#v", len(selected), selected)
	}
	hookSel := selected[0].(map[string]any)
	phoneSel := selected[1].(map[string]any)
	if hookSel["id"] != "dst_hook" || phoneSel["id"] != "dst_phone" {
		t.Fatalf("suppression selected order = %#v", selected)
	}
	if allowed = notifyTestStringSlice(t, "suppression hook allowed", hookSel["allowedFields"]); strings.Join(allowed, ",") != "mailbox_label,from" {
		t.Fatalf("suppression hook allowedFields = %#v", allowed)
	}
	if allowed = notifyTestStringSlice(t, "suppression phone allowed", phoneSel["allowedFields"]); strings.Join(allowed, ",") != "mailbox_label" {
		t.Fatalf("suppression phone allowedFields = %#v", allowed)
	}
	if phoneSel["privacyMax"] != "mailbox" || phoneSel["title"] != "Personal" || phoneSel["body"] != "New mail" {
		t.Fatalf("suppression phone = %#v", phoneSel)
	}
	skipped = notifyTestArray(t, "preview suppression privacy", doc, "skippedTargets")
	if len(skipped) != 2 {
		t.Fatalf("suppression skipped = %#v", skipped)
	}
	skipByID := map[string]map[string]any{}
	for _, raw := range skipped {
		m := raw.(map[string]any)
		skipByID[m["id"].(string)] = m
	}
	if skipByID["dst_off"]["reason"] != "disabled" || skipByID["dst_missing"]["reason"] != "missing" {
		t.Fatalf("suppression skipped map = %#v", skipByID)
	}
	payloadPreview = notifyTestMap(t, "preview suppression privacy", doc, "payloadPreview")
	payload = notifyTestMap(t, "preview suppression privacy payload", payloadPreview, "payload")
	if _, hasSubject := payload["subject"]; hasSubject {
		t.Fatalf("suppressed subject leaked in payload: %#v", payload)
	}
	rawPreview := string(mustNotifyTestJSON(t, doc))
	for _, forbidden := range []string{"123456", "verification", "hook.example", "ntfy.example"} {
		if strings.Contains(rawPreview, forbidden) {
			t.Fatalf("preview leaked %q: %s", forbidden, rawPreview)
		}
	}

	// 6. Editing preview (ruleId) uses top-level destinationIds only as an
	// override and never persists it.
	doc = preview("preview edit override", map[string]any{
		"ruleId":         "rule_invoice",
		"destinationIds": []string{"dst_phone"},
		"event":          event(nil),
	})
	if notifyTestStr(t, "preview edit override", doc, "decision") != "notify" {
		t.Fatalf("edit override decision = %#v", doc)
	}
	if deciding = notifyTestMap(t, "preview edit override", doc, "decidingRule"); deciding["id"] != "rule_invoice" {
		t.Fatalf("edit override decidingRule = %#v", deciding)
	}
	selected = notifyTestArray(t, "preview edit override", doc, "selectedDestinations")
	if len(selected) != 1 || selected[0].(map[string]any)["id"] != "dst_phone" {
		t.Fatalf("edit override selected = %#v", selected)
	}
	if skipped = notifyTestArray(t, "preview edit override", doc, "skippedTargets"); len(skipped) != 0 {
		t.Fatalf("edit override skipped = %#v", skipped)
	}
	storedRule, err := f.core.Store.Rules().GetRule(f.ctx, "rule_invoice")
	if err != nil {
		t.Fatalf("load rule_invoice after preview: %v", err)
	}
	if got := strings.Join(domain.RuleTargetIDs(storedRule.Targets), ","); got != "dst_hook,dst_off" {
		t.Fatalf("preview changed stored rule destinations: %s", got)
	}

	// 7. Gates: read arrival, old arrival and disabled notifications.
	doc = preview("preview read gate", map[string]any{"event": event(map[string]any{"unread": false})})
	if notifyTestStr(t, "preview read gate", doc, "decision") != "silent" {
		t.Fatalf("read gate = %#v", doc)
	}
	doc = preview("preview old gate", map[string]any{"event": event(map[string]any{
		"receivedAt": time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339),
	})})
	if notifyTestStr(t, "preview old gate", doc, "decision") != "silent" {
		t.Fatalf("old gate = %#v", doc)
	}
	rawDisabled, _ := json.Marshal(false)
	if err := f.core.Settings.Set(f.ctx, settings.ScopeMailbox, f.mailbox.ID, map[string]json.RawMessage{
		settings.KeyNotifyEnabled: rawDisabled,
	}); err != nil {
		t.Fatalf("set mailbox notify disabled: %v", err)
	}
	doc = preview("preview disabled setting", map[string]any{"event": event(nil)})
	// Preview is a configuration dry run: it still evaluates routing while
	// notifications are globally disabled, and reports that separately.
	if enabled, ok := doc["notificationsEnabled"].(bool); !ok || enabled {
		t.Fatalf("disabled preview notificationsEnabled = %#v", doc["notificationsEnabled"])
	}
	if notifyTestStr(t, "preview disabled setting", doc, "decision") == "silent" {
		t.Fatalf("routing preview was suppressed by disabled setting = %#v", doc)
	}
	if selected := notifyTestArray(t, "preview disabled setting", doc, "selectedDestinations"); len(selected) == 0 {
		t.Fatalf("disabled preview selectedDestinations = %#v", doc)
	}

	// Dry-run is fully read-only.
	jobsAfter, _ := f.core.Store.Jobs().ListJobs(f.ctx, domain.JobQuery{Limit: 200})
	arrivalsAfter, _ := f.core.Store.Arrivals().ListArrivals(f.ctx, "", 200)
	rulesAfter, _ := f.core.Store.Rules().ListRules(f.ctx)
	destsAfter, _ := f.core.Store.Destinations().ListDestinations(f.ctx)
	if len(jobsAfter) != len(jobsBefore) || len(arrivalsAfter) != len(arrivalsBefore) ||
		len(rulesAfter) != len(rulesBefore) || len(destsAfter) != len(destsBefore) {
		t.Fatalf("preview mutated state: jobs %d->%d arrivals %d->%d rules %d->%d destinations %d->%d",
			len(jobsBefore), len(jobsAfter), len(arrivalsBefore), len(arrivalsAfter),
			len(rulesBefore), len(rulesAfter), len(destsBefore), len(destsAfter))
	}
}

func mustNotifyTestJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal test value: %v", err)
	}
	return raw
}

func TestNotifyJobsEventsAPI(t *testing.T) {
	f := newNotifyTestFixture(t)
	dest := f.addDestination(&domain.Destination{
		ID: "dst_ops", Name: "Ops Hook", Kind: notifications.KindWebhook, Enabled: true,
		PrivacyMax: notifications.PrivacySubject, Endpoint: "https://hook.example/ops",
	})
	f.setGlobalSettings(map[string]any{settings.KeyNotifyEnabled: true})
	now := time.Now().UTC()
	fingerprint := notifications.Fingerprint(dest)

	pending := &domain.NotificationJob{
		ID: "job_pending", EventID: "evt_pending", DestinationID: dest.ID,
		MailboxID: f.mailbox.ID, MessageID: domain.MessageID(f.mailbox.ID, "prov-pending"),
		Status: "pending", Attempts: 0, MaxAttempts: 3, NextAttemptAt: now.Add(5 * time.Minute),
		AllowedFields: []string{"mailbox_label"}, PrivacyLevel: notifications.PrivacyMailbox,
		Payload:      json.RawMessage(`{"event_id":"evt_pending","type":"new_mail","mailbox_id":"mb_notify_main","message_id":"m_pending","received_at":"2026-03-01T10:00:00Z","mailbox_label":"Personal","from":"Sender <s@example.org>","subject":"Hidden subject","extra":"drop"}`),
		EndpointHash: fingerprint, CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute),
	}
	failed := &domain.NotificationJob{
		ID: "job_failed", EventID: "evt_failed", DestinationID: dest.ID,
		MailboxID: f.mailbox.ID, MessageID: domain.MessageID(f.mailbox.ID, "prov-failed"),
		Status: "failed", Attempts: 1, MaxAttempts: 3,
		AllowedFields: []string{"mailbox_label", "from"}, PrivacyLevel: notifications.PrivacySender,
		Payload:      json.RawMessage(`{"event_id":"evt_failed","type":"new_mail","mailbox_id":"mb_notify_main","message_id":"m_failed","received_at":"2026-03-01T10:00:00Z","mailbox_label":"Personal","from":"Sender <s@example.org>","subject":"Secret subject","extra":"drop"}`),
		EndpointHash: fingerprint,
		LastError:    "http_status_500", LastHTTPStatus: 500,
		CreatedAt: now.Add(-2 * time.Minute), UpdatedAt: now.Add(-time.Minute), FinishedAt: now.Add(-time.Minute),
	}
	if inserted, err := f.core.Store.Jobs().CreateJob(f.ctx, pending); err != nil || !inserted {
		t.Fatalf("create pending job: inserted=%v err=%v", inserted, err)
	}
	if inserted, err := f.core.Store.Jobs().CreateJob(f.ctx, failed); err != nil || !inserted {
		t.Fatalf("create failed job: inserted=%v err=%v", inserted, err)
	}

	status, _, body := f.anon(http.MethodGet, "/api/notifications/jobs", nil)
	notifyTestExpect(t, "jobs unauth", status, http.StatusUnauthorized, body)
	status, _, body = f.get("/api/notifications/jobs")
	notifyTestExpect(t, "jobs list", status, http.StatusOK, body)
	doc := notifyTestDecode(t, "jobs list", body)
	jobs := notifyTestArray(t, "jobs list", doc, "jobs")
	if len(jobs) != 2 {
		t.Fatalf("jobs len = %d: %#v", len(jobs), jobs)
	}
	first := jobs[0].(map[string]any)
	second := jobs[1].(map[string]any)
	if first["id"] != "job_pending" || second["id"] != "job_failed" {
		t.Fatalf("jobs order = %#v", []string{first["id"].(string), second["id"].(string)})
	}
	if first["destinationName"] != "Ops Hook" || first["mailboxName"] != "Personal" ||
		first["destinationId"] != "dst_ops" || first["mailboxId"] != f.mailbox.ID ||
		first["status"] != "pending" || first["eventId"] != "evt_pending" {
		t.Fatalf("pending job view = %#v", first)
	}
	pendingPayload := notifyTestMap(t, "pending payload", first, "payload")
	if pendingPayload["mailbox_label"] != "Personal" {
		t.Fatalf("pending payload = %#v", pendingPayload)
	}
	for _, dropped := range []string{"from", "subject", "extra"} {
		if _, ok := pendingPayload[dropped]; ok {
			t.Fatalf("pending payload retained disallowed %q: %#v", dropped, pendingPayload)
		}
	}
	if allowed := notifyTestStringSlice(t, "pending allowedFields", first["allowedFields"]); strings.Join(allowed, ",") != "mailbox_label" {
		t.Fatalf("pending allowedFields = %#v", allowed)
	}
	failedPayload := notifyTestMap(t, "failed payload", second, "payload")
	if failedPayload["mailbox_label"] != "Personal" || failedPayload["from"] != "Sender <s@example.org>" {
		t.Fatalf("failed payload = %#v", failedPayload)
	}
	if _, ok := failedPayload["subject"]; ok {
		t.Fatalf("failed payload retained disallowed subject: %#v", failedPayload)
	}
	if second["lastError"] != "http_status_500" || notifyTestNum(t, "failed job", second, "lastHttpStatus") != 500 ||
		notifyTestNum(t, "failed job", second, "attempts") != 1 || notifyTestNum(t, "failed job", second, "maxAttempts") != 3 {
		t.Fatalf("failed job view = %#v", second)
	}
	rawJobs := string(body)
	for _, forbidden := range []string{"Secret subject", "Hidden subject", `"extra"`, "dst_cipher", "secretCiphertext"} {
		if strings.Contains(rawJobs, forbidden) {
			t.Fatalf("jobs response leaked %q: %s", forbidden, rawJobs)
		}
	}

	status, _, body = f.get("/api/notifications/jobs?status=failed")
	notifyTestExpect(t, "jobs status failed", status, http.StatusOK, body)
	if jobs = notifyTestArray(t, "jobs status failed", notifyTestDecode(t, "jobs status failed", body), "jobs"); len(jobs) != 1 ||
		jobs[0].(map[string]any)["id"] != "job_failed" {
		t.Fatalf("status failed jobs = %#v", jobs)
	}
	status, _, body = f.get("/api/notifications/jobs?status=pending,sent")
	notifyTestExpect(t, "jobs status multi", status, http.StatusOK, body)
	if jobs = notifyTestArray(t, "jobs status multi", notifyTestDecode(t, "jobs status multi", body), "jobs"); len(jobs) != 1 ||
		jobs[0].(map[string]any)["id"] != "job_pending" {
		t.Fatalf("status multi jobs = %#v", jobs)
	}
	status, _, body = f.get("/api/notifications/jobs?status=bogus")
	notifyTestExpect(t, "jobs status invalid", status, http.StatusUnprocessableEntity, body)
	if fields := notifyTestFieldErrors(t, "jobs status invalid", body); fields["status"] == "" {
		t.Fatalf("status invalid errors = %#v", fields)
	}
	status, _, body = f.get("/api/notifications/jobs?limit=1")
	notifyTestExpect(t, "jobs limit", status, http.StatusOK, body)
	if jobs = notifyTestArray(t, "jobs limit", notifyTestDecode(t, "jobs limit", body), "jobs"); len(jobs) != 1 {
		t.Fatalf("limited jobs = %#v", jobs)
	}
	status, _, body = f.get("/api/notifications/jobs?destinationId=dst_ops&mailboxId=" + url.QueryEscape(f.mailbox.ID))
	notifyTestExpect(t, "jobs filters", status, http.StatusOK, body)
	if jobs = notifyTestArray(t, "jobs filters", notifyTestDecode(t, "jobs filters", body), "jobs"); len(jobs) != 2 {
		t.Fatalf("filtered jobs = %#v", jobs)
	}
	status, _, body = f.get("/api/notifications/jobs/job_failed")
	notifyTestExpect(t, "get job", status, http.StatusOK, body)
	if jobDoc := notifyTestMap(t, "get job", notifyTestDecode(t, "get job", body), "job"); jobDoc["id"] != "job_failed" {
		t.Fatalf("get job = %#v", jobDoc)
	}
	status, _, body = f.get("/api/notifications/jobs/job_missing")
	notifyTestExpect(t, "get missing job", status, http.StatusNotFound, body)

	// Replay requires confirmation and CSRF.
	status, _, body = f.mutateNoCSRF(http.MethodPost, "/api/notifications/jobs/job_failed/replay", map[string]any{"confirm": true})
	notifyTestExpect(t, "replay no csrf", status, http.StatusForbidden, body)
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/jobs/job_failed/replay", map[string]any{})
	notifyTestExpect(t, "replay no confirm", status, http.StatusConflict, body)
	if code := notifyTestErrorCode(t, "replay no confirm", body); code != "confirmation_required" {
		t.Fatalf("replay no confirm code = %q", code)
	}
	stillFailed, _ := f.core.Store.Jobs().GetJob(f.ctx, "job_failed")
	if stillFailed.Status != "failed" {
		t.Fatalf("unconfirmed replay mutated job: %#v", stillFailed)
	}

	// Cancel endpoint: pending → canceled; failed → conflict.
	status, _, body = f.mutateNoCSRF(http.MethodPost, "/api/notifications/jobs/job_pending/cancel", nil)
	notifyTestExpect(t, "cancel no csrf", status, http.StatusForbidden, body)
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/jobs/job_pending/cancel", nil)
	notifyTestExpect(t, "cancel pending", status, http.StatusOK, body)
	if !notifyTestBool(t, "cancel pending", notifyTestDecode(t, "cancel pending", body), "ok") {
		t.Fatalf("cancel pending = %s", body)
	}
	canceledPending, _ := f.core.Store.Jobs().GetJob(f.ctx, "job_pending")
	if canceledPending.Status != "canceled" || canceledPending.LastError != "canceled_by_owner" {
		t.Fatalf("canceled pending job = %#v", canceledPending)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/jobs/job_failed/cancel", nil)
	notifyTestExpect(t, "cancel failed", status, http.StatusConflict, body)

	// Confirmed replay revalidates the destination; a disabled destination
	// cancels the job instead of sending to changed conditions.
	dest.Enabled = false
	dest.Fingerprint = notifications.Fingerprint(dest)
	dest.UpdatedAt = time.Now().UTC()
	if err := f.core.Store.Destinations().UpdateDestination(f.ctx, dest); err != nil {
		t.Fatalf("disable destination: %v", err)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/jobs/job_failed/replay", map[string]any{"confirm": true})
	notifyTestExpect(t, "replay canceled preflight", status, http.StatusConflict, body)
	replayDoc := notifyTestDecode(t, "replay canceled preflight", body)
	if code := notifyTestErrorCode(t, "replay canceled preflight", body); code == "" ||
		replayDoc["reason"] != "destination_disabled" {
		t.Fatalf("replay preflight response = %#v", replayDoc)
	}
	replayJob := notifyTestMap(t, "replay canceled preflight", replayDoc, "job")
	if replayJob["id"] != "job_failed" || replayJob["status"] != "canceled" {
		t.Fatalf("replay canceled job = %#v", replayJob)
	}
	canceledFailed, _ := f.core.Store.Jobs().GetJob(f.ctx, "job_failed")
	if canceledFailed.Status != "canceled" || canceledFailed.LastError != "destination_disabled" {
		t.Fatalf("stored replayed job = %#v", canceledFailed)
	}

	// Arrival ledger events.
	old := &domain.ArrivalRecord{
		ID: "arr_old", MailboxID: f.mailbox.ID, MessageID: domain.MessageID(f.mailbox.ID, "prov-old"),
		ProviderID: "prov-old", Kind: "arrival", Decision: "muted", RuleID: "rule_mute",
		ReceivedAt: now.Add(-2 * time.Hour), RecordedAt: now.Add(-2 * time.Hour),
	}
	fresh := &domain.ArrivalRecord{
		ID: "arr_new", MailboxID: f.mailbox.ID, MessageID: domain.MessageID(f.mailbox.ID, "prov-new"),
		ProviderID: "prov-new", Kind: "arrival", Decision: "notified", RuleID: "rule_invoice",
		DestinationIDs: []string{dest.ID}, NotificationJobIDs: []string{"job_new"},
		ReceivedAt: now.Add(-time.Hour), RecordedAt: now.Add(-time.Hour),
	}
	if err := f.core.Store.Arrivals().InsertArrival(f.ctx, old); err != nil {
		t.Fatalf("insert old arrival: %v", err)
	}
	if err := f.core.Store.Arrivals().InsertArrival(f.ctx, fresh); err != nil {
		t.Fatalf("insert fresh arrival: %v", err)
	}
	status, _, body = f.anon(http.MethodGet, "/api/notifications/events", nil)
	notifyTestExpect(t, "events unauth", status, http.StatusUnauthorized, body)
	status, _, body = f.get("/api/notifications/events?mailboxId=" + url.QueryEscape(f.mailbox.ID) + "&limit=1")
	notifyTestExpect(t, "events limit", status, http.StatusOK, body)
	events := notifyTestArray(t, "events limit", notifyTestDecode(t, "events limit", body), "events")
	if len(events) != 1 {
		t.Fatalf("limited events = %#v", events)
	}
	ev := events[0].(map[string]any)
	if ev["id"] != "arr_new" || ev["mailboxId"] != f.mailbox.ID || ev["providerId"] != "prov-new" ||
		ev["kind"] != "arrival" || ev["decision"] != "notified" || ev["ruleId"] != "rule_invoice" ||
		ev["messageId"] != domain.MessageID(f.mailbox.ID, "prov-new") {
		t.Fatalf("event view = %#v", ev)
	}
	if dests := notifyTestStringSlice(t, "event destinations", ev["destinationIds"]); len(dests) != 1 || dests[0] != dest.ID {
		t.Fatalf("event destinations = %#v", dests)
	}
	if jobIDs := notifyTestStringSlice(t, "event jobIds", ev["notificationJobIds"]); len(jobIDs) != 1 || jobIDs[0] != "job_new" {
		t.Fatalf("event jobIds = %#v", jobIDs)
	}
	if notifyTestStr(t, "event view", ev, "receivedAt") == "" || notifyTestStr(t, "event view", ev, "recordedAt") == "" {
		t.Fatalf("event timestamps missing: %#v", ev)
	}
	status, _, body = f.get("/api/notifications/events?mailboxId=mb_other")
	notifyTestExpect(t, "events other mailbox", status, http.StatusOK, body)
	if events = notifyTestArray(t, "events other mailbox", notifyTestDecode(t, "events other mailbox", body), "events"); len(events) != 0 {
		t.Fatalf("other mailbox events = %#v", events)
	}
	status, _, body = f.get("/api/notifications/events")
	notifyTestExpect(t, "events all", status, http.StatusOK, body)
	if events = notifyTestArray(t, "events all", notifyTestDecode(t, "events all", body), "events"); len(events) != 2 ||
		events[0].(map[string]any)["id"] != "arr_new" || events[1].(map[string]any)["id"] != "arr_old" {
		t.Fatalf("all events = %#v", events)
	}
}

func TestNotifyOpenDeepLink(t *testing.T) {
	f := newNotifyTestFixture(t)
	now := time.Now().UTC()
	validToken := "tok_valid_link_123"
	if err := f.core.Store.Links().CreateLink(f.ctx, &domain.NotifyLink{
		TokenHash: notifications.HashLinkToken(validToken), MailboxID: f.mailbox.ID,
		MessageID: "m_stored_wrong_value", ProviderID: "provider-1",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("create valid link: %v", err)
	}
	expiredToken := "tok_expired_link_456"
	if err := f.core.Store.Links().CreateLink(f.ctx, &domain.NotifyLink{
		TokenHash: notifications.HashLinkToken(expiredToken), MailboxID: f.mailbox.ID,
		MessageID: "m_expired", ProviderID: "provider-expired",
		CreatedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("create expired link: %v", err)
	}
	storedToken := "tok_stored_link_789"
	if err := f.core.Store.Links().CreateLink(f.ctx, &domain.NotifyLink{
		TokenHash: notifications.HashLinkToken(storedToken), MailboxID: f.mailbox.ID,
		MessageID: "m_stored_message", ProviderID: "",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("create stored-message link: %v", err)
	}
	noRedirect := f.noRedirectClient()

	// Unknown token redirects locally to the unavailable notice without
	// echoing the token.
	status, headers, body := f.request(noRedirect, http.MethodGet, "/open/tok_unknown", "", "", nil)
	notifyTestExpect(t, "open unknown", status, http.StatusFound, body)
	if loc := headers.Get("Location"); loc != "/?notice=message_unavailable" {
		t.Fatalf("open unknown Location = %q", loc)
	}
	if headers.Get("Cache-Control") != "no-store" || headers.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("open unknown security headers = %v", headers)
	}
	if strings.Contains(string(body), "tok_unknown") || strings.Contains(headers.Get("Location"), "tok_unknown") {
		t.Fatalf("open unknown leaked token body=%q loc=%q", body, headers.Get("Location"))
	}

	// Expired token redirects to unavailable and is pruned best-effort.
	status, headers, body = f.request(noRedirect, http.MethodGet, "/open/"+expiredToken, "", "", nil)
	notifyTestExpect(t, "open expired", status, http.StatusFound, body)
	if loc := headers.Get("Location"); loc != "/?notice=message_unavailable" {
		t.Fatalf("open expired Location = %q", loc)
	}
	if strings.Contains(string(body), expiredToken) || strings.Contains(headers.Get("Location"), expiredToken) {
		t.Fatalf("open expired leaked token")
	}
	if _, err := f.core.Store.Links().GetLink(f.ctx, notifications.HashLinkToken(expiredToken)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expired link was not removed: %v", err)
	}

	// Oversized token is rejected locally.
	longToken := strings.Repeat("a", notifyOpenMaxToken+10)
	status, headers, body = f.request(noRedirect, http.MethodGet, "/open/"+longToken, "", "", nil)
	notifyTestExpect(t, "open oversized", status, http.StatusFound, body)
	if headers.Get("Location") != "/?notice=message_unavailable" || strings.Contains(headers.Get("Location"), longToken) {
		t.Fatalf("open oversized Location = %q", headers.Get("Location"))
	}

	// Valid token while logged out preserves only the local /open/ next path.
	status, headers, body = f.request(noRedirect, http.MethodGet, "/open/"+validToken, "", "", nil)
	notifyTestExpect(t, "open unauth", status, http.StatusFound, body)
	loc := headers.Get("Location")
	if strings.Contains(loc, "://") || !strings.HasPrefix(loc, "/login?next=") {
		t.Fatalf("open unauth Location = %q", loc)
	}
	parsed, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("parse login Location: %v", err)
	}
	if parsed.Path != "/login" || parsed.Query().Get("next") != "/open/"+validToken {
		t.Fatalf("open unauth parsed = path=%q next=%q", parsed.Path, parsed.Query().Get("next"))
	}
	if strings.Contains(string(body), validToken) {
		t.Fatalf("open unauth body leaked token")
	}

	// Invalid session cookie also goes to login with the local next link.
	status, headers, body = f.request(noRedirect, http.MethodGet, "/open/"+validToken, "not-a-valid-session", "", nil)
	notifyTestExpect(t, "open bad session", status, http.StatusFound, body)
	loc = headers.Get("Location")
	parsed, _ = url.Parse(loc)
	if parsed.Path != "/login" || parsed.Query().Get("next") != "/open/"+validToken {
		t.Fatalf("open bad session Location = %q", loc)
	}

	// Authenticated browser lands on the deterministic local message route,
	// never exposing the token or an external URL.
	status, headers, body = f.request(noRedirect, http.MethodGet, "/open/"+validToken, f.token, "", nil)
	notifyTestExpect(t, "open auth", status, http.StatusFound, body)
	wantMsg := domain.MessageID(f.mailbox.ID, "provider-1")
	if loc = headers.Get("Location"); loc != "/?message="+url.QueryEscape(wantMsg) {
		t.Fatalf("open auth Location = %q, want /?message=%s", loc, url.QueryEscape(wantMsg))
	}
	if strings.Contains(loc, validToken) || strings.Contains(string(body), validToken) || strings.Contains(loc, "://") {
		t.Fatalf("open auth leaked token or external target: loc=%q body=%q", loc, body)
	}
	if headers.Get("Cache-Control") != "no-store" || headers.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("open auth headers = %v", headers)
	}

	// Without a provider id the stored deterministic message id is used.
	status, headers, body = f.request(noRedirect, http.MethodGet, "/open/"+storedToken, f.token, "", nil)
	notifyTestExpect(t, "open stored message", status, http.StatusFound, body)
	if loc = headers.Get("Location"); loc != "/?message="+url.QueryEscape("m_stored_message") {
		t.Fatalf("open stored Location = %q", loc)
	}

	// Degraded runtime (no Core) still issues a local redirect, never a 500 or
	// token echo.
	nilRT := NewServer(nil).Handler()
	req := httptest.NewRequest(http.MethodGet, "/open/"+validToken, nil)
	rec := httptest.NewRecorder()
	nilRT.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/?notice=message_unavailable" {
		t.Fatalf("degraded open = %d Location=%q body=%q", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), validToken) || strings.Contains(rec.Header().Get("Location"), validToken) {
		t.Fatalf("degraded open leaked token")
	}
}
