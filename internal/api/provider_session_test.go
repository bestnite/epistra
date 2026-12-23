package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/reader"
)

type providerEventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *providerEventLog) add(event string) {
	l.mu.Lock()
	l.events = append(l.events, event)
	l.mu.Unlock()
}

func (l *providerEventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func (l *providerEventLog) reset() {
	l.mu.Lock()
	l.events = nil
	l.mu.Unlock()
}

type funcProviderFactory func(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error)

func (f funcProviderFactory) ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	return f(ctx, mb)
}

type sessionSearchProvider struct {
	domain.Provider
	events *providerEventLog
}

func (p *sessionSearchProvider) Kind() string { return "gmail" }

func (p *sessionSearchProvider) BeginSession(context.Context) (func(), error) {
	p.events.add("session-begin")
	return func() { p.events.add("session-release") }, nil
}

func (p *sessionSearchProvider) Capabilities(context.Context) (domain.CapabilitySet, error) {
	p.events.add("capabilities")
	return domain.CapabilitySet{Search: true, Flags: true}, nil
}

func (p *sessionSearchProvider) Search(context.Context, domain.SearchQuery) (domain.SearchPage, error) {
	p.events.add("search")
	return domain.SearchPage{Messages: []domain.MessageMeta{{
		ProviderID:  "p1",
		Subject:     "Hello",
		FromAddress: "alice@example.com",
		ReceivedAt:  time.Now().UTC().Add(-time.Minute),
	}}}, nil
}

func (p *sessionSearchProvider) Close() error {
	p.events.add("close")
	return nil
}

func TestProviderSearchUsesSessionBeforeCapabilities(t *testing.T) {
	e := newMailTestEnv(t)
	events := &providerEventLog{}
	provider := &sessionSearchProvider{events: events}
	factory := funcProviderFactory(func(context.Context, *domain.Mailbox) (domain.Provider, error) {
		return provider, nil
	})
	e.insertMailbox("mb_search", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})

	var srv Server
	out, err := srv.searchProvidersWithFactory(e.ctx, e.core, factory, &searchProvidersInput{
		Body: providerSearchBody{
			Mailboxes: []providerSearchMailbox{{MailboxID: "mb_search"}},
			Query:     providerSearchQuery{Text: "hello"},
		},
	})
	if err != nil {
		t.Fatalf("provider search: %v", err)
	}
	if len(out.Body.Results) != 1 || out.Body.Results[0].Status != "ok" {
		t.Fatalf("provider search results = %+v", out.Body.Results)
	}
	got := strings.Join(events.snapshot(), ",")
	want := "session-begin,capabilities,search,session-release,close"
	if got != want {
		t.Fatalf("provider search events = %q, want %q", got, want)
	}
}

type imapMutationState struct {
	mu              sync.Mutex
	activeMutates   int
	maxMutates      int
	sessionActive   bool
	factoryCalls    int
	sessionBegins   int
	sessionRelease  int
	sessionDeadline bool
	mutateDeadlines []time.Time
}

type imapMutationProvider struct {
	domain.Provider
	events *providerEventLog
	state  *imapMutationState
}

func (p *imapMutationProvider) Kind() string { return "imap" }

func (p *imapMutationProvider) BeginSession(ctx context.Context) (func(), error) {
	p.events.add("session-begin")
	p.state.mu.Lock()
	p.state.sessionActive = true
	p.state.sessionBegins++
	_, p.state.sessionDeadline = ctx.Deadline()
	p.state.mu.Unlock()
	return func() {
		p.events.add("session-release")
		p.state.mu.Lock()
		p.state.sessionActive = false
		p.state.sessionRelease++
		p.state.mu.Unlock()
	}, nil
}

func (p *imapMutationProvider) Capabilities(context.Context) (domain.CapabilitySet, error) {
	p.events.add("capabilities")
	return domain.CapabilitySet{Flags: true, Junk: true, Archive: true, Trash: true, Move: true}, nil
}

func (p *imapMutationProvider) Mutate(ctx context.Context, providerID string, m domain.Mutation) error {
	p.events.add("mutate:" + providerID)
	p.state.mu.Lock()
	if !p.state.sessionActive {
		p.state.mu.Unlock()
		return domain.Errorf(domain.ErrUnavailable, "mutation did not use the active session")
	}
	if deadline, ok := ctx.Deadline(); ok {
		p.state.mutateDeadlines = append(p.state.mutateDeadlines, deadline)
	}
	p.state.activeMutates++
	if p.state.activeMutates > p.state.maxMutates {
		p.state.maxMutates = p.state.activeMutates
	}
	p.state.mu.Unlock()
	time.Sleep(15 * time.Millisecond)
	p.state.mu.Lock()
	p.state.activeMutates--
	p.state.mu.Unlock()
	if providerID == "bad" {
		return domain.Errorf(domain.ErrUnavailable, "provider rejected mutation")
	}
	return nil
}

