package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"mail/internal/app"
	"mail/internal/bootstrap"
	"mail/internal/domain"
)

const (
	oauthProviderGmail   = "gmail"
	oauthProviderGraph   = "graph"
	oauthProviderOutlook = "outlook"
)

func validOAuthProvider(provider string) bool {
	return provider == oauthProviderGmail || provider == oauthProviderGraph
}

func oauthCallbackProvider(provider string) string {
	if provider == oauthProviderGraph {
		return oauthProviderOutlook
	}
	return provider
}

type connectionProviderView struct {
	Configured  bool   `json:"configured"`
	ClientID    string `json:"clientId"`
	HasSecret   bool   `json:"hasSecret"`
	CallbackURL string `json:"callbackUrl"`
}

type connectionsProvidersView struct {
	Gmail connectionProviderView `json:"gmail"`
	Graph connectionProviderView `json:"graph"`
}

func profileCallbackURL(profile *bootstrap.Profile, provider string) string {
	if profile == nil {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(profile.PublicBaseURL), "/")
	if base == "" {
		return ""
	}
	return base + "/api/oauth/callback/" + oauthCallbackProvider(provider)
}

func buildConnectionProviderView(profile *bootstrap.Profile, provider string) connectionProviderView {
	view := connectionProviderView{CallbackURL: profileCallbackURL(profile, provider)}
	if profile == nil {
		return view
	}
	cfg, ok := profile.OAuth[provider]
	if !ok {
		return view
	}
	clientID := strings.TrimSpace(cfg.ClientID)
	hasSecret := strings.TrimSpace(cfg.ClientSecretCipher) != ""
	view.ClientID = clientID
	view.HasSecret = hasSecret
	view.Configured = clientID != "" && hasSecret
	return view
}

type connectionsGetInput struct {
	Session string `cookie:"mail_session"`
}

type connectionsGetOutput struct {
	Body struct {
		Providers connectionsProvidersView `json:"providers"`
		Mailboxes []mailboxView            `json:"mailboxes"`
	}
}

func (s *Server) handleConnectionsGet(ctx context.Context, in *connectionsGetInput) (*connectionsGetOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	if s.RT == nil || s.RT.Bootstrap() == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "profile is unavailable")
	}
	profile, err := s.RT.Bootstrap().Load()
	if err != nil || profile == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "profile is unavailable")
	}
	mailboxes, err := core.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	views, err := buildMailboxViews(ctx, core, mailboxes)
	if err != nil {
		return nil, MapError(err)
	}
	out := &connectionsGetOutput{}
	out.Body.Providers = connectionsProvidersView{
		Gmail: buildConnectionProviderView(profile, oauthProviderGmail),
		Graph: buildConnectionProviderView(profile, oauthProviderGraph),
	}
	out.Body.Mailboxes = views
	return out, nil
}

type connectionPutInput struct {
	Session  string `cookie:"mail_session"`
	CSRF     string `header:"X-CSRF-Token"`
	Provider string `path:"provider"`
	Body     struct {
		ClientID     string `json:"clientId,omitempty"`
		ClientSecret string `json:"clientSecret,omitempty"`
	}
}

type connectionPutOutput struct {
	Body struct {
		Provider    string `json:"provider"`
		Configured  bool   `json:"configured"`
		CallbackURL string `json:"callbackUrl"`
	}
}

