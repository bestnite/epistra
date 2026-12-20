package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
