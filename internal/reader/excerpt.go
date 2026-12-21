package reader

import (
	"context"
	"strings"
)

// Excerpt returns the display plain text of one message for notification
// previews. It reuses the bounded in-memory and persistent reader body cache
// and fetches the display body through the provider when it is not cached yet.
func (s *Service) Excerpt(ctx context.Context, messageID string) (string, error) {
	if s == nil || s.cfg.Store == nil || s.cfg.Providers == nil {
		return "", unavailable("reader dependencies unavailable")
	}
	lm, err := s.loadMessageWithOptions(ctx, messageID, true)
	if err != nil {
		return "", err
	}
	if lm == nil {
		return "", unavailable("message unavailable")
	}
	text := lm.plainText
	if strings.TrimSpace(text) == "" && lm.parsed != nil {
		text = lm.parsed.Text
	}
	return strings.TrimSpace(text), nil
}
