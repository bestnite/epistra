package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"mail/internal/domain"
	"mail/internal/settings"
)

type fakeStore struct {
	mu           sync.Mutex
	destinations map[string]*domain.Destination
	rules        []domain.Rule
	jobs         map[string]*domain.NotificationJob
	jobKey       map[string]string
	arrivals     map[string]*domain.ArrivalRecord
	links        map[string]*domain.NotifyLink
	actions      map[string]*domain.TelegramAction
	pollers      map[string]*domain.TelegramPollerState
	mailboxes    map[string]*domain.Mailbox
	messages     map[string]*domain.MessageMeta
	calls        map[string]int
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		destinations: map[string]*domain.Destination{},
		jobs:         map[string]*domain.NotificationJob{},
		jobKey:       map[string]string{},
		arrivals:     map[string]*domain.ArrivalRecord{},
		links:        map[string]*domain.NotifyLink{},
		actions:      map[string]*domain.TelegramAction{},
		pollers:      map[string]*domain.TelegramPollerState{},
		mailboxes:    map[string]*domain.Mailbox{},
		messages:     map[string]*domain.MessageMeta{},
		calls:        map[string]int{},
	}
}

func (s *fakeStore) bump(name string) {
	s.calls[name]++
}

func cloneDest(d *domain.Destination) *domain.Destination {
	if d == nil {
		return nil
	}
	c := *d
	return &c
}

func cloneJob(j *domain.NotificationJob) *domain.NotificationJob {
	if j == nil {
		return nil
	}
	c := *j
	c.AllowedFields = append([]string(nil), j.AllowedFields...)
	c.Payload = append(json.RawMessage(nil), j.Payload...)
	return &c
}

func cloneArrival(a *domain.ArrivalRecord) *domain.ArrivalRecord {
	if a == nil {
		return nil
	}
	c := *a
	c.DestinationIDs = append([]string(nil), a.DestinationIDs...)
	c.NotificationJobIDs = append([]string(nil), a.NotificationJobIDs...)
	return &c
}

func arrivalKey(mailboxID, providerID string) string { return mailboxID + "\x00" + providerID }

func (s *fakeStore) Destinations() domain.DestinationRepo       { return fakeDestRepo{s: s} }
func (s *fakeStore) Rules() domain.RuleRepo                     { return fakeRuleRepo{s: s} }
func (s *fakeStore) Jobs() domain.JobRepo                       { return fakeJobRepo{s: s} }
func (s *fakeStore) Arrivals() domain.ArrivalRepo               { return fakeArrivalRepo{s: s} }
func (s *fakeStore) Links() domain.LinkRepo                     { return fakeLinkRepo{s: s} }
func (s *fakeStore) TelegramActions() domain.TelegramActionRepo { return fakeTelegramActionRepo{s: s} }
func (s *fakeStore) TelegramPollers() domain.TelegramPollerRepo { return fakeTelegramPollerRepo{s: s} }
func (s *fakeStore) Mailboxes() domain.MailboxRepo              { return fakeMailboxRepo{s: s} }
func (s *fakeStore) Messages() domain.MessageRepo               { return fakeMsgRepo{s: s} }

type fakeMsgRepo struct {
	domain.MessageRepo
	s *fakeStore
}

func (r fakeMsgRepo) UpsertMessage(ctx context.Context, m *domain.MessageMeta) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	c := *m
	r.s.messages[m.ID] = &c
	return nil
}

type fakeDestRepo struct {
	domain.DestinationRepo
	s *fakeStore
}

func (r fakeDestRepo) ListDestinations(ctx context.Context) ([]domain.Destination, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.s.bump("dest.list")
	out := make([]domain.Destination, 0, len(r.s.destinations))
	for _, d := range r.s.destinations {
		out = append(out, *cloneDest(d))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r fakeDestRepo) GetDestination(ctx context.Context, id string) (*domain.Destination, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.s.bump("dest.get")
	d, ok := r.s.destinations[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return cloneDest(d), nil
}

func (r fakeDestRepo) UpdateDestination(ctx context.Context, d *domain.Destination) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if _, ok := r.s.destinations[d.ID]; !ok {
		return domain.ErrNotFound
	}
	r.s.destinations[d.ID] = cloneDest(d)
	return nil
}

func (r fakeDestRepo) UpdateDestinationIfUnchanged(ctx context.Context, d *domain.Destination, expected *domain.Destination) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	cur, ok := r.s.destinations[d.ID]
	if !ok {
		return domain.ErrNotFound
	}
	if expected == nil || cur.UpdatedAt != expected.UpdatedAt || cur.Fingerprint != expected.Fingerprint || cur.SecretCiphertext != expected.SecretCiphertext {
		return domain.ErrConflict
	}
	r.s.destinations[d.ID] = cloneDest(d)
	return nil
}

