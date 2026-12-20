package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/auth"
	"mail/internal/bootstrap"
	"mail/internal/domain"
)

type setupStatusOutput struct {
	Body struct {
		NeedsSetup    bool                     `json:"needsSetup"`
		SetupUnlocked bool                     `json:"setupUnlocked"`
		SetupDisabled bool                     `json:"setupDisabled"`
		HasMasterKey  bool                     `json:"hasMasterKey"`
		Listener      bootstrap.ListenerConfig `json:"listener"`
		PublicBaseURL string                   `json:"publicBaseUrl"`
		DataDir       string                   `json:"dataDir"`
		DBEngines     []string                 `json:"dbEngines"`
		Ready         bool                     `json:"ready"`
		Version       string                   `json:"version"`
		InitError     string                   `json:"initError,omitempty"`
	}
}

func (s *Server) handleSetupStatus(ctx context.Context, _ *struct{}) (*setupStatusOutput, error) {
	la := s.localAuth()
	if la == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	status, err := la.Status()
	if err != nil {
		return nil, MapError(err)
	}
	out := &setupStatusOutput{}
	out.Body.NeedsSetup = status.NeedsSetup
	out.Body.SetupUnlocked = status.SetupUnlocked
	out.Body.SetupDisabled = status.SetupDisabled
	out.Body.HasMasterKey = status.HasMasterKey
	out.Body.Listener = status.Listener
	out.Body.PublicBaseURL = status.PublicBaseURL
	out.Body.DataDir = status.DataDir
	if status.NeedsSetup {
		if out.Body.DataDir == "" {
			out.Body.DataDir = "/data"
		}
		if s.RT != nil {
			if cur, ok := s.RT.Listener().Current(); ok {
				if cur.Host == "" {
					cur.Host = "0.0.0.0"
				}
				out.Body.Listener = cur
			}
		}
	}
	out.Body.DBEngines = []string{"sqlite", "postgres"}
	out.Body.Version = s.versionString()
	if s.RT != nil {
		out.Body.Ready = s.RT.Ready()
		out.Body.InitError = s.RT.InitError()
	}
	return out, nil
}

func (s *Server) versionString() string {
	if s != nil && strings.TrimSpace(s.Version) != "" {
		return s.Version
	}
	return DefaultVersion
}

type setupUnlockInput struct {
	Body struct {
		Code string `json:"code"`
	}
}

type setupUnlockOutput struct {
	SetCookie []string `header:"Set-Cookie"`
	Body      struct {
		OK        bool      `json:"ok"`
		CSRFToken string    `json:"csrfToken"`
		SessionID string    `json:"sessionId"`
		ExpiresAt time.Time `json:"expiresAt"`
		Kind      string    `json:"kind"`
	}
}

func (s *Server) handleSetupUnlock(ctx context.Context, in *setupUnlockInput) (*setupUnlockOutput, error) {
	la := s.localAuth()
	if la == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	rawToken, err := la.UnlockSetup(ctx, in.Body.Code, clientIPFrom(ctx))
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return nil, APIError(http.StatusConflict, "setup_disabled", "setup is disabled")
		}
		return nil, MapError(err)
	}
	sess, err := la.SetupSession(ctx, rawToken)
	if err != nil || sess == nil {
		if err != nil {
			return nil, MapError(err)
		}
		return nil, APIError(http.StatusUnauthorized, "unauthorized", "authentication required")
	}
	out := &setupUnlockOutput{}
	out.SetCookie = sessionCookieHeaders(rawToken, sess.ExpiresAt)
	out.Body.OK = true
	out.Body.CSRFToken = sess.CSRF
	out.Body.SessionID = sess.ID
	out.Body.ExpiresAt = sess.ExpiresAt.UTC()
	out.Body.Kind = sess.Kind
	return out, nil
}

type setupPasswordInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Password string `json:"password"`
	}
}

func (s *Server) handleSetupPassword(ctx context.Context, in *setupPasswordInput) (*apiOKOutput, error) {
	sess, err := s.authSetup(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	la := s.localAuth()
	if err := la.SetSetupPassword(ctx, sess.ID, in.Body.Password); err != nil {
		return nil, MapError(err)
	}
	out := &apiOKOutput{}
	out.Body.OK = true
	return out, nil
}

type setupValidateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Listener         bootstrap.ListenerConfig `json:"listener"`
		PublicBaseURL    string                   `json:"publicBaseUrl"`
		DataDir          string                   `json:"dataDir"`
		Database         databaseConfigInput      `json:"database"`
		DatabasePassword string                   `json:"databasePassword,omitempty"`
		ApprovePrivate   bool                     `json:"approvePrivate,omitempty"`
	}
}

type setupValidateOutput struct {
	Body struct {
		OK        bool              `json:"ok"`
		Checks    []apiCheck        `json:"checks"`
		Callbacks map[string]string `json:"callbacks"`
	}
}

func oauthCallbackURL(publicBaseURL, provider string) string {
	base := strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")
	if base == "" {
		return ""
	}
	return base + "/api/oauth/callback/" + oauthCallbackProvider(provider)
}

