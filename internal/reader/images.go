package reader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"mail/internal/domain"
)

const (
	imageFilePrefix = "ri_"
	imageStatsTTL   = 5 * time.Second

	// Per-message prefetch and shared cache budgets. A single message can
	// reference up to 1024 remote images; without these bounds it could force
	// gigabytes of downloads and durable writes.
	maxPrefetchImageBytes = 16 << 20
	maxPrefetchImageCount = 64
	maxImageCacheBytes    = 256 << 20
	maxImageCacheEntries  = 4096
)

func imageMailboxPrefix(mailboxID string) string {
	sum := sha256.Sum256([]byte(mailboxID))
	return imageFilePrefix + hex.EncodeToString(sum[:8]) + "_"
}

func imageFileKey(mailboxID, messageID, providerID string, imageID int) string {
	sum := sha256.Sum256([]byte(messageID + "\x00" + providerID))
	return imageMailboxPrefix(mailboxID) + hex.EncodeToString(sum[:8]) + "_" + strconv.Itoa(imageID)
}

func (s *Service) hasCachedImage(lm *loadedMessage, imageID int) bool {
	if s == nil || s.imageFiles == nil || lm == nil {
		return false
	}
	return s.imageFiles.Exists(imageFileKey(lm.mailboxID, lm.messageID, lm.providerID, imageID))
}

func (s *Service) loadCachedImage(lm *loadedMessage, imageID int) ([]byte, error) {
	if s == nil || s.imageFiles == nil || lm == nil {
		return nil, domain.Errorf(domain.ErrNotFound, "image not found")
	}
	key := imageFileKey(lm.mailboxID, lm.messageID, lm.providerID, imageID)
	f, err := s.imageFiles.Open(key)
	if err != nil {
		return nil, domain.Errorf(domain.ErrNotFound, "image not found")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, s.imageMaxBytes+1))
	if err != nil || int64(len(data)) > s.imageMaxBytes {
		return nil, domain.Errorf(domain.ErrNotFound, "image not found")
	}
	return data, nil
}

func (s *Service) fetchRemoteImage(ctx context.Context, rawURL string) ([]byte, string, error) {
	return s.fetchRemoteImageLimit(ctx, rawURL, s.imageMaxBytes)
}

func (s *Service) fetchRemoteImageLimit(ctx context.Context, rawURL string, limit int64) ([]byte, string, error) {
	if s.cfg.URLValidator == nil || s.imageClient == nil {
		return nil, "", errors.New("image client unavailable")
	}
	if limit <= 0 || limit > s.imageMaxBytes {
		limit = s.imageMaxBytes
	}
	if _, err := s.cfg.URLValidator(rawURL); err != nil {
		return nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "image/png,image/jpeg,image/gif,image/webp")
	req.Header.Set("User-Agent", "mail-reader/1")
	resp, err := s.imageClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", errors.New("image fetch failed")
	}
	declared := canonicalRasterType(resp.Header.Get("Content-Type"))
	if declared == "" {
		return nil, "", errors.New("unsupported image type")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, "", errors.New("image too large")
	}
	detected, ok := validateRasterImage(data, s.inlineLimits.MaxInlineImagePixels)
	if !ok || detected != declared {
		return nil, "", errors.New("invalid image data")
	}
	return data, mimeForFormat(detected), nil
}

func (s *Service) prefetchAllowedImages(ctx context.Context, lm *loadedMessage, images []RemoteImage) (int64, error) {
	if s == nil || s.imageFiles == nil || lm == nil {
		return 0, nil
	}
	var saved int64
	fetched := 0
	for _, img := range images {
		if ctx.Err() != nil {
			break
		}
		if img.Blocked || img.URL == "" {
			continue
		}
		if fetched >= maxPrefetchImageCount || saved >= maxPrefetchImageBytes {
			break
		}
		key := imageFileKey(lm.mailboxID, lm.messageID, lm.providerID, img.ID)
		if s.imageFiles.Exists(key) {
			continue
		}
		remaining := maxPrefetchImageBytes - saved
		if remaining > s.imageMaxBytes {
			remaining = s.imageMaxBytes
		}
		data, _, err := s.fetchRemoteImageLimit(ctx, img.URL, remaining)
		if err != nil || len(data) == 0 {
			continue
		}
		if saved+int64(len(data)) > maxPrefetchImageBytes {
			break
		}
		fetched++
		n, _, serr := s.imageFiles.Save(ctx, key, bytes.NewReader(data), s.imageMaxBytes)
		if serr == nil {
			saved += n
		}
	}
	if saved > 0 {
		s.pruneImageCache(ctx, "")
		s.invalidateImageStats()
	}
	return saved, nil
}

