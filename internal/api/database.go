package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/bootstrap"
	"mail/internal/domain"
)

// postgresConfigInput is the wire form of a PostgreSQL connection request.
// caCert is the public API/UI field name; caCertPem is accepted as an alias.
type postgresConfigInput struct {
	Host                  string `json:"host"`
	Port                  int    `json:"port"`
	Database              string `json:"database"`
	User                  string `json:"user"`
	SSLMode               string `json:"sslMode"`
	CACert                string `json:"caCert,omitempty"`
	CACertPEM             string `json:"caCertPem,omitempty"`
	ConnectTimeoutSeconds int    `json:"connectTimeoutSeconds,omitempty"`
	PoolSize              int    `json:"poolSize,omitempty"`
}

type databaseConfigInput struct {
	Engine     string               `json:"engine"`
	SQLitePath string               `json:"sqlitePath,omitempty"`
	Postgres   *postgresConfigInput `json:"postgres,omitempty"`
}

func (in postgresConfigInput) bootstrap() bootstrap.PostgresConfig {
	ca := in.CACert
	if strings.TrimSpace(ca) == "" {
		ca = in.CACertPEM
	}
	return bootstrap.PostgresConfig{
		Host:                  in.Host,
		Port:                  in.Port,
		Database:              in.Database,
		User:                  in.User,
		SSLMode:               in.SSLMode,
		CACertPEM:             ca,
		ConnectTimeoutSeconds: in.ConnectTimeoutSeconds,
		PoolSize:              in.PoolSize,
	}
}

func (in databaseConfigInput) bootstrapConfig() bootstrap.DBConfig {
	cfg := bootstrap.DBConfig{
		Engine:     strings.TrimSpace(in.Engine),
		SQLitePath: in.SQLitePath,
	}
	if in.Postgres != nil {
		cfg.Postgres = in.Postgres.bootstrap()
	}
	return cfg
}

