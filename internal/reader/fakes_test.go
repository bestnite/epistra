package reader

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

// --- in-memory store fakes ---

type fakeStore struct {
	mu           sync.Mutex
	mailboxes    map[string]*domain.Mailbox
	messages     map[string]*domain.MessageMeta
	folders      map[string][]domain.Folder
	attempts     []domain.UnsubscribeAttempt
	receipts     []domain.ReceiptRecord
	messageWrite int
	flagUpdates  int
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		mailboxes: map[string]*domain.Mailbox{},
		messages:  map[string]*domain.MessageMeta{},
		folders:   map[string][]domain.Folder{},
	}
}

func (s *fakeStore) Mailboxes() domain.MailboxRepo        { return fakeMailboxRepo{s} }
func (s *fakeStore) Folders() domain.FolderRepo           { return fakeFolderRepo{s} }
func (s *fakeStore) Messages() domain.MessageRepo         { return fakeMessageRepo{s} }
func (s *fakeStore) Unsubscribes() domain.UnsubscribeRepo { return fakeUnsubscribeRepo{s} }
func (s *fakeStore) Receipts() domain.ReceiptRepo         { return fakeReceiptRepo{s} }

type fakeMailboxRepo struct{ s *fakeStore }

func (r fakeMailboxRepo) CreateMailbox(ctx context.Context, m *domain.Mailbox) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	cp := *m
	r.s.mailboxes[m.ID] = &cp
	return nil
}
func (r fakeMailboxRepo) UpdateMailbox(ctx context.Context, m *domain.Mailbox) error {
	return r.CreateMailbox(ctx, m)
}
func (r fakeMailboxRepo) GetMailbox(ctx context.Context, id string) (*domain.Mailbox, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	m, ok := r.s.mailboxes[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *m
	return &cp, nil
}
func (r fakeMailboxRepo) ListMailboxes(ctx context.Context) ([]domain.Mailbox, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	out := make([]domain.Mailbox, 0, len(r.s.mailboxes))
	for _, m := range r.s.mailboxes {
		out = append(out, *m)
	}
	return out, nil
}
func (r fakeMailboxRepo) DeleteMailbox(ctx context.Context, id string) error { return nil }
func (r fakeMailboxRepo) GetCredential(ctx context.Context, mailboxID string) (*domain.MailboxCredential, error) {
	return nil, domain.ErrNotFound
}
func (r fakeMailboxRepo) PutCredential(ctx context.Context, c *domain.MailboxCredential) error {
	return nil
}
func (r fakeMailboxRepo) DeleteCredential(ctx context.Context, mailboxID string) error { return nil }

type fakeFolderRepo struct{ s *fakeStore }

func (r fakeFolderRepo) ReplaceFolders(ctx context.Context, mailboxID string, folders []domain.Folder) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.s.folders[mailboxID] = append([]domain.Folder(nil), folders...)
	return nil
}
func (r fakeFolderRepo) ListFolders(ctx context.Context, mailboxID string) ([]domain.Folder, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return append([]domain.Folder(nil), r.s.folders[mailboxID]...), nil
}
func (r fakeFolderRepo) GetFolder(ctx context.Context, mailboxID, providerID string) (*domain.Folder, error) {
	return nil, domain.ErrNotFound
}
func (r fakeFolderRepo) UpdateFolderCounts(ctx context.Context, mailboxID, providerID string, total, unread int, countsKnown bool, updatedAt time.Time) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	for i := range r.s.folders[mailboxID] {
		f := &r.s.folders[mailboxID][i]
		if f.ProviderID == providerID {
			f.TotalCount, f.UnreadCount, f.CountsKnown, f.UpdatedAt = total, unread, countsKnown, updatedAt
		}
	}
	return nil
}
func (r fakeFolderRepo) AdjustFolderUnread(ctx context.Context, mailboxID, providerID string, delta int, updatedAt time.Time) error {
	return r.AdjustFolderCounts(ctx, mailboxID, providerID, delta, 0, updatedAt)
}
func (r fakeFolderRepo) AdjustFolderCounts(ctx context.Context, mailboxID, providerID string, unreadDelta, totalDelta int, updatedAt time.Time) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	for i := range r.s.folders[mailboxID] {
		f := &r.s.folders[mailboxID][i]
		if f.ProviderID == providerID && f.CountsKnown {
			f.UnreadCount = max(f.UnreadCount+unreadDelta, 0)
			f.TotalCount = max(f.TotalCount+totalDelta, 0)
			f.UpdatedAt = updatedAt
		}
	}
	return nil
}
func (r fakeFolderRepo) DeleteFolders(ctx context.Context, mailboxID string) error { return nil }