func (p *imapMutationProvider) Close() error {
	p.events.add("close")
	return nil
}

func TestMessagesMutateIMAPBatchReusesSessionAndPreservesOrder(t *testing.T) {
	e := newMailTestEnv(t)
	events := &providerEventLog{}
	state := &imapMutationState{}
	factory := funcProviderFactory(func(context.Context, *domain.Mailbox) (domain.Provider, error) {
		state.mu.Lock()
		state.factoryCalls++
		state.mu.Unlock()
		return &imapMutationProvider{events: events, state: state}, nil
	})
	e.insertMailbox("mb_imap", "imap", domain.MailboxActive, domain.ProviderConfig{
		IMAP:       &domain.IMAPConfig{Host: "imap.example.test", Port: 993, TLSMode: "tls", Username: "u"},
		SentPolicy: "provider",
	})
	received := time.Now().UTC().Add(-time.Hour)
	first := e.addMessage("mb_imap", "m1", "First", "Alice", "alice@example.com", "owner@example.com", nil, received, true, false)
	failing := e.addMessage("mb_imap", "bad", "Failing", "Bob", "bob@example.com", "owner@example.com", nil, received, true, false)
	last := e.addMessage("mb_imap", "m2", "Last", "Carol", "carol@example.com", "owner@example.com", nil, received, true, false)

	var srv Server
	out, err := srv.mutateMessagesWithFactory(e.ctx, e.core, factory, messagesMutateBody{
		IDs: []string{last, failing, first},
		Op:  "junk",
	})
	if err != nil {
		t.Fatalf("imap batch mutate: %v", err)
	}
	results := out.Body.Results
	if len(results) != 3 {
		t.Fatalf("imap batch results = %+v", results)
	}
	wantIDs := []string{last, failing, first}
	for i, row := range results {
		if row.ID != wantIDs[i] {
			t.Fatalf("imap result %d id = %s, want %s", i, row.ID, wantIDs[i])
		}
	}
	if !results[0].OK {
		t.Fatalf("imap first result = %+v", results[0])
	}
	if results[1].OK || results[1].Error != "unavailable" {
		t.Fatalf("imap failing result = %+v", results[1])
	}
	if !results[2].OK {
		t.Fatalf("imap last result = %+v", results[2])
	}
	for _, id := range []string{last, first} {
		if _, err := e.core.Store.Messages().GetMessage(e.ctx, id); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("junked message %s cache error = %v, want ErrNotFound", id, err)
		}
	}
	if _, err := e.core.Store.Messages().GetMessage(e.ctx, failing); err != nil {
		t.Fatalf("failed mutation must remain cached: %v", err)
	}
	state.mu.Lock()
	factoryCalls := state.factoryCalls
	begins := state.sessionBegins
	releases := state.sessionRelease
	maxMutates := state.maxMutates
	sessionDeadline := state.sessionDeadline
	deadlines := append([]time.Time(nil), state.mutateDeadlines...)
	state.mu.Unlock()
	if factoryCalls != 1 || begins != 1 || releases != 1 {
		t.Fatalf("imap provider lifecycle calls: factory=%d begin=%d release=%d, want 1 each", factoryCalls, begins, releases)
	}
	if sessionDeadline {
		t.Fatalf("imap batch session inherited a single-item deadline")
	}
	if len(deadlines) != 3 || !deadlines[0].Before(deadlines[1]) || !deadlines[1].Before(deadlines[2]) {
		t.Fatalf("imap per-item deadlines = %v, want three separate increasing deadlines", deadlines)
	}
	if maxMutates != 1 {
		t.Fatalf("imap mutations ran concurrently: max active = %d, want 1", maxMutates)
	}
	got := strings.Join(events.snapshot(), ",")
	want := strings.Join([]string{
		"session-begin", "capabilities",
		"mutate:m2", "mutate:bad", "mutate:m1",
		"session-release", "close",
	}, ",")
	if got != want {
		t.Fatalf("imap batch events = %q, want %q", got, want)
	}
}

type nonIMAPConcurrencyState struct {
	mu           sync.Mutex
	active       int
	maxActive    int
	factoryCalls int
	beginCalls   int
	closeCalls   int
	capCalls     int
}

type concurrentMutationProvider struct {
	domain.Provider
	state *nonIMAPConcurrencyState
}

func (p *concurrentMutationProvider) Kind() string { return "gmail" }

