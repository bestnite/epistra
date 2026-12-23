package graph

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

type graphBatchRequestShape struct {
	Requests []struct {
		ID      string            `json:"id"`
		Method  string            `json:"method"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
		Body    json.RawMessage   `json:"body"`
	} `json:"requests"`
}

func writeGraphBatchResponses(t *testing.T, w http.ResponseWriter, responses []map[string]any) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"responses": responses})
	if err != nil {
		t.Fatalf("marshal batch response: %v", err)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func TestMutateBatchUsesGraphBatchAndChunks(t *testing.T) {
	srv := newGraphTestServer(t)
	var batches []graphBatchRequestShape
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1.0/$batch" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var shape graphBatchRequestShape
		if err := json.Unmarshal(body, &shape); err != nil {
			t.Errorf("batch request body: %v body=%s", err, body)
		}
		if len(shape.Requests) == 0 || len(shape.Requests) > graphBatchMax {
			t.Errorf("batch chunk size = %d, want 1..%d", len(shape.Requests), graphBatchMax)
		}
		batches = append(batches, shape)
		responses := make([]map[string]any, 0, len(shape.Requests))
		for i := len(shape.Requests) - 1; i >= 0; i-- {
			responses = append(responses, map[string]any{
				"id":     shape.Requests[i].ID,
				"status": http.StatusOK,
				"body":   map[string]any{"id": "ok"},
			})
		}
		writeGraphBatchResponses(t, w, responses)
	})
	p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	ids := make([]string, 21)
	for i := range ids {
		ids[i] = fmt.Sprintf("m%d", i)
	}
	results, err := p.MutateBatch(context.Background(), ids, domain.Mutation{Op: "read"})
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
		t.Fatalf("requests = %d, want 2 batch requests", len(reqs))
	}
	assertGraphHeaders(t, reqs)
	if len(batches) != 2 || len(batches[0].Requests) != 20 || len(batches[1].Requests) != 1 {
		t.Fatalf("batch chunk sizes = %v", func() []int {
			sizes := make([]int, len(batches))
			for i, b := range batches {
				sizes[i] = len(b.Requests)
			}
			return sizes
		}())
	}
	seen := 0
	for _, batch := range batches {
		for _, sub := range batch.Requests {
			seen++
			if sub.Method != http.MethodPatch {
				t.Errorf("subrequest %s method = %s, want PATCH", sub.ID, sub.Method)
			}
			wantURL := "/me/messages/m" + fmt.Sprint(seen-1)
			if sub.URL != wantURL {
				t.Errorf("subrequest %s url = %q, want %q", sub.ID, sub.URL, wantURL)
			}
			if sub.Headers["Content-Type"] != "application/json" {
				t.Errorf("subrequest %s headers = %v", sub.ID, sub.Headers)
			}
			if string(sub.Body) != `{"isRead":true}` {
				t.Errorf("subrequest %s body = %s", sub.ID, sub.Body)
			}
		}
	}
	if seen != 21 {
		t.Fatalf("subrequests = %d, want 21", seen)
	}
}

func TestMutateBatchMoveResolvesDestinationOnce(t *testing.T) {
	srv := newGraphTestServer(t)
	folderRequests := 0
	var subrequests []map[string]any
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/mailFolders/archive":
			folderRequests++
			if r.URL.Query().Get("$select") != "id" {
				t.Errorf("folder query = %v", r.URL.Query())
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"folder-archive"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.0/$batch":
			body, _ := io.ReadAll(r.Body)
			var shape graphBatchRequestShape
			if err := json.Unmarshal(body, &shape); err != nil {
				t.Errorf("batch request body: %v", err)
			}
			responses := make([]map[string]any, 0, len(shape.Requests))
			for _, sub := range shape.Requests {
				subrequests = append(subrequests, map[string]any{
					"method": sub.Method,
					"url":    sub.URL,
					"body":   string(sub.Body),
				})
				responses = append(responses, map[string]any{"id": sub.ID, "status": http.StatusOK})
			}
			writeGraphBatchResponses(t, w, responses)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	results, err := p.MutateBatch(context.Background(), []string{"m1", "m2", "m3"}, domain.Mutation{Op: "move", FolderID: "archive"})
	if err != nil {
		t.Fatalf("MutateBatch: %v", err)
	}
	for i, result := range results {
		if result != nil {
			t.Fatalf("result[%d] = %v", i, result)
		}
	}
	results, err = p.MutateBatch(context.Background(), []string{"m4"}, domain.Mutation{Op: "move", FolderID: "archive"})
	if err != nil {
		t.Fatalf("second MutateBatch: %v", err)
	}
	if results[0] != nil {
		t.Fatalf("second result = %v", results[0])
	}
	if folderRequests != 1 {
		t.Fatalf("folder resolve requests = %d, want 1 reused per provider", folderRequests)
	}
	if len(subrequests) != 4 {
		t.Fatalf("move subrequests = %d, want 4", len(subrequests))
	}
	for _, sub := range subrequests {
		if sub["method"] != http.MethodPost || !strings.HasSuffix(sub["url"].(string), "/move") {
			t.Fatalf("move subrequest = %#v", sub)
		}
		if sub["body"] != `{"destinationId":"folder-archive"}` {
			t.Fatalf("move subrequest body = %v", sub["body"])
		}
	}
}

func TestMutateBatchSubresponseClassificationAndMissingFallback(t *testing.T) {
	srv := newGraphTestServer(t)
	var singlePaths []string
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1.0/$batch" {
			responses := []map[string]any{
				{"id": "0", "status": http.StatusOK},
				{"id": "1", "status": http.StatusNotFound, "body": map[string]any{
					"error": map[string]any{"code": "ErrorItemNotFound", "message": "not found"},
				}},
				{"id": "3", "status": http.StatusTooManyRequests, "headers": map[string]string{"Retry-After": "12"}, "body": map[string]any{
					"error": map[string]any{"code": "TooManyRequests", "message": "throttled"},
				}},
				{"id": "4", "status": 0},
			}
			writeGraphBatchResponses(t, w, responses)
			return
		}
		if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1.0/me/messages/") {
			singlePaths = append(singlePaths, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"ok"}`)
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	results, err := p.MutateBatch(context.Background(),
		[]string{"ok", "nf", "missing", "rl", "zero"}, domain.Mutation{Op: "read"})
	if err != nil {
		t.Fatalf("MutateBatch: %v", err)
	}
	if len(results) != 5 {
		t.Fatalf("results = %v", results)
	}
	if results[0] != nil {
		t.Fatalf("ok result = %v", results[0])
	}
	if !errors.Is(results[1], domain.ErrNotFound) {
		t.Fatalf("404 result = %v, want ErrNotFound", results[1])
	}
	if results[2] != nil {
		t.Fatalf("missing fallback result = %v, want nil", results[2])
	}
	if !errors.Is(results[3], domain.ErrRateLimited) {
		t.Fatalf("429 result = %v, want ErrRateLimited", results[3])
	}
	if results[4] != nil {
		t.Fatalf("zero-status fallback result = %v, want nil", results[4])
	}
	wantSingle := []string{"/v1.0/me/messages/missing", "/v1.0/me/messages/zero"}
	if strings.Join(singlePaths, ",") != strings.Join(wantSingle, ",") {
		t.Fatalf("single fallback paths = %v, want %v", singlePaths, wantSingle)
	}
	if len(srv.requests()) != 3 {
		t.Fatalf("requests = %d, want 1 batch + 2 fallback", len(srv.requests()))
	}
}

func TestMutateBatchTopLevelFailureFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "http error", status: http.StatusBadGateway, body: `{"error":{"code":"BadGateway","message":"down"}}`},
		{name: "invalid json", status: http.StatusOK, body: `not-json`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGraphTestServer(t)
			var batchCalls int
			var singleBodies []string
			srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1.0/$batch" {
					batchCalls++
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1.0/me/messages/") {
					body, _ := io.ReadAll(r.Body)
					singleBodies = append(singleBodies, string(body))
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"ok"}`)
					return
				}
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			})
			p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
			results, err := p.MutateBatch(context.Background(), []string{"m1", "m2"}, domain.Mutation{Op: "flag"})
			if err != nil {
				t.Fatalf("MutateBatch: %v", err)
			}
			if len(results) != 2 || results[0] != nil || results[1] != nil {
				t.Fatalf("results = %v", results)
			}
			if batchCalls != 1 {
				t.Fatalf("batch calls = %d, want 1", batchCalls)
			}
			if len(singleBodies) != 2 {
				t.Fatalf("single fallback calls = %d, want 2", len(singleBodies))
			}
			for _, body := range singleBodies {
				if body != `{"flag":{"flagStatus":"flagged"}}` {
					t.Fatalf("single fallback body = %s", body)
				}
			}
		})
	}
}

func TestMutateBatchValidation(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	for _, tc := range []struct {
		name string
		m    domain.Mutation
		want error
	}{
		{name: "labels", m: domain.Mutation{Op: "add_label", FolderID: "Label_1"}, want: domain.ErrUnsupported},
		{name: "move without folder", m: domain.Mutation{Op: "move"}, want: domain.ErrInvalid},
		{name: "unknown op", m: domain.Mutation{Op: "delete"}, want: domain.ErrInvalid},
	} {
		results, err := p.MutateBatch(context.Background(), []string{"m1", " "}, tc.m)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(results) != 2 {
			t.Fatalf("%s results = %v", tc.name, results)
		}
		if !errors.Is(results[0], tc.want) {
			t.Fatalf("%s result[0] = %v, want %v", tc.name, results[0], tc.want)
		}
		if !errors.Is(results[1], domain.ErrInvalid) {
			t.Fatalf("%s result[1] = %v, want ErrInvalid", tc.name, results[1])
		}
	}
	if reqs := srv.requests(); len(reqs) != 0 {
		t.Fatalf("validation requests = %d, want 0", len(reqs))
	}
}
