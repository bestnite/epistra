package api

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"mail/internal/realtime"
)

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