type fakeMessageRepo struct{ s *fakeStore }

func (r fakeMessageRepo) UpsertMessage(ctx context.Context, m *domain.MessageMeta) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	cp := *m
	r.s.messages[m.ID] = &cp
	r.s.messageWrite++
	return nil
}
func (r fakeMessageRepo) UpsertMessages(ctx context.Context, msgs []domain.MessageMeta) error {
	for i := range msgs {
		_ = r.UpsertMessage(ctx, &msgs[i])
	}
	return nil
}
func (r fakeMessageRepo) GetMessage(ctx context.Context, id string) (*domain.MessageMeta, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	m, ok := r.s.messages[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *m
	return &cp, nil
}
func (r fakeMessageRepo) GetMessageByProviderID(ctx context.Context, mailboxID, providerID string) (*domain.MessageMeta, error) {
	return nil, domain.ErrNotFound
}
func (r fakeMessageRepo) ListMessages(ctx context.Context, q domain.MessageQuery) ([]domain.MessageMeta, error) {
	return nil, nil
}
func (r fakeMessageRepo) ListMessageFlags(ctx context.Context, mailboxID, folderID string) ([]domain.MessageFlagRow, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	out := []domain.MessageFlagRow{}
	for _, m := range r.s.messages {
		if m.MailboxID != mailboxID {
			continue
		}
		if folderID != "" && !containsString(m.FolderIDs, folderID) {
			continue
		}
		out = append(out, domain.MessageFlagRow{ID: m.ID, ProviderID: m.ProviderID, Unread: m.Unread, Flagged: m.Flagged})
	}
	return out, nil
}
func (r fakeMessageRepo) ListThreads(ctx context.Context, q domain.MessageQuery) ([]domain.MessageThread, error) {
	return nil, nil
}
func (r fakeMessageRepo) UpdateFlags(ctx context.Context, id string, unread, flagged bool) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.s.flagUpdates++
	if m, ok := r.s.messages[id]; ok {
		m.Unread = unread
		m.Flagged = flagged
	}
	return nil
}
func (r fakeMessageRepo) SetFolderMembership(ctx context.Context, id string, folderIDs []string) error {
	return nil
}
func (r fakeMessageRepo) RemoveFromFolder(ctx context.Context, mailboxID, folderID string, messageIDs []string) error {
	return nil
}
func (r fakeMessageRepo) DeleteMessage(ctx context.Context, id string) error { return nil }
func (r fakeMessageRepo) DeleteMessagesByMailbox(ctx context.Context, mailboxID string) error {
	return nil
}
func (r fakeMessageRepo) PruneMessages(ctx context.Context, mailboxID string, cutoff time.Time) (int64, error) {
	return 0, nil
}
func (r fakeMessageRepo) CountMessages(ctx context.Context, mailboxID string) (int64, error) {
	return 0, nil
}

type fakeUnsubscribeRepo struct{ s *fakeStore }

