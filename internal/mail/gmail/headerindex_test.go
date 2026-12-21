package gmail

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestHeaderSyncBaselineAndIncremental(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	srv := newGmailTestServer(t)
	var listQueries []string
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gmail/v1/users/me/profile":
			jsonReply(http.StatusOK, `{"historyId":"555"}`)(w, r)
		case "/gmail/v1/users/me/messages":
			listQueries = append(listQueries, r.URL.RawQuery)
			if r.URL.Query().Get("pageToken") == "p2" {
				jsonReply(http.StatusOK, `{"messages":[{"id":"m2"}]}`)(w, r)
				return
			}
			jsonReply(http.StatusOK, `{"messages":[{"id":"m1"}],"nextPageToken":"p2"}`)(w, r)
		case "/gmail/v1/users/me/messages/m1":
			jsonReply(http.StatusOK, testMetadataResponse)(w, r)
		case "/gmail/v1/users/me/messages/m2":
			jsonReply(http.StatusOK, testMetadataResponse2)(w, r)
		case "/gmail/v1/users/me/history":
			jsonReply(http.StatusOK, `{"history":[{"id":"556","messagesAdded":[{"message":{"id":"m1","labelIds":["INBOX"]}}],"labelsAdded":[{"message":{"id":"m2","labelIds":["INBOX","Label_1"]}}],"messagesDeleted":[{"message":{"id":"m9"}}]}],"historyId":"557"}`)(w, r)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(now)
	ctx := context.Background()

	boundary, err := p.CaptureBoundary(ctx, "")
	if err != nil {
		t.Fatalf("CaptureBoundary: %v", err)
	}
	page1, err := p.SyncPage(ctx, domain.SyncPageRequest{
		Scope: domain.SyncScopeHeaders, Baseline: true, State: boundary, Limit: 50, Now: now,
	})
	if err != nil {
		t.Fatalf("header baseline page1: %v", err)
	}
	if len(page1.Events) != 1 || len(page1.Events[0].Message.RawHeaders) == 0 {
		t.Fatalf("page1 events = %+v", page1.Events)
	}
	if raw := string(page1.Events[0].Message.RawHeaders); !strings.Contains(raw, "List-ID:") || !strings.Contains(raw, "Message-ID:") {
		t.Fatalf("raw headers missing fields: %q", raw)
	}
	if page1.Done || page1.NextPageToken != "p2" {
		t.Fatalf("page1 pagination = done:%v token:%q", page1.Done, page1.NextPageToken)
	}
	page2, err := p.SyncPage(ctx, domain.SyncPageRequest{
		Scope: domain.SyncScopeHeaders, Baseline: true, State: boundary, PageToken: "p2", Limit: 50, Now: now,
	})
	if err != nil {
		t.Fatalf("header baseline page2: %v", err)
	}
	if !page2.Done || len(page2.CompletedCursor) == 0 || len(page2.Events) != 1 {
		t.Fatalf("page2 = %+v", page2)
	}
	for _, q := range listQueries {
		if strings.Contains(q, "labelIds") {
			t.Fatalf("header baseline filtered labels: %s", q)
		}
	}

	inc, err := p.SyncPage(ctx, domain.SyncPageRequest{
		Scope: domain.SyncScopeHeaders, Baseline: false, State: page2.CompletedCursor, Limit: 100, Now: now,
	})
	if err != nil {
		t.Fatalf("header incremental: %v", err)
	}
	if !inc.Done || len(inc.CompletedCursor) == 0 {
		t.Fatalf("incremental cursor = %+v", inc)
	}
	updates, removes := 0, 0
	for _, ev := range inc.Events {
		switch ev.Kind {
		case domain.SyncEventUpdate:
			updates++
			if ev.Message == nil || len(ev.Message.RawHeaders) == 0 {
				t.Fatalf("update missing headers: %+v", ev)
			}
		case domain.SyncEventRemove:
			removes++
			if ev.ProviderID != "m9" {
				t.Fatalf("remove provider id = %q", ev.ProviderID)
			}
		}
	}
	if updates != 2 || removes != 1 {
		t.Fatalf("incremental events updates=%d removes=%d %+v", updates, removes, inc.Events)
	}
}
