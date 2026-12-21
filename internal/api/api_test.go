package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"mail/internal/auth"
	"mail/internal/compose"
	"mail/internal/domain"
	"mail/internal/reader"
	"mail/internal/sync"
)

func apiTestDecode(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode JSON %q: %v", string(body), err)
	}
	return out
}

func TestOpenAPISpecContainsOperations(t *testing.T) {
	spec, err := OpenAPISpec("test-version")
	if err != nil {
		t.Fatalf("OpenAPISpec: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatalf("spec is not JSON: %v", err)
	}
	info, _ := doc["info"].(map[string]any)
	if info["title"] != "Mail API" || info["version"] != "test-version" {
		t.Fatalf("unexpected info: %#v", info)
	}
	paths, _ := doc["paths"].(map[string]any)
	for _, want := range []string{
		"/api/setup/status", "/api/setup/unlock", "/api/setup/password",
		"/api/setup/validate", "/api/setup/master-key", "/api/setup/activate",
		"/api/auth/login", "/api/auth/logout", "/api/session",
		"/api/auth/reauth", "/api/auth/password", "/api/auth/sessions",
		"/api/auth/sessions/{id}", "/api/auth/recovery-credential/renew",
		"/api/auth/mfa", "/api/auth/totp/setup", "/api/auth/totp/enable",
		"/api/auth/totp/disable", "/api/auth/passkey/login/begin",
		"/api/auth/passkey/login/finish", "/api/auth/passkey/register/begin",
		"/api/auth/passkey/register/finish", "/api/auth/passkeys/{id}",
		"/api/recovery/unlock", "/api/recovery/status", "/api/recovery/test",
		"/api/recovery/apply", "/api/recovery/master-key",
		"/api/settings", "/api/settings/reset", "/api/settings/export",
		"/api/settings/import/preview", "/api/settings/import",
		"/api/settings/{scope}/{ownerId}/{key}",
		"/api/privacy/exceptions", "/api/privacy/exceptions/clear",
		"/api/instance", "/api/instance/network",
		"/api/instance/listener/test", "/api/instance/listener/apply",
		"/api/instance/listener/confirm", "/api/instance/data-dir",
		"/api/database/test", "/api/database/apply",
		"/api/status", "/api/maintenance/pause-workers",
		"/api/maintenance/resume-workers", "/api/maintenance/clear-cache",
		"/api/maintenance/rebuild-cache", "/api/maintenance/clear-body-cache",
		"/api/security/master-key/rotate",
		"/api/security/master-key/import",
	} {
		item, ok := paths[want].(map[string]any)
		if !ok || len(item) == 0 {
			t.Errorf("OpenAPI spec missing path %s", want)
		}
	}
	if bytes.Contains(spec, []byte(`"$schema"`)) {
		t.Errorf("schema link transformer should be disabled")
	}
}

func TestSPAFallbackAndAPI404(t *testing.T) {
	assets := fstest.MapFS{
		"index.html":           {Data: []byte("<!doctype html><div id=app></div>")},
		"assets/app-abc123.js": {Data: []byte("console.log('ok')")},
		"logo.svg":             {Data: []byte("<svg></svg>")},
	}
	handler := NewServerWithAssets(nil, assets).Handler()

	do := func(method, target, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Browser navigation to an SPA route serves index.html.
	rec := do(http.MethodGet, "/settings/connections", "text/html,application/xhtml+xml")
	if rec.Code != http.StatusOK {
		t.Fatalf("SPA navigation status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "id=app") {
		t.Fatalf("SPA body = %q", rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "no-cache") {
		t.Errorf("index Cache-Control = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "no-transform") {
		t.Errorf("index Cache-Control = %q, want no-transform", got)
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("index missing CSP")
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("index missing nosniff")
	}

	// Existing hashed asset is served with immutable caching.
	rec = do(http.MethodGet, "/assets/app-abc123.js", "*/*")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "console.log") {
		t.Fatalf("asset response = %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Errorf("asset Cache-Control = %q", got)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Errorf("asset Content-Type = %q", ct)
	}

	// Missing asset with extension must never return index.html.
	rec = do(http.MethodGet, "/assets/missing-xyz.js", "text/html")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing asset status = %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "id=app") {
		t.Errorf("missing asset served index")
	}

	rec = do(http.MethodGet, "/favicon.ico", "text/html")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing favicon status = %d, want 404", rec.Code)
	}

	// Unknown API paths always return JSON 404, never the SPA.
	rec = do(http.MethodGet, "/api/unknown", "text/html")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown API status = %d, want 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("unknown API content-type = %q", ct)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("unknown API Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
	if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("unknown API CSP = %q", rec.Header().Get("Content-Security-Policy"))
	}
	body := apiTestDecode(t, rec.Body.Bytes())
	if body["title"] != "not_found" || body["status"].(float64) != 404 {
		t.Errorf("unknown API body = %#v", body)
	}

	// /open links are handled by raw routes (which other API files register);
	// they must never fall through to the SPA index.
	rec = do(http.MethodGet, "/open", "text/html")
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "id=app") {
		t.Fatalf("/open fallback status = %d body=%q", rec.Code, rec.Body.String())
	}

	// Non-HTML navigation does not receive index.html.
	rec = do(http.MethodGet, "/settings", "application/json")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-HTML navigation status = %d, want 404", rec.Code)
	}

	// Existing directory is never listed.
	rec = do(http.MethodGet, "/assets/", "text/html")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("directory status = %d, want 404", rec.Code)
	}

	// Nil assets: navigation is a 404.
	req := httptest.NewRequest(http.MethodGet, "/settings", nil)
	req.Header.Set("Accept", "text/html")
	nilRec := httptest.NewRecorder()
	NewServer(nil).Handler().ServeHTTP(nilRec, req)
	if nilRec.Code != http.StatusNotFound {
		t.Fatalf("nil assets status = %d, want 404", nilRec.Code)
	}
}

