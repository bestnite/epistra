package reader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"mail/internal/domain"
)

const originalUnsubBoundary = "orig-boundary-123"

func multipartUnsubscribeRaw() []byte {
	headers := "List-Unsubscribe: <" + oneClickURL + ">\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n" +
		"Content-Type: multipart/mixed; boundary=\"" + originalUnsubBoundary + "\"\r\n"
	body := "--" + originalUnsubBoundary + "\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		"<p>Newsletter body</p>\r\n" +
		"--" + originalUnsubBoundary + "\r\n" +
		"Content-Type: application/octet-stream; name=\"data.bin\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		"AAECAwQ=\r\n" +
		"--" + originalUnsubBoundary + "--\r\n"
	return rawMessage(headers, body)
}

// countingRawProvider counts FetchRaw and FetchBody calls. FetchBody rebuilds
// the multipart with a fresh boundary on every call, as a provider that
// reconstructs reduced MIME bodies does.
type countingRawProvider struct {
	*fakeProvider
	cmu       sync.Mutex
	rawCalls  int
	bodyCalls int
}

func (p *countingRawProvider) FetchRaw(ctx context.Context, providerID string) ([]byte, error) {
	p.cmu.Lock()
	p.rawCalls++
	p.cmu.Unlock()
	return p.fakeProvider.FetchRaw(ctx, providerID)
}

func (p *countingRawProvider) FetchBody(ctx context.Context, providerID string) (domain.BodyContent, error) {
	p.cmu.Lock()
	p.bodyCalls++
	n := p.bodyCalls
	p.cmu.Unlock()
	p.fakeProvider.mu.Lock()
	raw := append([]byte(nil), p.fakeProvider.raw...)
	p.fakeProvider.mu.Unlock()
	rebuilt := bytes.ReplaceAll(raw, []byte(originalUnsubBoundary), []byte(fmt.Sprintf("rebuilt-%d", n)))
	return domain.BodyContent{Raw: rebuilt, Complete: false}, nil
}

func (p *countingRawProvider) counts() (raw, body int) {
	p.cmu.Lock()
	defer p.cmu.Unlock()
	return p.rawCalls, p.bodyCalls
}

type providerRegistry struct{ prov domain.Provider }

func (r providerRegistry) ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error) {
	return r.prov, nil
}

func newUnsubscribeFetchEnv(t *testing.T, raw []byte) (*testEnv, *countingRawProvider) {
	t.Helper()
	e := newTestEnv(t, raw, baseCaps())
	cp := &countingRawProvider{fakeProvider: e.provider}
	e.svc.cfg.Providers = providerRegistry{prov: cp}
	return e, cp
}

// One-click prepare and confirm each read the original MIME once and never the
// rebuilt body endpoint.
func TestUnsubscribeOriginalFetchCounts(t *testing.T) {
	e, cp := newUnsubscribeFetchEnv(t, multipartUnsubscribeRaw())

	res, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare one_click: %v", err)
	}
	if raw, body := cp.counts(); raw != 1 || body != 0 {
		t.Fatalf("after prepare: FetchRaw=%d FetchBody=%d, want 1/0", raw, body)
	}

	cres, err := e.confirm(res.ActionID)
	if err != nil {
		t.Fatalf("confirm one_click: %v", err)
	}
	if cres.Coalesced || cres.Attempt.Status != "accepted" || cres.Attempt.HTTPStatus != 200 {
		t.Fatalf("confirm result = %+v", cres)
	}
	if raw, body := cp.counts(); raw != 2 || body != 0 {
		t.Errorf("after confirm: FetchRaw=%d FetchBody=%d, want 2/0", raw, body)
	}
	if e.poster.count() != 1 || e.poster.last() != oneClickURL {
		t.Errorf("poster calls = %d last=%q", e.poster.count(), e.poster.last())
	}
	if e.dkimCount() != 2 {
		t.Errorf("DKIM calls = %d, want 2", e.dkimCount())
	}
}

// A rebuilt multipart with a different boundary must not be mistaken for a
// changed message between prepare and confirm.
func TestUnsubscribeMultipartReconstructionNoFalseConflict(t *testing.T) {
	e, cp := newUnsubscribeFetchEnv(t, multipartUnsubscribeRaw())

	bc1, _ := cp.FetchBody(context.Background(), "prov1")
	bc2, _ := cp.FetchBody(context.Background(), "prov1")
	if bytes.Equal(bc1.Raw, bc2.Raw) || bytes.Equal(bc1.Raw, multipartUnsubscribeRaw()) {
		t.Fatal("simulated FetchBody must rebuild the multipart with a fresh boundary")
	}
	cp.rawCalls, cp.bodyCalls = 0, 0

	res, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare one_click: %v", err)
	}
	if _, err := e.confirm(res.ActionID); err != nil {
		t.Fatalf("confirm same message must not report message_changed: %v", err)
	}
	if raw, body := cp.counts(); raw != 2 || body != 0 {
		t.Errorf("FetchRaw=%d FetchBody=%d, want 2/0", raw, body)
	}
	if e.poster.count() != 1 || len(e.attempts()) != 1 || e.attempts()[0].Status != "accepted" {
		t.Errorf("poster=%d attempts=%+v", e.poster.count(), e.attempts())
	}
}

// Genuinely changed original bytes are still rejected without dispatching.
func TestUnsubscribeConfirmRejectsChangedOriginal(t *testing.T) {
	original := multipartUnsubscribeRaw()
	e, cp := newUnsubscribeFetchEnv(t, original)

	res, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare one_click: %v", err)
	}
	changed := bytes.Replace(original, []byte("<p>Newsletter body</p>"), []byte("<p>Newsletter body changed</p>"), 1)
	if bytes.Equal(changed, original) {
		t.Fatal("test message body was not replaced")
	}
	e.setRaw(changed)

	if _, err := e.confirm(res.ActionID); !errors.Is(err, domain.ErrConflict) || ReasonOf(err) != "message_changed" {
		t.Fatalf("confirm changed original = %v reason=%q, want message_changed", err, ReasonOf(err))
	}
	if raw, body := cp.counts(); raw != 2 || body != 0 {
		t.Errorf("FetchRaw=%d FetchBody=%d, want 2/0", raw, body)
	}
	if e.poster.count() != 0 || len(e.attempts()) != 0 {
		t.Errorf("changed original dispatched or recorded: poster=%d attempts=%+v", e.poster.count(), e.attempts())
	}
}

// Non-one-click methods keep the cheap body fetch and never download the
// original MIME.
func TestUnsubscribeNonOneClickUsesBodyFetch(t *testing.T) {
	headers := "List-Unsubscribe: <mailto:unsub@example.com?subject=bye>, <https://lists.example.com/unsub>\r\n"
	e, cp := newUnsubscribeFetchEnv(t, htmlMessage(headers, `<p>Body</p>`))

	if _, err := e.prepare("https", 1); err != nil {
		t.Fatalf("prepare https: %v", err)
	}
	if raw, body := cp.counts(); raw != 0 || body != 1 {
		t.Errorf("after https prepare: FetchRaw=%d FetchBody=%d, want 0/1", raw, body)
	}
	if _, err := e.prepare("mailto", 0); err != nil {
		t.Fatalf("prepare mailto: %v", err)
	}
	if raw, body := cp.counts(); raw != 0 || body != 2 {
		t.Errorf("after mailto prepare: FetchRaw=%d FetchBody=%d, want 0/2", raw, body)
	}
	if e.dkimCount() != 0 || e.poster.count() != 0 {
		t.Errorf("non-one-click triggered dkim/poster: %d/%d", e.dkimCount(), e.poster.count())
	}
}
