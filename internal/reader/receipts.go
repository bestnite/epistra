package reader

import (
	"bytes"
	"context"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"time"

	"mail/internal/domain"
	"mail/internal/mimeparse"
	"mail/internal/settings"
)

// parseReceiptTarget parses the top-level Disposition-Notification-To header.
// Only a single unambiguous mailbox is accepted; multiple headers, multiple
// addresses or invalid addresses are suppressed.
func parseReceiptTarget(p *mimeparse.Parsed) (target string, requested bool, reason string) {
	vals := p.RawHeaderValues("Disposition-Notification-To")
	if len(vals) == 0 {
		return "", false, ""
	}
	if len(vals) > 1 {
		return "", true, "multiple_targets"
	}
	raw := strings.TrimSpace(vals[0])
	if raw == "" {
		return "", true, "invalid_target"
	}
	list, err := mail.ParseAddressList(raw)
	if err != nil || len(list) != 1 {
		return "", true, "ambiguous_target"
	}
	if strings.TrimSpace(list[0].Address) == "" {
		return "", true, "invalid_target"
	}
	norm, err := domain.NormalizeEmail(list[0].Address)
	if err != nil {
		return "", true, "invalid_target"
	}
	return norm, true, ""
}

// isReceiptOrAuto reports whether the message itself is a disposition
// notification or an automatically submitted message (which must never be
// answered with a receipt).
func isReceiptOrAuto(p *mimeparse.Parsed) (isReceipt, isAuto bool) {
	for _, v := range p.RawHeaderValues("Content-Type") {
		mt, params, err := mime.ParseMediaType(v)
		if err != nil {
			continue
		}
		if strings.EqualFold(mt, "multipart/report") && strings.EqualFold(params["report-type"], "disposition-notification") {
			isReceipt = true
		}
		if strings.EqualFold(mt, "message/disposition-notification") {
			isReceipt = true
		}
	}
	if strings.EqualFold(p.ContentType, "message/disposition-notification") {
		isReceipt = true
	}
	for _, v := range p.RawHeaderValues("Auto-Submitted") {
		token := strings.ToLower(strings.TrimSpace(strings.SplitN(v, ";", 2)[0]))
		if token != "" && token != "no" {
			isAuto = true
		}
	}
	return isReceipt, isAuto
}

func (s *Service) buildReceiptShortcut(ctx context.Context, lm *loadedMessage, policy string) ReceiptShortcut {
	out := ReceiptShortcut{Policy: policy}
	if lm.capabilities.ReadReceipts {
		out.Limitation = "The mail provider may issue its own read receipts independently of this application."
	}
	target, requested, reason := parseReceiptTarget(lm.parsed)
	isReceipt, isAuto := isReceiptOrAuto(lm.parsed)
	out.Requested = requested

	var existing *domain.ReceiptRecord
	if target != "" && s.cfg.Store != nil && s.cfg.Store.Receipts() != nil {
		if list, err := s.cfg.Store.Receipts().ListReceiptsForMessage(ctx, lm.mailboxID, lm.messageID); err == nil {
			for i := range list {
				if strings.EqualFold(list[i].Recipient, target) {
					existing = &list[i]
					break
				}
			}
		}
	}
	if existing != nil {
		if existing.Status == "sent" {
			out.AlreadySent = true
		}
	}
	if !requested {
		return out
	}
	if policy == "ask" && target != "" && !isReceipt && !isAuto && !lm.junk && !lm.phishing {
		out.Target = target
	}
	switch {
	case isReceipt:
		out.SuppressedReason = "receipt_message"
	case isAuto:
		out.SuppressedReason = "auto_submitted"
	case lm.phishing:
		out.SuppressedReason = "phishing"
	case lm.junk:
		out.SuppressedReason = "junk"
	case reason != "":
		out.SuppressedReason = reason
	case existing != nil:
		if existing.Status == "sent" {
			out.SuppressedReason = "already_sent"
		} else {
			out.SuppressedReason = "already_attempted"
		}
	case policy != "ask":
		out.SuppressedReason = "policy_never"
	}
	out.CanSend = policy == "ask" && target != "" && !isReceipt && !isAuto && !lm.junk && !lm.phishing && existing == nil && reason == ""
	return out
}

