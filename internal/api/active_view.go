package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"mail/internal/viewstate"
)

const activeViewMaxBodyBytes = 4 << 10

type activeViewRequest struct {
	Scope     string `json:"scope"`
	MailboxID string `json:"mailboxId"`
	FolderID  string `json:"folderId"`
}

// handleActiveViewPut registers or refreshes the list view a client tab is
// currently displaying. The view expires unless the tab keeps heartbeating.
func (s *Server) handleActiveViewPut(w http.ResponseWriter, r *http.Request) {
	sess, core, ok := s.rawAuthWeb(w, r)
	if !ok {
		return
	}
	if err := checkCSRF(sess, r.Header.Get(CSRFTokenHeader)); err != nil {
		WriteAPIError(w, err)
		return
	}
	if core == nil || core.Views == nil {
		WriteAPIError(w, APIError(http.StatusServiceUnavailable, "unavailable", "view state is unavailable"))
		return
	}

	var body activeViewRequest
	if r.Body == nil {
		WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_input", "invalid request body"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, activeViewMaxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			WriteAPIError(w, ErrBodyTooLarge)
			return
		}
		WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_input", "invalid request body"))
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_input", "invalid request body"))
		return
	}

	id := chi.URLParam(r, "viewId")
	scope := viewstate.Scope(body.Scope)
	if err := core.Views.Put(id, scope, body.MailboxID, body.FolderID); err != nil {
		switch {
		case errors.Is(err, viewstate.ErrInvalidID):
			WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_input", "invalid view id"))
		case errors.Is(err, viewstate.ErrInvalidScope):
			WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_input", "invalid view scope"))
		case errors.Is(err, viewstate.ErrInvalidTarget):
			WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_input", "invalid view target"))
		default:
			WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_input", "invalid active view"))
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

// handleActiveViewDelete removes a client tab's view registration.
func (s *Server) handleActiveViewDelete(w http.ResponseWriter, r *http.Request) {
	sess, core, ok := s.rawAuthWeb(w, r)
	if !ok {
		return
	}
	if err := checkCSRF(sess, r.Header.Get(CSRFTokenHeader)); err != nil {
		WriteAPIError(w, err)
		return
	}
	if core == nil || core.Views == nil {
		WriteAPIError(w, APIError(http.StatusServiceUnavailable, "unavailable", "view state is unavailable"))
		return
	}
	core.Views.Delete(chi.URLParam(r, "viewId"))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func init() {
	registerRawMount(func(r chi.Router, s *Server) {
		r.Put("/api/active-view/{viewId}", s.handleActiveViewPut)
		r.Delete("/api/active-view/{viewId}", s.handleActiveViewDelete)
	})
}
