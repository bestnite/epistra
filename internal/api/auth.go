package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/auth"
	"mail/internal/domain"
)

type apiOwnerView struct {
	Name string `json:"name"`
}

type loginInput struct {
	UserAgent string `header:"User-Agent"`
	Body      struct {
		Password string `json:"password"`
		TOTPCode string `json:"totpCode,omitempty"`
	}
}

type loginResponse struct {
	Authenticated bool         `json:"authenticated"`
	User          apiOwnerView `json:"user"`
	CSRFToken     string       `json:"csrfToken"`
	SessionID     string       `json:"sessionId"`
	ExpiresAt     time.Time    `json:"expiresAt"`
	FreshUntil    *time.Time   `json:"freshUntil,omitempty"`
	Session       *SessionView `json:"session"`
}

type loginOutput struct {
	SetCookie []string `header:"Set-Cookie"`
	Body      loginResponse
}

func (s *Server) handleLogin(ctx context.Context, in *loginInput) (*loginOutput, error) {
	core, err := s.coreOr503()
	if err != nil {
		return nil, err
	}
	sess, rawToken, err := core.Auth.LoginWithTOTP(ctx, in.Body.Password, in.Body.TOTPCode, clientIPFrom(ctx), in.UserAgent)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrTOTPRequired):
			return nil, APIError(http.StatusUnauthorized, "totp_required", "two-factor code required")
		case errors.Is(err, auth.ErrTOTPInvalid):
			return nil, APIError(http.StatusUnauthorized, "totp_invalid", "invalid two-factor code")
		case errors.Is(err, domain.ErrUnauthorized):
			return nil, APIError(http.StatusUnauthorized, "unauthorized", "invalid credentials")
		}
		return nil, MapError(err)
	}
	if sess == nil || rawToken == "" {
		return nil, APIError(http.StatusUnauthorized, "unauthorized", "authentication required")
	}
	return buildLoginOutput(sess, rawToken), nil
}

// buildLoginOutput assembles the shared login response used by password and
// passkey logins.
func buildLoginOutput(sess *domain.Session, rawToken string) *loginOutput {
	out := &loginOutput{}
	out.SetCookie = sessionCookieHeaders(rawToken, sess.ExpiresAt)
	out.Body = loginResponse{
		Authenticated: true,
		User:          apiOwnerView{Name: OwnerName},
		CSRFToken:     sess.CSRF,
		SessionID:     sess.ID,
		ExpiresAt:     sess.ExpiresAt.UTC(),
		Session:       newSessionView(sess),
	}
	if !sess.FreshUntil.IsZero() {
		f := sess.FreshUntil.UTC()
		out.Body.FreshUntil = &f
	}
	return out
}

type logoutInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
}

type logoutOutput struct {
	SetCookie []string `header:"Set-Cookie"`
	Body      struct {
		OK bool `json:"ok"`
	}
}

// handleLogout is idempotent: invalid, expired or absent sessions still clear
// the client cookie and return ok. A valid session must present a matching
// CSRF token before it is revoked.
func (s *Server) handleLogout(ctx context.Context, in *logoutInput) (*logoutOutput, error) {
	out := &logoutOutput{}
	out.Body.OK = true
	clearCookie := true

	token := in.Session
	if token != "" {
		if core, err := s.RT.Core(); err == nil && core != nil && core.Auth != nil {
			sess, aerr := core.Auth.Authenticate(ctx, token)
			if aerr == nil && sess != nil {
				if err := validateCSRFForSession(sess, in.CSRF); err != nil {
					return nil, err
				}
				_ = core.Auth.Logout(ctx, sess.ID)
				if core.Reader != nil {
					core.Reader.ClearSession(sess.ID)
				}
			}
		}
	}
	if clearCookie {
		out.SetCookie = clearSessionCookieHeaders()
	}
	return out, nil
}

// sessionBlock exposes a valid setup or recovery session without claiming the
// browser is signed in as the web owner.
type sessionBlock struct {
	Authenticated bool       `json:"authenticated"`
	CSRFToken     string     `json:"csrfToken,omitempty"`
	SessionID     string     `json:"sessionId,omitempty"`
	ExpiresAt     *time.Time `json:"expiresAt,omitempty"`
	Kind          string     `json:"kind,omitempty"`
}

type sessionResponse struct {
	Authenticated  bool            `json:"authenticated"`
	CSRFToken      string          `json:"csrfToken,omitempty"`
	Session        *SessionView    `json:"session,omitempty"`
	User           *apiOwnerView   `json:"user,omitempty"`
	AuthMethods    authMethodsView `json:"authMethods"`
	NeedsSetup     bool            `json:"needsSetup"`
	SetupDisabled  bool            `json:"setupDisabled"`
	SetupAuthed    bool            `json:"setupAuthed"`
	RecoveryAuthed bool            `json:"recoveryAuthed"`
	Setup          *sessionBlock   `json:"setup,omitempty"`
	Recovery       *sessionBlock   `json:"recovery,omitempty"`
	Ready          bool            `json:"ready"`
	InitError      string          `json:"initError,omitempty"`
	Version        string          `json:"version"`
}

