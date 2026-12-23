package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
	"time"

	"mail/internal/domain"
)

func addStatusTestDraft(t *testing.T, e *mailTestEnv, id, mailboxID, status string, at time.Time) {
	t.Helper()
	draft := &domain.Draft{
		ID: id, MailboxID: mailboxID, Version: 1, Mode: "rich", Subject: id,
		To: []domain.Address{}, Cc: []domain.Address{}, Bcc: []domain.Address{},
		Status: status, CreatedAt: at, UpdatedAt: at,
	}
	if err := e.core.Store.Drafts().CreateDraft(e.ctx, draft); err != nil {
		t.Fatalf("CreateDraft(%s): %v", id, err)
	}
}

func TestStatusSummaryAndDraftCountRequireAuth(t *testing.T) {
	e := newMailTestEnv(t)
	for _, path := range []string{"/api/status/summary", "/api/drafts/count"} {
		status, _, body := e.do(http.MethodGet, path, nil, false, false)
		mailTestWantStatus(t, path+" without cookie", status, http.StatusUnauthorized, body)
		if doc := mailTestJSON(t, path+" unauthorized", body); doc["title"] != "unauthorized" {
			t.Fatalf("%s unauthorized body = %#v", path, doc)
		}
		status, _, body = e.do(http.MethodGet, path, nil, true, false)
		mailTestWantStatus(t, path+" authenticated", status, http.StatusOK, body)
	}
}

