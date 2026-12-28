// Package factory constructs mail provider adapters for a mailbox after
// decrypting its stored credential. OAuth access tokens are refreshed
// single-flight per mailbox and persisted immediately.
package factory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/mail/gmail"
	"mail/internal/mail/graph"
	"mail/internal/mail/imap"
	"mail/internal/mail/oauth"
	"mail/internal/mailauth"
	"mail/internal/outbound"
)

const (
	defaultTimeout = 20 * time.Second
	defaultSkew    = 60 * time.Second
	maxTokenBody   = 1 << 20
	reauthMessage  = "reauthorization required"
)

// ErrReauthorizationRequired indicates that the stored refresh token was
// rejected and the mailbox needs a fresh OAuth authorization.
var ErrReauthorizationRequired = oauth.ErrReauthorizationRequired

// Deps configures a Factory. The base URL and HTTP client fields are optional
// test overrides; zero values use the production endpoints and outbound
// policy clients.
type Deps struct {
	Store     domain.Store
	Cipher    *crypto.Cipher
	Bootstrap *bootstrap.Store
	Policy    *outbound.Policy
	Timeout   time.Duration

	GmailBaseURL string
	GraphBaseURL string
	OAuthBaseURL string
	// GmailTokenURL and GraphTokenURL override OAuthBaseURL with an exact
	// token endpoint URL when set.
	GmailTokenURL string
	GraphTokenURL string

	HTTPClient       *http.Client
	TokenHTTPClient  *http.Client
	Now              func() time.Time
	TokenRefreshSkew time.Duration
}

// Factory constructs provider adapters. It is safe for concurrent use.
type Factory struct {
	deps Deps

	locksMu      sync.Mutex
	mailboxLocks map[string]*sync.Mutex

	tokenMu      sync.Mutex
	tokenCache   map[string]accessTokenCacheEntry
	forceRefresh map[string]bool
	refreshing   map[string]bool

	httpMu      sync.Mutex
	httpClients map[string]*http.Client

	quotaMu     sync.Mutex
	gmailQuotas map[string]*gmail.QuotaLimiter

	authFailures mailauth.Marker
}

// accessTokenCacheMaxAge bounds how long a cached access token can outlive an
// out-of-band credential change on stores that cannot expose credential
// metadata, or that bypassed InvalidateToken. Re-reading the stored credential
// once per window still removes the per-call decrypt cost while keeping
// revocation latency bounded.
const accessTokenCacheMaxAge = 5 * time.Minute

type credentialVersion struct {
	kind      string
	updatedAt time.Time
}

func (v credentialVersion) equal(other credentialVersion) bool {
	return v.kind == other.kind && v.updatedAt.Equal(other.updatedAt)
}

// credentialMetaReader is the optional store capability used to validate a
// cached token against the persisted credential revision without reading or
// decrypting ciphertext.
type credentialMetaReader interface {
	CredentialMeta(ctx context.Context, mailboxID string) (kind string, updatedAt time.Time, err error)
}

// accessTokenCacheEntry retains only a reusable access token and the metadata
// needed to decide whether it still belongs to the current mailbox and OAuth
// client configuration. Refresh tokens and mailbox credentials are never kept
// in memory by the cache.
type accessTokenCacheEntry struct {
	provider          string
	configFingerprint [sha256.Size]byte
	accessToken       string
	expiresAt         time.Time
	credential        credentialVersion
	mailboxUpdatedAt  time.Time
	cachedAt          time.Time
}

// New constructs a Factory with the given dependencies.
func New(deps Deps) *Factory {
	return &Factory{
		deps:         deps,
		mailboxLocks: make(map[string]*sync.Mutex),
		tokenCache:   make(map[string]accessTokenCacheEntry),
		forceRefresh: make(map[string]bool),
		refreshing:   make(map[string]bool),
		gmailQuotas:  make(map[string]*gmail.QuotaLimiter),
	}
}

