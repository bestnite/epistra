package factory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/mail/gmail"
	"mail/internal/mail/graph"
	"mail/internal/mail/oauth"
	"mail/internal/outbound"
	"mail/internal/store"
)

type factoryEnv struct {
	st     domain.Store
	bs     *bootstrap.Store
	cipher *crypto.Cipher
	now    time.Time
}

func newFactoryEnv(t *testing.T) *factoryEnv {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "mail.db"), 4)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(200 - i*3)
	}
	cipher, err := crypto.NewCipher(key)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	bs := bootstrap.NewStore(filepath.Join(t.TempDir(), "config"))
	profile := &bootstrap.Profile{
		Version:        1,
		InstallationID: "inst_factory_test",
		SetupComplete:  true,
		PublicBaseURL:  "https://mail.example.test",
		DataDir:        t.TempDir(),
		OAuth:          map[string]bootstrap.OAuthClientConfig{},
	}
	for _, provider := range []string{"gmail", "graph"} {
		sealed, err := cipher.Seal([]byte(provider+"-client-secret"), "profile:oauth-client-secret:"+provider)
		if err != nil {
			t.Fatalf("seal client secret: %v", err)
		}
		profile.OAuth[provider] = bootstrap.OAuthClientConfig{
			ClientID:           provider + "-client-id",
			ClientSecretCipher: sealed,
		}
	}
	if err := bs.Save(profile); err != nil {
		t.Fatalf("save profile: %v", err)
	}
	return &factoryEnv{
		st:     st,
		bs:     bs,
		cipher: cipher,
		now:    time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
	}
}

func TestFactoryCachesProviderHTTPClients(t *testing.T) {
	f := New(Deps{
		Policy:  outbound.NewPolicy(func() []bootstrap.AllowEntry { return nil }),
		Timeout: 5 * time.Second,
	})
	gmailFirst := f.apiHTTPClient("gmail")
	gmailSecond := f.apiHTTPClient("gmail")
	if gmailFirst == nil || gmailFirst != gmailSecond {
		t.Fatal("gmail API client was not reused")
	}
	graphClient := f.apiHTTPClient("graph")
	if graphClient == nil || graphClient == gmailFirst {
		t.Fatal("graph API client must be cached separately from gmail")
	}
	tokenFirst := f.tokenHTTPClient()
	tokenSecond := f.tokenHTTPClient()
	if tokenFirst == nil || tokenFirst != tokenSecond {
		t.Fatal("token HTTP client was not reused")
	}
}

func TestFactoryMailboxAPIHTTPClientSharesBaseTransportAndPolicies(t *testing.T) {
	baseTransport := &http.Transport{}
	redirect := func(*http.Request, []*http.Request) error { return nil }
	base := &http.Client{
		Transport:     baseTransport,
		Timeout:       7 * time.Second,
		CheckRedirect: redirect,
	}
	f := New(Deps{HTTPClient: base})
	first := f.mailboxAPIHTTPClient("mb_first", "gmail")
	second := f.mailboxAPIHTTPClient("mb_second", "graph")
	if first == nil || second == nil || first == base || second == base {
		t.Fatalf("mailbox clients were not wrapped: first=%p second=%p base=%p", first, second, base)
	}
	for name, client := range map[string]*http.Client{"first": first, "second": second} {
		if client.Timeout != base.Timeout {
			t.Fatalf("%s timeout = %v, want %v", name, client.Timeout, base.Timeout)
		}
		if client.CheckRedirect == nil || client.CheckRedirect(nil, nil) != nil {
			t.Fatalf("%s redirect policy was not preserved", name)
		}
		transport, ok := client.Transport.(*mailboxAuthTransport)
		if !ok || transport.base != baseTransport {
			t.Fatalf("%s transport = %#v, want shared base transport", name, client.Transport)
		}
		client.CloseIdleConnections()
	}
	if first.Transport.(*mailboxAuthTransport).mailboxID != "mb_first" ||
		second.Transport.(*mailboxAuthTransport).mailboxID != "mb_second" {
		t.Fatal("mailbox transport did not retain its mailbox identity")
	}
}

func TestFactorySharesGmailQuotaLimiterPerMailbox(t *testing.T) {
	f := New(Deps{})
	first := f.gmailQuota("mb1")
	second := f.gmailQuota("mb1")
	if first == nil || first != second {
		t.Fatal("gmail quota limiter was not shared per mailbox")
	}
	if other := f.gmailQuota("mb2"); other == nil || other == first {
		t.Fatal("gmail quota limiter must be separate per mailbox")
	}
}

func (e *factoryEnv) createOAuthMailbox(t *testing.T, provider domain.ProviderKind, email string, secret domain.OAuthSecret) *domain.Mailbox {
	t.Helper()
	ctx := context.Background()
	id := domain.NewID("mb")
	if secret.Email == "" {
		secret.Email = email
	}
	mb := &domain.Mailbox{
		ID:                id,
		Name:              string(provider) + " box",
		Provider:          provider,
		Email:             email,
		ProviderAccountID: secret.AccountID,
		DisplayName:       email,
		Config:            domain.ProviderConfig{SentPolicy: "provider"},
		State:             domain.MailboxActive,
		CreatedAt:         e.now,
		UpdatedAt:         e.now,
	}
	if mb.ProviderAccountID == "" {
		mb.ProviderAccountID = "acct-" + id
		secret.AccountID = mb.ProviderAccountID
	}
	if err := e.st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	raw, err := json.Marshal(secret)
	if err != nil {
		t.Fatalf("marshal secret: %v", err)
	}
	sealed, err := e.cipher.Seal(raw, "mailbox-credential:"+id)
	if err != nil {
		t.Fatalf("seal credential: %v", err)
	}
	if err := e.st.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID: id, Kind: "oauth", Ciphertext: sealed, UpdatedAt: e.now,
	}); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	return mb
}

func (e *factoryEnv) createIMAPMailbox(t *testing.T, kind string, secret domain.IMAPSMTPSecret, cfg domain.ProviderConfig) *domain.Mailbox {
	t.Helper()
	ctx := context.Background()
	mb := &domain.Mailbox{
		ID: domain.NewID("mb"), Name: "IMAP", Provider: domain.ProviderIMAP,
		Email: "imap@example.com", DisplayName: "IMAP", Config: cfg,
		State: domain.MailboxActive, CreatedAt: e.now, UpdatedAt: e.now,
	}
	if err := e.st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	raw, _ := json.Marshal(secret)
	sealed, err := e.cipher.Seal(raw, "mailbox-credential:"+mb.ID)
	if err != nil {
		t.Fatalf("seal credential: %v", err)
	}
	if err := e.st.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID: mb.ID, Kind: kind, Ciphertext: sealed, UpdatedAt: e.now,
	}); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	return mb
}

func (e *factoryEnv) readOAuthSecret(t *testing.T, mailboxID string) domain.OAuthSecret {
	t.Helper()
	cred, err := e.st.Mailboxes().GetCredential(context.Background(), mailboxID)
	if err != nil {
		t.Fatalf("GetCredential: %v", err)
	}
	plain, err := e.cipher.Open(cred.Ciphertext, "mailbox-credential:"+mailboxID)
	if err != nil {
		t.Fatalf("decrypt credential: %v", err)
	}
	var secret domain.OAuthSecret
	if err := json.Unmarshal(plain, &secret); err != nil {
		t.Fatalf("unmarshal secret: %v", err)
	}
	return secret
}

type countingMailboxStore struct {
	domain.Store
	mailboxReads    atomic.Int32
	credentialReads atomic.Int32
}

func (s *countingMailboxStore) Mailboxes() domain.MailboxRepo {
	return &countingMailboxRepo{MailboxRepo: s.Store.Mailboxes(), store: s}
}

type countingMailboxRepo struct {
	domain.MailboxRepo
	store *countingMailboxStore
}

func (r *countingMailboxRepo) GetMailbox(ctx context.Context, id string) (*domain.Mailbox, error) {
	r.store.mailboxReads.Add(1)
	return r.MailboxRepo.GetMailbox(ctx, id)
}

func (r *countingMailboxRepo) GetCredential(ctx context.Context, mailboxID string) (*domain.MailboxCredential, error) {
	r.store.credentialReads.Add(1)
	return r.MailboxRepo.GetCredential(ctx, mailboxID)
}