// SendReceipt answers an explicit owner decision ("send" or "decline") for a
// pending RFC 8098 read-receipt request. Sending requires privacy.receiptPolicy
// == "ask", a single unambiguous Disposition-Notification-To target, a normal
// non-Junk/non-phishing message that is not itself a receipt or auto-submitted
// message, and an unused (mailbox, message, recipient) receipt record. It
// builds a fresh multipart/report MDN and sends it through RawSender; reality
// is never guessed for receipts that were already sent or failed.
func (s *Service) SendReceipt(ctx context.Context, sessionID, messageID, decision string) (*ReceiptResult, error) {
	_ = sessionID
	decision = strings.ToLower(strings.TrimSpace(decision))
	if decision != "send" && decision != "decline" {
		return nil, invalid("invalid_decision", "decision must be send or decline")
	}
	if decision == "decline" {
		return &ReceiptResult{Status: "declined"}, nil
	}
	if s.cfg.Settings == nil || s.cfg.Store == nil || s.cfg.Store.Receipts() == nil {
		return nil, unavailable("receipt dependencies unavailable")
	}
	if s.cfg.RawSender == nil {
		return nil, unavailable("raw sender unavailable")
	}
	lm, err := s.loadMessageFresh(ctx, messageID)
	if err != nil {
		return nil, err
	}
	policy, err := s.cfg.Settings.String(ctx, lm.mailboxID, settings.KeyReceiptPolicy)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	if policy != "ask" {
		return &ReceiptResult{Status: "suppressed", Detail: "policy_never"}, nil
	}
	if lm.phishing {
		return &ReceiptResult{Status: "suppressed", Detail: "phishing"}, nil
	}
	if lm.junk {
		return &ReceiptResult{Status: "suppressed", Detail: "junk"}, nil
	}
	isReceipt, isAuto := isReceiptOrAuto(lm.parsed)
	if isReceipt {
		return &ReceiptResult{Status: "suppressed", Detail: "receipt_message"}, nil
	}
	if isAuto {
		return &ReceiptResult{Status: "suppressed", Detail: "auto_submitted"}, nil
	}
	target, requested, reason := parseReceiptTarget(lm.parsed)
	if !requested {
		return &ReceiptResult{Status: "suppressed", Detail: "not_requested"}, nil
	}
	if reason != "" {
		return &ReceiptResult{Status: "suppressed", Detail: reason}, nil
	}

	now := s.now()
	rec := &domain.ReceiptRecord{
		ID:        domain.NewID("rcpt"),
		MailboxID: lm.mailboxID,
		MessageID: lm.messageID,
		Recipient: target,
		Status:    "pending",
		CreatedAt: now,
		UpdatedAt: now,
	}
	inserted, existing, cerr := s.cfg.Store.Receipts().ClaimReceipt(ctx, rec)
	if cerr != nil {
		return nil, unavailable("receipt claim failed")
	}
	if !inserted {
		if existing != nil {
			if existing.Status == "sent" {
				return &ReceiptResult{Status: "already_sent", AttemptID: existing.AttemptID}, nil
			}
			return &ReceiptResult{Status: "suppressed", Detail: "already_attempted", AttemptID: existing.AttemptID}, nil
		}
		return &ReceiptResult{Status: "suppressed", Detail: "already_attempted"}, nil
	}

	raw := buildMDN(lm, target, now)
	msg := domain.OutgoingMessage{
		MailboxID: lm.mailboxID,
		From:      domain.Address{Name: lm.mailbox.DisplayName, Email: lm.mailbox.Email},
		To:        []domain.Address{{Email: target}},
		Subject:   mdnSubject(lm.parsed.Subject),
		Raw:       raw,
		DirectTo:  []string{target},
	}
	attempt, sendErr := s.cfg.RawSender.SendRaw(ctx, lm.mailboxID, msg)

	status := "unknown"
	detail := "send_unknown"
	attemptID := ""
	if attempt != nil {
		attemptID = attempt.ID
		switch attempt.Status {
		case string(domain.SendAccepted):
			status = "sent"
			detail = ""
		case string(domain.SendRejected):
			status = "failed"
			detail = "send_rejected"
		case string(domain.SendUnknown):
			status = "unknown"
			detail = "send_unknown"
		case string(domain.SendPartial):
			status = "failed"
			detail = "send_partial"
		default:
			status = "unknown"
			detail = "send_unknown"
		}
	} else if sendErr != nil {
		status = "failed"
		detail = "send_failed"
	}
	rec.Status = status
	rec.AttemptID = attemptID
	rec.Detail = detail
	rec.UpdatedAt = s.now()
	if uerr := s.cfg.Store.Receipts().UpdateReceipt(ctx, rec); uerr != nil {
		// The pending record still blocks a second send for this recipient.
		return nil, unavailable("receipt update failed")
	}
	return &ReceiptResult{Status: status, Detail: detail, AttemptID: attemptID}, nil
}

