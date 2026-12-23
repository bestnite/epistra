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
	"strconv"
	"strings"
	"time"

	"mail/internal/domain"
)

const (
	imageFilePrefix = "ri_"
	imageStatsTTL   = 5 * time.Second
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
	if s.cfg.URLValidator == nil || s.imageClient == nil {
		return nil, "", errors.New("image client unavailable")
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
	data, err := io.ReadAll(io.LimitReader(resp.Body, s.imageMaxBytes+1))
	if err != nil || int64(len(data)) > s.imageMaxBytes {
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
	for _, img := range images {
		if img.Blocked || img.URL == "" {
			continue
		}
		key := imageFileKey(lm.mailboxID, lm.messageID, lm.providerID, img.ID)
		if s.imageFiles.Exists(key) {
			continue
		}
		data, contentType, err := s.fetchRemoteImage(ctx, img.URL)
		if err != nil || len(data) == 0 {
			continue
		}
		_ = contentType
		n, _, serr := s.imageFiles.Save(ctx, key, bytes.NewReader(data), s.imageMaxBytes)
		if serr == nil {
			saved += n
			s.invalidateImageStats()
		}
	}
	return saved, nil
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
