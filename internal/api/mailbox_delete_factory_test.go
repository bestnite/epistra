package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/domain"
	"mail/internal/mail/factory"
)

type recordingTokenInvalidator struct {
	ids []string
}

func (r *recordingTokenInvalidator) InvalidateToken(mailboxID string) {
	r.ids = append(r.ids, mailboxID)
}

func TestInvalidateFactoryTokenUsesOptionalCapability(t *testing.T) {
	invalidateFactoryToken(nil, "mb_nil")
	invalidateFactoryToken(struct{}{}, "mb_plain")
	var typedNil *factory.Factory
	invalidateFactoryToken(typedNil, "mb_typed_nil")

	fake := &recordingTokenInvalidator{}
	invalidateFactoryToken(fake, "mb_fake")
	if len(fake.ids) != 1 || fake.ids[0] != "mb_fake" {
		t.Fatalf("invalidated ids = %#v, want [mb_fake]", fake.ids)
	}
}

func TestMailboxDeleteInvalidatesFactoryTokenCache(t *testing.T) {
	e := newMailTestEnv(t)
	profile, err := e.rt.Bootstrap().Load()
	if err != nil || profile == nil {
		t.Fatalf("Load profile: profile=%v err=%v", profile, err)
	}
	if profile.OAuth == nil {
		profile.OAuth = map[string]bootstrap.OAuthClientConfig{}
	}
	sealedClientSecret, err := e.core.Cipher.Seal([]byte("gmail-client-secret"), "profile:oauth-client-secret:gmail")
	if err != nil {
		t.Fatalf("seal oauth client secret: %v", err)
	}
	profile.OAuth["gmail"] = bootstrap.OAuthClientConfig{
		ClientID:           "gmail-client-id",
		ClientSecretCipher: sealedClientSecret,
	}
	if err := e.rt.Bootstrap().Save(profile); err != nil {
		t.Fatalf("Save profile: %v", err)
	}

	var mu sync.Mutex
	tokenCalls := 0
	tokenCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return tokenCalls
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token/gmail" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		tokenCalls++
		n := tokenCalls
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"refreshed-%d","refresh_token":"refresh-x","expires_in":3600,"token_type":"Bearer"}`, n)
	}))
	t.Cleanup(srv.Close)
	e.core.Factory = factory.New(factory.Deps{
		Store:         e.core.Store,
		Cipher:        e.core.Cipher,
		Bootstrap:     e.rt.Bootstrap(),
		HTTPClient:    srv.Client(),
		GmailTokenURL: srv.URL + "/token/gmail",
	})

	cases := []struct {
		name     string
		blockers bool
		query    string
	}{
		{"normal delete", false, ""},
		{"force discard delete", true, "?force=true&discard=true"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			mailboxID := fmt.Sprintf("mb_del_factory_%d", i)
			mb := &domain.Mailbox{
				ID:                mailboxID,
				Name:              "Gmail",
				Provider:          domain.ProviderGmail,
				Email:             "owner@example.test",
				ProviderAccountID: "acct-" + mailboxID,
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
				AccessToken:  "cached-access",
				RefreshToken: "refresh-x",
				TokenType:    "Bearer",
				ExpiresAt:    time.Now().UTC().Add(2 * time.Hour),
				AccountID:    mb.ProviderAccountID,
				Email:        mb.Email,
			})
			if err != nil {
				t.Fatalf("marshal oauth secret: %v", err)
			}
			sealed, err := e.core.Cipher.Seal(raw, "mailbox-credential:"+mailboxID)
			if err != nil {
				t.Fatalf("seal oauth secret: %v", err)
			}
			cred := &domain.MailboxCredential{
				MailboxID: mailboxID, Kind: "oauth", Ciphertext: sealed, UpdatedAt: now,
			}
			if err := e.core.Store.Mailboxes().PutCredential(e.ctx, cred); err != nil {
				t.Fatalf("PutCredential: %v", err)
			}
			if tc.blockers {
				if err := e.core.Store.Drafts().CreateDraft(e.ctx, &domain.Draft{
					ID: "dr_" + mailboxID, MailboxID: mailboxID, Version: 1, Mode: "rich", Subject: "Blocked draft",
					To: []domain.Address{}, Cc: []domain.Address{}, Bcc: []domain.Address{},
					Status: "draft", CreatedAt: now, UpdatedAt: now,
				}); err != nil {
					t.Fatalf("CreateDraft: %v", err)
				}
			}

			// Warm the factory's access-token cache with the stored credential.
			baseline := tokenCount()
			prov, err := e.core.Factory.ForMailbox(e.ctx, mb)
			if err != nil {
				t.Fatalf("ForMailbox warm: %v", err)
			}
			_ = prov.Close()
			if got := tokenCount(); got != baseline {
				t.Fatalf("warm token calls = %d, want %d", got, baseline)
			}

			if tc.blockers {
				status, _, body := e.do(http.MethodDelete, "/api/mailboxes/"+mailboxID, nil, true, true)
				mailTestWantStatus(t, "blocked delete", status, http.StatusConflict, body)
				if _, err := e.core.Store.Mailboxes().GetCredential(e.ctx, mailboxID); err != nil {
					t.Fatalf("blocked delete removed credential: %v", err)
				}
				// A failed delete must not invalidate the cached token.
				prov, err := e.core.Factory.ForMailbox(e.ctx, mb)
				if err != nil {
					t.Fatalf("ForMailbox after blocked delete: %v", err)
				}
				_ = prov.Close()
				if got := tokenCount(); got != baseline {
					t.Fatalf("blocked delete triggered token refresh: calls=%d want=%d", got, baseline)
				}
			}

			before := baseline
			status, _, body := e.do(http.MethodDelete, "/api/mailboxes/"+mailboxID+tc.query, nil, true, true)
			mailTestWantStatus(t, "delete mailbox", status, http.StatusOK, body)
			if _, err := e.core.Store.Mailboxes().GetCredential(e.ctx, mailboxID); err == nil {
				t.Fatalf("credential still exists after delete")
			}
			if got := tokenCount(); got != before {
				t.Fatalf("delete triggered token refresh: calls=%d want=%d", got, before)
			}

			// Recreate the same mailbox identity and credential. A cached token
			// would still match by mailbox revision/config unless the delete
			// invalidated it, in which case the next lookup must refresh.
			if err := e.core.Store.Mailboxes().CreateMailbox(e.ctx, mb); err != nil {
				t.Fatalf("recreate mailbox: %v", err)
			}
			if err := e.core.Store.Mailboxes().PutCredential(e.ctx, cred); err != nil {
				t.Fatalf("recreate credential: %v", err)
			}
			prov, err = e.core.Factory.ForMailbox(e.ctx, mb)
			if err != nil {
				t.Fatalf("ForMailbox after delete: %v", err)
			}
			_ = prov.Close()
			if got := tokenCount(); got != before+1 {
				t.Fatalf("token calls after delete invalidation = %d, want %d", got, before+1)
			}
		})
	}
}
