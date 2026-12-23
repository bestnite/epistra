package reader

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"mail/internal/domain"
	"mail/internal/files"
	"mail/internal/settings"
)

type countingImageStore struct {
	ContentFileStore
	exists atomic.Int64
	opens  atomic.Int64
}

func (s *countingImageStore) Exists(key string) bool {
	s.exists.Add(1)
	return s.ContentFileStore.Exists(key)
}

func (s *countingImageStore) Open(key string) (io.ReadSeekCloser, error) {
	s.opens.Add(1)
	return s.ContentFileStore.Open(key)
}

func (s *countingImageStore) reset() {
	s.exists.Store(0)
	s.opens.Store(0)
}

func tenImageMessage() (full, reduced []byte) {
	var body strings.Builder
	body.WriteString("<p>Ten remote images</p>")
	for i := 1; i <= 10; i++ {
		host := "img.example.net"
		if i%2 == 0 {
			host = "cdn.example.org"
		}
		fmt.Fprintf(&body, `<p><img src="https://%s/i%d.png" alt="I%d"></p>`, host, i, i)
	}
	return htmlMessage("DKIM-Signature: fake\r\n", body.String()), htmlMessage("", body.String())
}

func installCountingImages(t *testing.T, e *testEnv) (*countingImageStore, *atomic.Int32) {
	t.Helper()
	fs, err := files.New(t.TempDir())
	if err != nil {
		t.Fatalf("files.New: %v", err)
	}
	store := &countingImageStore{ContentFileStore: fs}
	var imageFetches atomic.Int32
	cfg := e.svc.cfg
	cfg.ImageFiles = store
	cfg.ImageClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		imageFetches.Add(1)
		header := make(http.Header)
		header.Set("Content-Type", "image/png")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     header,
			Body:       io.NopCloser(bytes.NewReader(testPNG)),
			Request:    req,
		}, nil
	})}
	e.svc = NewService(cfg)
	return store, &imageFetches
}

func providerFetchCount(e *testEnv) int {
	e.provider.mu.Lock()
	defer e.provider.mu.Unlock()
	return e.provider.fetches
}

func TestCachedImagesSenderAllowReusesAuthAndCurrentPolicy(t *testing.T) {
	full, reduced := tenImageMessage()
	e := newTestEnv(t, full, baseCaps())
	e.cacheMeta(false, false)
	e.provider.body = &domain.BodyContent{Raw: reduced, Complete: false}
	store, imageFetches := installCountingImages(t, e)
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "allow")

	if _, err := e.svc.Prefetch(context.Background(), "mb1", e.msgID, "prov1"); err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	if got := imageFetches.Load(); got != 10 {
		t.Fatalf("prefetched images = %d, want 10", got)
	}
	if got := e.dkimCount(); got != 0 {
		t.Fatalf("default-allow prefetch verified DKIM %d times", got)
	}
	store.reset()

	e.settings.setStr("mb1", settings.KeyRemoteDefault, "block")
	e.settings.addException("", domain.PrivacyException{
		Type: "sender_domain", Value: "example.com", Decision: "allow",
	})
	detail := e.detail("html")
	if len(detail.Viewer.Remote.Images) != 10 {
		t.Fatalf("remote images = %d, want 10", len(detail.Viewer.Remote.Images))
	}
	for _, img := range detail.Viewer.Remote.Images {
		if img.Blocked || img.URL == "" || !img.Cached {
			t.Fatalf("sender-allow image not displayable from cache: %+v", img)
		}
	}
	if got := e.dkimCount(); got != 1 {
		t.Fatalf("detail DKIM calls = %d, want 1", got)
	}
	if got := providerFetchCount(e); got != 2 {
		t.Fatalf("provider fetches after detail = %d, want body plus one verification raw", got)
	}

	for i := 1; i <= 10; i++ {
		data, contentType, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, i)
		if err != nil {
			t.Fatalf("CachedRemoteImage(%d): %v", i, err)
		}
		if contentType != "image/png" || !bytes.Equal(data, testPNG) {
			t.Fatalf("CachedRemoteImage(%d) content = %q len=%d", i, contentType, len(data))
		}
	}
	if got := e.dkimCount(); got != 1 {
		t.Fatalf("ten cached images re-verified DKIM: calls=%d", got)
	}
	if got := providerFetchCount(e); got != 2 {
		t.Fatalf("ten cached images re-downloaded raw: fetches=%d", got)
	}
	if got := imageFetches.Load(); got != 10 {
		t.Fatalf("cached image serving fetched remote bytes: calls=%d", got)
	}
	// One check per image in Detail and one per single-image request.
	if got := store.exists.Load(); got != 20 {
		t.Fatalf("image Exists checks = %d, want 20", got)
	}

	// Expiry recomputes evidence once and then caches it again.
	e.advance(senderAuthCacheTTL)
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 1); err != nil {
		t.Fatalf("CachedRemoteImage after auth expiry: %v", err)
	}
	if got := e.dkimCount(); got != 2 {
		t.Fatalf("expired auth was not recomputed: calls=%d", got)
	}
	if got := providerFetchCount(e); got != 3 {
		t.Fatalf("expired auth did not fetch verification raw: fetches=%d", got)
	}

	// Latest sender and origin blocks override cached positive evidence.
	e.settings.addException("", domain.PrivacyException{
		Type: "sender", Value: "sender@example.com", Decision: "block",
	})
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("sender block err = %v, want ErrNotFound", err)
	}
	if got := e.dkimCount(); got != 2 {
		t.Fatalf("hard sender block recomputed DKIM: calls=%d", got)
	}
	e.settings.addException("", domain.PrivacyException{
		Type: "sender", Value: "sender@example.com", Decision: "allow",
	})
	e.settings.addException("", domain.PrivacyException{
		Type: "resource_origin", Value: "https://img.example.net", Decision: "block",
	})
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("origin block err = %v, want ErrNotFound", err)
	}
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 2); err != nil {
		t.Fatalf("unblocked origin image failed: %v", err)
	}

	// A one-time origin grant is visible until revoked, then denial returns.
	e.clearExceptions()
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "block")
	if _, err := e.svc.GrantRemote(context.Background(), "sess1", e.msgID,
		RemoteGrantTarget{Type: "origin", Origin: "https://cdn.example.org"}, []int{2}); err != nil {
		t.Fatalf("GrantRemote: %v", err)
	}
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 2); err != nil {
		t.Fatalf("granted image failed: %v", err)
	}
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("ungranted image err = %v, want ErrNotFound", err)
	}
	if err := e.svc.RevokeRemote(context.Background(), "sess1", e.msgID); err != nil {
		t.Fatalf("RevokeRemote: %v", err)
	}
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 2); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("revoked grant err = %v, want ErrNotFound", err)
	}

	// Junk and phishing metadata take effect without invalidating auth evidence.
	e.settings.addException("", domain.PrivacyException{
		Type: "sender_domain", Value: "example.com", Decision: "allow",
	})
	e.cacheMeta(true, false)
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 2); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("junk image err = %v, want ErrNotFound", err)
	}
	e.cacheMeta(false, true)
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 2); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("phishing image err = %v, want ErrNotFound", err)
	}
	e.cacheMeta(false, false)
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 2); err != nil {
		t.Fatalf("restored image failed: %v", err)
	}
	if got := e.dkimCount(); got != 2 {
		t.Fatalf("policy changes recomputed cached evidence: calls=%d", got)
	}
}