func (r fakeUnsubscribeRepo) CreateUnsubscribeAttempt(ctx context.Context, a *domain.UnsubscribeAttempt) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.s.attempts = append(r.s.attempts, *a)
	return nil
}
func (r fakeUnsubscribeRepo) UpdateUnsubscribeAttempt(ctx context.Context, a *domain.UnsubscribeAttempt) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	for i := range r.s.attempts {
		if r.s.attempts[i].ID == a.ID {
			r.s.attempts[i] = *a
			return nil
		}
	}
	r.s.attempts = append(r.s.attempts, *a)
	return nil
}
func (r fakeUnsubscribeRepo) GetUnsubscribeAttempt(ctx context.Context, id string) (*domain.UnsubscribeAttempt, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	for i := range r.s.attempts {
		if r.s.attempts[i].ID == id {
			cp := r.s.attempts[i]
			return &cp, nil
		}
	}
	return nil, domain.ErrNotFound
}
func (r fakeUnsubscribeRepo) LatestUnsubscribeAttempt(ctx context.Context, mailboxID, messageID, method, targetHost string) (*domain.UnsubscribeAttempt, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	var best *domain.UnsubscribeAttempt
	for i := range r.s.attempts {
		a := r.s.attempts[i]
		if a.MailboxID != mailboxID || a.MessageID != messageID || a.Method != method || a.TargetHost != targetHost {
			continue
		}
		if best == nil || a.UpdatedAt.After(best.UpdatedAt) || (a.UpdatedAt.Equal(best.UpdatedAt) && a.CreatedAt.After(best.CreatedAt)) ||
			(a.UpdatedAt.Equal(best.UpdatedAt) && a.CreatedAt.Equal(best.CreatedAt) && i > bestIndex(r.s.attempts, best.ID)) {
			cp := a
			best = &cp
		}
	}
	if best == nil {
		return nil, domain.ErrNotFound
	}
	return best, nil
}
func bestIndex(list []domain.UnsubscribeAttempt, id string) int {
	for i := range list {
		if list[i].ID == id {
			return i
		}
	}
	return -1
}
func (r fakeUnsubscribeRepo) ListUnsubscribeAttempts(ctx context.Context, mailboxID, messageID string, limit int) ([]domain.UnsubscribeAttempt, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	var out []domain.UnsubscribeAttempt
	for _, a := range r.s.attempts {
		if a.MailboxID == mailboxID && a.MessageID == messageID {
			out = append(out, a)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}
func (r fakeUnsubscribeRepo) DeleteUnsubscribeAttemptsByMailbox(ctx context.Context, mailboxID string) error {
	return nil
}
func (r fakeUnsubscribeRepo) MarkPendingUnsubscribeUnknown(ctx context.Context) (int64, error) {
	return 0, nil
}

type fakeReceiptRepo struct{ s *fakeStore }

func (r fakeReceiptRepo) ClaimReceipt(ctx context.Context, rec *domain.ReceiptRecord) (bool, *domain.ReceiptRecord, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	for i := range r.s.receipts {
		e := r.s.receipts[i]
		if e.MailboxID == rec.MailboxID && e.MessageID == rec.MessageID && strings.EqualFold(e.Recipient, rec.Recipient) {
			cp := e
			return false, &cp, nil
		}
	}
	r.s.receipts = append(r.s.receipts, *rec)
	return true, nil, nil
}
func (r fakeReceiptRepo) UpdateReceipt(ctx context.Context, rec *domain.ReceiptRecord) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	for i := range r.s.receipts {
		if r.s.receipts[i].ID == rec.ID {
			r.s.receipts[i] = *rec
			return nil
		}
	}
	r.s.receipts = append(r.s.receipts, *rec)
	return nil
}
func (r fakeReceiptRepo) ListReceiptsForMessage(ctx context.Context, mailboxID, messageID string) ([]domain.ReceiptRecord, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	var out []domain.ReceiptRecord
	for _, rec := range r.s.receipts {
		if rec.MailboxID == mailboxID && rec.MessageID == messageID {
			out = append(out, rec)
		}
	}
	return out, nil
}
func (r fakeReceiptRepo) DeleteReceiptsByMailbox(ctx context.Context, mailboxID string) error {
	return nil
}

// --- settings fake ---

type fakeSettings struct {
	mu       sync.Mutex
	strs     map[string]string
	bools    map[string]bool
	globalEx []domain.PrivacyException
	mbEx     map[string][]domain.PrivacyException
	resolves []string
}

func newFakeSettings() *fakeSettings {
	return &fakeSettings{
		strs:  map[string]string{},
		bools: map[string]bool{},
		mbEx:  map[string][]domain.PrivacyException{},
	}
}

func settingKey(mailboxID, key string) string {
	if mailboxID == "" {
		mailboxID = "global"
	}
	return mailboxID + "\x00" + key
}

func (f *fakeSettings) setStr(mailboxID, key, v string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.strs[settingKey(mailboxID, key)] = v
}
func (f *fakeSettings) setBool(mailboxID, key string, v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bools[settingKey(mailboxID, key)] = v
}
func (f *fakeSettings) addException(mailboxID string, ex domain.PrivacyException) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if mailboxID == "" {
		f.globalEx = append(f.globalEx, ex)
		return
	}
	f.mbEx[mailboxID] = append(f.mbEx[mailboxID], ex)
}
func defaultBoolValue(key string) bool {
	switch key {
	case settings.KeyShowUnsubscribe, settings.KeyShowCodeCopy, settings.KeyShowSenderActions,
		settings.KeyOneClickEnabled, settings.KeyCodeDetection:
		return true
	}
	return false
}
func defaultStringValue(key string) string {
	switch key {
	case settings.KeyRemoteDefault:
		return "block"
	case settings.KeyReceiptPolicy:
		return "never"
	case settings.KeyReadingMode:
		return "sanitized"
	}
	return ""
}
func (f *fakeSettings) Bool(ctx context.Context, mailboxID, key string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.bools[settingKey(mailboxID, key)]; ok {
		return v, nil
	}
	if v, ok := f.bools[settingKey("", key)]; ok {
		return v, nil
	}
	return defaultBoolValue(key), nil
}
func (f *fakeSettings) String(ctx context.Context, mailboxID, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.strs[settingKey(mailboxID, key)]; ok {
		return v, nil
	}
	if v, ok := f.strs[settingKey("", key)]; ok {
		return v, nil
	}
	return defaultStringValue(key), nil
}

