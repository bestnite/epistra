package graph

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestHeaderDeltaBaselineIncrementalAndRemoval(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.0/me/mailFolders/F1/messages/delta" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		base := fmt.Sprintf("http://%s/v1.0/me/mailFolders/F1/messages/delta", r.Host)
		switch {
		case r.URL.Query().Get("$deltatoken") == "delta1":
			jsonReply(http.StatusOK, fmt.Sprintf(`{"value":[],"@odata.deltaLink":%q}`, base+"?$deltatoken=delta2"))(w, r)
		case r.URL.Query().Get("page") == "2":
			jsonReply(http.StatusOK, fmt.Sprintf(`{"value":[{"id":"m2","@removed":{"reason":"deleted"}}],"@odata.deltaLink":%q}`, base+"?$deltatoken=delta1"))(w, r)
		default:
			if r.URL.Query().Get("$select") == "" {
				t.Errorf("missing $select")
			}
			body := fmt.Sprintf(`{"value":[{"id":"m1","conversationId":"c1","subject":"Header delta","receivedDateTime":"2026-12-21T10:00:00Z","isRead":false,"parentFolderId":"F1","internetMessageHeaders":[{"name":"Message-ID","value":"<m1@example.com>"},{"name":"X-Extra","value":"kept"}]}],"@odata.nextLink":%q}`, base+"?page=2")
			jsonReply(http.StatusOK, body)(w, r)
		}
	})
	p := srv.provider(now)
	ctx := context.Background()

	page1, err := p.SyncPage(ctx, domain.SyncPageRequest{
		Scope: domain.SyncScopeHeaders, FolderID: "F1", Baseline: true, State: []byte(`{"scanStart":"2026-12-21T09:00:00Z"}`), Now: now,
	})
	if err != nil {
		t.Fatalf("delta baseline: %v", err)
	}
	if page1.Done || page1.NextPageToken == "" || len(page1.Events) != 1 {
		t.Fatalf("delta baseline page = %+v", page1)
	}
	meta := page1.Events[0].Message
	if meta == nil || meta.ID != domain.MessageID("mb_g", "m1") {
		t.Fatalf("delta baseline meta = %+v", meta)
	}
	if raw := string(meta.RawHeaders); !strings.Contains(raw, "Message-ID: <m1@example.com>") || !strings.Contains(raw, "X-Extra: kept") {
		t.Fatalf("raw headers = %q", raw)
	}

	page2, err := p.SyncPage(ctx, domain.SyncPageRequest{
		Scope: domain.SyncScopeHeaders, FolderID: "F1", Baseline: false, PageToken: page1.NextPageToken, Now: now,
	})
	if err != nil {
		t.Fatalf("delta page 2: %v", err)
	}
	if !page2.Done || len(page2.CompletedCursor) == 0 || len(page2.Events) != 1 {
		t.Fatalf("delta page2 = %+v", page2)
	}
	rem := page2.Events[0]
	if rem.Kind != domain.SyncEventRemove || rem.ProviderID != "m2" || len(rem.FolderIDs) != 1 || rem.FolderIDs[0] != "F1" {
		t.Fatalf("delta removal event = %+v", rem)
	}

	inc, err := p.SyncPage(ctx, domain.SyncPageRequest{
		Scope: domain.SyncScopeHeaders, FolderID: "F1", Baseline: false, State: page2.CompletedCursor, Now: now,
	})
	if err != nil {
		t.Fatalf("delta incremental: %v", err)
	}
	if !inc.Done || len(inc.Events) != 0 || !strings.Contains(string(inc.CompletedCursor), "delta2") {
		t.Fatalf("delta incremental = %+v", inc)
	}
	reqs := srv.requests()
	last := reqs[len(reqs)-1]
	if last.Query.Get("$deltatoken") != "delta1" {
		t.Fatalf("incremental delta query = %v", last.Query)
	}
}