func (f *Factory) now() time.Time {
	if f != nil && f.deps.Now != nil {
		return f.deps.Now()
	}
	return time.Now()
}

func (f *Factory) skew() time.Duration {
	if f != nil && f.deps.TokenRefreshSkew > 0 {
		return f.deps.TokenRefreshSkew
	}
	return defaultSkew
}

func (f *Factory) timeout() time.Duration {
	if f != nil && f.deps.Timeout > 0 {
		return f.deps.Timeout
	}
	return defaultTimeout
}

func (f *Factory) mailboxLock(mailboxID string) *sync.Mutex {
	f.locksMu.Lock()
	defer f.locksMu.Unlock()
	if f.mailboxLocks == nil {
		f.mailboxLocks = make(map[string]*sync.Mutex)
	}
	lock := f.mailboxLocks[mailboxID]
	if lock == nil {
		lock = &sync.Mutex{}
		f.mailboxLocks[mailboxID] = lock
	}
	return lock
}

// InvalidateToken forces the next token lookup for mailboxID to refresh the
// access token even if its recorded expiry has not been reached.
func (f *Factory) InvalidateToken(mailboxID string) {
	if f == nil || mailboxID == "" {
		return
	}
	f.requireFreshAccessToken(mailboxID)
}

func (f *Factory) requireFreshAccessToken(mailboxID string) {
	f.tokenMu.Lock()
	defer f.tokenMu.Unlock()
	if f.forceRefresh == nil {
		f.forceRefresh = make(map[string]bool)
	}
	f.forceRefresh[mailboxID] = true
	delete(f.tokenCache, mailboxID)
}

// invalidateRejectedToken evicts a cached access token rejected by a provider
// 401. A response for a token that was already superseded is ignored so a
// late 401 cannot discard a fresher token, and concurrent 401s for the token
// currently being refreshed do not schedule an extra refresh.
func (f *Factory) invalidateRejectedToken(mailboxID, usedToken string) {
	if f == nil || mailboxID == "" || usedToken == "" {
		return
	}
	f.tokenMu.Lock()
	defer f.tokenMu.Unlock()
	if entry, ok := f.tokenCache[mailboxID]; ok {
		if entry.accessToken != usedToken {
			return
		}
		delete(f.tokenCache, mailboxID)
		f.setForceRefreshLocked(mailboxID)
		return
	}
	if f.refreshing[mailboxID] {
		return
	}
	f.setForceRefreshLocked(mailboxID)
}

func (f *Factory) setForceRefreshLocked(mailboxID string) {
	if f.forceRefresh == nil {
		f.forceRefresh = make(map[string]bool)
	}
	f.forceRefresh[mailboxID] = true
	delete(f.tokenCache, mailboxID)
}

func (f *Factory) beginRefresh(mailboxID string) {
	f.tokenMu.Lock()
	defer f.tokenMu.Unlock()
	if f.refreshing == nil {
		f.refreshing = make(map[string]bool)
	}
	f.refreshing[mailboxID] = true
	delete(f.tokenCache, mailboxID)
}

func (f *Factory) endRefresh(mailboxID string, ok bool) {
	f.tokenMu.Lock()
	defer f.tokenMu.Unlock()
	delete(f.refreshing, mailboxID)
	if !ok {
		f.setForceRefreshLocked(mailboxID)
	}
}

func (f *Factory) takeForceRefresh(mailboxID string) bool {
	f.tokenMu.Lock()
	defer f.tokenMu.Unlock()
	if f.forceRefresh[mailboxID] {
		delete(f.forceRefresh, mailboxID)
		return true
	}
	return false
}

func (f *Factory) cachedCredentialVersion(ctx context.Context, mailboxID string) (credentialVersion, bool, error) {
	reader, ok := f.deps.Store.(credentialMetaReader)
	if !ok {
		return credentialVersion{}, false, nil
	}
	kind, updatedAt, err := reader.CredentialMeta(ctx, mailboxID)
	if err != nil {
		return credentialVersion{}, true, err
	}
	return credentialVersion{kind: kind, updatedAt: updatedAt.UTC()}, true, nil
}