func (f *fakeSettings) ResolveException(ctx context.Context, mailboxID, typ, value string) (string, string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	norm := value
	switch typ {
	case "sender", "sender_domain":
		norm = strings.ToLower(strings.TrimSpace(value))
	case "resource_origin":
		if info, ok := parseURLInfo(value, false); ok {
			norm = info.Origin
		}
	}
	f.resolves = append(f.resolves, typ+"|"+norm)
	match := func(list []domain.PrivacyException) (string, bool) {
		decision := ""
		found := false
		for _, ex := range list {
			if !strings.EqualFold(ex.Type, typ) {
				continue
			}
			exv := ex.Value
			switch typ {
			case "sender", "sender_domain":
				exv = strings.ToLower(strings.TrimSpace(exv))
			case "resource_origin":
				if info, ok := parseURLInfo(exv, false); ok {
					exv = info.Origin
				}
			}
			if exv == norm {
				decision = strings.ToLower(ex.Decision)
				found = true
			}
		}
		return decision, found
	}
	if mailboxID != "" {
		if d, ok := match(f.mbEx[mailboxID]); ok {
			return d, "mailbox", true
		}
	}
	if d, ok := match(f.globalEx); ok {
		return d, "global", true
	}
	return "", "", false
}

// --- provider fakes ---

type fakeProvider struct {
	mu             sync.Mutex
	raw            []byte
	caps           domain.CapabilitySet
	capsErr        error
	fetchErr       error
	fetches        int
	capsCall       int
	closes         int
	mutates        int
	body           *domain.BodyContent
	attachmentData []byte
}

func (p *fakeProvider) Kind() string { return "imap" }
func (p *fakeProvider) Capabilities(ctx context.Context) (domain.CapabilitySet, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.capsCall++
	return p.caps, p.capsErr
}
func (p *fakeProvider) ListFolders(ctx context.Context) ([]domain.Folder, error) { return nil, nil }
func (p *fakeProvider) CaptureBoundary(ctx context.Context, folderID string) (json.RawMessage, error) {
	return nil, nil
}
func (p *fakeProvider) SyncPage(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	return domain.SyncPageResult{}, nil
}
func (p *fakeProvider) ListFolderPage(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
	return domain.MessagePage{}, nil
}
func (p *fakeProvider) ListOlder(ctx context.Context, q domain.ListOlderQuery) (domain.OlderPage, error) {
	return domain.OlderPage{}, nil
}
func (p *fakeProvider) Search(ctx context.Context, q domain.SearchQuery) (domain.SearchPage, error) {
	return domain.SearchPage{}, nil
}
func (p *fakeProvider) FetchRaw(ctx context.Context, providerID string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fetches++
	if p.fetchErr != nil {
		return nil, p.fetchErr
	}
	return append([]byte(nil), p.raw...), nil
}
func (p *fakeProvider) FetchAttachment(ctx context.Context, providerID, partID string) ([]byte, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.attachmentData != nil {
		return append([]byte(nil), p.attachmentData...), "application/pdf", nil
	}
	return nil, "", domain.ErrNotFound
}

