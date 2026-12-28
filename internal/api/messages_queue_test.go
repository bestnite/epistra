package api

import (
	"net/http"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestMessagesMutationQueueEnqueueIsImmediateAndIdempotent(t *testing.T) {
	e := newMailTestEnv(t)
	e.insertMailbox("mb_queue", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	e.addFolder("mb_queue", "fld_queue_inbox", "INBOX", "Inbox", domain.FolderInbox, true)
	e.addFolder("mb_queue", "fld_queue_archive", "Archive", "Archive", domain.FolderArchive, true)
	msgID := e.addMessage("mb_queue", "p1", "Subject", "Alice", "alice@example.test", "owner@example.test",
		[]string{"INBOX"}, now, true, false)
	status, _, body := e.do(http.MethodPost, "/api/messages/mutations", map[string]any{
		"requestId": "client-req-1", "ids": []string{msgID}, "op": "read",
	}, true, false)
	mailTestWantStatus(t, "enqueue no csrf", status, http.StatusForbidden, body)
	status, _, body = e.do(http.MethodPost, "/api/messages/mutations", map[string]any{
		"requestId": "client-req-1", "ids": []string{msgID}, "op": "read",
	}, true, true)
	mailTestWantStatus(t, "enqueue read", status, http.StatusAccepted, body)
	doc := mailTestJSON(t, "enqueue read", body)
	results := doc["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results = %#v", doc)
	}
	r0 := mailTestObj(t, "enqueue result", results[0])
	if r0["status"] != "queued" || r0["jobId"] == "" {
		t.Fatalf("queued result = %#v", r0)
	}
	// Enqueue must not update the confirmed cache before provider confirmation.
	meta, err := e.core.Store.Messages().GetMessage(e.ctx, msgID)
	if err != nil || meta == nil || !meta.Unread {
		t.Fatalf("cache changed at enqueue: meta=%+v err=%v", meta, err)
	}
	// Same request id returns the same job without creating another row.
	status, _, body = e.do(http.MethodPost, "/api/messages/mutations", map[string]any{
		"requestId": "client-req-1", "ids": []string{msgID}, "op": "read",
	}, true, true)
	mailTestWantStatus(t, "enqueue idempotent", status, http.StatusAccepted, body)
	doc = mailTestJSON(t, "enqueue idempotent", body)
	r0b := mailTestObj(t, "enqueue idempotent result", doc["results"].([]any)[0])
	if r0b["jobId"] != r0["jobId"] {
		t.Fatalf("idempotent jobId = %v, want %v", r0b["jobId"], r0["jobId"])
	}
	status, _, body = e.do(http.MethodGet, "/api/messages/mutations?mailboxId=mb_queue", nil, true, false)
	mailTestWantStatus(t, "list jobs", status, http.StatusOK, body)
	doc = mailTestJSON(t, "list jobs", body)
	jobs := doc["jobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("jobs = %#v, want 1", doc)
	}
	job := mailTestObj(t, "job", jobs[0])
	if job["state"] != "pending" || job["op"] != "read" || job["messageId"] != msgID {
		t.Fatalf("job = %#v", job)
	}

	// Move resolves the local folder id to the provider folder id at enqueue.
	status, _, body = e.do(http.MethodPost, "/api/messages/mutations", map[string]any{
		"ids": []string{msgID}, "op": "move", "folderId": "fld_queue_archive",
	}, true, true)
	mailTestWantStatus(t, "enqueue move", status, http.StatusAccepted, body)
	status, _, body = e.do(http.MethodGet, "/api/messages/mutations?mailboxId=mb_queue", nil, true, false)
	mailTestWantStatus(t, "list moved job", status, http.StatusOK, body)
	doc = mailTestJSON(t, "list moved job", body)
	foundMove := false
	for _, raw := range doc["jobs"].([]any) {
		item := mailTestObj(t, "moved job", raw)
		if item["op"] == "move" {
			foundMove = true
			if item["folderId"] != "Archive" {
				t.Fatalf("resolved move folder = %v, want Archive", item["folderId"])
			}
		}
	}
	if !foundMove {
		t.Fatalf("move job missing: %#v", doc)
	}

	// Per-message rejections return 200 with the rejected result.
	status, _, body = e.do(http.MethodPost, "/api/messages/mutations", map[string]any{
		"ids": []string{"not-a-message-id"}, "op": "read",
	}, true, true)
	mailTestWantStatus(t, "enqueue rejected", status, http.StatusOK, body)
	doc = mailTestJSON(t, "enqueue rejected", body)
	rej := mailTestObj(t, "rejected result", doc["results"].([]any)[0])
	if rej["status"] != "rejected" || rej["error"] != "invalid_message_id" {
		t.Fatalf("rejected result = %#v", rej)
	}

	// Validation and reauth behavior.
	status, _, body = e.do(http.MethodPost, "/api/messages/mutations", map[string]any{
		"ids": []string{}, "op": "read",
	}, true, true)
	mailTestWantStatus(t, "enqueue empty ids", status, http.StatusUnprocessableEntity, body)
	status, _, body = e.do(http.MethodPost, "/api/messages/mutations", map[string]any{
		"ids": []string{msgID}, "op": "bogus",
	}, true, true)
	mailTestWantStatus(t, "enqueue bad op", status, http.StatusUnprocessableEntity, body)
	e.insertMailbox("mb_reauth", "gmail", domain.MailboxNeedsReauth, domain.ProviderConfig{SentPolicy: "provider"})
	status, _, body = e.do(http.MethodPost, "/api/messages/mutations", map[string]any{
		"ids": []string{domain.MessageID("mb_reauth", "p1")}, "op": "read",
	}, true, true)
	mailTestWantStatus(t, "enqueue reauth", status, http.StatusOK, body)
	doc = mailTestJSON(t, "enqueue reauth", body)
	rej = mailTestObj(t, "reauth result", doc["results"].([]any)[0])
	if rej["status"] != "rejected" || rej["error"] != "reauthorization_required" {
		t.Fatalf("reauth result = %#v", rej)
	}
}
