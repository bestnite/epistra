package headerindex

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/store"
)

const baselineListLimit = 5000

type testSettings struct{ minutes int }

func (s testSettings) Int(context.Context, string, string) (int, error) { return s.minutes, nil }

type testProviders struct {
	p *testProvider
}

func (p testProviders) ForMailbox(context.Context, *domain.Mailbox) (domain.Provider, error) {
	return p.p, nil
}

type testProvider struct {
	domain.Provider
	pages                 map[string][]domain.SyncPageResult
	requests              []domain.SyncPageRequest
	captureErr            error
	flagSnapshot          domain.FolderFlagSnapshot
	flagSnapshotErr       error
	flagSnapshotCalls     int
	flagSnapshotIfChanged func(context.Context, string, string, bool) (domain.FolderFlagSnapshot, string, bool, error)
	flagSnapshotVersions  []string
	folderCounts          []domain.Folder
	folderCountsErr       error
}

func (p *testProvider) Close() error { return nil }

func (p *testProvider) FolderFlagSnapshot(context.Context, string) (domain.FolderFlagSnapshot, error) {
	p.flagSnapshotCalls++
	if p.flagSnapshotErr != nil {
		return domain.FolderFlagSnapshot{}, p.flagSnapshotErr
	}
	return p.flagSnapshot, nil
}

func (p *testProvider) FolderFlagSnapshotIfChanged(ctx context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error) {
	p.flagSnapshotVersions = append(p.flagSnapshotVersions, since)
	if p.flagSnapshotIfChanged != nil {
		return p.flagSnapshotIfChanged(ctx, folderID, since, force)
	}
	snapshot, err := p.FolderFlagSnapshot(ctx, folderID)
	if err != nil {
		return domain.FolderFlagSnapshot{}, "", false, err
	}
	return snapshot, "", true, nil
}

func (p *testProvider) FolderCounts(context.Context) ([]domain.Folder, error) {
	if p.folderCountsErr != nil {
		return nil, p.folderCountsErr
	}
	return p.folderCounts, nil
}

func (p *testProvider) CaptureBoundary(_ context.Context, folderID string) (json.RawMessage, error) {
	if p.captureErr != nil {
		return nil, p.captureErr
	}
	raw, _ := json.Marshal(map[string]string{"folder": folderID, "cursor": "initial"})
	return raw, nil
}

func (p *testProvider) SyncPage(_ context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	p.requests = append(p.requests, req)
	key := req.FolderID + "|" + map[bool]string{true: "baseline", false: "incremental"}[req.Baseline]
	pages := p.pages[key]
	idx := 0
	if req.PageToken == "p2" {
		idx = 1
	}
	if idx >= len(pages) {
		return domain.SyncPageResult{}, errors.New("unexpected page request")
	}
	return pages[idx], nil
}

func openHeaderStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	raw, err := store.OpenSQLite(ctx, ":memory:", 1)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	st := raw.(*store.Store)
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func seedMailbox(t *testing.T, st *store.Store, mb *domain.Mailbox, folders ...domain.Folder) {
	t.Helper()
	ctx := context.Background()
	if mb.CreatedAt.IsZero() {
		mb.CreatedAt = time.Now().UTC()
		mb.UpdatedAt = mb.CreatedAt
	}
	if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
		t.Fatalf("CreateMailbox: %v", err)
	}
	if err := st.Folders().ReplaceFolders(ctx, mb.ID, folders); err != nil {
		t.Fatalf("ReplaceFolders: %v", err)
	}
}

func headerMeta(mbID, providerID, folderID, subject, raw string, received time.Time) *domain.MessageMeta {
	return &domain.MessageMeta{
		ID: domain.MessageID(mbID, providerID), MailboxID: mbID, ProviderID: providerID,
		FolderIDs: []string{folderID}, Subject: subject, FromAddress: "a@example.com",
		ReceivedAt: received, CachedAt: received, RawHeaders: []byte(raw),
	}
}