func TestStatusSummaryContractAndEditableCounts(t *testing.T) {
	e := newMailTestEnv(t)
	e.rt.SetPaused(true)
	now := time.Now().UTC().Truncate(time.Second)
	e.insertMailbox("mb_a", "imap", domain.MailboxActive, domain.ProviderConfig{})
	e.insertMailbox("mb_b", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})

	// Mixed draft lifecycle states across two mailboxes. Only status "draft"
	// rows are editable and counted by the new endpoints.
	for _, tc := range []struct {
		id, mailboxID, status string
	}{
		{"dr_a1", "mb_a", "draft"},
		{"dr_a2", "mb_a", "draft"},
		{"dr_a3", "mb_a", "sent"},
		{"dr_a4", "mb_a", "discarded"},
		{"dr_b1", "mb_b", "draft"},
		{"dr_b2", "mb_b", "discarded"},
	} {
		addStatusTestDraft(t, e, tc.id, tc.mailboxID, tc.status, now.Add(-time.Minute))
	}

	// Inbox and extra-folder sync states exercise summary derivation and show
	// that the summary response has no top-level syncStates detail list.
	if err := e.core.Store.SyncStates().PutSyncState(e.ctx, &domain.SyncState{
		MailboxID: "mb_a", Scope: "inbox", FolderID: "INBOX", BaselineDone: true,
		LastSuccessAt: now.Add(-2 * time.Hour), LastAttemptAt: now.Add(-time.Hour),
		LastError: "provider_rate_limited", FailureCount: 1, NextRunAt: now.Add(time.Hour),
		PossibleGap: true, GapNote: "stream gap", UpdatedAt: now,
	}); err != nil {
		t.Fatalf("PutSyncState inbox: %v", err)
	}
	if err := e.core.Store.SyncStates().PutSyncState(e.ctx, &domain.SyncState{
		MailboxID: "mb_a", Scope: "folder", FolderID: "Archive",
		LastError: "folder_sync_warning", UpdatedAt: now,
	}); err != nil {
		t.Fatalf("PutSyncState folder: %v", err)
	}

	// Archive state has both folder and failure details in full status.
	e.addFolder("mb_a", "fld_a_inbox", "INBOX", "Inbox", domain.FolderInbox, true)
	cq, ok := e.core.Store.(domain.ContentQueueStore)
	if !ok {
		t.Fatal("store does not expose content jobs")
	}
	for _, job := range []*domain.ContentJob{
		{ID: "cj_done", MailboxID: "mb_a", MessageID: "am1", ProviderID: "ap1", FolderID: "INBOX", Source: domain.ContentSourceArchive, State: domain.ContentJobDone, Bytes: 555},
		{ID: "cj_failed", MailboxID: "mb_a", MessageID: "am2", ProviderID: "ap2", FolderID: "Archive", Source: domain.ContentSourceArchive, State: domain.ContentJobFailed, LastError: "http_403"},
		{ID: "cj_pending", MailboxID: "mb_a", MessageID: "am3", ProviderID: "ap3", FolderID: "INBOX", Source: domain.ContentSourceArchive, State: domain.ContentJobPending},
		{ID: "cj_arrival", MailboxID: "mb_a", MessageID: "am4", ProviderID: "ap4", Source: domain.ContentSourceArrival, State: domain.ContentJobDone, Bytes: 999},
	} {
		inserted, err := cq.ContentJobs().EnqueueContentJob(e.ctx, job)
		if err != nil || !inserted {
			t.Fatalf("EnqueueContentJob(%s) inserted=%v err=%v", job.ID, inserted, err)
		}
	}
	archiveState, err := json.Marshal(domain.ArchiveState{
		Status: domain.ArchiveRunning, EnumerationDone: true, LastError: "download_failed",
		Since: now.Add(-time.Hour), StartedAt: now.Add(-2 * time.Hour), UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("marshal archive state: %v", err)
	}
	if err := e.core.Store.Meta().Set(e.ctx, "offline.archive.state.mb_a", string(archiveState)); err != nil {
		t.Fatalf("set archive state: %v", err)
	}

	// Header index summary with cached-message count and an error.
	e.addMessage("mb_a", "hm1", "One", "Alice", "alice@example.test", "owner@example.test", []string{"fld_a_inbox"}, now.Add(-time.Hour), false, false)
	e.addMessage("mb_a", "hm2", "Two", "Bob", "bob@example.test", "owner@example.test", []string{"fld_a_inbox"}, now.Add(-2*time.Hour), true, false)
	setHeaderIndexState(t, e, "mb_a", map[string]any{
		"status": "indexing", "initialized": true, "lastError": "index_throttled",
		"folders": []map[string]any{{
			"folderId": "INBOX", "name": "INBOX", "role": "inbox",
			"status": "indexing", "baselineDone": false, "total": 5, "processed": 2,
		}},
	})

	status, _, body := e.do(http.MethodGet, "/api/status", nil, true, false)
	mailTestWantStatus(t, "full status", status, http.StatusOK, body)
	full := mailTestJSON(t, "full status", body)
	status, _, body = e.do(http.MethodGet, "/api/status/summary", nil, true, false)
	mailTestWantStatus(t, "status summary", status, http.StatusOK, body)
	summary := mailTestJSON(t, "status summary", body)

	// Summary shape is limited to the lightweight contract.
	allowed := map[string]bool{
		"workersPaused": true, "mailboxes": true,
		"pendingListener": true, "editableDraftCount": true,
	}
	for key := range summary {
		if !allowed[key] {
			t.Fatalf("status summary has unexpected key %q: %#v", key, summary)
		}
	}
	for _, key := range []string{"workersPaused", "mailboxes", "editableDraftCount"} {
		if _, ok := summary[key]; !ok {
			t.Fatalf("status summary missing %q: %#v", key, summary)
		}
	}
	if summary["workersPaused"] != full["workersPaused"] || summary["workersPaused"] != true {
		t.Fatalf("workersPaused summary=%v full=%v", summary["workersPaused"], full["workersPaused"])
	}
	if !reflect.DeepEqual(summary["pendingListener"], full["pendingListener"]) {
		t.Fatalf("pendingListener summary=%v full=%v", summary["pendingListener"], full["pendingListener"])
	}
	if summary["editableDraftCount"] != float64(3) {
		t.Fatalf("editableDraftCount = %v, want 3", summary["editableDraftCount"])
	}

	// Full status and maintenance cache stats retain their existing contract.
	for _, key := range []string{"version", "setupComplete", "ready", "database", "cache", "notifications", "syncStates"} {
		if _, ok := full[key]; !ok {
			t.Fatalf("full status missing %q", key)
		}
	}
	cache := mailTestObj(t, "full cache", full["cache"])
	if cache["drafts"] != float64(6) {
		t.Fatalf("full cache drafts = %v, want 6 (all lifecycle states)", cache["drafts"])
	}
	syncStates, ok := full["syncStates"].([]any)
	if !ok || len(syncStates) != 2 {
		t.Fatalf("full syncStates = %#v, want 2 rows", full["syncStates"])
	}

	fullMailboxes, ok := full["mailboxes"].([]any)
	if !ok {
		t.Fatalf("full mailboxes is not an array: %#v", full["mailboxes"])
	}
	summaryMailboxes, ok := summary["mailboxes"].([]any)
	if !ok {
		t.Fatalf("summary mailboxes is not an array: %#v", summary["mailboxes"])
	}
	if len(fullMailboxes) != 2 || len(summaryMailboxes) != 2 {
		t.Fatalf("mailbox counts full=%d summary=%d", len(fullMailboxes), len(summaryMailboxes))
	}
	fullByID := make(map[string]map[string]any, len(fullMailboxes))
	for _, raw := range fullMailboxes {
		mb := raw.(map[string]any)
		fullByID[mb["id"].(string)] = mb
	}
	summaryByID := make(map[string]map[string]any, len(summaryMailboxes))
	for _, raw := range summaryMailboxes {
		mb := raw.(map[string]any)
		summaryByID[mb["id"].(string)] = mb
	}
	if summaryByID["mb_a"] == nil || summaryByID["mb_b"] == nil {
		t.Fatalf("summary mailbox ids = %#v", summaryByID)
	}
	for _, id := range []string{"mb_a", "mb_b"} {
		sm, fm := summaryByID[id], fullByID[id]
		for _, key := range []string{
			"id", "name", "provider", "email", "state",
			"lastSuccessAt", "lastAttemptAt", "nextRunAt", "lastError",
			"possibleGap", "gapNote", "initialSync", "running", "progress",
			"headerIndex", "realtime",
		} {
			if !reflect.DeepEqual(sm[key], fm[key]) {
				t.Fatalf("mailbox %s field %s summary=%#v full=%#v", id, key, sm[key], fm[key])
			}
		}
	}
	smA, fmA := summaryByID["mb_a"], fullByID["mb_a"]
	if smA["initialSync"] != false || smA["possibleGap"] != true ||
		smA["lastError"] != "provider_rate_limited" {
		t.Fatalf("summary sync fields = %#v", smA)
	}
	if summaryByID["mb_b"]["initialSync"] != true {
		t.Fatalf("mb_b should report initial sync: %#v", summaryByID["mb_b"])
	}
	mbBHeaderIndex, ok := summaryByID["mb_b"]["headerIndex"].(map[string]any)
	if !ok || mbBHeaderIndex["status"] != "not_started" {
		t.Fatalf("mb_b headerIndex without state = %#v", summaryByID["mb_b"]["headerIndex"])
	}
	if _, ok := summaryByID["mb_b"]["archive"]; ok {
		t.Fatalf("mb_b archive without state = %#v", summaryByID["mb_b"]["archive"])
	}

	// Summary archive keeps aggregate counters/errors but not folder/failure details.
	summaryArchive := mailTestObj(t, "summary archive", smA["archive"])
	fullArchive := mailTestObj(t, "full archive", fmA["archive"])
	for _, key := range []string{
		"status", "enumerationDone", "since", "total", "processed", "failed",
		"pending", "bytes", "lastError", "startedAt", "updatedAt", "finishedAt",
	} {
		if !reflect.DeepEqual(summaryArchive[key], fullArchive[key]) {
			t.Fatalf("archive field %s summary=%#v full=%#v", key, summaryArchive[key], fullArchive[key])
		}
	}
	for _, key := range []string{"folders", "failures"} {
		if _, ok := summaryArchive[key]; ok {
			t.Fatalf("summary archive leaked %q: %#v", key, summaryArchive)
		}
	}
	if summaryArchive["total"] != float64(3) || summaryArchive["processed"] != float64(1) ||
		summaryArchive["failed"] != float64(1) || summaryArchive["pending"] != float64(1) ||
		summaryArchive["bytes"] != float64(555) || summaryArchive["lastError"] != "download_failed" {
		t.Fatalf("summary archive aggregate = %#v", summaryArchive)
	}
	if folders, ok := fullArchive["folders"].([]any); !ok || len(folders) == 0 {
		t.Fatalf("full archive folders = %#v", fullArchive["folders"])
	}
	if failures, ok := fullArchive["failures"].([]any); !ok || len(failures) != 1 {
		t.Fatalf("full archive failures = %#v", fullArchive["failures"])
	}

	// Index summary keeps the same fields and error.
	summaryIndex := mailTestObj(t, "summary headerIndex", smA["headerIndex"])
	if summaryIndex["status"] != "indexing" || summaryIndex["lastError"] != "index_throttled" ||
		summaryIndex["messagesIndexed"] != float64(2) || summaryIndex["foldersTotal"] != float64(1) {
		t.Fatalf("summary headerIndex = %#v", summaryIndex)
	}

	// Editable count endpoint: all, per mailbox, trimmed and missing mailbox.
	checks := []struct {
		path string
		want int
	}{
		{"/api/drafts/count", 3},
		{"/api/drafts/count?mailboxId=mb_a", 2},
		{"/api/drafts/count?mailboxId=mb_b", 1},
		{"/api/drafts/count?mailboxId=mb_a%20", 2},
		{"/api/drafts/count?mailboxId=", 3},
	}
	for _, tc := range checks {
		status, _, body := e.do(http.MethodGet, tc.path, nil, true, false)
		mailTestWantStatus(t, tc.path, status, http.StatusOK, body)
		if doc := mailTestJSON(t, tc.path, body); doc["count"] != float64(tc.want) {
			t.Fatalf("%s count = %v, want %d", tc.path, doc["count"], tc.want)
		}
	}
	status, _, body = e.do(http.MethodGet, "/api/drafts/count?mailboxId=missing", nil, true, false)
	mailTestWantStatus(t, "draft count missing mailbox", status, http.StatusNotFound, body)
	if doc := mailTestJSON(t, "draft count missing", body); doc["title"] != "not_found" {
		t.Fatalf("draft count missing body = %#v", doc)
	}

	// The SQL counts match compose.ListDrafts and the legacy maintenance count.
	listA, err := e.core.Compose.ListDrafts(e.ctx, "mb_a")
	if err != nil || len(listA) != 2 {
		t.Fatalf("compose.ListDrafts(mb_a) len=%d err=%v", len(listA), err)
	}
	legacyA, err := e.core.Store.Drafts().CountDraftsByMailbox(e.ctx, "mb_a")
	if err != nil || legacyA != 4 {
		t.Fatalf("CountDraftsByMailbox(mb_a) = %d, err=%v", legacyA, err)
	}
}

