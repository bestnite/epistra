package api

import (
	"net/http"
	"strings"
	"testing"

	"mail/internal/domain"
	"mail/internal/notifications"
)

func TestNotifyTelegramDestinationAPI(t *testing.T) {
	f := newNotifyTestFixture(t)
	const token = "123456:ABCdefGHIJKLmnopqrstuvwxyz_012345"
	const rotated = "654321:ZYXwvuTSRQponmlkJIHGfedcba_987654"
	base := map[string]any{
		"name": "Telegram", "kind": "telegram", "enabled": true, "privacyMax": "full",
		"chatId": "-1001234567890", "token": token,
	}

	// A new secret requires fresh authentication.
	status, _, body := f.mutate(http.MethodPost, "/api/notifications/destinations", base)
	notifyTestExpect(t, "create telegram without fresh", status, http.StatusForbidden, body)
	if code := notifyTestErrorCode(t, "create telegram without fresh", body); code != "reauth_required" {
		t.Fatalf("create without fresh code = %q", code)
	}
	f.makeFresh(t)

	// Missing chat id, malformed chat id, missing token and malformed token are
	// all rejected with field errors.
	for _, tc := range []struct {
		name  string
		patch map[string]any
		del   []string
		field string
	}{
		{name: "missing chatId", del: []string{"chatId"}, field: "chatId"},
		{name: "bad chatId", patch: map[string]any{"chatId": "not-a-number"}, field: "chatId"},
		{name: "bad format", patch: map[string]any{"format": "markdown"}, field: "format"},
		{name: "bad thread", patch: map[string]any{"messageThreadId": -3}, field: "messageThreadId"},
		{name: "missing token", del: []string{"token"}, field: "token"},
		{name: "bad token", patch: map[string]any{"token": "not-a-token"}, field: "token"},
	} {
		payload := map[string]any{}
		for k, v := range base {
			payload[k] = v
		}
		for _, k := range tc.del {
			delete(payload, k)
		}
		for k, v := range tc.patch {
			payload[k] = v
		}
		status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations", payload)
		notifyTestExpect(t, "create telegram "+tc.name, status, http.StatusUnprocessableEntity, body)
		fields := notifyTestFieldErrors(t, "create telegram "+tc.name, body)
		if _, ok := fields[tc.field]; !ok {
			t.Fatalf("create %s fields = %v, want %s", tc.name, fields, tc.field)
		}
	}

	// Minimal valid create defaults to HTML, silent delivery and a click link.
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations", base)
	notifyTestExpect(t, "create telegram", status, http.StatusOK, body)
	if strings.Contains(string(body), token) {
		t.Fatalf("create response leaked token: %s", body)
	}
	doc := notifyTestDecode(t, "create telegram", body)
	id := notifyTestStr(t, "create telegram", doc, "id")
	if !strings.HasPrefix(id, "dst_") || notifyTestStr(t, "create telegram", doc, "kind") != "telegram" ||
		notifyTestStr(t, "create telegram", doc, "chatId") != "-1001234567890" ||
		notifyTestStr(t, "create telegram", doc, "format") != "html" ||
		!notifyTestBool(t, "create telegram", doc, "silent") ||
		!notifyTestBool(t, "create telegram", doc, "clickLink") ||
		!notifyTestBool(t, "create telegram", doc, "hasToken") {
		t.Fatalf("telegram view = %#v", doc)
	}

	// Presentation-only edits work without fresh auth after a new login.
	f.loginAgain(t)
	status, _, body = f.mutate(http.MethodPut, "/api/notifications/destinations/"+id, map[string]any{
		"format": "plain", "silent": false,
	})
	notifyTestExpect(t, "update telegram presentation", status, http.StatusOK, body)
	doc = notifyTestDecode(t, "update telegram presentation", body)
	if notifyTestStr(t, "update telegram presentation", doc, "format") != "plain" {
		t.Fatalf("presentation update view = %#v", doc)
	}
	if v, ok := doc["silent"]; ok && v != false {
		t.Fatalf("presentation update silent = %#v, want false or omitted", v)
	}
	// Changing routing identity (chat/topic) requires fresh auth.
	status, _, body = f.mutate(http.MethodPut, "/api/notifications/destinations/"+id, map[string]any{"chatId": "-100999"})
	notifyTestExpect(t, "update telegram chat without fresh", status, http.StatusForbidden, body)
	f.makeFresh(t)
	status, _, body = f.mutate(http.MethodPut, "/api/notifications/destinations/"+id, map[string]any{
		"chatId": "-100999", "messageThreadId": 7,
	})
	notifyTestExpect(t, "update telegram chat", status, http.StatusOK, body)
	doc = notifyTestDecode(t, "update telegram chat", body)
	if notifyTestStr(t, "update telegram chat", doc, "chatId") != "-100999" ||
		notifyTestNum(t, "update telegram chat", doc, "messageThreadId") != 7 {
		t.Fatalf("chat update view = %#v", doc)
	}

	// Telegram tokens can be rotated but not cleared.
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/"+id+"/secret", map[string]any{"token": "bad"})
	notifyTestExpect(t, "rotate invalid telegram token", status, http.StatusUnprocessableEntity, body)
	if fields := notifyTestFieldErrors(t, "rotate invalid telegram token", body); fields["token"] == "" {
		t.Fatalf("rotate invalid token fields = %v", fields)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/"+id+"/secret", map[string]any{"clear": true})
	notifyTestExpect(t, "clear telegram token", status, http.StatusUnprocessableEntity, body)
	if fields := notifyTestFieldErrors(t, "clear telegram token", body); fields["token"] == "" {
		t.Fatalf("clear token fields = %v", fields)
	}
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/destinations/"+id+"/secret", map[string]any{"token": rotated})
	notifyTestExpect(t, "rotate telegram token", status, http.StatusOK, body)
	if strings.Contains(string(body), rotated) || strings.Contains(string(body), token) {
		t.Fatalf("rotate response leaked token: %s", body)
	}
	// The stored secret decrypts to the rotated token, not the old one.
	dest, err := f.core.Store.Destinations().GetDestination(f.ctx, id)
	if err != nil {
		t.Fatalf("get destination: %v", err)
	}
	sec, err := notifyOpenDestinationSecret(f.core, dest)
	if err != nil || sec.Token != rotated {
		t.Fatalf("stored telegram token = %q err=%v", sec.Token, err)
	}

	// Probe endpoint authentication, fresh-auth, validation and sanitized
	// token-shape failure (no network call is made for a malformed token).
	status, _, body = f.anon(http.MethodPost, "/api/notifications/telegram/chats", map[string]any{"token": token})
	notifyTestExpect(t, "probe anonymous", status, http.StatusUnauthorized, body)
	status, _, body = f.mutateNoCSRF(http.MethodPost, "/api/notifications/telegram/chats", map[string]any{"token": token})
	notifyTestExpect(t, "probe no csrf", status, http.StatusForbidden, body)
	f.loginAgain(t)
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/telegram/chats", map[string]any{"token": token})
	notifyTestExpect(t, "probe without fresh", status, http.StatusForbidden, body)
	f.makeFresh(t)
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/telegram/chats", map[string]any{})
	notifyTestExpect(t, "probe empty body", status, http.StatusUnprocessableEntity, body)
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/telegram/chats", map[string]any{"destinationId": "dst_missing"})
	notifyTestExpect(t, "probe missing destination", status, http.StatusNotFound, body)

	ntfy := f.addDestination(&domain.Destination{
		ID: "dst_ntfy_probe", Name: "ntfy", Kind: notifications.KindNtfy, Enabled: true,
		PrivacyMax: notifications.PrivacyFull, Endpoint: "https://ntfy.example", Topic: "alerts",
	})
	status, _, body = f.mutate(http.MethodPost, "/api/notifications/telegram/chats", map[string]any{"destinationId": ntfy.ID})
	notifyTestExpect(t, "probe wrong kind", status, http.StatusUnprocessableEntity, body)
	if fields := notifyTestFieldErrors(t, "probe wrong kind", body); fields["destinationId"] == "" {
		t.Fatalf("probe wrong kind fields = %v", fields)
	}

	status, _, body = f.mutate(http.MethodPost, "/api/notifications/telegram/chats", map[string]any{"token": "bad-token"})
	notifyTestExpect(t, "probe bad token", status, http.StatusOK, body)
	probe := notifyTestDecode(t, "probe bad token", body)
	if notifyTestStr(t, "probe bad token", probe, "error") != "token_invalid" {
		t.Fatalf("probe bad token = %#v", probe)
	}
	if chats, ok := probe["chats"].([]any); !ok || len(chats) != 0 {
		t.Fatalf("probe bad token chats = %#v", probe["chats"])
	}
	if strings.Contains(string(body), "bad-token") {
		t.Fatalf("probe response leaked token: %s", body)
	}
}