func (f *Factory) cachedToken(
	ctx context.Context,
	mailboxID, provider string,
	mailboxUpdatedAt time.Time,
	configFingerprint [sha256.Size]byte,
) (string, bool) {
	version, versioned, err := f.cachedCredentialVersion(ctx, mailboxID)
	if versioned {
		if err != nil {
			return "", false
		}
		return f.cachedAccessToken(mailboxID, provider, version, true, mailboxUpdatedAt, configFingerprint, f.now())
	}
	return f.cachedAccessToken(mailboxID, provider, credentialVersion{}, false, mailboxUpdatedAt, configFingerprint, f.now())
}

func (f *Factory) cachedAccessToken(
	mailboxID, provider string,
	credential credentialVersion,
	versioned bool,
	mailboxUpdatedAt time.Time,
	configFingerprint [sha256.Size]byte,
	now time.Time,
) (string, bool) {
	f.tokenMu.Lock()
	defer f.tokenMu.Unlock()
	if f.forceRefresh[mailboxID] {
		delete(f.tokenCache, mailboxID)
		return "", false
	}
	entry, ok := f.tokenCache[mailboxID]
	if !ok {
		return "", false
	}
	var zeroFingerprint [sha256.Size]byte
	credentialMismatch := versioned && !entry.credential.equal(credential)
	zeroVersionFallback := versioned && credential.updatedAt.IsZero() &&
		!mailboxUpdatedAt.IsZero() && !entry.mailboxUpdatedAt.Equal(mailboxUpdatedAt)
	if entry.provider != provider || entry.accessToken == "" ||
		credentialMismatch || zeroVersionFallback ||
		(!versioned && !mailboxUpdatedAt.IsZero() && !entry.mailboxUpdatedAt.Equal(mailboxUpdatedAt)) ||
		(configFingerprint != zeroFingerprint && entry.configFingerprint != configFingerprint) {
		delete(f.tokenCache, mailboxID)
		return "", false
	}
	if !entry.expiresAt.IsZero() && !now.Add(f.skew()).Before(entry.expiresAt) {
		delete(f.tokenCache, mailboxID)
		return "", false
	}
	if !entry.cachedAt.IsZero() && now.Sub(entry.cachedAt) >= accessTokenCacheMaxAge {
		delete(f.tokenCache, mailboxID)
		return "", false
	}
	return entry.accessToken, true
}

func (f *Factory) rememberAccessToken(
	mailboxID, provider, accessToken string,
	expiresAt time.Time,
	credential credentialVersion,
	mailboxUpdatedAt time.Time,
	configFingerprint [sha256.Size]byte,
) {
	if f == nil || accessToken == "" {
		return
	}
	f.tokenMu.Lock()
	defer f.tokenMu.Unlock()
	if f.forceRefresh[mailboxID] {
		delete(f.tokenCache, mailboxID)
		return
	}
	if f.tokenCache == nil {
		f.tokenCache = make(map[string]accessTokenCacheEntry)
	}
	f.tokenCache[mailboxID] = accessTokenCacheEntry{
		provider:          provider,
		configFingerprint: configFingerprint,
		accessToken:       accessToken,
		expiresAt:         expiresAt,
		credential:        credential,
		mailboxUpdatedAt:  mailboxUpdatedAt,
		cachedAt:          f.now(),
	}
}

func (f *Factory) forgetAccessToken(mailboxID string) {
	f.tokenMu.Lock()
	delete(f.tokenCache, mailboxID)
	f.tokenMu.Unlock()
}

