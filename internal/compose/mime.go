package compose

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/html"

	"mail/internal/domain"
)

// Conservative provider encoded-message limits checked before recording a
// pending attempt. Gmail accepts a 25 MiB raw RFC 5322 message; Graph raw
// submission is bounded to a 4 MiB request, so compose conservatively caps the
// raw message at 3 MiB (4 MiB base64 request limit); IMAP/SMTP defaults to 25 MiB.
const (
	GmailMaxRawBytes   int64 = 25 * 1024 * 1024
	GraphMaxRawBytes   int64 = 3 * 1024 * 1024 // 3 MiB raw (4 MiB base64 request limit)
	DefaultMaxRawBytes int64 = 25 * 1024 * 1024
)

// MaxRawBytesForProvider returns the encoded raw message size limit applied
// before an attempt is recorded.
func MaxRawBytesForProvider(kind domain.ProviderKind) int64 {
	switch kind {
	case domain.ProviderGmail:
		return GmailMaxRawBytes
	case domain.ProviderGraph:
		return GraphMaxRawBytes
	default:
		return DefaultMaxRawBytes
	}
}

// FrozenMessage is the immutable submission snapshot stored in
// SendAttempt.Frozen. Raw is base64-encoded automatically by encoding/json.
// Bcc is held here for the provider envelope and never appears as a raw header.
type FrozenMessage struct {
	MailboxID           string           `json:"mailboxId"`
	From                domain.Address   `json:"from"`
	To                  []domain.Address `json:"to,omitempty"`
	Cc                  []domain.Address `json:"cc,omitempty"`
	Bcc                 []domain.Address `json:"bcc,omitempty"`
	ReplyTo             string           `json:"replyTo,omitempty"`
	Subject             string           `json:"subject"`
	MessageID           string           `json:"messageId"`
	Raw                 []byte           `json:"raw"`
	DirectTo            []string         `json:"directTo,omitempty"`
	SentFolderHint      string           `json:"sentFolderHint,omitempty"`
	InlineUploadIDs     []string         `json:"inlineUploadIds,omitempty"`
	AttachmentUploadIDs []string         `json:"attachmentUploadIds,omitempty"`
}

// Outgoing converts the frozen snapshot into the provider submission contract.
func (f *FrozenMessage) Outgoing() domain.OutgoingMessage {
	return domain.OutgoingMessage{
		MailboxID:      f.MailboxID,
		From:           f.From,
		To:             f.To,
		Cc:             f.Cc,
		Bcc:            f.Bcc,
		ReplyTo:        f.ReplyTo,
		Subject:        f.Subject,
		Raw:            f.Raw,
		MessageID:      f.MessageID,
		SentFolderHint: f.SentFolderHint,
		DirectTo:       f.DirectTo,
	}
}

type builtMessage struct {
	frozen FrozenMessage
}

type headerKV struct {
	name  string
	value string
}

type mimePart struct {
	header textproto.MIMEHeader
	body   []byte
}

func newMimePart(contentType, cte string) mimePart {
	h := textproto.MIMEHeader{}
	h.Set("Content-Type", contentType)
	if cte != "" {
		h.Set("Content-Transfer-Encoding", cte)
	}
	return mimePart{header: h}
}

