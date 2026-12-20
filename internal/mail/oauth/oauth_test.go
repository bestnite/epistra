package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/store"
)

type oauthTestEnv struct {
	store   domain.Store
	bs      *bootstrap.Store
	cipher  *crypto.Cipher
	baseURL string
	now     time.Time
	mu      sync.Mutex
}

func (e *oauthTestEnv) currentTime() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.now
}

func (e *oauthTestEnv) advance(d time.Duration) {
	e.mu.Lock()
	e.now = e.now.Add(d)
	e.mu.Unlock()
}

func newOAuthTestEnv(t *testing.T) *oauthTestEnv {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "mail.db"), 2)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i*7 + 3)
	}
	cipher, err := crypto.NewCipher(key)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	bs := bootstrap.NewStore(filepath.Join(t.TempDir(), "config"))
	profile := &bootstrap.Profile{
		Version:        1,
		InstallationID: "inst_oauth_test",
		SetupComplete:  true,
		PublicBaseURL:  "https://mail.example.test/",
		DataDir:        t.TempDir(),
		OAuth:          map[string]bootstrap.OAuthClientConfig{},
	}
	for _, provider := range []string{ProviderGmail, ProviderGraph} {
		secretCipher, err := cipher.Seal([]byte(provider+"-client-secret"), "profile:oauth-client-secret:"+provider)
		if err != nil {
			t.Fatalf("seal client secret: %v", err)
		}
		profile.OAuth[provider] = bootstrap.OAuthClientConfig{
			ClientID:           provider + "-client-id",
			ClientSecretCipher: secretCipher,
		}
	}
	if err := bs.Save(profile); err != nil {
		t.Fatalf("save bootstrap profile: %v", err)
	}
	return &oauthTestEnv{
		store:   st,
		bs:      bs,
		cipher:  cipher,
		baseURL: "https://mail.example.test",
		now:     time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC),
	}
}

type fakeOAuthServer struct {
	server *httptest.Server
	t      *testing.T

	mu               sync.Mutex
	challenges       map[string]string
	tokenFunc        func(w http.ResponseWriter, r *http.Request)
	gmailProfileFunc func(w http.ResponseWriter, r *http.Request)
	graphMeFunc      func(w http.ResponseWriter, r *http.Request)
	tokenCalls       atomic.Int32
	profileCalls     atomic.Int32
	graphCalls       atomic.Int32
	lastTokenBearer  string
	lastProfileAuth  string
	lastGraphAuth    string
	lastVerifier     string
}

