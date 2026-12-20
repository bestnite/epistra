package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"mail/internal/app"
	"mail/internal/crypto"
	"mail/internal/domain"
)

type intTestClient struct {
	t     *testing.T
	base  string
	http  *http.Client
	csrf  string
	label string
}

func newIntTestClient(t *testing.T, base string, transport http.RoundTripper, label string) *intTestClient {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &intTestClient{
		t:     t,
		base:  base,
		http:  &http.Client{Transport: transport, Jar: jar, Timeout: 20 * time.Second},
		label: label,
	}
}

func (c *intTestClient) request(method, target string, body any, csrf string, headers map[string]string) (int, http.Header, []byte) {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			c.t.Fatalf("%s marshal body: %v", c.label, err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.base+target, reader)
	if err != nil {
		c.t.Fatalf("%s new request: %v", c.label, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s %s: %v", c.label, method, target, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("%s read response: %v", c.label, err)
	}
	return resp.StatusCode, resp.Header, data
}

func (c *intTestClient) get(target string) (int, http.Header, []byte) {
	return c.request(http.MethodGet, target, nil, "", nil)
}

func (c *intTestClient) mutate(method, target string, body any) (int, http.Header, []byte) {
	return c.request(method, target, body, c.csrf, nil)
}

func (c *intTestClient) mutateNoCSRF(method, target string, body any) (int, http.Header, []byte) {
	return c.request(method, target, body, "", nil)
}

func intExpect(t *testing.T, label string, got, want int, body []byte) {
	t.Helper()
	if got != want {
		preview := string(body)
		if len(preview) > 600 {
			preview = preview[:600]
		}
		t.Fatalf("%s: status = %d, want %d; body=%s", label, got, want, preview)
	}
}

func intJSON(t *testing.T, label string, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%s: invalid JSON %q: %v", label, string(body), err)
	}
	return out
}

func intMap(t *testing.T, label string, parent map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := parent[key].(map[string]any)
	if !ok {
		t.Fatalf("%s: %q is not an object: %#v", label, key, parent)
	}
	return v
}

func intSlice(t *testing.T, label string, parent map[string]any, key string) []any {
	t.Helper()
	v, ok := parent[key].([]any)
	if !ok {
		t.Fatalf("%s: %q is not an array: %#v", label, key, parent)
	}
	return v
}

func intString(t *testing.T, label string, parent map[string]any, key string) string {
	t.Helper()
	v, ok := parent[key].(string)
	if !ok {
		t.Fatalf("%s: %q is not a string: %#v", label, key, parent[key])
	}
	return v
}

func intBool(t *testing.T, label string, parent map[string]any, key string) bool {
	t.Helper()
	v, ok := parent[key].(bool)
	if !ok {
		t.Fatalf("%s: %q is not a bool: %#v", label, key, parent[key])
	}
	return v
}

func intNumber(t *testing.T, label string, parent map[string]any, key string) float64 {
	t.Helper()
	v, ok := parent[key].(float64)
	if !ok {
		t.Fatalf("%s: %q is not a number: %#v", label, key, parent[key])
	}
	return v
}

func intFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func intErrorTitles(t *testing.T, label string, body []byte) (string, string, []any) {
	t.Helper()
	doc := intJSON(t, label, body)
	title, _ := doc["title"].(string)
	detail, _ := doc["detail"].(string)
	errs, _ := doc["errors"].([]any)
	return title, detail, errs
}

func intHasFieldError(errs []any, field string) bool {
	for _, raw := range errs {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if m["field"] == field {
			return true
		}
	}
	return false
}

func intWaitFresh(t *testing.T, client *intTestClient, password string) {
	t.Helper()
	status, _, body := client.mutate(http.MethodPost, "/api/auth/reauth", map[string]any{"password": password})
	intExpect(t, "reauth", status, http.StatusOK, body)
	doc := intJSON(t, "reauth", body)
	if intString(t, "reauth", doc, "freshUntil") == "" {
		t.Fatalf("reauth missing freshUntil")
	}
}

func intReLogin(t *testing.T, client *intTestClient, password string) {
	t.Helper()
	status, _, body := client.mutate(http.MethodPost, "/api/auth/logout", nil)
	intExpect(t, "re-login logout", status, http.StatusOK, body)
	status, _, body = client.request(http.MethodPost, "/api/auth/login", map[string]any{"password": password}, "", nil)
	intExpect(t, "re-login login", status, http.StatusOK, body)
	client.csrf = intString(t, "re-login login", intJSON(t, "re-login login", body), "csrfToken")
}

func TestSetupStatusUsesBootstrapListener(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", ":0", "127.0.0.1:0"} {
		t.Run(addr, func(t *testing.T) {
			ctx := context.Background()
			rt, err := app.NewRuntime(ctx, app.Options{ConfigDir: t.TempDir(), Stdout: io.Discard})
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			if err := rt.StartHTTP(ctx, http.NotFoundHandler(), addr); err != nil {
				t.Fatal(err)
			}
			boot, _ := rt.Listener().Current()
			if boot.Host == "" {
				boot.Host = "0.0.0.0"
			}
			out, err := NewServer(rt).handleSetupStatus(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if out.Body.Listener != boot || out.Body.DataDir != "/data" {
				t.Fatalf("wizard offered %+v, %q; want %+v, /data", out.Body.Listener, out.Body.DataDir, boot)
			}
		})
	}
}

