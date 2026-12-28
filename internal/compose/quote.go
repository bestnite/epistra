package compose

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/emersion/go-message"
	gomsgmail "github.com/emersion/go-message/mail"
	"golang.org/x/net/html"

	"mail/internal/domain"
	"mail/internal/settings"
)

const (
	maxQuotedPartBytes     = 32 << 20
	maxQuotedMIMEParts     = 256
	maxQuotedRetainedBytes = 64 << 20
	maxQuotedUploadCount   = 64
)

type quoteUploadBudget struct {
	count int
	bytes int64
	limit int64
}

func (q *quoteUploadBudget) allow(size int64) bool {
	if q == nil {
		return true
	}
	if q.count >= maxQuotedUploadCount || q.bytes+size > q.limit {
		return false
	}
	q.count++
	q.bytes += size
	return true
}

// CreateFromMessage prefills a new server-side draft from a message or for a
// fresh compose. action is "new", "reply", "reply_all" or "forward"; mode is
// optional ("rich"/"plain", defaulting to the mailbox's compose.mode).
//
// For reply/reply_all/forward mailboxID may be omitted and is derived from the
// opaque messageID; it must match when both are supplied. For "new", messageID
// is ignored and mailboxID falls back to compose.defaultMailboxId; if neither
// yields a mailbox the call fails with a validation error on mailboxId.
func (s *Service) CreateFromMessage(ctx context.Context, mailboxID, messageID, action, mode string) (*domain.Draft, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	action = strings.ToLower(strings.TrimSpace(action))
	switch action {
	case ActionNew, ActionReply, ActionReplyAll, ActionForward:
	default:
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "action", Message: `must be "new", "reply", "reply_all" or "forward"`}}}
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "" && mode != ModeRich && mode != ModePlain {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mode", Message: `must be "rich" or "plain"`}}}
	}
	mailboxID = strings.TrimSpace(mailboxID)
	messageID = strings.TrimSpace(messageID)

	var providerID string
	if action == ActionNew {
		if mailboxID == "" {
			def, err := s.settingString(ctx, "", settings.KeyDefaultMailbox, "")
			if err != nil {
				return nil, err
			}
			mailboxID = strings.TrimSpace(def)
		}
		if mailboxID == "" {
			return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailbox selection is required"}}}
		}
	} else {
		if messageID == "" {
			return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "messageId", Message: "messageId is required"}}}
		}
		derivedMailbox, derivedProvider, err := domain.ParseMessageID(messageID)
		if err != nil {
			return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "messageId", Message: "invalid message id"}}}
		}
		if mailboxID != "" && mailboxID != derivedMailbox {
			return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailbox does not match the message"}}}
		}
		mailboxID = derivedMailbox
		providerID = derivedProvider
	}

	mb, err := s.lookupMailbox(ctx, mailboxID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailbox does not exist"}}}
		}
		return nil, err
	}
	if mode == "" {
		mode, err = s.defaultMode(ctx, mailboxID)
		if err != nil {
			return nil, err
		}
	}
	budgetBytes, _, err := s.uploadBudgetBytes(ctx, mailboxID)
	if err != nil {
		return nil, err
	}
	now := s.currentTime()
	draftID := domain.NewID("dr")

	var created []*domain.Upload
	cleanup := func() {
		s.cleanupUploads(context.WithoutCancel(ctx), created)
	}

	var (
		subject      string
		to, cc, bcc  []domain.Address
		inReplyTo    string
		references   string
		quoteHTML    string
		quoteText    string
		quoteInlines []string
		attachments  []string
	)

	if action != ActionNew {
		includeQuote := true
		if action == ActionReply || action == ActionReplyAll {
			includeQuote, err = s.settingBool(ctx, mailboxID, settings.KeyQuoteReplies, defaultQuoteReplies)
			if err != nil {
				return nil, err
			}
		}

		var in *incomingMessage
		if !includeQuote {
			// A quote-free reply only needs routing and threading headers.
			// Use complete locally stored original headers and fall back to
			// the regular fetch path when they are missing or insufficient.
			if local, ok := s.localIncomingHeaders(ctx, messageID, action); ok {
				in = local
			}
		}
		if in == nil {
			raw, rerr := s.incomingRaw(ctx, mb, messageID, providerID, action)
			if rerr != nil {
				return nil, rerr
			}
			parsed, parseErr := parseIncomingMessage(raw)
			if parseErr != nil {
				return nil, fmt.Errorf("parse incoming message: %w", domain.ErrInvalid)
			}
			in = parsed
		}

		ownEmails, err := s.ownAddressSet(ctx)
		if err != nil {
			return nil, err
		}
		subject = deriveSubject(in.Subject, action)
		to, cc, bcc = deriveRecipients(in, action, ownEmails)

		if action == ActionReply || action == ActionReplyAll {
			if in.MessageID != "" {
				inReplyTo = in.MessageID
				refs := strings.TrimSpace(in.References)
				if !containsMessageID(refs, in.MessageID) {
					if refs == "" {
						refs = in.MessageID
					} else {
						refs = refs + " " + in.MessageID
					}
				}
				references = refs
			} else {
				references = strings.TrimSpace(in.References)
			}
		}

		if includeQuote {
			q, qerr := s.buildQuote(ctx, mailboxID, draftID, action, mode, in, budgetBytes, now)
			if qerr != nil {
				cleanup()
				return nil, qerr
			}
			quoteHTML = q.HTML
			quoteText = q.Text
			quoteInlines = q.InlineUploadIDs
			if action == ActionForward {
				attachments = q.AttachmentIDs
			}
			created = append(created, q.CreatedUploads...)
		}
	}

	sigContent, sigInlines, sigUploads, auto, sErr := s.signatureForInsertion(ctx, mailboxID, draftID, mode, budgetBytes, now)
	created = append(created, sigUploads...)
	if sErr != nil {
		cleanup()
		return nil, sErr
	}
	bodyHTML, bodyText := composeBodyWithSignature(mode, "", "", sigContent, quoteHTML, quoteText)
	inlineIDs := dedupeStrings(append(append([]string{}, sigInlines...), quoteInlines...))
	in := DraftInput{
		MailboxID:       mailboxID,
		Mode:            mode,
		Subject:         subject,
		To:              to,
		Cc:              cc,
		Bcc:             bcc,
		InReplyTo:       inReplyTo,
		References:      references,
		BodyHTML:        bodyHTML,
		BodyText:        bodyText,
		QuoteHTML:       quoteHTML,
		QuoteText:       quoteText,
		InlineUploadIDs: inlineIDs,
		AttachmentIDs:   attachments,
		SignatureAuto:   auto,
	}
	d, err := s.buildDraft(ctx, mailboxID, draftID, 1, StatusDraft, now, now, nil, in, false)
	if err != nil {
		cleanup()
		return nil, err
	}
	if err := s.store.Drafts().CreateDraft(ctx, d); err != nil {
		cleanup()
		return nil, err
	}
	return d, nil
}

