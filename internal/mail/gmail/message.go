package gmail

import (
	"bytes"
	"context"
	"encoding/json"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"mail/internal/domain"
)

type gmailHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type gmailPart struct {
	PartID   string        `json:"partId"`
	MimeType string        `json:"mimeType"`
	Filename string        `json:"filename"`
	Headers  []gmailHeader `json:"headers"`
	Parts    []gmailPart   `json:"parts"`
	Body     struct {
		Size         int64  `json:"size"`
		Data         string `json:"data"`
		AttachmentID string `json:"attachmentId"`
	} `json:"body"`
}

type gmailMessage struct {
	ID           string          `json:"id"`
	ThreadID     string          `json:"threadId"`
	LabelIDs     []string        `json:"labelIds"`
	Snippet      string          `json:"snippet"`
	HistoryID    string          `json:"historyId"`
	InternalDate json.RawMessage `json:"internalDate"`
	SizeEstimate int64           `json:"sizeEstimate"`
	Payload      *gmailPart      `json:"payload"`
	Raw          string          `json:"raw"`
}

type messagesListResponse struct {
	Messages []struct {
		ID       string `json:"id"`
		ThreadID string `json:"threadId"`
	} `json:"messages"`
	NextPageToken      string `json:"nextPageToken"`
	ResultSizeEstimate int64  `json:"resultSizeEstimate"`
}

type profileResponse struct {
	EmailAddress  string `json:"emailAddress"`
	MessagesTotal int64  `json:"messagesTotal"`
	ThreadsTotal  int64  `json:"threadsTotal"`
	HistoryID     string `json:"historyId"`
}

func metadataQuery() url.Values {
	q := url.Values{}
	q.Set("format", "metadata")
	return q
}

// rawHeaderBlock reconstructs an RFC 5322 header block from Gmail's header
// pairs. Keeping the complete header list enables durable local threading,
// search and inspection without another provider request.
func rawHeaderBlock(headers []gmailHeader) []byte {
	var buf bytes.Buffer
	for i := range headers {
		name := strings.TrimSpace(headers[i].Name)
		if name == "" {
			continue
		}
		value := strings.ReplaceAll(headers[i].Value, "\r\n", "\n")
		value = strings.TrimRight(value, "\r\n")
		buf.WriteString(name)
		buf.WriteString(": ")
		buf.WriteString(value)
		buf.WriteString("\r\n")
	}
	if buf.Len() > 0 {
		buf.WriteString("\r\n")
	}
	return buf.Bytes()
}

func (p *Provider) fetchMetadata(ctx context.Context, id string) (*gmailMessage, error) {
	var m gmailMessage
	if err := p.doGETJSON(ctx, "/users/me/messages/"+url.PathEscape(id), metadataQuery(), &m); err != nil {
		return nil, err
	}
	if m.ID == "" {
		m.ID = id
	}
	return &m, nil
}

func singleLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func firstHeader(headers []gmailHeader, name string) string {
	for _, h := range headers {
		if strings.EqualFold(strings.TrimSpace(h.Name), name) {
			return singleLine(h.Value)
		}
	}
	return ""
}

func hasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if strings.EqualFold(l, want) {
			return true
		}
	}
	return false
}

func parseFromHeader(v string) (name, address string) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", ""
	}
	if a, err := domain.ParseAddress(v); err == nil {
		return a.Name, a.Email
	}
	if list, err := domain.ParseAddressList(v); err == nil && len(list) > 0 {
		return list[0].Name, list[0].Email
	}
	return "", ""
}

