// Package oauth implements the server-side authorization code flow with PKCE
// for the Gmail and Microsoft Graph mailbox providers.
package oauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/outbound"
)

const (
	ProviderGmail = "gmail"
	ProviderGraph = "graph"

	defaultAuthURLGmail  = "https://accounts.google.com/o/oauth2/v2/auth"
	defaultAuthURLGraph  = "https://login.microsoftonline.com/common/oauth2/v2.0/authorize"
	defaultTokenURLGmail = "https://oauth2.googleapis.com/token"
	defaultTokenURLGraph = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
	defaultGmailAPIBase  = "https://gmail.googleapis.com/gmail/v1"
	defaultGraphAPIBase  = "https://graph.microsoft.com/v1.0"

	gmailScope = "openid email https://www.googleapis.com/auth/gmail.modify https://mail.google.com/"
	graphScope = "offline_access User.Read Mail.ReadWrite Mail.Send"

	stateLifetime      = 10 * time.Minute
	defaultHTTPTimeout = 20 * time.Second
	maxResponseBytes   = 1 << 20
)

// ErrReauthorizationRequired indicates that a stored grant is no longer valid
// and the owner must reconnect the mailbox.
var ErrReauthorizationRequired = fmt.Errorf("%w: reauthorization required", domain.ErrUnauthorized)

// Store is the narrow persistence surface needed by the OAuth manager. Both
// *domain.Store and *store.Store satisfy it.
type Store interface {
	Mailboxes() domain.MailboxRepo
	OAuthStates() domain.OAuthStateRepo
}

// Deps configures a Manager. Endpoint fields are optional overrides for tests;
// zero values select the production provider endpoints.
type Deps struct {
	Store         Store
	Bootstrap     *bootstrap.Store
	Cipher        *crypto.Cipher
	Policy        *outbound.Policy
	PublicBaseURL func() string

	HTTPClient *http.Client
	Timeout    time.Duration
	Now        func() time.Time

	GmailAuthURL  string
	GraphAuthURL  string
	GmailTokenURL string
	GraphTokenURL string
	GmailAPIBase  string
	GraphAPIBase  string
}

// ManagerDeps is an alias for Deps for callers that prefer the qualified name.
type ManagerDeps = Deps

// Manager drives the OAuth authorization, callback and credential storage
// workflows. It is stateless besides its immutable dependencies and is safe
// for concurrent use.
type Manager struct {
	deps Deps
}

// CallbackResult describes the mailbox that was created or reconnected.
type CallbackResult struct {
	MailboxID   string          `json:"mailboxId"`
	Email       string          `json:"email"`
	Reconnected bool            `json:"reconnected"`
	Mailbox     *domain.Mailbox `json:"mailbox,omitempty"`
}

// NewManager constructs a Manager with production endpoint defaults.
func NewManager(store Store, bs *bootstrap.Store, cipher *crypto.Cipher, policy *outbound.Policy, publicBaseURL func() string) *Manager {
	return NewManagerWithDeps(Deps{
		Store:         store,
		Bootstrap:     bs,
		Cipher:        cipher,
		Policy:        policy,
		PublicBaseURL: publicBaseURL,
	})
}

// NewManagerWithDeps constructs a Manager with explicit dependencies and
// optional endpoint overrides.
func NewManagerWithDeps(deps Deps) *Manager {
	return &Manager{deps: deps}
}

func (m *Manager) now() time.Time {
	if m != nil && m.deps.Now != nil {
		return m.deps.Now()
	}
	return time.Now()
}

func (m *Manager) httpClient() *http.Client {
	if m != nil && m.deps.HTTPClient != nil {
		return m.deps.HTTPClient
	}
	timeout := defaultHTTPTimeout
	if m != nil && m.deps.Timeout > 0 {
		timeout = m.deps.Timeout
	}
	if m != nil && m.deps.Policy != nil {
		return m.deps.Policy.HTTPClient("oauth", timeout)
	}
	return &http.Client{Timeout: timeout}
}