// forwardContentCache is the optional reader cache capability that returns
// bytes only when they are complete or explicitly safe to forward.
type forwardContentCache interface {
	CachedForward(ctx context.Context, messageID string) (raw []byte, ok bool, err error)
}

// incomingRaw resolves the MIME bytes used to prefill a draft. Reply and
// reply-all only need display content, so they reuse the reader body cache or
// a body-only provider fetch and never download ordinary attachments. Forward
// needs content that is complete or explicitly proven forward-safe; a legacy
// cache without CachedForward is only trusted when it reports full bytes.
func (s *Service) incomingRaw(ctx context.Context, mb *domain.Mailbox, messageID, providerID, action string) ([]byte, error) {
	if s.content != nil {
		if action == ActionForward {
			if fc, ok := s.content.(forwardContentCache); ok {
				raw, hit, cerr := fc.CachedForward(ctx, messageID)
				if cerr == nil && hit && len(raw) > 0 {
					return raw, nil
				}
			} else if raw, partial, ok, cerr := s.content.CachedRaw(ctx, messageID); cerr == nil && ok && len(raw) > 0 && !partial {
				return raw, nil
			}
		} else if raw, _, ok, cerr := s.content.CachedRaw(ctx, messageID); cerr == nil && ok && len(raw) > 0 {
			return raw, nil
		}
	}
	if s.providers == nil {
		return nil, fmt.Errorf("compose providers unavailable: %w", domain.ErrUnavailable)
	}
	prov, perr := s.providers.ForMailbox(ctx, mb)
	if perr != nil {
		return nil, xerr("provider", perr)
	}
	if prov == nil {
		return nil, fmt.Errorf("compose provider unavailable: %w", domain.ErrUnavailable)
	}
	defer prov.Close()
	if action != ActionForward {
		if bf, ok := prov.(domain.BodyFetcher); ok {
			bc, berr := bf.FetchBody(ctx, providerID)
			if berr == nil && len(bc.Raw) > 0 {
				return bc.Raw, nil
			}
			if berr != nil && !errors.Is(berr, domain.ErrUnsupported) {
				return nil, xerr("fetch message", berr)
			}
		}
	}
	raw, ferr := prov.FetchRaw(ctx, providerID)
	if ferr != nil {
		return nil, xerr("fetch message", ferr)
	}
	return raw, nil
}