type authMethodsView struct {
	TOTPEnabled  bool `json:"totpEnabled"`
	PasskeyCount int  `json:"passkeyCount"`
}

type sessionOutput struct {
	Body sessionResponse
}

func (s *Server) handleSession(ctx context.Context, in *struct {
	Session string `cookie:"mail_session"`
}) (*sessionOutput, error) {
	out := &sessionOutput{}
	body := &out.Body
	body.Version = s.versionString()

	la := s.localAuth()
	if la != nil {
		status, err := la.Status()
		if err != nil {
			return nil, MapError(err)
		}
		body.NeedsSetup = status.NeedsSetup
		body.SetupDisabled = status.SetupDisabled
	}
	initialized := false
	if s.RT != nil {
		initialized = s.RT.Initialized()
		body.Ready = s.RT.Ready()
		body.InitError = s.RT.InitError()
	}
	// authMethods is always present: uninitialized or degraded installations
	// report the zero values. Reading the bootstrap profile does not require the
	// database, so the local auth service supplies it even while the database is
	// unavailable.
	if la != nil {
		if totpEnabled, passkeyCount, err := la.AuthMethods(ctx); err == nil {
			body.AuthMethods = authMethodsView{TOTPEnabled: totpEnabled, PasskeyCount: passkeyCount}
		}
	}
	token := in.Session
	if token == "" {
		return out, nil
	}

	if initialized && s.RT != nil {
		if core, err := s.RT.Core(); err == nil && core != nil && core.Auth != nil {
			if sess, err := core.Auth.Authenticate(ctx, token); err == nil && sess != nil {
				body.Authenticated = true
				body.CSRFToken = sess.CSRF
				body.Session = newSessionView(sess)
				body.User = &apiOwnerView{Name: OwnerName}
				return out, nil
			}
		}
	}
	if la != nil && !initialized {
		if sess, err := la.SetupSession(ctx, token); err == nil && sess != nil {
			body.SetupAuthed = true
			body.CSRFToken = sess.CSRF
			exp := sess.ExpiresAt.UTC()
			body.Setup = &sessionBlock{
				Authenticated: true,
				CSRFToken:     sess.CSRF,
				SessionID:     sess.ID,
				ExpiresAt:     &exp,
				Kind:          "setup",
			}
			return out, nil
		}
	}
	if la != nil && initialized {
		if sess, err := la.RecoverySession(ctx, token); err == nil && sess != nil {
			body.RecoveryAuthed = true
			body.CSRFToken = sess.CSRF
			exp := sess.ExpiresAt.UTC()
			body.Recovery = &sessionBlock{
				Authenticated: true,
				CSRFToken:     sess.CSRF,
				SessionID:     sess.ID,
				ExpiresAt:     &exp,
				Kind:          "recovery",
			}
			return out, nil
		}
	}
	return out, nil
}

type reauthInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Password string `json:"password"`
	}
}

type reauthOutput struct {
	Body struct {
		FreshUntil time.Time    `json:"freshUntil"`
		Session    *SessionView `json:"session,omitempty"`
	}
}

func (s *Server) handleReauth(ctx context.Context, in *reauthInput) (*reauthOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := core.Auth.ReauthLimited(ctx, sess, in.Body.Password, clientIPFrom(ctx)); err != nil {
		return nil, MapError(err)
	}
	out := &reauthOutput{}
	if sess.FreshUntil.IsZero() {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	out.Body.FreshUntil = sess.FreshUntil.UTC()
	out.Body.Session = newSessionView(sess)
	return out, nil
}

type changePasswordInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
	}
}

func (s *Server) handleChangePassword(ctx context.Context, in *changePasswordInput) (*apiOKOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := core.Auth.ChangePasswordLimited(ctx, sess, in.Body.CurrentPassword, in.Body.NewPassword, clientIPFrom(ctx)); err != nil {
		return nil, MapError(err)
	}
	out := &apiOKOutput{}
	out.Body.OK = true
	return out, nil
}

type sessionsOutput struct {
	Body struct {
		Sessions []auth.SessionInfo `json:"sessions"`
	}
}

func (s *Server) handleListSessions(ctx context.Context, in *struct {
	Session string `cookie:"mail_session"`
}) (*sessionsOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	list, err := core.Auth.ListSessions(ctx, sess.ID)
	if err != nil {
		return nil, MapError(err)
	}
	if list == nil {
		list = []auth.SessionInfo{}
	}
	out := &sessionsOutput{}
	out.Body.Sessions = list
	return out, nil
}

type revokeSessionInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
}

type revokeSessionOutput struct {
	SetCookie []string `header:"Set-Cookie"`
	Body      struct {
		OK bool `json:"ok"`
	}
}

func (s *Server) handleRevokeSession(ctx context.Context, in *revokeSessionInput) (*revokeSessionOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := core.Auth.RevokeSession(ctx, sess.ID, in.ID); err != nil {
		return nil, MapError(err)
	}
	if core.Reader != nil {
		core.Reader.ClearSession(in.ID)
	}
	out := &revokeSessionOutput{}
	out.Body.OK = true
	if in.ID == sess.ID {
		out.SetCookie = clearSessionCookieHeaders()
	}
	return out, nil
}

type renewRecoveryInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		CurrentPassword string `json:"currentPassword"`
	}
}

type renewRecoveryOutput struct {
	Body struct {
		RecoveryCredential string `json:"recoveryCredential"`
	}
}

func (s *Server) handleRenewRecoveryCredential(ctx context.Context, in *renewRecoveryInput) (*renewRecoveryOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFreshStrict(core, sess); err != nil {
		return nil, err
	}
	credential, err := core.Auth.RenewRecoveryCredentialLimited(ctx, sess, in.Body.CurrentPassword, clientIPFrom(ctx))
	if err != nil {
		return nil, MapError(err)
	}
	out := &renewRecoveryOutput{}
	out.Body.RecoveryCredential = credential
	return out, nil
}

type recoveryUnlockInput struct {
	Body struct {
		Credential string `json:"credential"`
	}
}

type recoveryUnlockOutput struct {
	SetCookie []string `header:"Set-Cookie"`
	Body      struct {
		OK        bool      `json:"ok"`
		CSRFToken string    `json:"csrfToken"`
		SessionID string    `json:"sessionId"`
		ExpiresAt time.Time `json:"expiresAt"`
		Kind      string    `json:"kind"`
	}
}

func (s *Server) handleRecoveryUnlock(ctx context.Context, in *recoveryUnlockInput) (*recoveryUnlockOutput, error) {
	la := s.localAuth()
	if la == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	rawToken, err := la.UnlockRecovery(ctx, in.Body.Credential, clientIPFrom(ctx))
	if err != nil {
		return nil, MapError(err)
	}
	sess, err := la.RecoverySession(ctx, rawToken)
	if err != nil || sess == nil {
		if err != nil {
			return nil, MapError(err)
		}
		return nil, APIError(http.StatusUnauthorized, "unauthorized", "authentication required")
	}
	out := &recoveryUnlockOutput{}
	out.SetCookie = sessionCookieHeaders(rawToken, sess.ExpiresAt)
	out.Body.OK = true
	out.Body.CSRFToken = sess.CSRF
	out.Body.SessionID = sess.ID
	out.Body.ExpiresAt = sess.ExpiresAt.UTC()
	out.Body.Kind = sess.Kind
	return out, nil
}

type recoveryDatabaseView struct {
	Engine           string `json:"engine,omitempty"`
	Host             string `json:"host,omitempty"`
	Port             int    `json:"port,omitempty"`
	Database         string `json:"database,omitempty"`
	User             string `json:"user,omitempty"`
	SQLitePath       string `json:"sqlitePath,omitempty"`
	SSLMode          string `json:"sslMode,omitempty"`
	CACertConfigured bool   `json:"caCertConfigured,omitempty"`
}

type recoveryStatusOutput struct {
	Body struct {
		Database       recoveryDatabaseView `json:"database"`
		Healthy        bool                 `json:"healthy"`
		Message        string               `json:"message,omitempty"`
		InstallationID string               `json:"installationId,omitempty"`
	}
}

func (s *Server) handleRecoveryStatus(ctx context.Context, in *struct {
	Session string `cookie:"mail_session"`
}) (*recoveryStatusOutput, error) {
	if _, err := s.authRecovery(ctx, in.Session, "", false); err != nil {
		return nil, err
	}
	info := s.RT.RecoveryInfo()
	out := &recoveryStatusOutput{}
	out.Body.Database = recoveryDatabaseView{
		Engine:           info.Engine,
		Host:             info.PostgresHost,
		Port:             info.PostgresPort,
		Database:         info.PostgresDatabase,
		User:             info.PostgresUser,
		SQLitePath:       info.SQLitePath,
		SSLMode:          info.SSLMode,
		CACertConfigured: info.CACertConfigured,
	}
	out.Body.Healthy = info.Healthy
	out.Body.Message = info.Message
	out.Body.InstallationID = info.InstallationID
	return out, nil
}

type recoveryTestInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    recoveryDatabaseInput
}

