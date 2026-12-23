package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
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
		{name: "400 bad request", status: http.StatusBadRequest, body: `{"error":{"code":"BadRequest","message":"bad"}}`},
		{name: "404 not found", status: http.StatusNotFound, body: `{"error":{"code":"ErrorItemNotFound","message":"missing"}}`},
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

func TestMutateBatchTopLevelFailureDoesNotAmplify(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{name: "429 rate limited", status: http.StatusTooManyRequests, want: domain.ErrRateLimited},
		{name: "500 server error", status: http.StatusInternalServerError, want: domain.ErrUnavailable},
		{name: "502 bad gateway", status: http.StatusBadGateway, want: domain.ErrUnavailable},
		{name: "503 unavailable", status: http.StatusServiceUnavailable, want: domain.ErrUnavailable},
		{name: "408 request timeout", status: http.StatusRequestTimeout, want: domain.ErrUnavailable},
		{name: "401 unauthorized", status: http.StatusUnauthorized, want: domain.ErrUnauthorized},
		{name: "403 forbidden", status: http.StatusForbidden, want: domain.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGraphTestServer(t)
			batchCalls, singleCalls := 0, 0
			srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1.0/$batch" {
					batchCalls++
					jsonReply(tc.status, `{"error":{"code":"Classified","message":"fails"}}`)(w, r)
					return
				}
				if strings.HasPrefix(r.URL.Path, "/v1.0/me/messages/") {
					singleCalls++
				}
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			})
			p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
			results, err := p.MutateBatch(context.Background(), []string{"m1", "m2", "m3"}, domain.Mutation{Op: "read"})
			if err != nil {
				t.Fatalf("MutateBatch: %v", err)
			}
			if batchCalls != 1 || singleCalls != 0 {
				t.Fatalf("batch calls = %d, single calls = %d, want 1 and 0", batchCalls, singleCalls)
			}
			if len(results) != 3 {
				t.Fatalf("results = %v", results)
			}
			for i, result := range results {
				if !errors.Is(result, tc.want) {
					t.Fatalf("result[%d] = %v, want %v", i, result, tc.want)
				}
				var apiErr *APIError
				if !errors.As(result, &apiErr) || apiErr.StatusCode != tc.status {
					t.Fatalf("result[%d] = %#v, want API status %d preserved", i, result, tc.status)
				}
			}
			if n := len(srv.requests()); n != 1 {
				t.Fatalf("requests = %d, want 1 batch request", n)
			}
		})
	}
}