// localIncomingHeaders parses only the stored original header block for a
// quote-free reply. Truncated, missing, unparseable or insufficient headers
// report false so the caller falls back to the provider.
func (s *Service) localIncomingHeaders(ctx context.Context, messageID, action string) (*incomingMessage, bool) {
	reader, ok := s.store.(domain.MessageHeaderReader)
	if !ok {
		return nil, false
	}
	raw, truncated, err := reader.GetMessageHeaders(ctx, messageID)
	if err != nil || truncated || len(bytes.TrimSpace(raw)) == 0 {
		return nil, false
	}
	msg, err := parseIncomingHeaders(raw)
	if err != nil {
		return nil, false
	}
	// Provider metadata can omit fields even when the stored block wasn't
	// truncated. Never guess the thread or recipients from a sparse block.
	if len(msg.From) == 0 || msg.Subject == "" || msg.MessageID == "" {
		return nil, false
	}
	if action == ActionReplyAll && len(msg.To) == 0 && len(msg.Cc) == 0 {
		return nil, false
	}
	return msg, true
}

func (s *Service) cleanupUploads(ctx context.Context, uploads []*domain.Upload) {
	if s.files == nil || s.store == nil {
		return
	}
	for _, u := range uploads {
		if u == nil {
			continue
		}
		_ = s.files.Delete(u.StorageKey)
		_ = s.store.Uploads().DeleteUpload(ctx, u.ID)
	}
}

// ownAddressSet returns normalized (lowercased) emails of every connected
// mailbox.
func (s *Service) ownAddressSet(ctx context.Context) (map[string]bool, error) {
	mailboxes, err := s.store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return nil, err
	}
	own := make(map[string]bool, len(mailboxes))
	for _, mb := range mailboxes {
		if norm, err := domain.NormalizeEmail(mb.Email); err == nil && norm != "" {
			own[norm] = true
		}
	}
	return own, nil
}

func addressKey(a domain.Address) string {
	if norm, err := domain.NormalizeEmail(a.Email); err == nil {
		return norm
	}
	return strings.ToLower(strings.TrimSpace(a.Email))
}

func containsMessageID(refs, id string) bool {
	for _, f := range strings.Fields(refs) {
		if f == id {
			return true
		}
	}
	return false
}

func deriveSubject(orig, action string) string {
	orig = domain.StripControlChars(orig)
	trimmed := strings.TrimSpace(orig)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	switch action {
	case ActionReply, ActionReplyAll:
		if strings.HasPrefix(lower, "re:") {
			return trimmed
		}
		return "Re: " + trimmed
	case ActionForward:
		if strings.HasPrefix(lower, "fwd:") || strings.HasPrefix(lower, "fw:") {
			return trimmed
		}
		return "Fwd: " + trimmed
	}
	return trimmed
}

// deriveRecipients implements DESIGN reply/reply-all/forward recipient rules.
// Reply-To is respected; Bcc is never auto-filled; reply-all de-duplicates and
// removes every connected mailbox address.
func deriveRecipients(in *incomingMessage, action string, own map[string]bool) (to, cc, bcc []domain.Address) {
	switch action {
	case ActionReply, ActionReplyAll:
		primary := in.ReplyTo
		if len(primary) == 0 {
			primary = in.From
		}
		primary = dedupeAddresses(primary, nil)
		if action == ActionReply {
			return primary, nil, nil
		}
		// reply_all
		seen := make(map[string]bool)
		for _, a := range primary {
			k := addressKey(a)
			if own[k] || seen[k] {
				continue
			}
			seen[k] = true
			to = append(to, a)
		}
		pool := make([]domain.Address, 0, len(in.To)+len(in.Cc))
		pool = append(pool, in.To...)
		pool = append(pool, in.Cc...)
		for _, a := range pool {
			k := addressKey(a)
			if k == "" || own[k] || seen[k] {
				continue
			}
			seen[k] = true
			cc = append(cc, a)
		}
		return to, cc, nil
	case ActionForward, ActionNew:
		return nil, nil, nil
	}
	return nil, nil, nil
}

func dedupeAddresses(in []domain.Address, seen map[string]bool) []domain.Address {
	if seen == nil {
		seen = make(map[string]bool)
	}
	out := make([]domain.Address, 0, len(in))
	for _, a := range in {
		k := addressKey(a)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, a)
	}
	return out
}

// Signature insertion -------------------------------------------------------