func (s *Server) handleSetupValidate(ctx context.Context, in *setupValidateInput) (*setupValidateOutput, error) {
	sess, err := s.authSetup(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	req := app.SetupValidateRequest{
		Listener:         in.Body.Listener,
		PublicBaseURL:    in.Body.PublicBaseURL,
		DataDir:          in.Body.DataDir,
		Database:         in.Body.Database.bootstrapConfig(),
		DatabasePassword: in.Body.DatabasePassword,
		ApprovePrivate:   in.Body.ApprovePrivate,
	}
	validation, err := s.RT.SetupValidate(ctx, sess.ID, req)
	if err != nil {
		return nil, mapDatabaseError(err)
	}
	out := &setupValidateOutput{}
	if validation != nil {
		out.Body.OK = validation.OK
		out.Body.Checks = apiCheckViews(validation.Checks)
		out.Body.Callbacks = validation.Callbacks
	}
	if out.Body.Checks == nil {
		out.Body.Checks = []apiCheck{}
	}
	if out.Body.Callbacks == nil {
		out.Body.Callbacks = map[string]string{}
	}
	for _, provider := range []string{"gmail", "graph"} {
		if strings.TrimSpace(out.Body.Callbacks[provider]) == "" {
			out.Body.Callbacks[provider] = oauthCallbackURL(req.PublicBaseURL, provider)
		}
	}
	return out, nil
}

type setupMasterKeyInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Mode      string `json:"mode"`
		MasterKey string `json:"masterKey,omitempty"`
	}
}

type setupMasterKeyOutput struct {
	Body struct {
		RecoveryCredential string `json:"recoveryCredential"`
		Fingerprint        string `json:"fingerprint,omitempty"`
	}
}

func masterKeyFingerprint(key []byte) string {
	if len(key) == 0 {
		return ""
	}
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:16]
}

func (s *Server) handleSetupMasterKey(ctx context.Context, in *setupMasterKeyInput) (*setupMasterKeyOutput, error) {
	sess, err := s.authSetup(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	la := s.localAuth()
	credential, err := la.SetSetupMasterKey(ctx, sess.ID, in.Body.Mode, in.Body.MasterKey)
	if err != nil {
		return nil, MapError(err)
	}
	pending, err := la.Pending(ctx, sess.ID)
	if err != nil {
		return nil, MapError(err)
	}
	out := &setupMasterKeyOutput{}
	out.Body.RecoveryCredential = credential
	if pending != nil {
		out.Body.Fingerprint = masterKeyFingerprint(pending.MasterKey)
	}
	return out, nil
}

type setupActivateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
}

type setupActivateOutput struct {
	SetCookie []string `header:"Set-Cookie"`
	Body      struct {
		OK bool `json:"ok"`
	}
}

func (s *Server) handleSetupActivate(ctx context.Context, in *setupActivateInput) (*setupActivateOutput, error) {
	sess, err := s.authSetup(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.RT.SetupActivate(ctx, sess.ID); err != nil {
		return nil, setupActivationError(err)
	}
	out := &setupActivateOutput{}
	out.SetCookie = clearSessionCookieHeaders()
	out.Body.OK = true
	return out, nil
}

func setupActivationError(err error) error {
	switch {
	case errors.Is(err, app.ErrSetupListenerBind):
		return APIError(http.StatusConflict, "listener_bind_failed", "could not bind the selected listener")
	case errors.Is(err, app.ErrSetupValidationRequired), errors.Is(err, app.ErrSetupValidationStale):
		return APIError(http.StatusConflict, "setup_revalidate", "validate the setup fields again")
	case errors.Is(err, auth.ErrSetupMasterKeyMismatch):
		return APIError(http.StatusConflict, "setup_master_key_mismatch", "a different master key already exists")
	case errors.Is(err, domain.ErrConflict) && safeDomainDetail(err) == "":
		return APIError(http.StatusConflict, "setup_conflict", "check setup status and validate the wizard fields again")
	default:
		return formatApplyError(err)
	}
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "setup-status",
			Method:      http.MethodGet,
			Path:        "/api/setup/status",
			Summary:     "Public first-run setup status",
			Tags:        []string{"setup"},
			Errors:      []int{503},
		}, s.handleSetupStatus)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "setup-unlock",
			Method:      http.MethodPost,
			Path:        "/api/setup/unlock",
			Summary:     "Exchange a local setup code for a setup session",
			Tags:        []string{"setup"},
			Errors:      []int{400, 401, 409, 422, 429, 503},
		}), s.handleSetupUnlock)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "setup-password",
			Method:      http.MethodPost,
			Path:        "/api/setup/password",
			Summary:     "Set the owner password during setup",
			Tags:        []string{"setup"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleSetupPassword)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "setup-validate",
			Method:      http.MethodPost,
			Path:        "/api/setup/validate",
			Summary:     "Validate listener, storage, public URL and database choices",
			Tags:        []string{"setup"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleSetupValidate)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "setup-master-key",
			Method:      http.MethodPost,
			Path:        "/api/setup/master-key",
			Summary:     "Generate or import the installation master key",
			Tags:        []string{"setup"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleSetupMasterKey)

		huma.Register(api, huma.Operation{
			OperationID: "setup-activate",
			Method:      http.MethodPost,
			Path:        "/api/setup/activate",
			Summary:     "Activate the installation and disable first-run setup",
			Tags:        []string{"setup"},
			Errors:      []int{401, 403, 409, 422, 503},
		}, s.handleSetupActivate)
	})
}
