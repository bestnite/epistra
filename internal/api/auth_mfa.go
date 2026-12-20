package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/auth"
)

type passkeyView struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"createdAt"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
}

func passkeyViewFromInfo(info auth.PasskeyInfo) passkeyView {
	view := passkeyView{
		ID:        info.ID,
		Name:      info.Name,
		CreatedAt: info.CreatedAt.UTC(),
	}
	if info.LastUsedAt != nil && !info.LastUsedAt.IsZero() {
		t := info.LastUsedAt.UTC()
		view.LastUsedAt = &t
	}
	return view
}

type mfaGetInput struct {
	Session string `cookie:"mail_session"`
}

type mfaGetOutput struct {
	Body struct {
		TOTPEnabled bool          `json:"totpEnabled"`
		Passkeys    []passkeyView `json:"passkeys"`
	}
}

func (s *Server) handleMFAStatus(ctx context.Context, in *mfaGetInput) (*mfaGetOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	totpEnabled, passkeys, err := core.Auth.MFAStatus(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	out := &mfaGetOutput{}
	out.Body.TOTPEnabled = totpEnabled
	out.Body.Passkeys = make([]passkeyView, 0, len(passkeys))
	for _, info := range passkeys {
		out.Body.Passkeys = append(out.Body.Passkeys, passkeyViewFromInfo(info))
	}
	return out, nil
}

type totpSetupInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct{}
}

type totpSetupOutput struct {
	Body struct {
		Secret     string `json:"secret"`
		OTPAuthURI string `json:"otpauthUri"`
	}
}

func (s *Server) handleTOTPSetup(ctx context.Context, in *totpSetupInput) (*totpSetupOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	secret, uri, err := core.Auth.SetupTOTP(ctx, sess)
	if err != nil {
		return nil, MapError(err)
	}
	out := &totpSetupOutput{}
	out.Body.Secret = secret
	out.Body.OTPAuthURI = uri
	return out, nil
}

type totpEnableInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Secret string `json:"secret"`
		Code   string `json:"code"`
	}
}

func (s *Server) handleTOTPEnable(ctx context.Context, in *totpEnableInput) (*apiOKOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	if err := core.Auth.EnableTOTP(ctx, sess, in.Body.Secret, in.Body.Code); err != nil {
		if errors.Is(err, auth.ErrTOTPInvalid) {
			return nil, APIError(http.StatusUnprocessableEntity, "totp_invalid", "invalid two-factor code")
		}
		return nil, MapError(err)
	}
	out := &apiOKOutput{}
	out.Body.OK = true
	return out, nil
}

type totpDisableInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct{}
}

func (s *Server) handleTOTPDisable(ctx context.Context, in *totpDisableInput) (*apiOKOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	if err := core.Auth.DisableTOTP(ctx, sess); err != nil {
		return nil, MapError(err)
	}
	out := &apiOKOutput{}
	out.Body.OK = true
	return out, nil
}

type passkeyBeginOutput struct {
	Body struct {
		ChallengeID string          `json:"challengeId"`
		Options     json.RawMessage `json:"options"`
	}
}

type passkeyRegisterBeginInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Name string `json:"name,omitempty"`
	}
}

func (s *Server) handlePasskeyRegisterBegin(ctx context.Context, in *passkeyRegisterBeginInput) (*passkeyBeginOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	challengeID, options, err := core.Auth.BeginPasskeyRegistration(ctx, sess, in.Body.Name)
	if err != nil {
		return nil, MapError(err)
	}
	out := &passkeyBeginOutput{}
	out.Body.ChallengeID = challengeID
	out.Body.Options = options
	return out, nil
}

type passkeyRegisterFinishInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		ChallengeID string          `json:"challengeId"`
		Credential  json.RawMessage `json:"credential"`
	}
}

type passkeyRegisterFinishOutput struct {
	Body struct {
		OK      bool        `json:"ok"`
		Passkey passkeyView `json:"passkey"`
	}
}

func (s *Server) handlePasskeyRegisterFinish(ctx context.Context, in *passkeyRegisterFinishInput) (*passkeyRegisterFinishOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	info, err := core.Auth.FinishPasskeyRegistration(ctx, sess, in.Body.ChallengeID, string(in.Body.Credential))
	if err != nil {
		if errors.Is(err, auth.ErrPasskeyFailed) {
			return nil, APIError(http.StatusUnprocessableEntity, "passkey_failed", "passkey registration failed")
		}
		return nil, MapError(err)
	}
	out := &passkeyRegisterFinishOutput{}
	out.Body.OK = true
	out.Body.Passkey = passkeyViewFromInfo(*info)
	return out, nil
}

type passkeyDeleteInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
}