// signatureForInsertion loads the effective signature for the sending mailbox,
// snapshots its inline images into draft-owned uploads (rewriting
// data-upload-id references), and returns content in the draft's mode. auto
// is true only when a non-empty signature was inserted.
func (s *Service) signatureForInsertion(ctx context.Context, mailboxID, draftID, mode string, budgetBytes int64, now time.Time) (content string, inlineIDs []string, created []*domain.Upload, auto bool, err error) {
	cfg, err := s.signatureFor(ctx, mailboxID)
	if err != nil {
		return "", nil, nil, false, err
	}
	if cfg == nil {
		return "", nil, nil, false, nil
	}
	if mode == ModePlain {
		text := cfg.Text
		if strings.TrimSpace(text) == "" && strings.TrimSpace(cfg.HTML) != "" {
			text = plainFromHTML(cfg.HTML)
		}
		text = strings.TrimRight(normalizeNewlines(text), "\n")
		if strings.TrimSpace(text) == "" {
			return "", nil, nil, false, nil
		}
		return text, nil, nil, true, nil
	}
	raw := cfg.HTML
	if strings.TrimSpace(raw) == "" && strings.TrimSpace(cfg.Text) != "" {
		raw = textToHTML(cfg.Text)
	}
	sanitized := sanitizeRichHTML(raw)
	if sanitized == "" {
		return "", nil, nil, false, nil
	}
	root, err := parseHTMLFragment(sanitized)
	if err != nil {
		return "", nil, nil, false, fmt.Errorf("signature html: %w", domain.ErrInvalid)
	}
	var imgs []*html.Node
	walkHTML(root, func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "img" {
			imgs = append(imgs, n)
		}
	})
	var newIDs []string
	seen := make(map[string]string) // source upload id -> snapshot upload id
	for _, img := range imgs {
		alt := strings.TrimSpace(getAttr(img, "alt"))
		srcID := strings.TrimSpace(getAttr(img, "data-upload-id"))
		done := false
		if srcID != "" {
			if existingID, ok := seen[srcID]; ok {
				setAttr(img, "data-upload-id", existingID)
				if alt == "" {
					alt = "image"
				}
				setAttr(img, "alt", alt)
				done = true
			} else if u, gerr := s.store.Uploads().GetUpload(ctx, srcID); gerr == nil && u != nil {
				if u.Inline && isSafeInlineType(u.ContentType) && (u.MailboxID == mailboxID || u.MailboxID == GlobalMailbox) {
					data, rerr := s.readUploadBytes(u)
					if rerr == nil && int64(len(data)) <= budgetBytes {
						if ct, verr := validateInlineRaster(data); verr == nil {
							name := u.Filename
							if name == "" {
								name = "image"
							}
							snap, serr := s.storeUploadBytes(ctx, mailboxID, draftID, name, ct, data, true, now)
							if serr != nil {
								return "", nil, created, false, serr
							}
							created = append(created, snap)
							seen[srcID] = snap.ID
							newIDs = append(newIDs, snap.ID)
							setAttr(img, "data-upload-id", snap.ID)
							if alt == "" {
								alt = snap.Filename
							}
							setAttr(img, "alt", alt)
							done = true
						}
					}
				}
			} else if gerr != nil && !errors.Is(gerr, domain.ErrNotFound) {
				return "", nil, created, false, gerr
			}
		}
		if !done {
			if alt == "" {
				alt = "[image]"
			}
			replaceNodeWithText(img, alt)
		}
	}
	out, rerr := renderNodeChildren(root)
	if rerr != nil {
		return "", nil, created, false, rerr
	}
	if strings.TrimSpace(out) == "" {
		return "", nil, created, false, nil
	}
	out = `<div data-mail-signature="auto" class="mail-signature-block">` + out + `</div>`
	return out, dedupeStrings(newIDs), created, true, nil
}

// composeBodyWithSignature is the single body assembly rule shared by new
// drafts and message-prefilled drafts. Sections stay in document order:
// authored body, automatic signature, quoted content. Rich sections are
// separated by a newline and plain-text sections by a blank line. Caller HTML
// in plain mode is left untouched so validation still rejects it.
func composeBodyWithSignature(mode, bodyHTML, bodyText, sigContent, quoteHTML, quoteText string) (string, string) {
	if mode == ModePlain {
		out := bodyText
		for _, next := range []string{sigContent, quoteText} {
			if next == "" {
				continue
			}
			if out == "" {
				out = next
			} else {
				out = strings.TrimRight(out, "\n") + "\n\n" + next
			}
		}
		return bodyHTML, out
	}
	if isFullHTMLDocument(bodyHTML) {
		var sections []string
		for _, next := range []string{sigContent, quoteHTML} {
			if next != "" {
				sections = append(sections, next)
			}
		}
		if len(sections) == 0 {
			return bodyHTML, bodyText
		}
		return insertBeforeBodyClose(bodyHTML, strings.Join(sections, "\n")), bodyText
	}
	out := bodyHTML
	for _, next := range []string{sigContent, quoteHTML} {
		if next == "" {
			continue
		}
		if out == "" {
			out = next
		} else {
			out = strings.TrimRight(out, "\n") + "\n" + next
		}
	}
	return out, bodyText
}

var (
	bodyCloseRe = regexp.MustCompile(`(?i)</body\s*>`)
	htmlCloseRe = regexp.MustCompile(`(?i)</html\s*>`)
)

