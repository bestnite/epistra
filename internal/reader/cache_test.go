package reader

import (
	"fmt"
	"testing"
	"time"

	"mail/internal/settings"
)

func TestDetailReusesCachedMessageContent(t *testing.T) {
	raw := htmlMessage("", `<p>Hello <b>world</b></p>`)
	e := newTestEnv(t, raw, baseCaps())
	e.cacheMeta(false, false)

	first := e.detail("html")
	second := e.detail("html")
	if e.provider.fetches != 1 || e.provider.capsCall != 1 {
		t.Fatalf("provider fetch/capability calls = %d/%d, want 1/1", e.provider.fetches, e.provider.capsCall)
	}
	if first.Viewer.HTML != second.Viewer.HTML || first.Viewer.PlainText != second.Viewer.PlainText {
		t.Fatalf("cached detail differs from fetched detail")
	}
	if len(second.Viewer.Attachments) != len(first.Viewer.Attachments) {
		t.Fatalf("cached attachments = %d, want %d", len(second.Viewer.Attachments), len(first.Viewer.Attachments))
	}
}

func TestDetailCacheRefreshesMutablePolicyAndFlags(t *testing.T) {
	raw := htmlMessage("", `<p><img src="https://track.example.com/open?token=SECRET" alt="Pixel"></p>`)
	e := newTestEnv(t, raw, baseCaps())
	e.cacheMeta(false, true)

	first := e.detail("html")
	if first.Viewer.RemoteContentDisabledReason != "phishing" {
		t.Fatalf("first disabled reason = %q, want phishing", first.Viewer.RemoteContentDisabledReason)
	}
	if !first.Message.Unread {
		t.Fatalf("first unread = false, want true")
	}

	e.store.mu.Lock()
	meta := e.store.messages[e.msgID]
	meta.Phishing = false
	meta.Unread = false
	e.store.mu.Unlock()
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "allow")

	second := e.detail("html")
	if e.provider.fetches != 1 {
		t.Fatalf("provider fetches after flag change = %d, want 1", e.provider.fetches)
	}
	if second.Viewer.RemoteContentDisabledReason != "" {
		t.Fatalf("second disabled reason = %q, want empty", second.Viewer.RemoteContentDisabledReason)
	}
	if second.Message.Unread {
		t.Fatalf("second unread = true, want false")
	}
	if second.Viewer.Remote.Blocked {
		t.Fatalf("second remote blocked = true, want false with default allow/block policy evaluated fresh")
	}
}

func TestDetailCacheExpiresAfterTTL(t *testing.T) {
	raw := htmlMessage("", `<p>Hello</p>`)
	e := newTestEnv(t, raw, baseCaps())
	e.detail("html")
	e.advance(contentCacheTTL + time.Second)
	e.detail("html")
	if e.provider.fetches != 2 {
		t.Fatalf("provider fetches after expiry = %d, want 2", e.provider.fetches)
	}
}

func TestDetailCacheInvalidatedForMailbox(t *testing.T) {
	raw := htmlMessage("", `<p>Hello</p>`)
	e := newTestEnv(t, raw, baseCaps())
	e.detail("html")
	e.svc.InvalidateMailbox("mb1")
	e.detail("html")
	if e.provider.fetches != 2 {
		t.Fatalf("provider fetches after invalidation = %d, want 2", e.provider.fetches)
	}
}

func TestContentCacheEvictsLeastRecentlyUsedEntry(t *testing.T) {
	c := newContentCache()
	now := time.Now()
	for i := 0; i < contentCacheMaxEntries; i++ {
		c.put(fmt.Sprintf("%d", i), &messageContent{size: 1}, now)
	}
	if _, ok := c.get("0", now); !ok {
		t.Fatalf("entry 0 missing before eviction")
	}
	c.put("new", &messageContent{size: 1}, now)
	if _, ok := c.get("1", now); ok {
		t.Fatalf("least recently used entry 1 was not evicted")
	}
	if _, ok := c.get("0", now); !ok {
		t.Fatalf("recently used entry 0 was evicted")
	}
	if _, ok := c.get("new", now); !ok {
		t.Fatalf("newly inserted entry missing")
	}
	if got := len(c.entries); got != contentCacheMaxEntries {
		t.Fatalf("cache entries = %d, want %d", got, contentCacheMaxEntries)
	}
}

func TestContentCacheDropsExpiredEntry(t *testing.T) {
	c := newContentCache()
	now := time.Now()
	c.put("key", &messageContent{size: 1}, now)
	if _, ok := c.get("key", now.Add(contentCacheTTL)); ok {
		t.Fatalf("expired entry was returned")
	}
	if len(c.entries) != 0 || c.bytes != 0 {
		t.Fatalf("expired entry still accounted: entries=%d bytes=%d", len(c.entries), c.bytes)
	}
}
