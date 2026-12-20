package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/crypto"
	"mail/internal/domain"
)

const (
	mcpScopeRead    = "read"
	mcpScopeTriage  = "triage"
	mcpScopeCompose = "compose"
	mcpScopeSend    = "send"

	mcpTokenPrefix    = "mcp_"
	mcpDefaultName    = "MCP client"
	mcpMaxTokenName   = 100
	mcpMaxTokenPrefix = 16
)

var mcpScopeOrder = []string{mcpScopeRead, mcpScopeTriage, mcpScopeCompose, mcpScopeSend}

func mcpCanonicalScopes(raw []string) ([]string, []domain.FieldError) {
	if len(raw) == 0 {
		return []string{mcpScopeRead}, nil
	}
	seen := make(map[string]bool, len(raw))
	var fields []domain.FieldError
	for _, item := range raw {
		scope := strings.ToLower(strings.TrimSpace(item))
		if scope == "" || len(scope) > 32 || mailHasControl(scope) {
			fields = append(fields, domain.FieldError{Field: "scopes", Message: "scopes contain an invalid value"})
			continue
		}
		valid := false
		for _, allowed := range mcpScopeOrder {
			if scope == allowed {
				valid = true
				break
			}
		}
		if !valid {
			fields = append(fields, domain.FieldError{Field: "scopes", Message: "scope is not supported"})
			continue
		}
		seen[scope] = true
	}
	if len(fields) > 0 {
		return nil, fields
	}
	out := make([]string, 0, len(seen))
	for _, scope := range mcpScopeOrder {
		if seen[scope] {
			out = append(out, scope)
		}
	}
	if len(out) == 0 {
		return nil, []domain.FieldError{{Field: "scopes", Message: "at least one scope is required"}}
	}
	return out, nil
}

func mcpNormalizeTokenName(raw string) (string, *domain.FieldError) {
	name := strings.TrimSpace(raw)
	if name == "" {
		name = mcpDefaultName
	}
	if _, ok := mailValidText(name, mcpMaxTokenName, false); !ok {
		return "", &domain.FieldError{Field: "name", Message: "name is invalid"}
	}
	return name, nil
}

func newMCPToken(name string, scopes []string, now time.Time) (domain.MCPToken, string) {
	raw := mcpTokenPrefix + domain.RandomToken(32)
	prefix := raw
	if len(prefix) > mcpMaxTokenPrefix {
		prefix = prefix[:mcpMaxTokenPrefix]
	}
	t := domain.MCPToken{
		ID:          domain.NewID("mtok"),
		Name:        name,
		TokenPrefix: prefix,
		TokenHash:   crypto.HashToken(raw),
		Scopes:      append([]string(nil), scopes...),
		CreatedAt:   now.UTC(),
	}
	return t, raw
}

func newMCPTokenStoreError(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", op, err)
}

type mcpTokenListInput struct {
	Session string `cookie:"mail_session"`
}

type mcpTokenListOutput struct {
	Body struct {
		Tokens []domain.MCPToken `json:"tokens"`
	}
}

func (s *Server) handleMCPTokenList(ctx context.Context, in *mcpTokenListInput) (*mcpTokenListOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	tokens, err := core.Store.MCPTokens().ListTokens(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	out := &mcpTokenListOutput{}
	if tokens == nil {
		tokens = []domain.MCPToken{}
	}
	for i := range tokens {
		if tokens[i].Scopes == nil {
			tokens[i].Scopes = []string{}
		}
	}
	out.Body.Tokens = tokens
	return out, nil
}

type mcpTokenCreateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Name   string   `json:"name,omitempty"`
		Scopes []string `json:"scopes,omitempty"`
	}
}

type mcpTokenCreateOutput struct {
	Body struct {
		Token    string          `json:"token"`
		MCPToken domain.MCPToken `json:"mcpToken"`
	}
}

func (s *Server) handleMCPTokenCreate(ctx context.Context, in *mcpTokenCreateInput) (*mcpTokenCreateOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFreshStrict(core, sess); err != nil {
		return nil, err
	}
	name, nameErr := mcpNormalizeTokenName(in.Body.Name)
	scopes, scopeFields := mcpCanonicalScopes(in.Body.Scopes)
	var fields []domain.FieldError
	if nameErr != nil {
		fields = append(fields, *nameErr)
	}
	fields = append(fields, scopeFields...)
	if len(fields) > 0 {
		return nil, ValidationError(fields)
	}
	token, raw := newMCPToken(name, scopes, time.Now().UTC())
	if err := core.Store.MCPTokens().CreateToken(ctx, &token); err != nil {
		return nil, MapError(newMCPTokenStoreError("create token", err))
	}
	out := &mcpTokenCreateOutput{}
	out.Body.Token = raw
	out.Body.MCPToken = token
	return out, nil
}

type mcpTokenDeleteInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
}

type mcpTokenDeleteOutput struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

func (s *Server) handleMCPTokenDelete(ctx context.Context, in *mcpTokenDeleteInput) (*mcpTokenDeleteOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFreshStrict(core, sess); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	if id == "" || len(id) > mailMaxFieldLen || mailHasControl(id) {
		return nil, FieldError("id", "id is invalid")
	}
	if err := core.Store.MCPTokens().DeleteToken(ctx, id); err != nil {
		return nil, MapError(newMCPTokenStoreError("delete token", err))
	}
	out := &mcpTokenDeleteOutput{}
	out.Body.OK = true
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "mcp-tokens-list",
			Method:      http.MethodGet,
			Path:        "/api/mcp/tokens",
			Summary:     "List MCP bearer-token metadata",
			Tags:        []string{"mcp"},
			Errors:      []int{401, 503},
		}, s.handleMCPTokenList)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "mcp-tokens-create",
			Method:      http.MethodPost,
			Path:        "/api/mcp/tokens",
			Summary:     "Create an MCP bearer token and return it once",
			Tags:        []string{"mcp"},
			Errors:      []int{400, 401, 403, 409, 413, 422, 503},
		}), s.handleMCPTokenCreate)

		huma.Register(api, huma.Operation{
			OperationID: "mcp-tokens-delete",
			Method:      http.MethodDelete,
			Path:        "/api/mcp/tokens/{id}",
			Summary:     "Revoke an MCP bearer token",
			Tags:        []string{"mcp"},
			Errors:      []int{401, 403, 404, 503},
		}, s.handleMCPTokenDelete)
	})
}