// ForMailbox decrypts the mailbox credential and returns its provider adapter.
// It never logs secrets.
func (f *Factory) ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	if f == nil || f.deps.Store == nil {
		return nil, fmt.Errorf("%w: provider factory is unavailable", domain.ErrUnavailable)
	}
	if mb == nil || strings.TrimSpace(mb.ID) == "" {
		return nil, fmt.Errorf("%w: mailbox is required", domain.ErrInvalid)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if f.deps.Cipher == nil {
		return nil, fmt.Errorf("%w: secret encryption is unavailable", domain.ErrUnavailable)
	}
	switch mb.Provider {
	case domain.ProviderIMAP:
		return f.imapProvider(ctx, mb)
	case domain.ProviderGmail, domain.ProviderGraph:
		return f.oauthProvider(ctx, mb)
	default:
		return nil, fmt.Errorf("%w: unsupported mailbox provider", domain.ErrUnsupported)
	}
}

func (f *Factory) imapProvider(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	cred, err := f.deps.Store.Mailboxes().GetCredential(ctx, mb.ID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("%w: mailbox credential not found", domain.ErrNotFound)
		}
		return nil, fmt.Errorf("%w: mailbox credential could not be loaded", domain.ErrUnavailable)
	}
	if cred == nil || cred.Kind != "imap_smtp" {
		return nil, fmt.Errorf("%w: mailbox credential type does not match provider", domain.ErrInvalid)
	}
	plain, openErr := f.deps.Cipher.Open(cred.Ciphertext, "mailbox-credential:"+mb.ID)
	if openErr != nil {
		return nil, fmt.Errorf("%w: mailbox credential could not be decrypted", domain.ErrInvalid)
	}
	var secrets domain.IMAPSMTPSecret
	if err := json.Unmarshal(plain, &secrets); err != nil {
		return nil, fmt.Errorf("%w: mailbox credential is invalid", domain.ErrInvalid)
	}
	prov, err := imap.New(imap.Config{
		MailboxID: mb.ID,
		Email:     mb.Email,
		Config:    mb.Config,
		Secrets:   secrets,
		Policy:    f.deps.Policy,
		Timeout:   f.deps.Timeout,
	})
	if err != nil {
		return nil, err
	}
	return prov, nil
}

func (f *Factory) oauthProvider(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	provider := string(mb.Provider)
	if provider != oauth.ProviderGmail && provider != oauth.ProviderGraph {
		return nil, fmt.Errorf("%w: unsupported OAuth provider", domain.ErrUnsupported)
	}
	clientID, clientSecret, err := f.clientConfig(provider)
	if err != nil {
		return nil, err
	}
	configFingerprint := oauthClientConfigFingerprint(clientID, clientSecret)
	mailboxUpdatedAt := mb.UpdatedAt
	if _, err := f.ensureFreshTokenState(ctx, mb.ID, provider, mailboxUpdatedAt, configFingerprint); err != nil {
		return nil, err
	}
	tokenSource := func(tctx context.Context) (string, error) {
		return f.ensureFreshTokenState(tctx, mb.ID, provider, mailboxUpdatedAt, configFingerprint)
	}
	client := f.mailboxAPIHTTPClient(mb.ID, provider)
	switch mb.Provider {
	case domain.ProviderGmail:
		cfg := gmail.Config{
			MailboxID:   mb.ID,
			Email:       mb.Email,
			BaseURL:     f.deps.GmailBaseURL,
			HTTPClient:  client,
			TokenSource: tokenSource,
			Now:         f.deps.Now,
			Quota:       f.gmailQuota(mb.ID),
		}
		return gmail.New(cfg), nil
	case domain.ProviderGraph:
		cfg := graph.Config{
			MailboxID:   mb.ID,
			Email:       mb.Email,
			BaseURL:     f.deps.GraphBaseURL,
			HTTPClient:  client,
			TokenSource: tokenSource,
			Now:         f.deps.Now,
		}
		return graph.New(cfg), nil
	}
	return nil, fmt.Errorf("%w: unsupported OAuth provider", domain.ErrUnsupported)
}