func TestErrorMapping(t *testing.T) {
	asEnv := func(t *testing.T, err error) *ErrorEnvelope {
		t.Helper()
		mapped := MapError(err)
		env, ok := mapped.(*ErrorEnvelope)
		if !ok {
			t.Fatalf("MapError(%T) = %T, want *ErrorEnvelope", err, mapped)
		}
		return env
	}

	cases := []struct {
		name   string
		err    error
		status int
		title  string
	}{
		{"validation", &domain.ValidationError{Fields: []domain.FieldError{{Field: "password", Message: "too short"}}}, 422, "validation_failed"},
		{"fresh auth", &auth.FreshAuthError{}, 403, "reauth_required"},
		{"fresh auth wrapped", errors.Join(domain.ErrForbidden, &auth.FreshAuthError{Reason: "reauth_required"}), 403, "reauth_required"},
		{"not found", domain.ErrNotFound, 404, "not_found"},
		{"unauthorized", errors.New("x"), 500, "internal_error"},
		{"forbidden", domain.ErrForbidden, 403, "forbidden"},
		{"conflict", domain.ErrConflict, 409, "conflict"},
		{"invalid", domain.ErrInvalid, 400, "invalid_input"},
		{"too large", domain.ErrTooLarge, 413, "too_large"},
		{"unsupported", domain.ErrUnsupported, 422, "unsupported"},
		{"unavailable", domain.ErrUnavailable, 503, "unavailable"},
		{"rate limited", domain.ErrRateLimited, 429, "rate_limited"},
		{"deadline", context.DeadlineExceeded, 504, "timeout"},
		{"canceled", context.Canceled, 504, "timeout"},
		{"sync paused", &sync.SyncError{Category: "paused"}, 409, "workers_paused"},
		{"sync timeout", &sync.SyncError{Category: "timeout"}, 504, "timeout"},
		{"sync other", &sync.SyncError{Category: "network"}, 503, "unavailable"},
		{"reader unsupported", &reader.ReasonError{Sentinel: domain.ErrUnsupported, Reason: "not_capable", Message: "provider cannot verify"}, 422, "unsupported"},
		{"draft conflict", &compose.DraftConflictError{Current: &domain.Draft{ID: "dr_1", Version: 3}}, 409, "draft_conflict"},
		{"send conflict", &compose.SendConflictError{Code: compose.SendConflictInProgress, Attempt: &domain.SendAttempt{ID: "att_1"}}, 409, "send_in_progress"},
		{"too large compose", &compose.TooLargeError{LimitMB: 25}, 413, "too_large"},
		{"upload in use", &compose.UploadInUseError{UploadID: "u1", Reason: "draft"}, 409, "upload_in_use"},
		{"upload ref", &compose.UploadRefError{Reason: compose.ErrUploadMissing, UploadIDs: []string{"u1"}, Field: "attachmentIds", Detail: "missing file"}, 422, "validation_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := asEnv(t, tc.err)
			if env.Status != tc.status || env.Title != tc.title {
				t.Fatalf("got status=%d title=%q, want %d %q", env.Status, env.Title, tc.status, tc.title)
			}
			if len(env.Errors) > 0 && env.Errors[0].Field != "" && strings.HasPrefix(env.Errors[0].Field, "body.") {
				t.Errorf("field was not normalized: %q", env.Errors[0].Field)
			}
		})
	}

	// Validation error shape.
	env := asEnv(t, ValidationError([]domain.FieldError{{Field: "name", Message: "required"}}))
	if len(env.Errors) != 1 || env.Errors[0].Field != "name" || env.Errors[0].Message != "required" {
		t.Fatalf("validation errors = %#v", env.Errors)
	}

	// Rate limit carries Retry-After and sanitizes.
	rl := asEnv(t, &auth.RateLimitError{RetryAfter: 90 * time.Second})
	if rl.Status != 429 || rl.GetHeaders().Get("Retry-After") != "90" {
		t.Fatalf("rate limit envelope = %d headers=%v", rl.Status, rl.GetHeaders())
	}

	// Conflict extras survive JSON marshaling.
	raw, err := json.Marshal(asEnv(t, &compose.DraftConflictError{Current: &domain.Draft{ID: "draft_abc", Version: 4}}))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["title"] != "draft_conflict" {
		t.Errorf("draft conflict json = %s", raw)
	}
	current, _ := doc["current"].(map[string]any)
	if current["id"] != "draft_abc" {
		t.Errorf("draft current missing: %s", raw)
	}

	// Unknown errors never leak their text or wrapped causes.
	secretErr := errors.New("boom token=SUPERSECRET")
	env = asEnv(t, secretErr)
	raw, _ = json.Marshal(env)
	if strings.Contains(string(raw), "SUPERSECRET") || strings.Contains(string(raw), "boom") {
		t.Errorf("unknown error leaked detail: %s", raw)
	}
	if env.Code != "internal_error" || env.Detail != "internal server error" {
		t.Errorf("unknown error envelope = %#v", env)
	}
}