func (p *concurrentMutationProvider) BeginSession(context.Context) (func(), error) {
	p.state.mu.Lock()
	p.state.beginCalls++
	p.state.mu.Unlock()
	return func() {}, nil
}

func (p *concurrentMutationProvider) Capabilities(context.Context) (domain.CapabilitySet, error) {
	p.state.mu.Lock()
	p.state.capCalls++
	p.state.mu.Unlock()
	return domain.CapabilitySet{Flags: true}, nil
}

func (p *concurrentMutationProvider) Mutate(context.Context, string, domain.Mutation) error {
	p.state.mu.Lock()
	p.state.active++
	if p.state.active > p.state.maxActive {
		p.state.maxActive = p.state.active
	}
	p.state.mu.Unlock()
	time.Sleep(120 * time.Millisecond)
	p.state.mu.Lock()
	p.state.active--
	p.state.mu.Unlock()
	return nil
}

func (p *concurrentMutationProvider) Close() error {
	p.state.mu.Lock()
	p.state.closeCalls++
	p.state.mu.Unlock()
	return nil
}

func TestMessagesMutateNonIMAPStaysConcurrent(t *testing.T) {
	e := newMailTestEnv(t)
	state := &nonIMAPConcurrencyState{}
	factory := funcProviderFactory(func(context.Context, *domain.Mailbox) (domain.Provider, error) {
		state.mu.Lock()
		state.factoryCalls++
		state.mu.Unlock()
		return &concurrentMutationProvider{state: state}, nil
	})
	e.insertMailbox("mb_non_imap", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	received := time.Now().UTC().Add(-time.Hour)
	first := e.addMessage("mb_non_imap", "g1", "First", "Alice", "alice@example.com", "owner@example.com", nil, received, true, false)
	second := e.addMessage("mb_non_imap", "g2", "Second", "Bob", "bob@example.com", "owner@example.com", nil, received, true, false)

	var srv Server
	out, err := srv.mutateMessagesWithFactory(e.ctx, e.core, factory, messagesMutateBody{
		IDs: []string{first, second},
		Op:  "read",
	})
	if err != nil {
		t.Fatalf("non-imap batch mutate: %v", err)
	}
	for _, result := range out.Body.Results {
		if !result.OK {
			t.Fatalf("non-imap batch result = %+v", result)
		}
	}
	for _, id := range []string{first, second} {
		meta, err := e.core.Store.Messages().GetMessage(e.ctx, id)
		if err != nil || meta == nil || meta.Unread {
			t.Fatalf("message %s after read mutation = %+v err=%v", id, meta, err)
		}
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.maxActive < 2 {
		t.Fatalf("non-IMAP mutations were serialized: max active = %d, want >=2", state.maxActive)
	}
	if state.factoryCalls != 2 || state.beginCalls != 2 || state.capCalls != 2 || state.closeCalls != 2 {
		t.Fatalf("non-IMAP lifecycle calls: factory=%d begin=%d cap=%d close=%d, want 2 each",
			state.factoryCalls, state.beginCalls, state.capCalls, state.closeCalls)
	}
}

type staticTestProviders struct {
	provider domain.Provider
}

func (p *staticTestProviders) ForMailbox(context.Context, *domain.Mailbox) (domain.Provider, error) {
	return p.provider, nil
}

type emlTestProvider struct {
	domain.Provider
	events *providerEventLog
	raw    []byte
	caps   domain.CapabilitySet
}

func (p *emlTestProvider) Kind() string { return "gmail" }

func (p *emlTestProvider) BeginSession(context.Context) (func(), error) {
	p.events.add("session-begin")
	return func() { p.events.add("session-release") }, nil
}

func (p *emlTestProvider) Capabilities(context.Context) (domain.CapabilitySet, error) {
	p.events.add("capabilities")
	return p.caps, nil
}

func (p *emlTestProvider) FetchRaw(context.Context, string) ([]byte, error) {
	p.events.add("fetch-raw")
	return append([]byte(nil), p.raw...), nil
}

func (p *emlTestProvider) Close() error {
	p.events.add("close")
	return nil
}

type partialBodyEMLProvider struct {
	*emlTestProvider
	partialRaw []byte
}

func (p *partialBodyEMLProvider) FetchBody(context.Context, string) (domain.BodyContent, error) {
	p.events.add("fetch-body")
	return domain.BodyContent{Raw: append([]byte(nil), p.partialRaw...), Complete: false}, nil
}

func installTestReader(t *testing.T, e *mailTestEnv, provider domain.Provider) {
	t.Helper()
	svc := reader.NewService(reader.Config{
		Store:     e.core.Store,
		Settings:  e.core.Settings,
		Providers: &staticTestProviders{provider: provider},
	})
	e.core.Reader = svc
	e.core.Compose.SetContentCache(svc)
}

func TestMessageEMLCacheHitSkipsProvider(t *testing.T) {
	e := newMailTestEnv(t)
	events := &providerEventLog{}
	raw := "From: Sender <sender@example.com>\r\nTo: Owner <mb_eml@example.test>\r\nSubject: Cached EML\r\nContent-Type: text/plain; charset=utf-8\r\n\r\ncomplete body\r\n"
	provider := &emlTestProvider{
		events: events,
		raw:    []byte(raw),
		caps:   domain.CapabilitySet{RawDownload: true, Flags: true},
	}
	installTestReader(t, e, provider)
	e.insertMailbox("mb_eml", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	id := e.addMessage("mb_eml", "p1", "Cached EML", "Sender", "sender@example.com", "owner@example.com",
		nil, time.Now().UTC().Add(-time.Minute), false, false)

	status, _, body := e.do(http.MethodGet, "/api/messages/"+id, nil, true, false)
	mailTestWantStatus(t, "prime eml cache", status, http.StatusOK, body)
	if cached, ok, err := e.core.Reader.CachedEML(e.ctx, id); err != nil || !ok || string(cached) != raw {
		t.Fatalf("prime cache CachedEML: ok=%v err=%v raw=%q", ok, err, cached)
	}
	e.core.Factory = nil
	events.reset()

	for i := 0; i < 2; i++ {
		status, header, body := e.do(http.MethodGet, "/api/messages/"+id+"/eml", nil, true, false)
		mailTestWantStatus(t, "cached eml download", status, http.StatusOK, body)
		if string(body) != raw {
			t.Fatalf("cached eml download %d bytes = %q, want original", i, body)
		}
		if header.Get("Content-Disposition") != `attachment; filename="message.eml"` {
			t.Fatalf("cached eml content disposition = %q", header.Get("Content-Disposition"))
		}
	}
	if events := events.snapshot(); len(events) != 0 {
		t.Fatalf("cached eml download contacted provider: %v", events)
	}
}

func TestMessageEMLPartialAndMissFallBackToProvider(t *testing.T) {
	e := newMailTestEnv(t)
	events := &providerEventLog{}
	fullRaw := "From: Sender <sender@example.com>\r\nTo: Owner <mb_eml2@example.test>\r\nSubject: Full EML\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nfull body\r\n"
	partialRaw := "From: Sender <sender@example.com>\r\nTo: Owner <mb_eml2@example.test>\r\nSubject: Full EML\r\nContent-Type: text/plain; charset=utf-8\r\n\r\npartial body\r\n"
	partialProvider := &partialBodyEMLProvider{
		emlTestProvider: &emlTestProvider{
			events: events,
			raw:    []byte(fullRaw),
			caps:   domain.CapabilitySet{RawDownload: true, Flags: true},
		},
		partialRaw: []byte(partialRaw),
	}
	installTestReader(t, e, partialProvider)
	factory := funcProviderFactory(func(context.Context, *domain.Mailbox) (domain.Provider, error) {
		return partialProvider, nil
	})
	e.insertMailbox("mb_eml2", "gmail", domain.MailboxActive, domain.ProviderConfig{SentPolicy: "provider"})
	partialID := e.addMessage("mb_eml2", "partial", "Partial", "Sender", "sender@example.com", "owner@example.com",
		nil, time.Now().UTC().Add(-2*time.Minute), false, false)
	missID := e.addMessage("mb_eml2", "miss", "Miss", "Sender", "sender@example.com", "owner@example.com",
		nil, time.Now().UTC().Add(-time.Minute), false, false)

	status, _, body := e.do(http.MethodGet, "/api/messages/"+partialID, nil, true, false)
	mailTestWantStatus(t, "prime partial cache", status, http.StatusOK, body)
	if raw, ok, err := e.core.Reader.CachedEML(e.ctx, partialID); err != nil || ok || len(raw) != 0 {
		t.Fatalf("partial cache unexpectedly satisfied CachedEML: ok=%v len=%d err=%v", ok, len(raw), err)
	}
	wantEvents := "session-begin,capabilities,fetch-raw,session-release,close"

	for _, tc := range []struct {
		name string
		id   string
	}{
		{"partial cache fallback", partialID},
		{"cache miss", missID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events.reset()
			var srv Server
			body, err := srv.resolveMessageEML(e.ctx, e.core, factory, tc.id)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if string(body) != fullRaw {
				t.Fatalf("%s body = %q, want full original", tc.name, body)
			}
			if got := strings.Join(events.snapshot(), ","); got != wantEvents {
				t.Fatalf("%s provider events = %q, want %q", tc.name, got, wantEvents)
			}
		})
	}
}
