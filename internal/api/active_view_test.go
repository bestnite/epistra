package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func activeViewPutBody(t *testing.T, body any) []byte {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return raw
}

func TestActiveViewAuthAndCSRF(t *testing.T) {
	e := wrTestNewEnv(t)
	body := activeViewPutBody(t, map[string]any{"scope": "unified-inbox"})
	ct := "application/json"

	resp, _ := e.request(http.MethodPut, "/api/active-view/tab-1", bytes.NewReader(body), ct, false, "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("PUT without session status = %d, want 401", resp.StatusCode)
	}

	resp, _ = e.request(http.MethodPut, "/api/active-view/tab-1", bytes.NewReader(body), ct, true, "", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("PUT without CSRF status = %d, want 403", resp.StatusCode)
	}

	resp, _ = e.request(http.MethodDelete, "/api/active-view/tab-1", nil, "", true, "", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("DELETE without CSRF status = %d, want 403", resp.StatusCode)
	}

	resp, _ = e.request(http.MethodDelete, "/api/active-view/tab-1", nil, "", false, e.csrf, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("DELETE without session status = %d, want 401", resp.StatusCode)
	}
	if got := len(e.core.Views.Active()); got != 0 {
		t.Fatalf("views after rejected requests = %d, want 0", got)
	}
}

func TestActiveViewPutDeleteLifecycle(t *testing.T) {
	e := wrTestNewEnv(t)
	ct := "application/json"
	now := time.Now().UTC()
	if err := e.core.Store.Folders().ReplaceFolders(e.ctx, e.mailboxID, []domain.Folder{
		{ID: "folder-1", MailboxID: e.mailboxID, ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, SortOrder: 0, UpdatedAt: now},
		{ID: "folder-2", MailboxID: e.mailboxID, ProviderID: "Sent", Name: "Sent", Role: domain.FolderSent, SortOrder: 1, UpdatedAt: now},
	}); err != nil {
		t.Fatalf("seed folders: %v", err)
	}

	// Unified inbox view.
	resp, raw := e.request(http.MethodPut, "/api/active-view/tab-1",
		bytes.NewReader(activeViewPutBody(t, map[string]any{"scope": "unified-inbox"})), ct, true, e.csrf, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT unified status = %d, want 204; body=%s", resp.StatusCode, raw)
	}
	if len(raw) != 0 {
		t.Fatalf("PUT unified body = %q, want empty", raw)
	}

	// Folder view upsert for a second tab.
	resp, raw = e.request(http.MethodPut, "/api/active-view/tab-2",
		bytes.NewReader(activeViewPutBody(t, map[string]any{
			"scope":     "folder",
			"mailboxId": e.mailboxID,
			"folderId":  "folder-1",
		})), ct, true, e.csrf, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT folder status = %d, want 204; body=%s", resp.StatusCode, raw)
	}

	views := e.core.Views.Active()
	if len(views) != 2 {
		t.Fatalf("Active len = %d, want 2: %+v", len(views), views)
	}
	byID := map[string]struct {
		scope     string
		mailboxID string
		folderID  string
	}{
		views[0].ID: {string(views[0].Scope), views[0].MailboxID, views[0].FolderID},
		views[1].ID: {string(views[1].Scope), views[1].MailboxID, views[1].FolderID},
	}
	if got := byID["tab-1"]; got.scope != "unified-inbox" || got.mailboxID != "" || got.folderID != "" {
		t.Fatalf("tab-1 view = %+v", got)
	}
	if got := byID["tab-2"]; got.scope != "folder" || got.mailboxID != e.mailboxID || got.folderID != "folder-1" {
		t.Fatalf("tab-2 view = %+v", got)
	}

	// Upsert refreshes the same tab's view.
	resp, raw = e.request(http.MethodPut, "/api/active-view/tab-1",
		bytes.NewReader(activeViewPutBody(t, map[string]any{
			"scope":     "folder",
			"mailboxId": e.mailboxID,
			"folderId":  "folder-2",
		})), ct, true, e.csrf, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT upsert status = %d, want 204; body=%s", resp.StatusCode, raw)
	}
	views = e.core.Views.Active()
	if len(views) != 2 {
		t.Fatalf("Active len after upsert = %d, want 2", len(views))
	}

	resp, raw = e.request(http.MethodDelete, "/api/active-view/tab-1", nil, "", true, e.csrf, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204; body=%s", resp.StatusCode, raw)
	}
	views = e.core.Views.Active()
	if len(views) != 1 || views[0].ID != "tab-2" {
		t.Fatalf("views after delete = %+v, want only tab-2", views)
	}
	// Deleting an absent view is idempotent.
	resp, raw = e.request(http.MethodDelete, "/api/active-view/tab-1", nil, "", true, e.csrf, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("repeat DELETE status = %d, want 204; body=%s", resp.StatusCode, raw)
	}
}