func (s *Server) handleRecoveryTest(ctx context.Context, in *recoveryTestInput) (*databaseTestOutput, error) {
	if _, err := s.authRecovery(ctx, in.Session, in.CSRF, true); err != nil {
		return nil, err
	}
	defaultEngine := s.RT.RecoveryInfo().Engine
	result, err := s.RT.DatabaseTest(ctx, in.Body.toAppRequest(defaultEngine))
	if err != nil {
		return nil, mapDatabaseError(err)
	}
	out := &databaseTestOutput{}
	if result != nil {
		out.Body.OK = result.OK
		out.Body.Checks = apiCheckViews(result.Checks)
	}
	if out.Body.Checks == nil {
		out.Body.Checks = []apiCheck{}
	}
	return out, nil
}

type recoveryApplyInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    recoveryDatabaseInput
}

type recoveryApplyOutput struct {
	Body struct {
		OK      bool `json:"ok"`
		Healthy bool `json:"healthy"`
	}
}

func (s *Server) handleRecoveryApply(ctx context.Context, in *recoveryApplyInput) (*recoveryApplyOutput, error) {
	if _, err := s.authRecovery(ctx, in.Session, in.CSRF, true); err != nil {
		return nil, err
	}
	defaultEngine := s.RT.RecoveryInfo().Engine
	if err := s.RT.DatabaseApply(ctx, in.Body.toAppRequest(defaultEngine)); err != nil {
		return nil, formatApplyError(err)
	}
	out := &recoveryApplyOutput{}
	out.Body.OK = true
	out.Body.Healthy = s.RT.Ready()
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-login",
			Method:      http.MethodPost,
			Path:        "/api/auth/login",
			Summary:     "Sign in with the owner password",
			Tags:        []string{"auth"},
			Errors:      []int{400, 401, 409, 422, 429, 503},
		}), s.handleLogin)

		huma.Register(api, huma.Operation{
			OperationID: "auth-logout",
			Method:      http.MethodPost,
			Path:        "/api/auth/logout",
			Summary:     "Sign out the current browser session",
			Tags:        []string{"auth"},
			Errors:      []int{403},
		}, s.handleLogout)

		huma.Register(api, huma.Operation{
			OperationID: "session-get",
			Method:      http.MethodGet,
			Path:        "/api/session",
			Summary:     "Report current session and setup state",
			Tags:        []string{"auth"},
			Errors:      []int{503},
		}, s.handleSession)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-reauth",
			Method:      http.MethodPost,
			Path:        "/api/auth/reauth",
			Summary:     "Confirm the current password for sensitive actions",
			Tags:        []string{"auth"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handleReauth)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-change-password",
			Method:      http.MethodPost,
			Path:        "/api/auth/password",
			Summary:     "Change the owner password",
			Tags:        []string{"auth"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handleChangePassword)

		huma.Register(api, huma.Operation{
			OperationID: "auth-list-sessions",
			Method:      http.MethodGet,
			Path:        "/api/auth/sessions",
			Summary:     "List active web sessions",
			Tags:        []string{"auth"},
			Errors:      []int{401, 503},
		}, s.handleListSessions)

		huma.Register(api, huma.Operation{
			OperationID: "auth-revoke-session",
			Method:      http.MethodDelete,
			Path:        "/api/auth/sessions/{id}",
			Summary:     "Revoke one web session",
			Tags:        []string{"auth"},
			Errors:      []int{401, 403, 404, 503},
		}, s.handleRevokeSession)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-renew-recovery-credential",
			Method:      http.MethodPost,
			Path:        "/api/auth/recovery-credential/renew",
			Summary:     "Replace the recovery credential after password confirmation",
			Tags:        []string{"auth"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handleRenewRecoveryCredential)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "recovery-unlock",
			Method:      http.MethodPost,
			Path:        "/api/recovery/unlock",
			Summary:     "Unlock a restricted recovery session",
			Tags:        []string{"recovery"},
			Errors:      []int{400, 401, 409, 422, 429, 503},
		}), s.handleRecoveryUnlock)

		huma.Register(api, huma.Operation{
			OperationID: "recovery-status",
			Method:      http.MethodGet,
			Path:        "/api/recovery/status",
			Summary:     "Inspect database recovery status",
			Tags:        []string{"recovery"},
			Errors:      []int{401, 503},
		}, s.handleRecoveryStatus)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "recovery-test",
			Method:      http.MethodPost,
			Path:        "/api/recovery/test",
			Summary:     "Test database connectivity without changing data",
			Tags:        []string{"recovery"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleRecoveryTest)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "recovery-apply",
			Method:      http.MethodPost,
			Path:        "/api/recovery/apply",
			Summary:     "Apply repaired database connection settings",
			Tags:        []string{"recovery"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleRecoveryApply)
	})
}
