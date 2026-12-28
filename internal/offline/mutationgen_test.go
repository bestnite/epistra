package offline

import (
	"context"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/mutationgen"
)

type staleArchiveProvider struct {
	*archiveProvider
	mu    sync.Mutex
	hook  func()
	calls map[string]int
}

func (p *staleArchiveProvider) ListFolderPage(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
	p.mu.Lock()
	if p.calls == nil {
		p.calls = map[string]int{}
	}
	p.calls[folderID]++
	hook := p.hook
	p.mu.Unlock()
	if folderID == "INBOX" && hook != nil {
		hook()
	}
	return p.archiveProvider.ListFolderPage(ctx, folderID, pageToken, limit)
}

func TestArchiveEnumerationSkipsStalePageGenerationAndRetries(t *testing.T) {
	ctx := context.Background()
	st := openOfflineStore(t)
	now := time.Now().UTC()
	mb := &domain.Mailbox{
		ID: "mb1", Name: "Test", Email: "owner@example.com", Provider: domain.ProviderIMAP,
		State: domain.MailboxActive, CreatedAt: now,
	}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	prov := &staleArchiveProvider{archiveProvider: &archiveProvider{folders: map[string][]domain.MessageMeta{
		"INBOX": {{ProviderID: "m1", Subject: "one"}},
	}}}
	svc := New(Options{
		Store: st, Providers: archiveProviders{p: prov}, Prefetcher: &archivePrefetcher{},
		Events: events.New(), Now: func() time.Time { return now },
		EnumRetryDelays: []time.Duration{0, 0},
	})
	var once sync.Once
	prov.hook = func() {
		once.Do(func() {
			if err := mutationgen.Bump(ctx, st, mb.ID); err != nil {
				t.Fatalf("Bump: %v", err)
			}
		})
	}
	if err := svc.enumerate(ctx, mb, time.Time{}); err != nil {
		t.Fatalf("enumerate: %v", err)
	}
	prov.mu.Lock()
	calls := prov.calls["INBOX"]
	prov.mu.Unlock()
	if calls != 2 {
		t.Fatalf("INBOX page calls = %d, want 2 (stale request retried)", calls)
	}
	if _, err := st.Messages().GetMessage(ctx, domain.MessageID(mb.ID, "m1")); err != nil {
		t.Fatalf("retried page did not store message: %v", err)
	}
}