func (r fakeDestRepo) DeleteDestination(ctx context.Context, id string) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	delete(r.s.destinations, id)
	return nil
}

type fakeRuleRepo struct {
	domain.RuleRepo
	s *fakeStore
}

func (r fakeRuleRepo) ListRules(ctx context.Context) ([]domain.Rule, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return append([]domain.Rule(nil), r.s.rules...), nil
}

type fakeJobRepo struct {
	domain.JobRepo
	s *fakeStore
}

func (r fakeJobRepo) CreateJob(ctx context.Context, j *domain.NotificationJob) (bool, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	key := j.EventID + "\x00" + j.DestinationID
	if _, exists := r.s.jobKey[key]; exists {
		return false, nil
	}
	c := cloneJob(j)
	r.s.jobs[c.ID] = c
	r.s.jobKey[key] = c.ID
	return true, nil
}

func (r fakeJobRepo) GetJob(ctx context.Context, id string) (*domain.NotificationJob, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	j, ok := r.s.jobs[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return cloneJob(j), nil
}

func (r fakeJobRepo) UpdateJob(ctx context.Context, j *domain.NotificationJob) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if _, ok := r.s.jobs[j.ID]; !ok {
		return domain.ErrNotFound
	}
	r.s.jobs[j.ID] = cloneJob(j)
	return nil
}

func (r fakeJobRepo) ListDueJobs(ctx context.Context, now time.Time, limit int) ([]domain.NotificationJob, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	out := []domain.NotificationJob{}
	for _, j := range r.s.jobs {
		if j.Status != "pending" || j.NextAttemptAt.After(now) {
			continue
		}
		out = append(out, *cloneJob(j))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].NextAttemptAt.Equal(out[j].NextAttemptAt) {
			return out[i].NextAttemptAt.Before(out[j].NextAttemptAt)
		}
		return out[i].ID < out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r fakeJobRepo) ListJobs(ctx context.Context, q domain.JobQuery) ([]domain.NotificationJob, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	statuses := map[string]bool{}
	for _, st := range q.Statuses {
		statuses[st] = true
	}
	out := []domain.NotificationJob{}
	for _, j := range r.s.jobs {
		if q.MailboxID != "" && j.MailboxID != q.MailboxID {
			continue
		}
		if q.DestinationID != "" && j.DestinationID != q.DestinationID {
			continue
		}
		if len(statuses) > 0 && !statuses[j.Status] {
			continue
		}
		out = append(out, *cloneJob(j))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return out, nil
}

type fakeArrivalRepo struct {
	domain.ArrivalRepo
	s *fakeStore
}

func (r fakeArrivalRepo) ClaimArrival(ctx context.Context, rec *domain.ArrivalRecord) (bool, *domain.ArrivalRecord, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	key := arrivalKey(rec.MailboxID, rec.ProviderID)
	if existing, ok := r.s.arrivals[key]; ok {
		return false, cloneArrival(existing), nil
	}
	c := cloneArrival(rec)
	r.s.arrivals[key] = c
	return true, nil, nil
}

func (r fakeArrivalRepo) GetArrivalByProviderID(ctx context.Context, mailboxID, providerID string) (*domain.ArrivalRecord, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	a, ok := r.s.arrivals[arrivalKey(mailboxID, providerID)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return cloneArrival(a), nil
}

func (r fakeArrivalRepo) SetArrivalJobs(ctx context.Context, id string, destIDs, jobIDs []string) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	for _, a := range r.s.arrivals {
		if a.ID == id {
			a.DestinationIDs = append([]string(nil), destIDs...)
			a.NotificationJobIDs = append([]string(nil), jobIDs...)
			return nil
		}
	}
	return domain.ErrNotFound
}

type fakeLinkRepo struct {
	domain.LinkRepo
	s *fakeStore
}

func (r fakeLinkRepo) CreateLink(ctx context.Context, l *domain.NotifyLink) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.s.bump("link.create")
	if _, ok := r.s.links[l.TokenHash]; ok {
		return domain.ErrConflict
	}
	c := *l
	r.s.links[c.TokenHash] = &c
	return nil
}

