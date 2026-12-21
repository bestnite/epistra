package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"mail/internal/domain"
)

func setHeaderIndexState(t *testing.T, e *mailTestEnv, mailboxID string, state map[string]any) {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if err := e.core.Store.Meta().Set(e.ctx, "header.index.state."+mailboxID, string(raw)); err != nil {
		t.Fatalf("set header index state: %v", err)
	}
}

func TestHeaderIndexCompleteListNeedsNoProviderRequest(t *testing.T) {
	e := newMailTestEnv(t)
	now := time.Now().UTC()
	e.insertMailbox("mb_h", "imap", domain.MailboxActive, domain.ProviderConfig{})
	e.addFolder("mb_h", "fld_inbox", "INBOX", "Inbox", domain.FolderInbox, true)
	e.addMessage("mb_h", "h1", "First", "Alice", "alice@example.test", "owner@example.test", []string{"INBOX"}, now.Add(-time.Hour), false, false)
	e.addMessage("mb_h", "h2", "Second", "Bob", "bob@example.test", "owner@example.test", []string{"INBOX"}, now.Add(-2*time.Hour), true, false)
	setHeaderIndexState(t, e, "mb_h", map[string]any{
		"status": "complete", "initialized": true,
		"folders": []map[string]any{{
			"folderId": "INBOX", "name": "Inbox", "role": "inbox",
			"status": "complete", "baselineDone": true, "cursor": "c1",
		}},
	})

	for _, fallback := range []string{"false", "true"} {
		status, _, body := mailTestQueryGet(t, e, "/api/messages", url.Values{
			"mailboxId": {"mb_h"}, "folderId": {"fld_inbox"}, "limit": {"50"}, "threaded": {"true"},
			"fallback": {fallback},
		})
		mailTestWantStatus(t, "complete list", status, http.StatusOK, body)
		doc := mailTestJSON(t, "complete list", body)
		if doc["exhausted"] != true {
			t.Fatalf("fallback=%s exhausted = %v body=%s", fallback, doc["exhausted"], body)
		}
		if doc["source"] != "cache" {
			t.Fatalf("fallback=%s source = %v", fallback, doc["source"])
		}
		if doc["providerErrors"] != nil {
			t.Fatalf("fallback=%s providerErrors = %v", fallback, doc["providerErrors"])
		}
	}

	// Without a completed index the initial page must not claim exhaustion.
	if err := e.core.Store.Meta().Delete(e.ctx, "header.index.state.mb_h"); err != nil {
		t.Fatalf("delete state: %v", err)
	}
	status, _, body := mailTestQueryGet(t, e, "/api/messages", url.Values{
		"mailboxId": {"mb_h"}, "folderId": {"fld_inbox"}, "limit": {"50"},
	})
	mailTestWantStatus(t, "incomplete list", status, http.StatusOK, body)
	if doc := mailTestJSON(t, "incomplete list", body); doc["exhausted"] == true {
		t.Fatalf("incomplete index claimed exhausted: %s", body)
	}
}

func TestHeaderIndexAPIEntryStatusPauseResume(t *testing.T) {
	e := newMailTestEnv(t)
	e.insertMailbox("mb_h", "imap", domain.MailboxActive, domain.ProviderConfig{})
	e.addFolder("mb_h", "fld_inbox", "INBOX", "Inbox", domain.FolderInbox, true)

	status, _, body := e.do(http.MethodGet, "/api/mailboxes/mb_h/header-index", nil, true, false)
	mailTestWantStatus(t, "header index initial", status, http.StatusOK, body)
	doc := mailTestJSON(t, "header index initial", body)
	progress := mailTestObj(t, "initial progress", doc["progress"])
	if progress["status"] != "not_started" {
		t.Fatalf("initial progress = %#v", progress)
	}
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_h/header-index", map[string]any{}, true, true)
	mailTestWantStatus(t, "header index start while paused", status, http.StatusConflict, body)
	if doc := mailTestJSON(t, "start paused", body); doc["title"] != "workers_paused" {
		t.Fatalf("start paused body = %#v", doc)
	}

	e.rt.SetPaused(false)
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_h/header-index", map[string]any{}, true, true)
	e.rt.SetPaused(true)
	mailTestWantStatus(t, "header index start", status, http.StatusOK, body)
	doc = mailTestJSON(t, "header index start", body)
	progress = mailTestObj(t, "start progress", doc["progress"])
	if progress["status"] != "indexing" || progress["foldersTotal"].(float64) != 1 {
		t.Fatalf("start progress = %#v", progress)
	}

	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_h/header-index/pause", nil, true, true)
	mailTestWantStatus(t, "header index pause", status, http.StatusOK, body)
	if progress = mailTestObj(t, "pause progress", mailTestJSON(t, "pause", body)["progress"]); progress["status"] != "paused" {
		t.Fatalf("pause progress = %#v", progress)
	}
	status, _, body = e.do(http.MethodGet, "/api/status", nil, true, false)
	mailTestWantStatus(t, "status with header index", status, http.StatusOK, body)
	doc = mailTestJSON(t, "status with header index", body)
	mailboxes := doc["mailboxes"].([]any)
	if len(mailboxes) != 1 {
		t.Fatalf("status mailboxes = %#v", mailboxes)
	}
	mailbox := mailTestObj(t, "status mailbox", mailboxes[0])
	if mailTestObj(t, "status header index", mailbox["headerIndex"])["status"] != "paused" {
		t.Fatalf("status headerIndex = %#v", mailbox["headerIndex"])
	}
	status, _, body = e.do(http.MethodPost, "/api/mailboxes/mb_h/header-index/resume", nil, true, true)
	mailTestWantStatus(t, "header index resume", status, http.StatusOK, body)
	if progress = mailTestObj(t, "resume progress", mailTestJSON(t, "resume", body)["progress"]); progress["status"] == "paused" {
		t.Fatalf("resume progress = %#v", progress)
	}
}