type metadataCountingStore struct {
	*countingMailboxStore
	metadataReads atomic.Int32
}

func (s *metadataCountingStore) CredentialMeta(ctx context.Context, mailboxID string) (string, time.Time, error) {
	s.metadataReads.Add(1)
	reader, ok := s.Store.(credentialMetaReader)
	if !ok {
		return "", time.Time{}, fmt.Errorf("credential metadata capability is unavailable")
	}
	return reader.CredentialMeta(ctx, mailboxID)
}

type fakeFactoryServer struct {
	server *httptest.Server
	mu     sync.Mutex
	reqs   []*http.Request
	bodies [][]byte
	handle func(w http.ResponseWriter, r *http.Request)
}

func newFakeFactoryServer(t *testing.T) *fakeFactoryServer {
	t.Helper()
	f := &fakeFactoryServer{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		f.mu.Lock()
		f.reqs = append(f.reqs, r.Clone(context.Background()))
		f.bodies = append(f.bodies, body)
		fn := f.handle
		f.mu.Unlock()
		if fn == nil {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fn(w, r)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeFactoryServer) setHandle(fn func(http.ResponseWriter, *http.Request)) {
	f.mu.Lock()
	f.handle = fn
	f.mu.Unlock()
}

func (f *fakeFactoryServer) requests() []*http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*http.Request, len(f.reqs))
	copy(out, f.reqs)
	return out
}

func TestFactoryIMAPCredentialPaths(t *testing.T) {
	env := newFactoryEnv(t)
	f := New(Deps{
		Store: env.st, Cipher: env.cipher, Bootstrap: env.bs,
		Timeout: 3 * time.Second, Now: func() time.Time { return env.now },
	})
	cfg := domain.ProviderConfig{
		IMAP:       &domain.IMAPConfig{Host: "imap.example.com", Port: 993, TLSMode: "tls", Username: "imap@example.com", SentPolicy: "server"},
		SMTP:       &domain.SMTPConfig{Host: "smtp.example.com", Port: 465, TLSMode: "tls", Username: "imap@example.com"},
		SentPolicy: "server",
	}
	mb := env.createIMAPMailbox(t, "imap_smtp", domain.IMAPSMTPSecret{IMAPPassword: "imap-secret", SMTPPassword: "smtp-secret"}, cfg)
	prov, err := f.ForMailbox(context.Background(), mb)
	if err != nil {
		t.Fatalf("ForMailbox(IMAP): %v", err)
	}
	if prov == nil || prov.Kind() != "imap" {
		t.Fatalf("IMAP provider = %v kind=%v", prov, prov)
	}
	_ = prov.Close()

	// Wrong credential kind is rejected.
	mbWrong := env.createIMAPMailbox(t, "oauth", domain.IMAPSMTPSecret{IMAPPassword: "x"}, cfg)
	if _, err := f.ForMailbox(context.Background(), mbWrong); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("wrong kind IMAP error = %v, want ErrInvalid", err)
	}
	// Missing credential is ErrNotFound.
	missing := &domain.Mailbox{ID: "mb_missing", Provider: domain.ProviderIMAP, Email: "a@example.com", Config: cfg}
	if _, err := f.ForMailbox(context.Background(), missing); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing credential error = %v, want ErrNotFound", err)
	}
	// Invalid IMAP config surfaces as a validation error without any network.
	badCfg := domain.ProviderConfig{IMAP: &domain.IMAPConfig{Host: "", Port: 0, TLSMode: "bad"}}
	mbBad := env.createIMAPMailbox(t, "imap_smtp", domain.IMAPSMTPSecret{IMAPPassword: "x"}, badCfg)
	var ve *domain.ValidationError
	if _, err := f.ForMailbox(context.Background(), mbBad); !errors.Is(err, domain.ErrInvalid) || !errors.As(err, &ve) {
		t.Fatalf("invalid IMAP config error = %v, want ValidationError", err)
	}
	// Bad AAD fails decryption of the stored credential.
	mbAAD := env.createIMAPMailbox(t, "imap_smtp", domain.IMAPSMTPSecret{IMAPPassword: "x"}, cfg)
	raw, _ := json.Marshal(domain.IMAPSMTPSecret{IMAPPassword: "x"})
	badSealed, _ := env.cipher.Seal(raw, "mailbox-credential:someone-else")
	if err := env.st.Mailboxes().PutCredential(context.Background(), &domain.MailboxCredential{
		MailboxID: mbAAD.ID, Kind: "imap_smtp", Ciphertext: badSealed, UpdatedAt: env.now,
	}); err != nil {
		t.Fatalf("PutCredential bad AAD: %v", err)
	}
	if _, err := f.ForMailbox(context.Background(), mbAAD); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("bad AAD error = %v, want ErrInvalid", err)
	}
}

func TestFactoryCredentialAndConfigErrors(t *testing.T) {
	env := newFactoryEnv(t)
	f := New(Deps{Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, Now: func() time.Time { return env.now }})
	ctx := context.Background()
	if _, err := f.ForMailbox(ctx, nil); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("nil mailbox error = %v", err)
	}
	unknown := &domain.Mailbox{ID: "mb_x", Provider: "pop3", Email: "x@example.com"}
	if _, err := f.ForMailbox(ctx, unknown); !errors.Is(err, domain.ErrUnsupported) {
		t.Fatalf("unknown provider error = %v", err)
	}
	// Gmail mailbox with an IMAP credential kind is rejected.
	mb := &domain.Mailbox{
		ID: "mb_kind", Provider: domain.ProviderGmail, Email: "owner@example.com",
		State: domain.MailboxActive, CreatedAt: env.now, UpdatedAt: env.now,
	}
	if err := env.st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	raw, _ := json.Marshal(domain.OAuthSecret{AccessToken: "a", ExpiresAt: env.now.Add(time.Hour)})
	sealed, _ := env.cipher.Seal(raw, "mailbox-credential:"+mb.ID)
	if err := env.st.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID: mb.ID, Kind: "imap_smtp", Ciphertext: sealed, UpdatedAt: env.now,
	}); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	if _, err := f.ForMailbox(ctx, mb); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("mismatched credential kind error = %v, want ErrInvalid", err)
	}
	// Fix the kind but corrupt JSON inside the envelope.
	badJSON, _ := env.cipher.Seal([]byte("{not-json"), "mailbox-credential:"+mb.ID)
	if err := env.st.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID: mb.ID, Kind: "oauth", Ciphertext: badJSON, UpdatedAt: env.now,
	}); err != nil {
		t.Fatalf("PutCredential corrupt: %v", err)
	}
	if _, err := f.ForMailbox(ctx, mb); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("corrupt credential JSON error = %v, want ErrInvalid", err)
	}
	// Credential identity must match the mailbox.
	mismatch := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "a", RefreshToken: "r", ExpiresAt: env.now.Add(time.Hour),
	})
	cred, _ := env.st.Mailboxes().GetCredential(ctx, mismatch.ID)
	plain, _ := env.cipher.Open(cred.Ciphertext, "mailbox-credential:"+mismatch.ID)
	var sec domain.OAuthSecret
	_ = json.Unmarshal(plain, &sec)
	sec.Email = "other@example.com"
	rawMismatch, _ := json.Marshal(sec)
	sealedMismatch, _ := env.cipher.Seal(rawMismatch, "mailbox-credential:"+mismatch.ID)
	_ = env.st.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID: mismatch.ID, Kind: "oauth", Ciphertext: sealedMismatch, UpdatedAt: env.now,
	})
	if _, err := f.ForMailbox(ctx, mismatch); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("identity mismatch error = %v, want ErrInvalid", err)
	}
	// Missing profile OAuth client configuration yields a field error.
	profile, err := env.bs.Load()
	if err != nil {
		t.Fatalf("Load profile: %v", err)
	}
	profile.OAuth["gmail"] = bootstrap.OAuthClientConfig{}
	if err := env.bs.Save(profile); err != nil {
		t.Fatalf("Save profile: %v", err)
	}
	ok := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "a", ExpiresAt: env.now.Add(time.Hour),
	})
	var ve *domain.ValidationError
	if _, err := f.ForMailbox(ctx, ok); !errors.Is(err, domain.ErrInvalid) || !errors.As(err, &ve) ||
		ve.Fields[0].Field != "oauth.gmail.clientId" {
		t.Fatalf("missing OAuth client error = %v", err)
	}
	// Bad client secret AAD also yields a field error.
	badSecret, _ := env.cipher.Seal([]byte("secret"), "profile:oauth-client-secret:graph")
	profile.OAuth["gmail"] = bootstrap.OAuthClientConfig{ClientID: "id", ClientSecretCipher: badSecret}
	if err := env.bs.Save(profile); err != nil {
		t.Fatalf("Save profile 2: %v", err)
	}
	if _, err := f.ForMailbox(ctx, ok); !errors.Is(err, domain.ErrInvalid) || !errors.As(err, &ve) ||
		ve.Fields[0].Field != "oauth.gmail.clientSecret" {
		t.Fatalf("bad client secret AAD error = %v", err)
	}
}