func newFakeOAuthServer(t *testing.T) *fakeOAuthServer {
	t.Helper()
	f := &fakeOAuthServer{t: t, challenges: make(map[string]string)}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			f.tokenCalls.Add(1)
			f.mu.Lock()
			fn := f.tokenFunc
			f.mu.Unlock()
			if fn != nil {
				fn(w, r)
				return
			}
			http.Error(w, "no token handler", http.StatusInternalServerError)
		case "/gmail/v1/users/me/profile":
			f.profileCalls.Add(1)
			f.mu.Lock()
			f.lastProfileAuth = r.Header.Get("Authorization")
			fn := f.gmailProfileFunc
			f.mu.Unlock()
			if fn != nil {
				fn(w, r)
				return
			}
			http.Error(w, "no gmail profile handler", http.StatusInternalServerError)
		case "/graph/v1.0/me":
			f.graphCalls.Add(1)
			f.mu.Lock()
			f.lastGraphAuth = r.Header.Get("Authorization")
			fn := f.graphMeFunc
			f.mu.Unlock()
			if fn != nil {
				fn(w, r)
				return
			}
			http.Error(w, "no graph handler", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeOAuthServer) manager(env *oauthTestEnv) *Manager {
	return NewManagerWithDeps(Deps{
		Store:         env.store,
		Bootstrap:     env.bs,
		Cipher:        env.cipher,
		PublicBaseURL: func() string { return env.baseURL },
		Now:           env.currentTime,
		HTTPClient:    f.server.Client(),
		GmailTokenURL: f.server.URL + "/token",
		GraphTokenURL: f.server.URL + "/token",
		GmailAPIBase:  f.server.URL + "/gmail/v1",
		GraphAPIBase:  f.server.URL + "/graph/v1.0",
	})
}

func standardTokenHandler(env *oauthTestEnv, challenge, expectedVerifier string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if got := r.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/x-www-form-urlencoded") {
			http.Error(w, "content type", http.StatusBadRequest)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "form", http.StatusBadRequest)
			return
		}
		if r.Form.Get("grant_type") != "authorization_code" ||
			r.Form.Get("code") != "auth-code-123" ||
			r.Form.Get("client_id") != "gmail-client-id" ||
			r.Form.Get("client_secret") != "gmail-client-secret" ||
			r.Form.Get("redirect_uri") != "https://mail.example.test/api/oauth/callback/gmail" {
			http.Error(w, "bad token form", http.StatusBadRequest)
			return
		}
		verifier := r.Form.Get("code_verifier")
		sum := sha256.Sum256([]byte(verifier))
		gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
		if gotChallenge != challenge {
			http.Error(w, "pkce mismatch", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.Form.Get("client_id"), "graph") {
			_, _ = fmt.Fprintf(w, `{"access_token":"graph-access-1","refresh_token":"graph-refresh-1","expires_in":3600,"token_type":"Bearer","scope":"offline_access User.Read"}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"gmail-access-1","refresh_token":"gmail-refresh-1","expires_in":3600,"token_type":"Bearer","scope":"openid email https://www.googleapis.com/auth/gmail.modify"}`)
	}
}

func parseAuthorizationURL(t *testing.T, raw string) (*url.URL, url.Values) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse authorize URL %q: %v", raw, err)
	}
	return u, u.Query()
}

