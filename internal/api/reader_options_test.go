package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/reader"
	"mail/internal/settings"
)

func readerOptionsSetJSON(t *testing.T, env *wrTestEnv, scope settings.Scope, owner string, values map[string]string) {
	t.Helper()
	raw := make(map[string]json.RawMessage, len(values))
	for k, v := range values {
		raw[k] = json.RawMessage(v)
	}
	if err := env.core.Settings.Set(env.ctx, scope, owner, raw); err != nil {
		t.Fatalf("Settings.Set(%s, %s): %v", scope, owner, err)
	}
}

func TestReaderSettingsEffectiveOverridesAndFallback(t *testing.T) {
	env := wrTestNewEnv(t)

	defaults := defaultReaderSettings()
	got := loadReaderSettings(env.ctx, env.core, env.mailboxID)
	if got == nil || *got != defaults {
		t.Fatalf("default readerSettings = %#v, want %#v", got, defaults)
	}
	if fallback := readerSettingsFromSnapshot(nil); fallback != defaults {
		t.Fatalf("nil snapshot readerSettings = %#v, want %#v", fallback, defaults)
	}

	readerOptionsSetJSON(t, env, settings.ScopeGlobal, "global", map[string]string{
		settings.KeyShowUnsubscribe:   `false`,
		settings.KeyShowSummaryAction: `false`,
		settings.KeyAskExternal:       `true`,
		settings.KeyMarkReadPolicy:    `"manual"`,
		settings.KeyMarkReadDelay:     `7`,
		settings.KeyDateFormat:        `"dd/MM/yyyy HH:mm"`,
		settings.KeyReceiptPolicy:     `"ask"`,
		settings.KeySensitiveReauth:   `true`,
	})
	readerOptionsSetJSON(t, env, settings.ScopeMailbox, env.mailboxID, map[string]string{
		settings.KeyShowCodeCopy:   `false`,
		settings.KeyMarkReadPolicy: `"delay"`,
		settings.KeyMarkReadDelay:  `9`,
		settings.KeyWarnLinks:      `false`,
		settings.KeyRelativeDates:  `false`,
		settings.KeyTimeZone:       `"Asia/Shanghai"`,
	})
	if err := env.core.Settings.PutException(env.ctx, settings.ScopeMailbox, env.mailboxID, domain.PrivacyException{
		Type: "sender", Value: "sender@example.org", Decision: "allow",
	}, false); err != nil {
		t.Fatalf("PutException: %v", err)
	}

	want := readerSettings{
		ShowUnsub:         false,
		ShowCode:          false,
		ShowSender:        true,
		ShowSummaryAction: false,
		OneClick:          true,
		CodeDetect:        true,
		MarkReadPolicy:    "delay",
		MarkReadDelay:     9,
		AskExternal:       true,
		WarnLinks:         false,
		ReceiptPolicy:     "ask",
		DateFormat:        "dd/MM/yyyy HH:mm",
		RelativeDates:     false,
		TimeZone:          "Asia/Shanghai",
	}
	got = loadReaderSettings(env.ctx, env.core, env.mailboxID)
	if got == nil || *got != want {
		t.Fatalf("effective readerSettings = %#v, want %#v", got, want)
	}

	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal readerSettings: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode readerSettings: %v", err)
	}
	if len(decoded) != 14 {
		t.Fatalf("readerSettings fields = %d (%s), want 14", len(decoded), raw)
	}
	for _, forbidden := range []string{"requireReauthForSensitive", "exceptions", "privacy.exceptions", "security."} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("readerSettings leaked %q: %s", forbidden, raw)
		}
	}

	if missing := loadReaderSettings(env.ctx, env.core, "mb_missing"); missing != nil {
		t.Fatalf("settings failure should omit readerSettings, got %#v", missing)
	}
	if nilCore := loadReaderSettings(env.ctx, nil, env.mailboxID); nilCore != nil {
		t.Fatalf("nil core should omit readerSettings, got %#v", nilCore)
	}

	sig := parseDraftSignature(json.RawMessage(`"{\"html\":\"<b>H</b>\",\"text\":\"T\"}"`))
	if sig.HTML != "<b>H</b>" || sig.Text != "T" {
		t.Fatalf("string-encoded signature parsed as %#v", sig)
	}
	if sig := parseDraftSignature(json.RawMessage(`null`)); sig.HTML != "" || sig.Text != "" {
		t.Fatalf("null signature parsed as %#v", sig)
	}
}

