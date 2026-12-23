package gmail

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestSearchDeduplicatesListedIDs(t *testing.T) {
	srv := newGmailTestServer(t)
	var metadataCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gmail/v1/users/me/messages" {
			jsonReply(http.StatusOK, `{"messages":[{"id":"m1"},{"id":" m1 "},{"id":"m2"}]}`)(w, r)
			return
		}
		metadataCalls.Add(1)
		id := r.URL.Path[len("/gmail/v1/users/me/messages/"):]
		jsonReply(http.StatusOK, searchMetadataJSON(id))(w, r)
	})
	res, err := srv.provider(time.Now()).Search(context.Background(), domain.SearchQuery{Subject: "dedupe"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(res.Messages) != 2 || res.Messages[0].ProviderID != "m1" || res.Messages[1].ProviderID != "m2" {
		t.Fatalf("messages = %+v, want m1 then m2", res.Messages)
	}
	if metadataCalls.Load() != 2 {
		t.Fatalf("metadata requests = %d, want 2", metadataCalls.Load())
	}
}