func renderMultipart(subtype string, parts []mimePart) (string, []byte, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, p := range parts {
		pw, err := mw.CreatePart(p.header)
		if err != nil {
			return "", nil, err
		}
		if _, err := pw.Write(p.body); err != nil {
			return "", nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return "", nil, err
	}
	ct := fmt.Sprintf("multipart/%s; boundary=%q", subtype, mw.Boundary())
	return ct, buf.Bytes(), nil
}

func encodeQuotedPrintable(text string) []byte {
	var buf bytes.Buffer
	w := quotedprintable.NewWriter(&buf)
	_, _ = io.WriteString(w, normalizeNewlines(text))
	_ = w.Close()
	out := buf.Bytes()
	if len(out) == 0 {
		return out
	}
	if !bytes.HasSuffix(out, []byte("\r\n")) {
		out = append(out, '\r', '\n')
	}
	return out
}

func encodeBase64MIME(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	enc := base64.StdEncoding.EncodeToString(data)
	var b strings.Builder
	b.Grow(len(enc) + len(enc)/76*2 + 2)
	for i := 0; i < len(enc); i += 76 {
		end := i + 76
		if end > len(enc) {
			end = len(enc)
		}
		b.WriteString(enc[i:end])
		b.WriteString("\r\n")
	}
	return []byte(b.String())
}

func textMimePart(contentType, text string) mimePart {
	p := newMimePart(contentType+"; charset=utf-8", "quoted-printable")
	p.body = encodeQuotedPrintable(text)
	return p
}

func attachmentMimePart(u *domain.Upload, data []byte) mimePart {
	ct := strings.TrimSpace(u.ContentType)
	if ct == "" {
		ct = "application/octet-stream"
	}
	name := sanitizeFilename(u.Filename)
	if name == "attachment" && u.Filename != "" {
		name = sanitizeFilename(u.Filename)
	}
	p := newMimePart(ct, "base64")
	p.header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	p.body = encodeBase64MIME(data)
	return p
}

func inlineImagePart(u *domain.Upload, ct string, cid string, data []byte) mimePart {
	name := sanitizeFilename(u.Filename)
	p := newMimePart(ct, "base64")
	p.header.Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": name}))
	p.header.Set("Content-ID", "<"+cid+">")
	p.body = encodeBase64MIME(data)
	return p
}

func cidDomainFor(mb *domain.Mailbox) string {
	if mb != nil {
		if d := domain.DomainOfEmail(mb.Email); d != "" {
			return d
		}
	}
	return "mail.local"
}

func newOutgoingMessageID(from domain.Address) string {
	domainPart := "mail.local"
	if d := domain.DomainOfEmail(from.Email); d != "" {
		domainPart = d
	}
	return "<msg_" + domain.RandomToken(16) + "@" + domainPart + ">"
}

func mailboxFromAddress(mb *domain.Mailbox) (domain.Address, error) {
	if mb == nil {
		return domain.Address{}, fmt.Errorf("mailbox missing: %w", domain.ErrInvalid)
	}
	parsed, err := domain.ParseAddress(mb.Email)
	if err != nil {
		return domain.Address{}, fmt.Errorf("mailbox sender address invalid: %w", domain.ErrInvalid)
	}
	name := strings.TrimSpace(mb.DisplayName)
	if hasHeaderControl(name) {
		name = ""
	}
	return domain.Address{Name: name, Email: parsed.Email}, nil
}

// buildOutgoingMessage validates referenced uploads against current storage and
// renders the exact outgoing RFC 5322 message for a draft revision. Rich mode
// produces multipart/alternative (plain first, then HTML or related{HTML,
// inline images}) wrapped in multipart/mixed when ordinary attachments exist.
// Plain mode produces text/plain only plus ordinary attachments. Bcc is never
// written into raw headers.
func (s *Service) buildOutgoingMessage(ctx context.Context, mb *domain.Mailbox, draft *domain.Draft, now time.Time) (*builtMessage, error) {
	if err := s.requireFiles(); err != nil {
		return nil, err
	}
	from, err := mailboxFromAddress(mb)
	if err != nil {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailbox sender address is not valid"}}}
	}
	if from, err = applyDraftFrom(from, draft); err != nil {
		return nil, err
	}
	priority, priorityOK := normalizePriority(draft.Priority)
	if !priorityOK {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "priority", Message: `must be "normal", "high" or "low"`}}}
	}

	// Resolve every referenced upload first. Referenced inline images come from
	// the HTML data-upload-id attributes plus InlineUploadIDs; attachments from
	// AttachmentIDs.
	uploads := make(map[string]*domain.Upload)
	var referenced []string
	attachmentIDs := dedupeStrings(draft.AttachmentIDs)
	if draft.Mode != ModePlain {
		inlineRefs := dedupeStrings(append(append([]string{}, draft.InlineUploadIDs...), htmlUploadIDs(draft.BodyHTML)...))
		for _, uid := range inlineRefs {
			u, err := s.resolveUpload(ctx, mb.ID, uid, true, "inlineUploadIds")
			if err != nil {
				return nil, err
			}
			uploads[uid] = u
			referenced = append(referenced, uid)
		}
	}
	for _, uid := range attachmentIDs {
		u, err := s.resolveUpload(ctx, mb.ID, uid, false, "attachmentIds")
		if err != nil {
			return nil, err
		}
		uploads[uid] = u
		referenced = append(referenced, uid)
	}
	referenced = dedupeStrings(referenced)

	var topCT string
	var topBody []byte
	var topCTE string
	var inlineUsed []string

	if draft.Mode == ModePlain {
		text := normalizeNewlines(draft.BodyText)
		textPart := textMimePart("text/plain", text)
		attParts := make([]mimePart, 0, len(attachmentIDs))
		for _, uid := range attachmentIDs {
			u := uploads[uid]
			data, rerr := s.readUploadBytes(u)
			if rerr != nil {
				return nil, rerr
			}
			attParts = append(attParts, attachmentMimePart(u, data))
		}
		if len(attParts) > 0 {
			parts := append([]mimePart{textPart}, attParts...)
			ct, body, rerr := renderMultipart("mixed", parts)
			if rerr != nil {
				return nil, rerr
			}
			topCT, topBody = ct, body
		} else {
			topCT, topBody, topCTE = "text/plain; charset=utf-8", textPart.body, "quoted-printable"
		}
	} else {
		rawHTML := draft.BodyHTML
		if strings.TrimSpace(rawHTML) == "" && strings.TrimSpace(draft.BodyText) != "" {
			rawHTML = textToHTML(draft.BodyText)
		}
		cidDomain := cidDomainFor(mb)
		cidByUpload := make(map[string]string)
		orderedInline := make([]string, 0)
		nextCID := func(uid string) string {
			cid, ok := cidByUpload[uid]
			if !ok {
				cid = "up-" + domain.RandomToken(12) + "@" + cidDomain
				cidByUpload[uid] = cid
				orderedInline = append(orderedInline, uid)
			}
			return cid
		}
		var htmlOut string
		var rerr error
		if isFullHTMLDocument(rawHTML) {
			// Complete HTML documents keep their doctype, head/style and authored
			// markup; only images carrying a valid upload reference become cid:
			// parts. No fragment sanitizer runs on this branch.
			doc, perr := parseHTMLDocument(rawHTML)
			if perr != nil {
				return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "bodyHtml", Message: "HTML body could not be parsed"}}}
			}
			var imgs []*html.Node
			walkHTML(doc, func(n *html.Node) {
				if n.Type == html.ElementNode && n.Data == "img" {
					imgs = append(imgs, n)
				}
			})
			for _, img := range imgs {
				uid := strings.TrimSpace(getAttr(img, "data-upload-id"))
				if uid == "" {
					// Ordinary images in a complete document are left untouched.
					continue
				}
				alt := strings.TrimSpace(getAttr(img, "alt"))
				u := uploads[uid]
				if u == nil || !u.Inline || !isSafeInlineType(u.ContentType) {
					replaceNodeWithText(img, defaultAlt(alt, "[image]"))
					continue
				}
				cid := nextCID(uid)
				removeAttr(img, "data-upload-id")
				setAttr(img, "src", "cid:"+cid)
				if alt == "" {
					setAttr(img, "alt", defaultAlt(alt, u.Filename))
				}
			}
			htmlOut, rerr = renderHTMLDocument(rawHTML, doc)
			if rerr != nil {
				return nil, rerr
			}
			htmlOut = strings.TrimSpace(htmlOut)
		} else {
			sanitized := sanitizeRichHTML(rawHTML)
			root, perr := parseHTMLFragment(sanitized)
			if perr != nil {
				return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "bodyHtml", Message: "HTML body could not be parsed"}}}
			}
			var imgs []*html.Node
			walkHTML(root, func(n *html.Node) {
				if n.Type == html.ElementNode && n.Data == "img" {
					imgs = append(imgs, n)
				}
			})
			for _, img := range imgs {
				uid := strings.TrimSpace(getAttr(img, "data-upload-id"))
				alt := strings.TrimSpace(getAttr(img, "alt"))
				u := uploads[uid]
				if uid == "" || u == nil || !u.Inline || !isSafeInlineType(u.ContentType) {
					replaceNodeWithText(img, defaultAlt(alt, "[image]"))
					continue
				}
				cid := nextCID(uid)
				img.Attr = []html.Attribute{
					{Key: "src", Val: "cid:" + cid},
					{Key: "alt", Val: defaultAlt(alt, u.Filename)},
				}
			}
			htmlOut, rerr = renderNodeChildren(root)
			if rerr != nil {
				return nil, rerr
			}
			htmlOut = strings.TrimSpace(htmlOut)
		}
		textOut := htmlToText(htmlOut)
		textPart := textMimePart("text/plain", textOut)
		htmlPart := textMimePart("text/html", htmlOut)

		var altCT string
		var altBody []byte
		if len(orderedInline) > 0 {
			relatedParts := make([]mimePart, 0, len(orderedInline)+1)
			relatedParts = append(relatedParts, htmlPart)
			for _, uid := range orderedInline {
				u := uploads[uid]
				data, rerr := s.readUploadBytes(u)
				if rerr != nil {
					return nil, rerr
				}
				ct, verr := validateInlineRaster(data)
				if verr != nil {
					return nil, &UploadRefError{Reason: ErrUploadFailed, UploadIDs: []string{uid}, Field: "inlineUploadIds", Detail: "stored inline image is invalid"}
				}
				relatedParts = append(relatedParts, inlineImagePart(u, ct, cidByUpload[uid], data))
			}
			relCT, relBody, rerr := renderMultipart("related", relatedParts)
			if rerr != nil {
				return nil, rerr
			}
			altCT, altBody, rerr = renderMultipart("alternative", []mimePart{
				textPart,
				{header: textproto.MIMEHeader{"Content-Type": {relCT}}, body: relBody},
			})
			if rerr != nil {
				return nil, rerr
			}
			inlineUsed = orderedInline
		} else {
			altCT, altBody, rerr = renderMultipart("alternative", []mimePart{textPart, htmlPart})
			if rerr != nil {
				return nil, rerr
			}
		}

		attParts := make([]mimePart, 0, len(attachmentIDs))
		for _, uid := range attachmentIDs {
			u := uploads[uid]
			data, rerr := s.readUploadBytes(u)
			if rerr != nil {
				return nil, rerr
			}
			attParts = append(attParts, attachmentMimePart(u, data))
		}
		if len(attParts) > 0 {
			parts := append([]mimePart{{header: textproto.MIMEHeader{"Content-Type": {altCT}}, body: altBody}}, attParts...)
			ct, body, rerr := renderMultipart("mixed", parts)
			if rerr != nil {
				return nil, rerr
			}
			topCT, topBody = ct, body
		} else {
			topCT, topBody = altCT, altBody
		}
	}

	messageID := newOutgoingMessageID(from)
	headers := []headerKV{
		{"From", formatAddress(from)},
	}
	if len(draft.To) > 0 {
		headers = append(headers, headerKV{"To", formatAddressList(draft.To)})
	}
	if len(draft.Cc) > 0 {
		headers = append(headers, headerKV{"Cc", formatAddressList(draft.Cc)})
	}
	if strings.TrimSpace(draft.ReplyTo) != "" {
		parsed, rerr := domain.ParseAddress(strings.TrimSpace(draft.ReplyTo))
		if rerr != nil {
			return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "replyTo", Message: "invalid address"}}}
		}
		headers = append(headers, headerKV{"Reply-To", formatAddress(parsed)})
	}
	if draft.RequestReceipt {
		headers = append(headers, headerKV{"Disposition-Notification-To", formatAddress(from)})
	}
	switch priority {
	case "high":
		headers = append(headers,
			headerKV{"X-Priority", "1 (Highest)"},
			headerKV{"Importance", "High"},
		)
	case "low":
		headers = append(headers,
			headerKV{"X-Priority", "5 (Lowest)"},
			headerKV{"Importance", "Low"},
		)
	}
	headers = append(headers, headerKV{"Subject", encodeHeaderText(sanitizeHeaderText(draft.Subject))})
	headers = append(headers, headerKV{"Date", now.UTC().Format(time.RFC1123Z)})
	headers = append(headers, headerKV{"Message-ID", messageID})
	if v := sanitizeHeaderText(strings.TrimSpace(draft.InReplyTo)); v != "" {
		headers = append(headers, headerKV{"In-Reply-To", encodeHeaderText(v)})
	}
	if v := sanitizeHeaderText(strings.TrimSpace(draft.References)); v != "" {
		headers = append(headers, headerKV{"References", encodeHeaderText(v)})
	}
	headers = append(headers, headerKV{"MIME-Version", "1.0"})
	headers = append(headers, headerKV{"Content-Type", topCT})
	if topCTE != "" {
		headers = append(headers, headerKV{"Content-Transfer-Encoding", topCTE})
	}

	var msg bytes.Buffer
	for _, h := range headers {
		writeMIMEHeader(&msg, h.name, h.value)
	}
	msg.WriteString("\r\n")
	msg.Write(topBody)
	if !bytes.HasSuffix(topBody, []byte("\r\n")) {
		msg.WriteString("\r\n")
	}

	frozen := FrozenMessage{
		MailboxID:           mb.ID,
		From:                from,
		To:                  cloneAddresses(draft.To),
		Cc:                  cloneAddresses(draft.Cc),
		Bcc:                 cloneAddresses(draft.Bcc),
		ReplyTo:             strings.TrimSpace(draft.ReplyTo),
		Subject:             draft.Subject,
		MessageID:           messageID,
		Raw:                 msg.Bytes(),
		InlineUploadIDs:     inlineUsed,
		AttachmentUploadIDs: attachmentIDs,
	}
	return &builtMessage{frozen: frozen}, nil
}