func TestFactoryGmailFreshTokenNoRefresh(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gmail/v1/users/me/profile" {
			t.Errorf("unexpected %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fresh-access" {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"42"}`))
	})
	f := New(Deps{
		Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "fresh-access", RefreshToken: "refresh-1", ExpiresAt: env.now.Add(2 * time.Hour),
		Scopes: []string{"openid"},
	})
	credBefore, _ := env.st.Mailboxes().GetCredential(context.Background(), mb.ID)
	prov, err := f.ForMailbox(context.Background(), mb)
	if err != nil {
		t.Fatalf("ForMailbox: %v", err)
	}
	if prov.Kind() != "gmail" {
		t.Fatalf("provider kind = %s", prov.Kind())
	}
	if _, err := prov.CaptureBoundary(context.Background(), "INBOX"); err != nil {
		t.Fatalf("CaptureBoundary through adapter: %v", err)
	}
	if _, ok := prov.(*gmail.Provider); ok {
		t.Log("gmail provider type exposed")
	}
	if len(fake.requests()) != 1 {
		t.Fatalf("HTTP requests = %d, want 1 profile request", len(fake.requests()))
	}
	credAfter, _ := env.st.Mailboxes().GetCredential(context.Background(), mb.ID)
	if credAfter.Ciphertext != credBefore.Ciphertext {
		t.Fatal("fresh token credential was rewritten unexpectedly")
	}
}

func TestFactoryGmailRefreshPersistsRotatedTokensAndUsesThem(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls atomic.Int32
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/gmail":
			tokenCalls.Add(1)
			if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
				t.Errorf("token request method/content-type = %s %q", r.Method, r.Header.Get("Content-Type"))
			}
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm: %v", err)
			}
			if r.Form.Get("grant_type") != "refresh_token" ||
				r.Form.Get("refresh_token") != "old-refresh" ||
				r.Form.Get("client_id") != "gmail-client-id" ||
				r.Form.Get("client_secret") != "gmail-client-secret" {
				t.Errorf("refresh form = %v", r.Form)
			}
			if r.Header.Get("Authorization") != "" {
				t.Errorf("token request carried unexpected Authorization: %q", r.Header.Get("Authorization"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":"3600","token_type":"Bearer","scope":"openid email https://www.googleapis.com/auth/gmail.modify"}`))
		case "/gmail/v1/users/me/profile":
			if r.Header.Get("Authorization") != "Bearer new-access" {
				t.Errorf("profile Authorization = %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"77"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	f := New(Deps{
		Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "old-access", RefreshToken: "old-refresh",
		ExpiresAt: env.now.Add(30 * time.Second), Scopes: []string{"openid", "email"},
		AccountID: "acct-g",
	})
	prov, err := f.ForMailbox(context.Background(), mb)
	if err != nil {
		t.Fatalf("ForMailbox: %v", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("token calls after ForMailbox = %d, want 1", tokenCalls.Load())
	}
	if _, err := prov.CaptureBoundary(context.Background(), "INBOX"); err != nil {
		t.Fatalf("CaptureBoundary: %v", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("token calls after API request = %d, want 1", tokenCalls.Load())
	}
	secret := env.readOAuthSecret(t, mb.ID)
	if secret.AccessToken != "new-access" || secret.RefreshToken != "new-refresh" ||
		!secret.ExpiresAt.Equal(env.now.Add(time.Hour)) || secret.TokenType != "Bearer" ||
		secret.AccountID != "acct-g" || secret.Email != "owner@example.com" ||
		len(secret.Scopes) != 3 || secret.Scopes[2] != "https://www.googleapis.com/auth/gmail.modify" {
		t.Fatalf("persisted secret = %+v", secret)
	}
	// All subsequent adapter calls use the refreshed token from storage.
	if _, err := prov.CaptureBoundary(context.Background(), "INBOX"); err != nil {
		t.Fatalf("second CaptureBoundary: %v", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("token calls after second request = %d, want 1", tokenCalls.Load())
	}
}

func TestFactoryGraphRefreshAndPreservesRefreshTokenWhenOmitted(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls atomic.Int32
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/graph":
			tokenCalls.Add(1)
			_ = r.ParseForm()
			if r.Form.Get("refresh_token") != "graph-refresh-old" || r.Form.Get("client_id") != "graph-client-id" ||
				r.Form.Get("client_secret") != "graph-client-secret" {
				t.Errorf("graph refresh form = %v", r.Form)
			}
			_, _ = w.Write([]byte(`{"access_token":"graph-new-access","expires_in":7200,"token_type":"Bearer"}`))
		case "/graph/v1.0/me/mailFolders":
			if r.Header.Get("Authorization") != "Bearer graph-new-access" {
				t.Errorf("Graph Authorization = %q", r.Header.Get("Authorization"))
			}
			if r.Header.Get("Prefer") != `IdType="ImmutableId"` {
				t.Errorf("Graph Prefer = %q", r.Header.Get("Prefer"))
			}
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	f := New(Deps{
		Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GraphBaseURL: fake.server.URL + "/graph/v1.0", GraphTokenURL: fake.server.URL + "/token/graph",
		Now: func() time.Time { return env.now },
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGraph, "owner@example.com", domain.OAuthSecret{
		AccessToken: "expired", RefreshToken: "graph-refresh-old",
		ExpiresAt: env.now.Add(-time.Minute), Scopes: []string{"offline_access", "Mail.ReadWrite"},
		AccountID: "acct-graph",
	})
	prov, err := f.ForMailbox(context.Background(), mb)
	if err != nil {
		t.Fatalf("ForMailbox(graph): %v", err)
	}
	if _, ok := prov.(*graph.Provider); !ok {
		t.Fatalf("ForMailbox graph provider type = %T", prov)
	}
	if _, err := prov.ListFolders(context.Background()); err != nil {
		t.Fatalf("ListFolders: %v", err)
	}
	secret := env.readOAuthSecret(t, mb.ID)
	if secret.AccessToken != "graph-new-access" || secret.RefreshToken != "graph-refresh-old" ||
		!secret.ExpiresAt.Equal(env.now.Add(2*time.Hour)) || len(secret.Scopes) != 2 {
		t.Fatalf("graph persisted secret = %+v", secret)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("graph token calls = %d, want 1", tokenCalls.Load())
	}
}

func TestFactoryInvalidGrantMarksNeedsReauth(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"refresh token secret-description revoked","access_token":"leaked"}`))
	})
	f := New(Deps{
		Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		OAuthBaseURL: fake.server.URL + "/oauth", Now: func() time.Time { return env.now },
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "expired", RefreshToken: "revoked-refresh",
		ExpiresAt: env.now.Add(-time.Minute),
	})
	// OAuthBaseURL resolves to <base>/token for both providers.
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/token" {
			t.Errorf("token path = %s, want /oauth/token", r.URL.Path)
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"secret-description-value","access_token":"leaked-token"}`))
	})
	_, err := f.ForMailbox(context.Background(), mb)
	if err == nil || !errors.Is(err, domain.ErrUnauthorized) || !errors.Is(err, oauth.ErrReauthorizationRequired) {
		t.Fatalf("invalid_grant error = %v, want ErrReauthorizationRequired", err)
	}
	for _, secret := range []string{"secret-description-value", "leaked-token", "revoked-refresh"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("invalid_grant error leaked %q: %v", secret, err)
		}
	}
	stored, err := env.st.Mailboxes().GetMailbox(context.Background(), mb.ID)
	if err != nil {
		t.Fatalf("GetMailbox: %v", err)
	}
	if stored.State != domain.MailboxNeedsReauth || stored.LastError != "reauthorization required" ||
		stored.StatusMessage != "reauthorization required" {
		t.Fatalf("mailbox after invalid_grant = %+v", stored)
	}
	// Credential is left untouched for diagnosis/reauth.
	sec := env.readOAuthSecret(t, mb.ID)
	if sec.RefreshToken != "revoked-refresh" || sec.AccessToken != "expired" {
		t.Fatalf("invalid_grant modified stored credential: %+v", sec)
	}
	// A 401 also marks needs_reauth.
	mb2 := env.createOAuthMailbox(t, domain.ProviderGmail, "owner2@example.com", domain.OAuthSecret{
		AccessToken: "expired2", RefreshToken: "refresh2", ExpiresAt: env.now.Add(-time.Minute),
	})
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
	})
	if _, err := f.ForMailbox(context.Background(), mb2); !errors.Is(err, domain.ErrUnauthorized) {
		t.Fatalf("401 refresh error = %v", err)
	}
	stored2, _ := env.st.Mailboxes().GetMailbox(context.Background(), mb2.ID)
	if stored2.State != domain.MailboxNeedsReauth {
		t.Fatalf("401 mailbox state = %q, want needs_reauth", stored2.State)
	}
	// Non-grant 400 errors do not mark reauth.
	mb3 := env.createOAuthMailbox(t, domain.ProviderGmail, "owner3@example.com", domain.OAuthSecret{
		AccessToken: "expired3", RefreshToken: "refresh3", ExpiresAt: env.now.Add(-time.Minute),
	})
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	})
	if _, err := f.ForMailbox(context.Background(), mb3); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("invalid_client error = %v, want ErrInvalid", err)
	}
	stored3, _ := env.st.Mailboxes().GetMailbox(context.Background(), mb3.ID)
	if stored3.State != domain.MailboxActive {
		t.Fatalf("invalid_client changed mailbox state to %q", stored3.State)
	}
	// 5xx and 429 are transient and do not mark reauth.
	mb4 := env.createOAuthMailbox(t, domain.ProviderGmail, "owner4@example.com", domain.OAuthSecret{
		AccessToken: "expired4", RefreshToken: "refresh4", ExpiresAt: env.now.Add(-time.Minute),
	})
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	if _, err := f.ForMailbox(context.Background(), mb4); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("503 refresh error = %v, want ErrUnavailable", err)
	}
	stored4, _ := env.st.Mailboxes().GetMailbox(context.Background(), mb4.ID)
	if stored4.State != domain.MailboxActive {
		t.Fatalf("503 changed mailbox state to %q", stored4.State)
	}
}

