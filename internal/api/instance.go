package api

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/bootstrap"
	"mail/internal/domain"
)

type pendingListenerView struct {
	Host     string     `json:"host"`
	Port     int        `json:"port"`
	URL      string     `json:"url,omitempty"`
	Deadline *time.Time `json:"deadline,omitempty"`
}

type instancePostgresView struct {
	Host                  string `json:"host"`
	Port                  int    `json:"port"`
	Database              string `json:"database"`
	User                  string `json:"user"`
	SSLMode               string `json:"sslMode"`
	CACertConfigured      bool   `json:"caCertConfigured"`
	ConnectTimeoutSeconds int    `json:"connectTimeoutSeconds,omitempty"`
	PoolSize              int    `json:"poolSize,omitempty"`
}

type instanceDatabaseView struct {
	Engine     string                `json:"engine"`
	SQLitePath string                `json:"sqlitePath,omitempty"`
	Postgres   *instancePostgresView `json:"postgres,omitempty"`
}

type oauthProviderView struct {
	Configured  bool   `json:"configured"`
	ClientID    string `json:"clientId,omitempty"`
	HasSecret   bool   `json:"hasSecret"`
	CallbackURL string `json:"callbackUrl"`
}

type instanceResponse struct {
	Listener         bootstrap.ListenerConfig     `json:"listener"`
	PendingListener  *pendingListenerView         `json:"pendingListener,omitempty"`
	ListenerDeadline *time.Time                   `json:"listenerDeadline,omitempty"`
	PublicBaseURL    string                       `json:"publicBaseUrl"`
	DataDir          string                       `json:"dataDir"`
	Database         instanceDatabaseView         `json:"database"`
	Allowlist        []bootstrap.AllowEntry       `json:"allowlist"`
	Callbacks        map[string]string            `json:"callbacks"`
	OAuth            map[string]oauthProviderView `json:"oauth"`
	SetupComplete    bool                         `json:"setupComplete"`
}

func (s *Server) loadProfile() (*bootstrap.Profile, error) {
	if s == nil || s.RT == nil || s.RT.Bootstrap() == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "profile is unavailable")
	}
	profile, err := s.RT.Bootstrap().Load()
	if err != nil {
		if errors.Is(err, bootstrap.ErrNotInitialized) {
			return nil, APIError(http.StatusConflict, "setup_required", "setup is not complete")
		}
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "profile is unavailable")
	}
	if profile == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "profile is unavailable")
	}
	return profile, nil
}

func (s *Server) pendingListenerForProfile(profile *bootstrap.Profile) *pendingListenerView {
	if s != nil && s.RT != nil {
		if lm := s.RT.Listener(); lm != nil {
			if cfg, deadline, ok := lm.Pending(); ok {
				v := &pendingListenerView{
					Host: cfg.Host,
					Port: cfg.Port,
					URL:  listenerURL(cfg.Host, cfg.Port),
				}
				if !deadline.IsZero() {
					d := deadline.UTC()
					v.Deadline = &d
				}
				return v
			}
		}
	}
	if profile != nil && profile.PendingListener != nil {
		cfg := *profile.PendingListener
		v := &pendingListenerView{
			Host: cfg.Host,
			Port: cfg.Port,
			URL:  listenerURL(cfg.Host, cfg.Port),
		}
		if !profile.PendingListenerDeadline.IsZero() {
			d := profile.PendingListenerDeadline.UTC()
			v.Deadline = &d
		}
		return v
	}
	return nil
}

func buildInstanceResponse(profile *bootstrap.Profile, pending *pendingListenerView) *instanceResponse {
	resp := &instanceResponse{
		Listener:      profile.Listener,
		PublicBaseURL: profile.PublicBaseURL,
		DataDir:       profile.DataDir,
		Allowlist:     []bootstrap.AllowEntry{},
		Callbacks:     map[string]string{},
		OAuth:         map[string]oauthProviderView{},
		SetupComplete: profile.SetupComplete,
	}
	if len(profile.PrivateAllowlist) > 0 {
		resp.Allowlist = append(resp.Allowlist, profile.PrivateAllowlist...)
	}
	resp.PendingListener = pending
	if pending != nil {
		resp.ListenerDeadline = pending.Deadline
	}
	db := profile.Database
	resp.Database.Engine = db.Engine
	switch db.Engine {
	case "postgres":
		pg := db.Postgres
		resp.Database.Postgres = &instancePostgresView{
			Host:                  pg.Host,
			Port:                  pg.Port,
			Database:              pg.Database,
			User:                  pg.User,
			SSLMode:               pg.SSLMode,
			CACertConfigured:      strings.TrimSpace(pg.CACertPEM) != "",
			ConnectTimeoutSeconds: pg.ConnectTimeoutSeconds,
			PoolSize:              pg.PoolSize,
		}
	default:
		resp.Database.SQLitePath = db.SQLitePath
	}
	for _, provider := range []string{"gmail", "graph"} {
		cb := oauthCallbackURL(profile.PublicBaseURL, provider)
		resp.Callbacks[provider] = cb
		client := profile.OAuth[provider]
		clientID := strings.TrimSpace(client.ClientID)
		hasSecret := strings.TrimSpace(client.ClientSecretCipher) != ""
		resp.OAuth[provider] = oauthProviderView{
			Configured:  clientID != "" && hasSecret,
			ClientID:    clientID,
			HasSecret:   hasSecret,
			CallbackURL: cb,
		}
	}
	return resp
}