func (m *Manager) publicBaseURL() string {
	if m == nil || m.deps.PublicBaseURL == nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(m.deps.PublicBaseURL()), "/")
}

// CallbackURL returns the OAuth redirect URI registered with the provider.
func (m *Manager) CallbackURL(provider string) string {
	return m.publicBaseURL() + "/api/oauth/callback/" + callbackProvider(provider)
}

// callbackProvider maps the internal provider name to the public callback
// route segment used in registered redirect URIs.
func callbackProvider(provider string) string {
	if provider == ProviderGraph {
		return "outlook"
	}
	return provider
}

func (m *Manager) authURL(provider string) string {
	switch provider {
	case ProviderGmail:
		if m.deps.GmailAuthURL != "" {
			return m.deps.GmailAuthURL
		}
		return defaultAuthURLGmail
	case ProviderGraph:
		if m.deps.GraphAuthURL != "" {
			return m.deps.GraphAuthURL
		}
		return defaultAuthURLGraph
	}
	return ""
}

func (m *Manager) tokenURL(provider string) string {
	switch provider {
	case ProviderGmail:
		if m.deps.GmailTokenURL != "" {
			return m.deps.GmailTokenURL
		}
		return defaultTokenURLGmail
	case ProviderGraph:
		if m.deps.GraphTokenURL != "" {
			return m.deps.GraphTokenURL
		}
		return defaultTokenURLGraph
	}
	return ""
}

func (m *Manager) apiBase(provider string) string {
	switch provider {
	case ProviderGmail:
		if m.deps.GmailAPIBase != "" {
			return strings.TrimRight(m.deps.GmailAPIBase, "/")
		}
		return defaultGmailAPIBase
	case ProviderGraph:
		if m.deps.GraphAPIBase != "" {
			return strings.TrimRight(m.deps.GraphAPIBase, "/")
		}
		return defaultGraphAPIBase
	}
	return ""
}

func validateProvider(provider string) error {
	switch provider {
	case ProviderGmail, ProviderGraph:
		return nil
	default:
		return domain.NewFieldError("provider", "provider must be gmail or graph")
	}
}

func (m *Manager) clientConfig(provider string) (clientID, clientSecret string, err error) {
	field := "oauth." + provider
	if m == nil || m.deps.Bootstrap == nil {
		return "", "", domain.NewFieldError(field, "OAuth client configuration is unavailable")
	}
	profile, loadErr := m.deps.Bootstrap.Load()
	if loadErr != nil || profile == nil {
		return "", "", domain.NewFieldError(field, "OAuth client is not configured")
	}
	cfg, ok := profile.OAuth[provider]
	if !ok || strings.TrimSpace(cfg.ClientID) == "" {
		return "", "", domain.NewFieldError(field+".clientId", "OAuth client ID is not configured")
	}
	if strings.TrimSpace(cfg.ClientSecretCipher) == "" {
		return "", "", domain.NewFieldError(field+".clientSecret", "OAuth client secret is not configured")
	}
	if m.deps.Cipher == nil {
		return "", "", domain.NewFieldError(field+".clientSecret", "secret encryption is unavailable")
	}
	plain, openErr := m.deps.Cipher.Open(cfg.ClientSecretCipher, "profile:oauth-client-secret:"+provider)
	if openErr != nil || len(plain) == 0 {
		return "", "", domain.NewFieldError(field+".clientSecret", "OAuth client secret could not be decrypted")
	}
	return cfg.ClientID, string(plain), nil
}

