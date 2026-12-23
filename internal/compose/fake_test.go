package compose

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/files"
	"mail/internal/settings"
)

// In-memory Store -----------------------------------------------------------

type fakeStore struct {
	mu        sync.Mutex
	mailboxes map[string]*domain.Mailbox
	drafts    map[string]*domain.Draft
	uploads   map[string]*domain.Upload
	attempts  map[string]*domain.SendAttempt

	failCreateUpload error
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		mailboxes: make(map[string]*domain.Mailbox),
		drafts:    make(map[string]*domain.Draft),
		uploads:   make(map[string]*domain.Upload),
		attempts:  make(map[string]*domain.SendAttempt),
	}
}

func (s *fakeStore) addMailbox(mb domain.Mailbox) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if mb.ID == "" {
		mb.ID = domain.NewID("mb")
	}
	cp := mb
	s.mailboxes[mb.ID] = &cp
}

func (s *fakeStore) Mailboxes() domain.MailboxRepo { return s }
func (s *fakeStore) Drafts() domain.DraftRepo      { return s }
func (s *fakeStore) Uploads() domain.UploadRepo    { return s }
func (s *fakeStore) Attempts() domain.AttemptRepo  { return s }

// MailboxRepo
func (s *fakeStore) CreateMailbox(ctx context.Context, m *domain.Mailbox) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *m
	s.mailboxes[m.ID] = &cp
	return nil
}
func (s *fakeStore) UpdateMailbox(ctx context.Context, m *domain.Mailbox) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *m
	s.mailboxes[m.ID] = &cp
	return nil
}
func (s *fakeStore) GetMailbox(ctx context.Context, id string) (*domain.Mailbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mb, ok := s.mailboxes[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *mb
	return &cp, nil
}
func (s *fakeStore) ListMailboxes(ctx context.Context) ([]domain.Mailbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.Mailbox, 0, len(s.mailboxes))
	for _, mb := range s.mailboxes {
		out = append(out, *mb)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
func (s *fakeStore) DeleteMailbox(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.mailboxes[id]; !ok {
		return domain.ErrNotFound
	}
	delete(s.mailboxes, id)
	return nil
}
func (s *fakeStore) GetCredential(ctx context.Context, mailboxID string) (*domain.MailboxCredential, error) {
	return nil, domain.ErrNotFound
}
func (s *fakeStore) PutCredential(ctx context.Context, c *domain.MailboxCredential) error { return nil }
func (s *fakeStore) DeleteCredential(ctx context.Context, mailboxID string) error         { return nil }

// DraftRepo
func (s *fakeStore) CreateDraft(ctx context.Context, d *domain.Draft) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.drafts[d.ID]; exists {
		return domain.ErrConflict
	}
	s.drafts[d.ID] = cloneDraft(d)
	return nil
}
func (s *fakeStore) GetDraft(ctx context.Context, id string) (*domain.Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.drafts[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return cloneDraft(d), nil
}
func (s *fakeStore) ListDrafts(ctx context.Context, mailboxID string, limit, offset int) ([]domain.Draft, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var all []domain.Draft
	for _, d := range s.drafts {
		if mailboxID != "" && d.MailboxID != mailboxID {
			continue
		}
		all = append(all, *cloneDraft(d))
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	if offset < 0 {
		offset = 0
	}
	if offset >= len(all) {
		return []domain.Draft{}, nil
	}
	all = all[offset:]
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}
func (s *fakeStore) UpdateDraft(ctx context.Context, d *domain.Draft, expectedVersion int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.drafts[d.ID]
	if !ok {
		return domain.ErrNotFound
	}
	if cur.Version != expectedVersion {
		return domain.ErrConflict
	}
	s.drafts[d.ID] = cloneDraft(d)
	return nil
}
func (s *fakeStore) DeleteDraft(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.drafts[id]; !ok {
		return domain.ErrNotFound
	}
	delete(s.drafts, id)
	return nil
}
func (s *fakeStore) CountDraftsByMailbox(ctx context.Context, mailboxID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, d := range s.drafts {
		if d.MailboxID == mailboxID {
			n++
		}
	}
	return n, nil
}
func (s *fakeStore) CountEditableDrafts(ctx context.Context, mailboxID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, d := range s.drafts {
		if d.Status == StatusDraft && (mailboxID == "" || d.MailboxID == mailboxID) {
			n++
		}
	}
	return n, nil
}

// UploadRepo
func (s *fakeStore) CreateUpload(ctx context.Context, u *domain.Upload) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failCreateUpload != nil {
		return s.failCreateUpload
	}
	if _, exists := s.uploads[u.ID]; exists {
		return domain.ErrConflict
	}
	cp := *u
	s.uploads[u.ID] = &cp
	return nil
}
func (s *fakeStore) GetUpload(ctx context.Context, id string) (*domain.Upload, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.uploads[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *u
	return &cp, nil
}
func (s *fakeStore) ListUploads(ctx context.Context, draftID string) ([]domain.Upload, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.Upload
	for _, u := range s.uploads {
		if u.DraftID == draftID {
			out = append(out, *u)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
func (s *fakeStore) UpdateUpload(ctx context.Context, u *domain.Upload) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.uploads[u.ID]; !ok {
		return domain.ErrNotFound
	}
	cp := *u
	s.uploads[u.ID] = &cp
	return nil
}
func (s *fakeStore) DeleteUpload(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.uploads[id]; !ok {
		return domain.ErrNotFound
	}
	delete(s.uploads, id)
	return nil
}
func (s *fakeStore) ListAllUploads(ctx context.Context) ([]domain.Upload, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]domain.Upload, 0, len(s.uploads))
	for _, u := range s.uploads {
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
func (s *fakeStore) SetUploadDraft(ctx context.Context, id, draftID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.uploads[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.DraftID = draftID
	return nil
}

// AttemptRepo
func (s *fakeStore) CreateAttempt(ctx context.Context, a *domain.SendAttempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.attempts[a.ID]; exists {
		return domain.ErrConflict
	}
	for _, existing := range s.attempts {
		if a.IdempotencyKey != "" && existing.DraftID == a.DraftID && existing.IdempotencyKey == a.IdempotencyKey {
			return domain.ErrConflict
		}
		if a.Status == AttemptPending && existing.Status == AttemptPending && a.DraftID != "" &&
			existing.DraftID == a.DraftID && existing.DraftVersion == a.DraftVersion {
			return domain.ErrConflict
		}
	}
	s.attempts[a.ID] = cloneAttempt(a)
	return nil
}
func (s *fakeStore) GetAttempt(ctx context.Context, id string) (*domain.SendAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.attempts[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return cloneAttempt(a), nil
}
func (s *fakeStore) GetAttemptByIdempotencyKey(ctx context.Context, draftID, key string) (*domain.SendAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == "" {
		return nil, domain.ErrNotFound
	}
	for _, a := range s.attempts {
		if a.DraftID == draftID && a.IdempotencyKey == key {
			return cloneAttempt(a), nil
		}
	}
	return nil, domain.ErrNotFound
}
func (s *fakeStore) GetPendingAttemptForRevision(ctx context.Context, draftID string, version int64) (*domain.SendAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if draftID == "" {
		return nil, domain.ErrNotFound
	}
	for _, a := range s.attempts {
		if a.DraftID == draftID && a.DraftVersion == version && a.Status == AttemptPending {
			return cloneAttempt(a), nil
		}
	}
	return nil, domain.ErrNotFound
}
func (s *fakeStore) ListAttempts(ctx context.Context, q domain.AttemptQuery) ([]domain.SendAttempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.SendAttempt
	for _, a := range s.attempts {
		if q.MailboxID != "" && a.MailboxID != q.MailboxID {
			continue
		}
		if q.DraftID != "" && a.DraftID != q.DraftID {
			continue
		}
		if len(q.Statuses) > 0 {
			ok := false
			for _, st := range q.Statuses {
				if a.Status == st {
					ok = true
					break
				}
			}
			if !ok {
				continue
			}
		}
		if q.UnresolvedOnly && a.Status != AttemptPending && a.Status != AttemptUnknown {
			continue
		}
		out = append(out, *cloneAttempt(a))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}
func (s *fakeStore) UpdateAttempt(ctx context.Context, a *domain.SendAttempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.attempts[a.ID]; !ok {
		return domain.ErrNotFound
	}
	s.attempts[a.ID] = cloneAttempt(a)
	return nil
}
func (s *fakeStore) DeleteAttemptsByMailbox(ctx context.Context, mailboxID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, a := range s.attempts {
		if a.MailboxID == mailboxID {
			delete(s.attempts, id)
		}
	}
	return nil
}
func (s *fakeStore) CountUnresolvedByMailbox(ctx context.Context, mailboxID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, a := range s.attempts {
		if a.MailboxID == mailboxID && (a.Status == AttemptPending || a.Status == AttemptUnknown) {
			n++
		}
	}
	return n, nil
}
func (s *fakeStore) MarkPendingUnknown(ctx context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, a := range s.attempts {
		if a.Status == AttemptPending {
			a.Status = AttemptUnknown
			n++
		}
	}
	return n, nil
}

func cloneDraft(d *domain.Draft) *domain.Draft {
	if d == nil {
		return nil
	}
	cp := *d
	cp.To = append([]domain.Address(nil), d.To...)
	cp.Cc = append([]domain.Address(nil), d.Cc...)
	cp.Bcc = append([]domain.Address(nil), d.Bcc...)
	cp.InlineUploadIDs = append([]string(nil), d.InlineUploadIDs...)
	cp.AttachmentIDs = append([]string(nil), d.AttachmentIDs...)
	return &cp
}

func cloneAttempt(a *domain.SendAttempt) *domain.SendAttempt {
	if a == nil {
		return nil
	}
	cp := *a
	cp.Frozen = append(json.RawMessage(nil), a.Frozen...)
	cp.FrozenUploadIDs = append([]string(nil), a.FrozenUploadIDs...)
	cp.Recipients = append([]domain.SendRecipientOutcome(nil), a.Recipients...)
	if a.FailedRecipients != nil {
		cp.FailedRecipients = make(map[string]string, len(a.FailedRecipients))
		for k, v := range a.FailedRecipients {
			cp.FailedRecipients[k] = v
		}
	}
	return &cp
}

// In-memory Settings ---------------------------------------------------------

type fakeSettings struct {
	mu      sync.Mutex
	global  map[string]json.RawMessage
	mailbox map[string]map[string]json.RawMessage
}

func newFakeSettings() *fakeSettings {
	return &fakeSettings{global: map[string]json.RawMessage{}, mailbox: map[string]map[string]json.RawMessage{}}
}

func defaultsFor(key string) (json.RawMessage, bool) {
	switch key {
	case settings.KeyComposeMode:
		return json.RawMessage(`"rich"`), true
	case settings.KeyQuoteReplies:
		return json.RawMessage(`true`), true
	case settings.KeySignature:
		return json.RawMessage(`{}`), true
	case settings.KeyDefaultMailbox:
		return json.RawMessage(`""`), true
	case settings.KeyUploadBudgetMB:
		return json.RawMessage(`25`), true
	}
	return nil, false
}

func (f *fakeSettings) setGlobalRaw(key string, raw json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.global[key] = raw
}
func (f *fakeSettings) setGlobal(t *testing.T, key string, value any) {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	f.setGlobalRaw(key, b)
}
func (f *fakeSettings) setMailbox(t *testing.T, mailboxID, key string, value any) {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mailbox[mailboxID] == nil {
		f.mailbox[mailboxID] = map[string]json.RawMessage{}
	}
	f.mailbox[mailboxID][key] = b
}
func (f *fakeSettings) raw(mailboxID, key string) (json.RawMessage, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if mailboxID != "" {
		if m := f.mailbox[mailboxID]; m != nil {
			if v, ok := m[key]; ok {
				return append(json.RawMessage(nil), v...), true
			}
		}
	}
	if v, ok := f.global[key]; ok {
		return append(json.RawMessage(nil), v...), true
	}
	return defaultsFor(key)
}
func (f *fakeSettings) Effective(ctx context.Context, mailboxID, key string) (json.RawMessage, error) {
	v, ok := f.raw(mailboxID, key)
	if !ok {
		return nil, domain.ErrNotFound
	}
	return v, nil
}
func (f *fakeSettings) String(ctx context.Context, mailboxID, key string) (string, error) {
	raw, err := f.Effective(ctx, mailboxID, key)
	if err != nil {
		return "", err
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	return s, nil
}
func (f *fakeSettings) Int(ctx context.Context, mailboxID, key string) (int, error) {
	raw, err := f.Effective(ctx, mailboxID, key)
	if err != nil {
		return 0, err
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, err
	}
	return n, nil
}
func (f *fakeSettings) Bool(ctx context.Context, mailboxID, key string) (bool, error) {
	raw, err := f.Effective(ctx, mailboxID, key)
	if err != nil {
		return false, err
	}
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, err
	}
	return b, nil
}

// Fake Provider --------------------------------------------------------------

type sendCall struct {
	msg domain.OutgoingMessage
}

type fakeProvider struct {
	mu             sync.Mutex
	raw            map[string][]byte
	body           map[string]domain.BodyContent
	sent           []sendCall
	sendFn         func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error)
	caps           domain.CapabilitySet
	closed         int
	label          string
	fetchRawCalls  int
	fetchBodyCalls int
}

func (p *fakeProvider) Kind() string { return "fake" }
func (p *fakeProvider) Capabilities(ctx context.Context) (domain.CapabilitySet, error) {
	return p.caps, nil
}
func (p *fakeProvider) ListFolders(ctx context.Context) ([]domain.Folder, error) { return nil, nil }
func (p *fakeProvider) CaptureBoundary(ctx context.Context, folderID string) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (p *fakeProvider) SyncPage(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	return domain.SyncPageResult{Done: true}, nil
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
	p.fetchRawCalls++
	data, ok := p.raw[providerID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

func (p *fakeProvider) FetchBody(ctx context.Context, providerID string) (domain.BodyContent, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.fetchBodyCalls++
	if bc, ok := p.body[providerID]; ok {
		bc.Raw = append([]byte(nil), bc.Raw...)
		bc.Attachments = append([]domain.AttachmentInfo(nil), bc.Attachments...)
		return bc, nil
	}
	data, ok := p.raw[providerID]
	if !ok {
		return domain.BodyContent{}, domain.ErrNotFound
	}
	return domain.BodyContent{Raw: append([]byte(nil), data...), Complete: true}, nil
}

func (p *fakeProvider) FetchAttachment(ctx context.Context, providerID, partID string) ([]byte, string, error) {
	return nil, "", domain.ErrNotFound
}
func (p *fakeProvider) Mutate(ctx context.Context, providerID string, m domain.Mutation) error {
	return nil
}
func (p *fakeProvider) Send(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
	msg.Raw = append([]byte(nil), msg.Raw...)
	p.mu.Lock()
	p.sent = append(p.sent, sendCall{msg: msg})
	fn := p.sendFn
	p.mu.Unlock()
	if fn != nil {
		return fn(ctx, msg)
	}
	return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov_accepted_1"}, nil
}
func (p *fakeProvider) Close() error {
	p.mu.Lock()
	p.closed++
	p.mu.Unlock()
	return nil
}
func (p *fakeProvider) sends() []sendCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]sendCall(nil), p.sent...)
}

type fakeProviders struct {
	mu     sync.Mutex
	byMail map[string]domain.Provider
	err    error
}

func newFakeProviders() *fakeProviders {
	return &fakeProviders{byMail: map[string]domain.Provider{}}
}
func (f *fakeProviders) set(mailboxID string, p domain.Provider) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byMail[mailboxID] = p
}
func (f *fakeProviders) ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	p, ok := f.byMail[mb.ID]
	if !ok {
		return nil, errors.New("no fake provider")
	}
	return p, nil
}

// Test environment helpers ---------------------------------------------------

type testEnv struct {
	svc       *Service
	store     *fakeStore
	settings  *fakeSettings
	providers *fakeProviders
	files     *files.Store
	dir       string
	now       time.Time
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	fs, err := files.New(filepath.Join(dir, "files"))
	if err != nil {
		t.Fatal(err)
	}
	st := newFakeStore()
	stg := newFakeSettings()
	provs := newFakeProviders()
	svc := NewService(st, stg, provs, fs)
	env := &testEnv{
		svc:       svc,
		store:     st,
		settings:  stg,
		providers: provs,
		files:     fs,
		dir:       dir,
		now:       time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC),
	}
	svc.now = func() time.Time { return env.now }
	return env
}

func (e *testEnv) addMailbox(t *testing.T, id, email, displayName string, kind domain.ProviderKind) *domain.Mailbox {
	t.Helper()
	mb := domain.Mailbox{ID: id, Name: id, Email: email, DisplayName: displayName, Provider: kind, State: domain.MailboxActive}
	e.store.addMailbox(mb)
	return &mb
}

func (e *testEnv) advance(d time.Duration) { e.now = e.now.Add(d) }

// Image fixtures -------------------------------------------------------------

func makePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		for y := 0; y < h; y++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 251), G: uint8(y % 251), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 200, G: 10, B: 10, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeGIF(t *testing.T) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, 2, 2), color.Palette{color.Black, color.White})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// 1x1 lossy WebP (VP8).
var tinyWebP = decodeB64("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEADsD+JaQAA3AAAAAA")

func decodeB64(s string) []byte {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func uploadBytes(t *testing.T, env *testEnv, mailboxID string, data []byte, filename, ct string, inline bool) *domain.Upload {
	t.Helper()
	u, err := env.svc.UploadFile(context.Background(), UploadInput{
		Reader:              bytes.NewReader(data),
		Filename:            filename,
		DeclaredContentType: ct,
		MailboxID:           mailboxID,
		Inline:              inline,
	})
	if err != nil {
		t.Fatalf("upload %s: %v", filename, err)
	}
	return u
}

func findFieldError(t *testing.T, err error, field string) *domain.FieldError {
	t.Helper()
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v, want *domain.ValidationError", err)
	}
	for i := range ve.Fields {
		if ve.Fields[i].Field == field {
			return &ve.Fields[i]
		}
	}
	return nil
}

func rawContainsHeader(raw string, name string) bool {
	head := raw
	if i := strings.Index(raw, "\r\n\r\n"); i >= 0 {
		head = raw[:i]
	}
	lines := strings.Split(head, "\r\n")
	for _, ln := range lines {
		if strings.HasPrefix(strings.ToLower(ln), strings.ToLower(name)+":") {
			return true
		}
	}
	return false
}