func TestActiveViewValidationErrors(t *testing.T) {
	e := wrTestNewEnv(t)
	ct := "application/json"
	cases := []struct {
		name string
		path string
		body string
	}{
		{"unknown scope", "/api/active-view/tab-1", `{"scope":"all"}`},
		{"missing scope", "/api/active-view/tab-1", `{}`},
		{"unified with mailbox", "/api/active-view/tab-1", `{"scope":"unified-inbox","mailboxId":"mb-1"}`},
		{"unified with folder", "/api/active-view/tab-1", `{"scope":"unified-inbox","folderId":"f-1"}`},
		{"folder missing mailbox", "/api/active-view/tab-1", `{"scope":"folder","folderId":"f-1"}`},
		{"folder missing folder", "/api/active-view/tab-1", `{"scope":"folder","mailboxId":"mb-1"}`},
		{"folder unknown mailbox", "/api/active-view/tab-1", `{"scope":"folder","mailboxId":"mb_missing","folderId":"f-1"}`},
		{"folder unknown folder", "/api/active-view/tab-1", `{"scope":"folder","mailboxId":"` + e.mailboxID + `","folderId":"folder-missing"}`},
		{"view id too long", "/api/active-view/" + strings.Repeat("a", 129), `{"scope":"unified-inbox"}`},
		{"invalid JSON", "/api/active-view/tab-1", `{"scope":`},
		{"trailing JSON", "/api/active-view/tab-1", `{"scope":"unified-inbox"}{"scope":"unified-inbox"}`},
		{"unknown field", "/api/active-view/tab-1", `{"scope":"unified-inbox","extra":true}`},
	}
	for _, tc := range cases {
		resp, raw := e.request(http.MethodPut, tc.path, strings.NewReader(tc.body), ct, true, e.csrf, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400; body=%s", tc.name, resp.StatusCode, raw)
			continue
		}
		if tc.name == "view id too long" {
			continue
		}
		var env map[string]any
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Errorf("%s: error body is not JSON: %q", tc.name, raw)
			continue
		}
		if env["title"] != "invalid_input" || env["status"] != float64(400) {
			t.Errorf("%s: error envelope = %#v", tc.name, env)
		}
	}
	if got := len(e.core.Views.Active()); got != 0 {
		t.Fatalf("views after invalid requests = %d, want 0", got)
	}
}

func TestActiveViewBodyTooLarge(t *testing.T) {
	e := wrTestNewEnv(t)
	big := `{"scope":"unified-inbox","pad":"` + strings.Repeat("a", activeViewMaxBodyBytes+64) + `"}`
	resp, raw := e.request(http.MethodPut, "/api/active-view/tab-1", strings.NewReader(big),
		"application/json", true, e.csrf, nil)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized PUT status = %d, want 413; body=%s", resp.StatusCode, raw)
	}
	if got := len(e.core.Views.Active()); got != 0 {
		t.Fatalf("views after oversized request = %d, want 0", got)
	}
}
