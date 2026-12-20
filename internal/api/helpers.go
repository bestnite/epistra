package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"mail/internal/app"
	"mail/internal/auth"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/settings"
)

const (
	// SessionCookieName carries the raw session token for web, setup and
	// recovery sessions. Only its SHA-256 hash is stored server-side.
	SessionCookieName = "mail_session"
	// CSRFTokenHeader is required on every mutating authenticated request.
	CSRFTokenHeader = "X-CSRF-Token"
	// OwnerName is the single owner's display name in session responses.
	OwnerName = "owner"
)

// SessionView is the non-secret public description of an authenticated
// session.
type SessionView struct {
	ID         string     `json:"id"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	FreshUntil *time.Time `json:"freshUntil,omitempty"`
	Kind       string     `json:"kind"`
}

func newSessionView(sess *domain.Session) *SessionView {
	if sess == nil {
		return nil
	}
	v := &SessionView{
		ID:        sess.ID,
		ExpiresAt: sess.ExpiresAt.UTC(),
		Kind:      sess.Kind,
	}
	if !sess.FreshUntil.IsZero() {
		f := sess.FreshUntil.UTC()
		v.FreshUntil = &f
	}
	return v
}

// newSessionCookie builds the Set-Cookie value for a freshly issued session.
func newSessionCookie(rawToken string, expiresAt time.Time) http.Cookie {
	now := time.Now().UTC()
	maxAge := int(expiresAt.Sub(now) / time.Second)
	if maxAge < 1 {
		maxAge = 1
	}
	return http.Cookie{
		Name:     SessionCookieName,
		Value:    rawToken,
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
		Expires:  expiresAt.UTC(),
	}
}

// clearSessionCookie builds an expired cookie that removes mail_session.
func clearSessionCookie() http.Cookie {
	return http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(1, 0).UTC(),
	}
}

func sessionCookieHeaders(rawToken string, expiresAt time.Time) []string {
	c := newSessionCookie(rawToken, expiresAt)
	return []string{c.String()}
}

func clearSessionCookieHeaders() []string {
	c := clearSessionCookie()
	return []string{c.String()}
}

// localAuth returns the bootstrap/recovery auth service. Unlike core.Auth it
// remains available when the active database is unavailable.
func (s *Server) localAuth() *auth.Service {
	if s == nil || s.RT == nil {
		return nil
	}
	return s.RT.LocalAuth()
}

// coreOr503 returns the initialized runtime services or a sanitized error:
// 409 setup_required before activation, 503 database_unavailable when the
// active database cannot be opened.
func (s *Server) coreOr503() (*app.Core, error) {
	if s == nil || s.RT == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	if !s.RT.Initialized() {
		return nil, APIError(http.StatusConflict, "setup_required", "setup is not complete")
	}
	core, err := s.RT.Core()
	if err != nil || core == nil {
		return nil, APIError(http.StatusServiceUnavailable, "database_unavailable", "database is unavailable")
	}
	if core.Auth == nil {
		return nil, APIError(http.StatusServiceUnavailable, "database_unavailable", "database is unavailable")
	}
	return core, nil
}

// checkCSRF validates the double-submit synchronizer token against the
// session's stored CSRF token in constant time.
func checkCSRF(session *domain.Session, header string) error {
	token := strings.TrimSpace(header)
	if session == nil || session.CSRF == "" || token == "" || !crypto.ConstantTimeEqual(session.CSRF, token) {
		return APIError(http.StatusForbidden, "csrf_invalid", "CSRF token is missing or invalid")
	}
	return nil
}

// authWeb authenticates a web session cookie and, for mutating requests,
// verifies the X-CSRF-Token header. Every state-changing /api operation must
// call this with mutating=true. Session tokens are looked up in the active
// database, so a degraded database returns 503 database_unavailable.
func (s *Server) authWeb(ctx context.Context, token, csrf string, mutating bool) (*domain.Session, *app.Core, error) {
	if strings.TrimSpace(token) == "" {
		return nil, nil, APIError(http.StatusUnauthorized, "unauthorized", "authentication required")
	}
	core, err := s.coreOr503()
	if err != nil {
		return nil, nil, err
	}
	sess, err := core.Auth.Authenticate(ctx, token)
	if err != nil {
		if errors.Is(err, domain.ErrUnauthorized) {
			return nil, nil, MapError(err)
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, nil, MapError(err)
		}
		return nil, nil, APIError(http.StatusServiceUnavailable, "database_unavailable", "database is unavailable")
	}
	if sess == nil {
		return nil, nil, APIError(http.StatusUnauthorized, "unauthorized", "authentication required")
	}
	if mutating {
		if err := checkCSRF(sess, csrf); err != nil {
			return nil, nil, err
		}
	}
	return sess, core, nil
}

// authSetup authenticates an unlocked setup session cookie and verifies CSRF
// for mutating wizard steps.
func (s *Server) authSetup(ctx context.Context, token, csrf string, mutating bool) (*domain.Session, error) {
	la := s.localAuth()
	if la == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	if strings.TrimSpace(token) == "" {
		return nil, APIError(http.StatusUnauthorized, "unauthorized", "authentication required")
	}
	sess, err := la.SetupSession(ctx, token)
	if err != nil {
		if errors.Is(err, domain.ErrUnavailable) {
			return nil, APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
		}
		return nil, MapError(err)
	}
	if sess == nil {
		return nil, APIError(http.StatusUnauthorized, "unauthorized", "authentication required")
	}
	if mutating {
		if err := checkCSRF(sess, csrf); err != nil {
			return nil, err
		}
	}
	return sess, nil
}

// authRecovery authenticates a recovery session cookie and verifies CSRF for
// mutating repair steps. LocalAuth reads the bootstrap state so this works
// while the active database is unavailable.
func (s *Server) authRecovery(ctx context.Context, token, csrf string, mutating bool) (*domain.Session, error) {
	la := s.localAuth()
	if la == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	if strings.TrimSpace(token) == "" {
		return nil, APIError(http.StatusUnauthorized, "unauthorized", "authentication required")
	}
	sess, err := la.RecoverySession(ctx, token)
	if err != nil {
		if errors.Is(err, domain.ErrUnavailable) {
			return nil, APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
		}
		return nil, MapError(err)
	}
	if sess == nil {
		return nil, APIError(http.StatusUnauthorized, "unauthorized", "authentication required")
	}
	if mutating {
		if err := checkCSRF(sess, csrf); err != nil {
			return nil, err
		}
	}
	return sess, nil
}

// requireFresh enforces the fresh-authentication window for sensitive changes.
// When security.requireReauthForSensitive is explicitly disabled in settings,
// the check is skipped. Errors map to 403 reauth_required.
func (s *Server) requireFresh(ctx context.Context, core *app.Core, session *domain.Session) error {
	if core == nil || core.Auth == nil {
		return APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	if core.Settings != nil {
		if enabled, err := core.Settings.Bool(ctx, "", settings.KeySensitiveReauth); err == nil && !enabled {
			return nil
		}
	}
	if err := core.Auth.RequireFresh(session); err != nil {
		return MapError(err)
	}
	return nil
}

// requireFreshStrict enforces the fresh-auth window regardless of the
// security.requireReauthForSensitive preference. It protects the security
// settings themselves, settings imports and other flows that could otherwise
// disable or bypass fresh authentication.
func (s *Server) requireFreshStrict(core *app.Core, session *domain.Session) error {
	if core == nil || core.Auth == nil {
		return APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	if session == nil {
		return newEnvelope(http.StatusForbidden, "reauth_required", "reauth_required", "fresh authentication required")
	}
	if err := core.Auth.RequireFresh(session); err != nil {
		return MapError(err)
	}
	return nil
}

// validateCSRFForSession is exported within the package for the rare handler
// (idempotent logout) that validates a session without using authWeb.
func validateCSRFForSession(session *domain.Session, csrf string) error {
	return checkCSRF(session, csrf)
}