func TestCallbackURLAndAuthorizationURLs(t *testing.T) {
	env := newOAuthTestEnv(t)
	fake := newFakeOAuthServer(t)
	env.baseURL = "https://mail.example.test///"
	m := NewManager(env.store, env.bs, env.cipher, nil, func() string { return env.baseURL })

	if got := m.CallbackURL(ProviderGmail); got != "https://mail.example.test/api/oauth/callback/gmail" {
		t.Fatalf("CallbackURL(gmail) = %q", got)
	}
	if got := m.CallbackURL(ProviderGraph); got != "https://mail.example.test/api/oauth/callback/outlook" {
		t.Fatalf("CallbackURL(graph) = %q", got)
	}

	raw, err := m.AuthorizationURL(context.Background(), "sess_1", ProviderGmail, "")
	if err != nil {
		t.Fatalf("AuthorizationURL(gmail): %v", err)
	}
	u, q := parseAuthorizationURL(t, raw)
	if u.Scheme != "https" || u.Host != "accounts.google.com" || u.Path != "/o/oauth2/v2/auth" {
		t.Fatalf("gmail authorize endpoint = %s", u)
	}
	if q.Get("client_id") != "gmail-client-id" || q.Get("redirect_uri") != "https://mail.example.test/api/oauth/callback/gmail" {
		t.Fatalf("gmail client/redirect params = %v", q)
	}
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("gmail response/pkce params = %v", q)
	}
	if q.Get("scope") != "openid email https://www.googleapis.com/auth/gmail.modify https://mail.google.com/" ||
		q.Get("access_type") != "offline" || q.Get("prompt") != "consent" || q.Get("include_granted_scopes") != "true" {
		t.Fatalf("gmail scope params = %v", q)
	}
	if len(q.Get("code_challenge")) < 43 || len(q.Get("state")) < 32 {
		t.Fatalf("challenge/state too short: %v", q)
	}

	raw, err = m.AuthorizationURL(context.Background(), "sess_1", ProviderGraph, "")
	if err != nil {
		t.Fatalf("AuthorizationURL(graph): %v", err)
	}
	u, q = parseAuthorizationURL(t, raw)
	if u.Host != "login.microsoftonline.com" || u.Path != "/common/oauth2/v2.0/authorize" {
		t.Fatalf("graph authorize endpoint = %s", u)
	}
	if q.Get("client_id") != "graph-client-id" ||
		q.Get("scope") != "offline_access User.Read Mail.ReadWrite Mail.Send" ||
		q.Get("response_mode") != "query" || q.Get("response_type") != "code" {
		t.Fatalf("graph params = %v", q)
	}
	if q.Get("redirect_uri") != "https://mail.example.test/api/oauth/callback/outlook" {
		t.Fatalf("graph redirect_uri = %q", q.Get("redirect_uri"))
	}
	if q.Get("access_type") != "" || q.Get("prompt") != "" {
		t.Fatalf("graph carried Gmail-only params: %v", q)
	}

	// Unknown provider, missing session and unconfigured provider are rejected.
	if _, err := m.AuthorizationURL(context.Background(), "sess_1", "imap", ""); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("unknown provider error = %v, want ErrInvalid", err)
	}
	if _, err := m.AuthorizationURL(context.Background(), " ", ProviderGmail, ""); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("empty session error = %v, want ErrInvalid", err)
	}
	var ve *domain.ValidationError
	profile, err := env.bs.Load()
	if err != nil {
		t.Fatalf("load profile: %v", err)
	}
	profile.OAuth["gmail"] = bootstrap.OAuthClientConfig{ClientID: "", ClientSecretCipher: profile.OAuth["gmail"].ClientSecretCipher}
	if err := env.bs.Save(profile); err != nil {
		t.Fatalf("save profile: %v", err)
	}
	if _, err := m.AuthorizationURL(context.Background(), "sess_1", ProviderGmail, ""); !errors.Is(err, domain.ErrInvalid) || !errors.As(err, &ve) || ve.Fields[0].Field != "oauth.gmail.clientId" {
		t.Fatalf("missing client ID error = %v", err)
	}
	_ = fake
}

func TestAuthorizationStateIsEncryptedAndSingleUse(t *testing.T) {
	env := newOAuthTestEnv(t)
	m := NewManagerWithDeps(Deps{
		Store:         env.store,
		Bootstrap:     env.bs,
		Cipher:        env.cipher,
		PublicBaseURL: func() string { return env.baseURL },
		Now:           env.currentTime,
	})
	raw, err := m.AuthorizationURL(context.Background(), "sess_42", ProviderGmail, "")
	if err != nil {
		t.Fatalf("AuthorizationURL: %v", err)
	}
	_, q := parseAuthorizationURL(t, raw)
	state := q.Get("state")
	challenge := q.Get("code_challenge")
	stateHash := crypto.HashToken(state)

	// Peek at the stored state record once to validate its fields, then put it
	// back for the callback.
	rec, err := env.store.OAuthStates().ConsumeOAuthState(context.Background(), stateHash)
	if err != nil {
		t.Fatalf("ConsumeOAuthState: %v", err)
	}
	if rec.SessionID != "sess_42" || rec.Provider != ProviderGmail || rec.MailboxID != "" ||
		rec.RedirectURI != "https://mail.example.test/api/oauth/callback/gmail" {
		t.Fatalf("stored oauth state = %+v", rec)
	}
	if got := rec.ExpiresAt.Sub(rec.CreatedAt); got != 10*time.Minute {
		t.Fatalf("state lifetime = %v, want 10m", got)
	}
	verifierBytes, err := env.cipher.Open(rec.CodeVerifierEnc, "oauth-state:"+stateHash)
	if err != nil || len(verifierBytes) < 43 {
		t.Fatalf("open stored verifier: len=%d err=%v", len(verifierBytes), err)
	}
	sum := sha256.Sum256(verifierBytes)
	if base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
		t.Fatal("stored verifier does not match authorize code_challenge")
	}
	if _, err := env.cipher.Open(rec.CodeVerifierEnc, "oauth-state:wrong"); err == nil {
		t.Fatal("verifier opened under wrong AAD")
	}
	if err := env.store.OAuthStates().PutOAuthState(context.Background(), rec); err != nil {
		t.Fatalf("re-put state: %v", err)
	}

	// Expired states are rejected and consumed.
	env.advance(10 * time.Minute)
	if _, err := m.HandleCallback(context.Background(), ProviderGmail, state, "code"); !errors.Is(err, domain.ErrInvalid) || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired state error = %v", err)
	}
	if _, err := env.store.OAuthStates().ConsumeOAuthState(context.Background(), stateHash); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("expired state was not consumed: %v", err)
	}
}