func (s *Server) handleConnectionsPut(ctx context.Context, in *connectionPutInput) (*connectionPutOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	provider := strings.ToLower(strings.TrimSpace(in.Provider))
	if !validOAuthProvider(provider) {
		return nil, FieldError("provider", "provider must be gmail or graph")
	}
	profile, err := s.RT.Bootstrap().Load()
	if err != nil || profile == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "profile is unavailable")
	}
	existing := profile.OAuth[provider]
	hasExistingSecret := strings.TrimSpace(existing.ClientSecretCipher) != ""
	secret := in.Body.ClientSecret
	secretProvided := strings.TrimSpace(secret) != ""
	if secretProvided || hasExistingSecret {
		if err := s.requireFresh(ctx, core, sess); err != nil {
			return nil, err
		}
	}

	var fields []domain.FieldError
	clientID := strings.TrimSpace(in.Body.ClientID)
	if clientID == "" {
		fields = append(fields, domain.FieldError{Field: "clientId", Message: "clientId is required"})
	} else if len(clientID) > 512 || mailHasControl(clientID) {
		fields = append(fields, domain.FieldError{Field: "clientId", Message: "clientId is invalid"})
	}
	if secretProvided && (len(secret) > mailMaxSecretLen || !utf8.ValidString(secret) || mailHasControl(secret)) {
		fields = append(fields, domain.FieldError{Field: "clientSecret", Message: "clientSecret is invalid"})
	}
	if !secretProvided && !hasExistingSecret {
		fields = append(fields, domain.FieldError{Field: "clientSecret", Message: "clientSecret is required"})
	}
	if len(fields) > 0 {
		return nil, ValidationError(fields)
	}

	sealed := ""
	if secretProvided {
		if core.Cipher == nil {
			return nil, APIError(http.StatusServiceUnavailable, "unavailable", "secret encryption is unavailable")
		}
		sealed, err = core.Cipher.Seal([]byte(secret), "profile:oauth-client-secret:"+provider)
		if err != nil {
			return nil, APIError(http.StatusServiceUnavailable, "unavailable", "client secret could not be protected")
		}
	}
	updated, err := s.RT.Bootstrap().Update(func(p *bootstrap.Profile) error {
		if p.OAuth == nil {
			p.OAuth = make(map[string]bootstrap.OAuthClientConfig)
		}
		cfg := p.OAuth[provider]
		cfg.ClientID = clientID
		if sealed != "" {
			cfg.ClientSecretCipher = sealed
		}
		p.OAuth[provider] = cfg
		return nil
	})
	if err != nil || updated == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "profile could not be updated")
	}
	view := buildConnectionProviderView(updated, provider)
	out := &connectionPutOutput{}
	out.Body.Provider = provider
	out.Body.Configured = view.Configured
	out.Body.CallbackURL = view.CallbackURL
	return out, nil
}

type connectionDeleteInput struct {
	Session  string `cookie:"mail_session"`
	CSRF     string `header:"X-CSRF-Token"`
	Provider string `path:"provider"`
}

type connectionsOKOutput struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

func (s *Server) handleConnectionsDelete(ctx context.Context, in *connectionDeleteInput) (*connectionsOKOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	provider := strings.ToLower(strings.TrimSpace(in.Provider))
	if !validOAuthProvider(provider) {
		return nil, FieldError("provider", "provider must be gmail or graph")
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	if _, err := s.RT.Bootstrap().Update(func(p *bootstrap.Profile) error {
		if p.OAuth != nil {
			delete(p.OAuth, provider)
		}
		return nil
	}); err != nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "profile could not be updated")
	}
	out := &connectionsOKOutput{}
	out.Body.OK = true
	return out, nil
}

type connectionAuthorizeInput struct {
	Session  string `cookie:"mail_session"`
	CSRF     string `header:"X-CSRF-Token"`
	Provider string `path:"provider"`
	Body     struct {
		MailboxID string `json:"mailboxId,omitempty"`
	}
}

type connectionAuthorizeOutput struct {
	Body struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
}

func (s *Server) handleConnectionsAuthorize(ctx context.Context, in *connectionAuthorizeInput) (*connectionAuthorizeOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	provider := strings.ToLower(strings.TrimSpace(in.Provider))
	if !validOAuthProvider(provider) {
		return nil, FieldError("provider", "provider must be gmail or graph")
	}
	if core.OAuth == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "OAuth is unavailable")
	}
	mailboxID := strings.TrimSpace(in.Body.MailboxID)
	if mailboxID != "" && (len(mailboxID) > mailMaxFieldLen || mailHasControl(mailboxID)) {
		return nil, FieldError("mailboxId", "mailboxId is invalid")
	}
	authURL, err := core.OAuth.AuthorizationURL(ctx, sess.ID, provider, mailboxID)
	if err != nil {
		return nil, MapError(err)
	}
	out := &connectionAuthorizeOutput{}
	out.Body.AuthorizeURL = authURL
	return out, nil
}

