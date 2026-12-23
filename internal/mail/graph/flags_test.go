package graph

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestFetchMessageFlagStateParsesFields(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if r.URL.EscapedPath() != "/v1.0/me/messages/AAMk%2FID" {
			t.Errorf("escaped path = %q", r.URL.EscapedPath())
		}
		if got := r.URL.Query().Get("$select"); got != "id,isRead,flag,parentFolderId" {
			t.Errorf("$select = %q", got)
		}
		jsonReply(http.StatusOK, `{"id":"AAMk/ID","isRead":false,"flag":{"flagStatus":"flagged"},"parentFolderId":"F1"}`)(w, r)
	})
	p := srv.provider(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	state, found, err := p.FetchMessageFlagState(context.Background(), "AAMk/ID")
	if err != nil || !found {
		t.Fatalf("FetchMessageFlagState found=%v err=%v", found, err)
	}
	want := domain.MessageFlagState{ProviderID: "AAMk/ID", FolderID: "F1", Unread: true, Flagged: true}
	if state != want {
		t.Errorf("state = %+v, want %+v", state, want)
	}
	if reqs := srv.requests(); len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
}

func TestFetchMessageFlagStateReadAndUnflagged(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		jsonReply(http.StatusOK, `{"isRead":true,"flag":{"flagStatus":"notFlagged"},"parentFolderId":"F2"}`)(w, r)
	})
	p := srv.provider(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	state, found, err := p.FetchMessageFlagState(context.Background(), "m1")
	if err != nil || !found {
		t.Fatalf("FetchMessageFlagState found=%v err=%v", found, err)
	}
	want := domain.MessageFlagState{ProviderID: "m1", FolderID: "F2", Unread: false, Flagged: false}
	if state != want {
		t.Errorf("state = %+v, want %+v", state, want)
	}
}

func TestFetchMessageFlagStateMissingMessage(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(jsonReply(http.StatusNotFound, `{"error":{"code":"ErrorItemNotFound","message":"not found"}}`))
	p := srv.provider(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	state, found, err := p.FetchMessageFlagState(context.Background(), "gone")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if found {
		t.Errorf("found = true, want false")
	}
	if state != (domain.MessageFlagState{}) {
		t.Errorf("state = %+v, want zero", state)
	}
}

func TestFetchMessageFlagStatePropagatesErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"unauthorized", http.StatusUnauthorized, `{"error":{"code":"InvalidAuthenticationToken"}}`, domain.ErrUnauthorized},
		{"forbidden", http.StatusForbidden, `{"error":{"code":"AccessDenied"}}`, domain.ErrForbidden},
		{"rate limited", http.StatusTooManyRequests, `{"error":{"code":"ApplicationThrottled"}}`, domain.ErrRateLimited},
		{"server error", http.StatusInternalServerError, `{"error":{"code":"InternalServerError"}}`, domain.ErrUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newGraphTestServer(t)
			srv.setHandler(jsonReply(tt.status, tt.body))
			p := srv.provider(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
			_, found, err := p.FetchMessageFlagState(context.Background(), "m1")
			if found {
				t.Errorf("found = true, want false")
			}
			if !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestFetchMessageFlagStateInvalidJSON(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not-json"))
	})
	p := srv.provider(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	_, found, err := p.FetchMessageFlagState(context.Background(), "m1")
	if found || !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("found=%v err=%v, want found=false ErrUnavailable", found, err)
	}
}

func TestFetchMessageFlagStateRequiresID(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	p := srv.provider(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	_, found, err := p.FetchMessageFlagState(context.Background(), "   ")
	if found || !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("found=%v err=%v, want found=false ErrInvalid", found, err)
	}
	if reqs := srv.requests(); len(reqs) != 0 {
		t.Errorf("requests = %d, want 0", len(reqs))
	}
}

func TestCreateInboxSubscriptionUsesMessagesResource(t *testing.T) {
	srv := newGraphTestServer(t)
	var got graphSubscriptionRequest
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1.0/subscriptions" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode subscription body: %v", err)
		}
		jsonReply(http.StatusCreated, `{"id":"sub-1","expirationDateTime":"2026-12-28T00:00:00Z"}`)(w, r)
	})
	p := srv.provider(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	expiration := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	sub, err := p.CreateInboxSubscription(context.Background(), "https://mail.example.test/notify",
		"https://mail.example.test/lifecycle", "client-state", expiration)
	if err != nil || sub.ID != "sub-1" {
		t.Fatalf("CreateInboxSubscription = %+v, %v", sub, err)
	}
	if got.Resource != "/me/messages" {
		t.Errorf("resource = %q, want /me/messages", got.Resource)
	}
	if got.ChangeType != "created,updated" {
		t.Errorf("changeType = %q, want created,updated", got.ChangeType)
	}
	if !strings.EqualFold(got.ExpirationDateTime, expiration.Format(time.RFC3339)) {
		t.Errorf("expirationDateTime = %q", got.ExpirationDateTime)
	}
}
