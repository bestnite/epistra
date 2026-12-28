package offline

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/store"
	mailsync "mail/internal/sync"
)

type archiveAuthMarker struct {
	mu    sync.Mutex
	calls []string
}

func (m *archiveAuthMarker) MarkNeedsReauth(ctx context.Context, mailboxID string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, mailboxID)
	return true, nil
}

func (m *archiveAuthMarker) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

type archiveProvider struct {
	domain.Provider
	folders map[string][]domain.MessageMeta
}

func (p *archiveProvider) Kind() string { return "imap" }
func (p *archiveProvider) ListFolders(ctx context.Context) ([]domain.Folder, error) {
	return []domain.Folder{
		{ID: "f-inbox", Name: "Inbox", ProviderID: "INBOX", Role: domain.FolderInbox},
		{ID: "f-archive", Name: "Archive", ProviderID: "Archive", Role: domain.FolderArchive},
		{ID: "f-junk", Name: "Junk", ProviderID: "Junk", Role: domain.FolderJunk},
		{ID: "f-trash", Name: "Trash", ProviderID: "Trash", Role: domain.FolderTrash},
	}, nil
}
func (p *archiveProvider) ListFolderPage(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
	return domain.MessagePage{Messages: append([]domain.MessageMeta(nil), p.folders[folderID]...)}, nil
}
func (p *archiveProvider) ListOlder(ctx context.Context, q domain.ListOlderQuery) (domain.OlderPage, error) {
	return domain.OlderPage{}, nil
}
func (p *archiveProvider) Close() error { return nil }

type blockingArchiveProvider struct {
	*archiveProvider
	blockOn string
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *blockingArchiveProvider) ListFolderPage(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
	if folderID == p.blockOn {
		p.once.Do(func() { close(p.started) })
		select {
		case <-p.release:
		case <-ctx.Done():
			return domain.MessagePage{}, ctx.Err()
		}
	}
	return p.archiveProvider.ListFolderPage(ctx, folderID, pageToken, limit)
}

type flakyArchiveProvider struct {
	*archiveProvider
	mu         sync.Mutex
	failFolder string
	remaining  int
	err        error
	calls      map[string]int
}

func (p *flakyArchiveProvider) ListFolderPage(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
	p.mu.Lock()
	if p.calls == nil {
		p.calls = map[string]int{}
	}
	p.calls[folderID]++
	fail := folderID == p.failFolder && p.remaining > 0
	if fail {
		p.remaining--
	}
	err := p.err
	p.mu.Unlock()
	if fail {
		return domain.MessagePage{}, err
	}
	return p.archiveProvider.ListFolderPage(ctx, folderID, pageToken, limit)
}

type archiveProviders struct{ p domain.Provider }

func (a archiveProviders) ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	return a.p, nil
}

type archivePrefetcher struct {
	mu    sync.Mutex
	calls []string
}

type blockingPrefetcher struct {
	mu          sync.Mutex
	active      int
	maxActive   int
	started     chan struct{}
	release     chan struct{}
	startedOnce sync.Once
}

func (p *blockingPrefetcher) Prefetch(ctx context.Context, mailboxID, messageID, providerID string) (int64, error) {
	p.mu.Lock()
	p.active++
	if p.active > p.maxActive {
		p.maxActive = p.active
	}
	reached := p.active >= 2
	p.mu.Unlock()
	if reached {
		p.startedOnce.Do(func() { close(p.started) })
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		p.mu.Lock()
		p.active--
		p.mu.Unlock()
		return 0, ctx.Err()
	}
	p.mu.Lock()
	p.active--
	p.mu.Unlock()
	return 42, nil
}

func (p *archivePrefetcher) Prefetch(ctx context.Context, mailboxID, messageID, providerID string) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, messageID)
	return 42, nil
}

type selectivePrefetcher struct {
	mu   sync.Mutex
	fail map[string]error
}

func (p *selectivePrefetcher) Prefetch(ctx context.Context, mailboxID, messageID, providerID string) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.fail[providerID]; err != nil {
		return 0, err
	}
	return 42, nil
}

type countingContentQueue struct {
	domain.ContentQueueRepo
	mu          sync.Mutex
	listCalls   int
	countCalls  int
	existsCalls int
}

func (c *countingContentQueue) ListDueContentJobs(ctx context.Context, mailboxID string, now time.Time, limit int) ([]domain.ContentJob, error) {
	c.mu.Lock()
	c.listCalls++
	c.mu.Unlock()
	return c.ContentQueueRepo.ListDueContentJobs(ctx, mailboxID, now, limit)
}

func (c *countingContentQueue) CountContentJobs(ctx context.Context, mailboxID, source string) (domain.ContentJobCounts, error) {
	c.mu.Lock()
	c.countCalls++
	c.mu.Unlock()
	return c.ContentQueueRepo.CountContentJobs(ctx, mailboxID, source)
}

func (c *countingContentQueue) HasPendingContentJobs(ctx context.Context, mailboxID, source string) (bool, error) {
	c.mu.Lock()
	c.existsCalls++
	c.mu.Unlock()
	return c.ContentQueueRepo.HasPendingContentJobs(ctx, mailboxID, source)
}

