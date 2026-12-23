package compose

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

type headerStore struct {
	*fakeStore
	mu        sync.Mutex
	headers   map[string][]byte
	truncated map[string]bool
	err       error
	calls     int
}

func (s *headerStore) GetMessageHeaders(ctx context.Context, messageID string) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return nil, false, s.err
	}
	raw, ok := s.headers[messageID]
	if !ok {
		return nil, false, domain.ErrNotFound
	}
	return append([]byte(nil), raw...), s.truncated[messageID], nil
}

type fakeForwardCache struct {
	*fakeContentCache
	forwardRaw   []byte
	forwardOK    bool
	forwardErr   error
	forwardCalls int
}

func (c *fakeForwardCache) CachedForward(ctx context.Context, messageID string) ([]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forwardCalls++
	if c.forwardErr != nil {
		return nil, false, c.forwardErr
	}
	if !c.forwardOK {
		return nil, false, nil
	}
	return append([]byte(nil), c.forwardRaw...), true, nil
}

func newHeaderTestEnv(t *testing.T, p *fakeProvider) (*testEnv, *headerStore, *fakeContentCache) {
	t.Helper()
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	env.providers.set("mb1", p)
	hs := &headerStore{
		fakeStore: env.store,
		headers:   make(map[string][]byte),
		truncated: make(map[string]bool),
	}
	env.svc = NewService(hs, env.settings, env.providers, env.files)
	env.svc.now = func() time.Time { return env.now }
	cache := &fakeContentCache{ok: false}
	env.svc.SetContentCache(cache)
	return env, hs, cache
}

const localHeaderFixture = "From: Alice <alice@example.com>\r\n" +
	"Reply-To: Support <support@example.org>, alt@example.org\r\n" +
	"To: Me <me@example.org>, Bob <bob@example.com>\r\n" +
	"Cc: Carol <carol@example.com>, me@example.org\r\n" +
	"Subject: Local header only\r\n" +
	"Message-ID: <orig@example.com>\r\n" +
	"References: <root@example.com>\r\n" +
	"Date: Mon, 02 Mar 2026 09:00:00 +0000\r\n"

func TestQuoteDisabledReplyReadsOnlyLocalHeaders(t *testing.T) {
	p := &fakeProvider{raw: map[string][]byte{}}
	env, hs, cache := newHeaderTestEnv(t, p)
	env.settings.setGlobal(t, settings.KeyQuoteReplies, false)
	mid := domain.MessageID("mb1", "p1")
	hs.headers[mid] = []byte(localHeaderFixture)

	d, err := env.svc.CreateFromMessage(context.Background(), "", mid, ActionReply, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if hs.calls != 1 {
		t.Fatalf("header store calls = %d, want 1", hs.calls)
	}
	if len(d.To) != 2 || d.To[0].Email != "support@example.org" || d.To[1].Email != "alt@example.org" {
		t.Fatalf("reply To should come from Reply-To: %+v", d.To)
	}
	if len(d.Cc) != 0 || len(d.Bcc) != 0 {
		t.Fatalf("reply must not add Cc/Bcc: cc=%+v bcc=%+v", d.Cc, d.Bcc)
	}
	if d.Subject != "Re: Local header only" {
		t.Fatalf("subject = %q", d.Subject)
	}
	if d.InReplyTo != "<orig@example.com>" {
		t.Fatalf("InReplyTo = %q", d.InReplyTo)
	}
	if d.References != "<root@example.com> <orig@example.com>" {
		t.Fatalf("References = %q", d.References)
	}
	if d.QuoteHTML != "" || d.QuoteText != "" {
		t.Fatalf("quote should be omitted: html=%q text=%q", d.QuoteHTML, d.QuoteText)
	}
	if p.fetchRawCalls != 0 || p.fetchBodyCalls != 0 || cache.calls != 0 {
		t.Fatalf("unexpected fetch on local headers: raw=%d body=%d cache=%d", p.fetchRawCalls, p.fetchBodyCalls, cache.calls)
	}
}

func TestQuoteDisabledReplyAllReadsLocalHeaders(t *testing.T) {
	p := &fakeProvider{raw: map[string][]byte{}}
	env, hs, cache := newHeaderTestEnv(t, p)
	env.settings.setGlobal(t, settings.KeyQuoteReplies, false)
	mid := domain.MessageID("mb1", "p1")
	// Stored headers may already include the terminating blank line.
	hs.headers[mid] = []byte(localHeaderFixture + "\r\n")

	d, err := env.svc.CreateFromMessage(context.Background(), "", mid, ActionReplyAll, ModePlain)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.To) != 2 || d.To[0].Email != "support@example.org" || d.To[1].Email != "alt@example.org" {
		t.Fatalf("reply-all To = %+v", d.To)
	}
	if len(d.Cc) != 2 || d.Cc[0].Email != "bob@example.com" || d.Cc[1].Email != "carol@example.com" {
		t.Fatalf("reply-all Cc = %+v", d.Cc)
	}
	if len(d.Bcc) != 0 {
		t.Fatalf("reply-all Bcc = %+v", d.Bcc)
	}
	if d.BodyHTML != "" || d.BodyText != "" {
		t.Fatalf("quote disabled body should be empty: html=%q text=%q", d.BodyHTML, d.BodyText)
	}
	if p.fetchRawCalls != 0 || p.fetchBodyCalls != 0 || cache.calls != 0 {
		t.Fatalf("unexpected fetch on local headers: raw=%d body=%d cache=%d", p.fetchRawCalls, p.fetchBodyCalls, cache.calls)
	}
}