func TestMutateBatchTopLevelFallbackBudgetAndChunks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{name: "400 bad request", status: http.StatusBadRequest, want: domain.ErrInvalid},
		{name: "404 not found", status: http.StatusNotFound, want: domain.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGraphTestServer(t)
			batchCalls, singleCalls := 0, 0
			srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1.0/$batch" {
					batchCalls++
					jsonReply(tc.status, `{"error":{"code":"Rejected","message":"rejected"}}`)(w, r)
					return
				}
				if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1.0/me/messages/") {
					singleCalls++
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"ok"}`)
					return
				}
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			})
			ids := make([]string, graphBatchMax+1)
			for i := range ids {
				ids[i] = fmt.Sprintf("m%d", i)
			}
			p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
			results, err := p.MutateBatch(context.Background(), ids, domain.Mutation{Op: "read"})
			if err != nil {
				t.Fatalf("MutateBatch: %v", err)
			}
			if len(results) != len(ids) {
				t.Fatalf("results len = %d, want %d", len(results), len(ids))
			}
			if batchCalls != 2 {
				t.Fatalf("batch calls = %d, want 2 chunks", batchCalls)
			}
			if singleCalls != graphBatchFallbackMax {
				t.Fatalf("single fallback calls = %d, want budget %d", singleCalls, graphBatchFallbackMax)
			}
			if n := len(srv.requests()); n != 2+graphBatchFallbackMax {
				t.Fatalf("requests = %d, want %d", n, 2+graphBatchFallbackMax)
			}
			for i := 0; i < graphBatchFallbackMax; i++ {
				if results[i] != nil {
					t.Fatalf("result[%d] = %v, want nil from fallback", i, results[i])
				}
			}
			last := results[len(results)-1]
			if !errors.Is(last, tc.want) {
				t.Fatalf("last result = %v, want %v", last, tc.want)
			}
			var apiErr *APIError
			if !errors.As(last, &apiErr) || apiErr.StatusCode != tc.status {
				t.Fatalf("last result = %#v, want preserved API status %d", last, tc.status)
			}
		})
	}
}

func TestMutateBatchTopLevelFailureIsIsolatedPerChunk(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		wantErr    error
		wantSingle int
		wantResult error
	}{
		{name: "404 falls back only failed chunk", status: http.StatusNotFound, wantErr: domain.ErrNotFound, wantSingle: 1},
		{name: "429 never falls back", status: http.StatusTooManyRequests, wantErr: domain.ErrRateLimited, wantSingle: 0, wantResult: domain.ErrRateLimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newGraphTestServer(t)
			batchCalls, singleCalls := 0, 0
			srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/v1.0/$batch" {
					batchCalls++
					if batchCalls == 1 {
						body, _ := io.ReadAll(r.Body)
						var shape graphBatchRequestShape
						if err := json.Unmarshal(body, &shape); err != nil {
							t.Errorf("batch body: %v", err)
							http.Error(w, "bad batch", http.StatusBadRequest)
							return
						}
						responses := make([]map[string]any, 0, len(shape.Requests))
						for _, sub := range shape.Requests {
							responses = append(responses, map[string]any{"id": sub.ID, "status": http.StatusOK})
						}
						writeGraphBatchResponses(t, w, responses)
						return
					}
					jsonReply(tc.status, `{"error":{"code":"Classified","message":"fails"}}`)(w, r)
					return
				}
				if r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1.0/me/messages/") {
					singleCalls++
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"ok"}`)
					return
				}
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			})
			ids := make([]string, graphBatchMax+1)
			for i := range ids {
				ids[i] = fmt.Sprintf("m%d", i)
			}
			p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
			results, err := p.MutateBatch(context.Background(), ids, domain.Mutation{Op: "read"})
			if err != nil {
				t.Fatalf("MutateBatch: %v", err)
			}
			if batchCalls != 2 || singleCalls != tc.wantSingle {
				t.Fatalf("batch calls = %d, single calls = %d, want 2 and %d", batchCalls, singleCalls, tc.wantSingle)
			}
			if n := len(srv.requests()); n != 2+tc.wantSingle {
				t.Fatalf("requests = %d, want %d", n, 2+tc.wantSingle)
			}
			for i := 0; i < graphBatchMax; i++ {
				if results[i] != nil {
					t.Fatalf("successful chunk result[%d] = %v, want nil", i, results[i])
				}
			}
			last := results[graphBatchMax]
			if tc.wantSingle == 1 {
				if last != nil {
					t.Fatalf("fallback chunk result = %v, want nil", last)
				}
			} else if !errors.Is(last, tc.wantResult) {
				t.Fatalf("failed chunk result = %v, want %v", last, tc.wantResult)
			}
		})
	}
}