func validateInstanceHost(host string, allowEmpty bool) error {
	if host == "" {
		if allowEmpty {
			return nil
		}
		return errors.New("host is required")
	}
	if len(host) > 253 || !utf8.ValidString(host) {
		return errors.New("host is invalid")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	if strings.HasSuffix(host, ".") {
		return errors.New("host must be an IP address or hostname")
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return errors.New("host must be an IP address or hostname")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("host must be an IP address or hostname")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			switch {
			case c >= 'a' && c <= 'z':
			case c >= 'A' && c <= 'Z':
			case c >= '0' && c <= '9':
			case c == '-':
			default:
				return errors.New("host must be an IP address or hostname")
			}
		}
	}
	return nil
}

func validateListenerInput(host string, port int) error {
	var fields []domain.FieldError
	if err := validateInstanceHost(host, true); err != nil {
		fields = append(fields, domain.FieldError{Field: "host", Message: err.Error()})
	}
	if port < 1 || port > 65535 {
		fields = append(fields, domain.FieldError{Field: "port", Message: "port must be between 1 and 65535"})
	}
	if len(fields) > 0 {
		return &domain.ValidationError{Fields: fields}
	}
	return nil
}

func containsInstanceSpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func normalizePublicBaseURL(raw string) (string, error) {
	if raw == "" {
		return "", domain.WrapField("publicBaseUrl", "public base URL is required")
	}
	if !utf8.ValidString(raw) || containsInstanceSpaceOrControl(raw) {
		return "", domain.WrapField("publicBaseUrl", "public base URL must not contain whitespace or control characters")
	}
	if strings.ContainsAny(raw, "?#") {
		return "", domain.WrapField("publicBaseUrl", "public base URL must not contain a query or fragment")
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Opaque != "" {
		return "", domain.WrapField("publicBaseUrl", "public base URL is not a valid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", domain.WrapField("publicBaseUrl", "public base URL must use http or https")
	}
	if u.User != nil {
		return "", domain.WrapField("publicBaseUrl", "public base URL must not contain user information")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return "", domain.WrapField("publicBaseUrl", "public base URL must not contain a query or fragment")
	}
	if u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return "", domain.WrapField("publicBaseUrl", "public base URL must include a valid host")
	}
	host := u.Hostname()
	if host == "" || validateInstanceHost(host, false) != nil {
		return "", domain.WrapField("publicBaseUrl", "public base URL has an invalid host")
	}
	if port := u.Port(); port != "" {
		for i := 0; i < len(port); i++ {
			if port[i] < '0' || port[i] > '9' {
				return "", domain.WrapField("publicBaseUrl", "public base URL has an invalid port")
			}
		}
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", domain.WrapField("publicBaseUrl", "public base URL has an invalid port")
		}
	}
	if scheme == "http" {
		lowerHost := strings.ToLower(host)
		if lowerHost != "localhost" && lowerHost != "127.0.0.1" && lowerHost != "::1" {
			return "", domain.WrapField("publicBaseUrl", "public base URL must use https except for localhost")
		}
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	normalized := strings.TrimRight(u.String(), "/")
	return normalized, nil
}

func normalizePrivateAllowlist(entries []bootstrap.AllowEntry) ([]bootstrap.AllowEntry, error) {
	out := make([]bootstrap.AllowEntry, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	var fields []domain.FieldError
	for i, entry := range entries {
		service := strings.ToLower(strings.TrimSpace(entry.Service))
		switch service {
		case "ntfy", "webhook", "imap", "smtp":
		default:
			fields = append(fields, domain.FieldError{
				Field:   fmt.Sprintf("privateAllowlist[%d].service", i),
				Message: "service must be ntfy, webhook, imap or smtp",
			})
		}
		host := strings.TrimSpace(entry.Host)
		if ip := net.ParseIP(host); ip != nil {
			host = ip.String()
		} else {
			host = strings.ToLower(host)
			if err := validateInstanceHost(host, false); err != nil {
				fields = append(fields, domain.FieldError{
					Field:   fmt.Sprintf("privateAllowlist[%d].host", i),
					Message: "host must be a valid hostname or IP address",
				})
			}
		}
		if entry.Port < 1 || entry.Port > 65535 {
			fields = append(fields, domain.FieldError{
				Field:   fmt.Sprintf("privateAllowlist[%d].port", i),
				Message: "port must be between 1 and 65535",
			})
		}
		if len(fields) > 0 {
			continue
		}
		key := service + "\x00" + host + "\x00" + strconv.Itoa(entry.Port)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, bootstrap.AllowEntry{Service: service, Host: host, Port: entry.Port})
	}
	if len(fields) > 0 {
		return nil, &domain.ValidationError{Fields: fields}
	}
	return out, nil
}

func listenerURL(host string, port int) string {
	h := host
	switch h {
	case "", "0.0.0.0", "::":
		h = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(h, strconv.Itoa(port))
}

func sanitizeListenError(err error) string {
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return "address is already in use"
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return "permission denied"
	case errors.Is(err, syscall.EADDRNOTAVAIL):
		return "address is not available"
	default:
		return "unable to bind listener"
	}
}

func mapListenerApplyError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, domain.ErrConflict) {
		if strings.Contains(strings.ToLower(err.Error()), "pending") {
			return APIError(http.StatusConflict, "listener_pending", "a pending listener change is already awaiting confirmation")
		}
		return APIError(http.StatusConflict, "listener_bind_failed", sanitizeListenError(err))
	}
	if errors.Is(err, domain.ErrUnavailable) {
		return APIError(http.StatusServiceUnavailable, "unavailable", "listener manager is unavailable")
	}
	return MapError(err)
}