func sanitizeHeaderValue(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

func mdnSubject(orig string) string {
	s := strings.Join(strings.Fields(domain.StripControlChars(orig)), " ")
	s = truncateRunes(s, 100)
	if s == "" {
		return "Read receipt"
	}
	return "Read receipt: " + s
}

// buildMDN builds a fresh RFC 8098 multipart/report disposition notification
// (human text/plain part + message/disposition-notification part). The From is
// the receiving mailbox; Final-Recipient is that mailbox (the recipient of the
// original message) and Original-Message-ID echoes the original Message-ID.
func buildMDN(lm *loadedMessage, target string, now time.Time) []byte {
	boundary := "=_mdn_" + domain.RandomToken(12)
	fromEmail := sanitizeHeaderValue(lm.mailbox.Email)
	toEmail := sanitizeHeaderValue(target)
	fromDomain := domain.DomainOfEmail(fromEmail)
	if fromDomain == "" {
		fromDomain = "localhost"
	}
	msgID := "<" + domain.RandomToken(16) + "@" + fromDomain + ">"
	origID := sanitizeHeaderValue(lm.parsed.MessageID)
	if len(origID) > 900 || strings.ContainsAny(origID, " \t\r\n<>") && !(strings.HasPrefix(origID, "<") && strings.HasSuffix(origID, ">")) {
		origID = ""
	}

	subj := mdnSubject(lm.parsed.Subject)
	human := "The message \"" + truncateRunes(domain.StripControlChars(lm.parsed.Subject), 200) +
		"\" was displayed on " + now.UTC().Format(time.RFC1123Z) + " by " + fromEmail + ".\n"
	var qp bytes.Buffer
	qw := quotedprintable.NewWriter(&qp)
	_, _ = qw.Write([]byte(human))
	_ = qw.Close()
	humanEnc := qp.String()
	if !strings.HasSuffix(humanEnc, "\r\n") {
		humanEnc += "\r\n"
	}

	var b strings.Builder
	b.WriteString("From: " + fromEmail + "\r\n")
	b.WriteString("To: " + toEmail + "\r\n")
	b.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", subj) + "\r\n")
	b.WriteString("Date: " + now.UTC().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("Message-ID: " + msgID + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: multipart/report; report-type=disposition-notification; boundary=\"" + boundary + "\"\r\n")
	b.WriteString("\r\n")
	b.WriteString("--" + boundary + "\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n")
	b.WriteString("\r\n")
	b.WriteString(humanEnc)
	b.WriteString("--" + boundary + "\r\n")
	b.WriteString("Content-Type: message/disposition-notification\r\n")
	b.WriteString("Content-Transfer-Encoding: 7bit\r\n")
	b.WriteString("\r\n")
	b.WriteString("Reporting-UA: mail-web; 1.0\r\n")
	b.WriteString("Final-Recipient: rfc822; " + fromEmail + "\r\n")
	if origID != "" {
		b.WriteString("Original-Message-ID: " + origID + "\r\n")
	}
	b.WriteString("Disposition: manual-action/MDN-sent-manually; displayed\r\n")
	b.WriteString("\r\n")
	b.WriteString("--" + boundary + "--\r\n")
	return []byte(b.String())
}