func (p *fakeProvider) FetchBody(ctx context.Context, providerID string) (domain.BodyContent, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fetches++
	if p.body != nil {
		bc := *p.body
		bc.Raw = append([]byte(nil), bc.Raw...)
		bc.Attachments = append([]domain.AttachmentInfo(nil), bc.Attachments...)
		return bc, nil
	}
	if p.fetchErr != nil {
		return domain.BodyContent{}, p.fetchErr
	}
	return domain.BodyContent{Raw: append([]byte(nil), p.raw...), Complete: true}, nil
}
func (p *fakeProvider) Mutate(ctx context.Context, providerID string, m domain.Mutation) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mutates++
	return nil
}
func (p *fakeProvider) Send(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
	return domain.SendResult{Status: domain.SendRejected}, nil
}
func (p *fakeProvider) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closes++
	return nil
}

type fakeProviders struct {
	mu   sync.Mutex
	byID map[string]*fakeProvider
}

func (f *fakeProviders) ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.byID[mb.ID]
	if !ok {
		return nil, errors.New("no provider")
	}
	return p, nil
}
func (f *fakeProviders) set(mailboxID string, p *fakeProvider) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byID[mailboxID] = p
}

// --- action fakes ---

type fakePoster struct {
	mu      sync.Mutex
	calls   []string
	status  int
	err     error
	block   bool
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *fakePoster) Post(ctx context.Context, verifiedURL string) (int, bool, error) {
	p.mu.Lock()
	p.calls = append(p.calls, verifiedURL)
	block, started, release := p.block, p.started, p.release
	status, err := p.status, p.err
	p.mu.Unlock()
	if block {
		if started != nil {
			p.once.Do(func() { close(started) })
		}
		if release != nil {
			select {
			case <-release:
			case <-ctx.Done():
				return 0, true, ctx.Err()
			}
		}
	}
	return status, false, err
}
func (p *fakePoster) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}
func (p *fakePoster) last() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.calls) == 0 {
		return ""
	}
	return p.calls[len(p.calls)-1]
}

type sentMessage struct {
	mailboxID string
	msg       domain.OutgoingMessage
}

type fakeSender struct {
	mu      sync.Mutex
	calls   []sentMessage
	attempt *domain.SendAttempt
	err     error
}

func (s *fakeSender) SendRaw(ctx context.Context, mailboxID string, msg domain.OutgoingMessage) (*domain.SendAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := msg
	cp.Raw = append([]byte(nil), msg.Raw...)
	s.calls = append(s.calls, sentMessage{mailboxID: mailboxID, msg: cp})
	if s.attempt != nil {
		att := *s.attempt
		return &att, s.err
	}
	return nil, s.err
}
func (s *fakeSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}
func (s *fakeSender) last() *sentMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) == 0 {
		return nil
	}
	cp := s.calls[len(s.calls)-1]
	return &cp
}

type draftCall struct {
	mailboxID string
	recipient string
	subject   string
	body      string
}

type fakeDraftCreator struct {
	mu    sync.Mutex
	calls []draftCall
	id    string
	err   error
}

func (d *fakeDraftCreator) CreateUnsubscribeDraft(ctx context.Context, mailboxID, recipient, subject, body string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, draftCall{mailboxID, recipient, subject, body})
	if d.err != nil {
		return "", d.err
	}
	if d.id != "" {
		return d.id, nil
	}
	return "draft_test_1", nil
}

// --- test environment ---

type testEnv struct {
	t         *testing.T
	store     *fakeStore
	settings  *fakeSettings
	provider  *fakeProvider
	providers *fakeProviders
	poster    *fakePoster
	sender    *fakeSender
	drafts    *fakeDraftCreator
	svc       *Service

	mailboxID string
	msgID     string

	mu          sync.Mutex
	dkimCalls   int
	dkimSigs    []DKIMSignature
	dkimFn      func(ctx context.Context, raw []byte) ([]DKIMSignature, error)
	urlValidate URLValidatorFunc
	nowTime     time.Time
}