type instanceGetOutput struct {
	Body *instanceResponse
}

func (s *Server) handleInstanceGet(ctx context.Context, in *struct {
	Session string `cookie:"mail_session"`
}) (*instanceGetOutput, error) {
	if _, _, err := s.authWeb(ctx, in.Session, "", false); err != nil {
		return nil, err
	}
	profile, err := s.loadProfile()
	if err != nil {
		return nil, err
	}
	return &instanceGetOutput{Body: buildInstanceResponse(profile, s.pendingListenerForProfile(profile))}, nil
}

type instanceNetworkInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		PublicBaseURL    *string                 `json:"publicBaseUrl,omitempty"`
		PrivateAllowlist *[]bootstrap.AllowEntry `json:"privateAllowlist,omitempty"`
	}
}

func (s *Server) handleInstanceNetworkPut(ctx context.Context, in *instanceNetworkInput) (*instanceGetOutput, error) {
	if _, _, err := s.authWeb(ctx, in.Session, in.CSRF, true); err != nil {
		return nil, err
	}
	var newPublic string
	var newAllow []bootstrap.AllowEntry
	var fields []domain.FieldError
	if in.Body.PublicBaseURL != nil {
		normalized, err := normalizePublicBaseURL(strings.TrimSpace(*in.Body.PublicBaseURL))
		if err != nil {
			var ve *domain.ValidationError
			if errors.As(err, &ve) {
				fields = append(fields, ve.Fields...)
			} else {
				fields = append(fields, domain.FieldError{Field: "publicBaseUrl", Message: "public base URL is invalid"})
			}
		} else {
			newPublic = normalized
		}
	}
	if in.Body.PrivateAllowlist != nil {
		normalized, err := normalizePrivateAllowlist(*in.Body.PrivateAllowlist)
		if err != nil {
			var ve *domain.ValidationError
			if errors.As(err, &ve) {
				fields = append(fields, ve.Fields...)
			} else {
				fields = append(fields, domain.FieldError{Field: "privateAllowlist", Message: "allowlist is invalid"})
			}
		} else {
			newAllow = normalized
		}
	}
	if len(fields) > 0 {
		return nil, ValidationError(fields)
	}
	if _, err := s.loadProfile(); err != nil {
		return nil, err
	}
	updated, err := s.RT.Bootstrap().Update(func(p *bootstrap.Profile) error {
		if in.Body.PublicBaseURL != nil {
			p.PublicBaseURL = newPublic
		}
		if in.Body.PrivateAllowlist != nil {
			p.PrivateAllowlist = newAllow
		}
		return nil
	})
	if err != nil {
		return nil, MapError(err)
	}
	return &instanceGetOutput{Body: buildInstanceResponse(updated, s.pendingListenerForProfile(updated))}, nil
}

