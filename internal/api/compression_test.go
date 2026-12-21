package api

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

func gunzipBody(t *testing.T, data []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer zr.Close()
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	return out
}

func TestCompressionMiddlewareNegotiation(t *testing.T) {
	body := bytes.Repeat([]byte(`{"id":"msg_1","subject":"hello"}`), 40)

	newHandler := func(status int, contentType string, withLength bool) http.Handler {
		return compressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if contentType != "" {
				w.Header().Set("Content-Type", contentType)
			}
			if withLength {
				w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			}
			w.WriteHeader(status)
			_, _ = w.Write(body)
		}))
	}

	tests := []struct {
		name           string
		acceptEncoding string
		cacheControl   string
		rangeHeader    string
		wantGzip       bool
		wantVary       bool
	}{
		{"gzip", "gzip", "", "", true, true},
		{"gzip with quality", "br, gzip;q=0.5", "", "", true, true},
		{"x-gzip alias", "x-gzip", "", "", true, true},
		{"wildcard", "*", "", "", true, true},
		{"wildcard with lower quality", "br, *;q=0.5", "", "", true, true},
		{"gzip refused", "gzip;q=0", "", "", false, true},
		{"gzip refused beats wildcard", "gzip;q=0, *", "", "", false, true},
		{"only brotli", "br", "", "", false, true},
		{"no accept encoding", "", "", "", false, true},
		{"wildcard refused", "*;q=0", "", "", false, true},
		{"request no-transform", "gzip", "no-transform", "", false, false},
		{"range request", "gzip", "", "bytes=0-99", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/messages", nil)
			if tc.acceptEncoding != "" {
				req.Header.Set("Accept-Encoding", tc.acceptEncoding)
			}
			if tc.cacheControl != "" {
				req.Header.Set("Cache-Control", tc.cacheControl)
			}
			if tc.rangeHeader != "" {
				req.Header.Set("Range", tc.rangeHeader)
			}
			rec := httptest.NewRecorder()
			newHandler(http.StatusCreated, "application/json; charset=utf-8", true).ServeHTTP(rec, req)

			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201", rec.Code)
			}
			if tc.wantGzip {
				if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
					t.Fatalf("Content-Encoding = %q, want gzip", got)
				}
				if got := rec.Header().Get("Content-Length"); got != "" {
					t.Errorf("Content-Length = %q on compressed response", got)
				}
				if got := gunzipBody(t, rec.Body.Bytes()); !bytes.Equal(got, body) {
					t.Errorf("decompressed body differs from original")
				}
			} else {
				if got := rec.Header().Get("Content-Encoding"); got != "" {
					t.Errorf("Content-Encoding = %q, want identity", got)
				}
				if !bytes.Equal(rec.Body.Bytes(), body) {
					t.Errorf("identity body differs from original")
				}
				if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(body)) {
					t.Errorf("Content-Length = %q, want %d", got, len(body))
				}
			}
			if tc.wantVary {
				if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
					t.Errorf("Vary = %q, want Accept-Encoding", rec.Header().Get("Vary"))
				}
			} else if strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
				t.Errorf("Vary = %q on bypassed response", rec.Header().Get("Vary"))
			}
		})
	}
}