func TestCachedRemoteImageMissingSkipsAuthAndRawFetch(t *testing.T) {
	full, reduced := tenImageMessage()
	e := newTestEnv(t, full, baseCaps())
	e.cacheMeta(false, false)
	e.provider.body = &domain.BodyContent{Raw: reduced, Complete: false}
	store, _ := installCountingImages(t, e)
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "allow")
	if _, err := e.svc.Prefetch(context.Background(), "mb1", e.msgID, "prov1"); err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	if err := store.Delete(imageFileKey("mb1", e.msgID, "prov1", 1)); err != nil {
		t.Fatalf("Delete cached image: %v", err)
	}
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "block")
	e.settings.addException("", domain.PrivacyException{
		Type: "sender_domain", Value: "example.com", Decision: "allow",
	})
	store.reset()
	dkimBefore, fetchesBefore := e.dkimCount(), providerFetchCount(e)

	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing cached image err = %v, want ErrNotFound", err)
	}
	if got := store.exists.Load(); got != 1 {
		t.Fatalf("missing cached image Exists checks = %d, want 1", got)
	}
	if got := e.dkimCount(); got != dkimBefore {
		t.Fatalf("missing cached image verified DKIM: calls=%d", got)
	}
	if got := providerFetchCount(e); got != fetchesBefore {
		t.Fatalf("missing cached image fetched raw: fetches=%d", got)
	}
}

func TestPrefetchOmittedAttachmentStillSkipsSenderAuth(t *testing.T) {
	raw := htmlMessage("", `<p>Hello <img src="https://img.example.net/a.png"></p>`)
	e := newTestEnv(t, raw, baseCaps())
	e.cacheMeta(false, false)
	e.provider.body = &domain.BodyContent{
		Raw:      raw,
		Complete: false,
		Attachments: []domain.AttachmentInfo{{
			Ref: "att-ref-1", Filename: "report.pdf", ContentType: "application/pdf", Size: 1234,
		}},
	}
	_, imageFetches := installCountingImages(t, e)
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "block")
	e.settings.addException("", domain.PrivacyException{
		Type: "sender_domain", Value: "example.com", Decision: "allow",
	})

	if _, err := e.svc.Prefetch(context.Background(), "mb1", e.msgID, "prov1"); err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	if got := e.dkimCount(); got != 0 {
		t.Fatalf("partial prefetch with omitted attachment verified DKIM %d times", got)
	}
	if got := imageFetches.Load(); got != 0 {
		t.Fatalf("partial prefetch with omitted attachment fetched %d images", got)
	}
	if got := providerFetchCount(e); got != 1 {
		t.Fatalf("partial prefetch fetched raw %d times, want only body fetch", got)
	}
	if _, _, err := e.svc.CachedRemoteImage(context.Background(), "sess1", e.msgID, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("uncached image err = %v, want ErrNotFound", err)
	}
	if got := e.dkimCount(); got != 0 {
		t.Fatalf("missing image verified DKIM %d times", got)
	}

	// A later display is no longer prefetching and may verify on demand, but it
	// must not trust a cached negative result.
	detail := e.detail("html")
	if got := e.dkimCount(); got != 1 {
		t.Fatalf("display after prefetch DKIM calls = %d, want 1", got)
	}
	if got := providerFetchCount(e); got != 2 {
		t.Fatalf("display after prefetch provider fetches = %d, want 2", got)
	}
	if len(detail.Viewer.Remote.Images) != 1 || detail.Viewer.Remote.Images[0].URL == "" || detail.Viewer.Remote.Images[0].Cached {
		t.Fatalf("display after skipped prefetch = %+v", detail.Viewer.Remote.Images)
	}
}

