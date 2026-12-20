package gmail

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestGmailRequestCost(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		query  url.Values
		want   int
	}{
		{"list", http.MethodGet, "/users/me/messages", url.Values{"format": {"metadata"}}, 5},
		{"metadata", http.MethodGet, "/users/me/messages/m1", url.Values{"format": {"metadata"}}, 20},
		{"minimal", http.MethodGet, "/users/me/messages/m1", url.Values{"format": {"minimal"}}, 20},
		{"full", http.MethodGet, "/users/me/messages/m1", url.Values{"format": {"full"}}, 60},
		{"default full", http.MethodGet, "/users/me/messages/m1", nil, 60},
		{"raw", http.MethodGet, "/users/me/messages/m1", url.Values{"format": {"raw"}}, 60},
		{"attachment", http.MethodGet, "/users/me/messages/m1/attachments/a1", nil, 20},
		{"history", http.MethodGet, "/users/me/history", nil, 2},
		{"profile", http.MethodGet, "/users/me/profile", nil, 1},
		{"labels", http.MethodGet, "/users/me/labels", nil, 1},
		{"send", http.MethodPost, "/users/me/messages/send", nil, 100},
	}
	for _, tc := range cases {
		if got := gmailRequestCost(tc.method, tc.path, tc.query); got != tc.want {
			t.Errorf("%s cost = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestQuotaLimiterWaitsAndHonorsCancellation(t *testing.T) {
	q := newQuotaLimiter(60_000, gmailMaxRequestCost) // 1000 units/second
	if err := q.Wait(context.Background(), 100); err != nil {
		t.Fatalf("initial Wait: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := q.Wait(ctx, 100); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Wait error = %v, want DeadlineExceeded", err)
	}
}

func TestQuotaAPIErrorIsRateLimited(t *testing.T) {
	body := []byte(`{"error":{"code":403,"message":"Quota exceeded for quota metric 'Total Query Cost' and limit 'Units per minute per user' of service 'gmail.googleapis.com'.","status":"PERMISSION_DENIED","errors":[{"reason":"rateLimitExceeded"}]}}`)
	ae := parseAPIError(http.StatusForbidden, nil, body)
	if !errors.Is(ae, domain.ErrRateLimited) || errors.Is(ae, domain.ErrForbidden) || !ae.Temporary() {
		t.Fatalf("quota APIError = %+v (rate=%v forbidden=%v temp=%v)", ae, errors.Is(ae, domain.ErrRateLimited), errors.Is(ae, domain.ErrForbidden), ae.Temporary())
	}
	plain := parseAPIError(http.StatusForbidden, nil, []byte(`{"error":{"code":403,"message":"Forbidden","status":"PERMISSION_DENIED"}}`))
	if !errors.Is(plain, domain.ErrForbidden) || errors.Is(plain, domain.ErrRateLimited) {
		t.Fatalf("plain 403 APIError = %+v", plain)
	}
}