type publicURLPreviewInput struct {
	Session string `cookie:"mail_session"`
	Body    struct {
		PublicBaseURL string `json:"publicBaseUrl"`
	}
}

type publicURLPreviewOutput struct {
	Body struct {
		PublicBaseURL string            `json:"publicBaseUrl"`
		Callbacks     map[string]string `json:"callbacks"`
	}
}

func (s *Server) handlePublicURLPreview(ctx context.Context, in *publicURLPreviewInput) (*publicURLPreviewOutput, error) {
	if _, _, err := s.authWeb(ctx, in.Session, "", false); err != nil {
		return nil, err
	}
	normalized, err := normalizePublicBaseURL(strings.TrimSpace(in.Body.PublicBaseURL))
	if err != nil {
		return nil, MapError(err)
	}
	out := &publicURLPreviewOutput{}
	out.Body.PublicBaseURL = normalized
	out.Body.Callbacks = map[string]string{
		"gmail": oauthCallbackURL(normalized, "gmail"),
		"graph": oauthCallbackURL(normalized, "graph"),
	}
	return out, nil
}

type listenerInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	}
}

type listenerTestOutput struct {
	Body struct {
		OK      bool   `json:"ok"`
		Message string `json:"message,omitempty"`
	}
}

func (s *Server) handleListenerTest(ctx context.Context, in *listenerInput) (*listenerTestOutput, error) {
	if _, _, err := s.authWeb(ctx, in.Session, in.CSRF, false); err != nil {
		return nil, err
	}
	host := strings.TrimSpace(in.Body.Host)
	port := in.Body.Port
	if err := validateListenerInput(host, port); err != nil {
		return nil, MapError(err)
	}
	if lm := s.RT.Listener(); lm != nil {
		if err := lm.Test(host, port); err != nil {
			return nil, APIError(http.StatusConflict, "listener_bind_failed", sanitizeListenError(err))
		}
	} else {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			return nil, APIError(http.StatusConflict, "listener_bind_failed", sanitizeListenError(err))
		}
		_ = ln.Close()
	}
	out := &listenerTestOutput{}
	out.Body.OK = true
	return out, nil
}

type listenerApplyOutput struct {
	Body struct {
		OK       bool                     `json:"ok"`
		Listener bootstrap.ListenerConfig `json:"listener"`
		Host     string                   `json:"host"`
		Port     int                      `json:"port"`
		Deadline time.Time                `json:"deadline"`
		URL      string                   `json:"url"`
	}
}

func (s *Server) handleListenerApply(ctx context.Context, in *listenerInput) (*listenerApplyOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	host := strings.TrimSpace(in.Body.Host)
	port := in.Body.Port
	if err := validateListenerInput(host, port); err != nil {
		return nil, MapError(err)
	}
	lm := s.RT.Listener()
	if lm == nil {
		return nil, APIError(http.StatusServiceUnavailable, "listener_unavailable", "listener manager is not running")
	}
	result, err := lm.Apply(ctx, host, port)
	if err != nil {
		return nil, mapListenerApplyError(err)
	}
	if result == nil {
		return nil, APIError(http.StatusInternalServerError, "internal_error", "internal server error")
	}
	u := result.URL
	if u == "" {
		u = listenerURL(result.Host, result.Port)
	}
	out := &listenerApplyOutput{}
	out.Body.OK = true
	out.Body.Host = result.Host
	out.Body.Port = result.Port
	out.Body.Listener = bootstrap.ListenerConfig{Host: result.Host, Port: result.Port}
	out.Body.Deadline = result.Deadline.UTC()
	out.Body.URL = u
	return out, nil
}

type listenerConfirmInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
}

type listenerConfirmOutput struct {
	Body struct {
		OK       bool                     `json:"ok"`
		Listener bootstrap.ListenerConfig `json:"listener"`
	}
}