func (r fakeLinkRepo) DeleteExpiredLinks(ctx context.Context, before time.Time) (int64, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	var n int64
	for hash, l := range r.s.links {
		if l.ExpiresAt.Before(before) {
			delete(r.s.links, hash)
			n++
		}
	}
	return n, nil
}

type fakeTelegramActionRepo struct {
	domain.TelegramActionRepo
	s *fakeStore
}

func (r fakeTelegramActionRepo) CreateTelegramAction(ctx context.Context, a *domain.TelegramAction) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if _, exists := r.s.actions[a.TokenHash]; exists {
		return domain.ErrConflict
	}
	c := *a
	r.s.actions[c.TokenHash] = &c
	return nil
}

func (r fakeTelegramActionRepo) GetTelegramAction(ctx context.Context, tokenHash string) (*domain.TelegramAction, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	a, ok := r.s.actions[tokenHash]
	if !ok {
		return nil, domain.ErrNotFound
	}
	c := *a
	return &c, nil
}

func (r fakeTelegramActionRepo) DeleteExpiredTelegramActions(ctx context.Context, before time.Time) (int64, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	var n int64
	for hash, a := range r.s.actions {
		if !a.ExpiresAt.After(before) {
			delete(r.s.actions, hash)
			n++
		}
	}
	return n, nil
}

func (r fakeTelegramActionRepo) DeleteTelegramActionsByMailbox(ctx context.Context, mailboxID string) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	for hash, a := range r.s.actions {
		if a.MailboxID == mailboxID {
			delete(r.s.actions, hash)
		}
	}
	return nil
}

func (r fakeTelegramActionRepo) DeleteTelegramActionsByDestination(ctx context.Context, destinationID string) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	for hash, a := range r.s.actions {
		if a.DestinationID == destinationID {
			delete(r.s.actions, hash)
		}
	}
	return nil
}

type fakeTelegramPollerRepo struct {
	domain.TelegramPollerRepo
	s *fakeStore
}

func (r fakeTelegramPollerRepo) GetTelegramPoller(ctx context.Context, tokenHash string) (*domain.TelegramPollerState, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	st, ok := r.s.pollers[tokenHash]
	if !ok {
		return nil, domain.ErrNotFound
	}
	c := *st
	c.Chats = append([]domain.TelegramPollerChat(nil), st.Chats...)
	return &c, nil
}

func (r fakeTelegramPollerRepo) SaveTelegramPoller(ctx context.Context, state *domain.TelegramPollerState) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	c := *state
	c.Chats = append([]domain.TelegramPollerChat(nil), state.Chats...)
	r.s.pollers[state.TokenHash] = &c
	return nil
}

func (r fakeTelegramPollerRepo) DeleteTelegramPoller(ctx context.Context, tokenHash string) error {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	delete(r.s.pollers, tokenHash)
	return nil
}

type fakeMailboxRepo struct {
	domain.MailboxRepo
	s *fakeStore
}

