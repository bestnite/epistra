package reader

import (
	"context"
	"strings"
	"time"
)

// PlainContent is the read-only extracted body used by text features such as
// summaries. It deliberately excludes HTML, attachments and remote content.
type PlainContent struct {
	MailboxID   string
	MessageID   string
	Subject     string
	FromName    string
	FromAddress string
	Date        time.Time
	Text        string
}

// PlainContent loads the sanitized message body and returns its plain-text
// representation. It never marks the message read, enables remote content or
// writes to the message cache.
func (s *Service) PlainContent(ctx context.Context, messageID string) (*PlainContent, error) {
	lm, err := s.loadMessage(ctx, messageID)
	if err != nil {
		return nil, err
	}
	text := lm.plainText
	if strings.TrimSpace(text) == "" && lm.parsed != nil {
		text = lm.parsed.Text
	}
	subject := lm.meta.Subject
	if subject == "" && lm.parsed != nil {
		subject = lm.parsed.Subject
	}
	fromName, fromAddress := lm.meta.FromName, lm.meta.FromAddress
	if fromAddress == "" && lm.parsed != nil && lm.parsed.From != nil {
		fromName, fromAddress = lm.parsed.From.Name, lm.parsed.From.Email
	}
	date := lm.meta.DateHeader
	if date.IsZero() {
		date = lm.meta.ReceivedAt
	}
	return &PlainContent{
		MailboxID:   lm.mailboxID,
		MessageID:   lm.messageID,
		Subject:     subject,
		FromName:    fromName,
		FromAddress: fromAddress,
		Date:        date,
		Text:        text,
	}, nil
}