func connectionRedirectURL(kind, provider, mailboxID, reason, providerError, providerDetail string, reconnected bool) string {
	q := url.Values{}
	q.Set("oauth", kind)
	q.Set("provider", provider)
	if mailboxID != "" {
		q.Set("mailbox", mailboxID)
	}
	if reason != "" {
		q.Set("reason", reason)
	}
	if providerError != "" {
		q.Set("providerError", providerError)
	}
	if providerDetail != "" {
		q.Set("providerDetail", providerDetail)
	}
	if reconnected {
		q.Set("reconnected", "1")
	}
	return "/settings/connections?" + q.Encode()
}

func writeLocalRedirect(w http.ResponseWriter, location string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusFound)
}

func oauthCallbackErrorReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, domain.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, domain.ErrUnavailable):
		return "unavailable"
	case errors.Is(err, domain.ErrInvalid):
		return "invalid_state"
	default:
		return "callback_failed"
	}
}

// sanitizeProviderText keeps provider-supplied error text display-safe:
// control characters, format characters and whitespace runs collapse to single
// spaces, invalid UTF-8 is dropped, and the result is truncated to max runes
// without splitting a multi-byte character.
func sanitizeProviderText(raw string, max int) string {
	if raw == "" || max <= 0 {
		return ""
	}
	raw = strings.ToValidUTF8(raw, "")
	var b strings.Builder
	pendingSpace := false
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			pendingSpace = b.Len() > 0
			continue
		}
		if pendingSpace {
			b.WriteByte(' ')
			pendingSpace = false
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(truncateUTF8Runes(b.String(), max))
}

func truncateUTF8Runes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == max {
			return s[:i]
		}
		count++
	}
	return s
}

type credentialDigest [sha256.Size]byte

func digestCredential(c *domain.MailboxCredential) credentialDigest {
	h := sha256.New()
	_, _ = h.Write([]byte(c.Kind))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(c.Ciphertext))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(c.UpdatedAt.UTC().AppendFormat(nil, time.RFC3339Nano))
	var out credentialDigest
	copy(out[:], h.Sum(nil))
	return out
}

// snapshotCredentialDigests records the stored credential envelopes without
// decrypting them. The OAuth callback uses it to invalidate only mailboxes
// whose credential changed, even when a later step in the callback failed.
func snapshotCredentialDigests(ctx context.Context, core *app.Core) (map[string]credentialDigest, bool) {
	if core == nil || core.Store == nil {
		return nil, false
	}
	mailboxes, err := core.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return nil, false
	}
	out := make(map[string]credentialDigest, len(mailboxes))
	for i := range mailboxes {
		cred, credErr := core.Store.Mailboxes().GetCredential(ctx, mailboxes[i].ID)
		if credErr != nil {
			if errors.Is(credErr, domain.ErrNotFound) {
				continue
			}
			return nil, false
		}
		if cred != nil {
			out[mailboxes[i].ID] = digestCredential(cred)
		}
	}
	return out, true
}

func invalidateChangedCredentials(core *app.Core, before, after map[string]credentialDigest) {
	if core == nil || core.Factory == nil {
		return
	}
	ids := make(map[string]struct{}, len(before)+len(after))
	for id := range before {
		ids[id] = struct{}{}
	}
	for id := range after {
		ids[id] = struct{}{}
	}
	for id := range ids {
		b, beforeOK := before[id]
		a, afterOK := after[id]
		if beforeOK != afterOK || (beforeOK && b != a) {
			invalidateFactoryToken(core.Factory, id)
		}
	}
}