func (r fakeMailboxRepo) GetMailbox(ctx context.Context, id string) (*domain.Mailbox, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	mb, ok := r.s.mailboxes[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	c := *mb
	return &c, nil
}

func (r fakeMailboxRepo) ListMailboxes(ctx context.Context) ([]domain.Mailbox, error) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	out := make([]domain.Mailbox, 0, len(r.s.mailboxes))
	for _, mb := range r.s.mailboxes {
		out = append(out, *mb)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

type fakeSettings struct {
	mu       sync.Mutex
	defaults map[string]any
	global   map[string]any
	mailbox  map[string]map[string]any
}

func newTestSettings() *fakeSettings {
	f := &fakeSettings{
		defaults: map[string]any{
			settings.KeyNotifyEnabled:           false,
			settings.KeyNotifyUnreadOnly:        true,
			settings.KeyNotifyFallback:          []string{},
			settings.KeyNotifyCatchUp:           24,
			settings.KeyNotifyMailboxAuthAlerts: true,
			settings.KeyRequestTimeout:          20,
			settings.KeyRetryBudget:             3,
			settings.KeyScanOverlap:             5,
			settings.KeyReconcileEvery:          60,
			settings.KeyMaxConcurrent:           4,
			settings.KeyMaxPerHost:              2,
			settings.KeySyncInterval:            5,
			settings.KeyLanguage:                "en",
		},
		global:  map[string]any{},
		mailbox: map[string]map[string]any{},
	}
	return f
}

func (f *fakeSettings) setGlobal(key string, v any) {
	f.mu.Lock()
	f.global[key] = v
	f.mu.Unlock()
}

func (f *fakeSettings) setMailbox(mailboxID, key string, v any) {
	f.mu.Lock()
	if f.mailbox[mailboxID] == nil {
		f.mailbox[mailboxID] = map[string]any{}
	}
	f.mailbox[mailboxID][key] = v
	f.mu.Unlock()
}

func (f *fakeSettings) raw(mailboxID, key string) (any, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if mailboxID != "" {
		if m, ok := f.mailbox[mailboxID]; ok {
			if v, ok := m[key]; ok {
				return v, true
			}
		}
	}
	if v, ok := f.global[key]; ok {
		return v, true
	}
	v, ok := f.defaults[key]
	return v, ok
}

func (f *fakeSettings) Int(ctx context.Context, mailboxID, key string) (int, error) {
	v, ok := f.raw(mailboxID, key)
	if !ok {
		return 0, errors.New("missing setting " + key)
	}
	n, ok := v.(int)
	if !ok {
		return 0, errors.New("wrong setting type " + key)
	}
	return n, nil
}

func (f *fakeSettings) Bool(ctx context.Context, mailboxID, key string) (bool, error) {
	v, ok := f.raw(mailboxID, key)
	if !ok {
		return false, errors.New("missing setting " + key)
	}
	b, ok := v.(bool)
	if !ok {
		return false, errors.New("wrong setting type " + key)
	}
	return b, nil
}

func (f *fakeSettings) String(ctx context.Context, mailboxID, key string) (string, error) {
	v, ok := f.raw(mailboxID, key)
	if !ok {
		return "", errors.New("missing setting " + key)
	}
	s, ok := v.(string)
	if !ok {
		return "", errors.New("wrong setting type " + key)
	}
	return s, nil
}

func (f *fakeSettings) Strings(ctx context.Context, mailboxID, key string) ([]string, error) {
	v, ok := f.raw(mailboxID, key)
	if !ok {
		return nil, errors.New("missing setting " + key)
	}
	s, ok := v.([]string)
	if !ok {
		return nil, errors.New("wrong setting type " + key)
	}
	return append([]string(nil), s...), nil
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{t: t} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type capturedRequest struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   []byte
}

type httpFixture struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []capturedRequest
	respond  func(index int, req capturedRequest) (status int, headers map[string]string, body string)
}

func newHTTPFixture(t *testing.T, respond func(index int, req capturedRequest) (int, map[string]string, string)) *httpFixture {
	t.Helper()
	f := &httpFixture{respond: respond}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		req := capturedRequest{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Header: r.Header.Clone(), Body: body}
		f.mu.Lock()
		idx := len(f.requests)
		f.requests = append(f.requests, req)
		respond := f.respond
		f.mu.Unlock()
		status, headers, respBody := 200, map[string]string{}, `{"id":"ok"}`
		if respond != nil {
			status, headers, respBody = respond(idx, req)
		}
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, respBody)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *httpFixture) Requests() []capturedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]capturedRequest(nil), f.requests...)
}

func (f *httpFixture) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

type testEnv struct {
	t        *testing.T
	store    *fakeStore
	settings *fakeSettings
	clock    *fakeClock
	secrets  map[string]string
	engine   *Engine
	client   func(service string, timeout time.Duration) *http.Client
	paused   bool
	baseURL  string
}