func TestIntegrationSetupAuthSettingsInstanceStatus(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, "config")
	var setupOut bytes.Buffer
	rt, err := app.NewRuntime(ctx, app.Options{
		ConfigDir: cfgDir,
		Version:   "test-version",
		Stdout:    &setupOut,
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = rt.Close()
		}
	}()
	codeMatch := regexp.MustCompile(`Mail setup code: ([A-Z2-9-]+)`).FindStringSubmatch(setupOut.String())
	if len(codeMatch) != 2 {
		t.Fatalf("setup console did not print a setup code: %q", setupOut.String())
	}
	setupCode := codeMatch[1]

	srv := NewServer(rt)
	if srv.Version != "test-version" {
		t.Fatalf("server version = %q", srv.Version)
	}
	ts := httptest.NewTLSServer(srv.Handler())
	defer ts.Close()
	transport := ts.Client().Transport

	c := newIntTestClient(t, ts.URL, transport, "owner")
	anon := newIntTestClient(t, ts.URL, transport, "anon")
	password := "correct horse battery staple"

	// --- Setup status and unlock -------------------------------------------
	status, _, body := anon.get("/api/setup/status")
	intExpect(t, "setup status", status, http.StatusOK, body)
	doc := intJSON(t, "setup status", body)
	if !intBool(t, "setup status", doc, "needsSetup") || intBool(t, "setup status", doc, "setupUnlocked") ||
		intBool(t, "setup status", doc, "setupDisabled") || intBool(t, "setup status", doc, "hasMasterKey") {
		t.Fatalf("initial setup status = %#v", doc)
	}
	if engines := intSlice(t, "setup status", doc, "dbEngines"); len(engines) != 2 {
		t.Fatalf("dbEngines = %#v", engines)
	}
	listener := intMap(t, "setup status", doc, "listener")
	if intString(t, "setup status", listener, "host") != "127.0.0.1" || intNumber(t, "setup status", listener, "port") != 8080 {
		t.Fatalf("default listener = %#v", listener)
	}
	if intString(t, "setup status", doc, "version") != "test-version" {
		t.Fatalf("setup version = %#v", doc["version"])
	}

	status, _, body = c.request(http.MethodPost, "/api/setup/unlock", map[string]any{"code": "AAAAA-AAAAA"}, "", nil)
	intExpect(t, "setup unlock wrong code", status, http.StatusUnauthorized, body)
	title, _, _ := intErrorTitles(t, "setup unlock wrong code", body)
	if title != "unauthorized" {
		t.Fatalf("wrong setup code title = %q", title)
	}
	if strings.Contains(string(body), "AAAAA-AAAAA") {
		t.Fatalf("setup unlock error echoed the submitted code")
	}

	status, _, body = c.request(http.MethodPost, "/api/setup/unlock", map[string]any{"code": setupCode}, "", nil)
	intExpect(t, "setup unlock", status, http.StatusOK, body)
	doc = intJSON(t, "setup unlock", body)
	c.csrf = intString(t, "setup unlock", doc, "csrfToken")
	if c.csrf == "" || intString(t, "setup unlock", doc, "sessionId") == "" {
		t.Fatalf("setup unlock body = %#v", doc)
	}

	// Setup session is recognized by /api/session when the SPA reloads.
	status, _, body = c.get("/api/session")
	intExpect(t, "setup session", status, http.StatusOK, body)
	doc = intJSON(t, "setup session", body)
	if intBool(t, "setup session", doc, "authenticated") || !intBool(t, "setup session", doc, "setupAuthed") {
		t.Fatalf("setup session state = %#v", doc)
	}
	if intString(t, "setup session", doc, "csrfToken") != c.csrf {
		t.Fatalf("setup session did not expose CSRF for valid setup session")
	}
	if blocks := intMap(t, "setup session", doc, "setup"); !intBool(t, "setup session/block", blocks, "authenticated") {
		t.Fatalf("setup block = %#v", blocks)
	}

	// --- Setup password / validate / master key / activate ------------------
	status, _, body = c.mutateNoCSRF(http.MethodPost, "/api/setup/password", map[string]any{"password": password})
	intExpect(t, "setup password no csrf", status, http.StatusForbidden, body)
	title, _, _ = intErrorTitles(t, "setup password no csrf", body)
	if title != "csrf_invalid" {
		t.Fatalf("setup password no csrf title = %q", title)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/setup/password", map[string]any{"password": password})
	intExpect(t, "setup password", status, http.StatusOK, body)
	status, _, body = c.mutate(http.MethodPost, "/api/setup/password", map[string]any{"password": "short"})
	intExpect(t, "setup password short", status, http.StatusUnprocessableEntity, body)
	_, _, errs := intErrorTitles(t, "setup password short", body)
	if !intHasFieldError(errs, "password") {
		t.Fatalf("short password errors = %#v", errs)
	}

	listenPort := intFreePort(t)
	dataDir := filepath.Join(tmp, "data")
	sqlitePath := filepath.Join(dataDir, "mail.db")
	publicBase := fmt.Sprintf("http://127.0.0.1:%d", listenPort)
	validateBody := map[string]any{
		"listener":      map[string]any{"host": "127.0.0.1", "port": listenPort},
		"publicBaseUrl": publicBase,
		"dataDir":       dataDir,
		"database":      map[string]any{"engine": "sqlite", "sqlitePath": sqlitePath},
	}
	// Invalid dataDir returns a normalized field error.
	badValidate := map[string]any{
		"listener":      map[string]any{"host": "127.0.0.1", "port": listenPort},
		"publicBaseUrl": publicBase,
		"dataDir":       "relative/data",
		"database":      map[string]any{"engine": "sqlite", "sqlitePath": sqlitePath},
	}
	status, _, body = c.mutate(http.MethodPost, "/api/setup/validate", badValidate)
	intExpect(t, "setup validate bad dataDir", status, http.StatusUnprocessableEntity, body)
	_, _, errs = intErrorTitles(t, "setup validate bad dataDir", body)
	if !intHasFieldError(errs, "dataDir") {
		t.Fatalf("bad dataDir errors = %#v", errs)
	}
	status, _, body = c.mutateNoCSRF(http.MethodPost, "/api/setup/validate", validateBody)
	intExpect(t, "setup validate no csrf", status, http.StatusForbidden, body)
	status, _, body = c.mutate(http.MethodPost, "/api/setup/validate", validateBody)
	intExpect(t, "setup validate", status, http.StatusOK, body)
	doc = intJSON(t, "setup validate", body)
	if !intBool(t, "setup validate", doc, "ok") {
		t.Fatalf("setup validate not ok: %#v", doc)
	}
	checks := intSlice(t, "setup validate", doc, "checks")
	if len(checks) < 3 {
		t.Fatalf("setup checks = %#v", checks)
	}
	for _, raw := range checks {
		chk := raw.(map[string]any)
		if _, ok := chk["message"]; !ok {
			t.Fatalf("check missing message field: %#v", chk)
		}
	}
	callbacks := intMap(t, "setup validate", doc, "callbacks")
	if got, want := intString(t, "setup validate", callbacks, "gmail"), publicBase+"/api/oauth/callback/gmail"; got != want {
		t.Fatalf("gmail callback = %q, want %q", got, want)
	}
	if got, want := intString(t, "setup validate", callbacks, "graph"), publicBase+"/api/oauth/callback/outlook"; got != want {
		t.Fatalf("graph callback = %q, want %q", got, want)
	}

	status, _, body = c.mutate(http.MethodPost, "/api/setup/master-key", map[string]any{"mode": "generate"})
	intExpect(t, "setup master key", status, http.StatusOK, body)
	doc = intJSON(t, "setup master key", body)
	recoveryCredential := intString(t, "setup master key", doc, "recoveryCredential")
	fingerprint := intString(t, "setup master key", doc, "fingerprint")
	if recoveryCredential == "" || len(fingerprint) != 16 {
		t.Fatalf("master key response missing credential/fingerprint: %#v", doc)
	}
	if strings.Contains(string(body), "masterKey") {
		t.Fatalf("master key response leaked key material")
	}

	status, _, body = c.mutateNoCSRF(http.MethodPost, "/api/setup/activate", nil)
	intExpect(t, "setup activate no csrf", status, http.StatusForbidden, body)
	// A target that changed after validation must not be overwritten. The
	// conflict must identify the database, and a corrected path can be retried.
	if err := os.Mkdir(sqlitePath, 0o700); err != nil {
		t.Fatal(err)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/setup/activate", nil)
	intExpect(t, "setup database conflict", status, http.StatusConflict, body)
	title, _, _ = intErrorTitles(t, "setup database conflict", body)
	if title != "database_not_empty" || rt.Initialized() {
		t.Fatalf("unexpected database conflict: %s", body)
	}
	sqlitePath = filepath.Join(dataDir, "retry.db")
	validateBody["database"] = map[string]any{"engine": "sqlite", "sqlitePath": sqlitePath}
	status, _, body = c.mutate(http.MethodPost, "/api/setup/validate", validateBody)
	intExpect(t, "setup retry", status, http.StatusOK, body)
	status, _, body = c.mutate(http.MethodPost, "/api/setup/activate", nil)
	intExpect(t, "setup activate", status, http.StatusOK, body)
	if !rt.Initialized() || !rt.Ready() {
		t.Fatalf("runtime not ready after activate: initialized=%v ready=%v initErr=%q", rt.Initialized(), rt.Ready(), rt.InitError())
	}
	if _, err := os.Stat(sqlitePath); err != nil {
		t.Fatalf("sqlite database was not created: %v", err)
	}

	status, _, body = c.get("/api/setup/status")
	intExpect(t, "setup status after activate", status, http.StatusOK, body)
	doc = intJSON(t, "setup status after activate", body)
	if intBool(t, "setup status after activate", doc, "needsSetup") || !intBool(t, "setup status after activate", doc, "setupDisabled") ||
		!intBool(t, "setup status after activate", doc, "hasMasterKey") || !intBool(t, "setup status after activate", doc, "ready") {
		t.Fatalf("post-activate status = %#v", doc)
	}
	status, _, body = anon.request(http.MethodPost, "/api/setup/unlock", map[string]any{"code": setupCode}, "", nil)
	intExpect(t, "setup unlock after activate", status, http.StatusConflict, body)
	title, _, _ = intErrorTitles(t, "setup unlock after activate", body)
	if title != "setup_disabled" {
		t.Fatalf("post-activate unlock title = %q", title)
	}
	// Setup cookie has been cleared by activate.
	status, _, body = c.get("/api/session")
	intExpect(t, "session after activate", status, http.StatusOK, body)
	doc = intJSON(t, "session after activate", body)
	if intBool(t, "session after activate", doc, "authenticated") || intBool(t, "session after activate", doc, "setupAuthed") {
		t.Fatalf("session after activate = %#v", doc)
	}
	if _, ok := doc["csrfToken"]; ok {
		t.Fatalf("session after activate leaked csrf for invalid session")
	}

	// --- Login / session / auth --------------------------------------------
	status, _, body = c.request(http.MethodPost, "/api/auth/login", map[string]any{"password": "wrong-password"}, "", nil)
	intExpect(t, "login wrong password", status, http.StatusUnauthorized, body)
	if strings.Contains(string(body), "wrong-password") {
		t.Fatalf("login error echoed submitted password")
	}
	// Validation error normalization through Huma.
	status, _, body = c.request(http.MethodPost, "/api/auth/login", map[string]any{"password": 42}, "", nil)
	if status != http.StatusUnprocessableEntity && status != http.StatusBadRequest {
		t.Fatalf("login type mismatch status = %d body=%s", status, body)
	}
	_, _, errs = intErrorTitles(t, "login type mismatch", body)
	if !intHasFieldError(errs, "password") {
		t.Fatalf("login type mismatch errors = %#v", errs)
	}

	status, _, body = c.request(http.MethodPost, "/api/auth/login", map[string]any{"password": password}, "", nil)
	intExpect(t, "login", status, http.StatusOK, body)
	doc = intJSON(t, "login", body)
	c.csrf = intString(t, "login", doc, "csrfToken")
	sessionID := intString(t, "login", doc, "sessionId")
	if c.csrf == "" || sessionID == "" || !intBool(t, "login", doc, "authenticated") {
		t.Fatalf("login body = %#v", doc)
	}
	if intString(t, "login", intMap(t, "login", doc, "user"), "name") != "owner" {
		t.Fatalf("login user = %#v", doc["user"])
	}
	if intString(t, "login", intMap(t, "login", doc, "session"), "kind") != "web" {
		t.Fatalf("login session kind missing")
	}

	status, _, body = c.get("/api/session")
	intExpect(t, "session web", status, http.StatusOK, body)
	doc = intJSON(t, "session web", body)
	if !intBool(t, "session web", doc, "authenticated") || intString(t, "session web", doc, "csrfToken") != c.csrf {
		t.Fatalf("web session = %#v", doc)
	}
	if got := intString(t, "session web", intMap(t, "session web", doc, "session"), "id"); got != sessionID {
		t.Fatalf("session current id = %q, want %q", got, sessionID)
	}

	// Unauthenticated protected endpoints are 401 envelope errors.
	for _, path := range []string{"/api/settings", "/api/status", "/api/instance", "/api/auth/sessions"} {
		status, _, body = anon.get(path)
		intExpect(t, "unauth "+path, status, http.StatusUnauthorized, body)
		title, _, _ = intErrorTitles(t, "unauth "+path, body)
		if title != "unauthorized" {
			t.Fatalf("unauth %s title = %q", path, title)
		}
	}
	status, _, body = anon.get("/api/session")
	intExpect(t, "anon session", status, http.StatusOK, body)
	doc = intJSON(t, "anon session", body)
	if intBool(t, "anon session", doc, "authenticated") || intBool(t, "anon session", doc, "needsSetup") || !intBool(t, "anon session", doc, "setupDisabled") {
		t.Fatalf("anon session = %#v", doc)
	}

	// Sessions list.
	status, _, body = c.get("/api/auth/sessions")
	intExpect(t, "list sessions", status, http.StatusOK, body)
	doc = intJSON(t, "list sessions", body)
	sessions := intSlice(t, "list sessions", doc, "sessions")
	if len(sessions) != 1 || !intBool(t, "list sessions", sessions[0].(map[string]any), "current") {
		t.Fatalf("sessions = %#v", sessions)
	}

	// --- Settings -----------------------------------------------------------
	status, _, body = c.get("/api/settings")
	intExpect(t, "settings get", status, http.StatusOK, body)
	doc = intJSON(t, "settings get", body)
	defs := intSlice(t, "settings get", doc, "definitions")
	if len(defs) < 10 {
		t.Fatalf("settings definitions = %d", len(defs))
	}
	var syncDef map[string]any
	for _, raw := range defs {
		d := raw.(map[string]any)
		if d["key"] == "sync.intervalMinutes" {
			syncDef = d
			break
		}
	}
	if syncDef == nil {
		t.Fatalf("sync.intervalMinutes missing from definitions")
	}
	if syncDef["value"].(float64) != 5 || syncDef["source"] != "default" {
		t.Fatalf("sync.intervalMinutes initial = %#v", syncDef)
	}
	if syncDef["default"].(float64) != 5 {
		t.Fatalf("sync.intervalMinutes default = %#v", syncDef["default"])
	}
	snapshot := intMap(t, "settings get", doc, "snapshot")
	items := intMap(t, "settings get", snapshot, "items")
	if s := intMap(t, "settings get", items, "sync.intervalMinutes"); s["value"].(float64) != 5 || s["source"] != "default" {
		t.Fatalf("snapshot item = %#v", s)
	}
	overrides := intMap(t, "settings get", doc, "overrides")
	if len(intMap(t, "settings get", overrides, "global")) != 0 || len(intMap(t, "settings get", overrides, "mailbox")) != 0 {
		t.Fatalf("initial overrides = %#v", overrides)
	}

	status, _, body = c.mutateNoCSRF(http.MethodPut, "/api/settings", map[string]any{
		"scope": "global", "ownerId": "global", "values": map[string]any{"sync.intervalMinutes": 15},
	})
	intExpect(t, "settings put no csrf", status, http.StatusForbidden, body)
	status, _, body = c.mutate(http.MethodPut, "/api/settings", map[string]any{
		"scope": "global", "ownerId": "global", "values": map[string]any{"sync.intervalMinutes": 15},
	})
	intExpect(t, "settings put global", status, http.StatusOK, body)
	doc = intJSON(t, "settings put global", body)
	items = intMap(t, "settings put global", intMap(t, "settings put global", doc, "snapshot"), "items")
	if item := intMap(t, "settings put global", items, "sync.intervalMinutes"); item["value"].(float64) != 15 || item["source"] != "global" {
		t.Fatalf("global override item = %#v", item)
	}
	overrides = intMap(t, "settings put global", doc, "overrides")
	if intMap(t, "settings put global", overrides, "global")["sync.intervalMinutes"].(float64) != 15 {
		t.Fatalf("global overrides = %#v", overrides)
	}

	status, _, body = c.mutate(http.MethodPut, "/api/settings", map[string]any{
		"scope": "global", "ownerId": "global", "values": map[string]any{"appearance.pageSize": 99999},
	})
	intExpect(t, "settings put invalid", status, http.StatusUnprocessableEntity, body)
	_, _, errs = intErrorTitles(t, "settings put invalid", body)
	if !intHasFieldError(errs, "appearance.pageSize") {
		t.Fatalf("invalid settings errors = %#v (body=%s)", errs, body)
	}

	// Seed one paused mailbox directly to exercise inheritance and status
	// without network/provider dependencies owned by other API handlers.
	core, err := rt.Core()
	if err != nil || core == nil {
		t.Fatalf("core after activate: %v", err)
	}
	now := time.Now().UTC()
	mailbox := &domain.Mailbox{
		ID:          "mb_work01",
		Name:        "Work",
		Provider:    domain.ProviderIMAP,
		Email:       "work@example.com",
		DisplayName: "Work",
		SortOrder:   1,
		State:       domain.MailboxPaused,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := core.Store.Mailboxes().CreateMailbox(ctx, mailbox); err != nil {
		t.Fatalf("create test mailbox: %v", err)
	}

	status, _, body = c.mutate(http.MethodPut, "/api/settings", map[string]any{
		"scope": "mailbox", "ownerId": "mb_work01", "values": map[string]any{"sync.intervalMinutes": 7},
	})
	intExpect(t, "settings put mailbox", status, http.StatusOK, body)
	doc = intJSON(t, "settings put mailbox", body)
	if doc["mailboxId"] != "mb_work01" {
		t.Fatalf("mailbox response mailboxId = %#v", doc["mailboxId"])
	}
	items = intMap(t, "settings put mailbox", intMap(t, "settings put mailbox", doc, "snapshot"), "items")
	if item := intMap(t, "settings put mailbox", items, "sync.intervalMinutes"); item["value"].(float64) != 7 || item["source"] != "mailbox" {
		t.Fatalf("mailbox override item = %#v", item)
	}
	overrides = intMap(t, "settings put mailbox", doc, "overrides")
	if intMap(t, "settings put mailbox", overrides, "mailbox")["sync.intervalMinutes"].(float64) != 7 {
		t.Fatalf("mailbox overrides = %#v", overrides)
	}
	// Definition enriched with resolved metadata for this mailbox.
	defs = intSlice(t, "settings put mailbox", doc, "definitions")
	for _, raw := range defs {
		d := raw.(map[string]any)
		if d["key"] == "sync.intervalMinutes" && (d["value"].(float64) != 7 || d["source"] != "mailbox") {
			t.Fatalf("enriched definition = %#v", d)
		}
	}

	status, _, body = c.get("/api/settings?mailboxId=mb_work01")
	intExpect(t, "settings get mailbox", status, http.StatusOK, body)
	doc = intJSON(t, "settings get mailbox", body)
	if intMap(t, "settings get mailbox", intMap(t, "settings get mailbox", doc, "snapshot"), "items")["sync.intervalMinutes"].(map[string]any)["value"].(float64) != 7 {
		t.Fatalf("GET mailbox settings did not resolve mailbox override")
	}
	status, _, body = c.get("/api/settings?mailboxId=mb_missing")
	intExpect(t, "settings get unknown mailbox", status, http.StatusUnprocessableEntity, body)
	_, _, errs = intErrorTitles(t, "settings get unknown mailbox", body)
	if !intHasFieldError(errs, "mailboxId") {
		t.Fatalf("unknown mailbox errors = %#v", errs)
	}

	status, _, body = c.mutate(http.MethodDelete, "/api/settings/mailbox/mb_work01/sync.intervalMinutes", nil)
	intExpect(t, "settings delete override", status, http.StatusOK, body)
	doc = intJSON(t, "settings delete override", body)
	if item := intMap(t, "settings delete override", intMap(t, "settings delete override", doc, "snapshot"), "items")["sync.intervalMinutes"].(map[string]any); item["value"].(float64) != 15 || item["source"] != "global" {
		t.Fatalf("override reset did not inherit: %#v", item)
	}
	// Reset endpoint with explicit key list (no-op after delete) still returns snapshot.
	status, _, body = c.mutate(http.MethodPost, "/api/settings/reset", map[string]any{
		"scope": "mailbox", "ownerId": "mb_work01", "keys": []string{"sync.intervalMinutes"},
	})
	intExpect(t, "settings reset", status, http.StatusOK, body)

	// Export, preview, import.
	status, headers, body := c.get("/api/settings/export?includeExceptions=true")
	intExpect(t, "settings export", status, http.StatusOK, body)
	if !strings.Contains(headers.Get("Content-Disposition"), "mail-settings.json") {
		t.Fatalf("export Content-Disposition = %q", headers.Get("Content-Disposition"))
	}
	exportDoc := intJSON(t, "settings export", body)
	if exportDoc["version"].(float64) != 1 {
		t.Fatalf("export version = %#v", exportDoc["version"])
	}
	exportGlobal := intMap(t, "settings export", exportDoc, "global")
	if exportGlobal["sync.intervalMinutes"].(float64) != 15 {
		t.Fatalf("export global = %#v", exportGlobal)
	}
	if strings.Contains(string(body), "passwordHash") || strings.Contains(string(body), "recoveryHash") {
		t.Fatalf("export leaked secret fields")
	}

	status, _, body = c.mutate(http.MethodPost, "/api/settings/import/preview", map[string]any{
		"document": exportDoc, "options": map[string]any{"includeExceptions": true},
	})
	intExpect(t, "settings import preview", status, http.StatusOK, body)
	doc = intJSON(t, "settings import preview", body)
	if valid, ok := doc["valid"].(bool); !ok || !valid {
		t.Fatalf("import preview valid = %#v", doc)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/settings/import", map[string]any{
		"document": exportDoc, "options": map[string]any{"includeExceptions": true},
	})
	intExpect(t, "settings import apply without fresh", status, http.StatusForbidden, body)
	intWaitFresh(t, c, password)
	status, _, body = c.mutate(http.MethodPost, "/api/settings/import", map[string]any{
		"document": exportDoc, "options": map[string]any{"includeExceptions": true},
	})
	intExpect(t, "settings import apply", status, http.StatusOK, body)
	doc = intJSON(t, "settings import apply", body)
	if !intBool(t, "settings import apply", doc, "applied") {
		t.Fatalf("import apply response = %#v", doc)
	}
	// A fresh login resets the fresh-auth window; later gates expect that state.
	intReLogin(t, c, password)
	invalidDoc := map[string]any{
		"version":    99,
		"exportedAt": time.Now().UTC().Format(time.RFC3339),
		"global":     map[string]any{},
	}
	status, _, body = c.mutate(http.MethodPost, "/api/settings/import/preview", map[string]any{"document": invalidDoc})
	intExpect(t, "invalid import preview", status, http.StatusOK, body)
	doc = intJSON(t, "invalid import preview", body)
	if valid, ok := doc["valid"].(bool); !ok || valid {
		t.Fatalf("invalid import preview should be valid=false: %#v", doc)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/settings/import", map[string]any{"document": invalidDoc})
	intExpect(t, "invalid import apply", status, http.StatusUnprocessableEntity, body)
	title, _, _ = intErrorTitles(t, "invalid import apply", body)
	if title != "validation_failed" {
		t.Fatalf("invalid import title = %q", title)
	}

	// --- Privacy exceptions -------------------------------------------------
	status, _, body = c.get("/api/privacy/exceptions?mailboxId=mb_work01")
	intExpect(t, "privacy get", status, http.StatusOK, body)
	doc = intJSON(t, "privacy get", body)
	if len(intSlice(t, "privacy get", doc, "exceptions")) != 0 || len(intSlice(t, "privacy get", doc, "global")) != 0 {
		t.Fatalf("initial privacy exceptions = %#v", doc)
	}
	status, _, body = c.mutate(http.MethodPut, "/api/privacy/exceptions", map[string]any{
		"scope": "global", "type": "sender", "value": "alice@example.com", "decision": "allow",
	})
	intExpect(t, "privacy put sender", status, http.StatusOK, body)
	doc = intJSON(t, "privacy put sender", body)
	if len(intSlice(t, "privacy put sender", doc, "global")) != 1 {
		t.Fatalf("global exception not stored: %#v", doc)
	}
	status, _, body = c.mutate(http.MethodPut, "/api/privacy/exceptions", map[string]any{
		"scope": "global", "type": "sender_domain", "value": "example.org", "decision": "allow",
	})
	intExpect(t, "privacy put domain missing confirm", status, http.StatusUnprocessableEntity, body)
	_, _, errs = intErrorTitles(t, "privacy put domain missing confirm", body)
	if !intHasFieldError(errs, "confirmBroadDomain") {
		t.Fatalf("broad domain errors = %#v", errs)
	}
	status, _, body = c.mutate(http.MethodPut, "/api/privacy/exceptions", map[string]any{
		"scope": "global", "type": "sender_domain", "value": "com", "decision": "allow", "confirmBroadDomain": true,
	})
	intExpect(t, "privacy put public suffix", status, http.StatusUnprocessableEntity, body)
	_, _, errs = intErrorTitles(t, "privacy put public suffix", body)
	if !intHasFieldError(errs, "value") {
		t.Fatalf("public suffix errors = %#v", errs)
	}
	status, _, body = c.mutate(http.MethodPut, "/api/privacy/exceptions", map[string]any{
		"scope": "global", "type": "sender_domain", "value": "example.org", "decision": "allow", "confirmBroadDomain": true,
	})
	intExpect(t, "privacy put domain", status, http.StatusOK, body)
	// Mailbox-scoped override for the same resource origin.
	status, _, body = c.mutate(http.MethodPut, "/api/privacy/exceptions", map[string]any{
		"scope": "mailbox", "mailboxId": "mb_work01", "type": "resource_origin", "value": "https://cdn.example.net", "decision": "allow",
	})
	intExpect(t, "privacy put mailbox origin", status, http.StatusOK, body)
	doc = intJSON(t, "privacy put mailbox origin", body)
	if len(intSlice(t, "privacy put mailbox origin", doc, "mailbox")) != 1 {
		t.Fatalf("mailbox exceptions = %#v", doc)
	}
	status, _, body = c.mutate(http.MethodPut, "/api/privacy/exceptions", map[string]any{
		"scope": "global", "type": "resource_origin", "value": "https://cdn.example.net", "decision": "block",
	})
	intExpect(t, "privacy put global origin", status, http.StatusOK, body)
	status, _, body = c.get("/api/privacy/exceptions?mailboxId=mb_work01")
	intExpect(t, "privacy get merged", status, http.StatusOK, body)
	doc = intJSON(t, "privacy get merged", body)
	foundOverride := false
	for _, raw := range intSlice(t, "privacy get merged", doc, "effective") {
		ex := raw.(map[string]any)
		if ex["type"] == "resource_origin" && ex["value"] == "https://cdn.example.net" {
			foundOverride = true
			if ex["decision"] != "allow" || ex["effectiveScope"] != "mailbox" || ex["scope"] != "mailbox" {
				t.Fatalf("effective override = %#v", ex)
			}
		}
	}
	if !foundOverride {
		t.Fatalf("effective list missing merged origin: %#v", doc)
	}
	for _, raw := range intSlice(t, "privacy get merged", doc, "global") {
		ex := raw.(map[string]any)
		if ex["type"] == "resource_origin" && ex["effectiveScope"] != "mailbox" {
			t.Fatalf("global view effectiveScope = %#v", ex)
		}
	}
	status, _, body = c.mutate(http.MethodDelete, "/api/privacy/exceptions?scope=mailbox&mailboxId=mb_work01&type=resource_origin&value=https%3A%2F%2Fcdn.example.net", nil)
	intExpect(t, "privacy delete", status, http.StatusOK, body)
	doc = intJSON(t, "privacy delete", body)
	if len(intSlice(t, "privacy delete", doc, "mailbox")) != 0 {
		t.Fatalf("mailbox exception not deleted: %#v", doc)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/privacy/exceptions/clear", map[string]any{
		"scope": "global", "type": "sender_domain",
	})
	intExpect(t, "privacy clear type", status, http.StatusOK, body)
	doc = intJSON(t, "privacy clear type", body)
	remaining := intSlice(t, "privacy clear type", doc, "global")
	if len(remaining) != 2 {
		// sender + global resource_origin remain; sender_domain removed.
		t.Fatalf("remaining global exceptions = %#v", remaining)
	}
	for _, raw := range remaining {
		if raw.(map[string]any)["type"] == "sender_domain" {
			t.Fatalf("sender_domain was not cleared")
		}
	}
	status, _, body = c.mutate(http.MethodPost, "/api/privacy/exceptions/clear", map[string]any{"scope": "global"})
	intExpect(t, "privacy clear all", status, http.StatusOK, body)
	doc = intJSON(t, "privacy clear all", body)
	if len(intSlice(t, "privacy clear all", doc, "global")) != 0 {
		t.Fatalf("global exceptions not cleared: %#v", doc)
	}

	// --- Instance / network / listener test ---------------------------------
	status, _, body = c.get("/api/instance")
	intExpect(t, "instance get", status, http.StatusOK, body)
	doc = intJSON(t, "instance get", body)
	if listener := intMap(t, "instance get", doc, "listener"); listener["host"] != "127.0.0.1" || listener["port"].(float64) != float64(listenPort) {
		t.Fatalf("instance listener = %#v", listener)
	}
	if intString(t, "instance get", doc, "publicBaseUrl") != publicBase || intString(t, "instance get", doc, "dataDir") != dataDir {
		t.Fatalf("instance public/dataDir = %#v", doc)
	}
	dbView := intMap(t, "instance get", doc, "database")
	if dbView["engine"] != "sqlite" || dbView["sqlitePath"] != sqlitePath {
		t.Fatalf("instance database = %#v", dbView)
	}
	if _, ok := dbView["postgres"]; ok {
		t.Fatalf("sqlite instance exposed postgres config: %#v", dbView)
	}
	if len(intSlice(t, "instance get", doc, "allowlist")) != 0 {
		t.Fatalf("initial allowlist not empty")
	}
	cb := intMap(t, "instance get", doc, "callbacks")
	if cb["gmail"] != publicBase+"/api/oauth/callback/gmail" {
		t.Fatalf("instance callbacks = %#v", cb)
	}
	oauth := intMap(t, "instance get", doc, "oauth")
	gmail := intMap(t, "instance get", oauth, "gmail")
	if gmail["configured"] != false || gmail["hasSecret"] != false {
		t.Fatalf("instance oauth gmail = %#v", gmail)
	}
	if strings.Contains(string(body), "passwordCipher") || strings.Contains(string(body), "caCertPem") {
		t.Fatalf("instance response leaked secret/cert fields")
	}

	status, _, body = c.mutate(http.MethodPost, "/api/instance/public-url/preview", map[string]any{"publicBaseUrl": "https://mail.example.com/"})
	intExpect(t, "public url preview", status, http.StatusOK, body)
	doc = intJSON(t, "public url preview", body)
	if intString(t, "public url preview", doc, "publicBaseUrl") != "https://mail.example.com" {
		t.Fatalf("preview normalized url = %#v", doc)
	}
	if intMap(t, "public url preview", doc, "callbacks")["gmail"] != "https://mail.example.com/api/oauth/callback/gmail" {
		t.Fatalf("preview callbacks = %#v", doc["callbacks"])
	}
	status, _, body = c.mutate(http.MethodPost, "/api/instance/public-url/preview", map[string]any{"publicBaseUrl": "http://example.com"})
	intExpect(t, "public url preview invalid", status, http.StatusUnprocessableEntity, body)
	_, _, errs = intErrorTitles(t, "public url preview invalid", body)
	if !intHasFieldError(errs, "publicBaseUrl") {
		t.Fatalf("public url invalid errors = %#v", errs)
	}

	status, _, body = c.mutateNoCSRF(http.MethodPut, "/api/instance/network", map[string]any{
		"publicBaseUrl": "https://mail.example.com",
	})
	intExpect(t, "instance network no csrf", status, http.StatusForbidden, body)
	status, _, body = c.mutate(http.MethodPut, "/api/instance/network", map[string]any{
		"publicBaseUrl": "https://mail.example.com",
		"privateAllowlist": []map[string]any{
			{"service": "ntfy", "host": "10.0.0.5", "port": 8080},
			{"service": "ntfy", "host": "10.0.0.5", "port": 8080},
		},
	})
	intExpect(t, "instance network put", status, http.StatusOK, body)
	doc = intJSON(t, "instance network put", body)
	if intString(t, "instance network put", doc, "publicBaseUrl") != "https://mail.example.com" {
		t.Fatalf("network publicBaseUrl = %#v", doc["publicBaseUrl"])
	}
	allow := intSlice(t, "instance network put", doc, "allowlist")
	if len(allow) != 1 || allow[0].(map[string]any)["service"] != "ntfy" {
		t.Fatalf("network allowlist = %#v", allow)
	}
	if intMap(t, "instance network put", doc, "callbacks")["graph"] != "https://mail.example.com/api/oauth/callback/outlook" {
		t.Fatalf("network callbacks = %#v", doc["callbacks"])
	}
	status, _, body = c.mutate(http.MethodPut, "/api/instance/network", map[string]any{
		"privateAllowlist": []map[string]any{{"service": "bogus", "host": "bad host", "port": 0}},
	})
	intExpect(t, "instance network invalid", status, http.StatusUnprocessableEntity, body)
	_, _, errs = intErrorTitles(t, "instance network invalid", body)
	if !intHasFieldError(errs, "privateAllowlist[0].service") || !intHasFieldError(errs, "privateAllowlist[0].host") || !intHasFieldError(errs, "privateAllowlist[0].port") {
		t.Fatalf("network validation errors = %#v", errs)
	}

	// Listener test (no listener manager yet uses a direct bind check).
	testPort := intFreePort(t)
	status, _, body = c.mutate(http.MethodPost, "/api/instance/listener/test", map[string]any{"host": "127.0.0.1", "port": testPort})
	intExpect(t, "listener test", status, http.StatusOK, body)
	if !intBool(t, "listener test", intJSON(t, "listener test", body), "ok") {
		t.Fatalf("listener test body = %s", body)
	}
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	busyPort := busy.Addr().(*net.TCPAddr).Port
	status, _, body = c.mutate(http.MethodPost, "/api/instance/listener/test", map[string]any{"host": "127.0.0.1", "port": busyPort})
	intExpect(t, "listener test busy", status, http.StatusConflict, body)
	title, _, _ = intErrorTitles(t, "listener test busy", body)
	if title != "listener_bind_failed" {
		t.Fatalf("busy listener title = %q", title)
	}
	_ = busy.Close()
	status, _, body = c.mutate(http.MethodPost, "/api/instance/listener/test", map[string]any{"host": "127.0.0.1", "port": 70000})
	intExpect(t, "listener test invalid port", status, http.StatusUnprocessableEntity, body)
	_, _, errs = intErrorTitles(t, "listener test invalid port", body)
	if !intHasFieldError(errs, "port") {
		t.Fatalf("invalid listener errors = %#v", errs)
	}

	// --- Fresh-auth gates, data dir, pause/resume ---------------------------
	// Security settings cannot be changed to disable fresh auth without it.
	status, _, body = c.mutate(http.MethodPut, "/api/settings", map[string]any{
		"scope": "global", "ownerId": "global", "values": map[string]any{"security.requireReauthForSensitive": false},
	})
	intExpect(t, "security setting without fresh", status, http.StatusForbidden, body)
	title, _, _ = intErrorTitles(t, "security setting without fresh", body)
	if title != "reauth_required" {
		t.Fatalf("security setting fresh title = %q", title)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/security/master-key/rotate", map[string]any{"mode": "generate"})
	intExpect(t, "rotate without fresh", status, http.StatusForbidden, body)
	title, _, _ = intErrorTitles(t, "rotate without fresh", body)
	if title != "reauth_required" {
		t.Fatalf("fresh gate title = %q", title)
	}
	status, _, body = c.mutate(http.MethodPut, "/api/instance/data-dir", map[string]any{"dataDir": filepath.Join(tmp, "data3")})
	intExpect(t, "data dir without fresh", status, http.StatusForbidden, body)
	title, _, _ = intErrorTitles(t, "data dir without fresh", body)
	if title != "reauth_required" {
		t.Fatalf("data dir fresh gate title = %q", title)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/auth/reauth", map[string]any{"password": "wrong"})
	intExpect(t, "reauth wrong", status, http.StatusUnauthorized, body)
	intWaitFresh(t, c, password)

	newDataDir := filepath.Join(tmp, "data2")
	status, _, body = c.mutate(http.MethodPut, "/api/instance/data-dir", map[string]any{"dataDir": newDataDir})
	intExpect(t, "data dir while running", status, http.StatusConflict, body)
	title, _, _ = intErrorTitles(t, "data dir while running", body)
	if title != "workers_not_paused" {
		t.Fatalf("data dir not paused title = %q", title)
	}
	status, _, body = c.mutateNoCSRF(http.MethodPost, "/api/maintenance/pause-workers", nil)
	intExpect(t, "pause workers no csrf", status, http.StatusForbidden, body)
	status, _, body = c.mutate(http.MethodPost, "/api/maintenance/pause-workers", nil)
	intExpect(t, "pause workers", status, http.StatusOK, body)
	if !intBool(t, "pause workers", intJSON(t, "pause workers", body), "workersPaused") || !rt.Paused() {
		t.Fatalf("runtime not paused")
	}
	status, _, body = c.mutate(http.MethodPut, "/api/instance/data-dir", map[string]any{"dataDir": newDataDir})
	intExpect(t, "data dir relocate", status, http.StatusOK, body)
	doc = intJSON(t, "data dir relocate", body)
	if !intBool(t, "data dir relocate", doc, "ok") || intString(t, "data dir relocate", doc, "dataDir") != newDataDir {
		t.Fatalf("data dir response = %#v", doc)
	}
	if _, ok := doc["filesCopied"].(float64); !ok {
		t.Fatalf("data dir filesCopied missing: %#v", doc)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/maintenance/resume-workers", nil)
	intExpect(t, "resume workers", status, http.StatusOK, body)
	if intBool(t, "resume workers", intJSON(t, "resume workers", body), "workersPaused") || rt.Paused() {
		t.Fatalf("runtime still paused")
	}

	// --- Database test/apply ------------------------------------------------
	status, _, body = c.mutate(http.MethodPost, "/api/database/test", map[string]any{
		"engine": "sqlite", "sqlitePath": sqlitePath,
	})
	intExpect(t, "database test", status, http.StatusOK, body)
	doc = intJSON(t, "database test", body)
	if !intBool(t, "database test", doc, "ok") || len(intSlice(t, "database test", doc, "checks")) == 0 {
		t.Fatalf("database test body = %#v", doc)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/database/test", map[string]any{
		"engine": "postgres", "postgres": map[string]any{"host": "127.0.0.1", "port": 5432, "database": "mail", "user": "mail", "sslMode": "verify-full"},
	})
	intExpect(t, "database test wrong engine", status, http.StatusUnprocessableEntity, body)
	_, _, errs = intErrorTitles(t, "database test wrong engine", body)
	if !intHasFieldError(errs, "engine") {
		t.Fatalf("wrong engine errors = %#v", errs)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/database/apply", map[string]any{
		"engine": "sqlite", "sqlitePath": sqlitePath,
	})
	intExpect(t, "database apply", status, http.StatusOK, body)
	if !rt.Ready() {
		t.Fatalf("runtime not ready after database apply: %s", rt.InitError())
	}
	status, _, body = c.get("/api/session")
	intExpect(t, "session after database apply", status, http.StatusOK, body)
	doc = intJSON(t, "session after database apply", body)
	if !intBool(t, "session after database apply", doc, "authenticated") || intString(t, "session after database apply", doc, "csrfToken") != c.csrf {
		t.Fatalf("session after database apply = %#v", doc)
	}

	// --- Master key rotate/import -------------------------------------------
	status, _, body = c.mutate(http.MethodPost, "/api/security/master-key/rotate", map[string]any{"mode": "bogus"})
	intExpect(t, "rotate bad mode", status, http.StatusUnprocessableEntity, body)
	status, _, body = c.mutate(http.MethodPost, "/api/security/master-key/rotate", map[string]any{"mode": "generate"})
	intExpect(t, "rotate master key", status, http.StatusOK, body)
	doc = intJSON(t, "rotate master key", body)
	if !intBool(t, "rotate master key", doc, "ok") || len(intString(t, "rotate master key", doc, "fingerprint")) != 16 {
		t.Fatalf("rotate response = %#v", doc)
	}
	newKey, err := crypto.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	encodedNewKey, err := crypto.EncodeMasterKey(newKey)
	if err != nil {
		t.Fatal(err)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/security/master-key/import", map[string]any{"masterKey": encodedNewKey})
	intExpect(t, "import differing master key", status, http.StatusConflict, body)
	title, _, _ = intErrorTitles(t, "import differing master key", body)
	if title != "master_key_conflict" {
		t.Fatalf("import differing key title = %q", title)
	}
	if strings.Contains(string(body), encodedNewKey) {
		t.Fatalf("import error echoed master key")
	}
	status, _, body = c.mutate(http.MethodPost, "/api/security/master-key/import", map[string]any{"masterKey": "not-a-valid-key"})
	intExpect(t, "import invalid master key", status, http.StatusUnprocessableEntity, body)
	_, _, errs = intErrorTitles(t, "import invalid master key", body)
	if !intHasFieldError(errs, "masterKey") {
		t.Fatalf("invalid key errors = %#v", errs)
	}

	// --- Status and maintenance ---------------------------------------------
	status, _, body = c.get("/api/status")
	intExpect(t, "status", status, http.StatusOK, body)
	doc = intJSON(t, "status", body)
	if doc["version"] != "test-version" || !intBool(t, "status", doc, "setupComplete") ||
		!intBool(t, "status", doc, "ready") || intBool(t, "status", doc, "workersPaused") {
		t.Fatalf("status root = %#v", doc)
	}
	statusDB := intMap(t, "status", doc, "database")
	if statusDB["engine"] != "sqlite" || !intBool(t, "status/db", statusDB, "healthy") {
		t.Fatalf("status database = %#v", statusDB)
	}
	mailboxes := intSlice(t, "status", doc, "mailboxes")
	foundMailbox := false
	for _, raw := range mailboxes {
		mb := raw.(map[string]any)
		if mb["id"] == "mb_work01" {
			foundMailbox = true
			if mb["name"] != "Work" || mb["provider"] != "imap" || mb["state"] != "paused" {
				t.Fatalf("status mailbox = %#v", mb)
			}
		}
	}
	if !foundMailbox {
		t.Fatalf("status did not include test mailbox: %#v", mailboxes)
	}
	if _, ok := doc["syncStates"].([]any); !ok {
		t.Fatalf("status syncStates missing: %#v", doc["syncStates"])
	}
	cache := intMap(t, "status", doc, "cache")
	if _, ok := cache["messages"].(float64); !ok {
		t.Fatalf("status cache = %#v", cache)
	}
	if _, ok := cache["messageBodies"].(float64); !ok {
		t.Fatalf("status body cache = %#v", cache)
	}
	notif := intMap(t, "status", doc, "notifications")
	if _, ok := notif["pendingJobs"].(float64); !ok {
		t.Fatalf("status notifications = %#v", notif)
	}
	if _, ok := notif["failedJobs"].(float64); !ok {
		t.Fatalf("status notifications failedJobs missing: %#v", notif)
	}
	if strings.Contains(string(body), "cursor") {
		t.Fatalf("status exposed raw sync cursor")
	}

	status, _, body = c.mutate(http.MethodPost, "/api/maintenance/clear-cache", map[string]any{"mailboxId": "mb_work01"})
	intExpect(t, "clear cache", status, http.StatusOK, body)
	doc = intJSON(t, "clear cache", body)
	if _, ok := doc["cleared"].(float64); !ok {
		t.Fatalf("clear cache body = %#v", doc)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/maintenance/rebuild-cache", map[string]any{"mailboxId": "mb_work01"})
	intExpect(t, "rebuild cache", status, http.StatusOK, body)
	if !intBool(t, "rebuild cache", intJSON(t, "rebuild cache", body), "rebuilding") {
		t.Fatalf("rebuild cache response = %s", body)
	}
	status, _, body = c.mutate(http.MethodPost, "/api/maintenance/clear-cache", nil)
	intExpect(t, "clear cache all", status, http.StatusOK, body)
	status, _, body = c.mutate(http.MethodPost, "/api/maintenance/clear-body-cache", map[string]any{"mailboxId": "mb_work01"})
	intExpect(t, "clear body cache", status, http.StatusOK, body)
	doc = intJSON(t, "clear body cache", body)
	if _, ok := doc["cleared"].(float64); !ok {
		t.Fatalf("clear body cache body = %#v", doc)
	}

	// --- Listener manager apply/confirm (real HTTP listener) ----------------
	if err := rt.StartHTTP(ctx, srv.Handler(), ""); err != nil {
		t.Fatalf("StartHTTP: %v", err)
	}
	status, _, body = c.get("/api/instance")
	intExpect(t, "instance with listener", status, http.StatusOK, body)
	doc = intJSON(t, "instance with listener", body)
	if intMap(t, "instance with listener", doc, "listener")["port"].(float64) != float64(listenPort) {
		t.Fatalf("listener manager current listener mismatch: %#v", doc["listener"])
	}
	newListenPort := intFreePort(t)
	status, _, body = c.mutate(http.MethodPost, "/api/instance/listener/apply", map[string]any{"host": "127.0.0.1", "port": newListenPort})
	intExpect(t, "listener apply", status, http.StatusOK, body)
	doc = intJSON(t, "listener apply", body)
	if !intBool(t, "listener apply", doc, "ok") || intString(t, "listener apply", doc, "host") != "127.0.0.1" ||
		intNumber(t, "listener apply", doc, "port") != float64(newListenPort) || intString(t, "listener apply", doc, "url") == "" ||
		intString(t, "listener apply", doc, "deadline") == "" {
		t.Fatalf("listener apply response = %#v", doc)
	}
	if intMap(t, "listener apply", doc, "listener")["port"].(float64) != float64(newListenPort) {
		t.Fatalf("listener apply nested listener = %#v", doc["listener"])
	}
	status, _, body = c.mutate(http.MethodPost, "/api/instance/listener/apply", map[string]any{"host": "127.0.0.1", "port": intFreePort(t)})
	intExpect(t, "listener apply while pending", status, http.StatusConflict, body)
	title, _, _ = intErrorTitles(t, "listener apply while pending", body)
	if title != "listener_pending" {
		t.Fatalf("second apply title = %q", title)
	}
	status, _, body = c.get("/api/instance")
	intExpect(t, "instance pending listener", status, http.StatusOK, body)
	doc = intJSON(t, "instance pending listener", body)
	pending := intMap(t, "instance pending listener", doc, "pendingListener")
	if pending["port"].(float64) != float64(newListenPort) || intString(t, "instance pending listener", pending, "deadline") == "" {
		t.Fatalf("pending listener = %#v", pending)
	}
	status, _, body = c.mutateNoCSRF(http.MethodPost, "/api/instance/listener/confirm", nil)
	intExpect(t, "listener confirm no csrf", status, http.StatusForbidden, body)
	status, _, body = c.mutate(http.MethodPost, "/api/instance/listener/confirm", nil)
	intExpect(t, "listener confirm", status, http.StatusOK, body)
	doc = intJSON(t, "listener confirm", body)
	if intMap(t, "listener confirm", doc, "listener")["port"].(float64) != float64(newListenPort) {
		t.Fatalf("listener confirm listener = %#v", doc)
	}
	status, _, body = c.get("/api/instance")
	intExpect(t, "instance after confirm", status, http.StatusOK, body)
	doc = intJSON(t, "instance after confirm", body)
	if intMap(t, "instance after confirm", doc, "listener")["port"].(float64) != float64(newListenPort) {
		t.Fatalf("instance listener after confirm = %#v", doc["listener"])
	}
	if _, ok := doc["pendingListener"]; ok {
		t.Fatalf("pendingListener still present after confirm: %#v", doc["pendingListener"])
	}
	// Confirm without pending is a conflict.
	status, _, body = c.mutate(http.MethodPost, "/api/instance/listener/confirm", nil)
	intExpect(t, "listener confirm none", status, http.StatusConflict, body)

	// --- Recovery session flows ---------------------------------------------
	rec := newIntTestClient(t, ts.URL, transport, "recovery")
	status, _, body = rec.request(http.MethodPost, "/api/recovery/unlock", map[string]any{"credential": "wrong-credential"}, "", nil)
	intExpect(t, "recovery unlock wrong", status, http.StatusUnauthorized, body)
	status, _, body = rec.request(http.MethodPost, "/api/recovery/unlock", map[string]any{"credential": recoveryCredential}, "", nil)
	intExpect(t, "recovery unlock", status, http.StatusOK, body)
	doc = intJSON(t, "recovery unlock", body)
	rec.csrf = intString(t, "recovery unlock", doc, "csrfToken")
	if rec.csrf == "" {
		t.Fatalf("recovery unlock missing csrf")
	}
	status, _, body = rec.get("/api/session")
	intExpect(t, "recovery session", status, http.StatusOK, body)
	doc = intJSON(t, "recovery session", body)
	if intBool(t, "recovery session", doc, "authenticated") || !intBool(t, "recovery session", doc, "recoveryAuthed") ||
		intString(t, "recovery session", doc, "csrfToken") != rec.csrf {
		t.Fatalf("recovery session state = %#v", doc)
	}
	status, _, body = rec.get("/api/recovery/status")
	intExpect(t, "recovery status", status, http.StatusOK, body)
	doc = intJSON(t, "recovery status", body)
	recDB := intMap(t, "recovery status", doc, "database")
	if recDB["engine"] != "sqlite" || recDB["sqlitePath"] != sqlitePath || intString(t, "recovery status", doc, "installationId") == "" {
		t.Fatalf("recovery status = %#v", doc)
	}
	if strings.Contains(string(body), "password") || strings.Contains(string(body), "cipher") {
		t.Fatalf("recovery status leaked secret field names")
	}
	recReq := map[string]any{
		"database":         map[string]any{"engine": "sqlite", "sqlitePath": sqlitePath},
		"databasePassword": "",
	}
	status, _, body = rec.mutateNoCSRF(http.MethodPost, "/api/recovery/test", recReq)
	intExpect(t, "recovery test no csrf", status, http.StatusForbidden, body)
	status, _, body = rec.mutate(http.MethodPost, "/api/recovery/test", recReq)
	intExpect(t, "recovery test", status, http.StatusOK, body)
	doc = intJSON(t, "recovery test", body)
	if !intBool(t, "recovery test", doc, "ok") || len(intSlice(t, "recovery test", doc, "checks")) == 0 {
		t.Fatalf("recovery test = %#v", doc)
	}
	status, _, body = rec.mutate(http.MethodPost, "/api/recovery/apply", recReq)
	intExpect(t, "recovery apply", status, http.StatusOK, body)
	doc = intJSON(t, "recovery apply", body)
	if !intBool(t, "recovery apply", doc, "ok") || !intBool(t, "recovery apply", doc, "healthy") {
		t.Fatalf("recovery apply = %#v", doc)
	}
	status, _, body = rec.mutate(http.MethodPost, "/api/recovery/master-key", map[string]any{"masterKey": encodedNewKey})
	intExpect(t, "recovery master key conflict", status, http.StatusConflict, body)
	title, _, _ = intErrorTitles(t, "recovery master key conflict", body)
	if title != "master_key_conflict" {
		t.Fatalf("recovery master key conflict title = %q", title)
	}
	if strings.Contains(string(body), encodedNewKey) {
		t.Fatalf("recovery master key error echoed key")
	}

	// --- Logout and CSRF enforcement on logout ------------------------------
	status, _, body = c.mutateNoCSRF(http.MethodPost, "/api/auth/logout", nil)
	intExpect(t, "logout no csrf", status, http.StatusForbidden, body)
	status, _, body = c.mutate(http.MethodPost, "/api/auth/logout", nil)
	intExpect(t, "logout", status, http.StatusOK, body)
	if !intBool(t, "logout", intJSON(t, "logout", body), "ok") {
		t.Fatalf("logout body = %s", body)
	}
	status, _, body = c.get("/api/session")
	intExpect(t, "session after logout", status, http.StatusOK, body)
	if intBool(t, "session after logout", intJSON(t, "session after logout", body), "authenticated") {
		t.Fatalf("still authenticated after logout")
	}
	// Idempotent logout with no session cookie.
	status, _, body = anon.doSafeNoCookieLogout(ts.URL + "/api/auth/logout")
	intExpect(t, "logout idempotent", status, http.StatusOK, body)

	// API 404 JSON envelope sanity.
	status, _, body = anon.get("/api/does-not-exist")
	intExpect(t, "api unknown", status, http.StatusNotFound, body)
	if title, _, _ := intErrorTitles(t, "api unknown", body); title != "not_found" {
		t.Fatalf("api unknown title = %q", title)
	}

	// Session list + revoke flow on a fresh login.
	status, _, body = anon.request(http.MethodPost, "/api/auth/login", map[string]any{"password": password}, "", nil)
	intExpect(t, "second login", status, http.StatusOK, body)
	doc = intJSON(t, "second login", body)
	anon.csrf = intString(t, "second login", doc, "csrfToken")

	// List + revoke another session.
	third := newIntTestClient(t, ts.URL, transport, "third")
	status, _, body = third.request(http.MethodPost, "/api/auth/login", map[string]any{"password": password}, "", nil)
	intExpect(t, "third login", status, http.StatusOK, body)
	thirdDoc := intJSON(t, "third login", body)
	thirdSessionID := intString(t, "third login", thirdDoc, "sessionId")
	status, _, body = anon.get("/api/auth/sessions")
	intExpect(t, "sessions list two", status, http.StatusOK, body)
	doc = intJSON(t, "sessions list two", body)
	list := intSlice(t, "sessions list two", doc, "sessions")
	if len(list) != 2 {
		t.Fatalf("sessions count = %d (%#v)", len(list), list)
	}
	foundThird, foundCurrent := false, false
	for _, raw := range list {
		item := raw.(map[string]any)
		if item["id"] == thirdSessionID {
			foundThird = true
			if item["current"] != false {
				t.Fatalf("third session marked current")
			}
		}
		if item["current"] == true {
			foundCurrent = true
		}
	}
	if !foundThird || !foundCurrent {
		t.Fatalf("sessions list mismatch: %#v", list)
	}
	status, _, body = anon.mutateNoCSRF(http.MethodDelete, "/api/auth/sessions/"+thirdSessionID, nil)
	intExpect(t, "revoke session no csrf", status, http.StatusForbidden, body)
	status, _, body = anon.mutate(http.MethodDelete, "/api/auth/sessions/"+thirdSessionID, nil)
	intExpect(t, "revoke session", status, http.StatusOK, body)
	if !intBool(t, "revoke session", intJSON(t, "revoke session", body), "ok") {
		t.Fatalf("revoke session body = %s", body)
	}
	status, _, body = third.get("/api/auth/sessions")
	intExpect(t, "revoked session denied", status, http.StatusUnauthorized, body)

	status, _, body = anon.mutate(http.MethodPost, "/api/auth/password", map[string]any{
		"currentPassword": password, "newPassword": "new correct horse battery staple",
	})
	intExpect(t, "change password", status, http.StatusOK, body)
	status, _, body = anon.mutate(http.MethodPost, "/api/auth/recovery-credential/renew", map[string]any{
		"currentPassword": "new correct horse battery staple",
	})
	intExpect(t, "renew recovery credential", status, http.StatusOK, body)
	doc = intJSON(t, "renew recovery credential", body)
	if intString(t, "renew recovery credential", doc, "recoveryCredential") == "" {
		t.Fatalf("renew recovery credential empty")
	}
	status, _, body = anon.mutate(http.MethodPost, "/api/auth/password", map[string]any{
		"currentPassword": "wrong", "newPassword": "another correct password value",
	})
	intExpect(t, "change password wrong current", status, http.StatusUnauthorized, body)

	closed = true
	if err := rt.Close(); err != nil {
		t.Errorf("runtime close: %v", err)
	}
}

func (c *intTestClient) doSafeNoCookieLogout(target string) (int, http.Header, []byte) {
	req, err := http.NewRequest(http.MethodPost, target, nil)
	if err != nil {
		c.t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: c.http.Transport, Timeout: time.Second}).Do(req)
	if err != nil {
		c.t.Fatalf("logout idempotent: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, data
}