func TestHandleCallbackGmailCreatesMailboxAndStoresSecret(t *testing.T) {
	env := newOAuthTestEnv(t)
	fake := newFakeOAuthServer(t)
	m := fake.manager(env)
	var challenge, expectedVerifier string
	var mu sync.Mutex
	fake.tokenFunc = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ch := challenge
		mu.Unlock()
		standardTokenHandler(env, ch, expectedVerifier)(w, r)
	}
	fake.gmailProfileFunc = func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gmail-access-1" {
			t.Errorf("profile Authorization = %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"emailAddress":"Owner@Example.COM","messagesTotal":7,"historyId":"987"}`))
	}
	raw, err := m.AuthorizationURL(context.Background(), "sess_1", ProviderGmail, "")
	if err != nil {
		t.Fatalf("AuthorizationURL: %v", err)
	}
	_, q := parseAuthorizationURL(t, raw)
	challenge = q.Get("code_challenge")
	state := q.Get("state")

	res, err := m.HandleCallback(context.Background(), ProviderGmail, state, "auth-code-123")
	if err != nil {
		t.Fatalf("HandleCallback: %v", err)
	}
	if res.Reconnected || res.Email != "owner@example.com" || res.MailboxID == "" || !strings.HasPrefix(res.MailboxID, "mb_") {
		t.Fatalf("callback result = %+v", res)
	}
	if res.Mailbox == nil || res.Mailbox.ID != res.MailboxID || res.Mailbox.Name != "Gmail" ||
		res.Mailbox.Provider != domain.ProviderGmail || res.Mailbox.ProviderAccountID != "owner@example.com" ||
		res.Mailbox.DisplayName != "owner@example.com" || res.Mailbox.SortOrder != 0 ||
		res.Mailbox.Config.SentPolicy != "provider" || res.Mailbox.State != domain.MailboxActive ||
		res.Mailbox.StatusMessage != "" || res.Mailbox.LastError != "" {
		t.Fatalf("created mailbox = %+v", res.Mailbox)
	}
	stored, err := env.store.Mailboxes().GetMailbox(context.Background(), res.MailboxID)
	if err != nil {
		t.Fatalf("GetMailbox: %v", err)
	}
	if stored.Email != "owner@example.com" || stored.Provider != domain.ProviderGmail {
		t.Fatalf("stored mailbox = %+v", stored)
	}
	cred, err := env.store.Mailboxes().GetCredential(context.Background(), res.MailboxID)
	if err != nil {
		t.Fatalf("GetCredential: %v", err)
	}
	if cred.Kind != "oauth" || cred.Ciphertext == "" {
		t.Fatalf("credential = %+v", cred)
	}
	plain, err := env.cipher.Open(cred.Ciphertext, "mailbox-credential:"+res.MailboxID)
	if err != nil {
		t.Fatalf("decrypt credential: %v", err)
	}
	if _, err := env.cipher.Open(cred.Ciphertext, "mailbox-credential:wrong"); err == nil {
		t.Fatal("credential opened under wrong AAD")
	}
	var secret domain.OAuthSecret
	if err := json.Unmarshal(plain, &secret); err != nil {
		t.Fatalf("unmarshal OAuthSecret: %v", err)
	}
	if secret.AccessToken != "gmail-access-1" || secret.RefreshToken != "gmail-refresh-1" ||
		secret.TokenType != "Bearer" || secret.AccountID != "owner@example.com" ||
		secret.Email != "owner@example.com" || !secret.ExpiresAt.Equal(env.currentTime().Add(time.Hour)) ||
		len(secret.Scopes) != 3 || secret.Scopes[2] != "https://www.googleapis.com/auth/gmail.modify" {
		t.Fatalf("stored secret = %+v", secret)
	}
	if fake.lastProfileAuth != "Bearer gmail-access-1" {
		t.Fatalf("profile token = %q", fake.lastProfileAuth)
	}
	if fake.profileCalls.Load() != 1 || fake.tokenCalls.Load() != 1 {
		t.Fatalf("provider calls: profile=%d token=%d", fake.profileCalls.Load(), fake.tokenCalls.Load())
	}

	// Replaying the same state is rejected.
	if _, err := m.HandleCallback(context.Background(), ProviderGmail, state, "auth-code-123"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("replayed state error = %v, want ErrInvalid", err)
	}
	if fake.tokenCalls.Load() != 1 {
		t.Fatal("replayed state reached the token endpoint")
	}
}