func oauthClientConfigFingerprint(clientID, clientSecret string) [sha256.Size]byte {
	return sha256.Sum256([]byte(clientID + "\x00" + clientSecret))
}

// gmailQuota returns the one REST quota limiter shared by every Gmail provider
// for this mailbox, so sync, archive enumeration and body prefetch all draw
// from the same per-user allowance.
func (f *Factory) gmailQuota(mailboxID string) *gmail.QuotaLimiter {
	f.quotaMu.Lock()
	defer f.quotaMu.Unlock()
	if f.gmailQuotas == nil {
		f.gmailQuotas = make(map[string]*gmail.QuotaLimiter)
	}
	limiter := f.gmailQuotas[mailboxID]
	if limiter == nil {
		limiter = gmail.NewDefaultQuotaLimiter()
		f.gmailQuotas[mailboxID] = limiter
	}
	return limiter
}

func (f *Factory) apiHTTPClient(provider string) *http.Client {
	if f.deps.HTTPClient != nil {
		return f.deps.HTTPClient
	}
	return f.cachedHTTPClient("api:"+provider, func() *http.Client {
		if f.deps.Policy != nil {
			return f.deps.Policy.HTTPClient(provider, f.timeout())
		}
		return &http.Client{Timeout: f.timeout()}
	})
}

type mailboxAuthTransport struct {
	base           http.RoundTripper
	mailboxID      string
	onUnauthorized func(mailboxID, token string)
}

func (t *mailboxAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err == nil && resp != nil && resp.StatusCode == http.StatusUnauthorized && t.onUnauthorized != nil {
		if token := bearerToken(req.Header.Get("Authorization")); token != "" {
			t.onUnauthorized(t.mailboxID, token)
		}
	}
	return resp, err
}

func (t *mailboxAuthTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func bearerToken(header string) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// mailboxAPIHTTPClient wraps the shared provider API client with a per-mailbox
// transport observer. The wrapper delegates to the same underlying transport,
// timeout and redirect policy, so connection reuse and test clients keep their
// existing semantics, while a provider 401 evicts only the rejected token.
func (f *Factory) mailboxAPIHTTPClient(mailboxID, provider string) *http.Client {
	base := f.apiHTTPClient(provider)
	if base == nil {
		return nil
	}
	wrapped := *base
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	wrapped.Transport = &mailboxAuthTransport{
		base:           transport,
		mailboxID:      mailboxID,
		onUnauthorized: f.invalidateRejectedToken,
	}
	return &wrapped
}

func (f *Factory) tokenHTTPClient() *http.Client {
	if f.deps.TokenHTTPClient != nil {
		return f.deps.TokenHTTPClient
	}
	if f.deps.HTTPClient != nil {
		return f.deps.HTTPClient
	}
	return f.cachedHTTPClient("oauth", func() *http.Client {
		if f.deps.Policy != nil {
			return f.deps.Policy.HTTPClient("oauth", f.timeout())
		}
		return &http.Client{Timeout: f.timeout()}
	})
}

// cachedHTTPClient keeps one transport per logical service so provider
// adapters reuse keep-alive connections instead of paying a TLS handshake per
// request or per message. The owner constructs a fresh Factory when outbound
// settings change, so the cache lifetime matches the settings snapshot.
func (f *Factory) cachedHTTPClient(key string, build func() *http.Client) *http.Client {
	f.httpMu.Lock()
	defer f.httpMu.Unlock()
	if f.httpClients == nil {
		f.httpClients = make(map[string]*http.Client)
	}
	if client, ok := f.httpClients[key]; ok {
		return client
	}
	client := build()
	f.httpClients[key] = client
	return client
}

func (f *Factory) clientConfig(provider string) (clientID, clientSecret string, err error) {
	field := "oauth." + provider
	if f.deps.Bootstrap == nil {
		return "", "", domain.NewFieldError(field, "OAuth client configuration is unavailable")
	}
	profile, loadErr := f.deps.Bootstrap.Load()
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
	plain, openErr := f.deps.Cipher.Open(cfg.ClientSecretCipher, "profile:oauth-client-secret:"+provider)
	if openErr != nil || len(plain) == 0 {
		return "", "", domain.NewFieldError(field+".clientSecret", "OAuth client secret could not be decrypted")
	}
	return cfg.ClientID, string(plain), nil
}

func (f *Factory) tokenEndpoint(provider string) string {
	var explicit, defaultURL string
	switch provider {
	case oauth.ProviderGmail:
		explicit = f.deps.GmailTokenURL
		defaultURL = "https://oauth2.googleapis.com/token"
	case oauth.ProviderGraph:
		explicit = f.deps.GraphTokenURL
		defaultURL = "https://login.microsoftonline.com/common/oauth2/v2.0/token"
	}
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit)
	}
	base := strings.TrimRight(strings.TrimSpace(f.deps.OAuthBaseURL), "/")
	if base == "" {
		return defaultURL
	}
	if strings.HasSuffix(base, "/token") {
		return base
	}
	return base + "/token"
}

