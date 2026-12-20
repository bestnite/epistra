package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mail/internal/app"
	"mail/internal/crypto"
	"mail/internal/domain"
)

const (
	mcpEndpointPath       = "/mcp"
	mcpMaxBearerLen       = 256
	mcpUploadTicketTTL    = 10 * time.Minute
	mcpMaxRequestBytes    = MaxRequestBodyBytes
	mcpServerInstructions = "Built-in mail MCP server. Use read tools to discover mailbox, folder and message ids. " +
		"create_draft prepares a new, reply, reply_all or forward draft; request_upload_url reserves a one-shot raw upload URL " +
		"for attachments or inline images; update_draft applies a partial update with expectedVersion; " +
		"send_draft sends one frozen draft revision and requires an idempotencyKey. Sending is never automatic."
)

// mcpHTTPHandler mounts the stateless Streamable HTTP MCP endpoint. Bearer
// authentication runs before the SDK handler so each request's tool list and
// every tool call are constrained by the token's server-side scopes.
func (s *Server) mcpHTTPHandler() http.Handler {
	streamable := mcp.NewStreamableHTTPHandler(func(req *http.Request) *mcp.Server {
		return s.newMCPServer(mcpScopesFromContext(req.Context()))
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
		// JSON responses avoid long-lived SSE streams for a request/response
		// tool server without subscriptions.
		JSONResponse: true,
		// The listener normally sits behind the installation's reverse proxy;
		// requests arrive on loopback with the public Host header. Bearer
		// authentication and the token scopes are the access-control boundary.
		DisableLocalhostProtection: true,
	})
	authed := auth.RequireBearerToken(s.verifyMCPBearerToken, &auth.RequireBearerTokenOptions{
		AllowMissingExpiration: true,
	})(streamable)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Pragma", "no-cache")
		if r.Body != nil && methodMayHaveBody(r.Method) {
			r.Body = http.MaxBytesReader(w, r.Body, mcpMaxRequestBytes)
		}
		authed.ServeHTTP(&mcpChallengeWriter{ResponseWriter: w}, r)
	})
}

// mcpChallengeWriter ensures a bearer challenge is present on authentication
// failures even when the request omitted an Authorization header and the SDK
// middleware therefore had no OAuth error parameters to echo.
type mcpChallengeWriter struct {
	http.ResponseWriter
}

func (w *mcpChallengeWriter) WriteHeader(status int) {
	if (status == http.StatusUnauthorized || status == http.StatusForbidden) &&
		w.Header().Get("WWW-Authenticate") == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *mcpChallengeWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// verifyMCPBearerToken validates a raw bearer token by its SHA-256 hash and
// returns only scope metadata to the SDK auth middleware.
func (s *Server) verifyMCPBearerToken(ctx context.Context, rawToken string, _ *http.Request) (*auth.TokenInfo, error) {
	if s == nil || s.RT == nil {
		return nil, errors.New("authentication unavailable")
	}
	core, err := s.coreOr503()
	if err != nil {
		return nil, errors.New("authentication unavailable")
	}
	rawToken = strings.TrimSpace(rawToken)
	if len(rawToken) < len(mcpTokenPrefix)+16 || len(rawToken) > mcpMaxBearerLen ||
		!strings.HasPrefix(rawToken, mcpTokenPrefix) || mailHasControl(rawToken) {
		return nil, auth.ErrInvalidToken
	}
	hash := crypto.HashToken(rawToken)
	token, err := core.Store.MCPTokens().GetTokenByHash(ctx, hash)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, auth.ErrInvalidToken
		}
		return nil, errors.New("authentication unavailable")
	}
	if token == nil || !crypto.ConstantTimeEqual(token.TokenHash, hash) {
		return nil, auth.ErrInvalidToken
	}
	scopes := make([]string, 0, len(token.Scopes))
	for _, scope := range token.Scopes {
		scope = strings.ToLower(strings.TrimSpace(scope))
		switch scope {
		case mcpScopeRead, mcpScopeTriage, mcpScopeCompose, mcpScopeSend:
			scopes = append(scopes, scope)
		}
	}
	if len(scopes) == 0 {
		return nil, auth.ErrInvalidToken
	}
	_ = core.Store.MCPTokens().TouchToken(ctx, token.ID, time.Now().UTC())
	return &auth.TokenInfo{
		UserID: token.ID,
		Scopes: scopes,
		Extra:  map[string]any{"name": token.Name},
		// Static bearer tokens are deliberately non-expiring and revoked by
		// deleting the row; AllowMissingExpiration handles the zero value.
		Expiration: time.Time{},
	}, nil
}