func TestHasTemporaryGrantDetectsActiveGrantWithoutGrantedSite(t *testing.T) {
	blocked := &reader.Detail{Viewer: reader.Viewer{Remote: reader.RemoteView{
		Blocked: true,
		Sites:   []reader.RemoteSite{{Origin: "https://cdn.example.org", Decision: "block"}},
	}}}
	if hasTemporaryGrant(blocked, false) {
		t.Fatal("viewer without grant should not report temporaryGrant")
	}
	if !hasTemporaryGrant(blocked, true) {
		t.Fatal("active grant should report temporaryGrant even when no site is granted")
	}
	bySite := &reader.Detail{Viewer: reader.Viewer{Remote: reader.RemoteView{
		Sites: []reader.RemoteSite{{Origin: "https://cdn.example.org", OneTimeGranted: true}},
	}}}
	if !hasTemporaryGrant(bySite, false) {
		t.Fatal("granted site should report temporaryGrant")
	}
	byImage := &reader.Detail{Viewer: reader.Viewer{Remote: reader.RemoteView{
		Images: []reader.RemoteImage{{ID: 1, Reason: "one_time_grant"}},
	}}}
	if !hasTemporaryGrant(byImage, false) {
		t.Fatal("one_time_grant image reason should report temporaryGrant")
	}
	if hasTemporaryGrant(nil, false) {
		t.Fatal("nil detail without active grant should not report temporaryGrant")
	}
}

func readerOptionsCacheKey(mailboxID, messageID, providerID string) string {
	mbSum := sha256.Sum256([]byte(mailboxID))
	msgSum := sha256.Sum256([]byte(messageID + "\x00" + providerID))
	return "rc_" + hex.EncodeToString(mbSum[:8]) + "_" + hex.EncodeToString(msgSum[:])
}

func readerOptionsSeedCachedMessage(t *testing.T, env *wrTestEnv, providerID, raw string) string {
	t.Helper()
	now := time.Now().UTC()
	msgID := domain.MessageID(env.mailboxID, providerID)
	meta := &domain.MessageMeta{
		ID:          msgID,
		MailboxID:   env.mailboxID,
		ProviderID:  providerID,
		Subject:     "Cached reader message",
		FromName:    "Sender",
		FromAddress: "sender@example.org",
		To:          []domain.Address{{Name: "Owner", Email: "owner@example.org"}},
		ReceivedAt:  now,
		DateHeader:  now,
		Size:        int64(len(raw)),
		CachedAt:    now,
	}
	if err := env.core.Store.Messages().UpsertMessage(env.ctx, meta); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}

	cacheDir := filepath.Join(filepath.Dir(env.core.Files.Root()), "reader-cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatalf("MkdirAll reader-cache: %v", err)
	}
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write([]byte(raw)); err != nil {
		t.Fatalf("gzip raw: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	sum := sha256.Sum256([]byte(raw))
	header, err := json.Marshal(map[string]any{
		"capabilities": map[string]any{"provider": "gmail", "flags": true, "rawDownload": true},
		"capsOk":       true,
		"rawSha256":    hex.EncodeToString(sum[:]),
		"rawSize":      len(raw),
		"savedAt":      now.UnixMilli(),
	})
	if err != nil {
		t.Fatalf("marshal cache header: %v", err)
	}
	var payload bytes.Buffer
	payload.WriteString("MAILREADERCACHE1\n")
	payload.Write(header)
	payload.WriteByte('\n')
	payload.Write(compressed.Bytes())
	key := readerOptionsCacheKey(env.mailboxID, msgID, providerID)
	if err := os.WriteFile(filepath.Join(cacheDir, key), payload.Bytes(), 0o600); err != nil {
		t.Fatalf("write reader cache: %v", err)
	}
	return msgID
}

func readerOptionsGETJSON(t *testing.T, env *wrTestEnv, path string) (map[string]any, []byte) {
	t.Helper()
	resp, raw := env.request(http.MethodGet, path, nil, "", true, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d body=%s", path, resp.StatusCode, raw)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode GET %s: %v", path, err)
	}
	return doc, raw
}