func TestHandleCallbackGraphUsesIdentityAndSortOrder(t *testing.T) {
	env := newOAuthTestEnv(t)
	fake := newFakeOAuthServer(t)
	m := fake.manager(env)
	// Pre-existing mailbox with sort order 5 must be skipped.
	existing := &domain.Mailbox{
		ID: domain.NewID("mb"), Name: "Existing", Provider: domain.ProviderGraph,
		Email: "old@example.com", SortOrder: 5, State: domain.MailboxActive,
		CreatedAt: env.currentTime(), UpdatedAt: env.currentTime(),
	}
	if err := env.store.Mailboxes().CreateMailbox(context.Background(), existing); err != nil {
		t.Fatalf("create existing mailbox: %v", err)
	}
	fake.tokenFunc = func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		if r.Form.Get("client_id") != "graph-client-id" || r.Form.Get("client_secret") != "graph-client-secret" ||
			r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "auth-code-123" ||
			r.Form.Get("redirect_uri") != "https://mail.example.test/api/oauth/callback/outlook" {
			t.Errorf("graph token form = %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"graph-access-1","refresh_token":"graph-refresh-1","expires_in":1800,"token_type":"Bearer","scope":"offline_access User.Read Mail.ReadWrite Mail.Send"}`))
	}
	fake.graphMeFunc = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("$select") != "id,mail,userPrincipalName" {
			t.Errorf("graph identity select = %q", r.URL.RawQuery)
		}
		if r.Header.Get("Authorization") != "Bearer graph-access-1" {
			t.Errorf("graph auth = %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"id":"acct-42","mail":"","userPrincipalName":"Graph.User@Example.com"}`))
	}
	raw, err := m.AuthorizationURL(context.Background(), "sess_g", ProviderGraph, "")
	if err != nil {
		t.Fatalf("AuthorizationURL: %v", err)
	}
	_, q := parseAuthorizationURL(t, raw)
	res, err := m.HandleCallback(context.Background(), ProviderGraph, q.Get("state"), "auth-code-123")
	if err != nil {
		t.Fatalf("HandleCallback(graph): %v", err)
	}
	if res.Email != "graph.user@example.com" || res.Mailbox == nil || res.Mailbox.Name != "Outlook" ||
		res.Mailbox.Provider != domain.ProviderGraph || res.Mailbox.ProviderAccountID != "acct-42" ||
		res.Mailbox.SortOrder != 6 || res.Mailbox.Config.SentPolicy != "provider" {
		t.Fatalf("graph callback result = %+v mailbox=%+v", res, res.Mailbox)
	}
}

func TestHandleCallbackReconnectPreservesRefreshTokenAndRejectsIdentitySwitch(t *testing.T) {
	env := newOAuthTestEnv(t)
	fake := newFakeOAuthServer(t)
	m := fake.manager(env)
	var mu sync.Mutex
	challenge := ""
	currentToken := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ch := challenge
		mu.Unlock()
		standardTokenHandler(env, ch, "")(w, r)
	}
	fake.tokenFunc = currentToken
	fake.gmailProfileFunc = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com"}`))
	}
	raw, err := m.AuthorizationURL(context.Background(), "sess_1", ProviderGmail, "")
	if err != nil {
		t.Fatalf("AuthorizationURL: %v", err)
	}
	_, q := parseAuthorizationURL(t, raw)
	mu.Lock()
	challenge = q.Get("code_challenge")
	mu.Unlock()
	created, err := m.HandleCallback(context.Background(), ProviderGmail, q.Get("state"), "auth-code-123")
	if err != nil {
		t.Fatalf("initial HandleCallback: %v", err)
	}
	// Mark mailbox errored to verify reconnect clears status.
	mb, _ := env.store.Mailboxes().GetMailbox(context.Background(), created.MailboxID)
	mb.State = domain.MailboxError
	mb.LastError = "old failure"
	mb.StatusMessage = "old status"
	if err := env.store.Mailboxes().UpdateMailbox(context.Background(), mb); err != nil {
		t.Fatalf("update mailbox: %v", err)
	}

	// Reconnect: token response omits refresh_token, identity matches.
	fake.tokenFunc = func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "auth-code-123" {
			t.Errorf("reconnect token form = %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"gmail-access-2","expires_in":600,"token_type":"Bearer"}`))
	}
	raw, err = m.AuthorizationURL(context.Background(), "sess_2", ProviderGmail, created.MailboxID)
	if err != nil {
		t.Fatalf("AuthorizationURL reconnect: %v", err)
	}
	_, q = parseAuthorizationURL(t, raw)
	res, err := m.HandleCallback(context.Background(), ProviderGmail, q.Get("state"), "auth-code-123")
	if err != nil {
		t.Fatalf("reconnect HandleCallback: %v", err)
	}
	if !res.Reconnected || res.MailboxID != created.MailboxID || res.Email != "owner@example.com" {
		t.Fatalf("reconnect result = %+v", res)
	}
	updated, _ := env.store.Mailboxes().GetMailbox(context.Background(), created.MailboxID)
	if updated.State != domain.MailboxActive || updated.LastError != "" || updated.StatusMessage != "" {
		t.Fatalf("reconnected mailbox state = %+v", updated)
	}
	cred, _ := env.store.Mailboxes().GetCredential(context.Background(), created.MailboxID)
	plain, err := env.cipher.Open(cred.Ciphertext, "mailbox-credential:"+created.MailboxID)
	if err != nil {
		t.Fatalf("decrypt reconnected credential: %v", err)
	}
	var secret domain.OAuthSecret
	if err := json.Unmarshal(plain, &secret); err != nil {
		t.Fatalf("unmarshal secret: %v", err)
	}
	if secret.AccessToken != "gmail-access-2" || secret.RefreshToken != "gmail-refresh-1" ||
		!secret.ExpiresAt.Equal(env.currentTime().Add(10*time.Minute)) {
		t.Fatalf("reconnected secret = %+v", secret)
	}

	// Identity mismatch is rejected without saving.
	fake.tokenFunc = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"gmail-access-3","refresh_token":"other-refresh","expires_in":600}`))
	}
	fake.gmailProfileFunc = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"emailAddress":"other@example.com"}`))
	}
	raw, err = m.AuthorizationURL(context.Background(), "sess_3", ProviderGmail, created.MailboxID)
	if err != nil {
		t.Fatalf("AuthorizationURL mismatch reconnect: %v", err)
	}
	_, q = parseAuthorizationURL(t, raw)
	if _, err := m.HandleCallback(context.Background(), ProviderGmail, q.Get("state"), "auth-code-123"); !errors.Is(err, domain.ErrInvalid) || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("identity mismatch error = %v", err)
	}
	cred, _ = env.store.Mailboxes().GetCredential(context.Background(), created.MailboxID)
	plain, _ = env.cipher.Open(cred.Ciphertext, "mailbox-credential:"+created.MailboxID)
	secret = domain.OAuthSecret{}
	_ = json.Unmarshal(plain, &secret)
	if secret.AccessToken != "gmail-access-2" || secret.RefreshToken != "gmail-refresh-1" {
		t.Fatalf("mismatched reconnect modified credential: %+v", secret)
	}
}

