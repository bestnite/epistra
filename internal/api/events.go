package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
)

// handleEvents serves a long-lived SSE stream of coarse UI refresh hints.
// Authentication happens once at connection time; the stream carries no mail
// content and cannot be used to mutate state.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	_, core, ok := s.rawAuthWeb(w, r)
	if !ok {
		return
	}
	if core == nil || core.Events == nil {
		WriteAPIError(w, APIError(http.StatusServiceUnavailable, "unavailable", "events are unavailable"))
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		WriteAPIError(w, APIError(http.StatusServiceUnavailable, "unavailable", "streaming is unavailable"))
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-store")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	ch, cancel := core.Events.Subscribe()
	defer cancel()
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			payload := map[string]any{"kind": ev.Kind, "id": ev.ID}
			for k, v := range ev.Data {
				payload[k] = v
			}
			data, err := json.Marshal(payload)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", ev.ID, data); err != nil {
				return
			}
			flusher.Flush()
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func init() {
	registerRawMount(func(r chi.Router, s *Server) {
		r.Get("/api/events", s.handleEvents)
	})
}
