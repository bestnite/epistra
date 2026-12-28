// Package api implements the HTTP surface of the mail application using chi
// and Huma v2. Every JSON operation lives under /api; the embedded SPA is
// served for browser navigations that are not API calls or static assets.
//
// Handler files in this package register themselves from init() through
// registerMount (typed Huma operations under /api) or registerRawMount
// (non-Huma chi routes such as /open/{token} or streaming downloads).
//
// Request bodies: Huma defaults every operation to a 1 MiB body limit. Set
// MaxBodyBytes on operations that may receive larger JSON documents; the
// router-wide middleware caps non-multipart /api bodies at MaxRequestBodyBytes.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"

	"mail/internal/app"
)

const (
	// DefaultVersion is used when neither the runtime nor the caller supplies a
	// version string.
	DefaultVersion = "1.0.0"

	// APIPrefix marks JSON API and docs traffic that must never fall through to
	// the SPA index document.
	APIPrefix = "/api"

	// MaxRequestBodyBytes caps non-multipart /api request bodies at the router
	// boundary. Multimodal uploads are streamed multipart requests and set their
	// own per-handler limit.
	MaxRequestBodyBytes int64 = 8 << 20

	// DefaultJSONBodyBytes is a convenient operation-level limit for JSON
	// operations that accept larger documents (settings import, signatures).
	DefaultJSONBodyBytes int64 = 4 << 20
)

// Server owns the HTTP API wiring for one Runtime. Create it once per process
// and reuse Handler() across requests; Handler may also be called again (for
// example in tests) to construct an independent router.
type Server struct {
	RT        *app.Runtime
	Version   string
	StartedAt time.Time

	assets fs.FS

	// uploadTickets holds one-shot MCP upload tickets in memory. It is process
	// local by design: tickets are short-lived, single-use capabilities.
	uploadTickets uploadTicketStore

	graphWebhookLimiter *webhookRateLimiter
}

// NewServer builds an API server around rt without embedded web assets.
func NewServer(rt *app.Runtime) *Server {
	return NewServerWithAssets(rt, nil)
}

// NewServerWithAssets builds an API server that serves the supplied SPA build
// for browser navigations. assets should contain index.html at its root. It is
// nil when serving only the API, such as while exporting OpenAPI.
func NewServerWithAssets(rt *app.Runtime, assets fs.FS) *Server {
	s := &Server{
		RT:                  rt,
		Version:             DefaultVersion,
		StartedAt:           time.Now().UTC(),
		assets:              assets,
		graphWebhookLimiter: newWebhookRateLimiter(120, time.Minute),
	}
	if rt != nil {
		if v := strings.TrimSpace(rt.Version()); v != "" {
			s.Version = v
		}
		if started := rt.StartedAt(); !started.IsZero() {
			s.StartedAt = started
		}
	}
	return s
}

// humaMounts and rawMounts are populated from handler files' init functions
// before any Server is used. They are never mutated at request time.
var (
	humaMounts []func(api huma.API, s *Server)
	rawMounts  []func(r chi.Router, s *Server)
)

// registerMount registers a typed Huma operation group. Paths must include the
// /api prefix (for example "/api/settings"). The hook runs for every router
// built by Handler and for OpenAPISpec.
func registerMount(fn func(api huma.API, s *Server)) {
	if fn == nil {
		return
	}
	humaMounts = append(humaMounts, fn)
}

// registerRawMount registers non-Huma chi routes (browser redirects, streaming
// responses, uploads). Raw routes are installed before the SPA fallback.
func registerRawMount(fn func(r chi.Router, s *Server)) {
	if fn == nil {
		return
	}
	rawMounts = append(rawMounts, fn)
}

// WithJSONBodyLimit returns op with the router-wide JSON body limit applied
// when the operation did not choose its own limit.
func WithJSONBodyLimit(op huma.Operation) huma.Operation {
	if op.MaxBodyBytes == 0 {
		op.MaxBodyBytes = MaxRequestBodyBytes
	}
	return op
}