// insertBeforeBodyClose inserts extra into a full HTML document just before
// the closing </body> tag, preserving head/style and the rest of the document.
// It falls back to </html> and finally to the end of the document when the
// closing tags are missing. Tag matching is case-insensitive.
func insertBeforeBodyClose(doc, extra string) string {
	if loc := lastMatchIndex(bodyCloseRe, doc); loc != nil {
		return doc[:loc[0]] + "\n" + extra + doc[loc[0]:]
	}
	if loc := lastMatchIndex(htmlCloseRe, doc); loc != nil {
		return doc[:loc[0]] + "\n" + extra + doc[loc[0]:]
	}
	return strings.TrimRight(doc, "\n") + "\n" + extra
}

func lastMatchIndex(re *regexp.Regexp, s string) []int {
	all := re.FindAllStringIndex(s, -1)
	if len(all) == 0 {
		return nil
	}
	return all[len(all)-1]
}

// Quoting -------------------------------------------------------------------

type quoteOutput struct {
	HTML            string
	Text            string
	InlineUploadIDs []string
	AttachmentIDs   []string
	CreatedUploads  []*domain.Upload
}

func (s *Service) buildQuote(ctx context.Context, mailboxID, draftID, action, mode string, in *incomingMessage, budgetBytes int64, now time.Time) (*quoteOutput, error) {
	out := &quoteOutput{}
	uploads := &quoteUploadBudget{limit: budgetBytes}
	fromLabel := "the sender"
	if len(in.From) > 0 {
		fromLabel = formatAddress(in.From[0])
	}
	dateLabel := "an unknown date"
	if !in.Date.IsZero() {
		dateLabel = in.Date.Format(time.RFC1123Z)
	}
	attribution := "On " + dateLabel + ", " + fromLabel + " wrote:"
	if action == ActionForward {
		attribution = "Forwarded message:"
	}
	attribution = domain.StripControlChars(attribution)
	if r := []rune(attribution); len(r) > 300 {
		attribution = string(r[:300])
	}

	if mode == ModePlain {
		body := in.Text
		if strings.TrimSpace(body) == "" && strings.TrimSpace(in.HTML) != "" {
			body = plainFromHTML(in.HTML)
		}
		body = strings.TrimRight(normalizeNewlines(body), "\n")
		if strings.TrimSpace(body) == "" {
			body = "[message body unavailable]"
		}
		quoted := prefixLines(body, "> ")
		out.Text = attribution + "\n" + quoted
		if action == ActionForward {
			atts, created, aerr := s.forwardAttachments(ctx, mailboxID, draftID, in.Attachments, uploads, now)
			if aerr != nil {
				return nil, aerr
			}
			out.AttachmentIDs = atts
			out.CreatedUploads = created
		}
		return out, nil
	}

	// Rich quoting: import safe formatting, copy only valid embedded raster
	// images that are actually referenced, replace remote/missing images with
	// alt text, and fall back to readable text when HTML cannot be imported.
	var contentHTML string
	var plainText string
	if strings.TrimSpace(in.HTML) != "" {
		processed, copiedIDs, created, ierr := s.importQuotedHTML(ctx, mailboxID, draftID, in.HTML, in.InlineParts, uploads, now)
		if ierr != nil {
			return nil, ierr
		}
		sanitized := sanitizeRichHTML(processed)
		plainText = htmlToText(sanitized)
		if strings.TrimSpace(plainText) != "" || len(copiedIDs) > 0 {
			contentHTML = sanitized
			out.InlineUploadIDs = copiedIDs
			out.CreatedUploads = append(out.CreatedUploads, created...)
		}
	}
	if contentHTML == "" {
		text := in.Text
		if strings.TrimSpace(text) == "" && strings.TrimSpace(in.HTML) != "" {
			text = plainFromHTML(in.HTML)
		}
		text = strings.TrimRight(normalizeNewlines(text), "\n")
		if strings.TrimSpace(text) == "" {
			text = "[message body unavailable]"
		}
		contentHTML = textToHTML(text)
		plainText = text
	}
	out.HTML = "<p>" + escapeHTML(attribution) + "</p><blockquote>" + contentHTML + "</blockquote>"
	plainText = strings.TrimRight(normalizeNewlines(plainText), "\n")
	if strings.TrimSpace(plainText) == "" {
		plainText = "[message body unavailable]"
	}
	out.Text = attribution + "\n" + prefixLines(plainText, "> ")
	if action == ActionForward {
		atts, created, aerr := s.forwardAttachments(ctx, mailboxID, draftID, in.Attachments, uploads, now)
		if aerr != nil {
			return nil, aerr
		}
		out.AttachmentIDs = atts
		out.CreatedUploads = append(out.CreatedUploads, created...)
	}
	return out, nil
}

