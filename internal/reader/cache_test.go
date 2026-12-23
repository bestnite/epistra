package reader

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/files"
	"mail/internal/settings"
)

func attachPersistentCache(t *testing.T, e *testEnv) *files.Store {
	t.Helper()
	store, err := files.New(t.TempDir())
	if err != nil {
		t.Fatalf("files.New: %v", err)
	}
	e.svc.cfg.CacheFiles = store
	e.svc = NewService(e.svc.cfg)
	return store
}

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

func TestDetailPersistsBodyCacheAcrossServiceRestart(t *testing.T) {
	raw := htmlMessage("", `<p>Hello</p>`)
	e := newTestEnv(t, raw, baseCaps())
	attachPersistentCache(t, e)
	first := e.detail("html")
	if e.provider.fetches != 1 {
		t.Fatalf("initial fetch = %d, want 1", e.provider.fetches)
	}
	e.provider.fetches = 0
	e.svc = NewService(e.svc.cfg)
	second := e.detail("html")
	if e.provider.fetches != 0 {
		t.Fatalf("persistent cache hit fetched provider %d times, want 0", e.provider.fetches)
	}
	if first.Viewer.HTML != second.Viewer.HTML || first.Viewer.PlainText != second.Viewer.PlainText {
		t.Fatalf("persistent cached detail differs from original")
	}
	stats, err := e.svc.ContentCacheStats(context.Background())
	if err != nil {
		t.Fatalf("ContentCacheStats: %v", err)
	}
	if stats.Messages != 1 || stats.Bytes <= 0 {
		t.Fatalf("cache stats = %+v, want 1 entry with bytes", stats)
	}
	cleared, err := e.svc.ClearContentCache(context.Background(), "mb1")
	if err != nil || cleared != 1 {
		t.Fatalf("ClearContentCache = %d, %v; want 1, nil", cleared, err)
	}
	e.provider.fetches = 0
	e.svc = NewService(e.svc.cfg)
	e.detail("html")
	if e.provider.fetches != 1 {
		t.Fatalf("provider fetches after clear = %d, want 1", e.provider.fetches)
	}
}

func TestCachedRawReturnsReaderCacheWithoutProviderFetch(t *testing.T) {
	raw := htmlMessage("", `<p>Hello</p>`)
	e := newTestEnv(t, raw, baseCaps())
	attachPersistentCache(t, e)
	e.detail("html")
	if e.provider.fetches != 1 {
		t.Fatalf("initial fetch = %d, want 1", e.provider.fetches)
	}
	cached, partial, ok, err := e.svc.CachedRaw(context.Background(), e.msgID)
	if err != nil || !ok || partial {
		t.Fatalf("CachedRaw = ok=%v partial=%v err=%v, want ok full hit", ok, partial, err)
	}
	if string(cached) != string(raw) {
		t.Fatalf("CachedRaw returned %d bytes, want %d", len(cached), len(raw))
	}
	// A restarted service reads the durable cache without calling the provider.
	e.svc = NewService(e.svc.cfg)
	cached, partial, ok, err = e.svc.CachedRaw(context.Background(), e.msgID)
	if err != nil || !ok || partial || string(cached) != string(raw) {
		t.Fatalf("durable CachedRaw = ok=%v partial=%v err=%v len=%d, want full hit", ok, partial, err, len(cached))
	}
	if e.provider.fetches != 1 {
		t.Fatalf("provider fetches after CachedRaw = %d, want 1", e.provider.fetches)
	}
	if _, _, ok, err = e.svc.CachedRaw(context.Background(), domain.MessageID("mb1", "missing")); err != nil || ok {
		t.Fatalf("cache miss = ok=%v err=%v, want false nil", ok, err)
	}
}

func TestDetailPersistentCacheRecoversFromCorruption(t *testing.T) {
	raw := htmlMessage("", `<p>Hello</p>`)
	e := newTestEnv(t, raw, baseCaps())
	cacheStore := attachPersistentCache(t, e)
	e.detail("html")
	entries, err := os.ReadDir(cacheStore.Root())
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("cache files = %d, want 1", len(entries))
	}
	if err := os.WriteFile(filepath.Join(cacheStore.Root(), entries[0].Name()), []byte("corrupt"), 0o600); err != nil {
		t.Fatalf("corrupt cache file: %v", err)
	}
	e.provider.fetches = 0
	e.svc = NewService(e.svc.cfg)
	e.detail("html")
	if e.provider.fetches != 1 {
		t.Fatalf("provider fetches after corrupt cache = %d, want 1", e.provider.fetches)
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