// pruneImageCache enforces a bounded shared image cache by deleting the oldest
// entries first. keepKey, when non-empty, is never evicted.
func (s *Service) pruneImageCache(ctx context.Context, keepKey string) {
	if s == nil || s.imageFiles == nil {
		return
	}
	entries, err := os.ReadDir(s.imageFiles.Root())
	if err != nil {
		return
	}
	type cacheEntry struct {
		name string
		size int64
		mod  time.Time
	}
	images := make([]cacheEntry, 0, len(entries))
	var total int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), imageFilePrefix) {
			continue
		}
		info, ierr := entry.Info()
		if ierr != nil || !info.Mode().IsRegular() {
			continue
		}
		images = append(images, cacheEntry{name: entry.Name(), size: info.Size(), mod: info.ModTime()})
		total += info.Size()
	}
	if total <= maxImageCacheBytes && len(images) <= maxImageCacheEntries {
		return
	}
	sort.Slice(images, func(i, j int) bool {
		if images[i].mod.Equal(images[j].mod) {
			return images[i].name < images[j].name
		}
		return images[i].mod.Before(images[j].mod)
	})
	remaining := len(images)
	for _, img := range images {
		if total <= maxImageCacheBytes && remaining <= maxImageCacheEntries {
			break
		}
		if img.name == keepKey {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if err := s.imageFiles.Delete(img.name); err == nil {
			total -= img.size
			remaining--
		}
	}
}

// rawRemoteImageByID uses the sanitizer's sequential IDs as an O(1) lookup and
// falls back to a scan only if a caller supplies a non-sequential list.
func rawRemoteImageByID(images []rawRemoteImage, imageID int) (rawRemoteImage, bool) {
	if imageID > 0 && imageID <= len(images) && images[imageID-1].ID == imageID {
		return images[imageID-1], true
	}
	for _, img := range images {
		if img.ID == imageID {
			return img, true
		}
	}
	return rawRemoteImage{}, false
}

// CachedRemoteImage serves a previously prefetched privacy-permitted image
// only after re-evaluating the current remote-content policy.
func (s *Service) CachedRemoteImage(ctx context.Context, sessionID, messageID string, imageID int) ([]byte, string, error) {
	lm, err := s.loadMessage(ctx, messageID)
	if err != nil {
		return nil, "", err
	}
	if !s.hasCachedImage(lm, imageID) {
		return nil, "", domain.Errorf(domain.ErrNotFound, "image not found")
	}
	san := lm.san
	if san == nil {
		san = sanitizeHTML(lm.parsed, lm.raw, s.inlineLimits)
	}
	target, found := rawRemoteImageByID(san.Images, imageID)
	if !found {
		return nil, "", domain.Errorf(domain.ErrNotFound, "image not found")
	}
	remoteDefault, rerr := s.cfg.Settings.String(ctx, lm.mailboxID, "privacy.remoteDefault")
	if rerr != nil {
		return nil, "", unavailable("settings read failed")
	}
	ex := s.newExceptionSnapshot(ctx, lm.mailboxID)
	rv, disabled := s.evaluateRemotePolicy(ctx, lm, []rawRemoteImage{target}, sessionID, remoteDefault, ex)
	if disabled != "" {
		return nil, "", domain.Errorf(domain.ErrNotFound, "image not found")
	}
	if len(rv.Images) != 1 || rv.Images[0].ID != imageID || rv.Images[0].Blocked {
		return nil, "", domain.Errorf(domain.ErrNotFound, "image not found")
	}
	data, err := s.loadCachedImage(lm, imageID)
	if err != nil {
		return nil, "", err
	}
	detected, ok := validateRasterImage(data, s.inlineLimits.MaxInlineImagePixels)
	if !ok {
		return nil, "", domain.Errorf(domain.ErrNotFound, "image not found")
	}
	return data, mimeForFormat(detected), nil
}

func (s *Service) invalidateImageStats() {
	if s == nil {
		return
	}
	s.imageStatsMu.Lock()
	s.imageStatsOK = false
	s.imageStatsMu.Unlock()
}

// ImageCacheStats reports the durable remote-image cache footprint. The scan
// is reused for a short TTL so status polling does not walk the cache directory
// on every call; saves and clears invalidate it immediately.
func (s *Service) ImageCacheStats(ctx context.Context) (ContentCacheStats, error) {
	if s == nil || s.imageFiles == nil {
		return ContentCacheStats{}, nil
	}
	if err := ctx.Err(); err != nil {
		return ContentCacheStats{}, err
	}
	now := s.now()
	s.imageStatsMu.Lock()
	if s.imageStatsOK && now.Before(s.imageStatsAt.Add(imageStatsTTL)) {
		stats := s.imageStats
		s.imageStatsMu.Unlock()
		return stats, nil
	}
	s.imageStatsMu.Unlock()
	entries, err := os.ReadDir(s.imageFiles.Root())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ContentCacheStats{}, nil
		}
		return ContentCacheStats{}, err
	}
	var count, total int64
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return ContentCacheStats{}, err
		}
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), imageFilePrefix) {
			continue
		}
		info, ierr := entry.Info()
		if ierr != nil || !info.Mode().IsRegular() {
			continue
		}
		count++
		total += info.Size()
	}
	stats := ContentCacheStats{Messages: count, Bytes: total}
	s.imageStatsMu.Lock()
	s.imageStats = stats
	s.imageStatsAt = s.now()
	s.imageStatsOK = true
	s.imageStatsMu.Unlock()
	return stats, nil
}

func (s *Service) clearImageCache(ctx context.Context, mailboxID string) (int64, error) {
	if s == nil || s.imageFiles == nil {
		return 0, nil
	}
	defer s.invalidateImageStats()
	entries, err := os.ReadDir(s.imageFiles.Root())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	prefix := imageFilePrefix
	if mailboxID != "" {
		prefix = imageMailboxPrefix(mailboxID)
	}
	var removed int64
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		if err := s.imageFiles.Delete(entry.Name()); err == nil {
			removed++
		}
	}
	return removed, nil
}
