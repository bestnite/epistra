package reader

import (
	"bytes"
	"context"
	"testing"

	"mail/internal/domain"
)

func TestCacheUsageBoundaries(t *testing.T) {
	ctx := context.Background()
	raw := htmlMessage("", "<p>hello</p>")
	for _, tc := range []struct {
		name          string
		complete      bool
		forwardSafe   bool
		omitted       bool
		disableExport bool
		wantForward   bool
		wantExport    bool
	}{
		{name: "original", complete: true, wantForward: true, wantExport: true},
		{name: "no raw capability", complete: true, disableExport: true, wantForward: true},
		{name: "reconstructed", forwardSafe: true, wantForward: true},
		{name: "old partial cache without evidence"},
		{name: "omitted part overrides evidence", forwardSafe: true, omitted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := baseCaps()
			caps.RawDownload = !tc.disableExport
			e := newTestEnv(t, raw, caps)
			e.provider.body = &domain.BodyContent{Raw: raw, Complete: tc.complete, ForwardSafe: tc.forwardSafe}
			if tc.omitted {
				e.provider.body.Attachments = []domain.AttachmentInfo{{Filename: "a.pdf", Ref: "a"}}
			}
			attachPersistentCache(t, e)
			e.detail("html")
			check := func() {
				t.Helper()
				fwd, ok, err := e.svc.CachedForward(ctx, e.msgID)
				if err != nil || ok != tc.wantForward || (ok && !bytes.Equal(fwd, raw)) || (!ok && fwd != nil) {
					t.Fatalf("forward hit=%v err=%v, want %v", ok, err, tc.wantForward)
				}
				if ok {
					fwd[0] ^= 1
				}
				eml, ok, err := e.svc.CachedEML(ctx, e.msgID)
				if err != nil || ok != tc.wantExport || (ok && !bytes.Equal(eml, raw)) || (!ok && eml != nil) {
					t.Fatalf("export hit=%v err=%v, want %v", ok, err, tc.wantExport)
				}
				if ok {
					eml[0] ^= 1
				}
				body, partial, ok, err := e.svc.CachedRaw(ctx, e.msgID)
				if err != nil || !ok || partial == tc.complete || !bytes.Equal(body, raw) {
					t.Fatalf("display cache changed: partial=%v hit=%v err=%v", partial, ok, err)
				}
			}
			check()
			e.svc = NewService(e.svc.cfg)
			check() // File cache, without parsing the message.
			e.detail("html")
			check() // Parsed again from disk and back in memory.
			if e.provider.fetches != 1 {
				t.Fatalf("provider fetches=%d, want 1", e.provider.fetches)
			}
		})
	}
}

func TestFreshOriginalDoesNotReplaceDisplayCache(t *testing.T) {
	ctx := context.Background()
	raw := htmlMessage("", "<p>original</p>")
	display := htmlMessage("", "<p>display</p>")
	e := newTestEnv(t, raw, baseCaps())
	e.provider.body = &domain.BodyContent{Raw: display}
	attachPersistentCache(t, e)
	e.detail("html")
	lm, err := e.svc.loadOriginalFresh(ctx, e.msgID)
	if err != nil || lm.partial || !bytes.Equal(lm.raw, raw) {
		t.Fatalf("expected fresh original, err=%v", err)
	}
	for range 2 {
		got, partial, ok, err := e.svc.CachedRaw(ctx, e.msgID)
		if err != nil || !ok || !partial || !bytes.Equal(got, display) {
			t.Fatalf("expected original display entry, hit=%v partial=%v err=%v", ok, partial, err)
		}
		e.svc = NewService(e.svc.cfg)
	}
}