func TestCompressionMiddlewareSizeAndTypeRules(t *testing.T) {
	t.Run("small response stays identity", func(t *testing.T) {
		small := []byte(`{"ok":true,"detail":"` + strings.Repeat("x", 100) + `"}`)
		h := compressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(small)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("small response was compressed")
		}
		if !bytes.Equal(rec.Body.Bytes(), small) {
			t.Fatalf("small response body changed")
		}
		if rec.Header().Get("Content-Length") != strconv.Itoa(len(small)) {
			t.Errorf("Content-Length = %q, want %d", rec.Header().Get("Content-Length"), len(small))
		}
		if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
			t.Errorf("small compressible response missing Vary: %q", rec.Header().Get("Vary"))
		}
	})

	t.Run("incompressible type unchanged", func(t *testing.T) {
		png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0x42}, 2000)...)
		h := compressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(png)
		}))
		req := httptest.NewRequest(http.MethodGet, "/img", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("image/png was compressed")
		}
		if !bytes.Equal(rec.Body.Bytes(), png) {
			t.Fatalf("png body changed")
		}
		if strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
			t.Errorf("non-compressible response got Vary: %q", rec.Header().Get("Vary"))
		}
	})

	t.Run("existing content encoding not recompressed", func(t *testing.T) {
		payload := bytes.Repeat([]byte("already-encoded-"), 100)
		h := compressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "br")
			_, _ = w.Write(payload)
		}))
		req := httptest.NewRequest(http.MethodGet, "/api/thing", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "br" {
			t.Fatalf("Content-Encoding = %q, want br", got)
		}
		if !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("pre-encoded body changed")
		}
	})

	t.Run("content type sniffed when handler omits it", func(t *testing.T) {
		text := []byte(strings.Repeat("plain text body\n", 100))
		h := compressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(text)
		}))
		req := httptest.NewRequest(http.MethodGet, "/raw", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", got)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Errorf("Content-Type = %q, want sniffed text/plain", ct)
		}
		if !bytes.Equal(gunzipBody(t, rec.Body.Bytes()), text) {
			t.Fatalf("decompressed sniffed body differs")
		}
	})

	t.Run("no body status", func(t *testing.T) {
		called := false
		h := compressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusNoContent)
		}))
		req := httptest.NewRequest(http.MethodPost, "/api/thing", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if !called || rec.Code != http.StatusNoContent {
			t.Fatalf("called=%v status=%d, want 204", called, rec.Code)
		}
		if rec.Body.Len() != 0 || rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("204 response has body or encoding: %q %q", rec.Body.String(), rec.Header().Get("Content-Encoding"))
		}
	})

	t.Run("response cache-control no-transform", func(t *testing.T) {
		payload := bytes.Repeat([]byte("transform-me"), 100)
		h := compressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Cache-Control", "no-transform")
			_, _ = w.Write(payload)
		}))
		req := httptest.NewRequest(http.MethodGet, "/text", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("no-transform response was compressed")
		}
		if !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("no-transform body changed")
		}
	})
}

func TestCompressionMiddlewareStreamingFlush(t *testing.T) {
	h := compressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Errorf("wrapped writer does not implement http.Flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(": connected\n\n"))
		flusher.Flush()
		_, _ = w.Write([]byte("data: {}\n\n"))
		flusher.Flush()
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/events", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("event stream was compressed")
	}
	if !rec.Flushed {
		t.Fatalf("underlying writer was not flushed")
	}
	want := ": connected\n\ndata: {}\n\n"
	if rec.Body.String() != want {
		t.Fatalf("stream body = %q, want %q", rec.Body.String(), want)
	}
}

func TestCompressionMiddlewareCompressedFlush(t *testing.T) {
	chunk := bytes.Repeat([]byte("compressible stream data\n"), 40)
	h := compressionMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(chunk)
		flusher.Flush()
		_, _ = w.Write(chunk)
	}))
	req := httptest.NewRequest(http.MethodGet, "/stream", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
	}
	if !rec.Flushed {
		t.Fatalf("underlying writer was not flushed")
	}
	want := append(append([]byte{}, chunk...), chunk...)
	if got := gunzipBody(t, rec.Body.Bytes()); !bytes.Equal(got, want) {
		t.Fatalf("flushed compressed body mismatch")
	}
}

func TestCompressionMiddlewareRecovery(t *testing.T) {
	h := compressionMiddleware(recoverMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})))
	req := httptest.NewRequest(http.MethodGet, "/api/boom", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("small panic response should remain identity")
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("panic response is not valid JSON: %v", err)
	}
	if body["title"] != "internal_error" {
		t.Fatalf("panic response title = %v", body["title"])
	}
}