func TestFactoryRefreshSerializationSingleFlight(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls atomic.Int32
	tokenStarted := make(chan struct{}, 4)
	release := make(chan struct{})
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token/gmail" {
			n := tokenCalls.Add(1)
			if n == 1 {
				tokenStarted <- struct{}{}
				<-release
			}
			_, _ = w.Write([]byte(`{"access_token":"concurrent-access","refresh_token":"concurrent-refresh","expires_in":3600,"token_type":"Bearer"}`))
			return
		}
		if r.URL.Path == "/gmail/v1/users/me/profile" {
			if r.Header.Get("Authorization") != "Bearer concurrent-access" {
				t.Errorf("profile Authorization = %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"9"}`))
			return
		}
		http.NotFound(w, r)
	})
	f := New(Deps{
		Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "expired", RefreshToken: "single-flight-refresh",
		ExpiresAt: env.now.Add(-time.Minute),
	})
	const workers = 8
	var wg sync.WaitGroup
	var okCount atomic.Int32
	var firstErr atomic.Value
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			prov, err := f.ForMailbox(context.Background(), mb)
			if err != nil {
				firstErr.CompareAndSwap(nil, err)
				return
			}
			if prov != nil {
				okCount.Add(1)
				_ = prov.Close()
			}
		}()
	}
	<-tokenStarted
	// Give all waiters a chance to queue on the per-mailbox lock.
	time.Sleep(30 * time.Millisecond)
	if got := tokenCalls.Load(); got != 1 {
		t.Errorf("token calls while first refresh is blocked = %d, want 1", got)
	}
	close(release)
	wg.Wait()
	if v := firstErr.Load(); v != nil {
		t.Fatalf("concurrent ForMailbox error: %v", v)
	}
	if okCount.Load() != workers {
		t.Fatalf("successful ForMailbox calls = %d, want %d", okCount.Load(), workers)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token calls = %d, want exactly 1 refresh", got)
	}
	secret := env.readOAuthSecret(t, mb.ID)
	if secret.AccessToken != "concurrent-access" || secret.RefreshToken != "concurrent-refresh" {
		t.Fatalf("persisted concurrent secret = %+v", secret)
	}
	// A later call reuses the persisted fresh token without refreshing.
	prov, err := f.ForMailbox(context.Background(), mb)
	if err != nil {
		t.Fatalf("ForMailbox after refresh: %v", err)
	}
	if _, err := prov.CaptureBoundary(context.Background(), "INBOX"); err != nil {
		t.Fatalf("CaptureBoundary after refresh: %v", err)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token calls after later call = %d, want 1", got)
	}
}

func TestFactoryInvalidateTokenForcesRefresh(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls atomic.Int32
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/gmail":
			n := tokenCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"access_token":"forced-%d","refresh_token":"refresh-x","expires_in":3600,"token_type":"Bearer"}`, n)
		case "/gmail/v1/users/me/profile":
			if r.Header.Get("Authorization") != "Bearer forced-1" {
				t.Errorf("profile Authorization = %q", r.Header.Get("Authorization"))
			}
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"9"}`))
		default:
			http.NotFound(w, r)
		}
	})
	f := New(Deps{
		Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "initial", RefreshToken: "refresh-x", ExpiresAt: env.now.Add(time.Hour),
	})
	prov, err := f.ForMailbox(context.Background(), mb)
	if err != nil {
		t.Fatalf("ForMailbox: %v", err)
	}
	if tokenCalls.Load() != 0 {
		t.Fatal("fresh token triggered refresh")
	}
	f.InvalidateToken(mb.ID)
	if _, err := prov.CaptureBoundary(context.Background(), "INBOX"); err != nil {
		t.Fatalf("CaptureBoundary after invalidation: %v", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("token calls after invalidation = %d, want 1", tokenCalls.Load())
	}
	secret := env.readOAuthSecret(t, mb.ID)
	if secret.AccessToken != "forced-1" {
		t.Fatalf("secret after invalidation = %+v", secret)
	}
	if _, err := prov.CaptureBoundary(context.Background(), "INBOX"); err != nil {
		t.Fatalf("second CaptureBoundary: %v", err)
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("forced refresh repeated: calls=%d", tokenCalls.Load())
	}
}

func TestFactoryEmptyTokenOrMissingRefreshNeedsReauth(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		t.Error("no token request expected")
		http.Error(w, "unexpected", http.StatusInternalServerError)
	})
	f := New(Deps{
		Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "", RefreshToken: "", ExpiresAt: env.now.Add(-time.Minute),
	})
	if _, err := f.ForMailbox(context.Background(), mb); !errors.Is(err, oauth.ErrReauthorizationRequired) {
		t.Fatalf("empty token/refresh error = %v, want reauth", err)
	}
	stored, _ := env.st.Mailboxes().GetMailbox(context.Background(), mb.ID)
	if stored.State != domain.MailboxNeedsReauth {
		t.Fatalf("mailbox state = %q, want needs_reauth", stored.State)
	}
	if len(fake.requests()) != 0 {
		t.Fatal("missing refresh token contacted token endpoint")
	}
}