// apiCheck is the public validation check shape. message is always present so
// UI list rendering stays uniform.
type apiCheck struct {
	Name    string `json:"name"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

func apiCheckViews(checks []app.Check) []apiCheck {
	out := make([]apiCheck, 0, len(checks))
	for _, c := range checks {
		out = append(out, apiCheck{Name: c.Name, OK: c.OK, Message: c.Message})
	}
	return out
}

// mapDatabaseError normalizes database validation field names to the public
// request field names (caCertPem -> caCert).
func mapDatabaseFieldName(field string) string {
	prefix := "postgres."
	if !strings.HasPrefix(field, prefix) {
		return field
	}
	switch name := strings.TrimPrefix(field, prefix); name {
	case "caCertPem":
		return "caCert"
	case "connectTimeoutSeconds":
		return "timeout"
	case "poolSize":
		return "pool"
	default:
		return name
	}
}

func mapDatabaseError(err error) error {
	if err == nil {
		return nil
	}
	var ve *domain.ValidationError
	if errors.As(err, &ve) {
		fields := make([]domain.FieldError, len(ve.Fields))
		for i, f := range ve.Fields {
			fields[i] = domain.FieldError{Field: mapDatabaseFieldName(f.Field), Message: f.Message}
		}
		return ValidationError(fields)
	}
	return MapError(err)
}

func formatApplyError(err error) error {
	if err == nil {
		return nil
	}
	var ve *domain.ValidationError
	if errors.As(err, &ve) {
		fields := make([]domain.FieldError, len(ve.Fields))
		for i, f := range ve.Fields {
			fields[i] = domain.FieldError{Field: mapDatabaseFieldName(f.Field), Message: f.Message}
		}
		return ValidationError(fields)
	}
	var env *ErrorEnvelope
	if errors.As(err, &env) {
		return env
	}
	// Preserve safe, categorized domain messages from runtime database setup
	// (for example private_endpoint_requires_approval or installation_mismatch).
	if errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrForbidden) ||
		errors.Is(err, domain.ErrUnavailable) || errors.Is(err, domain.ErrInvalid) {
		detail := safeDomainDetail(err)
		switch {
		case errors.Is(err, domain.ErrConflict):
			if detail != "" {
				return APIError(http.StatusConflict, detail, detail)
			}
			return APIError(http.StatusConflict, "conflict", "conflict")
		case errors.Is(err, domain.ErrForbidden):
			if detail != "" {
				return APIError(http.StatusForbidden, detail, detail)
			}
			return APIError(http.StatusForbidden, "forbidden", "forbidden")
		case errors.Is(err, domain.ErrInvalid):
			return APIError(http.StatusBadRequest, "invalid_input", "invalid input")
		default:
			if detail != "" {
				return APIError(http.StatusServiceUnavailable, detail, detail)
			}
			return APIError(http.StatusServiceUnavailable, "unavailable", "service is temporarily unavailable")
		}
	}
	return MapError(err)
}

// safeDomainDetail extracts the suffix after the sentinel prefix from errors
// produced by domain.Errorf / fmt.Errorf("%w: detail", sentinel). Only an
// allowlist of known safe database vocabulary is returned.
func safeDomainDetail(err error) string {
	msg := err.Error()
	for _, known := range []string{
		"database_missing", "database_unavailable", "database_not_writable", "database_unwritable",
		"installation_mismatch", "schema_incompatible", "already_initialized", "database_not_empty",
		"connection_failed", "insufficient_privileges", "private_endpoint_requires_approval",
		"password_required", "database_password_unavailable", "master_key_unavailable",
		"profile_save_failed", "not_initialized", "setup is disabled", "setup is not complete",
	} {
		if strings.Contains(msg, known) {
			return known
		}
	}
	return ""
}

// databaseRequestInput is the flattened body for /api/database/test and
// /api/database/apply.
type databaseRequestInput struct {
	Engine         string               `json:"engine"`
	SQLitePath     string               `json:"sqlitePath,omitempty"`
	Postgres       *postgresConfigInput `json:"postgres,omitempty"`
	Password       string               `json:"password,omitempty"`
	ApprovePrivate bool                 `json:"approvePrivate,omitempty"`
}

func (in databaseRequestInput) toAppRequest(defaultEngine string) app.DatabaseRequest {
	cfg := databaseConfigInput{Engine: in.Engine, SQLitePath: in.SQLitePath, Postgres: in.Postgres}.bootstrapConfig()
	if cfg.Engine == "" {
		cfg.Engine = strings.TrimSpace(defaultEngine)
	}
	return app.DatabaseRequest{
		Engine:         cfg.Engine,
		SQLitePath:     cfg.SQLitePath,
		Postgres:       cfg.Postgres,
		Password:       in.Password,
		ApprovePrivate: in.ApprovePrivate,
	}
}

// recoveryDatabaseInput is the nested body used by recovery test/apply.
type recoveryDatabaseInput struct {
	Database         databaseConfigInput `json:"database"`
	DatabasePassword string              `json:"databasePassword,omitempty"`
	ApprovePrivate   bool                `json:"approvePrivate,omitempty"`
}

func (in recoveryDatabaseInput) toAppRequest(defaultEngine string) app.DatabaseRequest {
	cfg := in.Database.bootstrapConfig()
	if cfg.Engine == "" {
		cfg.Engine = strings.TrimSpace(defaultEngine)
	}
	return app.DatabaseRequest{
		Engine:         cfg.Engine,
		SQLitePath:     cfg.SQLitePath,
		Postgres:       cfg.Postgres,
		Password:       in.DatabasePassword,
		ApprovePrivate: in.ApprovePrivate,
	}
}

type databaseTestOutput struct {
	Body struct {
		OK     bool       `json:"ok"`
		Checks []apiCheck `json:"checks"`
	}
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "database-test",
			Method:      http.MethodPost,
			Path:        "/api/database/test",
			Summary:     "Test database connectivity without changing data",
			Tags:        []string{"database"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleDatabaseTest)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "database-apply",
			Method:      http.MethodPost,
			Path:        "/api/database/apply",
			Summary:     "Apply database connection changes",
			Tags:        []string{"database"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleDatabaseApply)
	})
}

type databaseTestInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    databaseRequestInput
}

func (s *Server) handleDatabaseTest(ctx context.Context, in *databaseTestInput) (*databaseTestOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	req := in.Body.toAppRequest(core.Store.Engine())
	result, err := s.RT.DatabaseTest(ctx, req)
	if err != nil {
		return nil, mapDatabaseError(err)
	}
	out := &databaseTestOutput{}
	if result != nil {
		out.Body.OK = result.OK
		out.Body.Checks = apiCheckViews(result.Checks)
	} else {
		out.Body.Checks = []apiCheck{}
	}
	return out, nil
}

type databaseApplyInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    databaseRequestInput
}

type apiOKOutput struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

func (s *Server) handleDatabaseApply(ctx context.Context, in *databaseApplyInput) (*apiOKOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	req := in.Body.toAppRequest(core.Store.Engine())
	if err := s.RT.DatabaseApply(ctx, req); err != nil {
		return nil, formatApplyError(err)
	}
	out := &apiOKOutput{}
	out.Body.OK = true
	return out, nil
}
