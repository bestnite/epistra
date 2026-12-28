package gmail

import (
	"context"
	"encoding/base64"
	"fmt"
	"mime"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"mail/internal/domain"
	"mail/internal/mail/bodyfmt"
	"mail/internal/mail/idlewatch"
)

var cidPattern = regexp.MustCompile(`(?i)cid:([^"'\s>)<>]+)`)

const attachmentFetchConcurrency = 4

func decodeBase64URL(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if b, err := base64.RawURLEncoding.DecodeString(raw); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(raw)
}

func gmailHeaderValue(headers []gmailHeader, name string) string {
	for _, h := range headers {
		if strings.EqualFold(strings.TrimSpace(h.Name), name) {
			return singleLine(h.Value)
		}
	}
	return ""
}

func gmailDisposition(part *gmailPart) string {
	raw := gmailHeaderValue(part.Headers, "Content-Disposition")
	if raw == "" {
		return ""
	}
	disp, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(raw))
	}
	return strings.ToLower(strings.TrimSpace(disp))
}

func gmailContentType(part *gmailPart) string {
	ct := gmailHeaderValue(part.Headers, "Content-Type")
	if ct == "" {
		ct = strings.TrimSpace(part.MimeType)
	}
	if ct == "" {
		ct = "text/plain"
	}
	if strings.HasPrefix(strings.ToLower(ct), "text/") {
		if mediaType, params, err := mime.ParseMediaType(ct); err == nil {
			if params["charset"] == "" {
				return mime.FormatMediaType(mediaType, map[string]string{"charset": "utf-8"})
			}
		}
	}
	return ct
}

func isGmailBodyPart(part *gmailPart) bool {
	if part == nil {
		return false
	}
	mt := strings.ToLower(strings.TrimSpace(part.MimeType))
	if mt != "text/plain" && mt != "text/html" {
		return false
	}
	if strings.TrimSpace(part.Filename) != "" || gmailDisposition(part) == "attachment" {
		return false
	}
	return true
}

// Collect all display leaves, but do not treat the contents of an attached
// message or an unknown container as a substitute for the container itself.
func collectGmailParts(part *gmailPart, out *[]*gmailPart) (bodyOnly bool) {
	if len(part.Parts) == 0 {
		*out = append(*out, part)
		return isGmailBodyPart(part)
	}
	switch strings.ToLower(strings.TrimSpace(part.MimeType)) {
	case "multipart/alternative", "multipart/mixed":
		bodyOnly = part.Filename == "" && part.Body.AttachmentID == "" && gmailDisposition(part) == ""
	}
	for i := range part.Parts {
		if !collectGmailParts(&part.Parts[i], out) {
			bodyOnly = false
		}
	}
	return bodyOnly
}

func referencedCIDs(html string) map[string]bool {
	out := map[string]bool{}
	for _, m := range cidPattern.FindAllStringSubmatch(html, -1) {
		cid := strings.TrimSpace(m[1])
		if u, err := url.PathUnescape(cid); err == nil {
			cid = u
		}
		cid = strings.TrimPrefix(strings.TrimSuffix(cid, ">"), "<")
		if cid != "" {
			out[strings.ToLower(cid)] = true
		}
	}
	return out
}

func (p *Provider) fetchAttachmentBytes(ctx context.Context, messageID, attachmentID string) ([]byte, error) {
	var resp struct {
		Data string `json:"data"`
		Size int64  `json:"size"`
	}
	path := "/users/me/messages/" + url.PathEscape(messageID) + "/attachments/" + url.PathEscape(attachmentID)
	if err := p.doGETJSON(ctx, path, nil, &resp); err != nil {
		return nil, err
	}
	data, err := decodeBase64URL(resp.Data)
	if err != nil {
		return nil, fmt.Errorf("%w: gmail attachment encoding is invalid", domain.ErrUnavailable)
	}
	return data, nil
}

type inlineFetchResult struct {
	data []byte
	ok   bool
}

const (
	// Above either threshold, one format=raw request is cheaper and safer than
	// issuing a Gmail attachment GET per inline part.
	maxInlineFetchParts    = 16
	maxInlineFetchEstimate = 8 << 20
)