func TestHandleCallbackStateAndProviderMismatch(t *testing.T) {
	env := newOAuthTestEnv(t)
	fake := newFakeOAuthServer(t)
	m := fake.manager(env)
	fake.tokenFunc = func(w http.ResponseWriter, r *http.Request) {
		t.Error("token endpoint must not be called for mismatched state/provider")
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}
	raw, err := m.AuthorizationURL(context.Background(), "sess_1", ProviderGmail, "")
	if err != nil {
		t.Fatalf("AuthorizationURL: %v", err)
	}
	_, q := parseAuthorizationURL(t, raw)
	state := q.Get("state")
	if _, err := m.HandleCallback(context.Background(), ProviderGraph, state, "auth-code-123"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("provider mismatch error = %v, want ErrInvalid", err)
	}
	if fake.tokenCalls.Load() != 0 || fake.graphCalls.Load() != 0 {
		t.Fatalf("provider calls on mismatch: token=%d graph=%d", fake.tokenCalls.Load(), fake.graphCalls.Load())
	}
	if _, err := m.HandleCallback(context.Background(), ProviderGmail, "unknown-state", "auth-code-123"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("unknown state error = %v, want ErrInvalid", err)
	}
	if _, err := m.HandleCallback(context.Background(), "imap", state, "code"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("invalid provider error = %v, want ErrInvalid", err)
	}
	// The state must not be consumed by a rejected invalid provider argument.
	raw, err = m.AuthorizationURL(context.Background(), "sess_1", ProviderGmail, "")
	if err != nil {
		t.Fatalf("AuthorizationURL 2: %v", err)
	}
	_, q = parseAuthorizationURL(t, raw)
	if _, err := m.HandleCallback(context.Background(), ProviderGmail, q.Get("state"), " "); !errors.Is(err, domain.ErrInvalid) || !strings.Contains(err.Error(), "code") {
		t.Fatalf("empty code error = %v", err)
	}

	// A state whose provider matches but whose mailbox belongs to another
	// provider is rejected before any token exchange.
	graphMB := &domain.Mailbox{
		ID: domain.NewID("mb"), Name: "Graph", Provider: domain.ProviderGraph,
		Email: "g@example.com", State: domain.MailboxActive,
		CreatedAt: env.currentTime(), UpdatedAt: env.currentTime(),
	}
	if err := env.store.Mailboxes().CreateMailbox(context.Background(), graphMB); err != nil {
		t.Fatalf("create graph mailbox: %v", err)
	}
	raw, err = m.AuthorizationURL(context.Background(), "sess_x", ProviderGmail, "")
	if err != nil {
		t.Fatalf("AuthorizationURL 3: %v", err)
	}
	_, q = parseAuthorizationURL(t, raw)
	state2 := q.Get("state")
	// Rewrite the stored state to point at the Graph mailbox while keeping
	// Gmail provider, simulating a tampered/cross-provider reconnect.
	rec, err := env.store.OAuthStates().ConsumeOAuthState(context.Background(), crypto.HashToken(state2))
	if err != nil {
		t.Fatalf("consume state2: %v", err)
	}
	rec.MailboxID = graphMB.ID
	if err := env.store.OAuthStates().PutOAuthState(context.Background(), rec); err != nil {
		t.Fatalf("put tampered state: %v", err)
	}
	if _, err := m.HandleCallback(context.Background(), ProviderGmail, state2, "auth-code-123"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("cross-provider reconnect error = %v, want ErrInvalid", err)
	}
	if fake.tokenCalls.Load() != 0 {
		t.Fatal("cross-provider reconnect reached token endpoint")
	}
}

