package reader

import (
	"context"
	"strings"

	"mail/internal/settings"
)

// Prefetch downloads and caches the display body of one message without any
// attachment payloads. Remote images are fetched only when the persistent
// privacy policy currently allows them; one-time grants are never used.
func (s *Service) Prefetch(ctx context.Context, mailboxID, messageID, providerID string) (int64, error) {
	if s == nil || s.cfg.Store == nil || s.cfg.Providers == nil {
		return 0, unavailable("reader dependencies unavailable")
	}
	_ = mailboxID
	_ = providerID
	lm, err := s.loadMessageWithOptions(ctx, messageID, true)
	if err != nil {
		return 0, err
	}
	if lm == nil {
		return 0, unavailable("message unavailable")
	}
	lm.prefetching = true
	defer func() { lm.prefetching = false }()
	san := lm.san
	if san == nil {
		san = sanitizeHTML(lm.parsed, lm.raw, s.inlineLimits)
	}
	remoteDefault, err := s.cfg.Settings.String(ctx, lm.mailboxID, settings.KeyRemoteDefault)
	if err != nil {
		return 0, unavailable("settings read failed")
	}
	if strings.TrimSpace(remoteDefault) != "allow" {
		remoteDefault = "block"
	}
	rv, disabled := s.evaluateRemote(ctx, lm, san.Images, "", remoteDefault)
	var imageBytes int64
	if disabled == "" {
		imageBytes, _ = s.prefetchAllowedImages(ctx, lm, rv.Images)
	}
	return int64(len(lm.raw)) + imageBytes, nil
}