// AuthorizationURL creates a single-use PKCE state record and returns the
// provider authorization URL. mailboxID is empty for a new connection and set
// to reconnect an existing mailbox of the same provider.
func (m *Manager) AuthorizationURL(ctx context.Context, sessionID, provider, mailboxID string) (string, error) {
	if m == nil || m.deps.Store == nil {
		return "", fmt.Errorf("%w: OAuth manager is unavailable", domain.ErrUnavailable)
	}
	if err := validateProvider(provider); err != nil {
		return "", err
	}
	if strings.TrimSpace(sessionID) == "" {
		return "", domain.NewFieldError("sessionId", "a signed-in session is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	clientID, _, err := m.clientConfig(provider)
	if err != nil {
		return "", err
	}
	if mailboxID != "" {
		mb, getErr := m.deps.Store.Mailboxes().GetMailbox(ctx, mailboxID)
		if getErr != nil {
			if errors.Is(getErr, domain.ErrNotFound) {
				return "", domain.NewFieldError("mailboxId", "mailbox was not found")
			}
			return "", fmt.Errorf("%w: mailbox could not be loaded", domain.ErrUnavailable)
		}
		if mb == nil || string(mb.Provider) != provider {
			return "", domain.NewFieldError("mailboxId", "mailbox belongs to a different provider")
		}
	}

	verifier := domain.RandomToken(48)
	state := domain.RandomToken(32)
	sum := sha256Sum([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum)
	stateHash := crypto.HashToken(state)
	now := m.now()
	redirectURI := m.CallbackURL(provider)

	if m.deps.Cipher == nil {
		return "", fmt.Errorf("%w: secret encryption is unavailable", domain.ErrUnavailable)
	}
	sealedVerifier, sealErr := m.deps.Cipher.Seal([]byte(verifier), "oauth-state:"+stateHash)
	if sealErr != nil {
		return "", fmt.Errorf("%w: OAuth state could not be protected", domain.ErrUnavailable)
	}
	record := &domain.OAuthState{
		StateHash:       stateHash,
		SessionID:       sessionID,
		Provider:        provider,
		MailboxID:       mailboxID,
		CodeVerifierEnc: sealedVerifier,
		RedirectURI:     redirectURI,
		CreatedAt:       now,
		ExpiresAt:       now.Add(stateLifetime),
	}
	if putErr := m.deps.Store.OAuthStates().PutOAuthState(ctx, record); putErr != nil {
		return "", fmt.Errorf("%w: OAuth state could not be stored", domain.ErrUnavailable)
	}

	params := url.Values{}
	params.Set("client_id", clientID)
	params.Set("redirect_uri", redirectURI)
	params.Set("response_type", "code")
	params.Set("state", state)
	params.Set("code_challenge", challenge)
	params.Set("code_challenge_method", "S256")
	switch provider {
	case ProviderGmail:
		params.Set("scope", gmailScope)
		params.Set("access_type", "offline")
		params.Set("prompt", "consent")
		params.Set("include_granted_scopes", "true")
	case ProviderGraph:
		params.Set("scope", graphScope)
		params.Set("response_mode", "query")
	}
	u, parseErr := url.Parse(m.authURL(provider))
	if parseErr != nil {
		return "", fmt.Errorf("%w: authorization endpoint is invalid", domain.ErrUnavailable)
	}
	q := u.Query()
	for k, vals := range params {
		for _, v := range vals {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func sha256Sum(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

type tokenResponse struct {
	AccessToken  string          `json:"access_token"`
	RefreshToken string          `json:"refresh_token"`
	TokenType    string          `json:"token_type"`
	ExpiresIn    json.RawMessage `json:"expires_in"`
	Scope        string          `json:"scope"`
}

type identity struct {
	AccountID string
	Email     string
}

// HandleCallback consumes the single-use OAuth state, exchanges the
// authorization code with PKCE, resolves the provider identity and creates or
// reconnects the mailbox. Provider errors are sanitized and tokens are never
// returned or logged.
func (m *Manager) HandleCallback(ctx context.Context, provider, state, code string) (*CallbackResult, error) {
	return m.handleCallback(ctx, "", provider, state, code, false)
}

// HandleCallbackForSession is the HTTP callback entry point. It additionally
// requires the state record to belong to sessionID, which must be the
// authenticated web session that started the authorization.
func (m *Manager) HandleCallbackForSession(ctx context.Context, sessionID, provider, state, code string) (*CallbackResult, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("%w: signed-in session required", domain.ErrUnauthorized)
	}
	return m.handleCallback(ctx, sessionID, provider, state, code, true)
}

func (m *Manager) handleCallback(ctx context.Context, sessionID, provider, state, code string, requireSession bool) (*CallbackResult, error) {
	if m == nil || m.deps.Store == nil {
		return nil, fmt.Errorf("%w: OAuth manager is unavailable", domain.ErrUnavailable)
	}
	if err := validateProvider(provider); err != nil {
		return nil, err
	}
	if strings.TrimSpace(state) == "" {
		return nil, domain.NewFieldError("state", "OAuth state is missing")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	stateHash := crypto.HashToken(state)
	record, consumeErr := m.deps.Store.OAuthStates().ConsumeOAuthState(ctx, stateHash)
	if consumeErr != nil {
		if errors.Is(consumeErr, domain.ErrNotFound) {
			return nil, fmt.Errorf("%w: invalid or expired OAuth state", domain.ErrInvalid)
		}
		return nil, fmt.Errorf("%w: OAuth state could not be verified", domain.ErrUnavailable)
	}
	if record == nil {
		return nil, fmt.Errorf("%w: invalid or expired OAuth state", domain.ErrInvalid)
	}
	if record.Provider != provider {
		return nil, fmt.Errorf("%w: OAuth state does not match the provider", domain.ErrInvalid)
	}
	if requireSession && record.SessionID != sessionID {
		return nil, fmt.Errorf("%w: OAuth state does not match the signed-in session", domain.ErrInvalid)
	}
	now := m.now()
	if record.ExpiresAt.IsZero() || !now.Before(record.ExpiresAt) {
		return nil, fmt.Errorf("%w: OAuth state has expired", domain.ErrInvalid)
	}
	if strings.TrimSpace(code) == "" {
		return nil, fmt.Errorf("%w: authorization code is missing", domain.ErrInvalid)
	}
	if record.StateHash == "" {
		record.StateHash = stateHash
	}
	if m.deps.Cipher == nil {
		return nil, fmt.Errorf("%w: secret encryption is unavailable", domain.ErrUnavailable)
	}
	verifierBytes, openErr := m.deps.Cipher.Open(record.CodeVerifierEnc, "oauth-state:"+record.StateHash)
	if openErr != nil || len(verifierBytes) == 0 {
		return nil, fmt.Errorf("%w: OAuth state verifier is invalid", domain.ErrInvalid)
	}
	verifier := string(verifierBytes)
	clientID, clientSecret, err := m.clientConfig(provider)
	if err != nil {
		return nil, err
	}

	// Validate a reconnect target before making provider requests so a
	// mismatched mailbox can never be modified or switched silently.
	var existing *domain.Mailbox
	var oldSecret domain.OAuthSecret
	if record.MailboxID != "" {
		mb, getErr := m.deps.Store.Mailboxes().GetMailbox(ctx, record.MailboxID)
		if getErr != nil {
			if errors.Is(getErr, domain.ErrNotFound) {
				return nil, fmt.Errorf("%w: mailbox to reconnect was not found", domain.ErrInvalid)
			}
			return nil, fmt.Errorf("%w: mailbox could not be loaded", domain.ErrUnavailable)
		}
		if mb == nil || string(mb.Provider) != provider {
			return nil, fmt.Errorf("%w: mailbox provider does not match OAuth state", domain.ErrInvalid)
		}
		cred, credErr := m.deps.Store.Mailboxes().GetCredential(ctx, mb.ID)
		if credErr != nil {
			if errors.Is(credErr, domain.ErrNotFound) {
				return nil, fmt.Errorf("%w: mailbox credential was not found", domain.ErrInvalid)
			}
			return nil, fmt.Errorf("%w: mailbox credential could not be loaded", domain.ErrUnavailable)
		}
		if cred == nil || cred.Kind != "oauth" {
			return nil, fmt.Errorf("%w: mailbox credential type does not match provider", domain.ErrInvalid)
		}
		plain, decErr := m.deps.Cipher.Open(cred.Ciphertext, "mailbox-credential:"+mb.ID)
		if decErr != nil {
			return nil, fmt.Errorf("%w: mailbox credential could not be decrypted", domain.ErrInvalid)
		}
		if err := json.Unmarshal(plain, &oldSecret); err != nil {
			return nil, fmt.Errorf("%w: mailbox credential is invalid", domain.ErrInvalid)
		}
		existing = mb
	}

	tokens, err := m.exchangeCode(ctx, provider, clientID, clientSecret, code, record.RedirectURI, verifier)
	if err != nil {
		return nil, err
	}
	ident, err := m.fetchIdentity(ctx, provider, tokens.AccessToken)
	if err != nil {
		return nil, err
	}
	now = m.now()

	refreshToken := tokens.RefreshToken
	if refreshToken == "" && existing != nil {
		refreshToken = oldSecret.RefreshToken
	}
	tokenType := tokens.TokenType
	if tokenType == "" {
		if existing != nil && oldSecret.TokenType != "" {
			tokenType = oldSecret.TokenType
		} else {
			tokenType = "Bearer"
		}
	}
	expiresAt := time.Time{}
	if secs := parseExpiresIn(tokens.ExpiresIn); secs > 0 {
		expiresAt = now.Add(time.Duration(secs) * time.Second)
	}
	scopes := splitScope(tokens.Scope)

	secret := domain.OAuthSecret{
		AccessToken:  tokens.AccessToken,
		RefreshToken: refreshToken,
		TokenType:    tokenType,
		ExpiresAt:    expiresAt,
		Scopes:       scopes,
		AccountID:    ident.AccountID,
		Email:        ident.Email,
	}
	if existing != nil {
		if len(scopes) == 0 && len(oldSecret.Scopes) > 0 {
			secret.Scopes = append([]string(nil), oldSecret.Scopes...)
		}
		matchAccount := existing.ProviderAccountID != "" && ident.AccountID != "" &&
			existing.ProviderAccountID == ident.AccountID
		matchEmail := existing.Email != "" && ident.Email != "" &&
			strings.EqualFold(existing.Email, ident.Email)
		if !matchAccount && !matchEmail {
			return nil, fmt.Errorf("%w: provider account does not match the mailbox being reconnected", domain.ErrInvalid)
		}

		sealed, sealErr := sealOAuthSecret(m.deps.Cipher, existing.ID, secret)
		if sealErr != nil {
			return nil, fmt.Errorf("%w: mailbox credential could not be protected", domain.ErrUnavailable)
		}
		if putErr := m.deps.Store.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
			MailboxID:  existing.ID,
			Kind:       "oauth",
			Ciphertext: sealed,
			UpdatedAt:  now,
		}); putErr != nil {
			return nil, fmt.Errorf("%w: mailbox credential could not be stored", domain.ErrUnavailable)
		}
		updated := *existing
		updated.Email = ident.Email
		updated.ProviderAccountID = ident.AccountID
		if updated.DisplayName == "" {
			updated.DisplayName = ident.Email
		}
		updated.State = domain.MailboxActive
		updated.StatusMessage = ""
		updated.LastError = ""
		updated.UpdatedAt = now
		if updErr := m.deps.Store.Mailboxes().UpdateMailbox(ctx, &updated); updErr != nil {
			return nil, fmt.Errorf("%w: mailbox could not be updated", domain.ErrUnavailable)
		}
		return &CallbackResult{
			MailboxID:   updated.ID,
			Email:       ident.Email,
			Reconnected: true,
			Mailbox:     &updated,
		}, nil
	}

	mailboxes, listErr := m.deps.Store.Mailboxes().ListMailboxes(ctx)
	if listErr != nil {
		return nil, fmt.Errorf("%w: mailboxes could not be loaded", domain.ErrUnavailable)
	}
	nextSort := 0
	for i := range mailboxes {
		if mailboxes[i].SortOrder >= nextSort {
			nextSort = mailboxes[i].SortOrder + 1
		}
	}
	name := "Gmail"
	if provider == ProviderGraph {
		name = "Outlook"
	}
	mailbox := &domain.Mailbox{
		ID:                domain.NewID("mb"),
		Name:              name,
		Provider:          domain.ProviderKind(provider),
		Email:             ident.Email,
		ProviderAccountID: ident.AccountID,
		DisplayName:       ident.Email,
		SortOrder:         nextSort,
		Config:            domain.ProviderConfig{SentPolicy: "provider"},
		State:             domain.MailboxActive,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	sealed, sealErr := sealOAuthSecret(m.deps.Cipher, mailbox.ID, secret)
	if sealErr != nil {
		return nil, fmt.Errorf("%w: mailbox credential could not be protected", domain.ErrUnavailable)
	}
	if createErr := m.deps.Store.Mailboxes().CreateMailbox(ctx, mailbox); createErr != nil {
		return nil, fmt.Errorf("%w: mailbox could not be saved", domain.ErrUnavailable)
	}
	cred := &domain.MailboxCredential{
		MailboxID:  mailbox.ID,
		Kind:       "oauth",
		Ciphertext: sealed,
		UpdatedAt:  now,
	}
	if putErr := m.deps.Store.Mailboxes().PutCredential(ctx, cred); putErr != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = m.deps.Store.Mailboxes().DeleteMailbox(cleanupCtx, mailbox.ID)
		cancel()
		return nil, fmt.Errorf("%w: mailbox credential could not be stored", domain.ErrUnavailable)
	}
	return &CallbackResult{
		MailboxID:   mailbox.ID,
		Email:       ident.Email,
		Reconnected: false,
		Mailbox:     mailbox,
	}, nil
}

func sealOAuthSecret(c *crypto.Cipher, mailboxID string, secret domain.OAuthSecret) (string, error) {
	raw, err := json.Marshal(secret)
	if err != nil {
		return "", err
	}
	return c.Seal(raw, "mailbox-credential:"+mailboxID)
}

func splitScope(scope string) []string {
	fields := strings.Fields(scope)
	if len(fields) == 0 {
		return nil
	}
	out := make([]string, 0, len(fields))
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		if seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

func parseExpiresIn(raw json.RawMessage) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	s = strings.Trim(s, `"`)
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	if n > 366*24*3600 {
		n = 366 * 24 * 3600
	}
	return n
}

func (m *Manager) exchangeCode(ctx context.Context, provider, clientID, clientSecret, code, redirectURI, verifier string) (*tokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("code_verifier", verifier)
	status, body, err := m.doForm(ctx, m.tokenURL(provider), form, "")
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		code := oauthErrorCode(body)
		switch {
		case status == http.StatusTooManyRequests:
			return nil, fmt.Errorf("%w: token endpoint rate limited", domain.ErrRateLimited)
		case status == http.StatusServiceUnavailable || status >= 500:
			return nil, fmt.Errorf("%w: token endpoint failed (HTTP %d)", domain.ErrUnavailable, status)
		case code == "invalid_grant" || status == http.StatusBadRequest || status == http.StatusUnauthorized:
			if code != "" {
				return nil, fmt.Errorf("%w: provider rejected authorization (%s)", domain.ErrInvalid, code)
			}
			return nil, fmt.Errorf("%w: provider rejected authorization", domain.ErrInvalid)
		default:
			if code != "" {
				return nil, fmt.Errorf("%w: token exchange failed (%s)", domain.ErrUnavailable, code)
			}
			return nil, fmt.Errorf("%w: token exchange failed (HTTP %d)", domain.ErrUnavailable, status)
		}
	}
	var tok tokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("%w: token response was not valid JSON", domain.ErrUnavailable)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, fmt.Errorf("%w: token response missing access token", domain.ErrUnavailable)
	}
	return &tok, nil
}

func (m *Manager) fetchIdentity(ctx context.Context, provider, accessToken string) (identity, error) {
	var endpoint string
	switch provider {
	case ProviderGmail:
		endpoint = m.apiBase(provider) + "/users/me/profile"
	case ProviderGraph:
		endpoint = m.apiBase(provider) + "/me?$select=id,mail,userPrincipalName"
	}
	status, body, err := m.doGET(ctx, endpoint, accessToken)
	if err != nil {
		return identity{}, err
	}
	if status < 200 || status >= 300 {
		return identity{}, fmt.Errorf("%w: provider identity request failed (HTTP %d)", domain.ErrUnavailable, status)
	}
	switch provider {
	case ProviderGmail:
		var p struct {
			EmailAddress string `json:"emailAddress"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			return identity{}, fmt.Errorf("%w: provider identity response was invalid", domain.ErrUnavailable)
		}
		email, normErr := domain.NormalizeEmail(p.EmailAddress)
		if normErr != nil {
			return identity{}, fmt.Errorf("%w: provider did not return a valid account email", domain.ErrUnavailable)
		}
		return identity{AccountID: email, Email: email}, nil
	case ProviderGraph:
		var p struct {
			ID                string `json:"id"`
			Mail              string `json:"mail"`
			UserPrincipalName string `json:"userPrincipalName"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			return identity{}, fmt.Errorf("%w: provider identity response was invalid", domain.ErrUnavailable)
		}
		accountID := strings.TrimSpace(p.ID)
		if accountID == "" {
			return identity{}, fmt.Errorf("%w: provider identity response missing account id", domain.ErrUnavailable)
		}
		emailRaw := strings.TrimSpace(p.Mail)
		if emailRaw == "" {
			emailRaw = strings.TrimSpace(p.UserPrincipalName)
		}
		email, normErr := domain.NormalizeEmail(emailRaw)
		if normErr != nil {
			return identity{}, fmt.Errorf("%w: provider did not return a valid account email", domain.ErrUnavailable)
		}
		return identity{AccountID: accountID, Email: email}, nil
	}
	return identity{}, fmt.Errorf("%w: unsupported provider", domain.ErrInvalid)
}

func (m *Manager) doGET(ctx context.Context, endpoint, accessToken string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: invalid provider endpoint", domain.ErrUnavailable)
	}
	req.Header.Set("Accept", "application/json")
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	return m.doRequest(req)
}

func (m *Manager) doForm(ctx context.Context, endpoint string, form url.Values, bearer string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: invalid token endpoint", domain.ErrUnavailable)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return m.doRequest(req)
}

func (m *Manager) doRequest(req *http.Request) (int, []byte, error) {
	client := m.httpClient()
	resp, err := client.Do(req)
	if err != nil {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return 0, nil, ctxErr
		}
		return 0, nil, fmt.Errorf("%w: provider request failed", domain.ErrUnavailable)
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if readErr != nil {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return resp.StatusCode, nil, ctxErr
		}
		return resp.StatusCode, nil, fmt.Errorf("%w: provider response could not be read", domain.ErrUnavailable)
	}
	if len(body) > maxResponseBytes {
		return resp.StatusCode, nil, fmt.Errorf("%w: provider response was too large", domain.ErrUnavailable)
	}
	return resp.StatusCode, bytes.Clone(body), nil
}

// oauthErrorCode extracts and sanitizes only the short machine-readable OAuth
// error code. Descriptions are never surfaced.
func oauthErrorCode(body []byte) string {
	var env struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &env) != nil {
		return ""
	}
	return sanitizeCode(env.Error)
}

func sanitizeCode(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
		if b.Len() >= 64 {
			break
		}
	}
	return b.String()
}

// SanitizeText strips control characters and truncates provider text for
// safe, non-secret error context.
func SanitizeText(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			space = b.Len() > 0
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
		if b.Len() >= 160 {
			break
		}
	}
	return b.String()
}
