package realtime

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/store"
)

type pushProvider struct {
	domain.Provider
	domain.PushSubscriptionManager
	mu         sync.Mutex
	clientSt   string
	deleted    string
	lifecycle  string
	createdURL string
}

func (p *pushProvider) CreateInboxSubscription(ctx context.Context, notificationURL, lifecycleURL, clientState string, expiration time.Time) (domain.PushSubscription, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clientSt = clientState
	p.createdURL = notificationURL
	p.lifecycle = lifecycleURL
	return domain.PushSubscription{ID: "sub-1", Expiration: expiration}, nil
}
func (p *pushProvider) RenewSubscription(ctx context.Context, id string, expiration time.Time) (time.Time, error) {
	return expiration, nil
}
func (p *pushProvider) DeleteSubscription(ctx context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deleted = id
	return nil
}
func (p *pushProvider) Kind() string { return "graph" }
func (p *pushProvider) Close() error { return nil }

type pushProviders struct{ p *pushProvider }

func (s pushProviders) ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	return s.p, nil
}

func TestGraphSubscriptionSecretsAndWebhookValidation(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "mail.db"), 1)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer st.Close()
	if err := store.Migrate(ctx, st); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	mb := &domain.Mailbox{
		ID: "mbg", Name: "Graph", Email: "owner@example.com", Provider: domain.ProviderGraph,
		State: domain.MailboxActive, CreatedAt: time.Now().UTC(),
	}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	prov := &pushProvider{}
	triggers := make(chan string, 4)
	now := time.Now().UTC()
	svc := New(Options{
		Store: st, Providers: pushProviders{p: prov},
		PublicBaseURL: func() string { return "https://mail.example.test" },
		Trigger: func(ctx context.Context, mailboxID string) error {
			triggers <- mailboxID
			return nil
		},
		Now: func() time.Time { return now },
	})
	svc.ensureGraphSubscription(ctx, mb)
	prov.mu.Lock()
	clientState := prov.clientSt
	notificationURL := prov.createdURL
	lifecycleURL := prov.lifecycle
	prov.mu.Unlock()
	if clientState == "" || notificationURL != "https://mail.example.test/api/providers/graph/notifications" ||
		lifecycleURL != notificationURL {
		t.Fatalf("subscription args state=%q url=%q lifecycle=%q", clientState, notificationURL, lifecycleURL)
	}
	raw, err := st.Meta().Get(ctx, "realtime.graph.mbg")
	if err != nil {
		t.Fatalf("meta: %v", err)
	}
	if strings.Contains(raw, clientState) {
		t.Fatal("plaintext clientState was persisted")
	}
	var saved graphSubscriptionState
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatalf("meta json: %v", err)
	}
	if saved.SubscriptionID != "sub-1" || len(saved.ClientState) != 64 {
		t.Fatalf("saved subscription = %+v", saved)
	}
	// Wrong clientState and unknown subscription are ignored.
	svc.HandleGraphEvents(ctx, []GraphEvent{{SubscriptionID: "sub-1", ClientState: "wrong"}})
	svc.HandleGraphEvents(ctx, []GraphEvent{{SubscriptionID: "other", ClientState: clientState}})
	select {
	case id := <-triggers:
		t.Fatalf("invalid event triggered mailbox %s", id)
	default:
	}
	svc.HandleGraphEvents(ctx, []GraphEvent{{SubscriptionID: "sub-1", ClientState: clientState, ChangeType: "created"}})
	select {
	case id := <-triggers:
		if id != "mbg" {
			t.Fatalf("triggered %s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("valid notification did not trigger sync")
	}
	// Lifecycle events mark the subscription for re-creation.
	svc.HandleGraphEvents(ctx, []GraphEvent{{SubscriptionID: "sub-1", ClientState: clientState, LifecycleEvent: "subscriptionRemoved"}})
	raw, _ = st.Meta().Get(ctx, "realtime.graph.mbg")
	if err := json.Unmarshal([]byte(raw), &saved); err != nil || saved.Status != "resubscribe" {
		t.Fatalf("lifecycle state = %+v, %v", saved, err)
	}
	svc.RemoveMailbox(ctx, "mbg")
	prov.mu.Lock()
	deleted := prov.deleted
	prov.mu.Unlock()
	if deleted != "sub-1" {
		t.Fatalf("deleted subscription = %q", deleted)
	}
	if _, err := st.Meta().Get(ctx, "realtime.graph.mbg"); err == nil {
		t.Fatal("subscription meta survived mailbox removal")
	}
}