func TestMutateBatchMissingResponsesRespectBudgetAndSkipSuccesses(t *testing.T) {
	srv := newGraphTestServer(t)
	batchCalls := 0
	var singlePaths []string
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1.0/$batch" {
			body, _ := io.ReadAll(r.Body)
			var shape graphBatchRequestShape
			if err := json.Unmarshal(body, &shape); err != nil {
				t.Errorf("batch body: %v", err)
				http.Error(w, "bad batch", http.StatusBadRequest)
				return
			}
			batchCalls++
			responses := make([]map[string]any, 0, len(shape.Requests))
			if batchCalls == 1 {
				// Every item in the first chunk is missing a subresponse.
				responses = append(responses, map[string]any{"id": shape.Requests[0].ID, "status": 0})
			} else {
				// The first two items succeeded and must not be replayed; only
				// the third item is missing.
				for _, sub := range shape.Requests[:2] {
					responses = append(responses, map[string]any{"id": sub.ID, "status": http.StatusOK})
				}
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
	ids := make([]string, graphBatchMax+3)
	for i := range ids {
		ids[i] = fmt.Sprintf("m%d", i)
	}
	results, err := p.MutateBatch(context.Background(), ids, domain.Mutation{Op: "read"})
	if err != nil {
		t.Fatalf("MutateBatch: %v", err)
	}
	if batchCalls != 2 {
		t.Fatalf("batch calls = %d, want 2 chunks", batchCalls)
	}
	if len(singlePaths) != graphBatchFallbackMax {
		t.Fatalf("single fallback calls = %d, want budget %d", len(singlePaths), graphBatchFallbackMax)
	}
	for i := 0; i < graphBatchFallbackMax; i++ {
		if results[i] != nil {
			t.Fatalf("result[%d] = %v, want nil", i, results[i])
		}
	}
	if results[graphBatchMax] != nil || results[graphBatchMax+1] != nil {
		t.Fatalf("successful second-chunk results = %v, %v, want nil", results[graphBatchMax], results[graphBatchMax+1])
	}
	if !errors.Is(results[graphBatchMax+2], domain.ErrUnavailable) {
		t.Fatalf("missing response over budget = %v, want ErrUnavailable", results[graphBatchMax+2])
	}
	for _, path := range singlePaths {
		for i := graphBatchMax; i < graphBatchMax+2; i++ {
			if strings.HasSuffix(path, "/"+ids[i]) {
				t.Fatalf("successful item %s was replayed via %s", ids[i], path)
			}
		}
	}
}

func TestMutateBatchCanceledContextDoesNotFallBack(t *testing.T) {
	srv := newGraphTestServer(t)
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	results, err := p.MutateBatch(ctx, []string{"m1", "m2"}, domain.Mutation{Op: "read"})
	if err != nil {
		t.Fatalf("MutateBatch: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("results = %v", results)
	}
	for i, result := range results {
		if !errors.Is(result, context.Canceled) {
			t.Fatalf("result[%d] = %v, want context.Canceled", i, result)
		}
	}
	if n := len(srv.requests()); n != 0 {
		t.Fatalf("requests = %d, want 0", n)
	}
}

func TestMutateBatchTopLevelTimeoutDoesNotFallBack(t *testing.T) {
	srv := newGraphTestServer(t)
	var batchCalls, singleCalls atomic.Int32
	srv.setHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1.0/$batch" {
			batchCalls.Add(1)
			<-r.Context().Done()
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1.0/me/messages/") {
			singleCalls.Add(1)
		}
		http.NotFound(w, r)
	})
	p := srv.provider(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	p.client.Timeout = 30 * time.Millisecond
	results, err := p.MutateBatch(context.Background(), []string{"m1", "m2"}, domain.Mutation{Op: "read"})
	if err != nil {
		t.Fatalf("MutateBatch: %v", err)
	}
	if gotBatch, gotSingle := batchCalls.Load(), singleCalls.Load(); gotBatch != 1 || gotSingle != 0 {
		t.Fatalf("batch calls = %d, single calls = %d, want 1 and 0", gotBatch, gotSingle)
	}
	if len(results) != 2 {
		t.Fatalf("results = %v", results)
	}
	for i, result := range results {
		if !errors.Is(result, context.DeadlineExceeded) {
			t.Fatalf("result[%d] = %v, want context.DeadlineExceeded", i, result)
		}
	}
}

func TestGraphBatchFallbackPolicyClassifiesTransportErrors(t *testing.T) {
	for _, err := range []error{
		context.Canceled,
		context.DeadlineExceeded,
		&transportError{timeout: true},
		classifyTransportError(context.DeadlineExceeded),
		&APIError{StatusCode: http.StatusTooManyRequests},
		&APIError{StatusCode: http.StatusBadGateway},
		&APIError{StatusCode: http.StatusUnauthorized},
		&APIError{StatusCode: http.StatusForbidden},
	} {
		if graphBatchFallbackAllowed(err) {
			t.Fatalf("graphBatchFallbackAllowed(%v) = true, want false", err)
		}
	}
	for _, err := range []error{
		&APIError{StatusCode: http.StatusBadRequest},
		&APIError{StatusCode: http.StatusNotFound},
		&APIError{StatusCode: http.StatusUnprocessableEntity},
	} {
		if !graphBatchFallbackAllowed(err) {
			t.Fatalf("graphBatchFallbackAllowed(%v) = false, want true", err)
		}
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