func TestHeaderIndexBaselinePagesIncrementalAndPersistence(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_h", Name: "H", Provider: domain.ProviderIMAP, Email: "h@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_h", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true, TotalCount: 2},
		domain.Folder{ID: "f_junk", MailboxID: "mb_h", ProviderID: "Junk", Name: "Junk", Role: domain.FolderJunk},
	)
	m1 := headerMeta("mb_h", "p1", "INBOX", "one", "From: a@example.com\r\nSubject: one\r\n\r\n", now.Add(-2*time.Hour))
	m2 := headerMeta("mb_h", "p2", "INBOX", "two", "From: b@example.com\r\nSubject: two\r\n\r\n", now.Add(-3*time.Hour))
	m3 := headerMeta("mb_h", "p3", "INBOX", "three", "From: c@example.com\r\nSubject: three\r\n\r\n", now.Add(-time.Hour))
	ghost := headerMeta("mb_h", "ghost", "INBOX", "gone", "From: old@example.com\r\nSubject: gone\r\n\r\n", now.Add(-4*time.Hour))
	ghost.CachedAt = now.Add(-time.Hour)
	if err := st.Messages().UpsertMessage(ctx, ghost); err != nil {
		t.Fatalf("seed ghost: %v", err)
	}
	prov := &testProvider{pages: map[string][]domain.SyncPageResult{
		"INBOX|baseline": {
			{Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: m1}}, NextPageToken: "p2"},
			{Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: m2}}, Done: true, CompletedCursor: json.RawMessage(`{"cursor":"base"}`)},
		},
		"INBOX|incremental": {
			{Events: []domain.SyncEvent{
				{Kind: domain.SyncEventUpdate, Message: m3},
				{Kind: domain.SyncEventRemove, ProviderID: "p2", FolderIDs: []string{"INBOX"}},
			}, Done: true, CompletedCursor: json.RawMessage(`{"cursor":"inc1"}`)},
		},
	}}
	svc := New(Options{Store: st, Providers: testProviders{p: prov}, Settings: testSettings{minutes: 30}, Now: func() time.Time { return now }})

	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("initial step did no work")
	}
	prog, err := svc.Progress(ctx, "mb_h")
	if err != nil || prog.Status != "indexing" || prog.FoldersTotal != 1 {
		t.Fatalf("initial progress = %+v err=%v", prog, err)
	}
	// Junk folder is skipped; only INBOX is indexed.
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("first baseline page step did no work")
	}
	if prog, _ = svc.Progress(ctx, "mb_h"); prog.MessagesProcessed != 1 {
		t.Fatalf("messagesProcessed after page 1 = %d, want 1", prog.MessagesProcessed)
	}
	if svc.FolderComplete(ctx, "mb_h", "INBOX") {
		t.Fatal("folder complete after first page")
	}
	if got, _, err := st.GetMessageHeaders(ctx, m1.ID); err != nil || string(got) != string(m1.RawHeaders) {
		t.Fatalf("stored header page1 = %q err=%v", got, err)
	}
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("second baseline page step did no work")
	}
	if !svc.FolderComplete(ctx, "mb_h", "INBOX") {
		t.Fatal("folder not marked complete after baseline")
	}
	prog, _ = svc.Progress(ctx, "mb_h")
	if prog.Status != "complete" || prog.FoldersDone != 1 || prog.FoldersTotal != 1 || prog.MessagesIndexed != 2 || prog.MessagesProcessed != 2 {
		t.Fatalf("complete progress = %+v", prog)
	}
	if _, err := st.Messages().GetMessage(ctx, ghost.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stale baseline ghost still present: %v", err)
	}
	if len(prov.requests) != 2 || !prov.requests[0].Baseline || prov.requests[0].Scope != domain.SyncScopeHeaders {
		t.Fatalf("baseline requests = %+v", prov.requests)
	}

	// Before the incremental interval elapses no provider request is issued.
	if svc.stepMailbox(ctx, mb) {
		t.Fatal("step before interval should be idle")
	}
	now = now.Add(31 * time.Minute)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("incremental step did no work")
	}
	if got, _, err := st.GetMessageHeaders(ctx, m3.ID); err != nil || string(got) != string(m3.RawHeaders) {
		t.Fatalf("stored header incremental = %q err=%v", got, err)
	}
	if _, err := st.Messages().GetMessage(ctx, m2.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("removed message still present: %v", err)
	}
	if svc.FolderComplete(ctx, "mb_h", "INBOX") != true {
		t.Fatal("folder should remain complete after incremental")
	}
	if len(prov.requests) != 3 || prov.requests[2].Baseline || string(prov.requests[2].State) != `{"cursor":"base"}` {
		t.Fatalf("incremental request = %+v", prov.requests)
	}
}