func (f *Factory) loadOAuthCredential(ctx context.Context, mailboxID, provider string) (*domain.Mailbox, domain.OAuthSecret, credentialVersion, error) {
	mb, err := f.deps.Store.Mailboxes().GetMailbox(ctx, mailboxID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, domain.OAuthSecret{}, credentialVersion{}, fmt.Errorf("%w: mailbox not found", domain.ErrNotFound)
		}
		return nil, domain.OAuthSecret{}, credentialVersion{}, fmt.Errorf("%w: mailbox could not be loaded", domain.ErrUnavailable)
	}
	if mb == nil || string(mb.Provider) != provider {
		return nil, domain.OAuthSecret{}, credentialVersion{}, fmt.Errorf("%w: mailbox provider does not match credential", domain.ErrInvalid)
	}
	cred, err := f.deps.Store.Mailboxes().GetCredential(ctx, mailboxID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, domain.OAuthSecret{}, credentialVersion{}, fmt.Errorf("%w: mailbox credential not found", domain.ErrNotFound)
		}
		return nil, domain.OAuthSecret{}, credentialVersion{}, fmt.Errorf("%w: mailbox credential could not be loaded", domain.ErrUnavailable)
	}
	if cred == nil || cred.Kind != "oauth" {
		return nil, domain.OAuthSecret{}, credentialVersion{}, fmt.Errorf("%w: mailbox credential type does not match provider", domain.ErrInvalid)
	}
	plain, openErr := f.deps.Cipher.Open(cred.Ciphertext, "mailbox-credential:"+mailboxID)
	if openErr != nil {
		return nil, domain.OAuthSecret{}, credentialVersion{}, fmt.Errorf("%w: mailbox credential could not be decrypted", domain.ErrInvalid)
	}
	var secret domain.OAuthSecret
	if err := json.Unmarshal(plain, &secret); err != nil {
		return nil, domain.OAuthSecret{}, credentialVersion{}, fmt.Errorf("%w: mailbox credential is invalid", domain.ErrInvalid)
	}
	if secret.Email != "" && mb.Email != "" && !strings.EqualFold(secret.Email, mb.Email) {
		return nil, domain.OAuthSecret{}, credentialVersion{}, fmt.Errorf("%w: mailbox credential does not match the mailbox", domain.ErrInvalid)
	}
	if secret.AccountID != "" && mb.ProviderAccountID != "" && secret.AccountID != mb.ProviderAccountID {
		return nil, domain.OAuthSecret{}, credentialVersion{}, fmt.Errorf("%w: mailbox credential does not match the mailbox", domain.ErrInvalid)
	}
	return mb, secret, credentialVersion{kind: cred.Kind, updatedAt: cred.UpdatedAt.UTC()}, nil
}