func escapeHTML(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	return r.Replace(s)
}

func formatAddress(a domain.Address) string {
	addrPart := (&mail.Address{Address: a.Email}).String()
	name := strings.TrimSpace(sanitizeHeaderText(a.Name))
	if name == "" {
		return addrPart
	}
	safe := true
	for _, r := range name {
		if r < 0x20 || r > 0x7e || strings.ContainsRune(`()<>[]:;@\\,."`, r) {
			safe = false
			break
		}
	}
	if safe {
		return name + " " + addrPart
	}
	return (&mail.Address{Name: name, Address: a.Email}).String()
}

// importQuotedHTML processes untrusted original HTML before sanitization. Only
// images with a cid: reference to a safe embedded raster part are copied into
// draft uploads and kept with data-upload-id; remote, data:, SVG or missing
// images are replaced with their alt text. No remote fetch is ever performed.
func (s *Service) importQuotedHTML(ctx context.Context, mailboxID, draftID, rawHTML string, inlineParts map[string]incomingAttachment, uploads *quoteUploadBudget, now time.Time) (string, []string, []*domain.Upload, error) {
	root, err := parseHTMLFragment(rawHTML)
	if err != nil {
		return escapeHTML(plainFromHTML(rawHTML)), nil, nil, nil
	}
	var imgs []*html.Node
	walkHTML(root, func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "img" {
			imgs = append(imgs, n)
		}
	})
	var copiedIDs []string
	var created []*domain.Upload
	copiedByCID := make(map[string]string)
	for _, img := range imgs {
		alt := strings.TrimSpace(getAttr(img, "alt"))
		src := strings.TrimSpace(getAttr(img, "src"))
		if strings.HasPrefix(strings.ToLower(src), "cid:") && inlineParts != nil {
			cid := strings.TrimSpace(src[4:])
			if unescaped, uerr := url.PathUnescape(cid); uerr == nil {
				cid = unescaped
			}
			key := normalizeCID(cid)
			if att, ok := inlineParts[key]; ok && len(att.Data) > 0 {
				if upID, seen := copiedByCID[key]; seen {
					img.Attr = []html.Attribute{{Key: "alt", Val: defaultAlt(alt, "image")}, {Key: "data-upload-id", Val: upID}}
					continue
				}
				if ct, verr := validateInlineRaster(att.Data); verr == nil && uploads.allow(int64(len(att.Data))) {
					name := sanitizeFilename(att.Filename)
					if name == "attachment" || name == "" {
						name = "image"
					}
					u, serr := s.storeUploadBytes(ctx, mailboxID, draftID, name, ct, att.Data, true, now)
					if serr != nil {
						s.cleanupUploads(context.WithoutCancel(ctx), created)
						return "", nil, nil, serr
					}
					created = append(created, u)
					copiedByCID[key] = u.ID
					copiedIDs = append(copiedIDs, u.ID)
					img.Attr = []html.Attribute{{Key: "alt", Val: defaultAlt(alt, u.Filename)}, {Key: "data-upload-id", Val: u.ID}}
					continue
				}
			}
		}
		// Remote, data-URI, invalid or missing embedded images become text.
		replaceNodeWithText(img, defaultAlt(alt, "[image]"))
	}
	out, rerr := renderNodeChildren(root)
	if rerr != nil {
		return "", copiedIDs, created, rerr
	}
	return out, dedupeStrings(copiedIDs), created, nil
}

func defaultAlt(alt, filename string) string {
	alt = strings.TrimSpace(alt)
	if alt != "" {
		return alt
	}
	if strings.TrimSpace(filename) != "" && filename != "image" {
		return filename
	}
	return "image"
}

func normalizeCID(cid string) string {
	cid = strings.TrimSpace(cid)
	cid = strings.TrimPrefix(cid, "<")
	cid = strings.TrimSuffix(cid, ">")
	return strings.ToLower(strings.TrimSpace(cid))
}

func (s *Service) forwardAttachments(ctx context.Context, mailboxID, draftID string, atts []incomingAttachment, uploads *quoteUploadBudget, now time.Time) ([]string, []*domain.Upload, error) {
	var ids []string
	var created []*domain.Upload
	for _, att := range atts {
		if len(att.Data) == 0 || !uploads.allow(int64(len(att.Data))) {
			continue
		}
		name := sanitizeFilename(att.Filename)
		ct := strings.TrimSpace(att.ContentType)
		if !strings.Contains(ct, "/") {
			ct = detectAttachmentContentType("", att.Data)
		}
		u, err := s.storeUploadBytes(ctx, mailboxID, draftID, name, ct, att.Data, false, now)
		if err != nil {
			s.cleanupUploads(context.WithoutCancel(ctx), created)
			return nil, nil, err
		}
		created = append(created, u)
		ids = append(ids, u.ID)
	}
	return ids, created, nil
}