func TestHeaderIndexGmailMailboxWideAndRetry(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_g", Name: "G", Provider: domain.ProviderGmail, Email: "g@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_g", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox},
		domain.Folder{ID: "f_trash", MailboxID: "mb_g", ProviderID: "TRASH", Name: "Trash", Role: domain.FolderTrash},
	)
	m1 := headerMeta("mb_g", "g1", "INBOX", "gmail one", "From: g@example.com\r\nSubject: gmail one\r\n\r\n", now.Add(-time.Hour))
	m1.FolderIDs = []string{"INBOX", "Label_1"}
	prov := &testProvider{pages: map[string][]domain.SyncPageResult{
		"|baseline": {{Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: m1}}, Done: true, CompletedCursor: json.RawMessage(`{"historyId":"100"}`)}},
		"|incremental": {{Events: []domain.SyncEvent{{Kind: domain.SyncEventUpdate, Message: &domain.MessageMeta{
			ID: m1.ID, MailboxID: "mb_g", ProviderID: "g1", FolderIDs: []string{"TRASH"}, Subject: "gmail one",
			ReceivedAt: m1.ReceivedAt, CachedAt: now,
		}}}, Done: true, CompletedCursor: json.RawMessage(`{"historyId":"101"}`)}},
	}, captureErr: errors.New("temporary failure")}
	svc := New(Options{Store: st, Providers: testProviders{p: prov}, Settings: testSettings{minutes: 30}, Now: func() time.Time { return now }})
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("init step did nothing")
	}
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("failed baseline step did nothing")
	}
	prog, _ := svc.Progress(ctx, "mb_g")
	if prog.Status != "failed" || prog.FailedFolders != 1 {
		t.Fatalf("failed progress = %+v", prog)
	}
	prov.captureErr = nil
	if err := svc.Start(ctx, "mb_g", false); err != nil {
		t.Fatalf("Start retry: %v", err)
	}
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("retry baseline step did nothing")
	}
	if !svc.FolderComplete(ctx, "mb_g", "INBOX") {
		t.Fatal("gmail mailbox-wide index not complete")
	}
	if len(prov.requests) != 1 || prov.requests[0].Scope != domain.SyncScopeHeaders || prov.requests[0].FolderID != "" {
		t.Fatalf("gmail baseline requests = %+v", prov.requests)
	}
	if got, _, err := st.GetMessageHeaders(ctx, m1.ID); err != nil || len(got) == 0 {
		t.Fatalf("gmail stored header = %q err=%v", got, err)
	}
	now = now.Add(31 * time.Minute)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("gmail incremental step did nothing")
	}
	if _, err := st.Messages().GetMessage(ctx, m1.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("message moved to Trash remained indexed: %v", err)
	}
}

func largeBaselineEvents(count int) []domain.SyncEvent {
	now := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	events := make([]domain.SyncEvent, 0, count)
	for i := 0; i < count; i++ {
		pid := "bulk-" + string(rune('a'+i%26)) + "-" + strconv.Itoa(i)
		raw := "From: bulk@example.com\r\nSubject: bulk\r\n\r\n"
		m := headerMeta("mb_t", pid, "INBOX", "bulk", raw, now.Add(-time.Duration(i)*time.Second))
		events = append(events, domain.SyncEvent{Kind: domain.SyncEventBaseline, Message: m})
	}
	return events
}

func TestHeaderIndexTruncatedBaselineIsNotComplete(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_t", Name: "T", Provider: domain.ProviderIMAP, Email: "t@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_t", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true, TotalCount: baselineListLimit + 1},
	)
	ghost := headerMeta("mb_t", "ghost", "INBOX", "old", "From: old@example.com\r\nSubject: old\r\n\r\n", now.Add(-4*time.Hour))
	ghost.CachedAt = now.Add(-time.Hour)
	if err := st.Messages().UpsertMessage(ctx, ghost); err != nil {
		t.Fatalf("seed ghost: %v", err)
	}
	// Simulate a provider that reports Done after its recent-window cap but
	// cannot supply a completed cursor for the whole folder.
	prov := &testProvider{pages: map[string][]domain.SyncPageResult{
		"INBOX|baseline": {{Events: largeBaselineEvents(baselineListLimit), Done: true}},
	}}
	svc := New(Options{Store: st, Providers: testProviders{p: prov}, Settings: testSettings{minutes: 30}, Now: func() time.Time { return now }})
	if !svc.stepMailbox(ctx, mb) || !svc.stepMailbox(ctx, mb) {
		t.Fatal("baseline steps did no work")
	}
	if svc.FolderComplete(ctx, "mb_t", "INBOX") {
		t.Fatal("truncated baseline marked complete")
	}
	if _, err := st.Messages().GetMessage(ctx, ghost.ID); err != nil {
		t.Fatalf("truncated baseline pruned cached message: %v", err)
	}
	state, err := svc.loadState(ctx, "mb_t")
	if err != nil || state == nil || state.Folders[0].BaselineDone || state.Folders[0].LastError != "incomplete_baseline" {
		t.Fatalf("truncated state = %+v err=%v", state, err)
	}
	if svc.stepMailbox(ctx, mb) {
		t.Fatal("non-retryable incomplete baseline kept retrying")
	}
}