func newTestEnv(t *testing.T, clientFor func(service string, timeout time.Duration) *http.Client) *testEnv {
	t.Helper()
	env := &testEnv{
		t:        t,
		store:    newFakeStore(),
		settings: newTestSettings(),
		clock:    newFakeClock(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)),
		secrets:  map[string]string{},
		baseURL:  "https://mail.example.test",
	}
	if clientFor == nil {
		clientFor = func(service string, timeout time.Duration) *http.Client { return http.DefaultClient }
	}
	env.client = clientFor
	vapidPrivate, vapidPublic, keyErr := webpush.GenerateVAPIDKeys()
	if keyErr != nil {
		t.Fatalf("GenerateVAPIDKeys: %v", keyErr)
	}
	eng, err := New(Options{
		Store:    env.store,
		Settings: env.settings,
		DecryptSecret: func(ciphertext string) (string, error) {
			v, ok := env.secrets[ciphertext]
			if !ok {
				return "", errors.New("no secret")
			}
			return v, nil
		},
		ClientFor:        func(service string, timeout time.Duration) *http.Client { return env.client(service, timeout) },
		ValidateEndpoint: func(ctx context.Context, service, endpoint string) error { return nil },
		Clock:            env.clock.Now,
		Jitter:           func(d time.Duration) time.Duration { return d },
		PublicBaseURL:    func() string { return env.baseURL },
		VAPIDKeys:        func(context.Context) (string, string, error) { return vapidPrivate, vapidPublic, nil },
		Paused:           func() bool { return env.paused },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	env.engine = eng
	return env
}

func (e *testEnv) addMailbox(id string) *domain.Mailbox {
	mb := &domain.Mailbox{ID: id, Name: "Personal", Provider: domain.ProviderGmail, Email: "owner@example.test", State: domain.MailboxActive}
	e.store.mailboxes[id] = mb
	return mb
}

func (e *testEnv) addDestination(d *domain.Destination) *domain.Destination {
	if d.ID == "" {
		d.ID = domain.NewID("dst")
	}
	if d.Name == "" {
		d.Name = d.Kind + " " + d.ID
	}
	if d.PrivacyMax == "" {
		d.PrivacyMax = PrivacySubject
	}
	d.Fingerprint = Fingerprint(d)
	e.store.destinations[d.ID] = cloneDest(d)
	return d
}

func (e *testEnv) addRule(r domain.Rule) domain.Rule {
	if r.ID == "" {
		r.ID = domain.NewID("rule")
	}
	e.store.rules = append(e.store.rules, r)
	return r
}

func (e *testEnv) addSecret(d *domain.Destination, secret domain.DestinationSecret) {
	if d.SecretCiphertext == "" {
		d.SecretCiphertext = "cipher:" + d.ID
	}
	raw, _ := json.Marshal(secret)
	e.secrets[d.SecretCiphertext] = string(raw)
	e.store.destinations[d.ID] = cloneDest(d)
}

func (e *testEnv) message(providerID, from, subject string, received time.Time) *domain.MessageMeta {
	return &domain.MessageMeta{
		MailboxID:   "mb",
		ProviderID:  providerID,
		Subject:     subject,
		FromAddress: from,
		ReceivedAt:  received,
		Unread:      true,
	}
}

func (e *testEnv) process(mb *domain.Mailbox, msg *domain.MessageMeta, opts ArrivalOptions) *domain.ArrivalRecord {
	e.t.Helper()
	rec, err := e.engine.ProcessArrival(context.Background(), e.store, mb, msg, opts)
	if err != nil {
		e.t.Fatalf("ProcessArrival: %v", err)
	}
	return rec
}

func (e *testEnv) jobs() []domain.NotificationJob {
	e.t.Helper()
	jobs, err := e.store.Jobs().ListJobs(context.Background(), domain.JobQuery{})
	if err != nil {
		e.t.Fatalf("ListJobs: %v", err)
	}
	return jobs
}

func (e *testEnv) arrival(mailboxID, providerID string) *domain.ArrivalRecord {
	e.t.Helper()
	rec, err := e.store.Arrivals().GetArrivalByProviderID(context.Background(), mailboxID, providerID)
	if err != nil {
		e.t.Fatalf("GetArrival: %v", err)
	}
	return rec
}

func decodeJSONBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("invalid JSON body %q: %v", body, err)
	}
	return m
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func nonceRequestPath(req capturedRequest) string {
	if req.Query == "" {
		return req.Path
	}
	return req.Path + "?" + req.Query
}

var _ = strings.Contains