// handleOAuthCallback is a browser navigation endpoint. Every failure is
// reported by redirecting to a fixed local route with a short reason token and,
// for provider denials, sanitized provider error code and description query
// params for display; authorization code, state, and URLs are never echoed.
func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	rawProvider := strings.ToLower(strings.TrimSpace(chi.URLParam(r, "provider")))
	provider := "unknown"
	switch rawProvider {
	case oauthProviderGmail:
		provider = oauthProviderGmail
	case oauthProviderGraph, oauthProviderOutlook:
		provider = oauthProviderGraph
	}
	redirectError := func(reason string) {
		writeLocalRedirect(w, connectionRedirectURL("error", provider, "", reason, "", "", false))
	}
	if provider == "unknown" {
		redirectError("invalid_provider")
		return
	}
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie == nil || strings.TrimSpace(cookie.Value) == "" {
		redirectError("session")
		return
	}
	core, err := s.coreOr503()
	if err != nil || core.Auth == nil || core.OAuth == nil {
		redirectError("unavailable")
		return
	}
	ctx := r.Context()
	sess, err := core.Auth.Authenticate(ctx, cookie.Value)
	if err != nil || sess == nil {
		redirectError("session")
		return
	}
	q := r.URL.Query()
	if strings.TrimSpace(q.Get("error")) != "" {
		writeLocalRedirect(w, connectionRedirectURL(
			"error", provider, "", "provider_denied",
			sanitizeProviderText(q.Get("error"), 100),
			sanitizeProviderText(q.Get("error_description"), 500),
			false,
		))
		return
	}
	state := strings.TrimSpace(q.Get("state"))
	code := strings.TrimSpace(q.Get("code"))
	if state == "" || code == "" || len(state) > 1024 || len(code) > 8192 || mailHasControl(state) || mailHasControl(code) {
		redirectError("invalid_state")
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var credentialBefore map[string]credentialDigest
	var credentialSnapshotOK bool
	if core.Factory != nil {
		credentialBefore, credentialSnapshotOK = snapshotCredentialDigests(opCtx, core)
	}
	result, err := core.OAuth.HandleCallbackForSession(opCtx, sess.ID, provider, state, code)
	if err != nil || result == nil || strings.TrimSpace(result.MailboxID) == "" {
		if credentialSnapshotOK {
			afterCtx, cancelAfter := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			credentialAfter, ok := snapshotCredentialDigests(afterCtx, core)
			cancelAfter()
			if ok {
				invalidateChangedCredentials(core, credentialBefore, credentialAfter)
			}
		}
		redirectError(oauthCallbackErrorReason(err))
		return
	}
	invalidateFactoryToken(core.Factory, result.MailboxID)
	mb := result.Mailbox
	if mb == nil {
		if loaded, lerr := core.Store.Mailboxes().GetMailbox(ctx, result.MailboxID); lerr == nil {
			mb = loaded
		}
	}
	s.triggerInboxForActiveMailbox(core, mb, result.MailboxID)
	writeLocalRedirect(w, connectionRedirectURL("success", provider, result.MailboxID, "", "", "", result.Reconnected))
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "connections-get",
			Method:      http.MethodGet,
			Path:        "/api/connections",
			Summary:     "List OAuth provider configuration and connected mailboxes",
			Tags:        []string{"connections"},
			Errors:      []int{401, 409, 503},
		}, s.handleConnectionsGet)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "connections-put-provider",
			Method:      http.MethodPut,
			Path:        "/api/connections/{provider}",
			Summary:     "Save an OAuth provider client ID and secret",
			Tags:        []string{"connections"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleConnectionsPut)

		huma.Register(api, huma.Operation{
			OperationID: "connections-delete-provider",
			Method:      http.MethodDelete,
			Path:        "/api/connections/{provider}",
			Summary:     "Clear an OAuth provider client configuration",
			Tags:        []string{"connections"},
			Errors:      []int{401, 403, 409, 422, 503},
		}, s.handleConnectionsDelete)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "connections-authorize",
			Method:      http.MethodPost,
			Path:        "/api/connections/{provider}/authorize",
			Summary:     "Start the OAuth authorization code flow",
			Tags:        []string{"connections"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleConnectionsAuthorize)
	})
	registerRawMount(func(r chi.Router, s *Server) {
		r.Get("/api/oauth/callback/{provider}", s.handleOAuthCallback)
	})
}