func TestMessageDetailReaderSettingsAndTemporaryGrant(t *testing.T) {
	env := wrTestNewEnv(t)
	readerOptionsSetJSON(t, env, settings.ScopeGlobal, "global", map[string]string{
		settings.KeyReceiptPolicy: `"ask"`,
		settings.KeyDateFormat:    `"dd/MM/yyyy HH:mm"`,
	})
	readerOptionsSetJSON(t, env, settings.ScopeMailbox, env.mailboxID, map[string]string{
		settings.KeyMarkReadPolicy:  `"manual"`,
		settings.KeyMarkReadDelay:   `11`,
		settings.KeyAskExternal:     `true`,
		settings.KeyShowUnsubscribe: `false`,
	})

	raw := "From: Sender <sender@example.org>\r\n" +
		"To: Owner <owner@example.org>\r\n" +
		"Subject: Cached reader message\r\n" +
		"Date: Mon, 01 Jan 2026 00:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		"<html><body><p>Hello</p><img src=\"https://cdn.example.org/pixel.png\" alt=\"Pixel\"></body></html>\r\n"
	msgID := readerOptionsSeedCachedMessage(t, env, "prov-1", raw)

	doc, _ := readerOptionsGETJSON(t, env, "/api/messages/"+msgID)
	msg := wrTestMap(t, doc, "message")
	if msg["id"] != msgID {
		t.Fatalf("message id = %#v, want %s", msg["id"], msgID)
	}
	_ = wrTestMap(t, doc, "viewer")
	if _, exists := doc["temporaryGrant"]; exists {
		t.Fatalf("temporaryGrant present before grant: %#v", doc["temporaryGrant"])
	}
	rs := wrTestMap(t, doc, "readerSettings")
	wantSettings := map[string]any{
		"showUnsub":         false,
		"showCode":          true,
		"showSender":        true,
		"showSummaryAction": true,
		"oneClick":          true,
		"codeDetect":        true,
		"markReadPolicy":    "manual",
		"markReadDelay":     float64(11),
		"askExternal":       true,
		"warnLinks":         true,
		"receiptPolicy":     "ask",
		"dateFormat":        "dd/MM/yyyy HH:mm",
		"relativeDates":     true,
		"timeZone":          "",
	}
	if !reflect.DeepEqual(rs, wantSettings) {
		t.Fatalf("readerSettings = %#v, want %#v", rs, wantSettings)
	}

	resp, grantDoc := env.jsonCall(http.MethodPost, "/api/messages/"+msgID+"/remote-grant", map[string]any{
		"target": map[string]any{"type": "origin", "origin": "https://cdn.example.org"},
	}, true, env.csrf)
	wrTestWantStatus(t, resp, grantDoc, http.StatusOK)

	doc, _ = readerOptionsGETJSON(t, env, "/api/messages/"+msgID)
	if doc["temporaryGrant"] != true {
		t.Fatalf("temporaryGrant after grant = %#v, want true", doc["temporaryGrant"])
	}

	// Keep the stored grant while making the viewer ineligible (phishing); the
	// grant must still be flagged for revocation even though no site is granted.
	meta, err := env.core.Store.Messages().GetMessage(env.ctx, msgID)
	if err != nil || meta == nil {
		t.Fatalf("GetMessage: %v", err)
	}
	meta.Phishing = true
	if err := env.core.Store.Messages().UpsertMessage(env.ctx, meta); err != nil {
		t.Fatalf("UpsertMessage phishing: %v", err)
	}
	doc, _ = readerOptionsGETJSON(t, env, "/api/messages/"+msgID)
	viewer := wrTestMap(t, doc, "viewer")
	if doc["temporaryGrant"] != true {
		t.Fatalf("temporaryGrant with active grant and no granted site = %#v, want true", doc["temporaryGrant"])
	}
	remote := wrTestMap(t, viewer, "remote")
	if remote["blocked"] != true {
		t.Fatalf("phishing remote blocked = %#v, want true", remote["blocked"])
	}

	meta.Phishing = false
	if err := env.core.Store.Messages().UpsertMessage(env.ctx, meta); err != nil {
		t.Fatalf("UpsertMessage restore: %v", err)
	}
	resp, revokeDoc := env.jsonCall(http.MethodDelete, "/api/messages/"+msgID+"/remote-grant", nil, true, env.csrf)
	wrTestWantStatus(t, resp, revokeDoc, http.StatusOK)
	doc, _ = readerOptionsGETJSON(t, env, "/api/messages/"+msgID)
	if _, exists := doc["temporaryGrant"]; exists {
		t.Fatalf("temporaryGrant still present after revoke: %#v", doc["temporaryGrant"])
	}
}

