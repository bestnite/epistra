package api

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"mail/internal/domain"
	"mail/internal/notifications"
)

const (
	notifyOpenNoticePath = "/?notice=message_unavailable"
	notifyOpenMaxToken   = 512
)

// notifyOpenRedirect emits a local relative redirect with no-store and
// no-referrer headers. Callers must only pass fixed local paths or paths built
// from validated local parameters.
func notifyOpenRedirect(w http.ResponseWriter, location string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusFound)
	_, _ = w.Write([]byte("Redirecting\n"))
}

func notifyOpenLoginRedirect(token string) string {
	return "/login?next=" + url.QueryEscape("/open/"+token)
}

// handleNotifyOpen resolves an opaque notification deep-link token without
// logging it or reflecting it outside the local login next parameter. Invalid
// or expired tokens return to the local unavailable notice, unauthenticated
// browsers go to login and preserve the local link, and authenticated browsers
// are sent to the deterministic local message view.
func (s *Server) handleNotifyOpen(w http.ResponseWriter, r *http.Request) {
	if r == nil || w == nil {
		return
	}
	token := chi.URLParam(r, "token")
	if token == "" || len(token) > notifyOpenMaxToken || notifyHasControl(token) ||
		strings.ContainsAny(token, " \t\r\n") || !utf8.ValidString(token) {
		notifyOpenRedirect(w, notifyOpenNoticePath)
		return
	}
	if s == nil || s.RT == nil {
		notifyOpenRedirect(w, notifyOpenNoticePath)
		return
	}
	core, err := s.RT.Core()
	if err != nil || core == nil || core.Store == nil || core.Auth == nil || core.Store.Links() == nil {
		notifyOpenRedirect(w, notifyOpenNoticePath)
		return
	}
	ctx := r.Context()
	now := time.Now().UTC()
	link, err := core.Store.Links().GetLink(ctx, notifications.HashLinkToken(token))
	if err != nil {
		notifyOpenRedirect(w, notifyOpenNoticePath)
		return
	}
	if link == nil {
		notifyOpenRedirect(w, notifyOpenNoticePath)
		return
	}
	if !link.ExpiresAt.IsZero() && !now.Before(link.ExpiresAt) {
		// Best-effort cleanup; retention pruning also removes expired rows.
		_, _ = core.Store.Links().DeleteExpiredLinks(ctx, now)
		notifyOpenRedirect(w, notifyOpenNoticePath)
		return
	}
	rawSession := ""
	if cookie, err := r.Cookie(SessionCookieName); err == nil && cookie != nil {
		rawSession = strings.TrimSpace(cookie.Value)
	}
	if rawSession == "" {
		notifyOpenRedirect(w, notifyOpenLoginRedirect(token))
		return
	}
	sess, err := core.Auth.Authenticate(ctx, rawSession)
	if err != nil || sess == nil {
		if err != nil && errors.Is(err, domain.ErrUnavailable) {
			notifyOpenRedirect(w, notifyOpenNoticePath)
			return
		}
		notifyOpenRedirect(w, notifyOpenLoginRedirect(token))
		return
	}
	messageID := strings.TrimSpace(link.MessageID)
	if strings.TrimSpace(link.MailboxID) != "" && strings.TrimSpace(link.ProviderID) != "" {
		messageID = domain.MessageID(link.MailboxID, link.ProviderID)
	}
	if messageID == "" || notifyHasControl(messageID) || !utf8.ValidString(messageID) {
		notifyOpenRedirect(w, notifyOpenNoticePath)
		return
	}
	notifyOpenRedirect(w, "/?message="+url.QueryEscape(messageID))
}

func init() {
	registerRawMount(func(r chi.Router, s *Server) {
		r.Get("/open/{token}", s.handleNotifyOpen)
	})
}