func TestQuoteDisabledReplyFallsBackWhenLocalHeadersTruncated(t *testing.T) {
	p := &fakeProvider{raw: map[string][]byte{"p1": basicAltMessage()}}
	env, hs, _ := newHeaderTestEnv(t, p)
	env.settings.setGlobal(t, settings.KeyQuoteReplies, false)
	mid := domain.MessageID("mb1", "p1")
	hs.headers[mid] = []byte("From: Wrong <wrong@example.com>\r\nReply-To: wrong@example.org\r\nSubject: Wrong\r\nMessage-ID: <wrong@example.com>\r\n")
	hs.truncated[mid] = true

	d, err := env.svc.CreateFromMessage(context.Background(), "", mid, ActionReply, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if d.Subject != "Re: Hello" {
		t.Fatalf("subject = %q, want provider original", d.Subject)
	}
	if len(d.To) != 1 || d.To[0].Email != "support@example.org" {
		t.Fatalf("To = %+v, want provider Reply-To", d.To)
	}
	if p.fetchRawCalls+p.fetchBodyCalls == 0 {
		t.Fatal("truncated local headers must fall back to the provider")
	}
}

func TestQuoteDisabledReplyFallsBackWhenLocalHeadersInsufficient(t *testing.T) {
	cases := []struct {
		name    string
		headers []byte
		err     error
	}{
		{
			name:    "missing originator",
			headers: []byte("Message-ID: <graph@example.com>\r\nReferences: <old@example.com>\r\nList-ID: <list.example.com>\r\n"),
		},
		{
			name:    "missing subject and thread headers",
			headers: []byte("From: wrong@example.org\r\n"),
		},
		{
			name:    "unparseable reply address",
			headers: []byte("From: wrong@example.org\r\nReply-To: <broken\r\nSubject: Wrong\r\nMessage-ID: <wrong@example.org>\r\n"),
		},
		{
			name: "store error",
			err:  errors.New("header store unavailable"),
		},
		{
			name:    "unparseable block",
			headers: []byte("not a header block\r\n"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &fakeProvider{raw: map[string][]byte{"p1": basicAltMessage()}}
			env, hs, _ := newHeaderTestEnv(t, p)
			env.settings.setGlobal(t, settings.KeyQuoteReplies, false)
			mid := domain.MessageID("mb1", "p1")
			hs.headers[mid] = tc.headers
			hs.err = tc.err

			d, err := env.svc.CreateFromMessage(context.Background(), "", mid, ActionReply, ModeRich)
			if err != nil {
				t.Fatal(err)
			}
			if d.Subject != "Re: Hello" {
				t.Fatalf("subject = %q, want provider original", d.Subject)
			}
			if len(d.To) != 1 || d.To[0].Email != "support@example.org" {
				t.Fatalf("To = %+v, want provider Reply-To", d.To)
			}
			if p.fetchRawCalls+p.fetchBodyCalls == 0 {
				t.Fatal("insufficient local headers must fall back to the provider")
			}
		})
	}
}

func TestCreateFromMessageForwardUsesCachedForward(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	p := &fakeProvider{raw: map[string][]byte{}}
	env.providers.set("mb1", p)
	cached := buildRawMessage("Cached report", "Alice <alice@example.com>", "me@example.org", "", "", "<fwd@example.com>", "",
		"Mon, 02 Mar 2026 09:00:00 +0000", textEntity("text/plain", "forward-safe body"))
	cache := &fakeForwardCache{
		fakeContentCache: &fakeContentCache{raw: []byte("must not be used"), ok: true},
		forwardRaw:       cached,
		forwardOK:        true,
	}
	env.svc.SetContentCache(cache)

	d, err := env.svc.CreateFromMessage(context.Background(), "", domain.MessageID("mb1", "p1"), ActionForward, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if d.Subject != "Fwd: Cached report" {
		t.Fatalf("subject = %q", d.Subject)
	}
	if cache.forwardCalls != 1 || cache.calls != 0 {
		t.Fatalf("cache calls forward=%d raw=%d, want forward only", cache.forwardCalls, cache.calls)
	}
	if p.fetchRawCalls != 0 || p.fetchBodyCalls != 0 {
		t.Fatalf("provider calls raw=%d body=%d, want none", p.fetchRawCalls, p.fetchBodyCalls)
	}
}

func TestCreateFromMessageForwardFetchesRawWhenCachedForwardMisses(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	cached := buildRawMessage("Unsafe partial", "Alice <alice@example.com>", "me@example.org", "", "", "<fwd@example.com>", "",
		"Mon, 02 Mar 2026 09:00:00 +0000", textEntity("text/plain", "partial body"))
	full := buildRawMessage("Report", "Alice <alice@example.com>", "me@example.org", "", "", "<fwd2@example.com>", "",
		"Mon, 02 Mar 2026 09:00:00 +0000", textEntity("text/plain", "full body"))
	p := &fakeProvider{raw: map[string][]byte{"p1": full}}
	env.providers.set("mb1", p)
	cache := &fakeForwardCache{
		fakeContentCache: &fakeContentCache{raw: cached, partial: true, ok: true},
		forwardOK:        false,
	}
	env.svc.SetContentCache(cache)

	d, err := env.svc.CreateFromMessage(context.Background(), "", domain.MessageID("mb1", "p1"), ActionForward, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if d.Subject != "Fwd: Report" {
		t.Fatalf("subject = %q, want provider original", d.Subject)
	}
	if cache.forwardCalls != 1 || cache.calls != 0 {
		t.Fatalf("cache calls forward=%d raw=%d, want forward only", cache.forwardCalls, cache.calls)
	}
	if p.fetchRawCalls != 1 || p.fetchBodyCalls != 0 {
		t.Fatalf("provider calls raw=%d body=%d, want raw fetch", p.fetchRawCalls, p.fetchBodyCalls)
	}
}

func TestCreateFromMessageReplyStillUsesCachedRawWithForwardCache(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	p := &fakeProvider{raw: map[string][]byte{}}
	env.providers.set("mb1", p)
	cache := &fakeForwardCache{
		fakeContentCache: &fakeContentCache{raw: basicAltMessage(), partial: true, ok: true},
		forwardOK:        true,
		forwardRaw:       []byte("must not be used"),
	}
	env.svc.SetContentCache(cache)

	d, err := env.svc.CreateFromMessage(context.Background(), "", domain.MessageID("mb1", "p1"), ActionReply, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if d.Subject != "Re: Hello" {
		t.Fatalf("subject = %q", d.Subject)
	}
	if cache.calls != 1 || cache.forwardCalls != 0 {
		t.Fatalf("cache calls raw=%d forward=%d, want raw only", cache.calls, cache.forwardCalls)
	}
	if p.fetchRawCalls != 0 || p.fetchBodyCalls != 0 {
		t.Fatalf("provider calls raw=%d body=%d, want none", p.fetchRawCalls, p.fetchBodyCalls)
	}
}

func TestQuotedReplyDoesNotUseHeaderOnlyPath(t *testing.T) {
	p := &fakeProvider{raw: map[string][]byte{}}
	env, hs, cache := newHeaderTestEnv(t, p)
	mid := domain.MessageID("mb1", "p1")
	hs.headers[mid] = []byte(localHeaderFixture)
	cache.raw = basicAltMessage()
	cache.ok = true

	d, err := env.svc.CreateFromMessage(context.Background(), "", mid, ActionReply, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if cache.calls != 1 {
		t.Fatalf("cache calls = %d, want 1 for quoted reply", cache.calls)
	}
	if d.Subject != "Re: Hello" || d.QuoteHTML == "" {
		t.Fatalf("quoted reply did not use fetched body: subject=%q quote=%q", d.Subject, d.QuoteHTML)
	}
}