func (s *Server) humaConfig() huma.Config {
	version := s.Version
	if version == "" {
		version = DefaultVersion
	}
	cfg := huma.DefaultConfig("Mail API", version)
	// Keep response documents exactly as declared by the Go types: the default
	// schema-link transformer injects "$schema" fields and Link headers.
	cfg.CreateHooks = nil
	cfg.Transformers = nil
	cfg.OnAddOperation = nil
	cfg.OpenAPIPath = "/openapi"
	cfg.DocsPath = "/docs"
	cfg.SchemasPath = "/schemas"
	cfg.DefaultFormat = "application/json"
	cfg.Formats = huma.DefaultFormats
	cfg.Info.Description = "Single-owner personal webmail API."
	return cfg
}

// Handler builds a fresh chi router with global middleware, Huma operations,
// raw routes and the SPA fallback installed.
func (s *Server) Handler() http.Handler {
	if s == nil {
		s = NewServer(nil)
	}
	router := chi.NewRouter()
	// Middleware order: compression wraps every response writer; recovery sits
	// inside it so panics in later layers still produce a sanitized JSON error
	// through the same writer.
	router.Use(compressionMiddleware)
	router.Use(recoverMiddleware)
	router.Use(securityHeadersMiddleware)
	router.Use(clientIPMiddleware)
	router.Use(bodyLimitMiddleware)
	router.Use(runtimeGateMiddleware(s.RT))

	api := humachi.New(router, s.humaConfig())
	for _, mount := range humaMounts {
		mount(api, s)
	}
	for _, mount := range rawMounts {
		mount(router, s)
	}

	router.NotFound(s.notFound)
	router.MethodNotAllowed(s.methodNotAllowed)
	return router
}

// OpenAPISpec builds the OpenAPI document without serving requests and without
// importing the embedded web assets. version overrides the document version.
func OpenAPISpec(version string) ([]byte, error) {
	if strings.TrimSpace(version) == "" {
		version = DefaultVersion
	}
	srv := NewServerWithAssets(nil, nil)
	srv.Version = version
	router := chi.NewRouter()
	api := humachi.New(router, srv.humaConfig())
	for _, mount := range humaMounts {
		mount(api, srv)
	}
	return api.OpenAPI().MarshalJSON()
}

// runtimeGateMiddleware holds the runtime's shared request gate for normal
// requests. The few endpoints that perform exclusive maintenance (database
// apply, data-dir move, master-key rotation/import and mailbox deletion) are
// excluded because they take the exclusive gate themselves.
func runtimeGateMiddleware(rt *app.Runtime) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rt == nil || runtimeGateExcluded(r) {
				next.ServeHTTP(w, r)
				return
			}
			release := rt.EnterRequest()
			defer release()
			next.ServeHTTP(w, r)
		})
	}
}

func runtimeGateExcluded(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	path := r.URL.Path
	switch r.Method {
	case http.MethodGet:
		return path == "/api/events"
	case http.MethodPost:
		switch path {
		case "/api/database/apply", "/api/recovery/apply", "/api/security/master-key/rotate",
			"/api/security/master-key/import", "/api/recovery/master-key":
			return true
		}
	case http.MethodPut:
		return path == "/api/instance/data-dir"
	case http.MethodDelete:
		const prefix = "/api/mailboxes/"
		if strings.HasPrefix(path, prefix) {
			rest := strings.TrimPrefix(path, prefix)
			return rest != "" && !strings.Contains(rest, "/")
		}
	}
	return false
}

// recoverMiddleware converts panics into a sanitized 500 response. The panic
// value and request data are deliberately not logged or echoed.
func recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				w.Header().Set("X-Content-Type-Options", "nosniff")
				w.Header().Set("Referrer-Policy", "no-referrer")
				w.Header().Set("X-Frame-Options", "DENY")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
				writeAPIJSON(w, http.StatusInternalServerError, &ErrorEnvelope{
					Status: http.StatusInternalServerError,
					Title:  "internal_error",
					Code:   "internal_error",
					Detail: "internal server error",
				})
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// securityHeadersMiddleware applies baseline hardening headers. API responses
// are never cached and carry a deny-all CSP; static HTML gets its own CSP in
// serveSPA.
func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		p := r.URL.Path
		if p == APIPrefix || strings.HasPrefix(p, APIPrefix+"/") {
			h.Set("Cache-Control", "no-store")
			h.Set("Pragma", "no-cache")
			h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		}
		next.ServeHTTP(w, r)
	})
}

