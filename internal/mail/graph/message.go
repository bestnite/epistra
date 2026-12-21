package graph

import (
	"bytes"
	"strings"
	"time"

	"mail/internal/domain"
)

type graphEmailAddress struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type graphRecipient struct {
	EmailAddress graphEmailAddress `json:"emailAddress"`
}

type graphFlag struct {
	FlagStatus string `json:"flagStatus"`
}

type graphInternetHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type graphRemoved struct {
	Reason string `json:"reason,omitempty"`
}

type graphMessage struct {
	ID                     string                `json:"id"`
	ConversationID         string                `json:"conversationId"`
	Subject                string                `json:"subject"`
	From                   *graphRecipient       `json:"from"`
	ToRecipients           []graphRecipient      `json:"toRecipients"`
	CcRecipients           []graphRecipient      `json:"ccRecipients"`
	BccRecipients          []graphRecipient      `json:"bccRecipients"`
	ReplyTo                []graphRecipient      `json:"replyTo"`
	ReceivedDateTime       string                `json:"receivedDateTime"`
	SentDateTime           string                `json:"sentDateTime"`
	IsRead                 bool                  `json:"isRead"`
	HasAttachments         bool                  `json:"hasAttachments"`
	Flag                   *graphFlag            `json:"flag"`
	BodyPreview            string                `json:"bodyPreview"`
	Size                   int64                 `json:"size"`
	ParentFolderID         string                `json:"parentFolderId"`
	InternetMessageHeaders []graphInternetHeader `json:"internetMessageHeaders"`
	Removed                *graphRemoved         `json:"@removed,omitempty"`
}

type graphListResponse struct {
	Value        []graphMessage `json:"value"`
	NextLink     string         `json:"@odata.nextLink"`
	ODataContext string         `json:"@odata.context"`
}

func singleLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func parseGraphTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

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
	return s
}

func graphHeader(headers []graphInternetHeader, name string) string {
	for _, h := range headers {
		if strings.EqualFold(strings.TrimSpace(h.Name), name) {
			return strings.TrimSpace(h.Value)
		}
	}
	return ""
}

// rawHeaderBlock reconstructs the RFC 5322 header block from Graph's
// internetMessageHeaders list for durable local storage.
func rawHeaderBlock(headers []graphInternetHeader) []byte {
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

func convertRecipient(r graphRecipient) (domain.Address, bool) {
	raw := strings.TrimSpace(r.EmailAddress.Address)
	if raw == "" {
		return domain.Address{}, false
	}
	parsed, err := domain.ParseAddress(raw)
	if err != nil {
		return domain.Address{}, false
	}
	name := singleLine(r.EmailAddress.Name)
	if name == "" {
		name = parsed.Name
	}
	return domain.Address{Name: name, Email: parsed.Email}, true
}

func convertRecipients(list []graphRecipient) []domain.Address {
	if len(list) == 0 {
		return nil
	}
	out := make([]domain.Address, 0, len(list))
	for _, r := range list {
		if a, ok := convertRecipient(r); ok {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// toMessageMeta maps a Graph message to list metadata. Messages without a
// parseable provider receipt time are skipped because arrival timing must use
// receivedDateTime rather than the sender's Date header.
func (p *Provider) toMessageMeta(m *graphMessage, folderID string) (*domain.MessageMeta, bool) {
	if m == nil || strings.TrimSpace(m.ID) == "" {
		return nil, false
	}
	received, ok := parseGraphTime(m.ReceivedDateTime)
	if !ok || received.IsZero() {
		return nil, false
	}
	folderIDs := make([]string, 0, 1)
	if f := strings.TrimSpace(folderID); f != "" {
		folderIDs = append(folderIDs, f)
	} else if f := strings.TrimSpace(m.ParentFolderID); f != "" {
		folderIDs = append(folderIDs, f)
	}
	var fromName, fromAddress string
	if m.From != nil {
		if a, ok := convertRecipient(*m.From); ok {
			fromName, fromAddress = a.Name, a.Email
		}
	}
	replyTo := ""
	if len(m.ReplyTo) > 0 {
		for _, r := range m.ReplyTo {
			if a, ok := convertRecipient(r); ok {
				replyTo = a.Email
				break
			}
		}
	}
	dateHeader, _ := parseGraphTime(m.SentDateTime)
	flagged := m.Flag != nil && strings.EqualFold(strings.TrimSpace(m.Flag.FlagStatus), "flagged")
	meta := &domain.MessageMeta{
		ID:               domain.MessageID(p.mailboxID, m.ID),
		MailboxID:        p.mailboxID,
		ProviderID:       m.ID,
		ThreadID:         m.ConversationID,
		MessageIDHeader:  graphHeader(m.InternetMessageHeaders, "Message-ID"),
		InReplyToHeader:  graphHeader(m.InternetMessageHeaders, "In-Reply-To"),
		ReferencesHeader: graphHeader(m.InternetMessageHeaders, "References"),
		FolderIDs:        folderIDs,
		Subject:          singleLine(m.Subject),
		FromName:         fromName,
		FromAddress:      fromAddress,
		ReplyTo:          replyTo,
		To:               convertRecipients(m.ToRecipients),
		Cc:               convertRecipients(m.CcRecipients),
		ListID:           parseListIDHeader(graphHeader(m.InternetMessageHeaders, "List-ID")),
		Snippet:          singleLine(m.BodyPreview),
		ReceivedAt:       received,
		DateHeader:       dateHeader,
		Unread:           !m.IsRead,
		Flagged:          flagged,
		Junk:             false,
		Phishing:         false,
		HasAttachments:   m.HasAttachments,
		Size:             m.Size,
		RawHeaders:       rawHeaderBlock(m.InternetMessageHeaders),
	}
	return meta, true
}