func mcpScopesFromContext(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	info := auth.TokenInfoFromContext(ctx)
	if info == nil {
		return out
	}
	for _, scope := range info.Scopes {
		out[strings.ToLower(strings.TrimSpace(scope))] = true
	}
	return out
}

func mcpAuthInfo(ctx context.Context) *auth.TokenInfo {
	if ctx == nil {
		return nil
	}
	return auth.TokenInfoFromContext(ctx)
}

func mcpHasScope(ctx context.Context, scope string) bool {
	info := mcpAuthInfo(ctx)
	if info == nil {
		return false
	}
	for _, item := range info.Scopes {
		if item == scope {
			return true
		}
	}
	return false
}

// mcpRequestCore resolves the active core and enforces the tool's server-side
// scope requirement. Tool annotations are only hints; this check is
// authoritative for every call.
func (s *Server) mcpRequestCore(ctx context.Context, scope string) (*app.Core, string, error) {
	info := mcpAuthInfo(ctx)
	if info == nil {
		return nil, "", APIError(http.StatusUnauthorized, "unauthorized", "authentication required")
	}
	if !mcpHasScope(ctx, scope) {
		return nil, "", APIError(http.StatusForbidden, "insufficient_scope", "this token does not grant the required scope")
	}
	core, err := s.coreOr503()
	if err != nil {
		return nil, "", err
	}
	id := strings.TrimSpace(info.UserID)
	if id == "" {
		id = "unknown"
	}
	return core, "mcp:" + id, nil
}

func (s *Server) newMCPServer(scopes map[string]bool) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "epistra-mail",
		Title:   "Epistra Mail",
		Version: s.versionString(),
	}, &mcp.ServerOptions{Instructions: mcpServerInstructions})
	if scopes[mcpScopeRead] {
		s.registerMCPReadTools(srv)
		s.registerMCPComposeReadTools(srv)
	}
	if scopes[mcpScopeTriage] {
		s.registerMCPTriageTools(srv)
	}
	if scopes[mcpScopeCompose] {
		s.registerMCPComposeTools(srv)
	}
	if scopes[mcpScopeSend] {
		s.registerMCPSendTools(srv)
	}
	return srv
}

// mcpToolError maps an internal error to a sanitized JSON error envelope inside
// a tool error result. Conflict extras (current draft, send attempt) remain
// available to the caller as structured JSON text.
func mcpToolError(err error) error {
	if err == nil {
		return nil
	}
	mapped := MapError(err)
	var env *ErrorEnvelope
	if errors.As(mapped, &env) {
		if raw, merr := json.Marshal(env); merr == nil {
			return errors.New(string(raw))
		}
		if env.Error() != "" {
			return errors.New(env.Error())
		}
	}
	return errors.New("tool call failed")
}

func mcpReadAnnotations(title string) *mcp.ToolAnnotations {
	closed := false
	return &mcp.ToolAnnotations{
		Title:          title,
		ReadOnlyHint:   true,
		IdempotentHint: true,
		OpenWorldHint:  &closed,
	}
}

func mcpWriteAnnotations(title string, destructive, idempotent, openWorld bool) *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    false,
		DestructiveHint: &destructive,
		IdempotentHint:  idempotent,
		OpenWorldHint:   &openWorld,
	}
}

func init() {
	registerRawMount(func(r chi.Router, s *Server) {
		r.Handle(mcpEndpointPath, s.mcpHTTPHandler())
	})
}
