package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/domain"
	"mail/internal/mail/factory"
	"mail/internal/mail/oauth"
)

func configureTestGmailOAuthClient(t *testing.T, e *mailTestEnv) {
	t.Helper()
	profile, err := e.rt.Bootstrap().Load()
	if err != nil || profile == nil {
		t.Fatalf("Load profile: profile=%v err=%v", profile, err)
	}
	if profile.OAuth == nil {
		profile.OAuth = map[string]bootstrap.OAuthClientConfig{}
	}
	sealed, err := e.core.Cipher.Seal([]byte("gmail-client-secret"), "profile:oauth-client-secret:gmail")
	if err != nil {
		t.Fatalf("seal oauth client secret: %v", err)
	}
	profile.OAuth["gmail"] = bootstrap.OAuthClientConfig{
		ClientID:           "gmail-client-id",
		ClientSecretCipher: sealed,
	}
	if err := e.rt.Bootstrap().Save(profile); err != nil {
		t.Fatalf("Save profile: %v", err)
	}
}

func createTestGmailMailbox(t *testing.T, e *mailTestEnv, id string) *domain.Mailbox {
	t.Helper()
	now := time.Now().UTC()
	mb := &domain.Mailbox{
		ID:                id,
		Name:              "Gmail",
		Provider:          domain.ProviderGmail,
		Email:             "owner@example.com",
		ProviderAccountID: "owner@example.com",
		DisplayName:       "Owner",
		Config:            domain.ProviderConfig{SentPolicy: "provider"},
		State:             domain.MailboxActive,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := e.core.Store.Mailboxes().CreateMailbox(e.ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	raw, err := json.Marshal(domain.OAuthSecret{
		AccessToken: "old-access", RefreshToken: "old-refresh", TokenType: "Bearer",
		ExpiresAt: now.Add(2 * time.Hour), Email: mb.Email, AccountID: mb.ProviderAccountID,
	})
	if err != nil {
		t.Fatalf("marshal OAuth secret: %v", err)
	}
	sealed, err := e.core.Cipher.Seal(raw, "mailbox-credential:"+mb.ID)
	if err != nil {
		t.Fatalf("seal OAuth secret: %v", err)
	}
	if err := e.core.Store.Mailboxes().PutCredential(e.ctx, &domain.MailboxCredential{
		MailboxID: mb.ID, Kind: "oauth", Ciphertext: sealed, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	return mb
}

func readTestOAuthSecret(t *testing.T, e *mailTestEnv, mailboxID string) domain.OAuthSecret {
	t.Helper()
	cred, err := e.core.Store.Mailboxes().GetCredential(e.ctx, mailboxID)
	if err != nil {
		t.Fatalf("GetCredential: %v", err)
	}
	plain, err := e.core.Cipher.Open(cred.Ciphertext, "mailbox-credential:"+mailboxID)
	if err != nil {
		t.Fatalf("decrypt credential: %v", err)
	}
	var secret domain.OAuthSecret
	if err := json.Unmarshal(plain, &secret); err != nil {
		t.Fatalf("unmarshal credential: %v", err)
	}
	return secret
}

type oauthTestProviderServer struct {
	server *httptest.Server

	mu             sync.Mutex
	exchangeCalls  int
	refreshCalls   int
	identityCalls  int
	profileCalls   int
	lastProfileTok string
}

func newOAuthTestProviderServer(t *testing.T) *oauthTestProviderServer {
	t.Helper()
	s := &oauthTestProviderServer{}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = r.ParseForm()
			s.mu.Lock()
			defer s.mu.Unlock()
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				s.exchangeCalls++
				if r.Form.Get("code") != "auth-code" {
					http.Error(w, "bad code", http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"access_token":"callback-access","refresh_token":"callback-refresh","expires_in":3600,"token_type":"Bearer","scope":"openid email"}`))
			case "refresh_token":
				s.refreshCalls++
				if r.Form.Get("refresh_token") != "callback-refresh" {
					http.Error(w, "bad refresh", http.StatusBadRequest)
					return
				}
				_, _ = w.Write([]byte(`{"access_token":"factory-refreshed","refresh_token":"callback-refresh-2","expires_in":3600,"token_type":"Bearer"}`))
			default:
				http.Error(w, "bad grant", http.StatusBadRequest)
			}
		case "/gmail/v1/users/me/profile":
			s.mu.Lock()
			s.profileCalls++
			s.lastProfileTok = r.Header.Get("Authorization")
			if r.Header.Get("Authorization") == "Bearer callback-access" {
				s.identityCalls++
			}
			s.mu.Unlock()
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"42"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *oauthTestProviderServer) counts() (exchange, refresh, identity int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exchangeCalls, s.refreshCalls, s.identityCalls
}

func (s *oauthTestProviderServer) lastProfileAuthorization() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastProfileTok
}

func TestOAuthCallbackInvalidatesFactoryTokenCache(t *testing.T) {
	e := newMailTestEnv(t)
	configureTestGmailOAuthClient(t, e)
	mb := createTestGmailMailbox(t, e, "mb_oauth_reconnect")
	provider := newOAuthTestProviderServer(t)
	e.core.OAuth = oauth.NewManagerWithDeps(oauth.Deps{
		Store:         e.core.Store,
		Bootstrap:     e.rt.Bootstrap(),
		Cipher:        e.core.Cipher,
		HTTPClient:    provider.server.Client(),
		PublicBaseURL: func() string { return "https://mail.example.test" },
		GmailTokenURL: provider.server.URL + "/token",
		GmailAPIBase:  provider.server.URL + "/gmail/v1",
	})
	e.core.Factory = factory.New(factory.Deps{
		Store:         e.core.Store,
		Cipher:        e.core.Cipher,
		Bootstrap:     e.rt.Bootstrap(),
		HTTPClient:    provider.server.Client(),
		GmailBaseURL:  provider.server.URL + "/gmail/v1",
		GmailTokenURL: provider.server.URL + "/token",
	})

	ctx := context.Background()
	warm, err := e.core.Factory.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("warm ForMailbox: %v", err)
	}
	if _, err := warm.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("warm CaptureBoundary: %v", err)
	}
	_ = warm.Close()
	if got := provider.lastProfileAuthorization(); got != "Bearer old-access" {
		t.Fatalf("warm profile Authorization = %q, want old-access", got)
	}

	// A callback failure before any credential write must not invalidate the
	// cached token or trigger a refresh.
	status, _, _ := e.do(http.MethodGet, "/api/oauth/callback/gmail?state=bad&code=bad", nil, true, false)
	mailTestWantStatus(t, "failed OAuth callback", status, http.StatusFound, nil)
	noWrite, err := e.core.Factory.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("ForMailbox after failed callback: %v", err)
	}
	if _, err := noWrite.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("CaptureBoundary after failed callback: %v", err)
	}
	_ = noWrite.Close()
	if got := provider.lastProfileAuthorization(); got != "Bearer old-access" {
		t.Fatalf("profile Authorization after failed callback = %q, want old-access", got)
	}
	if exchange, refresh, _ := provider.counts(); exchange != 0 || refresh != 0 {
		t.Fatalf("failed callback network counts exchange=%d refresh=%d, want 0/0", exchange, refresh)
	}

	sess, err := e.core.Auth.Authenticate(ctx, e.token)
	if err != nil || sess == nil {
		t.Fatalf("Authenticate: sess=%v err=%v", sess, err)
	}
	authURL, err := e.core.OAuth.AuthorizationURL(ctx, sess.ID, "gmail", mb.ID)
	if err != nil {
		t.Fatalf("AuthorizationURL: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	state := parsed.Query().Get("state")
	if state == "" {
		t.Fatal("authorization URL missing state")
	}
	callbackTarget := "/api/oauth/callback/gmail?state=" + url.QueryEscape(state) + "&code=auth-code"
	status, hdr, _ := e.do(http.MethodGet, callbackTarget, nil, true, false)
	mailTestWantStatus(t, "OAuth reconnect callback", status, http.StatusFound, nil)
	loc, err := url.Parse(hdr.Get("Location"))
	if err != nil || loc.Query().Get("oauth") != "success" || loc.Query().Get("reconnected") != "1" {
		t.Fatalf("OAuth reconnect redirect = %q err=%v", hdr.Get("Location"), err)
	}
	if got := readTestOAuthSecret(t, e, mb.ID); got.AccessToken != "callback-access" || got.RefreshToken != "callback-refresh" {
		t.Fatalf("credential after OAuth reconnect = %+v", got)
	}
	if exchange, refresh, identity := provider.counts(); exchange != 1 || refresh != 0 || identity != 1 {
		t.Fatalf("callback counts exchange=%d refresh=%d identity=%d, want 1/0/1", exchange, refresh, identity)
	}

	// The OAuth callback committed a credential write, so the warmed factory
	// cache must have been evicted. The stale *Mailbox pointer must neither hit
	// the old cache entry nor keep serving the old access token.
	updated, err := e.core.Factory.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("ForMailbox after reconnect with stale pointer: %v", err)
	}
	if _, err := updated.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("CaptureBoundary after reconnect: %v", err)
	}
	_ = updated.Close()
	if got := provider.lastProfileAuthorization(); got != "Bearer factory-refreshed" {
		t.Fatalf("profile Authorization after reconnect = %q, want refreshed token", got)
	}
	if exchange, refresh, identity := provider.counts(); exchange != 1 || refresh != 1 || identity != 1 {
		t.Fatalf("post-reconnect counts exchange=%d refresh=%d identity=%d, want 1/1/1", exchange, refresh, identity)
	}
	if got := readTestOAuthSecret(t, e, mb.ID); got.AccessToken != "factory-refreshed" || got.RefreshToken != "callback-refresh-2" {
		t.Fatalf("credential after factory refresh = %+v", got)
	}
}

type failUpdateOnceStore struct {
	domain.Store
	fail atomic.Bool
}

func (s *failUpdateOnceStore) Mailboxes() domain.MailboxRepo {
	return &failUpdateOnceMailboxRepo{MailboxRepo: s.Store.Mailboxes(), parent: s}
}

type failUpdateOnceMailboxRepo struct {
	domain.MailboxRepo
	parent *failUpdateOnceStore
}

func (r *failUpdateOnceMailboxRepo) UpdateMailbox(ctx context.Context, m *domain.Mailbox) error {
	if r.parent.fail.CompareAndSwap(true, false) {
		return fmt.Errorf("%w: injected mailbox update failure", domain.ErrUnavailable)
	}
	return r.MailboxRepo.UpdateMailbox(ctx, m)
}

func TestOAuthCallbackPartialCredentialWriteInvalidatesCache(t *testing.T) {
	e := newMailTestEnv(t)
	configureTestGmailOAuthClient(t, e)
	mb := createTestGmailMailbox(t, e, "mb_oauth_partial")
	provider := newOAuthTestProviderServer(t)
	wrapped := &failUpdateOnceStore{Store: e.core.Store}
	e.core.Store = wrapped
	e.core.OAuth = oauth.NewManagerWithDeps(oauth.Deps{
		Store:         wrapped,
		Bootstrap:     e.rt.Bootstrap(),
		Cipher:        e.core.Cipher,
		HTTPClient:    provider.server.Client(),
		PublicBaseURL: func() string { return "https://mail.example.test" },
		GmailTokenURL: provider.server.URL + "/token",
		GmailAPIBase:  provider.server.URL + "/gmail/v1",
	})
	e.core.Factory = factory.New(factory.Deps{
		Store:         wrapped,
		Cipher:        e.core.Cipher,
		Bootstrap:     e.rt.Bootstrap(),
		HTTPClient:    provider.server.Client(),
		GmailBaseURL:  provider.server.URL + "/gmail/v1",
		GmailTokenURL: provider.server.URL + "/token",
	})

	ctx := context.Background()
	warm, err := e.core.Factory.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("warm ForMailbox: %v", err)
	}
	if _, err := warm.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("warm CaptureBoundary: %v", err)
	}
	_ = warm.Close()
	sess, err := e.core.Auth.Authenticate(ctx, e.token)
	if err != nil || sess == nil {
		t.Fatalf("Authenticate: sess=%v err=%v", sess, err)
	}
	authURL, err := e.core.OAuth.AuthorizationURL(ctx, sess.ID, "gmail", mb.ID)
	if err != nil {
		t.Fatalf("AuthorizationURL: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	state := parsed.Query().Get("state")
	wrapped.fail.Store(true)
	callbackTarget := "/api/oauth/callback/gmail?state=" + url.QueryEscape(state) + "&code=auth-code"
	status, hdr, _ := e.do(http.MethodGet, callbackTarget, nil, true, false)
	mailTestWantStatus(t, "partially failing OAuth callback", status, http.StatusFound, nil)
	loc, err := url.Parse(hdr.Get("Location"))
	if err != nil || loc.Query().Get("oauth") != "error" {
		t.Fatalf("partial failure redirect = %q err=%v", hdr.Get("Location"), err)
	}
	if got := readTestOAuthSecret(t, e, mb.ID); got.AccessToken != "callback-access" || got.RefreshToken != "callback-refresh" {
		t.Fatalf("credential after partial write = %+v", got)
	}
	if exchange, _, _ := provider.counts(); exchange != 1 {
		t.Fatalf("exchange calls = %d, want 1", exchange)
	}
	// The credential write committed before UpdateMailbox failed. The callback
	// snapshot must still evict the cached token and refresh on next use.
	recovered, err := e.core.Factory.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("ForMailbox after partial write: %v", err)
	}
	if _, err := recovered.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("CaptureBoundary after partial write: %v", err)
	}
	_ = recovered.Close()
	if got := provider.lastProfileAuthorization(); got != "Bearer factory-refreshed" {
		t.Fatalf("profile Authorization after partial write = %q, want refreshed token", got)
	}
	if _, refresh, _ := provider.counts(); refresh != 1 {
		t.Fatalf("refresh calls after partial write = %d, want 1", refresh)
	}
}