func TestFactoryCachesFreshAccessTokenWithoutStoreReads(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls, profileCalls atomic.Int32
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/gmail":
			tokenCalls.Add(1)
			http.Error(w, "unexpected refresh", http.StatusInternalServerError)
		case "/gmail/v1/users/me/profile":
			profileCalls.Add(1)
			if got := r.Header.Get("Authorization"); got != "Bearer cached-access" {
				t.Errorf("profile Authorization = %q", got)
			}
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"5"}`))
		default:
			http.NotFound(w, r)
		}
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "cached-access", RefreshToken: "cached-refresh", ExpiresAt: env.now.Add(2 * time.Hour),
	})
	stores := &countingMailboxStore{Store: env.st}
	f := New(Deps{
		Store: stores, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	ctx := context.Background()
	first, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("first ForMailbox: %v", err)
	}
	defer func() { _ = first.Close() }()
	second, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("second ForMailbox: %v", err)
	}
	defer func() { _ = second.Close() }()
	if got := stores.mailboxReads.Load(); got != 1 {
		t.Fatalf("mailbox reads after cached construction = %d, want 1", got)
	}
	if got := stores.credentialReads.Load(); got != 1 {
		t.Fatalf("credential reads after cached construction = %d, want 1", got)
	}
	for i, prov := range []domain.Provider{first, second} {
		if _, err := prov.CaptureBoundary(ctx, "INBOX"); err != nil {
			t.Fatalf("CaptureBoundary %d: %v", i, err)
		}
	}
	if got := stores.mailboxReads.Load(); got != 1 {
		t.Fatalf("mailbox reads after cached API calls = %d, want 1", got)
	}
	if got := stores.credentialReads.Load(); got != 1 {
		t.Fatalf("credential reads after cached API calls = %d, want 1", got)
	}
	if got := tokenCalls.Load(); got != 0 {
		t.Fatalf("token calls = %d, want 0", got)
	}
	if got := profileCalls.Load(); got != 2 {
		t.Fatalf("profile requests = %d, want 2", got)
	}
}

func TestFactoryCachedAccessTokenWindowRevalidatesCredential(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls, profileCalls atomic.Int32
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/gmail":
			tokenCalls.Add(1)
			http.Error(w, "unexpected refresh", http.StatusInternalServerError)
		case "/gmail/v1/users/me/profile":
			profileCalls.Add(1)
			if got := r.Header.Get("Authorization"); got != "Bearer cached-access" {
				t.Errorf("profile Authorization = %q", got)
			}
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"7"}`))
		default:
			http.NotFound(w, r)
		}
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "cached-access", RefreshToken: "cached-refresh", ExpiresAt: env.now.Add(2 * time.Hour),
	})
	stores := &countingMailboxStore{Store: env.st}
	f := New(Deps{
		Store: stores, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	ctx := context.Background()
	first, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("first ForMailbox: %v", err)
	}
	if stores.credentialReads.Load() != 1 {
		t.Fatalf("initial credential reads = %d, want 1", stores.credentialReads.Load())
	}
	if _, err := first.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("first CaptureBoundary: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	env.now = env.now.Add(accessTokenCacheMaxAge + time.Second)
	second, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("second ForMailbox: %v", err)
	}
	defer func() { _ = second.Close() }()
	if got := stores.credentialReads.Load(); got != 2 {
		t.Fatalf("credential reads after cache window = %d, want 2", got)
	}
	if _, err := second.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("second CaptureBoundary: %v", err)
	}
	if tokenCalls.Load() != 0 {
		t.Fatalf("token calls = %d, want 0", tokenCalls.Load())
	}
	if profileCalls.Load() != 2 {
		t.Fatalf("profile calls = %d, want 2", profileCalls.Load())
	}
}

func TestFactoryCachedTokenRefreshesAtExpirySkewBoundary(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls atomic.Int32
	var expectedAuth atomic.Value
	expectedAuth.Store("Bearer cached-access")
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/gmail":
			tokenCalls.Add(1)
			_ = r.ParseForm()
			if got := r.Form.Get("refresh_token"); got != "refresh-1" {
				t.Errorf("refresh_token = %q", got)
			}
			_, _ = w.Write([]byte(`{"access_token":"refreshed-access","refresh_token":"refresh-2","expires_in":3600,"token_type":"Bearer"}`))
		case "/gmail/v1/users/me/profile":
			if got := r.Header.Get("Authorization"); got != expectedAuth.Load().(string) {
				t.Errorf("profile Authorization = %q", got)
			}
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"6"}`))
		default:
			http.NotFound(w, r)
		}
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "cached-access", RefreshToken: "refresh-1", ExpiresAt: env.now.Add(time.Hour),
	})
	stores := &countingMailboxStore{Store: env.st}
	f := New(Deps{
		Store: stores, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now }, TokenRefreshSkew: 2 * time.Minute,
	})
	ctx := context.Background()
	initial := env.now
	prov, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("initial ForMailbox: %v", err)
	}
	if _, err := prov.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("initial CaptureBoundary: %v", err)
	}
	_ = prov.Close()
	if got := stores.credentialReads.Load(); got != 1 {
		t.Fatalf("credential reads after warm = %d, want 1", got)
	}
	// One second before the skew boundary the cached token is still reused.
	env.now = initial.Add(time.Hour - 2*time.Minute - time.Second)
	prov, err = f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("before-skew ForMailbox: %v", err)
	}
	if _, err := prov.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("before-skew CaptureBoundary: %v", err)
	}
	_ = prov.Close()
	// The bounded cache age re-reads the stored credential once before the
	// skew boundary, but still reuses the same stored access token.
	if got := stores.credentialReads.Load(); got != 2 {
		t.Fatalf("credential reads before skew = %d, want 2", got)
	}
	if got := tokenCalls.Load(); got != 0 {
		t.Fatalf("token calls before skew = %d, want 0", got)
	}
	// At the boundary the token is no longer fresh and must refresh.
	env.now = initial.Add(time.Hour - 2*time.Minute)
	expectedAuth.Store("Bearer refreshed-access")
	prov, err = f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("boundary ForMailbox: %v", err)
	}
	defer func() { _ = prov.Close() }()
	if _, err := prov.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("boundary CaptureBoundary: %v", err)
	}
	if got := stores.credentialReads.Load(); got != 3 {
		t.Fatalf("credential reads at boundary = %d, want 3", got)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token calls at boundary = %d, want 1", got)
	}
	secret := env.readOAuthSecret(t, mb.ID)
	if secret.AccessToken != "refreshed-access" || secret.RefreshToken != "refresh-2" ||
		!secret.ExpiresAt.Equal(env.now.Add(time.Hour)) {
		t.Fatalf("persisted boundary secret = %+v", secret)
	}
}

func TestFactoryConcurrentRefreshSingleFlightAndCache(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls atomic.Int32
	tokenStarted := make(chan struct{}, 1)
	release := make(chan struct{})
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/gmail":
			if tokenCalls.Add(1) == 1 {
				tokenStarted <- struct{}{}
				<-release
			}
			_, _ = w.Write([]byte(`{"access_token":"concurrent-cached","refresh_token":"concurrent-refresh","expires_in":3600,"token_type":"Bearer"}`))
		case "/gmail/v1/users/me/profile":
			if got := r.Header.Get("Authorization"); got != "Bearer concurrent-cached" {
				t.Errorf("profile Authorization = %q", got)
			}
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"7"}`))
		default:
			http.NotFound(w, r)
		}
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "expired", RefreshToken: "single-flight-refresh",
		ExpiresAt: env.now.Add(-time.Minute),
	})
	stores := &countingMailboxStore{Store: env.st}
	f := New(Deps{
		Store: stores, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	const workers = 8
	var wg sync.WaitGroup
	var okCount atomic.Int32
	var firstErr atomic.Value
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			prov, err := f.ForMailbox(context.Background(), mb)
			if err != nil {
				firstErr.CompareAndSwap(nil, err)
				return
			}
			if prov != nil {
				okCount.Add(1)
				_ = prov.Close()
			}
		}()
	}
	<-tokenStarted
	time.Sleep(30 * time.Millisecond)
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token calls while refresh blocked = %d, want 1", got)
	}
	close(release)
	wg.Wait()
	if v := firstErr.Load(); v != nil {
		t.Fatalf("concurrent ForMailbox error: %v", v)
	}
	if got := okCount.Load(); got != workers {
		t.Fatalf("successful ForMailbox calls = %d, want %d", got, workers)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token calls = %d, want 1", got)
	}
	if got := stores.mailboxReads.Load(); got != 1 {
		t.Fatalf("mailbox reads = %d, want 1", got)
	}
	if got := stores.credentialReads.Load(); got != 1 {
		t.Fatalf("credential reads = %d, want 1", got)
	}
	prov, err := f.ForMailbox(context.Background(), mb)
	if err != nil {
		t.Fatalf("cached ForMailbox: %v", err)
	}
	defer func() { _ = prov.Close() }()
	if _, err := prov.CaptureBoundary(context.Background(), "INBOX"); err != nil {
		t.Fatalf("cached CaptureBoundary: %v", err)
	}
	if got := stores.mailboxReads.Load(); got != 1 {
		t.Fatalf("mailbox reads after cached use = %d, want 1", got)
	}
	if got := stores.credentialReads.Load(); got != 1 {
		t.Fatalf("credential reads after cached use = %d, want 1", got)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token calls after cached use = %d, want 1", got)
	}
}