func TestSenderAuthCacheDoesNotBypassOneClickDKIM(t *testing.T) {
	headers := "List-Unsubscribe: <" + oneClickURL + ">\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"
	raw := htmlMessage(headers, `<p><img src="https://img.example.net/a.png"></p>`)
	e := newTestEnv(t, raw, baseCaps())
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "block")
	e.settings.addException("", domain.PrivacyException{
		Type: "sender_domain", Value: "example.com", Decision: "allow",
	})

	e.detail("html")
	if got := e.dkimCount(); got != 1 {
		t.Fatalf("detail DKIM calls = %d, want 1", got)
	}

	// The display cache is warm, but one-click must run its own signature and
	// header-coverage check.
	e.setDKIM(DKIMSignature{Domain: "example.com", HeaderKeys: []string{"from"}})
	if _, err := e.prepare("one_click", 0); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "dkim_missing_header_coverage" {
		t.Fatalf("one-click with cached display auth = %v reason=%q", err, ReasonOf(err))
	}
	if got := e.dkimCount(); got != 2 {
		t.Fatalf("one-click did not verify DKIM independently: calls=%d", got)
	}
}

func TestImageCacheStatsShortTTLAndInvalidation(t *testing.T) {
	full, reduced := tenImageMessage()
	e := newTestEnv(t, full, baseCaps())
	e.cacheMeta(false, false)
	e.provider.body = &domain.BodyContent{Raw: reduced, Complete: false}
	store, imageFetches := installCountingImages(t, e)
	e.settings.setStr("mb1", settings.KeyRemoteDefault, "allow")
	ctx := context.Background()

	if _, err := e.svc.Prefetch(ctx, "mb1", e.msgID, "prov1"); err != nil {
		t.Fatalf("Prefetch: %v", err)
	}
	stats, err := e.svc.ImageCacheStats(ctx)
	if err != nil || stats.Messages != 10 || stats.Bytes <= 0 {
		t.Fatalf("initial ImageCacheStats = %+v, %v; want 10 images", stats, err)
	}

	// An out-of-band file write is hidden until the short TTL expires.
	if _, _, err := store.Save(ctx, imageFileKey("mb1", e.msgID, "prov1", 99), bytes.NewReader(testPNG), 5<<20); err != nil {
		t.Fatalf("direct Save: %v", err)
	}
	stats, err = e.svc.ImageCacheStats(ctx)
	if err != nil || stats.Messages != 10 {
		t.Fatalf("cached ImageCacheStats = %+v, %v; want cached 10", stats, err)
	}
	e.advance(imageStatsTTL)
	stats, err = e.svc.ImageCacheStats(ctx)
	if err != nil || stats.Messages != 11 {
		t.Fatalf("expired ImageCacheStats = %+v, %v; want 11", stats, err)
	}

	// ClearContentCache invalidates the stats cache immediately.
	removed, err := e.svc.ClearContentCache(ctx, "mb1")
	if err != nil || removed != 11 {
		t.Fatalf("ClearContentCache = %d, %v; want 11", removed, err)
	}
	stats, err = e.svc.ImageCacheStats(ctx)
	if err != nil || stats.Messages != 0 || stats.Bytes != 0 {
		t.Fatalf("stats after clear = %+v, %v; want empty", stats, err)
	}

	// Prefetch saves invalidate the cached empty stats immediately.
	before := imageFetches.Load()
	if _, err := e.svc.Prefetch(ctx, "mb1", e.msgID, "prov1"); err != nil {
		t.Fatalf("second Prefetch: %v", err)
	}
	if got := imageFetches.Load(); got != before+10 {
		t.Fatalf("second prefetch fetched %d images, want 10", got-before)
	}
	stats, err = e.svc.ImageCacheStats(ctx)
	if err != nil || stats.Messages != 10 {
		t.Fatalf("stats after prefetch = %+v, %v; want 10", stats, err)
	}
}