func parseAddressListHeader(v string) []domain.Address {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	if list, err := domain.ParseAddressList(v); err == nil {
		return list
	}
	parts := strings.Split(v, ",")
	out := make([]domain.Address, 0, len(parts))
	for _, part := range parts {
		if a, err := domain.ParseAddress(part); err == nil {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseReplyToHeader(v string) string {
	list := parseAddressListHeader(v)
	if len(list) == 0 {
		return ""
	}
	return list[0].Email
}

// parseListIDHeader extracts the exact RFC 2919 list identifier, dropping any
// display phrase and angle brackets while preserving the identifier value.
func parseListIDHeader(raw string) string {
	s := singleLine(raw)
	if s == "" {
		return ""
	}
	if start := strings.LastIndex(s, "<"); start >= 0 {
		if end := strings.Index(s[start+1:], ">"); end >= 0 {
			return strings.TrimSpace(s[start+1 : start+1+end])
		}
	}
	return strings.TrimSpace(s)
}

func parseDateHeader(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}
	}
	if t, err := mail.ParseDate(v); err == nil {
		return t
	}
	return time.Time{}
}

func parseInternalDate(raw json.RawMessage, fallback time.Time) time.Time {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return fallback
	}
	if len(trimmed) >= 2 && trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal([]byte(trimmed), &s); err == nil {
			trimmed = strings.TrimSpace(s)
		}
	}
	if trimmed == "" {
		return fallback
	}
	ms, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || ms <= 0 {
		return fallback
	}
	return time.UnixMilli(ms).UTC()
}

func partHasAttachment(part *gmailPart) bool {
	if part == nil {
		return false
	}
	disp := strings.ToLower(strings.TrimSpace(firstHeader(part.Headers, "Content-Disposition")))
	filename := strings.TrimSpace(part.Filename)
	if strings.HasPrefix(disp, "attachment") {
		return true
	}
	if filename != "" && !strings.HasPrefix(disp, "inline") {
		return true
	}
	for i := range part.Parts {
		if partHasAttachment(&part.Parts[i]) {
			return true
		}
	}
	return false
}

func (p *Provider) toMessageMeta(m *gmailMessage) (*domain.MessageMeta, bool) {
	if m == nil || strings.TrimSpace(m.ID) == "" {
		return nil, false
	}
	var headers []gmailHeader
	if m.Payload != nil {
		headers = m.Payload.Headers
	}
	fromName, fromAddress := parseFromHeader(firstHeader(headers, "From"))
	folderIDs := make([]string, 0, len(m.LabelIDs))
	seenLabels := make(map[string]bool, len(m.LabelIDs))
	for _, l := range m.LabelIDs {
		if l == "" || seenLabels[l] {
			continue
		}
		seenLabels[l] = true
		folderIDs = append(folderIDs, l)
	}
	meta := &domain.MessageMeta{
		ID:               domain.MessageID(p.mailboxID, m.ID),
		MailboxID:        p.mailboxID,
		ProviderID:       m.ID,
		ThreadID:         m.ThreadID,
		MessageIDHeader:  firstHeader(headers, "Message-ID"),
		InReplyToHeader:  firstHeader(headers, "In-Reply-To"),
		ReferencesHeader: firstHeader(headers, "References"),
		FolderIDs:        folderIDs,
		Subject:          firstHeader(headers, "Subject"),
		FromName:         fromName,
		FromAddress:      fromAddress,
		ReplyTo:          parseReplyToHeader(firstHeader(headers, "Reply-To")),
		To:               parseAddressListHeader(firstHeader(headers, "To")),
		Cc:               parseAddressListHeader(firstHeader(headers, "Cc")),
		ListID:           parseListIDHeader(firstHeader(headers, "List-ID")),
		Snippet:          singleLine(m.Snippet),
		ReceivedAt:       parseInternalDate(m.InternalDate, p.now()),
		DateHeader:       parseDateHeader(firstHeader(headers, "Date")),
		Unread:           hasLabel(m.LabelIDs, "UNREAD"),
		Flagged:          hasLabel(m.LabelIDs, "STARRED"),
		Junk:             hasLabel(m.LabelIDs, "SPAM"),
		Phishing:         false,
		HasAttachments:   partHasAttachment(m.Payload),
		Size:             m.SizeEstimate,
		RawHeaders:       rawHeaderBlock(headers),
	}
	return meta, true
}
