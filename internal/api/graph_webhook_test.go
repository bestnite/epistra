package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestGraphWebhookValidationTokenAndBadBody(t *testing.T) {
	s := NewServer(nil)
	req := httptest.NewRequest(http.MethodPost, "/api/providers/graph/notifications?validationToken=abc%2Bdef%3D", nil)
	rec := httptest.NewRecorder()
	s.handleGraphNotifications(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "abc+def=" ||
		!strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("validation response code=%d body=%q type=%q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	req = httptest.NewRequest(http.MethodPost, "/api/providers/graph/notifications", strings.NewReader("{"))
	rec = httptest.NewRecorder()
	s.handleGraphNotifications(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid body status = %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/providers/graph/notifications", nil)
	rec = httptest.NewRecorder()
	s.handleGraphNotifications(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d", rec.Code)
	}
}

func TestGraphWebhookRejectsTooManyEventsAndRateLimits(t *testing.T) {
	s := NewServer(nil)
	var events []string
	for i := 0; i < maxGraphWebhookEvents+1; i++ {
		events = append(events, "{}")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/providers/graph/notifications", strings.NewReader(`{"value":[`+strings.Join(events, ",")+`]}`))
	rec := httptest.NewRecorder()
	s.handleGraphNotifications(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "too many events") {
		t.Fatalf("too many events code=%d body=%q", rec.Code, rec.Body.String())
	}

	s = NewServer(nil)
	s.graphWebhookLimiter = newWebhookRateLimiter(2, time.Minute)
	for i := 0; i < 2; i++ {
		req = httptest.NewRequest(http.MethodPost, "/api/providers/graph/notifications", strings.NewReader("{"))
		rec = httptest.NewRecorder()
		s.handleGraphNotifications(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("limited request %d code=%d", i+1, rec.Code)
		}
	}
	req = httptest.NewRequest(http.MethodPost, "/api/providers/graph/notifications", strings.NewReader("{}"))
	rec = httptest.NewRecorder()
	s.handleGraphNotifications(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("rate limited code=%d retry=%q body=%q", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
}