func (s *Server) handleListenerConfirm(ctx context.Context, in *listenerConfirmInput) (*listenerConfirmOutput, error) {
	if _, _, err := s.authWeb(ctx, in.Session, in.CSRF, true); err != nil {
		return nil, err
	}
	lm := s.RT.Listener()
	if lm == nil {
		return nil, APIError(http.StatusServiceUnavailable, "listener_unavailable", "listener manager is not running")
	}
	if err := lm.Confirm(ctx); err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return nil, APIError(http.StatusConflict, "no_pending_listener", "no pending listener change to confirm")
		}
		return nil, MapError(err)
	}
	cfg, ok := lm.Current()
	if !ok {
		if profile, err := s.loadProfile(); err == nil {
			cfg = profile.Listener
		}
	}
	out := &listenerConfirmOutput{}
	out.Body.OK = true
	out.Body.Listener = cfg
	return out, nil
}

type dataDirInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		DataDir string `json:"dataDir"`
	}
}

type dataDirOutput struct {
	Body struct {
		OK          bool   `json:"ok"`
		DataDir     string `json:"dataDir"`
		FilesCopied int    `json:"filesCopied"`
	}
}

func validateDataDirPath(value string) error {
	if value == "" {
		return FieldError("dataDir", "dataDir is required")
	}
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) || containsInstanceSpaceOrControl(value) {
		return FieldError("dataDir", "dataDir must not contain NUL or control characters")
	}
	if !filepath.IsAbs(value) {
		return FieldError("dataDir", "dataDir must be an absolute path")
	}
	if filepath.Clean(value) != value {
		return FieldError("dataDir", "dataDir must be a clean path")
	}
	return nil
}

func (s *Server) handleDataDirPut(ctx context.Context, in *dataDirInput) (*dataDirOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	dataDir := in.Body.DataDir
	if err := validateDataDirPath(dataDir); err != nil {
		return nil, err
	}
	if !s.RT.Paused() {
		return nil, APIError(http.StatusConflict, "workers_not_paused", "pause background workers before moving the data directory")
	}
	copied, err := s.RT.RelocateDataDir(ctx, dataDir)
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			return nil, APIError(http.StatusConflict, "relocate_conflict", "data directory could not be moved; ensure workers stay paused and the target is writable")
		}
		return nil, formatApplyError(err)
	}
	out := &dataDirOutput{}
	out.Body.OK = true
	out.Body.DataDir = dataDir
	out.Body.FilesCopied = copied
	if profile, err := s.loadProfile(); err == nil && profile.DataDir != "" {
		out.Body.DataDir = profile.DataDir
	}
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "instance-get",
			Method:      http.MethodGet,
			Path:        "/api/instance",
			Summary:     "Inspect instance listener, database, network and OAuth settings",
			Tags:        []string{"instance"},
			Errors:      []int{401, 503},
		}, s.handleInstanceGet)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "instance-network-put",
			Method:      http.MethodPut,
			Path:        "/api/instance/network",
			Summary:     "Update public base URL and private-network allowlist",
			Tags:        []string{"instance"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handleInstanceNetworkPut)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "instance-public-url-preview",
			Method:      http.MethodPost,
			Path:        "/api/instance/public-url/preview",
			Summary:     "Preview OAuth callback URLs for a public base URL",
			Tags:        []string{"instance"},
			Errors:      []int{400, 401, 422, 503},
		}), s.handlePublicURLPreview)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "instance-listener-test",
			Method:      http.MethodPost,
			Path:        "/api/instance/listener/test",
			Summary:     "Test whether a listener address can be bound",
			Tags:        []string{"instance"},
			Errors:      []int{400, 401, 409, 422, 503},
		}), s.handleListenerTest)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "instance-listener-apply",
			Method:      http.MethodPost,
			Path:        "/api/instance/listener/apply",
			Summary:     "Bind a new listener and wait for reconnection confirmation",
			Tags:        []string{"instance"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleListenerApply)

		huma.Register(api, huma.Operation{
			OperationID: "instance-listener-confirm",
			Method:      http.MethodPost,
			Path:        "/api/instance/listener/confirm",
			Summary:     "Confirm the pending listener and close the previous listener",
			Tags:        []string{"instance"},
			Errors:      []int{401, 403, 409, 503},
		}, s.handleListenerConfirm)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "instance-data-dir-put",
			Method:      http.MethodPut,
			Path:        "/api/instance/data-dir",
			Summary:     "Relocate private files to a new data directory while workers are paused",
			Tags:        []string{"instance"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleDataDirPut)
	})
}

// compile-time keep domain referenced for future error mapping helpers.
var _ = domain.ErrConflict
