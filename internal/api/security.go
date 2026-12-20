package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/domain"
)

type masterKeyRotateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Mode      string `json:"mode"`
		MasterKey string `json:"masterKey,omitempty"`
	}
}

type masterKeyRotateOutput struct {
	Body struct {
		OK          bool   `json:"ok"`
		Fingerprint string `json:"fingerprint,omitempty"`
	}
}

func (s *Server) handleMasterKeyRotate(ctx context.Context, in *masterKeyRotateInput) (*masterKeyRotateOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	mode := strings.ToLower(strings.TrimSpace(in.Body.Mode))
	var imported string
	switch mode {
	case "generate":
		imported = ""
	case "import":
		imported = strings.TrimSpace(in.Body.MasterKey)
		if imported == "" {
			return nil, FieldError("masterKey", "master key is required when importing")
		}
	default:
		return nil, FieldError("mode", `mode must be "generate" or "import"`)
	}
	fingerprint, err := s.RT.RotateMasterKey(ctx, mode, imported)
	if err != nil {
		return nil, MapError(err)
	}
	out := &masterKeyRotateOutput{}
	out.Body.OK = true
	out.Body.Fingerprint = fingerprint
	return out, nil
}

type masterKeyImportInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		MasterKey string `json:"masterKey"`
	}
}

type masterKeyImportOutput struct {
	Body struct {
		OK    bool `json:"ok"`
		Ready bool `json:"ready"`
	}
}

func (s *Server) handleMasterKeyImport(ctx context.Context, in *masterKeyImportInput) (*masterKeyImportOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	encoded := strings.TrimSpace(in.Body.MasterKey)
	if encoded == "" {
		return nil, FieldError("masterKey", "master key is required")
	}
	if err := s.RT.ImportMasterKey(ctx, encoded); err != nil {
		var ve *domain.ValidationError
		if errors.As(err, &ve) {
			return nil, MapError(err)
		}
		if errors.Is(err, domain.ErrConflict) {
			return nil, APIError(http.StatusConflict, "master_key_conflict", "a different master key is already configured; use master key rotation instead")
		}
		return nil, MapError(err)
	}
	out := &masterKeyImportOutput{}
	out.Body.OK = true
	out.Body.Ready = s.RT.Ready()
	return out, nil
}

type recoveryMasterKeyInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		MasterKey string `json:"masterKey"`
	}
}

func (s *Server) handleRecoveryMasterKey(ctx context.Context, in *recoveryMasterKeyInput) (*masterKeyImportOutput, error) {
	if _, err := s.authRecovery(ctx, in.Session, in.CSRF, true); err != nil {
		return nil, err
	}
	encoded := strings.TrimSpace(in.Body.MasterKey)
	if encoded == "" {
		return nil, FieldError("masterKey", "master key is required")
	}
	if err := s.RT.ImportMasterKey(ctx, encoded); err != nil {
		var ve *domain.ValidationError
		if errors.As(err, &ve) {
			return nil, MapError(err)
		}
		if errors.Is(err, domain.ErrConflict) {
			return nil, APIError(http.StatusConflict, "master_key_conflict", "a different master key is already configured; use master key rotation instead")
		}
		return nil, MapError(err)
	}
	out := &masterKeyImportOutput{}
	out.Body.OK = true
	out.Body.Ready = s.RT.Ready()
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "security-master-key-rotate",
			Method:      http.MethodPost,
			Path:        "/api/security/master-key/rotate",
			Summary:     "Rotate or replace the installation master key",
			Tags:        []string{"security"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleMasterKeyRotate)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "security-master-key-import",
			Method:      http.MethodPost,
			Path:        "/api/security/master-key/import",
			Summary:     "Import a master key when it is missing",
			Tags:        []string{"security"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleMasterKeyImport)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "recovery-master-key-import",
			Method:      http.MethodPost,
			Path:        "/api/recovery/master-key",
			Summary:     "Restore a missing master key during recovery",
			Tags:        []string{"recovery"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleRecoveryMasterKey)
	})
}