// Incoming MIME parsing ------------------------------------------------------

type incomingAttachment struct {
	Data        []byte
	ContentType string
	Filename    string
	ContentID   string
}

type incomingMessage struct {
	Subject     string
	Date        time.Time
	From        []domain.Address
	ReplyTo     []domain.Address
	To          []domain.Address
	Cc          []domain.Address
	MessageID   string
	References  string
	HTML        string
	Text        string
	InlineParts map[string]incomingAttachment
	Attachments []incomingAttachment
}

type partHeaderLike interface {
	Get(string) string
	ContentType() (string, map[string]string, error)
	ContentDisposition() (string, map[string]string, error)
}

func convertAddressList(addrs []*mail.Address) []domain.Address {
	out := make([]domain.Address, 0, len(addrs))
	for _, a := range addrs {
		if a == nil {
			continue
		}
		parsed, err := domain.ParseAddress(a.String())
		if err != nil {
			if parsed2, err2 := domain.ParseAddress(a.Address); err2 == nil {
				parsed = parsed2
			} else {
				continue
			}
		}
		out = append(out, parsed)
	}
	return out
}

func parseIncomingMessage(raw []byte) (*incomingMessage, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty message")
	}
	mr, err := gomsgmail.CreateReader(bytes.NewReader(raw))
	if err != nil && mr == nil {
		return nil, err
	}
	defer mr.Close()
	msg := &incomingMessage{InlineParts: make(map[string]incomingAttachment)}
	readIncomingHeaders(msg, &mr.Header)
	parts := 0
	retained := 0

	for {
		if parts >= maxQuotedMIMEParts {
			break
		}
		part, nerr := mr.NextPart()
		if nerr == io.EOF {
			break
		}
		if part == nil {
			if nerr != nil && !message.IsUnknownCharset(nerr) {
				break
			}
			break
		}
		parts++
		// Unknown charset errors still return a readable Part.
		data, rerr := readLimited(part.Body, maxQuotedPartBytes)
		if rerr != nil {
			continue
		}
		if retained+len(data) > maxQuotedRetainedBytes {
			continue
		}
		retained += len(data)
		ph, ok := part.Header.(partHeaderLike)
		if !ok {
			continue
		}
		ct, ctParams, _ := ph.ContentType()
		ct = strings.ToLower(strings.TrimSpace(ct))
		disp, dispParams, _ := ph.ContentDisposition()
		disp = strings.ToLower(strings.TrimSpace(disp))
		filename := strings.TrimSpace(dispParams["filename"])
		if filename == "" {
			filename = strings.TrimSpace(ctParams["name"])
		}
		filename = sanitizeFilename(filename)
		cidRaw := strings.TrimSpace(part.Header.Get("Content-Id"))
		cid := normalizeCID(cidRaw)
		isAttachment := disp == "attachment"
		switch {
		case strings.HasPrefix(ct, "text/html") && !isAttachment:
			if msg.HTML == "" {
				msg.HTML = string(data)
			}
		case strings.HasPrefix(ct, "text/plain") && !isAttachment:
			if msg.Text == "" {
				msg.Text = string(data)
			}
		case strings.HasPrefix(ct, "image/") && cid != "" && !isAttachment:
			msg.InlineParts[cid] = incomingAttachment{Data: data, ContentType: ct, Filename: filename, ContentID: cidRaw}
		case isAttachment || filename != "":
			if filename == "" {
				filename = "attachment"
			}
			msg.Attachments = append(msg.Attachments, incomingAttachment{Data: data, ContentType: ct, Filename: filename, ContentID: cidRaw})
		}
	}
	return msg, nil
}

// parseIncomingHeaders parses only an RFC 5322 header block. It must never be
// used for quoting, because no message body is read.
func parseIncomingHeaders(raw []byte) (*incomingMessage, error) {
	block := bytes.TrimRight(raw, "\r\n")
	if len(block) == 0 || !bytes.Contains(block, []byte(":")) {
		return nil, errors.New("invalid header block")
	}
	sep := "\n\n"
	if bytes.Contains(block, []byte("\r\n")) {
		sep = "\r\n\r\n"
	}
	data := make([]byte, 0, len(block)+len(sep))
	data = append(data, block...)
	data = append(data, sep...)
	mr, err := gomsgmail.CreateReader(bytes.NewReader(data))
	if err != nil && mr == nil {
		return nil, err
	}
	defer mr.Close()
	msg := &incomingMessage{}
	readIncomingHeaders(msg, &mr.Header)
	if (mr.Header.Get("Reply-To") != "" && len(msg.ReplyTo) == 0) ||
		(mr.Header.Get("To") != "" && len(msg.To) == 0) ||
		(mr.Header.Get("Cc") != "" && len(msg.Cc) == 0) {
		return nil, errors.New("incomplete address headers")
	}
	return msg, nil
}