func TestMailboxDeleteUsesEditableDraftCount(t *testing.T) {
	e := newMailTestEnv(t)
	now := time.Now().UTC()
	e.insertMailbox("mb_ok", "imap", domain.MailboxActive, domain.ProviderConfig{})
	addStatusTestDraft(t, e, "dr_ok_sent", "mb_ok", "sent", now)
	addStatusTestDraft(t, e, "dr_ok_discarded", "mb_ok", "discarded", now)
	status, _, body := e.do(http.MethodDelete, "/api/mailboxes/mb_ok", nil, true, true)
	mailTestWantStatus(t, "delete mailbox with non-editable drafts", status, http.StatusOK, body)

	e.insertMailbox("mb_blocked", "imap", domain.MailboxActive, domain.ProviderConfig{})
	addStatusTestDraft(t, e, "dr_blocked_draft", "mb_blocked", "draft", now)
	addStatusTestDraft(t, e, "dr_blocked_sent", "mb_blocked", "sent", now)
	addStatusTestDraft(t, e, "dr_blocked_discarded", "mb_blocked", "discarded", now)
	status, _, body = e.do(http.MethodDelete, "/api/mailboxes/mb_blocked", nil, true, true)
	mailTestWantStatus(t, "delete mailbox with editable draft", status, http.StatusConflict, body)
	doc := mailTestJSON(t, "delete blocked", body)
	if doc["title"] != "mailbox_busy" || doc["draftCount"] != float64(1) {
		t.Fatalf("delete blocked body = %#v", doc)
	}
}