func TestFactoryInvalidateTokenEvictsCachedAccessToken(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls atomic.Int32
	var expectedAuth atomic.Value
	expectedAuth.Store("Bearer cached-access")
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/gmail":
			n := tokenCalls.Add(1)
			_, _ = fmt.Fprintf(w, `{"access_token":"forced-%d","refresh_token":"refresh-x","expires_in":3600,"token_type":"Bearer"}`, n)
		case "/gmail/v1/users/me/profile":
			if got := r.Header.Get("Authorization"); got != expectedAuth.Load().(string) {
				t.Errorf("profile Authorization = %q", got)
			}
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"8"}`))
		default:
			http.NotFound(w, r)
		}
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "cached-access", RefreshToken: "refresh-x", ExpiresAt: env.now.Add(2 * time.Hour),
	})
	stores := &countingMailboxStore{Store: env.st}
	f := New(Deps{
		Store: stores, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	ctx := context.Background()
	prov, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("ForMailbox: %v", err)
	}
	defer func() { _ = prov.Close() }()
	if _, err := prov.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("cached CaptureBoundary: %v", err)
	}
	if got := stores.credentialReads.Load(); got != 1 {
		t.Fatalf("credential reads before invalidation = %d, want 1", got)
	}
	f.InvalidateToken(mb.ID)
	expectedAuth.Store("Bearer forced-1")
	if _, err := prov.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("CaptureBoundary after invalidation: %v", err)
	}
	if got := stores.credentialReads.Load(); got != 2 {
		t.Fatalf("credential reads after invalidation = %d, want 2", got)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token calls after invalidation = %d, want 1", got)
	}
	if _, err := prov.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("second CaptureBoundary after invalidation: %v", err)
	}
	if got := stores.credentialReads.Load(); got != 2 {
		t.Fatalf("credential reads after forced token cached = %d, want 2", got)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token calls after cached forced token = %d, want 1", got)
	}
	if secret := env.readOAuthSecret(t, mb.ID); secret.AccessToken != "forced-1" {
		t.Fatalf("persisted token after invalidation = %+v", secret)
	}
}

func TestFactoryCacheValidatesCredentialVersionNotCallerMailboxPointer(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls, profileCalls atomic.Int32
	var expectedAuth atomic.Value
	expectedAuth.Store("Bearer old-access")
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/gmail":
			tokenCalls.Add(1)
			http.Error(w, "unexpected refresh", http.StatusInternalServerError)
		case "/gmail/v1/users/me/profile":
			profileCalls.Add(1)
			if got := r.Header.Get("Authorization"); got != expectedAuth.Load().(string) {
				t.Errorf("profile Authorization = %q", got)
			}
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"11"}`))
		default:
			http.NotFound(w, r)
		}
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "old-access", RefreshToken: "refresh-1", ExpiresAt: env.now.Add(2 * time.Hour),
	})
	stores := &metadataCountingStore{countingMailboxStore: &countingMailboxStore{Store: env.st}}
	f := New(Deps{
		Store: stores, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	ctx := context.Background()
	warm, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("warm ForMailbox: %v", err)
	}
	if _, err := warm.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("warm CaptureBoundary: %v", err)
	}
	_ = warm.Close()
	if got := stores.credentialReads.Load(); got != 1 {
		t.Fatalf("credential reads after warm = %d, want 1", got)
	}
	if stores.metadataReads.Load() == 0 {
		t.Fatal("credential metadata was not consulted for cache validation")
	}

	// Replace the stored credential without touching the old *Mailbox pointer.
	updatedAt := env.now.Add(time.Second)
	raw, err := json.Marshal(domain.OAuthSecret{
		AccessToken: "replacement-access", RefreshToken: "refresh-2",
		ExpiresAt: env.now.Add(3 * time.Hour), Email: mb.Email, AccountID: mb.ProviderAccountID,
	})
	if err != nil {
		t.Fatalf("marshal replacement secret: %v", err)
	}
	sealed, err := env.cipher.Seal(raw, "mailbox-credential:"+mb.ID)
	if err != nil {
		t.Fatalf("seal replacement secret: %v", err)
	}
	if err := env.st.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID: mb.ID, Kind: "oauth", Ciphertext: sealed, UpdatedAt: updatedAt,
	}); err != nil {
		t.Fatalf("PutCredential replacement: %v", err)
	}
	if !mb.UpdatedAt.Equal(env.now) {
		t.Fatalf("test mailbox pointer UpdatedAt = %v, want stale %v", mb.UpdatedAt, env.now)
	}
	expectedAuth.Store("Bearer replacement-access")
	updated, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("ForMailbox with stale pointer: %v", err)
	}
	if _, err := updated.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("CaptureBoundary with stale pointer: %v", err)
	}
	_ = updated.Close()
	if got := stores.credentialReads.Load(); got != 2 {
		t.Fatalf("credential reads after replacement = %d, want 2", got)
	}
	if got := tokenCalls.Load(); got != 0 {
		t.Fatalf("token calls after fresh replacement = %d, want 0", got)
	}
	// The replacement version is now cached: another lookup with the same old
	// pointer validates against metadata and does not decrypt again.
	again, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("cached replacement ForMailbox: %v", err)
	}
	if _, err := again.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("cached replacement CaptureBoundary: %v", err)
	}
	_ = again.Close()
	if got := stores.credentialReads.Load(); got != 2 {
		t.Fatalf("credential reads on cached replacement = %d, want 2", got)
	}
	if got := tokenCalls.Load(); got != 0 {
		t.Fatalf("token calls on cached replacement = %d, want 0", got)
	}
	if got := profileCalls.Load(); got != 3 {
		t.Fatalf("profile calls = %d, want 3", got)
	}
}