func cloneAddresses(in []domain.Address) []domain.Address {
	if len(in) == 0 {
		return nil
	}
	return append([]domain.Address(nil), in...)
}

func formatAddressList(list []domain.Address) string {
	parts := make([]string, 0, len(list))
	for _, a := range list {
		parts = append(parts, formatAddress(a))
	}
	return strings.Join(parts, ", ")
}

func sanitizeHeaderText(s string) string {
	s = strings.NewReplacer("\r", " ", "\n", " ", "\x00", "").Replace(s)
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 && r != '\t' || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// encodeHeaderText RFC 2047 encodes non-ASCII header text using Q encoding.
func encodeHeaderText(s string) string {
	if s == "" {
		return ""
	}
	return mime.QEncoding.Encode("UTF-8", sanitizeHeaderText(s))
}

// writeMIMEHeader folds a header value at spaces to stay near 78 columns.
func writeMIMEHeader(b *bytes.Buffer, name, value string) {
	if value == "" {
		b.WriteString(name)
		b.WriteString(":\r\n")
		return
	}
	prefix := name + ": "
	const maxLen = 78
	words := strings.Split(value, " ")
	line := prefix
	wroteAny := false
	for _, w := range words {
		if !wroteAny {
			line += w
			wroteAny = true
			continue
		}
		if len(line)+1+len(w) > maxLen && len(line) > len(prefix) {
			b.WriteString(strings.TrimRight(line, " "))
			b.WriteString("\r\n")
			line = " " + w
		} else {
			line += " " + w
		}
	}
	b.WriteString(strings.TrimRight(line, " "))
	b.WriteString("\r\n")
}

// checkEncodedSize enforces the conservative provider encoded-size limit.
func checkEncodedSize(kind domain.ProviderKind, raw []byte) error {
	limit := MaxRawBytesForProvider(kind)
	if int64(len(raw)) > limit {
		return &TooLargeError{
			LimitBytes: limit,
			Detail:     fmt.Sprintf("encoded message exceeds provider limit of %d bytes", limit),
		}
	}
	return nil
}

// sortedFailedRecipients returns failed recipient addresses deterministically
// for partial retries.
func sortedFailedRecipients(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for addr := range m {
		out = append(out, addr)
	}
	sort.Strings(out)
	return out
}