func TestHeaderIndexLargeBaselineCompletesOnlyAfterLastPage(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_t", Name: "T", Provider: domain.ProviderIMAP, Email: "t@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_t", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true, TotalCount: baselineListLimit + 1},
	)
	ghost := headerMeta("mb_t", "ghost", "INBOX", "old", "From: old@example.com\r\nSubject: old\r\n\r\n", now.Add(-4*time.Hour))
	ghost.CachedAt = now.Add(-time.Hour)
	if err := st.Messages().UpsertMessage(ctx, ghost); err != nil {
		t.Fatalf("seed ghost: %v", err)
	}
	events := largeBaselineEvents(baselineListLimit + 1)
	prov := &testProvider{pages: map[string][]domain.SyncPageResult{
		"INBOX|baseline": {
			{Events: events[:baselineListLimit], NextPageToken: "p2"},
			{Events: events[baselineListLimit:], Done: true, CompletedCursor: json.RawMessage(`{"cursor":"full"}`)},
		},
	}}
	svc := New(Options{Store: st, Providers: testProviders{p: prov}, Settings: testSettings{minutes: 30}, Now: func() time.Time { return now }})
	if !svc.stepMailbox(ctx, mb) || !svc.stepMailbox(ctx, mb) {
		t.Fatal("initial baseline steps did no work")
	}
	if svc.FolderComplete(ctx, "mb_t", "INBOX") {
		t.Fatal("complete before final baseline page")
	}
	if _, err := st.Messages().GetMessage(ctx, ghost.ID); err != nil {
		t.Fatalf("ghost pruned before final page: %v", err)
	}
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("final baseline page did no work")
	}
	if !svc.FolderComplete(ctx, "mb_t", "INBOX") {
		t.Fatal("large baseline not complete after final page")
	}
	if _, err := st.Messages().GetMessage(ctx, ghost.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("stale ghost survived completed baseline: %v", err)
	}
	state, _ := svc.loadState(ctx, "mb_t")
	if state.Folders[0].Processed != baselineListLimit+1 {
		t.Fatalf("processed = %d, want %d", state.Folders[0].Processed, baselineListLimit+1)
	}
}