func TestFactoryProvider401EvictsRejectedTokenWithoutRetry(t *testing.T) {
	t.Run("gmail", func(t *testing.T) {
		env := newFactoryEnv(t)
		fake := newFakeFactoryServer(t)
		var tokenCalls, profileCalls atomic.Int32
		fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token/gmail":
				tokenCalls.Add(1)
				_ = r.ParseForm()
				if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "refresh-1" {
					t.Errorf("refresh form = %v", r.Form)
				}
				_, _ = w.Write([]byte(`{"access_token":"after-401","refresh_token":"refresh-2","expires_in":3600,"token_type":"Bearer"}`))
			case "/gmail/v1/users/me/profile":
				profileCalls.Add(1)
				if r.Header.Get("Authorization") == "Bearer stale-access" {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"error":{"code":401}}`))
					return
				}
				if got := r.Header.Get("Authorization"); got != "Bearer after-401" {
					t.Errorf("profile Authorization = %q", got)
				}
				_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"12"}`))
			default:
				http.NotFound(w, r)
			}
		})
		mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
			AccessToken: "stale-access", RefreshToken: "refresh-1", ExpiresAt: env.now.Add(2 * time.Hour),
		})
		f := New(Deps{
			Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
			GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
			Now: func() time.Time { return env.now },
		})
		ctx := context.Background()
		prov, err := f.ForMailbox(ctx, mb)
		if err != nil {
			t.Fatalf("ForMailbox: %v", err)
		}
		defer func() { _ = prov.Close() }()
		if _, err := prov.CaptureBoundary(ctx, "INBOX"); !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("401 CaptureBoundary error = %v, want ErrUnauthorized", err)
		}
		if got := profileCalls.Load(); got != 1 {
			t.Fatalf("profile calls after 401 = %d, want 1 (no transport retry)", got)
		}
		if got := tokenCalls.Load(); got != 0 {
			t.Fatalf("token calls inside failed 401 request = %d, want 0", got)
		}
		if _, err := prov.CaptureBoundary(ctx, "INBOX"); err != nil {
			t.Fatalf("CaptureBoundary after 401 eviction: %v", err)
		}
		if got := tokenCalls.Load(); got != 1 {
			t.Fatalf("token calls after 401 eviction = %d, want 1", got)
		}
		if got := profileCalls.Load(); got != 2 {
			t.Fatalf("profile calls after refresh = %d, want 2", got)
		}
		secret := env.readOAuthSecret(t, mb.ID)
		if secret.AccessToken != "after-401" || secret.RefreshToken != "refresh-2" {
			t.Fatalf("credential after 401 refresh = %+v", secret)
		}
		// A late 401 for the already-superseded token must not evict the newer
		// token or trigger another refresh.
		f.invalidateRejectedToken(mb.ID, "stale-access")
		if _, err := prov.CaptureBoundary(ctx, "INBOX"); err != nil {
			t.Fatalf("CaptureBoundary with newer cached token: %v", err)
		}
		if got := tokenCalls.Load(); got != 1 {
			t.Fatalf("token calls after superseded 401 = %d, want 1", got)
		}
		if got := profileCalls.Load(); got != 3 {
			t.Fatalf("profile calls after superseded 401 = %d, want 3", got)
		}
	})

	t.Run("graph", func(t *testing.T) {
		env := newFactoryEnv(t)
		fake := newFakeFactoryServer(t)
		var tokenCalls, folderCalls atomic.Int32
		fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token/graph":
				tokenCalls.Add(1)
				_ = r.ParseForm()
				if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "graph-refresh-1" {
					t.Errorf("refresh form = %v", r.Form)
				}
				_, _ = w.Write([]byte(`{"access_token":"graph-after-401","refresh_token":"graph-refresh-2","expires_in":3600,"token_type":"Bearer"}`))
			case "/graph/v1.0/me/mailFolders":
				folderCalls.Add(1)
				if r.Header.Get("Authorization") == "Bearer graph-stale" {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken"}}`))
					return
				}
				if got := r.Header.Get("Authorization"); got != "Bearer graph-after-401" {
					t.Errorf("Graph Authorization = %q", got)
				}
				_, _ = w.Write([]byte(`{"value":[]}`))
			default:
				http.NotFound(w, r)
			}
		})
		mb := env.createOAuthMailbox(t, domain.ProviderGraph, "owner@example.com", domain.OAuthSecret{
			AccessToken: "graph-stale", RefreshToken: "graph-refresh-1", ExpiresAt: env.now.Add(2 * time.Hour),
		})
		f := New(Deps{
			Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
			GraphBaseURL: fake.server.URL + "/graph/v1.0", GraphTokenURL: fake.server.URL + "/token/graph",
			Now: func() time.Time { return env.now },
		})
		ctx := context.Background()
		prov, err := f.ForMailbox(ctx, mb)
		if err != nil {
			t.Fatalf("ForMailbox graph: %v", err)
		}
		defer func() { _ = prov.Close() }()
		if _, err := prov.ListFolders(ctx); !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("401 ListFolders error = %v, want ErrUnauthorized", err)
		}
		if got := folderCalls.Load(); got != 1 {
			t.Fatalf("folder calls after 401 = %d, want 1", got)
		}
		if got := tokenCalls.Load(); got != 0 {
			t.Fatalf("token calls inside failed Graph request = %d, want 0", got)
		}
		if _, err := prov.ListFolders(ctx); err != nil {
			t.Fatalf("ListFolders after 401 eviction: %v", err)
		}
		if got := tokenCalls.Load(); got != 1 {
			t.Fatalf("Graph token calls after 401 eviction = %d, want 1", got)
		}
		if got := folderCalls.Load(); got != 2 {
			t.Fatalf("Graph folder calls after refresh = %d, want 2", got)
		}
		secret := env.readOAuthSecret(t, mb.ID)
		if secret.AccessToken != "graph-after-401" || secret.RefreshToken != "graph-refresh-2" {
			t.Fatalf("Graph credential after 401 refresh = %+v", secret)
		}
	})
}

func TestFactoryConcurrent401RefreshesOnce(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	const workers = 8
	var tokenCalls atomic.Int32
	var staleStarted atomic.Int32
	allStarted := make(chan struct{})
	releaseStale := make(chan struct{})
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/gmail":
			n := tokenCalls.Add(1)
			if n > 1 {
				t.Errorf("token endpoint called %d times, want 1", n)
			}
			_, _ = w.Write([]byte(`{"access_token":"concurrent-after-401","refresh_token":"refresh-2","expires_in":3600,"token_type":"Bearer"}`))
		case "/gmail/v1/users/me/profile":
			if r.Header.Get("Authorization") == "Bearer stale-access" {
				if int(staleStarted.Add(1)) == workers {
					close(allStarted)
				}
				<-releaseStale
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":401}}`))
				return
			}
			if got := r.Header.Get("Authorization"); got != "Bearer concurrent-after-401" {
				t.Errorf("profile Authorization = %q", got)
			}
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"13"}`))
		default:
			http.NotFound(w, r)
		}
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "stale-access", RefreshToken: "refresh-1", ExpiresAt: env.now.Add(2 * time.Hour),
	})
	f := New(Deps{
		Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	ctx := context.Background()
	prov, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("ForMailbox: %v", err)
	}
	defer func() { _ = prov.Close() }()
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := prov.CaptureBoundary(ctx, "INBOX"); !errors.Is(err, domain.ErrUnauthorized) {
				t.Errorf("concurrent 401 CaptureBoundary error = %v, want ErrUnauthorized", err)
			}
		}()
	}
	select {
	case <-allStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent requests did not reach the provider")
	}
	close(releaseStale)
	wg.Wait()
	if got := tokenCalls.Load(); got != 0 {
		t.Fatalf("token calls during 401 responses = %d, want 0", got)
	}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := prov.CaptureBoundary(ctx, "INBOX"); err != nil {
				t.Errorf("CaptureBoundary after 401 eviction: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token calls after concurrent 401 recovery = %d, want 1", got)
	}
	if secret := env.readOAuthSecret(t, mb.ID); secret.AccessToken != "concurrent-after-401" {
		t.Fatalf("credential after concurrent 401 recovery = %+v", secret)
	}
}

func TestFactoryRefreshFailureDoesNotServeCachedToken(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls, profileCalls atomic.Int32
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/gmail":
			tokenCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/gmail/v1/users/me/profile":
			profileCalls.Add(1)
			t.Error("profile request used the stale access token")
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"9"}`))
		default:
			http.NotFound(w, r)
		}
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "cached-access", RefreshToken: "refresh-1", ExpiresAt: env.now.Add(2 * time.Hour),
	})
	f := New(Deps{
		Store: env.st, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	ctx := context.Background()
	prov, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("ForMailbox: %v", err)
	}
	defer func() { _ = prov.Close() }()
	f.InvalidateToken(mb.ID)
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := prov.CaptureBoundary(ctx, "INBOX"); !errors.Is(err, domain.ErrUnavailable) {
			t.Fatalf("failed refresh attempt %d error = %v, want ErrUnavailable", attempt, err)
		}
	}
	if got := tokenCalls.Load(); got != 2 {
		t.Fatalf("token calls = %d, want 2 refresh attempts without stale reuse", got)
	}
	if got := profileCalls.Load(); got != 0 {
		t.Fatalf("profile requests = %d, want 0", got)
	}
	if _, err := f.ForMailbox(ctx, mb); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("ForMailbox after failed refresh error = %v, want ErrUnavailable", err)
	}
	if got := profileCalls.Load(); got != 0 {
		t.Fatalf("profile requests after failed refresh = %d, want 0", got)
	}
	secret := env.readOAuthSecret(t, mb.ID)
	if secret.AccessToken != "cached-access" || secret.RefreshToken != "refresh-1" {
		t.Fatalf("failed refresh modified persisted secret = %+v", secret)
	}
}

