package gmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

type gmailBatchBody struct {
	IDs    []string `json:"ids"`
	Add    []string `json:"addLabelIds"`
	Remove []string `json:"removeLabelIds"`
}

func TestMutateBatchUsesBatchModifyAndChunks(t *testing.T) {
	srv := newGmailTestServer(t)
	var bodies []gmailBatchBody
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/gmail/v1/users/me/messages/batchModify" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}
		body, _ := io.ReadAll(r.Body)
		var parsed gmailBatchBody
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Errorf("batchModify body: %v body=%s", err, body)
		}
		bodies = append(bodies, parsed)
		w.WriteHeader(http.StatusNoContent)
	})
	p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))

	ids := make([]string, 1001)
	for i := range ids {
		ids[i] = fmt.Sprintf("msg-%d", i)
	}
	ids[0] = " " + ids[0] + " "
	results, err := p.MutateBatch(context.Background(), ids, domain.Mutation{Op: "junk"})
	if err != nil {
		t.Fatalf("MutateBatch: %v", err)
	}
	if len(results) != len(ids) {
		t.Fatalf("results len = %d, want %d", len(results), len(ids))
	}
	for i, result := range results {
		if result != nil {
			t.Fatalf("result[%d] = %v, want nil", i, result)
		}
	}
	reqs := srv.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 batchModify chunks", len(reqs))
	}
	assertBearer(t, reqs)
	if len(bodies) != 2 {
		t.Fatalf("batch bodies = %d, want 2", len(bodies))
	}
	if len(bodies[0].IDs) != 1000 || len(bodies[1].IDs) != 1 {
		t.Fatalf("chunk sizes = %d/%d, want 1000/1", len(bodies[0].IDs), len(bodies[1].IDs))
	}
	if bodies[0].IDs[0] != "msg-0" || bodies[1].IDs[0] != "msg-1000" {
		t.Fatalf("chunk ids = %q / %q", bodies[0].IDs[0], bodies[1].IDs[0])
	}
	for i, body := range bodies {
		if strings.Join(body.Add, ",") != "SPAM" || strings.Join(body.Remove, ",") != "INBOX" {
			t.Fatalf("chunk %d labels add=%v remove=%v, want SPAM/INBOX", i, body.Add, body.Remove)
		}
	}
}

func TestMutateBatchFallbackOnBatchRejection(t *testing.T) {
	srv := newGmailTestServer(t)
	var modifyOrder []string
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/gmail/v1/users/me/messages/batchModify":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":400,"message":"bad message","status":"INVALID_ARGUMENT"}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/modify"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"), "/modify")
			modifyOrder = append(modifyOrder, id)
			if id == "bad" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":{"code":404,"message":"not found","status":"NOT_FOUND"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"ok"}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))

	results, err := p.MutateBatch(context.Background(), []string{"m1", "bad", "m3"}, domain.Mutation{Op: "read"})
	if err != nil {
		t.Fatalf("MutateBatch: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("results = %v", results)
	}
	if results[0] != nil || results[2] != nil {
		t.Fatalf("valid results = %v / %v, want nil", results[0], results[2])
	}
	if !errors.Is(results[1], domain.ErrNotFound) {
		t.Fatalf("bad result = %v, want ErrNotFound", results[1])
	}
	if got := strings.Join(modifyOrder, ","); got != "m1,bad,m3" {
		t.Fatalf("per-message fallback order = %q, want m1,bad,m3", got)
	}
	if reqs := srv.requests(); len(reqs) != 4 {
		t.Fatalf("requests = %d, want 1 batch + 3 single", len(reqs))
	}
}

func TestMutateBatchTrashFallsBackPerMessage(t *testing.T) {
	srv := newGmailTestServer(t)
	var paths []string
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/trash") {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		paths = append(paths, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	})
	p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	results, err := p.MutateBatch(context.Background(), []string{"m1", "m2"}, domain.Mutation{Op: "trash"})
	if err != nil {
		t.Fatalf("MutateBatch: %v", err)
	}
	if len(results) != 2 || results[0] != nil || results[1] != nil {
		t.Fatalf("results = %v", results)
	}
	if got := strings.Join(paths, ","); got != "/gmail/v1/users/me/messages/m1/trash,/gmail/v1/users/me/messages/m2/trash" {
		t.Fatalf("trash paths = %q", got)
	}
}

func TestMutateBatchDoesNotAmplifyThrottleOrServerErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantErr    error
		wantHeader map[string]string
	}{
		{
			name:       "rate limited",
			status:     http.StatusTooManyRequests,
			body:       `{"error":{"code":429,"message":"quota exceeded","status":"RESOURCE_EXHAUSTED"}}`,
			wantErr:    domain.ErrRateLimited,
			wantHeader: map[string]string{"Retry-After": "30"},
		},
		{
			name:    "server error",
			status:  http.StatusInternalServerError,
			body:    `{"error":{"code":500,"message":"backend failure","status":"INTERNAL"}}`,
			wantErr: domain.ErrUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGmailTestServer(t)
			var batchCalls int
			srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/gmail/v1/users/me/messages/batchModify" {
					t.Errorf("unexpected retry request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				batchCalls++
				for k, v := range tc.wantHeader {
					w.Header().Set(k, v)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
			results, err := p.MutateBatch(context.Background(), []string{"m1", "m2", "m3"}, domain.Mutation{Op: "read"})
			if err != nil {
				t.Fatalf("MutateBatch: %v", err)
			}
			if batchCalls != 1 {
				t.Fatalf("batch calls = %d, want 1", batchCalls)
			}
			if reqs := srv.requests(); len(reqs) != 1 {
				t.Fatalf("requests = %d, want no per-message retries", len(reqs))
			}
			for i, result := range results {
				if !errors.Is(result, tc.wantErr) {
					t.Fatalf("result[%d] = %v, want %v", i, result, tc.wantErr)
				}
			}
		})
	}
}

func TestMutateBatchValidationAndMissingFolder(t *testing.T) {
	srv := newGmailTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/gmail/v1/users/me/messages/batchModify" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))

	results, err := p.MutateBatch(context.Background(), []string{"m1", " ", "m2"}, domain.Mutation{Op: "move"})
	if err != nil {
		t.Fatalf("MutateBatch: %v", err)
	}
	for i, result := range results {
		if !errors.Is(result, domain.ErrInvalid) {
			t.Fatalf("move without folder result[%d] = %v, want ErrInvalid", i, result)
		}
	}
	if reqs := srv.requests(); len(reqs) != 0 {
		t.Fatalf("requests = %d, want 0", len(reqs))
	}

	results, err = p.MutateBatch(context.Background(), []string{"m1", " ", "m2"}, domain.Mutation{Op: "read"})
	if err != nil {
		t.Fatalf("MutateBatch empty id: %v", err)
	}
	if results[0] != nil || !errors.Is(results[1], domain.ErrInvalid) || results[2] != nil {
		t.Fatalf("empty id results = %v", results)
	}
	if reqs := srv.requests(); len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1 batch for valid ids only", len(reqs))
	}
}