func baseCaps() domain.CapabilitySet {
	return domain.CapabilitySet{
		Provider:            "imap",
		Search:              true,
		Move:                true,
		Archive:             true,
		Trash:               true,
		Flags:               true,
		OneClickUnsubscribe: true,
		ReadReceipts:        true,
		RawDownload:         true,
		MaxSendBytes:        25 << 20,
	}
}

func newTestEnv(t *testing.T, raw []byte, caps domain.CapabilitySet) *testEnv {
	t.Helper()
	e := &testEnv{
		t:         t,
		store:     newFakeStore(),
		settings:  newFakeSettings(),
		provider:  &fakeProvider{raw: append([]byte(nil), raw...), caps: caps},
		poster:    &fakePoster{status: 200},
		sender:    &fakeSender{attempt: &domain.SendAttempt{ID: "att_1", Status: string(domain.SendAccepted)}},
		drafts:    &fakeDraftCreator{id: "draft_test_1"},
		mailboxID: "mb1",
		msgID:     domain.MessageID("mb1", "prov1"),
		nowTime:   time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		dkimSigs: []DKIMSignature{{
			Domain:     "example.com",
			HeaderKeys: []string{"from", "to", "subject", "list-unsubscribe", "list-unsubscribe-post"},
		}},
	}
	e.providers = &fakeProviders{byID: map[string]*fakeProvider{"mb1": e.provider}}
	e.store.mailboxes["mb1"] = &domain.Mailbox{
		ID:          "mb1",
		Name:        "Personal",
		Email:       "me@example.org",
		DisplayName: "Me",
		Provider:    domain.ProviderIMAP,
		State:       domain.MailboxActive,
	}
	cfg := Config{
		Store:          e.store,
		Settings:       e.settings,
		Providers:      e.providers,
		RawSender:      e.sender,
		DraftCreator:   e.drafts,
		OneClickPoster: e.poster,
		Now:            func() time.Time { return e.now() },
		DKIMVerify: func(ctx context.Context, raw []byte) ([]DKIMSignature, error) {
			e.mu.Lock()
			e.dkimCalls++
			fn := e.dkimFn
			sigs := append([]DKIMSignature(nil), e.dkimSigs...)
			e.mu.Unlock()
			if fn != nil {
				return fn(ctx, raw)
			}
			return sigs, nil
		},
		URLValidator: func(raw string) (string, error) {
			e.mu.Lock()
			fn := e.urlValidate
			e.mu.Unlock()
			if fn != nil {
				return fn(raw)
			}
			return ValidatePublicHTTPSURL(raw)
		},
	}
	e.svc = NewService(cfg)
	return e
}

func (e *testEnv) now() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.nowTime
}

func (e *testEnv) advance(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.nowTime = e.nowTime.Add(d)
}

func (e *testEnv) setDKIM(sigs ...DKIMSignature) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dkimSigs = sigs
}

func (e *testEnv) dkimCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dkimCalls
}

func (e *testEnv) detail(mode string) *Detail {
	e.t.Helper()
	d, err := e.svc.Detail(context.Background(), "sess1", e.msgID, mode)
	if err != nil {
		e.t.Fatalf("Detail: %v", err)
	}
	return d
}

func (e *testEnv) cacheMeta(junk, phishing bool, folderIDs ...string) {
	e.t.Helper()
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	e.store.messages[e.msgID] = &domain.MessageMeta{
		ID:          e.msgID,
		MailboxID:   "mb1",
		ProviderID:  "prov1",
		Subject:     "Cached",
		FromAddress: "sender@example.com",
		Junk:        junk,
		Phishing:    phishing,
		FolderIDs:   folderIDs,
		Unread:      true,
		ReceivedAt:  e.now(),
	}
}

func (e *testEnv) setRaw(raw []byte) {
	e.provider.mu.Lock()
	defer e.provider.mu.Unlock()
	e.provider.raw = append([]byte(nil), raw...)
}

func (e *testEnv) attempts() []domain.UnsubscribeAttempt {
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	return append([]domain.UnsubscribeAttempt(nil), e.store.attempts...)
}

func (e *testEnv) receipts() []domain.ReceiptRecord {
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	return append([]domain.ReceiptRecord(nil), e.store.receipts...)
}
