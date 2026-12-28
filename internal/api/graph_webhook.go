package api

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"mail/internal/realtime"
)

const (
	maxGraphWebhookEvents = 100
	maxWebhookLimiterKeys = 1024
)

type webhookWindowEntry struct {
	start time.Time
	count int
}

type webhookRateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	now     func() time.Time
	entries map[string]webhookWindowEntry
}

func newWebhookRateLimiter(limit int, window time.Duration) *webhookRateLimiter {
	if limit < 1 {
		limit = 1
	}
	if window <= 0 {
		window = time.Minute
	}
	return &webhookRateLimiter{
		limit:   limit,
		window:  window,
		now:     time.Now,
		entries: make(map[string]webhookWindowEntry),
	}
}

func (l *webhookRateLimiter) allow(key string) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e, ok := l.entries[key]
	if !ok || now.Sub(e.start) >= l.window {
		if !ok && len(l.entries) >= maxWebhookLimiterKeys {
			var oldestKey string
			var oldest time.Time
			for k, v := range l.entries {
				if oldestKey == "" || v.start.Before(oldest) {
					oldestKey, oldest = k, v.start
				}
			}
			delete(l.entries, oldestKey)
		}
		l.entries[key] = webhookWindowEntry{start: now, count: 1}
		return true
	}
	if e.count >= l.limit {
		return false
	}
	e.count++
	l.entries[key] = e
	return true
}

// handleGraphNotifications receives Microsoft Graph subscription validation
// and change notifications. The route is intentionally outside session auth:
// Graph proves knowledge of the per-subscription clientState secret, and the
// payload is treated only as a wake-up hint.
func (s *Server) handleGraphNotifications(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		WriteAPIError(w, APIError(http.StatusMethodNotAllowed, "method_not_allowed", "POST is required"))
		return
	}
	if token := r.URL.Query().Get("validationToken"); token != "" {
		h := w.Header()
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, token)
		return
	}
	if s.graphWebhookLimiter != nil && !s.graphWebhookLimiter.allow(clientIPFrom(r.Context())) {
		w.Header().Set("Retry-After", "60")
		WriteAPIError(w, APIError(http.StatusTooManyRequests, "rate_limited", "too many requests"))
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_request", "notification body is unreadable"))
		return
	}
	var payload struct {
		Value []realtime.GraphEvent `json:"value"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_request", "notification body is invalid"))
		return
	}
	if len(payload.Value) > maxGraphWebhookEvents {
		WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_request", "notification body has too many events"))
		return
	}
	core, err := s.RT.Core()
	if err != nil || core == nil || core.Realtime == nil {
		WriteAPIError(w, APIError(http.StatusServiceUnavailable, "unavailable", "realtime service is unavailable"))
		return
	}
	core.Realtime.HandleGraphEvents(r.Context(), payload.Value)
	w.WriteHeader(http.StatusAccepted)
}

func init() {
	registerRawMount(func(r chi.Router, s *Server) {
		r.Post("/api/providers/graph/notifications", s.handleGraphNotifications)
	})
}
