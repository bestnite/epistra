package compose

import (
	"context"
	"strings"
	"sync"
	"testing"

	"mail/internal/domain"
)

type fakeContentCache struct {
	mu        sync.Mutex
	raw       []byte
	partial   bool
	ok        bool
	err       error
	calls     int
	messageID string
}

func (c *fakeContentCache) CachedRaw(ctx context.Context, messageID string) ([]byte, bool, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.messageID = messageID
	if c.err != nil {
		return nil, false, false, c.err
	}
	if !c.ok {
		return nil, false, false, nil
	}
	return append([]byte(nil), c.raw...), c.partial, true, nil
}

func TestCreateFromMessageReplyUsesCachedBodyWithoutProviderFetch(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	p := &fakeProvider{raw: map[string][]byte{}}
	env.providers.set("mb1", p)
	cache := &fakeContentCache{raw: basicAltMessage(), partial: true, ok: true}
	env.svc.SetContentCache(cache)

	d, err := env.svc.CreateFromMessage(context.Background(), "", domain.MessageID("mb1", "p1"), ActionReply, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if d.Subject != "Re: Hello" || !strings.Contains(d.BodyHTML, "<strong>html</strong>") {
		t.Fatalf("cached reply draft = %+v", d)
	}
	if cache.calls != 1 || cache.messageID != domain.MessageID("mb1", "p1") {
		t.Fatalf("cache calls = %d id=%q, want one lookup", cache.calls, cache.messageID)
	}
	if p.fetchRawCalls != 0 || p.fetchBodyCalls != 0 {
		t.Fatalf("provider calls raw=%d body=%d, want none on cache hit", p.fetchRawCalls, p.fetchBodyCalls)
	}
}

func TestCreateFromMessageReplyFallsBackToBodyFetch(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	p := &fakeProvider{
		raw: map[string][]byte{},
		body: map[string]domain.BodyContent{
			"p1": {
				Raw:      basicAltMessage(),
				Complete: false,
				Attachments: []domain.AttachmentInfo{{
					Ref: "att_big", Filename: "big.pdf", ContentType: "application/pdf", Size: 4096,
				}},
			},
		},
	}
	env.providers.set("mb1", p)
	env.svc.SetContentCache(&fakeContentCache{ok: false})

	d, err := env.svc.CreateFromMessage(context.Background(), "", domain.MessageID("mb1", "p1"), ActionReply, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if d.Subject != "Re: Hello" || !strings.Contains(d.BodyHTML, "<blockquote>") {
		t.Fatalf("body-fetch reply draft = %+v", d)
	}
	if p.fetchBodyCalls != 1 || p.fetchRawCalls != 0 {
		t.Fatalf("provider calls raw=%d body=%d, want body fetch only", p.fetchRawCalls, p.fetchBodyCalls)
	}
}

func TestCreateFromMessageForwardBypassesPartialCache(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	raw := buildRawMessage("Report", "Alice <alice@example.com>", "me@example.org", "", "", "<fwd2@example.com>", "",
		"Mon, 02 Mar 2026 09:00:00 +0000", multipartEntity("mixed", "mix2",
			textEntity("text/plain", "forwarded body"),
			attachmentEntity("application/pdf", "report.pdf", []byte("%PDF-1.4 report")),
		))
	p := &fakeProvider{raw: map[string][]byte{"p1": raw}}
	env.providers.set("mb1", p)
	cached := buildRawMessage("Wrong", "Bob <bob@example.com>", "me@example.org", "", "", "<cached@example.com>", "",
		"Mon, 02 Mar 2026 08:00:00 +0000", textEntity("text/plain", "cached body only"))
	env.svc.SetContentCache(&fakeContentCache{raw: cached, partial: true, ok: true})

	d, err := env.svc.CreateFromMessage(context.Background(), "", domain.MessageID("mb1", "p1"), ActionForward, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if d.Subject != "Fwd: Report" {
		t.Fatalf("forward subject = %q, want provider original", d.Subject)
	}
	if len(d.AttachmentIDs) != 1 {
		t.Fatalf("forward AttachmentIDs = %+v, want forwarded attachment", d.AttachmentIDs)
	}
	if p.fetchRawCalls != 1 || p.fetchBodyCalls != 0 {
		t.Fatalf("provider calls raw=%d body=%d, want full raw fetch", p.fetchRawCalls, p.fetchBodyCalls)
	}
}

func TestCreateFromMessageForwardUsesCompleteCache(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	raw := buildRawMessage("Report", "Alice <alice@example.com>", "me@example.org", "", "", "<fwd3@example.com>", "",
		"Mon, 02 Mar 2026 09:00:00 +0000", textEntity("text/plain", "forwarded body"))
	p := &fakeProvider{raw: map[string][]byte{}}
	env.providers.set("mb1", p)
	env.svc.SetContentCache(&fakeContentCache{raw: raw, partial: false, ok: true})

	d, err := env.svc.CreateFromMessage(context.Background(), "", domain.MessageID("mb1", "p1"), ActionForward, ModeRich)
	if err != nil {
		t.Fatal(err)
	}
	if d.Subject != "Fwd: Report" {
		t.Fatalf("forward subject = %q", d.Subject)
	}
	if p.fetchRawCalls != 0 || p.fetchBodyCalls != 0 {
		t.Fatalf("provider calls raw=%d body=%d, want none on complete cache hit", p.fetchRawCalls, p.fetchBodyCalls)
	}
}