func TestHumaValidationErrorNormalization(t *testing.T) {
	// Build a minimal Huma server with our error override to exercise the
	// request validation path directly.
	srv := NewServer(nil)
	handler := srv.Handler()
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"password": 123}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnprocessableEntity && rec.Code != http.StatusBadRequest {
		t.Fatalf("type-mismatch status = %d body=%s", rec.Code, rec.Body.String())
	}
	doc := apiTestDecode(t, rec.Body.Bytes())
	if doc["title"] != "validation_failed" && doc["title"] != "invalid_input" {
		t.Errorf("validation title = %v body=%s", doc["title"], rec.Body.String())
	}
	errs, _ := doc["errors"].([]any)
	if len(errs) == 0 {
		t.Fatalf("validation response missing errors: %s", rec.Body.String())
	}
	first, _ := errs[0].(map[string]any)
	if _, ok := first["field"]; !ok {
		t.Errorf("validation error missing field: %#v", first)
	}
	if _, ok := first["message"]; !ok {
		t.Errorf("validation error missing message: %#v", first)
	}
	if strings.HasPrefix(first["field"].(string), "body.") {
		t.Errorf("field not normalized: %v", first["field"])
	}

	// Malformed JSON body must not echo its raw bytes (which could hold a
	// password) back in an error detail.
	bad := `{"password":"SECRET_PASSWORD_SHOULD_NOT_ECHO`
	req = httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(bad))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed JSON status = %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "SECRET_PASSWORD_SHOULD_NOT_ECHO") {
		t.Errorf("malformed body echoed in error: %s", rec.Body.String())
	}
}

func TestRawRouteWriteAPIError(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteAPIError(rec, &auth.RateLimitError{RetryAfter: 10 * time.Second})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Errorf("missing Retry-After")
	}
	if rec.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Errorf("content-type = %q", rec.Header().Get("Content-Type"))
	}
}

func TestRequestBodyLimit(t *testing.T) {
	handler := NewServer(nil).Handler()
	big := `{"password":"` + strings.Repeat("a", int(MaxRequestBodyBytes)+256) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d body=%.200s", rec.Code, rec.Body.String())
	}
	doc := apiTestDecode(t, rec.Body.Bytes())
	if doc["title"] != "too_large" {
		t.Errorf("oversized body title = %#v", doc["title"])
	}
	if strings.Contains(rec.Body.String(), "aaaaaaaa") {
		t.Errorf("oversized body error echoed request bytes")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("oversized body Cache-Control = %q", rec.Header().Get("Cache-Control"))
	}
}

func TestOpenAPIDocumentServedByHuma(t *testing.T) {
	handler := NewServer(nil).Handler()
	req := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/openapi.json status = %d body=%.300s", rec.Code, rec.Body.String())
	}
	doc := apiTestDecode(t, rec.Body.Bytes())
	if _, ok := doc["paths"].(map[string]any); !ok {
		t.Fatalf("/openapi.json has no paths object")
	}
	if _, exists := doc["$schema"]; exists {
		t.Errorf("/openapi.json contains forbidden $schema key")
	}
}
