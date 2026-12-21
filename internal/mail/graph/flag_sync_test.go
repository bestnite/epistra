package graph

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestCreateInboxSubscriptionIncludesUpdatedChanges(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1.0/subscriptions" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var body graphSubscriptionRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode subscription body: %v", err)
		}
		if body.ChangeType != "created,updated" {
			t.Errorf("changeType = %q, want created,updated", body.ChangeType)
		}
		if body.Resource != "/me/mailfolders('inbox')/messages" {
			t.Errorf("resource = %q", body.Resource)
		}
		jsonReply(http.StatusCreated, `{"id":"sub-1","expirationDateTime":"2026-12-28T00:00:00Z"}`)(w, r)
	})
	p := srv.provider(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	expiration := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	sub, err := p.CreateInboxSubscription(context.Background(), "https://mail.example.test/api/providers/graph/notifications",
		"https://mail.example.test/api/providers/graph/notifications", "client-state", expiration)
	if err != nil || sub.ID != "sub-1" {
		t.Fatalf("CreateInboxSubscription = %+v, %v", sub, err)
	}
}

func TestHeaderDeltaPartialUpdateFetchesSelectedMessage(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/mailFolders/F1/messages/delta":
			base := fmt.Sprintf("http://%s/v1.0/me/mailFolders/F1/messages/delta", r.Host)
			jsonReply(http.StatusOK, fmt.Sprintf(`{"value":[{"id":"m1","isRead":true}],"@odata.deltaLink":%q}`, base+"?$deltatoken=next"))(w, r)
		case "/v1.0/me/messages/m1":
			if r.URL.Query().Get("$select") == "" {
				t.Errorf("partial update fetch omitted $select")
			}
			jsonReply(http.StatusOK, `{"id":"m1","conversationId":"c1","subject":"Old message","receivedDateTime":"2026-12-20T10:00:00Z","isRead":true,"parentFolderId":"F1","internetMessageHeaders":[{"name":"Message-ID","value":"<m1@example.com>"}]}`)(w, r)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(now)
	res, err := p.SyncPage(context.Background(), domain.SyncPageRequest{
		Scope: domain.SyncScopeHeaders, FolderID: "F1", Baseline: false, Now: now,
	})
	if err != nil {
		t.Fatalf("SyncPage: %v", err)
	}
	if !res.Done || len(res.Events) != 1 {
		t.Fatalf("events = %+v", res.Events)
	}
	ev := res.Events[0]
	if ev.Kind != domain.SyncEventUpdate || ev.Message == nil || ev.Message.ProviderID != "m1" {
		t.Fatalf("event = %+v", ev)
	}
	if ev.Message.Unread || ev.Message.Subject != "Old message" {
		t.Fatalf("partial update metadata = %+v", ev.Message)
	}
}