func (p *Provider) fetchInlineAttachments(ctx context.Context, messageID string, parts []*gmailPart, maxTotalBytes int64) []inlineFetchResult {
	results := make([]inlineFetchResult, len(parts))
	if len(parts) == 0 {
		return results
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		totalMu sync.Mutex
		total   int64
	)
	sem := make(chan struct{}, attachmentFetchConcurrency)
	var wg sync.WaitGroup
	for i, part := range parts {
		wg.Add(1)
		go func(i int, part *gmailPart) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-cctx.Done():
				return
			}
			defer func() { <-sem }()
			if cctx.Err() != nil {
				return
			}
			data, err := p.fetchAttachmentBytes(cctx, messageID, part.Body.AttachmentID)
			if err != nil {
				return
			}
			totalMu.Lock()
			if maxTotalBytes > 0 && total+int64(len(data)) > maxTotalBytes {
				totalMu.Unlock()
				cancel()
				return
			}
			total += int64(len(data))
			totalMu.Unlock()
			results[i] = inlineFetchResult{data: data, ok: true}
		}(i, part)
	}
	wg.Wait()
	return results
}

// FetchBody returns a body-only MIME message built from the full payload when
// there are no attachments or inline images, the original raw message when
// only inline images exist, and otherwise a reduced MIME message containing
// headers plus the text/HTML body and referenced inline images only.
func (p *Provider) FetchBody(ctx context.Context, providerID string) (domain.BodyContent, error) {
	id := strings.TrimSpace(providerID)
	if id == "" {
		return domain.BodyContent{}, fmt.Errorf("%w: gmail message id is required", domain.ErrInvalid)
	}
	q := url.Values{}
	q.Set("format", "full")
	var m gmailMessage
	if err := p.doGETJSON(ctx, gmailMessagePath(id, ""), q, &m); err != nil {
		return domain.BodyContent{}, err
	}
	if m.Payload == nil {
		return domain.BodyContent{}, fmt.Errorf("%w: gmail returned no message payload", domain.ErrUnavailable)
	}
	parts := make([]*gmailPart, 0, 8)
	bodyOnly := collectGmailParts(m.Payload, &parts)

	bodyParts := map[*gmailPart]bool{}
	var textPart, htmlPart *gmailPart
	for _, part := range parts {
		if !isGmailBodyPart(part) {
			continue
		}
		switch strings.ToLower(part.MimeType) {
		case "text/plain":
			if textPart == nil {
				textPart = part
				bodyParts[part] = true
			}
		case "text/html":
			if htmlPart == nil {
				htmlPart = part
				bodyParts[part] = true
			}
		}
	}
	var textData, htmlData []byte
	if textPart != nil {
		data, err := decodeBase64URL(textPart.Body.Data)
		if err != nil {
			return domain.BodyContent{}, fmt.Errorf("%w: gmail body encoding is invalid", domain.ErrUnavailable)
		}
		textData = data
	}
	if htmlPart != nil {
		data, err := decodeBase64URL(htmlPart.Body.Data)
		if err != nil {
			return domain.BodyContent{}, fmt.Errorf("%w: gmail body encoding is invalid", domain.ErrUnavailable)
		}
		htmlData = data
	}
	cids := referencedCIDs(string(htmlData))

	inlineParts := make([]*gmailPart, 0, 4)
	var downloadable []domain.AttachmentInfo
	for _, part := range parts {
		if bodyParts[part] {
			continue
		}
		cid := strings.Trim(strings.TrimSpace(gmailHeaderValue(part.Headers, "Content-ID")), "<>")
		inline := cid != "" && cids[strings.ToLower(cid)] &&
			strings.HasPrefix(strings.ToLower(part.MimeType), "image/") &&
			part.Body.AttachmentID != ""
		if inline {
			inlineParts = append(inlineParts, part)
			continue
		}
		if part.Filename != "" || gmailDisposition(part) == "attachment" || part.Body.AttachmentID != "" {
			downloadable = append(downloadable, domain.AttachmentInfo{
				Ref: part.Body.AttachmentID, Filename: part.Filename,
				ContentType: gmailContentType(part), Size: part.Body.Size,
				Inline: gmailDisposition(part) != "attachment" && gmailHeaderValue(part.Headers, "Content-ID") != "",
			})
		}
	}
	// Every leaf must be a selected body part. Even a leaf without attachment
	// metadata could otherwise disappear from a forward (e.g. a calendar).
	forwardSafe := bodyOnly && len(bodyParts) == len(parts) && len(cids) == 0
	if textPart != nil && (textPart.Body.AttachmentID != "" || (textPart.Body.Size > 0 && int64(len(textData)) < textPart.Body.Size)) {
		forwardSafe = false
	}
	if htmlPart != nil && (htmlPart.Body.AttachmentID != "" || (htmlPart.Body.Size > 0 && int64(len(htmlData)) < htmlPart.Body.Size)) {
		forwardSafe = false
	}
	// With inline images only, fetching raw once is cheaper than fetching each
	// inline part separately. Body-only messages reuse the full payload above
	// and avoid a second format=raw request.
	if len(downloadable) == 0 && len(inlineParts) > 0 {
		raw, err := p.FetchRaw(ctx, id)
		if err != nil {
			return domain.BodyContent{}, err
		}
		return domain.BodyContent{Raw: raw, Complete: true}, nil
	}

	var altParts []bodyfmt.Part
	if textPart != nil {
		altParts = append(altParts, bodyfmt.Part{ContentType: gmailContentType(textPart), Data: textData, EncodeBase64: true})
	}
	if htmlPart != nil {
		altParts = append(altParts, bodyfmt.Part{ContentType: gmailContentType(htmlPart), Data: htmlData, EncodeBase64: true})
	}
	if len(altParts) == 0 {
		altParts = append(altParts, bodyfmt.Part{ContentType: "text/plain; charset=utf-8", Data: nil, EncodeBase64: true})
	}
	var bodyEntity []byte
	if len(altParts) == 1 {
		bodyEntity = bodyfmt.SinglePart(altParts[0])
	} else {
		bodyEntity = bodyfmt.Entity("alternative", altParts...)
	}
	var inlineEstimate int64
	for _, part := range inlineParts {
		if part.Body.Size > 0 {
			inlineEstimate += part.Body.Size
		}
	}
	if len(inlineParts) > maxInlineFetchParts || inlineEstimate > maxInlineFetchEstimate {
		raw, err := p.FetchRaw(ctx, id)
		if err != nil {
			return domain.BodyContent{}, err
		}
		return domain.BodyContent{Raw: raw, Complete: true}, nil
	}
	if len(inlineParts) > 0 {
		fetched := p.fetchInlineAttachments(ctx, id, inlineParts, maxDecodedRaw)
		entities := [][]byte{bodyEntity}
		var totalBytes int64
		for i, part := range inlineParts {
			if !fetched[i].ok {
				continue
			}
			if totalBytes+int64(len(fetched[i].data)) > maxDecodedRaw {
				continue
			}
			totalBytes += int64(len(fetched[i].data))
			cid := strings.Trim(strings.TrimSpace(gmailHeaderValue(part.Headers, "Content-ID")), "<>")
			entities = append(entities, bodyfmt.SinglePart(bodyfmt.Part{
				ContentType: gmailContentType(part), ContentID: cid,
				Disposition: "inline", Filename: part.Filename,
				Data: fetched[i].data, EncodeBase64: true,
			}))
		}
		if len(entities) > 1 {
			ct, body := bodyfmt.MultipartRaw("related", entities...)
			bodyEntity = []byte("Content-Type: " + ct + "\r\n\r\n" + string(body))
		}
	}
	headers := make([]bodyfmt.Header, 0, len(m.Payload.Headers))
	for _, h := range m.Payload.Headers {
		headers = append(headers, bodyfmt.Header{Name: h.Name, Value: h.Value})
	}
	return domain.BodyContent{
		Raw:         bodyfmt.Message(headers, bodyEntity),
		Attachments: downloadable,
		Complete:    false,
		ForwardSafe: forwardSafe,
	}, nil
}

// FetchAttachment retrieves one attachment by its Gmail attachment id. The
// returned media type is filled in by the caller's cached metadata.
func (p *Provider) FetchAttachment(ctx context.Context, providerID, partID string) ([]byte, string, error) {
	id := strings.TrimSpace(providerID)
	if id == "" || strings.TrimSpace(partID) == "" {
		return nil, "", fmt.Errorf("%w: gmail message and attachment ids are required", domain.ErrInvalid)
	}
	data, err := p.fetchAttachmentBytes(ctx, id, partID)
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > maxDecodedRaw {
		return nil, "", domain.Errorf(domain.ErrTooLarge, "attachment is too large")
	}
	return data, "", nil
}

// WatchInbox uses Gmail's IMAP IDLE interface with the same OAuth account.
func (p *Provider) WatchInbox(ctx context.Context, notify func()) error {
	host := p.imapHost
	if host == "" {
		host = "imap.gmail.com"
	}
	port := p.imapPort
	if port == 0 {
		port = 993
	}
	return idlewatch.WatchInbox(ctx, idlewatch.Config{
		Host: host, Port: port, TLSMode: "tls", Username: p.email,
		Token: func(c context.Context) (string, error) { return p.authToken(c) },
	}, notify)
}
