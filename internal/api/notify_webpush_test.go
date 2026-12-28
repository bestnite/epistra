package api

import (
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"mail/internal/notifications"
)

func testWebPushKeysPayload(t *testing.T) map[string]string {
	t.Helper()
	_, x, y, err := elliptic.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pub := elliptic.Marshal(elliptic.P256(), x, y)
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return map[string]string{
		"p256dh": base64.RawURLEncoding.EncodeToString(pub),
		"auth":   base64.RawURLEncoding.EncodeToString(secret),
	}
}

func TestNotifyWebPushSubscribeAndUpdateAPI(t *testing.T) {
	f := newNotifyTestFixture(t)
	f.makeFresh(t)
	target := notifyTestTLSServer(t)
	f.allowEndpoint(notifications.KindWebPush, target.URL)

	// The VAPID public key requires an authenticated session and is stable.
	status, _, body := f.anon(http.MethodGet, "/api/notifications/webpush/key", nil)
	notifyTestExpect(t, "key unauth", status, http.StatusUnauthorized, body)
	status, _, body = f.get("/api/notifications/webpush/key")
	notifyTestExpect(t, "key", status, http.StatusOK, body)
	keyDoc := notifyTestDecode(t, "key", body)
	pubKey := notifyTestStr(t, "key", keyDoc, "publicKey")
	if len(pubKey) < 80 {
		t.Fatalf("publicKey too short: %q", pubKey)
	}
	status, _, body = f.get("/api/notifications/webpush/key")
	notifyTestExpect(t, "key again", status, http.StatusOK, body)
	if got := notifyTestStr(t, "key again", notifyTestDecode(t, "key again", body), "publicKey"); got != pubKey {
		t.Fatal("VAPID public key changed between requests")
	}

	keys := testWebPushKeysPayload(t)
	subscribeBody := map[string]any{
		"clientId":    "browser-test-0123456789",
		"name":        "Chrome · Linux",
		"endpoint":    target.URL + "/push?token=abc",
		"keys":        keys,
		"enabled":     true,
		"privacyMax":  "mailbox",
		"titleFormat": "{subject}",
	}
	status, _, body = f.mutateNoCSRF(http.MethodPost, "/api/notifications/webpush/subscribe", subscribeBody)
	notifyTestExpect(t, "subscribe no csrf", status, http.StatusForbidden, body)

	status, _, body = f.mutate(http.MethodPost, "/api/notifications/webpush/subscribe", subscribeBody)
	notifyTestExpect(t, "subscribe", status, http.StatusOK, body)
	doc := notifyTestDecode(t, "subscribe", body)
	destID := notifyTestStr(t, "subscribe", doc, "id")
	if !strings.HasPrefix(destID, "dst_") ||
		notifyTestStr(t, "subscribe", doc, "kind") != notifications.KindWebPush ||
		notifyTestStr(t, "subscribe", doc, "clientId") != "browser-test-0123456789" ||
		!notifyTestBool(t, "subscribe", doc, "enabled") ||
		notifyTestStr(t, "subscribe", doc, "privacyMax") != "mailbox" {
		t.Fatalf("subscribe view = %#v", doc)
	}
	if notifyTestBool(t, "subscribe", doc, "hasToken") || notifyTestBool(t, "subscribe", doc, "hasSecret") {
		t.Fatalf("webpush view exposes secret flags: %#v", doc)
	}
	for _, forbidden := range []string{"token=abc", "secretCiphertext", keys["p256dh"], keys["auth"]} {
		if strings.Contains(string(body), forbidden) {
			t.Fatalf("subscribe response leaked %q: %s", forbidden, body)
		}
	}
	stored, err := f.core.Store.Destinations().GetDestination(f.ctx, destID)
	if err != nil {
		t.Fatalf("get stored webpush destination: %v", err)
	}
	if stored.SecretCiphertext == "" || strings.Contains(stored.SecretCiphertext, keys["p256dh"]) {
		t.Fatalf("webpush secret was not sealed: %q", stored.SecretCiphertext)
	}
	var secret map[string]string
	plain, err := f.core.Cipher.Open(stored.SecretCiphertext, notifications.SecretAAD(stored.ID))
	if err != nil {
		t.Fatalf("open stored webpush secret: %v", err)
	}
	if err := json.Unmarshal(plain, &secret); err != nil {
		t.Fatalf("decode stored webpush secret: %v", err)
	}
	if secret["p256dh"] != keys["p256dh"] || secret["auth"] != keys["auth"] {
		t.Fatalf("stored webpush keys mismatch: %#v", secret)
	}

	// Re-subscribing the same ClientID updates the same destination.
	keys2 := testWebPushKeysPayload(t)
	subscribeUpdate := map[string]any{
		"clientId": "browser-test-0123456789",
		"name":     "Chrome · Linux",
		"endpoint": target.URL + "/push2?token=def",
		"keys":     keys2,
		"enabled":  true,
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/webpush/subscribe", subscribeUpdate)
	notifyTestExpect(t, "resubscribe", status, http.StatusOK, body)
	doc2 := notifyTestDecode(t, "resubscribe", body)
	if notifyTestStr(t, "resubscribe", doc2, "id") != destID {
		t.Fatalf("resubscribe created a new destination: %#v", doc2)
	}
	dests, err := f.core.Store.Destinations().ListDestinations(f.ctx)
	if err != nil {
		t.Fatalf("list destinations: %v", err)
	}
	if len(dests) != 1 {
		t.Fatalf("destinations after resubscribe = %d, want 1", len(dests))
	}

	// Invalid keys and malformed client ids are rejected with field errors.
	badBody := map[string]any{
		"clientId": "short",
		"name":     "Bad",
		"endpoint": target.URL + "/push3",
		"keys":     map[string]string{"p256dh": "bad", "auth": "bad"},
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/webpush/subscribe", badBody)
	notifyTestExpect(t, "bad subscribe", status, http.StatusUnprocessableEntity, body)

	// Browser-owned fields cannot be changed through the generic update API.
	status, _, body = f.mutate(http.MethodPut, "/api/notifications/destinations/"+destID, map[string]any{
		"name": "Renamed", "kind": "webpush", "enabled": false, "privacyMax": "sender", "titleFormat": "{from}",
	})
	notifyTestExpect(t, "update webpush", status, http.StatusOK, body)
	updated := notifyTestDecode(t, "update webpush", body)
	if notifyTestStr(t, "update webpush", updated, "name") != "Renamed" ||
		notifyTestBool(t, "update webpush", updated, "enabled") ||
		notifyTestStr(t, "update webpush", updated, "privacyMax") != "sender" {
		t.Fatalf("updated webpush view = %#v", updated)
	}
	f.makeFresh(t)
	for _, bad := range []map[string]any{
		{"kind": "ntfy", "name": "X", "enabled": true, "privacyMax": "generic"},
		{"endpoint": "https://example.test/other", "name": "X", "enabled": true, "privacyMax": "generic"},
		{"secret": "x", "name": "X", "enabled": true, "privacyMax": "generic"},
	} {
		status, _, body = f.mutate(http.MethodPut, "/api/notifications/destinations/"+destID, bad)
		notifyTestExpect(t, "reject webpush field update", status, http.StatusUnprocessableEntity, body)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/"+destID+"/secret", map[string]any{"clear": true})
	notifyTestExpect(t, "reject webpush secret", status, http.StatusUnprocessableEntity, body)

	// A webpush destination participates in rule references like any other target.
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/rules", map[string]any{
		"enabled": true, "matchFromDomains": []string{"example.test"}, "action": "notify", "destinationIds": []string{destID},
	})
	notifyTestExpect(t, "rule with webpush", status, http.StatusOK, body)

	status, _, body = f.mutate(http.MethodDelete, "/api/notifications/destinations/"+destID, nil)
	notifyTestExpect(t, "delete webpush", status, http.StatusOK, body)
}

func TestNotifyWebPushSubscribeDefaultsToFullDisclosure(t *testing.T) {
	f := newNotifyTestFixture(t)
	f.makeFresh(t)
	target := notifyTestTLSServer(t)
	f.allowEndpoint(notifications.KindWebPush, target.URL)
	status, _, body := f.mutate(http.MethodPost, "/api/notifications/webpush/subscribe", map[string]any{
		"clientId": "browser-default-full-01",
		"name":     "Default browser",
		"endpoint": target.URL + "/push",
		"keys":     testWebPushKeysPayload(t),
	})
	notifyTestExpect(t, "subscribe default", status, http.StatusOK, body)
	doc := notifyTestDecode(t, "subscribe default", body)
	if got := notifyTestStr(t, "subscribe default", doc, "privacyMax"); got != notifications.PrivacyFull {
		t.Fatalf("default privacyMax = %q, want %q", got, notifications.PrivacyFull)
	}
}

func TestNotifyWebPushRejectsPrivateEndpoint(t *testing.T) {
	f := newNotifyTestFixture(t)
	f.makeFresh(t)
	keys := testWebPushKeysPayload(t)
	status, _, body := f.mutate(http.MethodPost, "/api/notifications/webpush/subscribe", map[string]any{
		"clientId": "browser-test-private",
		"name":     "Private",
		"endpoint": "https://127.0.0.1/push",
		"keys":     keys,
		"enabled":  true,
	})
	notifyTestExpect(t, "private webpush endpoint", status, http.StatusUnprocessableEntity, body)
	if !strings.Contains(string(body), "endpoint") {
		t.Fatalf("missing endpoint validation error: %s", body)
	}
}