func TestCompressionOnEmbeddedAssets(t *testing.T) {
	js := bytes.Repeat([]byte("console.log('mail client asset');\n"), 200)
	assets := fstest.MapFS{
		"index.html":              {Data: []byte("<!doctype html><div id=app></div>")},
		"assets/index-abc123.js":  {Data: js},
		"assets/index-abc123.css": {Data: []byte(strings.Repeat("body{margin:0}\n", 100))},
	}
	handler := NewServerWithAssets(nil, assets).Handler()

	t.Run("asset gzip", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/assets/index-abc123.js", nil)
		req.Header.Set("Accept-Encoding", "gzip, br")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", got)
		}
		if got := rec.Header().Get("Content-Length"); got != "" {
			t.Errorf("Content-Length = %q on compressed asset", got)
		}
		if got := rec.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
			t.Errorf("Vary = %q, want Accept-Encoding", got)
		}
		if !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
			t.Errorf("Cache-Control = %q, want immutable", rec.Header().Get("Cache-Control"))
		}
		if got := gunzipBody(t, rec.Body.Bytes()); !bytes.Equal(got, js) {
			t.Fatalf("decompressed asset differs from source")
		}
	})

	t.Run("asset identity without gzip", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/assets/index-abc123.js", nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("asset compressed without Accept-Encoding: %q", rec.Header().Get("Content-Encoding"))
		}
		if !bytes.Equal(rec.Body.Bytes(), js) {
			t.Fatalf("identity asset differs from source")
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(js)) {
			t.Errorf("Content-Length = %q, want %d", got, len(js))
		}
		if got := rec.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
			t.Errorf("Vary = %q, want Accept-Encoding", got)
		}
	})

	t.Run("asset range remains identity", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/assets/index-abc123.js", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		req.Header.Set("Range", "bytes=0-15")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusPartialContent {
			t.Fatalf("status = %d, want 206", rec.Code)
		}
		if rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("range response was compressed")
		}
		if !bytes.Equal(rec.Body.Bytes(), js[:16]) {
			t.Fatalf("range body = %q, want %q", rec.Body.Bytes(), js[:16])
		}
	})

	t.Run("small index stays identity", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Accept", "text/html")
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("small index was compressed")
		}
		if !strings.Contains(rec.Body.String(), "id=app") {
			t.Fatalf("index body changed: %q", rec.Body.String())
		}
	})

	t.Run("head is not compressed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/assets/index-abc123.js", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("HEAD response was compressed")
		}
	})
}

func TestCompressionOverRealHTTPResponse(t *testing.T) {
	js := bytes.Repeat([]byte("export const value = 'compressed over http';\n"), 300)
	assets := fstest.MapFS{
		"index.html":             {Data: []byte("<!doctype html><div id=app></div>")},
		"assets/index-real-1.js": {Data: js},
	}
	srv := httptest.NewServer(NewServerWithAssets(nil, assets).Handler())
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/assets/index-real-1.js", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET asset: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read asset body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := resp.Header.Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
		t.Errorf("Vary = %q, want Accept-Encoding", got)
	}
	if got := gunzipBody(t, raw); !bytes.Equal(got, js) {
		t.Fatalf("decompressed HTTP body differs from source")
	}
}

func TestAcceptsGzip(t *testing.T) {
	cases := []struct {
		value string
		want  bool
	}{
		{"gzip", true},
		{"GZIP", true},
		{"x-gzip", true},
		{"br, gzip;q=0.8", true},
		{"gzip;q=0", false},
		{"gzip;q=0.000", false},
		{"gzip;q=0.001", true},
		{"gzip;q=bogus", false},
		{"br", false},
		{"", false},
		{"*", true},
		{"*;q=0", false},
		{"gzip;q=0, *", false},
		{"br, *;q=0.2", true},
		{"identity", false},
	}
	for _, tc := range cases {
		h := http.Header{}
		if tc.value != "" {
			h.Set("Accept-Encoding", tc.value)
		}
		if got := acceptsGzip(h); got != tc.want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

func TestCompressibleContentType(t *testing.T) {
	cases := []struct {
		contentType string
		want        bool
	}{
		{"text/html; charset=utf-8", true},
		{"text/css", true},
		{"text/javascript; charset=utf-8", true},
		{"text/plain", true},
		{"text/event-stream", false},
		{"application/json", true},
		{"application/json; charset=utf-8", true},
		{"application/openapi+json", true},
		{"application/manifest+json", true},
		{"application/xml", true},
		{"application/xhtml+xml", true},
		{"image/svg+xml", true},
		{"application/javascript", true},
		{"image/png", false},
		{"font/woff2", false},
		{"application/octet-stream", false},
		{"application/gzip", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := compressibleContentType(tc.contentType); got != tc.want {
			t.Errorf("compressibleContentType(%q) = %v, want %v", tc.contentType, got, tc.want)
		}
	}
}