func readIncomingHeaders(msg *incomingMessage, h *gomsgmail.Header) {
	if subj, serr := h.Subject(); serr == nil {
		msg.Subject = domain.StripControlChars(subj)
	} else {
		msg.Subject = domain.StripControlChars(h.Get("Subject"))
	}
	if d, derr := h.Date(); derr == nil {
		msg.Date = d
	}
	if from, ferr := h.AddressList("From"); ferr == nil {
		msg.From = convertAddressList(from)
	}
	if rt, rerr := h.AddressList("Reply-To"); rerr == nil {
		msg.ReplyTo = convertAddressList(rt)
	}
	if to, terr := h.AddressList("To"); terr == nil {
		msg.To = convertAddressList(to)
	}
	if cc, cerr := h.AddressList("Cc"); cerr == nil {
		msg.Cc = convertAddressList(cc)
	}
	if id, ierr := h.MessageID(); ierr == nil && strings.TrimSpace(id) != "" {
		msg.MessageID = "<" + domain.StripControlChars(strings.TrimSpace(strings.Trim(id, "<>"))) + ">"
	}
	if refs, rferr := h.MsgIDList("References"); rferr == nil && len(refs) > 0 {
		parts := make([]string, 0, len(refs))
		for _, id := range refs {
			id = domain.StripControlChars(strings.TrimSpace(strings.Trim(id, "<>")))
			if id != "" {
				parts = append(parts, "<"+id+">")
			}
		}
		msg.References = strings.Join(parts, " ")
	} else if rawRefs := h.Get("References"); rawRefs != "" {
		msg.References = domain.StripControlChars(rawRefs)
	}
}

func readLimited(r io.Reader, max int64) ([]byte, error) {
	if r == nil {
		return nil, errors.New("nil body")
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(r, max))
	if err != nil {
		return nil, err
	}
	if n >= max {
		// Avoid pulling unbounded data; truncate oversized parts.
		return buf.Bytes(), nil
	}
	return buf.Bytes(), nil
}

// CreateUnsubscribeDraft creates a plain-text, unsigned draft for a mailto:
// list-unsubscribe command. Exactly one recipient is accepted; header
// injection, hidden recipients and attachments/quotes/signatures are rejected.
func (s *Service) CreateUnsubscribeDraft(ctx context.Context, mailboxID, recipient, subject, body string) (draftID string, err error) {
	if err := s.requireStore(); err != nil {
		return "", err
	}
	mailboxID = strings.TrimSpace(mailboxID)
	if mailboxID == "" {
		return "", &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailboxId is required"}}}
	}
	fe := &fieldErrors{}
	if _, lerr := s.lookupMailbox(ctx, mailboxID); lerr != nil {
		if errors.Is(lerr, domain.ErrNotFound) {
			fe.add("mailboxId", "mailbox does not exist")
		} else {
			return "", lerr
		}
	}
	recipient = strings.TrimSpace(recipient)
	if recipient == "" {
		fe.add("recipient", "recipient is required")
	} else if hasHeaderControl(recipient) {
		fe.add("recipient", "must not contain control characters or line breaks")
	} else {
		// Reject comma-separated / multiple address lists and angle-bracket
		// smuggling beyond a single parsed mailbox.
		if list, perr := (&mail.AddressParser{}).ParseList(recipient); perr != nil || len(list) != 1 {
			fe.add("recipient", "exactly one valid recipient is required")
		} else if strings.ContainsAny(recipient, "\r\n") {
			fe.add("recipient", "must not contain control characters")
		}
	}
	if hasHeaderControl(subject) {
		fe.add("subject", "must not contain control characters or line breaks")
	}
	if strings.ContainsRune(body, 0) {
		fe.add("body", "must not contain NUL characters")
	}
	if fe.len() > 0 {
		return "", fe.err()
	}
	parsed, perr := domain.ParseAddress(recipient)
	if perr != nil {
		return "", &domain.ValidationError{Fields: []domain.FieldError{{Field: "recipient", Message: "invalid recipient address"}}}
	}
	now := s.currentTime()
	id := domain.NewID("dr")
	d := &domain.Draft{
		ID:               id,
		MailboxID:        mailboxID,
		Version:          1,
		Mode:             ModePlain,
		Subject:          subject,
		To:               []domain.Address{parsed},
		BodyText:         normalizeNewlines(body),
		Status:           StatusDraft,
		SignatureAuto:    false,
		UnsubscribeDraft: true,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if err := s.store.Drafts().CreateDraft(ctx, d); err != nil {
		return "", err
	}
	return id, nil
}
