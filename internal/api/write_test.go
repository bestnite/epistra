package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"mail/internal/app"
	"mail/internal/bootstrap"
	"mail/internal/domain"
	"mail/internal/settings"
)

type wrTestEnv struct {
	t         *testing.T
	ctx       context.Context
	rt        *app.Runtime
	core      *app.Core
	srv       *httptest.Server
	client    *http.Client
	token     string
	csrf      string
	sessionID string
	mailboxID string
}

func wrTestNewEnv(t *testing.T) *wrTestEnv {
	t.Helper()
	ctx := context.Background()
	configDir := t.TempDir()
	out := &bytes.Buffer{}
	rt, err := app.NewRuntime(ctx, app.Options{
		ConfigDir: configDir,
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

	codeRE := regexp.MustCompile(`Mail setup code: (\S+) \(expires `)
	m := codeRE.FindStringSubmatch(out.String())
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
	dbPath := filepath.Join(dataDir, "mail.db")
	val, err := rt.SetupValidate(ctx, setupSess.ID, app.SetupValidateRequest{
		Listener:      bootstrap.ListenerConfig{Host: "127.0.0.1", Port: port},
		PublicBaseURL: "https://mail.example.test",
		DataDir:       dataDir,
		Database:      bootstrap.DBConfig{Engine: "sqlite", SQLitePath: dbPath},
	})
	if err != nil {
		t.Fatalf("SetupValidate: %v", err)
	}
	if val == nil || !val.OK {
		t.Fatalf("SetupValidate not OK: %+v", val)
	}
	if err := rt.SetupActivate(ctx, setupSess.ID); err != nil {
		t.Fatalf("SetupActivate: %v", err)
	}
	rt.SetPaused(true)

	core, err := rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	loginSess, rawToken, err := core.Auth.Login(ctx, password, "127.0.0.1", "api-write-test")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	mailboxID := domain.NewID("mb")
	now := time.Now().UTC()
	if err := core.Store.Mailboxes().CreateMailbox(ctx, &domain.Mailbox{
		ID:          mailboxID,
		Name:        "Test Mailbox",
		Provider:    domain.ProviderGmail,
		Email:       "owner@example.org",
		DisplayName: "Owner",
		SortOrder:   0,
		Config:      domain.ProviderConfig{SentPolicy: "provider"},
		State:       domain.MailboxActive,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	srv := httptest.NewTLSServer(NewServer(rt).Handler())
	failed = false
	t.Cleanup(func() {
		srv.Close()
		_ = rt.Close()
	})
	return &wrTestEnv{
		t:         t,
		ctx:       ctx,
		rt:        rt,
		core:      core,
		srv:       srv,
		client:    srv.Client(),
		token:     rawToken,
		csrf:      loginSess.CSRF,
		sessionID: loginSess.ID,
		mailboxID: mailboxID,
	}
}

func (e *wrTestEnv) request(method, path string, body io.Reader, contentType string, auth bool, csrf string, extra map[string]string) (*http.Response, []byte) {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.ctx, method, e.srv.URL+path, body)
	if err != nil {
		e.t.Fatalf("NewRequest: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if auth {
		req.Header.Set("Cookie", SessionCookieName+"="+e.token)
	}
	if csrf != "" {
		req.Header.Set(CSRFTokenHeader, csrf)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	return resp, data
}

func (e *wrTestEnv) jsonCall(method, path string, body any, auth bool, csrf string) (*http.Response, map[string]any) {
	e.t.Helper()
	var reader io.Reader
	ct := ""
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			e.t.Fatalf("marshal request: %v", err)
		}
		reader = bytes.NewReader(data)
		ct = "application/json"
	}
	resp, raw := e.request(method, path, reader, ct, auth, csrf, nil)
	if len(bytes.TrimSpace(raw)) == 0 {
		return resp, nil
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		e.t.Fatalf("%s %s: decode JSON %q: %v", method, path, string(raw), err)
	}
	return resp, doc
}

func wrTestWantStatus(t *testing.T, resp *http.Response, doc map[string]any, want int) {
	t.Helper()
	if resp.StatusCode != want {
		raw, _ := json.Marshal(doc)
		t.Fatalf("status = %d, want %d; body=%s", resp.StatusCode, want, raw)
	}
}

func wrTestString(t *testing.T, doc map[string]any, key string) string {
	t.Helper()
	v, ok := doc[key].(string)
	if !ok {
		t.Fatalf("field %q is not a string: %#v", key, doc[key])
	}
	return v
}

func wrTestMap(t *testing.T, doc map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := doc[key].(map[string]any)
	if !ok {
		t.Fatalf("field %q is not an object: %#v", key, doc[key])
	}
	return v
}

func wrTestArray(t *testing.T, doc map[string]any, key string) []any {
	t.Helper()
	v, ok := doc[key].([]any)
	if !ok {
		t.Fatalf("field %q is not an array: %#v", key, doc[key])
	}
	return v
}

func wrTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func (e *wrTestEnv) upload(fields [][2]string, filename, fileCT string, data []byte, includeFile bool, auth bool, csrf string) (*http.Response, map[string]any) {
	e.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if includeFile {
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
		h.Set("Content-Type", fileCT)
		part, err := mw.CreatePart(h)
		if err != nil {
			e.t.Fatalf("create file part: %v", err)
		}
		if _, err := part.Write(data); err != nil {
			e.t.Fatalf("write file part: %v", err)
		}
	}
	for _, field := range fields {
		if err := mw.WriteField(field[0], field[1]); err != nil {
			e.t.Fatalf("write field: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		e.t.Fatalf("close multipart: %v", err)
	}
	resp, raw := e.request(http.MethodPost, "/api/uploads", &buf, mw.FormDataContentType(), auth, csrf, nil)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			e.t.Fatalf("decode upload response %q: %v", string(raw), err)
		}
		return resp, doc
	}
	var doc map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			e.t.Fatalf("decode upload error %q: %v", string(raw), err)
		}
	}
	return resp, doc
}

func TestWriteOwnedEndpoints(t *testing.T) {
	env := wrTestNewEnv(t)
	pngData := wrTestPNG(t)

	t.Run("auth and csrf", func(t *testing.T) {
		resp, doc := env.jsonCall(http.MethodGet, "/api/drafts", nil, false, "")
		wrTestWantStatus(t, resp, doc, http.StatusUnauthorized)
		if doc["title"] != "unauthorized" {
			t.Fatalf("unauth title = %#v", doc["title"])
		}

		resp, doc = env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{"mailboxId": env.mailboxID}, false, "")
		wrTestWantStatus(t, resp, doc, http.StatusUnauthorized)

		resp, doc = env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{"mailboxId": env.mailboxID}, true, "")
		wrTestWantStatus(t, resp, doc, http.StatusForbidden)
		if doc["title"] != "csrf_invalid" {
			t.Fatalf("csrf title = %#v", doc["title"])
		}

		resp, doc = env.jsonCall(http.MethodGet, "/api/uploads/upl_missing/content", nil, false, "")
		wrTestWantStatus(t, resp, doc, http.StatusUnauthorized)

		resp, doc = env.jsonCall(http.MethodGet, "/api/drafts/dr_missing", nil, false, "")
		wrTestWantStatus(t, resp, doc, http.StatusUnauthorized)

		resp, doc = env.jsonCall(http.MethodGet, "/api/attempts", nil, false, "")
		wrTestWantStatus(t, resp, doc, http.StatusUnauthorized)

		resp, doc = env.jsonCall(http.MethodPost, "/api/messages/"+validMissingMessageID()+"/remote-grant",
			map[string]any{"target": map[string]any{"type": "origin", "origin": "https://cdn.example.org"}}, true, "")
		wrTestWantStatus(t, resp, doc, http.StatusForbidden)

		resp, upDoc := env.upload([][2]string{{"mailboxId", env.mailboxID}, {"inline", "true"}}, "pixel.png", "image/png", pngData, true, false, "")
		wrTestWantStatus(t, resp, upDoc, http.StatusUnauthorized)

		resp, upDoc = env.upload([][2]string{{"mailboxId", env.mailboxID}, {"inline", "true"}}, "pixel.png", "image/png", pngData, true, true, "")
		wrTestWantStatus(t, resp, upDoc, http.StatusForbidden)
		if upDoc["title"] != "csrf_invalid" {
			t.Fatalf("raw upload csrf title = %#v", upDoc["title"])
		}
	})

	var draftID string
	t.Run("drafts crud and convert", func(t *testing.T) {
		resp, doc := env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
			"mailboxId": env.mailboxID,
			"mode":      "rich",
			"subject":   "Hello",
			"to":        []map[string]any{{"email": "alice@example.org"}},
			"bodyHtml":  "<p><strong>Hi</strong> there</p>",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		if _, wrapped := doc["draft"]; wrapped {
			t.Fatalf("create response unexpectedly wrapped: %#v", doc)
		}
		draftID = wrTestString(t, doc, "id")
		if draftID == "" || doc["version"] != float64(1) {
			t.Fatalf("created draft = %#v", doc)
		}
		_ = wrTestArray(t, doc, "to")
		_ = wrTestArray(t, doc, "cc")
		_ = wrTestArray(t, doc, "bcc")

		resp, doc = env.jsonCall(http.MethodGet, "/api/drafts/"+draftID, nil, true, "")
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		gotDraft := wrTestMap(t, doc, "draft")
		if gotDraft["id"] != draftID {
			t.Fatalf("draft get id = %#v", gotDraft["id"])
		}
		if uploads := wrTestArray(t, doc, "uploads"); len(uploads) != 0 {
			t.Fatalf("new draft uploads = %#v", uploads)
		}

		resp, doc = env.jsonCall(http.MethodGet, "/api/drafts?mailboxId="+env.mailboxID, nil, true, "")
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		list := wrTestArray(t, doc, "drafts")
		found := false
		for _, item := range list {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			_ = wrTestArray(t, entry, "to")
			_ = wrTestArray(t, entry, "bcc")
			if entry["id"] == draftID {
				found = true
			}
		}
		if !found {
			t.Fatalf("draft %s missing from list: %#v", draftID, list)
		}

		resp, doc = env.jsonCall(http.MethodPut, "/api/drafts/"+draftID, map[string]any{
			"expectedVersion": 1,
			"mailboxId":       env.mailboxID,
			"mode":            "rich",
			"subject":         "Hello 2",
			"to":              []map[string]any{{"email": "alice@example.org"}},
			"bodyHtml":        "<p><strong>Hi</strong> there</p>",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		if doc["version"] != float64(2) || doc["subject"] != "Hello 2" {
			t.Fatalf("updated draft = %#v", doc)
		}

		resp, doc = env.jsonCall(http.MethodPut, "/api/drafts/"+draftID, map[string]any{
			"expectedVersion": 1,
			"mailboxId":       env.mailboxID,
			"mode":            "rich",
			"subject":         "stale",
			"to":              []map[string]any{{"email": "alice@example.org"}},
			"bodyHtml":        "<p>stale</p>",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusConflict)
		if doc["title"] != "draft_conflict" {
			t.Fatalf("conflict title = %#v", doc["title"])
		}
		current := wrTestMap(t, doc, "current")
		if current["id"] != draftID || current["version"] != float64(2) {
			t.Fatalf("conflict current = %#v", current)
		}

		resp, doc = env.jsonCall(http.MethodPost, "/api/drafts/"+draftID+"/duplicate", map[string]any{"expectedVersion": 2}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		dup := wrTestMap(t, doc, "draft")
		dupID := wrTestString(t, dup, "id")
		if dupID == "" || dupID == draftID || dup["version"] != float64(1) {
			t.Fatalf("duplicate draft = %#v", dup)
		}

		resp, doc = env.jsonCall(http.MethodPost, "/api/drafts/"+draftID+"/convert-preview", map[string]any{"to": "plain"}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		if doc["mode"] != "plain" {
			t.Fatalf("convert preview mode = %#v", doc["mode"])
		}
		if _, ok := doc["text"].(string); !ok {
			t.Fatalf("convert preview text missing: %#v", doc)
		}
		_ = wrTestArray(t, doc, "lostFormatting")
		_ = wrTestArray(t, doc, "inlineImages")
		_ = wrTestArray(t, doc, "movedAttachmentIds")

		resp, doc = env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
			"mailboxId": env.mailboxID,
			"mode":      "rich",
			"to":        []map[string]any{{"email": "not-an-address"}},
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
		errs := wrTestArray(t, doc, "errors")
		if len(errs) == 0 || errs[0].(map[string]any)["field"] != "to[0]" {
			t.Fatalf("validation errors = %#v", errs)
		}

		resp, doc = env.jsonCall(http.MethodDelete, "/api/drafts/"+dupID, nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		if doc["ok"] != true {
			t.Fatalf("delete draft = %#v", doc)
		}
		resp, doc = env.jsonCall(http.MethodDelete, "/api/drafts/"+dupID, nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusNotFound)
	})

	t.Run("draft from message", func(t *testing.T) {
		resp, doc := env.jsonCall(http.MethodPost, "/api/messages/m_ignored/drafts", map[string]any{
			"action":    "new",
			"mailboxId": env.mailboxID,
			"mode":      "plain",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		if doc["mode"] != "plain" || doc["mailboxId"] != env.mailboxID {
			t.Fatalf("new draft from message = %#v", doc)
		}
		if uploads, ok := doc["uploads"].([]any); !ok || len(uploads) != 0 {
			t.Fatalf("new draft from message uploads = %#v, want an empty array", doc["uploads"])
		}
		newID := wrTestString(t, doc, "id")
		resp, doc = env.jsonCall(http.MethodDelete, "/api/drafts/"+newID, nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)

		resp, doc = env.jsonCall(http.MethodPost, "/api/messages/not-a-message-id/drafts", map[string]any{
			"action": "reply",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
		errs := wrTestArray(t, doc, "errors")
		if len(errs) == 0 || errs[0].(map[string]any)["field"] != "messageId" {
			t.Fatalf("reply invalid id errors = %#v", errs)
		}

		resp, doc = env.jsonCall(http.MethodPost, "/api/messages/m_ignored/drafts", map[string]any{
			"action": "bogus",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
	})

	var inlineUploadID string
	t.Run("uploads content and delete", func(t *testing.T) {
		resp, doc := env.upload([][2]string{
			{"mailboxId", env.mailboxID},
			{"inline", "true"},
		}, "pixel.png", "image/png", pngData, true, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusCreated)
		up := wrTestMap(t, doc, "upload")
		inlineUploadID = wrTestString(t, up, "id")
		if up["inline"] != true || up["contentType"] != "image/png" || up["filename"] != "pixel.png" {
			t.Fatalf("inline upload = %#v", up)
		}
		if _, leaked := up["storageKey"]; leaked {
			t.Fatalf("upload leaked storageKey: %#v", up)
		}
		if up["size"] != float64(len(pngData)) {
			t.Fatalf("upload size = %#v, want %d", up["size"], len(pngData))
		}

		resp, body := env.request(http.MethodGet, "/api/uploads/"+inlineUploadID+"/content", nil, "", true, "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("content status = %d body=%s", resp.StatusCode, string(body))
		}
		if !bytes.Equal(body, pngData) {
			t.Fatalf("content bytes mismatch: got %d want %d", len(body), len(pngData))
		}
		if ct := resp.Header.Get("Content-Type"); ct != "image/png" {
			t.Errorf("content Content-Type = %q", ct)
		}
		if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
			t.Errorf("content Cache-Control = %q", cc)
		}
		if cd := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(strings.ToLower(cd), "inline") || !strings.Contains(cd, "pixel.png") {
			t.Errorf("content Content-Disposition = %q", cd)
		}
		if nosniff := resp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
			t.Errorf("content nosniff = %q", nosniff)
		}

		// Global signature assets may be inline images but never attachments.
		resp, doc = env.upload([][2]string{
			{"mailboxId", "global"},
			{"inline", "true"},
		}, "signature.png", "image/png", pngData, true, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusCreated)
		globalID := wrTestString(t, wrTestMap(t, doc, "upload"), "id")
		resp, body = env.request(http.MethodGet, "/api/uploads/"+globalID+"/content", nil, "", true, "", nil)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(body, pngData) {
			t.Fatalf("global content status = %d len=%d", resp.StatusCode, len(body))
		}
		resp, doc = env.jsonCall(http.MethodDelete, "/api/uploads/"+globalID, nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)

		resp, doc = env.upload([][2]string{
			{"mailboxId", "global"},
			{"inline", "false"},
		}, "global.bin", "application/octet-stream", []byte("binary"), true, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)

		resp, doc = env.upload([][2]string{
			{"mailboxId", env.mailboxID},
			{"inline", "true"},
		}, "x.svg", "image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), true, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
		errs := wrTestArray(t, doc, "errors")
		if len(errs) == 0 || errs[0].(map[string]any)["field"] != "file" {
			t.Fatalf("svg errors = %#v", errs)
		}

		resp, doc = env.upload([][2]string{
			{"mailboxId", env.mailboxID},
			{"inline", "false"},
		}, "notes.txt", "text/plain", []byte("hello attachment"), true, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusCreated)
		att := wrTestMap(t, doc, "upload")
		attID := wrTestString(t, att, "id")
		resp, body = env.request(http.MethodGet, "/api/uploads/"+attID+"/content", nil, "", true, "", nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("non-inline content status = %d body=%s", resp.StatusCode, string(body))
		}

		resp, doc = env.upload([][2]string{{"mailboxId", env.mailboxID}}, "", "", nil, false, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)

		resp, doc = env.upload([][2]string{{"inline", "true"}}, "pixel.png", "image/png", pngData, true, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)

		resp, doc = env.upload([][2]string{{"mailboxId", env.mailboxID}, {"inline", "maybe"}}, "pixel.png", "image/png", pngData, true, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)

		resp, doc = env.jsonCall(http.MethodDelete, "/api/uploads/"+attID, nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		if doc["ok"] != true {
			t.Fatalf("delete upload = %#v", doc)
		}

		// Reference the inline upload from a saved draft, then try to delete it.
		resp, doc = env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
			"mailboxId":       env.mailboxID,
			"mode":            "rich",
			"subject":         "with image",
			"to":              []map[string]any{{"email": "alice@example.org"}},
			"bodyHtml":        `<p><img data-upload-id="` + inlineUploadID + `" alt="pixel"></p>`,
			"inlineUploadIds": []string{inlineUploadID},
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		imgDraftID := wrTestString(t, doc, "id")

		resp, doc = env.jsonCall(http.MethodDelete, "/api/uploads/"+inlineUploadID, nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusConflict)
		if doc["title"] != "upload_in_use" || doc["reason"] != "draft" || doc["uploadId"] != inlineUploadID {
			t.Fatalf("upload in use = %#v", doc)
		}

		// Oversized upload against a 1 MB configured budget.
		resp, doc = env.jsonCall(http.MethodDelete, "/api/drafts/"+imgDraftID, nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		resp, doc = env.jsonCall(http.MethodDelete, "/api/uploads/"+inlineUploadID, nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)

		if err := env.core.Settings.Set(env.ctx, settings.ScopeGlobal, "global", map[string]json.RawMessage{
			settings.KeyUploadBudgetMB: json.RawMessage("1"),
		}); err != nil {
			t.Fatalf("set upload budget: %v", err)
		}
		big := bytes.Repeat([]byte("a"), (1<<20)+1)
		resp, doc = env.upload([][2]string{{"mailboxId", env.mailboxID}, {"inline", "false"}}, "big.bin", "application/octet-stream", big, true, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusRequestEntityTooLarge)
		if doc["title"] != "too_large" || doc["limitMB"] != float64(1) {
			t.Fatalf("oversize response = %#v", doc)
		}
		tooBigForBodyCap := bytes.Repeat([]byte("b"), 3<<20)
		resp, doc = env.upload([][2]string{{"mailboxId", env.mailboxID}, {"inline", "false"}}, "huge.bin", "application/octet-stream", tooBigForBodyCap, true, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusRequestEntityTooLarge)
		if doc["title"] != "too_large" || doc["limitMB"] != float64(1) {
			t.Fatalf("body cap response = %#v", doc)
		}
		if err := env.core.Settings.Set(env.ctx, settings.ScopeGlobal, "global", map[string]json.RawMessage{
			settings.KeyUploadBudgetMB: json.RawMessage("25"),
		}); err != nil {
			t.Fatalf("restore upload budget: %v", err)
		}
	})

	var inlineForSend string
	t.Run("send and attempts", func(t *testing.T) {
		// Missing recipient is rejected before any attempt row is created.
		resp, doc := env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
			"mailboxId": env.mailboxID,
			"mode":      "rich",
			"subject":   "no recipient",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		noToID := wrTestString(t, doc, "id")
		resp, doc = env.jsonCall(http.MethodPost, "/api/drafts/"+noToID+"/send", map[string]any{
			"expectedVersion": 1,
			"idempotencyKey":  "key-no-to",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
		errs := wrTestArray(t, doc, "errors")
		if len(errs) == 0 || errs[0].(map[string]any)["field"] != "to" {
			t.Fatalf("send no recipient errors = %#v", errs)
		}
		resp, doc = env.jsonCall(http.MethodPost, "/api/drafts/"+noToID+"/send", map[string]any{
			"expectedVersion": 1,
			"idempotencyKey":  "",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
		errs = wrTestArray(t, doc, "errors")
		if len(errs) == 0 || errs[0].(map[string]any)["field"] != "idempotencyKey" {
			t.Fatalf("send empty key errors = %#v", errs)
		}
		resp, doc = env.jsonCall(http.MethodDelete, "/api/drafts/"+noToID, nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)

		// Upload an inline image, create a draft referencing it, then make its
		// stored file disappear so send validation reports a missing upload.
		resp, upDoc := env.upload([][2]string{
			{"mailboxId", env.mailboxID},
			{"inline", "true"},
		}, "pixel.png", "image/png", pngData, true, true, env.csrf)
		wrTestWantStatus(t, resp, upDoc, http.StatusCreated)
		inlineForSend = wrTestString(t, wrTestMap(t, upDoc, "upload"), "id")

		resp, doc = env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
			"mailboxId":       env.mailboxID,
			"mode":            "rich",
			"subject":         "send with missing upload",
			"to":              []map[string]any{{"email": "alice@example.org"}},
			"bodyHtml":        `<p><img data-upload-id="` + inlineForSend + `" alt="pixel"></p>`,
			"inlineUploadIds": []string{inlineForSend},
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		sendDraftID := wrTestString(t, doc, "id")

		up, err := env.core.Store.Uploads().GetUpload(env.ctx, inlineForSend)
		if err != nil {
			t.Fatalf("GetUpload: %v", err)
		}
		if err := env.core.Files.Delete(up.StorageKey); err != nil {
			t.Fatalf("delete upload file: %v", err)
		}

		resp, doc = env.jsonCall(http.MethodPost, "/api/drafts/"+sendDraftID+"/send", map[string]any{
			"expectedVersion": 1,
			"idempotencyKey":  "key-missing-upload",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
		errs = wrTestArray(t, doc, "errors")
		if len(errs) == 0 || errs[0].(map[string]any)["field"] != "inlineUploadIds" {
			t.Fatalf("send missing upload errors = %#v", errs)
		}
		if ids := wrTestArray(t, doc, "uploadIds"); len(ids) != 1 || ids[0] != inlineForSend {
			t.Fatalf("send missing upload ids = %#v", doc["uploadIds"])
		}

		resp, doc = env.jsonCall(http.MethodGet, "/api/attempts?draftId="+sendDraftID, nil, true, "")
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		if list := wrTestArray(t, doc, "attempts"); len(list) != 0 {
			t.Fatalf("attempts for rejected draft = %#v", list)
		}

		resp, doc = env.jsonCall(http.MethodGet, "/api/attempts?mailboxId="+env.mailboxID+"&unresolved=true&limit=10", nil, true, "")
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		_ = wrTestArray(t, doc, "attempts")

		resp, doc = env.jsonCall(http.MethodGet, "/api/attempts/att_missing", nil, true, "")
		wrTestWantStatus(t, resp, doc, http.StatusNotFound)

		resp, doc = env.jsonCall(http.MethodPost, "/api/attempts/att_missing/retry", map[string]any{
			"idempotencyKey": "key-retry",
			"confirmUnknown": true,
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusNotFound)

		resp, doc = env.jsonCall(http.MethodDelete, "/api/drafts/"+sendDraftID, nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
	})

	t.Run("attempt shapes and conflicts", func(t *testing.T) {
		resp, doc := env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
			"mailboxId": env.mailboxID,
			"mode":      "rich",
			"subject":   "attempt owner",
			"to":        []map[string]any{{"email": "alice@example.org"}},
			"bodyHtml":  "<p>body</p>",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		attemptDraftID := wrTestString(t, doc, "id")

		now := time.Now().UTC()
		attemptID := domain.NewID("att")
		if err := env.core.Store.Attempts().CreateAttempt(env.ctx, &domain.SendAttempt{
			ID:               attemptID,
			MailboxID:        env.mailboxID,
			DraftID:          attemptDraftID,
			DraftVersion:     1,
			IdempotencyKey:   "key-unknown",
			Status:           "unknown",
			Frozen:           json.RawMessage(`{"raw":"U0VDUkVUQQ==","subject":"sensitive"}`),
			FrozenUploadIDs:  []string{"upl_secret_ref"},
			FailedRecipients: map[string]string{"bob@example.org": "mailbox unavailable"},
			Recipients:       []domain.SendRecipientOutcome{{Address: "alice@example.org", Status: "accepted"}, {Address: "bob@example.org", Status: "rejected", Reason: "550"}},
			Error:            "response lost",
			CreatedAt:        now,
			UpdatedAt:        now,
		}); err != nil {
			t.Fatalf("CreateAttempt: %v", err)
		}

		resp, raw := env.request(http.MethodGet, "/api/attempts/"+attemptID, nil, "", true, "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("attempt get status = %d body=%s", resp.StatusCode, string(raw))
		}
		if bytes.Contains(raw, []byte("U0VDUkVU")) || bytes.Contains(raw, []byte(`"frozen"`)) || bytes.Contains(raw, []byte("upl_secret_ref")) {
			t.Fatalf("attempt response leaked frozen state: %s", string(raw))
		}
		var attemptDoc map[string]any
		if err := json.Unmarshal(raw, &attemptDoc); err != nil {
			t.Fatalf("decode attempt: %v", err)
		}
		attempt := wrTestMap(t, attemptDoc, "attempt")
		if attempt["id"] != attemptID || attempt["status"] != "unknown" || attempt["error"] != "response lost" {
			t.Fatalf("attempt = %#v", attempt)
		}
		if failed := wrTestMap(t, attempt, "failedRecipients"); failed["bob@example.org"] != "mailbox unavailable" {
			t.Fatalf("failedRecipients = %#v", failed)
		}
		if outcomes := wrTestArray(t, attempt, "recipientOutcomes"); len(outcomes) != 2 {
			t.Fatalf("recipientOutcomes = %#v", outcomes)
		}

		resp, doc = env.jsonCall(http.MethodGet, "/api/attempts?draftId="+attemptDraftID, nil, true, "")
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		list := wrTestArray(t, doc, "attempts")
		if len(list) != 1 || list[0].(map[string]any)["id"] != attemptID {
			t.Fatalf("attempt list = %#v", list)
		}

		resp, doc = env.jsonCall(http.MethodPost, "/api/attempts/"+attemptID+"/retry", map[string]any{
			"idempotencyKey": "key-retry-unknown",
			"confirmUnknown": false,
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusConflict)
		if doc["title"] != "confirm_unknown_required" || doc["code"] != "confirm_unknown_required" {
			t.Fatalf("retry unknown conflict = %#v", doc)
		}
		conflictAttempt := wrTestMap(t, doc, "attempt")
		if conflictAttempt["id"] != attemptID {
			t.Fatalf("retry conflict attempt = %#v", conflictAttempt)
		}
		if _, leaked := conflictAttempt["frozen"]; leaked {
			t.Fatalf("retry conflict leaked frozen state: %#v", conflictAttempt)
		}

		// A pending attempt blocks deleting its draft with send_in_progress.
		resp, doc = env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
			"mailboxId": env.mailboxID,
			"mode":      "rich",
			"subject":   "pending owner",
			"to":        []map[string]any{{"email": "alice@example.org"}},
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		pendingDraftID := wrTestString(t, doc, "id")
		pendingAttemptID := domain.NewID("att")
		if err := env.core.Store.Attempts().CreateAttempt(env.ctx, &domain.SendAttempt{
			ID:             pendingAttemptID,
			MailboxID:      env.mailboxID,
			DraftID:        pendingDraftID,
			DraftVersion:   1,
			IdempotencyKey: "key-pending",
			Status:         "pending",
			Frozen:         json.RawMessage(`{"raw":"UFJJVkFURQ=="}`),
			CreatedAt:      now,
			UpdatedAt:      now,
		}); err != nil {
			t.Fatalf("CreateAttempt pending: %v", err)
		}
		resp, doc = env.jsonCall(http.MethodDelete, "/api/drafts/"+pendingDraftID, nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusConflict)
		if doc["title"] != "send_in_progress" || doc["code"] != "send_in_progress" {
			t.Fatalf("delete pending draft = %#v", doc)
		}
		pendingAttempt := wrTestMap(t, doc, "attempt")
		if pendingAttempt["id"] != pendingAttemptID {
			t.Fatalf("delete pending attempt = %#v", pendingAttempt)
		}
		if _, leaked := pendingAttempt["frozen"]; leaked {
			t.Fatalf("delete conflict leaked frozen state: %#v", pendingAttempt)
		}
		if err := env.core.Store.Attempts().DeleteAttemptsByMailbox(env.ctx, env.mailboxID); err != nil {
			t.Fatalf("cleanup attempts: %v", err)
		}
	})

	t.Run("reader actions", func(t *testing.T) {
		msgID := validMissingMessageID()

		resp, doc := env.jsonCall(http.MethodPost, "/api/messages/"+msgID+"/remote-grant", map[string]any{
			"target": map[string]any{"type": "origin", "origin": "https://cdn.example.org"},
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusNotFound)

		resp, doc = env.jsonCall(http.MethodDelete, "/api/messages/"+msgID+"/remote-grant", nil, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		if doc["ok"] != true {
			t.Fatalf("remote revoke = %#v", doc)
		}

		resp, doc = env.jsonCall(http.MethodPost, "/api/messages/"+msgID+"/unsubscribe/prepare", map[string]any{
			"method": "https",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusNotFound)

		resp, doc = env.jsonCall(http.MethodPost, "/api/unsubscribe/act_missing/confirm", map[string]any{}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
		if doc["reason"] != "unknown_action" || doc["code"] != "unknown_action" {
			t.Fatalf("unknown action response = %#v", doc)
		}

		resp, doc = env.jsonCall(http.MethodGet, "/api/messages/"+msgID+"/unsubscribe/attempts", nil, true, "")
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		if list := wrTestArray(t, doc, "attempts"); len(list) != 0 {
			t.Fatalf("unsubscribe attempts = %#v", list)
		}

		resp, doc = env.jsonCall(http.MethodPost, "/api/messages/"+msgID+"/receipt", map[string]any{
			"decision": "decline",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusOK)
		if doc["status"] != "declined" {
			t.Fatalf("receipt decline = %#v", doc)
		}

		if err := env.core.Settings.Set(env.ctx, settings.ScopeGlobal, "global", map[string]json.RawMessage{
			settings.KeyReceiptPolicy: json.RawMessage(`"ask"`),
		}); err != nil {
			t.Fatalf("set receipt policy: %v", err)
		}
		resp, doc = env.jsonCall(http.MethodPost, "/api/messages/"+msgID+"/receipt", map[string]any{
			"decision": "send",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusNotFound)

		resp, doc = env.jsonCall(http.MethodPost, "/api/messages/"+msgID+"/receipt", map[string]any{
			"decision": "bogus",
		}, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
		if doc["reason"] != "invalid_decision" {
			t.Fatalf("receipt invalid decision = %#v", doc)
		}
	})
}

func validMissingMessageID() string {
	return domain.MessageID("mb_missing_mailbox", "provider-message-1")
}