func (c *countingContentQueue) resetCounts() {
	c.mu.Lock()
	c.listCalls, c.countCalls, c.existsCalls = 0, 0, 0
	c.mu.Unlock()
}

func (c *countingContentQueue) counts() (listCalls, countCalls, existsCalls int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listCalls, c.countCalls, c.existsCalls
}

type queueCountingStore struct {
	domain.Store
	repo *countingContentQueue
}

func (s *queueCountingStore) ContentJobs() domain.ContentQueueRepo { return s.repo }

func openOfflineStore(t *testing.T) domain.Store {
	t.Helper()
	st, err := store.OpenSQLite(context.Background(), filepath.Join(t.TempDir(), "mail.db"), 1)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := store.Migrate(context.Background(), st); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return st
}

func TestArchiveExcludesJunkTrashPreservesFoldersAndRetention(t *testing.T) {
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
	// m1 already exists with a second folder; archiving INBOX must merge, not
	// overwrite, its membership.
	existing := &domain.MessageMeta{
		ID: domain.MessageID("mb1", "m1"), MailboxID: "mb1", ProviderID: "m1",
		Subject: "existing", FolderIDs: []string{"Archive"}, CachedAt: now,
	}
	if err := st.Messages().UpsertMessage(ctx, existing); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	prov := &archiveProvider{folders: map[string][]domain.MessageMeta{
		"INBOX": {
			{ProviderID: "m1", Subject: "existing"},
			{ProviderID: "m2", Subject: "inbox"},
		},
		"Archive": {{ProviderID: "m3", Subject: "archive"}},
		"Junk":    {{ProviderID: "j1", Subject: "junk"}},
		"Trash":   {{ProviderID: "t1", Subject: "trash"}},
	}}
	prefetch := &archivePrefetcher{}
	svc := New(Options{
		Store: st, Providers: archiveProviders{p: prov},
		Prefetcher: prefetch, Events: events.New(), Now: func() time.Time { return now },
	})
	if err := svc.Start(ctx, "mb1", time.Time{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	svc.tick(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for {
		progress, err := svc.Progress(ctx, "mb1")
		if err != nil {
			t.Fatalf("Progress: %v", err)
		}
		if progress != nil && progress.EnumerationDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("enumeration did not complete: %+v", progress)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for i := 0; i < 10; i++ {
		svc.tick(ctx)
		progress, _ := svc.Progress(ctx, "mb1")
		if progress != nil && progress.Status == domain.ArchiveDone {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	progress, err := svc.Progress(ctx, "mb1")
	if err != nil {
		t.Fatalf("Progress: %v", err)
	}
	if progress == nil || progress.Status != domain.ArchiveDone || progress.Total != 3 || progress.Processed != 3 || progress.Bytes != 126 {
		t.Fatalf("archive progress = %+v", progress)
	}
	prefetch.mu.Lock()
	calls := append([]string(nil), prefetch.calls...)
	prefetch.mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("prefetch calls = %v", calls)
	}
	for _, id := range []string{"m1", "m2", "m3"} {
		if _, err := st.Messages().GetMessage(ctx, domain.MessageID("mb1", id)); err != nil {
			t.Fatalf("archived message %s missing: %v", id, err)
		}
	}
	if _, err := st.Messages().GetMessage(ctx, domain.MessageID("mb1", "j1")); err == nil {
		t.Fatal("Junk message was archived")
	}
	if _, err := st.Messages().GetMessage(ctx, domain.MessageID("mb1", "t1")); err == nil {
		t.Fatal("Trash message was archived")
	}
	merged, err := st.Messages().GetMessage(ctx, domain.MessageID("mb1", "m1"))
	if err != nil {
		t.Fatalf("GetMessage m1: %v", err)
	}
	hasArchive, hasInbox := false, false
	for _, f := range merged.FolderIDs {
		if f == "Archive" {
			hasArchive = true
		}
		if f == "INBOX" {
			hasInbox = true
		}
	}
	if !hasArchive || !hasInbox {
		t.Fatalf("merged folder ids = %v", merged.FolderIDs)
	}
	// Archive metadata must survive the ordinary metadata retention prune.
	if _, err := st.Messages().PruneMessages(ctx, "mb1", now.Add(time.Hour)); err != nil {
		t.Fatalf("PruneMessages: %v", err)
	}
	if _, err := st.Messages().GetMessage(ctx, domain.MessageID("mb1", "m1")); err != nil {
		t.Fatalf("archived metadata was pruned: %v", err)
	}
	// Re-running the archive is idempotent.
	if err := svc.Start(ctx, "mb1", time.Time{}); err != nil {
		t.Fatalf("Start retry: %v", err)
	}
	svc.tick(ctx)
	deadline = time.Now().Add(3 * time.Second)
	for {
		progress, _ := svc.Progress(ctx, "mb1")
		if progress != nil && progress.EnumerationDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("second enumeration did not complete: %+v", progress)
		}
		time.Sleep(10 * time.Millisecond)
	}
	counts, err := st.(domain.ContentQueueStore).ContentJobs().CountContentJobs(ctx, "mb1", domain.ContentSourceArchive)
	if err != nil || counts.Total != 3 {
		t.Fatalf("idempotent archive jobs = %+v, err=%v", counts, err)
	}
}

func TestArchiveDownloadsWhileEnumerationIsStillRunning(t *testing.T) {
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
	base := &archiveProvider{folders: map[string][]domain.MessageMeta{
		"INBOX":   {{ProviderID: "m1"}, {ProviderID: "m2"}},
		"Archive": {{ProviderID: "m3"}},
	}}
	prov := &blockingArchiveProvider{
		archiveProvider: base,
		blockOn:         "Archive",
		started:         make(chan struct{}),
		release:         make(chan struct{}),
	}
	prefetch := &archivePrefetcher{}
	svc := New(Options{
		Store: st, Providers: archiveProviders{p: prov},
		Prefetcher: prefetch, Events: events.New(), Now: func() time.Time { return now },
	})
	if err := svc.Start(ctx, "mb1", time.Time{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	svc.tick(ctx)
	select {
	case <-prov.started:
	case <-time.After(3 * time.Second):
		t.Fatal("enumeration never reached the blocked folder")
	}
	// The INBOX page is already enqueued even though enumeration is still
	// waiting on Archive. A tick must download those jobs before enumeration
	// finishes.
	svc.tick(ctx)
	progress, err := svc.Progress(ctx, "mb1")
	if err != nil {
		t.Fatalf("Progress: %v", err)
	}
	if progress == nil || progress.Status != domain.ArchiveEnumerating || progress.EnumerationDone {
		t.Fatalf("archive should still be enumerating: %+v", progress)
	}
	if progress.Total != 2 || progress.Processed != 2 {
		t.Fatalf("archive should download discovered jobs during enumeration: %+v", progress)
	}
	close(prov.release)
	deadline := time.Now().Add(3 * time.Second)
	for {
		progress, err = svc.Progress(ctx, "mb1")
		if err != nil {
			t.Fatalf("Progress: %v", err)
		}
		if progress != nil && progress.EnumerationDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("enumeration did not complete: %+v", progress)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for i := 0; i < 10; i++ {
		svc.tick(ctx)
		progress, _ = svc.Progress(ctx, "mb1")
		if progress != nil && progress.Status == domain.ArchiveDone {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if progress == nil || progress.Status != domain.ArchiveDone || progress.Total != 3 || progress.Processed != 3 {
		t.Fatalf("archive progress after enumeration = %+v", progress)
	}
}

func TestArchiveSinceSkipsOlderMessages(t *testing.T) {
	ctx := context.Background()
	st := openOfflineStore(t)
	now := time.Now().UTC()
	cutoff := now.Add(-24 * time.Hour)
	mb := &domain.Mailbox{
		ID: "mb1", Name: "Test", Email: "owner@example.com", Provider: domain.ProviderIMAP,
		State: domain.MailboxActive, CreatedAt: now,
	}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	prov := &archiveProvider{folders: map[string][]domain.MessageMeta{
		"INBOX": {
			{ProviderID: "old", ReceivedAt: now.Add(-48 * time.Hour)},
			{ProviderID: "new", ReceivedAt: now.Add(-1 * time.Hour)},
		},
	}}
	prefetch := &archivePrefetcher{}
	svc := New(Options{
		Store: st, Providers: archiveProviders{p: prov},
		Prefetcher: prefetch, Events: events.New(), Now: func() time.Time { return now },
	})
	if err := svc.Start(ctx, "mb1", cutoff); err != nil {
		t.Fatalf("Start: %v", err)
	}
	svc.tick(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for {
		progress, err := svc.Progress(ctx, "mb1")
		if err != nil {
			t.Fatalf("Progress: %v", err)
		}
		if progress != nil && progress.EnumerationDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("enumeration did not complete: %+v", progress)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for i := 0; i < 10; i++ {
		svc.tick(ctx)
		progress, _ := svc.Progress(ctx, "mb1")
		if progress != nil && progress.Status == domain.ArchiveDone {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	progress, err := svc.Progress(ctx, "mb1")
	if err != nil {
		t.Fatalf("Progress: %v", err)
	}
	if progress == nil || progress.Total != 1 || progress.Processed != 1 || progress.Since == nil || !progress.Since.Equal(cutoff) {
		t.Fatalf("archive progress = %+v, want total=1 processed=1 since=%v", progress, cutoff)
	}
	if _, err := st.Messages().GetMessage(ctx, domain.MessageID("mb1", "old")); err == nil {
		t.Fatal("message older than since was archived")
	}
	if _, err := st.Messages().GetMessage(ctx, domain.MessageID("mb1", "new")); err != nil {
		t.Fatalf("message inside range missing: %v", err)
	}
}

func TestArchiveEnumerationRetriesTransientPageFailures(t *testing.T) {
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
	prov := &flakyArchiveProvider{
		archiveProvider: &archiveProvider{folders: map[string][]domain.MessageMeta{
			"INBOX":   {{ProviderID: "m1"}, {ProviderID: "m2"}},
			"Archive": {{ProviderID: "m3"}},
		}},
		failFolder: "INBOX",
		remaining:  1,
		err:        context.DeadlineExceeded,
	}
	prefetch := &archivePrefetcher{}
	svc := New(Options{
		Store: st, Providers: archiveProviders{p: prov}, Prefetcher: prefetch,
		Events: events.New(), Now: func() time.Time { return now },
		EnumRetryDelays: []time.Duration{0, 0},
	})
	if err := svc.Start(ctx, "mb1", time.Time{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var progress *domain.ArchiveProgress
	for {
		svc.tick(ctx)
		var err error
		progress, err = svc.Progress(ctx, "mb1")
		if err != nil {
			t.Fatalf("Progress: %v", err)
		}
		if progress != nil && progress.Status == domain.ArchiveDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("archive did not complete after retry: %+v", progress)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if progress.Total != 3 || progress.Processed != 3 || progress.Failed != 0 {
		t.Fatalf("archive progress = %+v", progress)
	}
	prov.mu.Lock()
	inboxCalls := prov.calls["INBOX"]
	prov.mu.Unlock()
	if inboxCalls < 2 {
		t.Fatalf("INBOX listing calls = %d, want retry", inboxCalls)
	}
	prefetch.mu.Lock()
	calls := len(prefetch.calls)
	prefetch.mu.Unlock()
	if calls != 3 {
		t.Fatalf("prefetch calls = %d, want 3 unique jobs", calls)
	}
}

func TestArchiveEnumerationDoesNotRetryPermanentFailure(t *testing.T) {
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
	prov := &flakyArchiveProvider{
		archiveProvider: &archiveProvider{folders: map[string][]domain.MessageMeta{
			"INBOX": {{ProviderID: "m1"}},
		}},
		failFolder: "INBOX",
		remaining:  10,
		err:        domain.Errorf(domain.ErrUnauthorized, "expired"),
	}
	marker := &archiveAuthMarker{}
	svc := New(Options{
		Store: st, Providers: archiveProviders{p: prov}, Prefetcher: &archivePrefetcher{},
		Events: events.New(), AuthFailures: marker, Now: func() time.Time { return now },
		EnumRetryDelays: []time.Duration{0, 0},
	})
	if err := svc.Start(ctx, "mb1", time.Time{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var progress *domain.ArchiveProgress
	for {
		svc.tick(ctx)
		var err error
		progress, err = svc.Progress(ctx, "mb1")
		if err != nil {
			t.Fatalf("Progress: %v", err)
		}
		if progress != nil && progress.Status == domain.ArchiveFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("archive did not fail permanently: %+v", progress)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if progress.LastError != "unauthorized" {
		t.Fatalf("archive last error = %q, want unauthorized", progress.LastError)
	}
	if marker.count() != 1 {
		t.Fatalf("auth marker calls = %d, want 1", marker.count())
	}
	prov.mu.Lock()
	inboxCalls := prov.calls["INBOX"]
	prov.mu.Unlock()
	if inboxCalls != 1 {
		t.Fatalf("INBOX listing calls = %d, want 1 for a permanent error", inboxCalls)
	}
	if err := svc.Dismiss(ctx, "mb1"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("Dismiss unfinished archive error = %v, want conflict", err)
	}
}

func TestArchiveDismissClearsFailureNoticeAndKeepsFailedJobs(t *testing.T) {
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
	prov := &archiveProvider{folders: map[string][]domain.MessageMeta{
		"INBOX":   {{ProviderID: "m1"}, {ProviderID: "m2"}},
		"Archive": {},
	}}
	prefetch := &selectivePrefetcher{fail: map[string]error{
		"m2": domain.Errorf(domain.ErrInvalid, "bad message"),
	}}
	svc := New(Options{
		Store: st, Providers: archiveProviders{p: prov}, Prefetcher: prefetch,
		Events:          events.New(),
		EnumRetryDelays: []time.Duration{0, 0},
	})
	if err := svc.Start(ctx, "mb1", time.Time{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var progress *domain.ArchiveProgress
	for {
		svc.tick(ctx)
		var err error
		progress, err = svc.Progress(ctx, "mb1")
		if err != nil {
			t.Fatalf("Progress: %v", err)
		}
		if progress != nil && progress.Status == domain.ArchiveFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("archive did not finish with a failure: %+v", progress)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !progress.EnumerationDone || progress.Failed != 1 || progress.LastError != "partial_failure" || len(progress.Failures) != 1 {
		t.Fatalf("partial failure progress = %+v", progress)
	}
	if err := svc.Dismiss(ctx, "mb1"); err != nil {
		t.Fatalf("Dismiss: %v", err)
	}
	progress, err := svc.Progress(ctx, "mb1")
	if err != nil {
		t.Fatalf("Progress after dismiss: %v", err)
	}
	if progress.Status != domain.ArchiveDone || progress.LastError != "" {
		t.Fatalf("dismissed progress = %+v, want done without last error", progress)
	}
	if progress.Failed != 1 || len(progress.Failures) != 1 {
		t.Fatalf("failed jobs were lost on dismiss: %+v", progress)
	}
	if err := svc.Dismiss(ctx, "mb1"); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second Dismiss error = %v, want conflict", err)
	}
	prefetch.mu.Lock()
	delete(prefetch.fail, "m2")
	prefetch.mu.Unlock()
	if err := svc.Start(ctx, "mb1", time.Time{}); err != nil {
		t.Fatalf("Start retry: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		svc.tick(ctx)
		var err error
		progress, err = svc.Progress(ctx, "mb1")
		if err != nil {
			t.Fatalf("Progress after retry: %v", err)
		}
		if progress != nil && progress.Status == domain.ArchiveDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("archive did not recover after retry: %+v", progress)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if progress.Total != 2 || progress.Processed != 2 || progress.Failed != 0 {
		t.Fatalf("retried progress = %+v", progress)
	}
}

func TestRunResumesInterruptedJobsImmediatelyOnStartup(t *testing.T) {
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
	cq := st.(domain.ContentQueueStore).ContentJobs()
	if _, err := cq.EnqueueContentJob(ctx, &domain.ContentJob{
		MailboxID: "mb1", MessageID: domain.MessageID("mb1", "m1"), ProviderID: "m1",
		Source: domain.ContentSourceArrival, State: domain.ContentJobRunning,
		NextAttemptAt: now.Add(time.Hour), CreatedAt: now,
	}); err != nil {
		t.Fatalf("EnqueueContentJob: %v", err)
	}
	prefetch := &archivePrefetcher{}
	svc := New(Options{
		Store: st, Providers: archiveProviders{p: &archiveProvider{}},
		Prefetcher: prefetch, Events: events.New(), Tick: time.Hour,
	})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		svc.Run(runCtx)
		close(done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		counts, err := cq.CountContentJobs(ctx, "mb1", domain.ContentSourceArrival)
		if err != nil {
			t.Fatalf("CountContentJobs: %v", err)
		}
		if counts.Done == 1 && counts.Pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("interrupted job was not resumed immediately: %+v", counts)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("offline worker did not stop")
	}
	prefetch.mu.Lock()
	calls := len(prefetch.calls)
	prefetch.mu.Unlock()
	if calls != 1 {
		t.Fatalf("prefetch calls = %d, want 1", calls)
	}
}

func TestArchivePrefetchesConcurrentlyWithinSharedLimiter(t *testing.T) {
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
	msgs := make([]domain.MessageMeta, 0, 4)
	for i := 0; i < 4; i++ {
		msgs = append(msgs, domain.MessageMeta{ProviderID: "m" + string(rune('1'+i)), ReceivedAt: now})
	}
	prov := &archiveProvider{folders: map[string][]domain.MessageMeta{"INBOX": msgs}}
	prefetch := &blockingPrefetcher{started: make(chan struct{}), release: make(chan struct{})}
	limiter := mailsync.NewThrottle(4, 2)
	svc := New(Options{
		Store: st, Providers: archiveProviders{p: prov}, Prefetcher: prefetch,
		Limiter: limiter, Events: events.New(), Now: func() time.Time { return now },
	})
	if err := svc.Start(ctx, "mb1", time.Time{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	svc.tick(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for {
		progress, err := svc.Progress(ctx, "mb1")
		if err != nil {
			t.Fatalf("Progress: %v", err)
		}
		if progress != nil && progress.EnumerationDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("enumeration did not complete: %+v", progress)
		}
		time.Sleep(10 * time.Millisecond)
	}
	done := make(chan bool, 1)
	go func() { done <- svc.tick(ctx) }()
	select {
	case <-prefetch.started:
	case <-time.After(3 * time.Second):
		t.Fatal("prefetch jobs did not run concurrently")
	}
	close(prefetch.release)
	<-done
	prefetch.mu.Lock()
	maxActive := prefetch.maxActive
	prefetch.mu.Unlock()
	if maxActive != 2 {
		t.Fatalf("max concurrent prefetches = %d, want shared per-host cap 2", maxActive)
	}
	progress, err := svc.Progress(ctx, "mb1")
	if err != nil {
		t.Fatalf("Progress: %v", err)
	}
	if progress == nil || progress.Status != domain.ArchiveDone || progress.Processed != 4 {
		t.Fatalf("archive progress = %+v", progress)
	}
}

func TestRunDrainsMultipleJobBatchesWithoutWaitingForTick(t *testing.T) {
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
	msgs := make([]domain.MessageMeta, 0, jobBatchSize+4)
	for i := 0; i < jobBatchSize+4; i++ {
		msgs = append(msgs, domain.MessageMeta{ProviderID: "msg-" + time.Duration(i).String(), ReceivedAt: now})
	}
	prov := &archiveProvider{folders: map[string][]domain.MessageMeta{"INBOX": msgs}}
	prefetch := &archivePrefetcher{}
	svc := New(Options{
		Store: st, Providers: archiveProviders{p: prov}, Prefetcher: prefetch,
		Events: events.New(), Now: func() time.Time { return now }, Tick: time.Hour,
	})
	if err := svc.Start(ctx, "mb1", time.Time{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		svc.Run(runCtx)
		close(runDone)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		progress, err := svc.Progress(ctx, "mb1")
		if err != nil {
			t.Fatalf("Progress: %v", err)
		}
		if progress != nil && progress.Status == domain.ArchiveDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("archive did not drain multiple batches: %+v", progress)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop after context cancellation")
	}
}

func TestProgressSummaryOmitsArchiveDetails(t *testing.T) {
	ctx := context.Background()
	st := openOfflineStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	mb := &domain.Mailbox{
		ID: "mb1", Name: "Test", Email: "owner@example.com", Provider: domain.ProviderIMAP,
		State: domain.MailboxActive, CreatedAt: now,
	}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	cq, ok := st.(domain.ContentQueueStore)
	if !ok {
		t.Fatal("store does not expose content jobs")
	}
	for _, job := range []*domain.ContentJob{
		{ID: "j-done", MailboxID: "mb1", MessageID: "m1", ProviderID: "p1", FolderID: "INBOX", Source: domain.ContentSourceArchive, State: domain.ContentJobDone, Bytes: 120},
		{ID: "j-failed", MailboxID: "mb1", MessageID: "m2", ProviderID: "p2", FolderID: "Archive", Source: domain.ContentSourceArchive, State: domain.ContentJobFailed, LastError: "provider_timeout"},
		{ID: "j-pending", MailboxID: "mb1", MessageID: "m3", ProviderID: "p3", FolderID: "INBOX", Source: domain.ContentSourceArchive, State: domain.ContentJobPending},
		{ID: "j-arrival", MailboxID: "mb1", MessageID: "m4", ProviderID: "p4", Source: domain.ContentSourceArrival, State: domain.ContentJobDone, Bytes: 999},
	} {
		inserted, err := cq.ContentJobs().EnqueueContentJob(ctx, job)
		if err != nil || !inserted {
			t.Fatalf("EnqueueContentJob(%s) inserted=%v err=%v", job.ID, inserted, err)
		}
	}
	state := domain.ArchiveState{
		Status: domain.ArchiveRunning, EnumerationDone: true, LastError: "partial failure",
		Since: now.Add(-time.Hour), StartedAt: now.Add(-2 * time.Hour), UpdatedAt: now,
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal archive state: %v", err)
	}
	if err := st.Meta().Set(ctx, "offline.archive.state.mb1", string(raw)); err != nil {
		t.Fatalf("set archive state: %v", err)
	}
	svc := New(Options{Store: st, Now: func() time.Time { return now }})

	summary, err := svc.ProgressSummary(ctx, "mb1")
	if err != nil {
		t.Fatalf("ProgressSummary: %v", err)
	}
	if summary == nil || summary.Status != domain.ArchiveRunning || !summary.EnumerationDone ||
		summary.Total != 3 || summary.Processed != 1 || summary.Failed != 1 ||
		summary.Pending != 1 || summary.Bytes != 120 || summary.LastError != "partial failure" {
		t.Fatalf("summary = %+v", summary)
	}
	if summary.Since == nil || !summary.Since.Equal(state.Since) {
		t.Fatalf("summary since = %v, want %v", summary.Since, state.Since)
	}
	if len(summary.Folders) != 0 || len(summary.Failures) != 0 {
		t.Fatalf("summary leaked archive details: %+v", summary)
	}

	full, err := svc.Progress(ctx, "mb1")
	if err != nil {
		t.Fatalf("Progress: %v", err)
	}
	if len(full.Folders) == 0 || len(full.Failures) != 1 {
		t.Fatalf("full progress lost archive details: %+v", full)
	}
	missing, err := svc.ProgressSummary(ctx, "missing")
	if err != nil || missing != nil {
		t.Fatalf("missing ProgressSummary = %+v, err=%v", missing, err)
	}
}

func TestArchiveBacklogCountsOnlyOnFinalCompletion(t *testing.T) {
	ctx := context.Background()
	base := openOfflineStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	mb := &domain.Mailbox{
		ID: "mb1", Name: "Test", Email: "owner@example.com", Provider: domain.ProviderIMAP,
		State: domain.MailboxActive, CreatedAt: now,
	}
	if err := base.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	baseRepo := base.(domain.ContentQueueStore).ContentJobs()
	backlog := jobBatchSize*2 + 5
	for i := 0; i < backlog; i++ {
		id := "msg-" + time.Duration(i).String()
		if _, err := baseRepo.EnqueueContentJob(ctx, &domain.ContentJob{
			MailboxID: "mb1", MessageID: domain.MessageID("mb1", id), ProviderID: id,
			FolderID: "INBOX", Source: domain.ContentSourceArchive, State: domain.ContentJobPending,
			NextAttemptAt: now.Add(-time.Minute), CreatedAt: now.Add(-time.Minute),
		}); err != nil {
			t.Fatalf("EnqueueContentJob(%s): %v", id, err)
		}
	}
	repo := &countingContentQueue{ContentQueueRepo: baseRepo}
	wrapped := &queueCountingStore{Store: base, repo: repo}
	prefetch := &archivePrefetcher{}
	svc := New(Options{
		Store: wrapped, Prefetcher: prefetch, Events: events.New(),
		Now: func() time.Time { return now },
	})
	if err := svc.saveState(ctx, "mb1", &domain.ArchiveState{
		Status: domain.ArchiveRunning, EnumerationDone: true,
	}); err != nil {
		t.Fatalf("saveState: %v", err)
	}
	repo.resetCounts()
	stages := []struct {
		done   int64
		status string
	}{
		{jobBatchSize, domain.ArchiveRunning},
		{jobBatchSize * 2, domain.ArchiveRunning},
		{int64(backlog), domain.ArchiveDone},
	}
	for i, stage := range stages {
		svc.tick(ctx)
		state, err := svc.loadState(ctx, "mb1")
		if err != nil {
			t.Fatalf("loadState: %v", err)
		}
		if state == nil || state.Status != stage.status {
			t.Fatalf("tick %d state = %+v, want status %s", i+1, state, stage.status)
		}
		counts, err := baseRepo.CountContentJobs(ctx, "mb1", domain.ContentSourceArchive)
		if err != nil {
			t.Fatalf("CountContentJobs: %v", err)
		}
		if counts.Done != stage.done || counts.Pending != int64(backlog)-stage.done {
			t.Fatalf("tick %d counts = %+v, want done=%d pending=%d", i+1, counts, stage.done, int64(backlog)-stage.done)
		}
		_, countCalls, _ := repo.counts()
		wantCountCalls := 0
		if stage.status == domain.ArchiveDone {
			wantCountCalls = 1
		}
		if countCalls != wantCountCalls {
			t.Fatalf("tick %d CountContentJobs calls = %d, want %d", i+1, countCalls, wantCountCalls)
		}
	}
	svc.tick(ctx)
	if _, countCalls, existsCalls := repo.counts(); countCalls != 1 || existsCalls == 0 {
		t.Fatalf("after completion counts = count %d exists %d, want count 1 and exists > 0", countCalls, existsCalls)
	}
	prefetch.mu.Lock()
	calls := append([]string(nil), prefetch.calls...)
	prefetch.mu.Unlock()
	if len(calls) != backlog {
		t.Fatalf("prefetch calls = %d, want %d", len(calls), backlog)
	}
	seen := map[string]bool{}
	for _, id := range calls {
		if seen[id] {
			t.Fatalf("prefetch duplicated message %s", id)
		}
		seen[id] = true
	}
}

func TestArchiveRetryPendingDoesNotFinishEarly(t *testing.T) {
	ctx := context.Background()
	base := openOfflineStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	mb := &domain.Mailbox{
		ID: "mb1", Name: "Test", Email: "owner@example.com", Provider: domain.ProviderIMAP,
		State: domain.MailboxActive, CreatedAt: now,
	}
	if err := base.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	baseRepo := base.(domain.ContentQueueStore).ContentJobs()
	job := &domain.ContentJob{
		MailboxID: "mb1", MessageID: domain.MessageID("mb1", "m1"), ProviderID: "p1",
		FolderID: "INBOX", Source: domain.ContentSourceArchive, State: domain.ContentJobPending,
		NextAttemptAt: now, CreatedAt: now,
	}
	if _, err := baseRepo.EnqueueContentJob(ctx, job); err != nil {
		t.Fatalf("EnqueueContentJob: %v", err)
	}
	repo := &countingContentQueue{ContentQueueRepo: baseRepo}
	wrapped := &queueCountingStore{Store: base, repo: repo}
	prefetch := &selectivePrefetcher{fail: map[string]error{
		"p1": domain.Errorf(domain.ErrRateLimited, "slow down"),
	}}
	clock := now
	svc := New(Options{
		Store: wrapped, Prefetcher: prefetch, Events: events.New(),
		Now: func() time.Time { return clock },
	})
	if err := svc.saveState(ctx, "mb1", &domain.ArchiveState{
		Status: domain.ArchiveRunning, EnumerationDone: true,
	}); err != nil {
		t.Fatalf("saveState: %v", err)
	}
	repo.resetCounts()
	svc.tick(ctx)
	state, err := svc.loadState(ctx, "mb1")
	if err != nil {
		t.Fatalf("loadState: %v", err)
	}
	if state == nil || state.Status != domain.ArchiveRunning {
		t.Fatalf("state after retryable failure = %+v, want running", state)
	}
	if _, countCalls, existsCalls := repo.counts(); countCalls != 0 || existsCalls == 0 {
		t.Fatalf("after retryable failure counts = count %d exists %d, want count 0 and exists > 0", countCalls, existsCalls)
	}
	due, err := baseRepo.ListDueContentJobs(ctx, "mb1", clock.Add(10*time.Minute), 10)
	if err != nil {
		t.Fatalf("ListDueContentJobs: %v", err)
	}
	if len(due) != 1 || due[0].ID != job.ID || due[0].Attempts != 1 || !due[0].NextAttemptAt.Equal(now.Add(5*time.Minute)) {
		t.Fatalf("retry job = %+v, want attempts=1 next=%v", due, now.Add(5*time.Minute))
	}
	clock = now.Add(6 * time.Minute)
	prefetch.mu.Lock()
	delete(prefetch.fail, "p1")
	prefetch.mu.Unlock()
	svc.tick(ctx)
	state, err = svc.loadState(ctx, "mb1")
	if err != nil {
		t.Fatalf("loadState after retry: %v", err)
	}
	if state == nil || state.Status != domain.ArchiveDone {
		t.Fatalf("state after retry success = %+v, want done", state)
	}
	if _, countCalls, _ := repo.counts(); countCalls != 1 {
		t.Fatalf("CountContentJobs calls after completion = %d, want 1", countCalls)
	}
	counts, err := baseRepo.CountContentJobs(ctx, "mb1", domain.ContentSourceArchive)
	if err != nil {
		t.Fatalf("CountContentJobs: %v", err)
	}
	if counts.Total != 1 || counts.Done != 1 || counts.Pending != 0 || counts.Failed != 0 {
		t.Fatalf("final counts = %+v", counts)
	}
}

func TestArchiveBacklogFinishesFailedAfterAllBatches(t *testing.T) {
	ctx := context.Background()
	base := openOfflineStore(t)
	now := time.Now().UTC()
	mb := &domain.Mailbox{
		ID: "mb1", Name: "Test", Email: "owner@example.com", Provider: domain.ProviderIMAP,
		State: domain.MailboxActive, CreatedAt: now,
	}
	if err := base.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	baseRepo := base.(domain.ContentQueueStore).ContentJobs()
	backlog := jobBatchSize + 4
	failingID := "msg-" + time.Duration(backlog-1).String()
	for i := 0; i < backlog; i++ {
		id := "msg-" + time.Duration(i).String()
		if _, err := baseRepo.EnqueueContentJob(ctx, &domain.ContentJob{
			MailboxID: "mb1", MessageID: domain.MessageID("mb1", id), ProviderID: id,
			FolderID: "INBOX", Source: domain.ContentSourceArchive, State: domain.ContentJobPending,
			NextAttemptAt: now.Add(-time.Duration(backlog-i) * time.Second), CreatedAt: now,
		}); err != nil {
			t.Fatalf("EnqueueContentJob(%s): %v", id, err)
		}
	}
	repo := &countingContentQueue{ContentQueueRepo: baseRepo}
	wrapped := &queueCountingStore{Store: base, repo: repo}
	prefetch := &selectivePrefetcher{fail: map[string]error{
		failingID: domain.Errorf(domain.ErrInvalid, "bad message"),
	}}
	svc := New(Options{
		Store: wrapped, Prefetcher: prefetch, Events: events.New(),
		Now: func() time.Time { return now },
	})
	if err := svc.saveState(ctx, "mb1", &domain.ArchiveState{
		Status: domain.ArchiveRunning, EnumerationDone: true,
	}); err != nil {
		t.Fatalf("saveState: %v", err)
	}
	repo.resetCounts()
	svc.tick(ctx)
	state, err := svc.loadState(ctx, "mb1")
	if err != nil {
		t.Fatalf("loadState: %v", err)
	}
	if state == nil || state.Status != domain.ArchiveRunning {
		t.Fatalf("state after first batch = %+v, want running", state)
	}
	counts, err := baseRepo.CountContentJobs(ctx, "mb1", domain.ContentSourceArchive)
	if err != nil {
		t.Fatalf("CountContentJobs: %v", err)
	}
	if counts.Done != jobBatchSize || counts.Pending != 4 {
		t.Fatalf("counts after first batch = %+v", counts)
	}
	if _, countCalls, _ := repo.counts(); countCalls != 0 {
		t.Fatalf("CountContentJobs calls after first batch = %d, want 0", countCalls)
	}
	svc.tick(ctx)
	state, err = svc.loadState(ctx, "mb1")
	if err != nil {
		t.Fatalf("loadState after second batch: %v", err)
	}
	if state == nil || state.Status != domain.ArchiveFailed || state.LastError != "partial_failure" {
		t.Fatalf("state after second batch = %+v, want failed partial_failure", state)
	}
	if _, countCalls, _ := repo.counts(); countCalls != 1 {
		t.Fatalf("CountContentJobs calls after failure = %d, want 1", countCalls)
	}
	counts, err = baseRepo.CountContentJobs(ctx, "mb1", domain.ContentSourceArchive)
	if err != nil {
		t.Fatalf("CountContentJobs: %v", err)
	}
	if counts.Done != int64(backlog-1) || counts.Failed != 1 || counts.Pending != 0 {
		t.Fatalf("final counts = %+v", counts)
	}
}
