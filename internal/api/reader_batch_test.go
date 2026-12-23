package api

import (
	"net/http"
	"testing"

	"mail/internal/domain"
	"mail/internal/settings"
)

func TestRemoteGrantOriginsBatchEndpoint(t *testing.T) {
	env := wrTestNewEnv(t)
	raw := "From: Sender <sender@example.org>\r\n" +
		"To: Owner <owner@example.org>\r\n" +
		"Subject: Batch grant\r\n" +
		"Date: Mon, 01 Jan 2026 00:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		"<html><body>" +
		"<img src=\"https://cdn.example.org/a.png\" alt=\"A\">" +
		"<img src=\"https://static.example.org/b.png\" alt=\"B\">" +
		"<img src=\"https://blocked.example.org/c.png\" alt=\"C\">" +
		"</body></html>\r\n"
	msgID := readerOptionsSeedCachedMessage(t, env, "prov-batch-1", raw)
	if err := env.core.Settings.PutException(env.ctx, settings.ScopeGlobal, "global", domain.PrivacyException{
		Type: "resource_origin", Value: "https://blocked.example.org", Decision: "block",
	}, false); err != nil {
		t.Fatalf("PutException: %v", err)
	}
	path := "/api/messages/" + msgID + "/remote-grant"

	// Invalid batch shapes and malformed origins are rejected before any grant.
	for _, body := range []map[string]any{
		{"origins": []string{"https://cdn.example.org"}, "target": map[string]any{"type": "origin", "origin": "https://cdn.example.org"}},
		{"origins": []string{"https://cdn.example.org"}, "imageIds": []int{1}},
		{"origins": []string{}},
		{"origins": []string{"http://cdn.example.org"}},
	} {
		resp, doc := env.jsonCall(http.MethodPost, path, body, true, env.csrf)
		wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
	}

	resp, doc := env.jsonCall(http.MethodPost, path, map[string]any{
		"origins": []string{
			"https://cdn.example.org",
			"https://cdn.example.org:443",
			"https://static.example.org",
			"https://blocked.example.org",
		},
	}, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusOK)
	failed := wrTestArray(t, doc, "failedOrigins")
	if len(failed) != 1 {
		t.Fatalf("failedOrigins = %#v, want 1", failed)
	}
	failure, ok := failed[0].(map[string]any)
	if !ok || failure["origin"] != "https://blocked.example.org" || failure["reason"] != "blocked_by_exception" {
		t.Fatalf("failedOrigins[0] = %#v", failed[0])
	}
	viewer := wrTestMap(t, doc, "viewer")
	remote := wrTestMap(t, viewer, "remote")
	granted := map[string]bool{}
	for _, item := range wrTestArray(t, remote, "sites") {
		site, _ := item.(map[string]any)
		origin, _ := site["origin"].(string)
		if site["oneTimeGranted"] == true {
			granted[origin] = true
		}
	}
	if !granted["https://cdn.example.org"] || !granted["https://static.example.org"] || granted["https://blocked.example.org"] {
		t.Fatalf("granted sites = %#v", granted)
	}
	for _, item := range wrTestArray(t, remote, "images") {
		img, _ := item.(map[string]any)
		origin, _ := img["origin"].(string)
		switch origin {
		case "https://cdn.example.org", "https://static.example.org":
			if img["blocked"] == true || img["url"] == nil || img["url"] == "" {
				t.Errorf("granted image = %#v", img)
			}
		case "https://blocked.example.org":
			if img["blocked"] != true || img["url"] != nil {
				t.Errorf("blocked image = %#v", img)
			}
		}
	}

	// Revoking clears every origin from the batch, and the single-target form
	// still works with the same endpoint and response shape.
	resp, doc = env.jsonCall(http.MethodDelete, path, nil, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusOK)
	resp, doc = env.jsonCall(http.MethodPost, path, map[string]any{
		"target": map[string]any{"type": "origin", "origin": "https://cdn.example.org"},
	}, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusOK)
	if _, exists := doc["failedOrigins"]; exists {
		t.Fatalf("single-target response unexpectedly has failedOrigins: %#v", doc["failedOrigins"])
	}
	viewer = wrTestMap(t, doc, "viewer")
	remote = wrTestMap(t, viewer, "remote")
	singleGranted := false
	for _, item := range wrTestArray(t, remote, "sites") {
		site, _ := item.(map[string]any)
		if site["origin"] == "https://cdn.example.org" && site["oneTimeGranted"] == true {
			singleGranted = true
		}
	}
	if !singleGranted {
		t.Fatalf("single-target grant did not apply: %#v", remote["sites"])
	}

	// Junk mail still rejects batch grants.
	meta, err := env.core.Store.Messages().GetMessage(env.ctx, msgID)
	if err != nil || meta == nil {
		t.Fatalf("GetMessage: %v", err)
	}
	meta.Junk = true
	if err := env.core.Store.Messages().UpsertMessage(env.ctx, meta); err != nil {
		t.Fatalf("UpsertMessage junk: %v", err)
	}
	resp, doc = env.jsonCall(http.MethodPost, path, map[string]any{
		"origins": []string{"https://cdn.example.org"},
	}, true, env.csrf)
	wrTestWantStatus(t, resp, doc, http.StatusUnprocessableEntity)
	if doc["reason"] != "junk" {
		t.Fatalf("junk batch reason = %#v, want junk", doc["reason"])
	}
}