func TestHeaderIndexIncrementalFlagVersionSkipsUnchangedSnapshot(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_t", Name: "T", Provider: domain.ProviderIMAP, Email: "t@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_t", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox, CountsKnown: true, TotalCount: 1, UnreadCount: 1},
	)
	m1 := headerMeta("mb_t", "p1", "INBOX", "one", "From: a@example.com\r\nSubject: one\r\n\r\n", now.Add(-time.Hour))
	m1.Unread = true
	prov := &testProvider{pages: map[string][]domain.SyncPageResult{
		"INBOX|baseline":    {{Events: []domain.SyncEvent{{Kind: domain.SyncEventBaseline, Message: m1}}, Done: true, CompletedCursor: json.RawMessage(`{"cursor":"base"}`)}},
		"INBOX|incremental": {{Done: true, CompletedCursor: json.RawMessage(`{"cursor":"inc"}`)}},
	}}
	svc := New(Options{Store: st, Providers: testProviders{p: prov}, Settings: testSettings{minutes: 30}, Now: func() time.Time { return now }})
	if !svc.stepMailbox(ctx, mb) || !svc.stepMailbox(ctx, mb) {
		t.Fatal("baseline steps did no work")
	}
	if !svc.FolderComplete(ctx, "mb_t", "INBOX") {
		t.Fatal("baseline not complete")
	}
	prov.flagSnapshotIfChanged = func(_ context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error) {
		if folderID != "INBOX" || force {
			t.Fatalf("unexpected flag snapshot args folder=%q force=%v", folderID, force)
		}
		if since != "" {
			t.Fatalf("first incremental flag version = %q, want empty", since)
		}
		return domain.FolderFlagSnapshot{
			Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: false, Flagged: true}},
			TotalCount:  1,
			UnreadCount: 0,
			CountsKnown: true,
		}, "v1", true, nil
	}
	now = now.Add(31 * time.Minute)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("first incremental step did no work")
	}
	got, err := st.Messages().GetMessage(ctx, m1.ID)
	if err != nil || got.Unread || !got.Flagged {
		t.Fatalf("flag snapshot not applied: %+v err=%v", got, err)
	}
	state, _ := svc.loadState(ctx, "mb_t")
	if state.Folders[0].FlagVersion != "v1" {
		t.Fatalf("stored flag version = %q", state.Folders[0].FlagVersion)
	}

	// An unchanged version returns no snapshot; the service must not apply
	// or emit a bogus snapshot.
	prov.flagSnapshotIfChanged = func(_ context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error) {
		if since != "v1" {
			t.Fatalf("second incremental flag version = %q, want v1", since)
		}
		return domain.FolderFlagSnapshot{
			Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: true, Flagged: false}},
			CountsKnown: true,
			TotalCount:  1,
			UnreadCount: 1,
		}, "v1", false, nil
	}
	now = now.Add(31 * time.Minute)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("unchanged incremental step did no work")
	}
	got, err = st.Messages().GetMessage(ctx, m1.ID)
	if err != nil || got.Unread || !got.Flagged {
		t.Fatalf("unchanged flag version overwrote local flags: %+v err=%v", got, err)
	}
	if len(prov.flagSnapshotVersions) < 2 || prov.flagSnapshotVersions[1] != "v1" {
		t.Fatalf("flag versions passed = %v", prov.flagSnapshotVersions)
	}
	if prov.flagSnapshotCalls != 0 {
		t.Fatalf("full flag snapshot called %d times despite conditional capability", prov.flagSnapshotCalls)
	}

	// A version-only advance (for example an expunge that changed no fetched
	// flags) is persisted without applying the stale empty snapshot.
	prov.flagSnapshotIfChanged = func(_ context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error) {
		if since != "v1" || force {
			t.Fatalf("third incremental flag args since=%q force=%v, want v1 and no force", since, force)
		}
		return domain.FolderFlagSnapshot{
			Flags:       []domain.MessageFlagState{{ProviderID: "p1", Unread: true, Flagged: false}},
			CountsKnown: true,
			TotalCount:  1,
			UnreadCount: 1,
		}, "v2", false, nil
	}
	now = now.Add(31 * time.Minute)
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("version-only incremental step did no work")
	}
	got, err = st.Messages().GetMessage(ctx, m1.ID)
	if err != nil || got.Unread || !got.Flagged {
		t.Fatalf("version-only unchanged flags overwrote local state: %+v err=%v", got, err)
	}
	state, _ = svc.loadState(ctx, "mb_t")
	if state.Folders[0].FlagVersion != "v2" {
		t.Fatalf("stored version after unchanged snapshot = %q, want v2", state.Folders[0].FlagVersion)
	}
}

type headerAuthMarker struct {
	mu    sync.Mutex
	calls []string
}

func (m *headerAuthMarker) MarkNeedsReauth(ctx context.Context, mailboxID string, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, mailboxID)
	return true, nil
}

func (m *headerAuthMarker) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func TestHeaderIndexUnauthorizedMarksMailboxReauth(t *testing.T) {
	st := openHeaderStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{ID: "mb_h", Name: "H", Provider: domain.ProviderIMAP, Email: "h@example.test", State: domain.MailboxActive}
	seedMailbox(t, st, mb,
		domain.Folder{ID: "f_inbox", MailboxID: "mb_h", ProviderID: "INBOX", Name: "Inbox", Role: domain.FolderInbox},
	)
	prov := &testProvider{captureErr: domain.Errorf(domain.ErrUnauthorized, "expired")}
	marker := &headerAuthMarker{}
	svc := New(Options{
		Store: st, Providers: testProviders{p: prov}, Settings: testSettings{minutes: 30},
		AuthFailures: marker, Now: func() time.Time { return now },
	})
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("initial step did no work")
	}
	if !svc.stepMailbox(ctx, mb) {
		t.Fatal("baseline step did no work")
	}
	if marker.count() != 1 || marker.calls[0] != "mb_h" {
		t.Fatalf("auth marker calls = %+v, want [mb_h]", marker.calls)
	}
}