// ensureFreshToken serializes token refresh per mailbox, persists rotated
// tokens immediately and marks the mailbox needs_reauth on invalid_grant.
func (f *Factory) ensureFreshToken(ctx context.Context, mailboxID, provider string) (string, error) {
	return f.ensureFreshTokenState(ctx, mailboxID, provider, time.Time{}, [sha256.Size]byte{})
}

func (f *Factory) ensureFreshTokenState(
	ctx context.Context,
	mailboxID, provider string,
	mailboxUpdatedAt time.Time,
	configFingerprint [sha256.Size]byte,
) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if token, ok := f.cachedToken(ctx, mailboxID, provider, mailboxUpdatedAt, configFingerprint); ok {
		return token, nil
	}
	lock := f.mailboxLock(mailboxID)
	lock.Lock()
	defer lock.Unlock()

	if token, ok := f.cachedToken(ctx, mailboxID, provider, mailboxUpdatedAt, configFingerprint); ok {
		return token, nil
	}
	mb, secret, credential, err := f.loadOAuthCredential(ctx, mailboxID, provider)
	if err != nil {
		return "", err
	}
	now := f.now()
	force := f.takeForceRefresh(mailboxID)
	fresh := secret.AccessToken != "" && !force &&
		(secret.ExpiresAt.IsZero() || now.Add(f.skew()).Before(secret.ExpiresAt))
	if fresh {
		f.rememberAccessToken(mailboxID, provider, secret.AccessToken, secret.ExpiresAt, credential, mailboxUpdatedAt, configFingerprint)
		return secret.AccessToken, nil
	}
	f.beginRefresh(mailboxID)
	refreshOK := false
	defer func() {
		// Never fall back to the previous access token after a failed
		// refresh; endRefresh keeps the mailbox marked for a fresh attempt.
		f.endRefresh(mailboxID, refreshOK)
	}()
	if strings.TrimSpace(secret.RefreshToken) == "" {
		f.markNeedsReauth(ctx, mailboxID)
		return "", oauth.ErrReauthorizationRequired
	}
	clientID, clientSecret, err := f.clientConfig(provider)
	if err != nil {
		return "", err
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", secret.RefreshToken)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)

	req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, f.tokenEndpoint(provider), strings.NewReader(form.Encode()))
	if reqErr != nil {
		return "", fmt.Errorf("%w: OAuth token endpoint is invalid", domain.ErrUnavailable)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, doErr := f.tokenHTTPClient().Do(req)
	if doErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		var ne interface{ Timeout() bool }
		if errors.As(doErr, &ne) && ne.Timeout() {
			return "", fmt.Errorf("%w: token refresh timed out", context.DeadlineExceeded)
		}
		return "", fmt.Errorf("%w: token refresh request failed", domain.ErrUnavailable)
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTokenBody+1))
	if readErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", fmt.Errorf("%w: token refresh response could not be read", domain.ErrUnavailable)
	}
	if len(body) > maxTokenBody {
		return "", fmt.Errorf("%w: token refresh response was too large", domain.ErrUnavailable)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := oauthErrorCode(body)
		switch {
		case resp.StatusCode == http.StatusUnauthorized || code == "invalid_grant":
			f.markNeedsReauth(ctx, mailboxID)
			return "", oauth.ErrReauthorizationRequired
		case resp.StatusCode == http.StatusTooManyRequests:
			return "", fmt.Errorf("%w: token endpoint rate limited", domain.ErrRateLimited)
		case resp.StatusCode >= 500:
			return "", fmt.Errorf("%w: token endpoint unavailable", domain.ErrUnavailable)
		default:
			if code != "" {
				return "", fmt.Errorf("%w: token refresh rejected (%s)", domain.ErrInvalid, code)
			}
			return "", fmt.Errorf("%w: token refresh rejected (HTTP %d)", domain.ErrInvalid, resp.StatusCode)
		}
	}
	var tok struct {
		AccessToken  string          `json:"access_token"`
		RefreshToken string          `json:"refresh_token"`
		TokenType    string          `json:"token_type"`
		ExpiresIn    json.RawMessage `json:"expires_in"`
		Scope        string          `json:"scope"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return "", fmt.Errorf("%w: token response was not valid JSON", domain.ErrUnavailable)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return "", fmt.Errorf("%w: token response missing access token", domain.ErrUnavailable)
	}
	updated := secret
	updated.AccessToken = tok.AccessToken
	if tok.RefreshToken != "" {
		updated.RefreshToken = tok.RefreshToken
	}
	if strings.TrimSpace(tok.TokenType) != "" {
		updated.TokenType = tok.TokenType
	} else if updated.TokenType == "" {
		updated.TokenType = "Bearer"
	}
	if secs := parseExpiresIn(tok.ExpiresIn); secs > 0 {
		updated.ExpiresAt = f.now().Add(time.Duration(secs) * time.Second)
	} else {
		updated.ExpiresAt = time.Time{}
	}
	if fields := strings.Fields(tok.Scope); len(fields) > 0 {
		updated.Scopes = fields
	}
	if updated.AccountID == "" {
		updated.AccountID = mb.ProviderAccountID
	}
	if updated.Email == "" {
		updated.Email = mb.Email
	}
	raw, err := json.Marshal(updated)
	if err != nil {
		return "", fmt.Errorf("%w: rotated credential could not be encoded", domain.ErrUnavailable)
	}
	sealed, err := f.deps.Cipher.Seal(raw, "mailbox-credential:"+mailboxID)
	if err != nil {
		return "", fmt.Errorf("%w: rotated credential could not be protected", domain.ErrUnavailable)
	}
	writtenAt := f.now().UTC().Truncate(time.Millisecond)
	putErr := f.deps.Store.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID:  mailboxID,
		Kind:       "oauth",
		Ciphertext: sealed,
		UpdatedAt:  writtenAt,
	})
	if putErr != nil {
		return "", fmt.Errorf("%w: rotated credential could not be stored", domain.ErrUnavailable)
	}
	rotated := credentialVersion{kind: "oauth", updatedAt: writtenAt}
	f.rememberAccessToken(mailboxID, provider, updated.AccessToken, updated.ExpiresAt, rotated, mailboxUpdatedAt, configFingerprint)
	refreshOK = true
	return updated.AccessToken, nil
}

// SetAuthFailures installs the shared authorization-failure marker. It is
// configured once during service assembly before any provider calls run.
func (f *Factory) SetAuthFailures(m mailauth.Marker) {
	f.locksMu.Lock()
	f.authFailures = m
	f.locksMu.Unlock()
}

func (f *Factory) authFailureMarker() mailauth.Marker {
	f.locksMu.Lock()
	defer f.locksMu.Unlock()
	return f.authFailures
}

func (f *Factory) markNeedsReauth(ctx context.Context, mailboxID string) {
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if marker := f.authFailureMarker(); marker != nil {
		_, _ = marker.MarkNeedsReauth(uctx, mailboxID, f.now())
		return
	}
	mb, err := f.deps.Store.Mailboxes().GetMailbox(uctx, mailboxID)
	if err != nil || mb == nil {
		return
	}
	mb.State = domain.MailboxNeedsReauth
	mb.StatusMessage = reauthMessage
	mb.LastError = reauthMessage
	mb.UpdatedAt = f.now()
	_ = f.deps.Store.Mailboxes().UpdateMailbox(uctx, mb)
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

func oauthErrorCode(body []byte) string {
	var env struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(bytes.TrimSpace(body), &env) != nil {
		return ""
	}
	raw := strings.ToLower(strings.TrimSpace(env.Error))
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