func TestFactoryCacheInvalidatedOnReauthorizationAndClientConfigChange(t *testing.T) {
	env := newFactoryEnv(t)
	fake := newFakeFactoryServer(t)
	var tokenCalls atomic.Int32
	var expectedAuth, tokenClientID, tokenClientSecret atomic.Value
	expectedAuth.Store("Bearer old-access")
	fake.setHandle(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token/gmail":
			tokenCalls.Add(1)
			_ = r.ParseForm()
			tokenClientID.Store(r.Form.Get("client_id"))
			tokenClientSecret.Store(r.Form.Get("client_secret"))
			if got := r.Form.Get("refresh_token"); got != "reauth-refresh" {
				t.Errorf("refresh_token = %q, want reauth-refresh", got)
			}
			_, _ = w.Write([]byte(`{"access_token":"config-access","refresh_token":"reauth-refresh","expires_in":3600,"token_type":"Bearer"}`))
		case "/gmail/v1/users/me/profile":
			if got := r.Header.Get("Authorization"); got != expectedAuth.Load().(string) {
				t.Errorf("profile Authorization = %q", got)
			}
			_, _ = w.Write([]byte(`{"emailAddress":"owner@example.com","historyId":"10"}`))
		default:
			http.NotFound(w, r)
		}
	})
	mb := env.createOAuthMailbox(t, domain.ProviderGmail, "owner@example.com", domain.OAuthSecret{
		AccessToken: "old-access", RefreshToken: "old-refresh", ExpiresAt: env.now.Add(2 * time.Hour),
	})
	stores := &countingMailboxStore{Store: env.st}
	f := New(Deps{
		Store: stores, Cipher: env.cipher, Bootstrap: env.bs, HTTPClient: fake.server.Client(),
		GmailBaseURL: fake.server.URL + "/gmail/v1", GmailTokenURL: fake.server.URL + "/token/gmail",
		Now: func() time.Time { return env.now },
	})
	ctx := context.Background()
	oldProv, err := f.ForMailbox(ctx, mb)
	if err != nil {
		t.Fatalf("initial ForMailbox: %v", err)
	}
	defer func() { _ = oldProv.Close() }()
	if _, err := oldProv.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("initial CaptureBoundary: %v", err)
	}
	if got := stores.credentialReads.Load(); got != 1 {
		t.Fatalf("credential reads after warm = %d, want 1", got)
	}

	// Reauthorization updates both the mailbox metadata and its credential.
	stored, err := env.st.Mailboxes().GetMailbox(ctx, mb.ID)
	if err != nil {
		t.Fatalf("GetMailbox: %v", err)
	}
	stored.UpdatedAt = env.now.Add(time.Minute)
	if err := env.st.Mailboxes().UpdateMailbox(ctx, stored); err != nil {
		t.Fatalf("UpdateMailbox: %v", err)
	}
	raw, err := json.Marshal(domain.OAuthSecret{
		AccessToken: "reauth-access", RefreshToken: "reauth-refresh",
		ExpiresAt: env.now.Add(2 * time.Hour), Email: "owner@example.com", AccountID: stored.ProviderAccountID,
	})
	if err != nil {
		t.Fatalf("marshal reauth secret: %v", err)
	}
	sealed, err := env.cipher.Seal(raw, "mailbox-credential:"+mb.ID)
	if err != nil {
		t.Fatalf("seal reauth secret: %v", err)
	}
	if err := env.st.Mailboxes().PutCredential(ctx, &domain.MailboxCredential{
		MailboxID: mb.ID, Kind: "oauth", Ciphertext: sealed, UpdatedAt: stored.UpdatedAt,
	}); err != nil {
		t.Fatalf("PutCredential reauth: %v", err)
	}
	expectedAuth.Store("Bearer reauth-access")
	reauthProv, err := f.ForMailbox(ctx, stored)
	if err != nil {
		t.Fatalf("reauth ForMailbox: %v", err)
	}
	defer func() { _ = reauthProv.Close() }()
	if _, err := reauthProv.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("reauth CaptureBoundary: %v", err)
	}
	if got := stores.credentialReads.Load(); got != 2 {
		t.Fatalf("credential reads after reauth = %d, want 2", got)
	}
	if got := tokenCalls.Load(); got != 0 {
		t.Fatalf("token calls after reauth = %d, want 0", got)
	}

	// Switching the OAuth client configuration invalidates the cached token.
	profile, err := env.bs.Load()
	if err != nil {
		t.Fatalf("Load profile: %v", err)
	}
	newClientSecret, err := env.cipher.Seal([]byte("new-gmail-secret"), "profile:oauth-client-secret:gmail")
	if err != nil {
		t.Fatalf("seal new client secret: %v", err)
	}
	profile.OAuth["gmail"] = bootstrap.OAuthClientConfig{
		ClientID: "gmail-client-id-2", ClientSecretCipher: newClientSecret,
	}
	if err := env.bs.Save(profile); err != nil {
		t.Fatalf("Save profile: %v", err)
	}
	cfgProv, err := f.ForMailbox(ctx, stored)
	if err != nil {
		t.Fatalf("config-change ForMailbox: %v", err)
	}
	defer func() { _ = cfgProv.Close() }()
	if _, err := cfgProv.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("config-change CaptureBoundary: %v", err)
	}
	if got := stores.credentialReads.Load(); got != 3 {
		t.Fatalf("credential reads after client config change = %d, want 3", got)
	}
	if got := tokenCalls.Load(); got != 0 {
		t.Fatalf("token calls after client config change = %d, want 0", got)
	}

	f.InvalidateToken(mb.ID)
	expectedAuth.Store("Bearer config-access")
	if _, err := cfgProv.CaptureBoundary(ctx, "INBOX"); err != nil {
		t.Fatalf("forced refresh CaptureBoundary: %v", err)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("token calls after forced refresh = %d, want 1", got)
	}
	if got := tokenClientID.Load(); got != "gmail-client-id-2" {
		t.Fatalf("refresh client_id = %v", got)
	}
	if got := tokenClientSecret.Load(); got != "new-gmail-secret" {
		t.Fatalf("refresh client_secret = %v", got)
	}
	if secret := env.readOAuthSecret(t, mb.ID); secret.AccessToken != "config-access" {
		t.Fatalf("persisted token after config refresh = %+v", secret)
	}

	// Revocation invalidates the cache and never serves the old token again.
	if err := env.st.Mailboxes().DeleteCredential(ctx, mb.ID); err != nil {
		t.Fatalf("DeleteCredential: %v", err)
	}
	f.InvalidateToken(mb.ID)
	if _, err := f.ForMailbox(ctx, stored); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("revoked mailbox error = %v, want ErrNotFound", err)
	}
}

func TestFactoryTokenEndpointSelection(t *testing.T) {
	f := New(Deps{GmailTokenURL: "http://exact/gmail", GraphTokenURL: "http://exact/graph", OAuthBaseURL: "http://base"})
	if got := f.tokenEndpoint(oauth.ProviderGmail); got != "http://exact/gmail" {
		t.Fatalf("gmail endpoint = %q", got)
	}
	if got := f.tokenEndpoint(oauth.ProviderGraph); got != "http://exact/graph" {
		t.Fatalf("graph endpoint = %q", got)
	}
	f = New(Deps{OAuthBaseURL: "http://base/"})
	if got := f.tokenEndpoint(oauth.ProviderGmail); got != "http://base/token" {
		t.Fatalf("derived gmail endpoint = %q", got)
	}
	f = New(Deps{OAuthBaseURL: "http://base/token"})
	if got := f.tokenEndpoint(oauth.ProviderGmail); got != "http://base/token" {
		t.Fatalf("explicit token base = %q", got)
	}
	f = New(Deps{})
	if got := f.tokenEndpoint(oauth.ProviderGmail); got != "https://oauth2.googleapis.com/token" {
		t.Fatalf("default gmail endpoint = %q", got)
	}
	if got := f.tokenEndpoint(oauth.ProviderGraph); got != "https://login.microsoftonline.com/common/oauth2/v2.0/token" {
		t.Fatalf("default graph endpoint = %q", got)
	}
}