func TestDraftCreateResponseUploadsSignatureAndCompatibility(t *testing.T) {
	env := wrTestNewEnv(t)

	// Legacy minimal create still returns flat draft fields and adds empty
	// enrichment fields when the queries succeed.
	resp, doc := env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{"mailboxId": env.mailboxID}, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusOK)
	if _, wrapped := doc["draft"]; wrapped {
		t.Fatalf("create response unexpectedly wrapped: %#v", doc)
	}
	if id, _ := doc["id"].(string); id == "" {
		t.Fatalf("created draft missing flat id: %#v", doc)
	}
	if doc["version"] != float64(1) || doc["status"] != "draft" {
		t.Fatalf("created draft flat fields = %#v", doc)
	}
	if uploads := wrTestArray(t, doc, "uploads"); len(uploads) != 0 {
		t.Fatalf("empty draft uploads = %#v, want []", uploads)
	}
	sig := wrTestMap(t, doc, "signature")
	if len(sig) != 2 || sig["html"] != "" || sig["text"] != "" {
		t.Fatalf("default signature = %#v, want empty html/text", sig)
	}

	resp, upDoc := env.upload([][2]string{
		{"mailboxId", env.mailboxID},
		{"inline", "true"},
	}, "pixel.png", "image/png", wrTestPNG(t), true, true, env.csrf)
	wrTestWantStatus(t, resp, upDoc, http.StatusCreated)
	uploadID := wrTestString(t, wrTestMap(t, upDoc, "upload"), "id")

	readerOptionsSetJSON(t, env, settings.ScopeGlobal, "global", map[string]string{
		settings.KeySignature: `{"html":"<p>Global</p>","text":"Global","inlineUploadIds":[]}`,
	})
	readerOptionsSetJSON(t, env, settings.ScopeMailbox, env.mailboxID, map[string]string{
		settings.KeySignature: `{"html":"<p>Mailbox</p>","text":"Mailbox text","inlineUploadIds":[]}`,
	})

	resp, doc = env.jsonCall(http.MethodPost, "/api/drafts", map[string]any{
		"mailboxId":       env.mailboxID,
		"mode":            "rich",
		"subject":         "With upload",
		"to":              []map[string]any{{"email": "alice@example.org"}},
		"bodyHtml":        `<p>Hi</p><img data-upload-id="` + uploadID + `" alt="pixel">`,
		"inlineUploadIds": []string{uploadID},
	}, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusOK)
	if _, wrapped := doc["draft"]; wrapped {
		t.Fatalf("create response unexpectedly wrapped: %#v", doc)
	}
	draftID := wrTestString(t, doc, "id")
	if doc["subject"] != "With upload" || doc["mailboxId"] != env.mailboxID {
		t.Fatalf("created draft flat fields = %#v", doc)
	}
	sig = wrTestMap(t, doc, "signature")
	if len(sig) != 2 || sig["html"] != "<p>Mailbox</p>" || sig["text"] != "Mailbox text" {
		t.Fatalf("effective signature = %#v", sig)
	}
	uploads := wrTestArray(t, doc, "uploads")
	if len(uploads) != 1 {
		t.Fatalf("created draft uploads = %#v, want 1", uploads)
	}
	up, ok := uploads[0].(map[string]any)
	if !ok || up["id"] != uploadID || up["filename"] != "pixel.png" || up["inline"] != true {
		t.Fatalf("created draft upload = %#v", uploads[0])
	}

	resp, getDoc := env.jsonCall(http.MethodGet, "/api/drafts/"+draftID, nil, true, "")
	wrTestWantStatus(t, resp, getDoc, http.StatusOK)
	getUploads := wrTestArray(t, getDoc, "uploads")
	if !reflect.DeepEqual(uploads, getUploads) {
		t.Fatalf("create uploads = %#v, GET draft uploads = %#v", uploads, getUploads)
	}

	// Enrichment failures after a successful create must omit fields instead
	// of turning the create into an error that invites duplicate retries.
	canceled, cancel := context.WithCancel(env.ctx)
	cancel()
	body := wrDraftCreateBody{Draft: domain.Draft{
		ID:        draftID,
		MailboxID: env.mailboxID,
		Version:   1,
		Status:    "draft",
	}}
	enrichDraftCreate(canceled, env.core, &body)
	if body.Uploads != nil || body.Signature != nil {
		t.Fatalf("failed enrichment did not omit fields: %#v", body)
	}
	rawBody, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal create body: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawBody, &decoded); err != nil {
		t.Fatalf("decode create body: %v", err)
	}
	if _, ok := decoded["uploads"]; ok {
		t.Fatalf("failed uploads query should omit field: %s", rawBody)
	}
	if _, ok := decoded["signature"]; ok {
		t.Fatalf("failed signature query should omit field: %s", rawBody)
	}
	if decoded["id"] != draftID || decoded["mailboxId"] != env.mailboxID {
		t.Fatalf("flat draft fields lost on enrichment failure: %s", rawBody)
	}
}