type contextKey int

const clientIPContextKey contextKey = iota + 1

// clientIPMiddleware stores the direct peer IP in the request context. It
// intentionally ignores forwarding headers because they are client-controlled;
// rate limiting uses this direct address.
func clientIPMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := extractClientIP(r.RemoteAddr)
		ctx := context.WithValue(r.Context(), clientIPContextKey, ip)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func extractClientIP(remoteAddr string) string {
	addr := strings.TrimSpace(remoteAddr)
	if addr == "" {
		return "unknown"
	}
	if host, _, err := net.SplitHostPort(addr); err == nil && host != "" {
		return host
	}
	return addr
}

// clientIPFrom returns the peer IP recorded by clientIPMiddleware or "unknown"
// when the context did not pass through the router middleware.
func clientIPFrom(ctx context.Context) string {
	if ctx != nil {
		if ip, ok := ctx.Value(clientIPContextKey).(string); ok && ip != "" {
			return ip
		}
	}
	return "unknown"
}

// bodyLimitMiddleware caps non-multipart /api request bodies before Huma reads
// them. Multipart uploads are excluded because they enforce their own,
// larger, configured limit.
func bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if (p == APIPrefix || strings.HasPrefix(p, APIPrefix+"/")) &&
			r.Body != nil && methodMayHaveBody(r.Method) &&
			!isMultipart(r.Header.Get("Content-Type")) &&
			!strings.HasPrefix(p, mcpUploadTicketPathPrefix) {
			r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func methodMayHaveBody(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return false
	}
	return true
}

func isMultipart(contentType string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(contentType)), "multipart/form-data")
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == APIPrefix || strings.HasPrefix(p, APIPrefix+"/") {
		writeAPIJSON(w, http.StatusNotFound, &ErrorEnvelope{
			Status: http.StatusNotFound,
			Title:  "not_found",
			Code:   "not_found",
			Detail: "not found",
		})
		return
	}
	if p == "/open" || strings.HasPrefix(p, "/open/") {
		writeAPIJSON(w, http.StatusNotFound, &ErrorEnvelope{
			Status: http.StatusNotFound,
			Title:  "not_found",
			Code:   "not_found",
			Detail: "not found",
		})
		return
	}
	s.serveSPA(w, r)
}

func (s *Server) methodNotAllowed(w http.ResponseWriter, r *http.Request) {
	writeAPIJSON(w, http.StatusMethodNotAllowed, &ErrorEnvelope{
		Status: http.StatusMethodNotAllowed,
		Title:  "method_not_allowed",
		Code:   "method_not_allowed",
		Detail: "method not allowed",
	})
}

// writeAPIJSON writes a JSON response. Marshaling failures produce a fixed
// sanitized 500 body rather than exposing internal error text.
func writeAPIJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"status":500,"title":"internal_error","code":"internal_error","detail":"internal server error"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if status != http.StatusNoContent && status != http.StatusNotModified {
		_, _ = w.Write(body)
	}
}

// WriteJSON is the raw-route response helper used by registerRawMount
// handlers.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	writeAPIJSON(w, status, v)
}

// WriteAPIError writes any error using the API error mapping and envelope. It
// is intended for raw chi handlers outside Huma.
func WriteAPIError(w http.ResponseWriter, err error) {
	mapped := MapError(err)
	var env *ErrorEnvelope
	if !errors.As(mapped, &env) {
		env = &ErrorEnvelope{Status: 500, Title: "internal_error", Code: "internal_error", Detail: "internal server error"}
	}
	for k, values := range env.GetHeaders() {
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}
	writeAPIJSON(w, env.GetStatus(), env)
}

// JSONBodyLimitError reports an oversized JSON body with the same envelope as
// Huma's own request size failure. Raw JSON handlers may use it after
// inspecting *http.MaxBytesError.
var ErrBodyTooLarge = APIError(http.StatusRequestEntityTooLarge, "too_large", "request body is too large")