func TestHandleCallbackSanitizesProviderErrors(t *testing.T) {
	env := newOAuthTestEnv(t)
	fake := newFakeOAuthServer(t)
	m := fake.manager(env)
	fake.tokenFunc = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"secret-description-token-xyz","access_token":"leak-token"}`))
	}
	raw, err := m.AuthorizationURL(context.Background(), "sess_1", ProviderGmail, "")
	if err != nil {
		t.Fatalf("AuthorizationURL: %v", err)
	}
	_, q := parseAuthorizationURL(t, raw)
	_, err = m.HandleCallback(context.Background(), ProviderGmail, q.Get("state"), "bad-code")
	if err == nil || !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("token rejection error = %v, want ErrInvalid", err)
	}
	for _, secret := range []string{"secret-description-token-xyz", "leak-token"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("sanitized error leaked %q: %v", secret, err)
		}
	}
	if !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("error lost safe provider code: %v", err)
	}
	mailboxes, _ := env.store.Mailboxes().ListMailboxes(context.Background())
	if len(mailboxes) != 0 {
		t.Fatalf("failed callback created mailboxes: %+v", mailboxes)
	}
}

type failingCredentialStore struct {
	domain.Store
}

type failingMailboxRepo struct {
	domain.MailboxRepo
}

func (r *failingMailboxRepo) PutCredential(ctx context.Context, c *domain.MailboxCredential) error {
	return errors.New("simulated disk full writing credential")
}

func (s *failingCredentialStore) Mailboxes() domain.MailboxRepo {
	return &failingMailboxRepo{MailboxRepo: s.Store.Mailboxes()}
}

func TestHandleCallbackCleansUpMailboxWhenCredentialPutFails(t *testing.T) {
	env := newOAuthTestEnv(t)
	fake := newFakeOAuthServer(t)
	m := NewManagerWithDeps(Deps{
		Store:         &failingCredentialStore{Store: env.store},
		Bootstrap:     env.bs,
		Cipher:        env.cipher,
		PublicBaseURL: func() string { return env.baseURL },
		Now:           env.currentTime,
		HTTPClient:    fake.server.Client(),
		GmailTokenURL: fake.server.URL + "/token",
		GmailAPIBase:  fake.server.URL + "/gmail/v1",
	})
	fake.tokenFunc = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"a","refresh_token":"r","expires_in":3600,"token_type":"Bearer"}`))
	}
	fake.gmailProfileFunc = func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"emailAddress":"cleanup@example.com"}`))
	}
	raw, err := m.AuthorizationURL(context.Background(), "sess_1", ProviderGmail, "")
	if err != nil {
		t.Fatalf("AuthorizationURL: %v", err)
	}
	_, q := parseAuthorizationURL(t, raw)
	_, err = m.HandleCallback(context.Background(), ProviderGmail, q.Get("state"), "auth-code-123")
	if err == nil {
		t.Fatal("HandleCallback succeeded despite credential failure")
	}
	if strings.Contains(err.Error(), "disk full") {
		t.Fatalf("callback leaked storage error: %v", err)
	}
	mailboxes, lerr := env.store.Mailboxes().ListMailboxes(context.Background())
	if lerr != nil {
		t.Fatalf("ListMailboxes: %v", lerr)
	}
	if len(mailboxes) != 0 {
		t.Fatalf("mailbox not cleaned up after credential failure: %+v", mailboxes)
	}
}