func (s *Server) handlePasskeyDelete(ctx context.Context, in *passkeyDeleteInput) (*apiOKOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	if err := core.Auth.DeletePasskey(ctx, sess, in.ID); err != nil {
		return nil, MapError(err)
	}
	out := &apiOKOutput{}
	out.Body.OK = true
	return out, nil
}

type passkeyLoginBeginInput struct {
	Body struct{}
}

// handlePasskeyLoginBegin is public: it requires no session or CSRF token, but
// it still consults the login rate limiters.
func (s *Server) handlePasskeyLoginBegin(ctx context.Context, in *passkeyLoginBeginInput) (*passkeyBeginOutput, error) {
	core, err := s.coreOr503()
	if err != nil {
		return nil, err
	}
	challengeID, options, err := core.Auth.BeginPasskeyLogin(ctx, clientIPFrom(ctx))
	if err != nil {
		if errors.Is(err, auth.ErrPasskeyUnavailable) {
			return nil, APIError(http.StatusConflict, "passkey_unavailable", "no passkeys are registered")
		}
		return nil, MapError(err)
	}
	out := &passkeyBeginOutput{}
	out.Body.ChallengeID = challengeID
	out.Body.Options = options
	return out, nil
}

type passkeyLoginFinishInput struct {
	UserAgent string `header:"User-Agent"`
	Body      struct {
		ChallengeID string          `json:"challengeId"`
		Credential  json.RawMessage `json:"credential"`
	}
}

// handlePasskeyLoginFinish is public: it requires no session or CSRF token,
// applies the login rate limiters and returns the same login response shape
// and session cookie as the password login.
func (s *Server) handlePasskeyLoginFinish(ctx context.Context, in *passkeyLoginFinishInput) (*loginOutput, error) {
	core, err := s.coreOr503()
	if err != nil {
		return nil, err
	}
	sess, rawToken, err := core.Auth.FinishPasskeyLogin(ctx, in.Body.ChallengeID, string(in.Body.Credential), clientIPFrom(ctx), in.UserAgent)
	if err != nil {
		if errors.Is(err, auth.ErrPasskeyFailed) {
			return nil, APIError(http.StatusUnauthorized, "passkey_failed", "passkey authentication failed")
		}
		return nil, MapError(err)
	}
	if sess == nil || rawToken == "" {
		return nil, APIError(http.StatusUnauthorized, "passkey_failed", "passkey authentication failed")
	}
	return buildLoginOutput(sess, rawToken), nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "auth-mfa-get",
			Method:      http.MethodGet,
			Path:        "/api/auth/mfa",
			Summary:     "Report two-factor and passkey enrollment",
			Tags:        []string{"auth"},
			Errors:      []int{401, 503},
		}, s.handleMFAStatus)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-totp-setup",
			Method:      http.MethodPost,
			Path:        "/api/auth/totp/setup",
			Summary:     "Generate a TOTP secret for enrollment",
			Tags:        []string{"auth"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleTOTPSetup)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-totp-enable",
			Method:      http.MethodPost,
			Path:        "/api/auth/totp/enable",
			Summary:     "Verify a code and enable TOTP",
			Tags:        []string{"auth"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleTOTPEnable)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-totp-disable",
			Method:      http.MethodPost,
			Path:        "/api/auth/totp/disable",
			Summary:     "Disable TOTP and remove the stored secret",
			Tags:        []string{"auth"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handleTOTPDisable)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-passkey-register-begin",
			Method:      http.MethodPost,
			Path:        "/api/auth/passkey/register/begin",
			Summary:     "Start passkey registration",
			Tags:        []string{"auth"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handlePasskeyRegisterBegin)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-passkey-register-finish",
			Method:      http.MethodPost,
			Path:        "/api/auth/passkey/register/finish",
			Summary:     "Complete passkey registration",
			Tags:        []string{"auth"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handlePasskeyRegisterFinish)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-passkey-delete",
			Method:      http.MethodDelete,
			Path:        "/api/auth/passkeys/{id}",
			Summary:     "Remove a registered passkey",
			Tags:        []string{"auth"},
			Errors:      []int{400, 401, 403, 404, 503},
		}), s.handlePasskeyDelete)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-passkey-login-begin",
			Method:      http.MethodPost,
			Path:        "/api/auth/passkey/login/begin",
			Summary:     "Start a passkey login",
			Tags:        []string{"auth"},
			Errors:      []int{409, 422, 429, 503},
		}), s.handlePasskeyLoginBegin)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "auth-passkey-login-finish",
			Method:      http.MethodPost,
			Path:        "/api/auth/passkey/login/finish",
			Summary:     "Complete a passkey login",
			Tags:        []string{"auth"},
			Errors:      []int{401, 422, 429, 503},
		}), s.handlePasskeyLoginFinish)
	})
}
