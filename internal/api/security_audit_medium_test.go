package api

import (
	"net/http"
	"testing"
)

func TestSensitiveSettingsRequireFreshAuth(t *testing.T) {
	e := newMailTestEnv(t)
	e.expireFresh(t)

	for _, tc := range []struct {
		label  string
		method string
		path   string
		body   any
	}{
		{"privacy remote default", http.MethodPut, "/api/settings", map[string]any{
			"scope": "global", "values": map[string]any{"privacy.remoteDefault": "allow"},
		}},
		{"privacy warn links", http.MethodPut, "/api/settings", map[string]any{
			"scope": "global", "values": map[string]any{"privacy.warnSuspiciousLinks": false},
		}},
		{"notifications enabled", http.MethodPut, "/api/settings", map[string]any{
			"scope": "global", "values": map[string]any{"notifications.enabled": true},
		}},
		{"delete privacy", http.MethodDelete, "/api/settings/global/global/privacy.remoteDefault", nil},
		{"reset privacy", http.MethodPost, "/api/settings/reset", map[string]any{
			"scope": "global", "ownerId": "global", "keys": []string{"privacy.remoteDefault"},
		}},
	} {
		status, _, body := e.do(tc.method, tc.path, tc.body, true, true)
		mailTestWantStatus(t, tc.label, status, http.StatusForbidden, body)
		if doc := mailTestJSON(t, tc.label, body); doc["title"] != "reauth_required" {
			t.Fatalf("%s title = %v", tc.label, doc["title"])
		}
	}

	// Ordinary preferences remain editable without fresh authentication.
	status, _, body := e.do(http.MethodPut, "/api/settings", map[string]any{
		"scope": "global", "values": map[string]any{"appearance.theme": "dark"},
	}, true, true)
	mailTestWantStatus(t, "ordinary setting without fresh", status, http.StatusOK, body)
}

func TestMaintenanceRequiresFreshAuth(t *testing.T) {
	e := newMailTestEnv(t)
	e.expireFresh(t)
	for _, tc := range []struct {
		label string
		path  string
	}{
		{"pause workers", "/api/maintenance/pause-workers"},
		{"resume workers", "/api/maintenance/resume-workers"},
		{"clear cache", "/api/maintenance/clear-cache"},
		{"rebuild cache", "/api/maintenance/rebuild-cache"},
		{"clear body cache", "/api/maintenance/clear-body-cache"},
	} {
		status, _, body := e.do(http.MethodPost, tc.path, map[string]any{}, true, true)
		mailTestWantStatus(t, tc.label, status, http.StatusForbidden, body)
		if doc := mailTestJSON(t, tc.label, body); doc["title"] != "reauth_required" {
			t.Fatalf("%s title = %v", tc.label, doc["title"])
		}
	}
}

func TestSensitiveMutationsRequireFreshAuth(t *testing.T) {
	e := newMailTestEnv(t)
	e.expireFresh(t)
	for _, tc := range []struct {
		label  string
		method string
		path   string
		body   any
	}{
		{"archive start", http.MethodPost, "/api/mailboxes/mb_missing/archive/start", map[string]any{"mode": "all"}},
		{"archive pause", http.MethodPost, "/api/mailboxes/mb_missing/archive/pause", nil},
		{"archive resume", http.MethodPost, "/api/mailboxes/mb_missing/archive/resume", nil},
		{"archive dismiss", http.MethodPost, "/api/mailboxes/mb_missing/archive/dismiss", nil},
		{"instance network", http.MethodPut, "/api/instance/network", map[string]any{}},
		{"mailbox test", http.MethodPost, "/api/mailboxes/test", map[string]any{}},
		{"mailbox create", http.MethodPost, "/api/mailboxes", map[string]any{}},
		{"notify rule create", http.MethodPost, "/api/notifications/rules", map[string]any{}},
		{"notify webpush subscribe", http.MethodPost, "/api/notifications/webpush/subscribe", map[string]any{
			"clientId": "browser-test-0123456789",
			"endpoint": "https://push.example.test/sub",
			"keys":     map[string]string{"p256dh": "x", "auth": "y"},
		}},
		{"privacy put", http.MethodPut, "/api/privacy/exceptions", map[string]any{
			"scope": "global", "type": "sender", "value": "alice@example.com", "decision": "allow",
		}},
		{"privacy delete", http.MethodDelete, "/api/privacy/exceptions?scope=global&type=sender&value=a%40example.org", nil},
		{"privacy clear", http.MethodPost, "/api/privacy/exceptions/clear", map[string]any{"scope": "global"}},
	} {
		status, _, body := e.do(tc.method, tc.path, tc.body, true, true)
		mailTestWantStatus(t, tc.label, status, http.StatusForbidden, body)
		if doc := mailTestJSON(t, tc.label, body); doc["title"] != "reauth_required" {
			t.Fatalf("%s title = %v", tc.label, doc["title"])
		}
	}
}
