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
	lm, err := s.loadMessage(ctx, messageID)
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

// ExcerptHTML returns the message's original display HTML source for rich
// notification summaries. It reuses the same reader body cache as Excerpt.
// Callers must rebuild a safe subset before sending; text-only messages return
// an empty string so callers can fall back to the plain excerpt.
func (s *Service) ExcerptHTML(ctx context.Context, messageID string) (string, error) {
	if s == nil || s.cfg.Store == nil || s.cfg.Providers == nil {
		return "", unavailable("reader dependencies unavailable")
	}
	lm, err := s.loadMessage(ctx, messageID)
	if err != nil {
		return "", err
	}
	if lm == nil {
		return "", unavailable("message unavailable")
	}
	if lm.parsed != nil {
		return lm.parsed.HTML, nil
	}
	return "", nil
}
