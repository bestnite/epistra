package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"sync"
	"time"

	"mail/internal/domain"
	"mail/internal/mail/bodyfmt"
)

type graphBody struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

type graphAttachment struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
	IsInline    bool   `json:"isInline"`
	ContentID   string `json:"contentId"`
}

type graphAttachmentList struct {
	Value []graphAttachment `json:"value"`
}

const attachmentFetchConcurrency = 4

type graphMessageBody struct {
	graphMessage
	// Distinguish an explicit false from a missing projection field.
	HasAttachments *bool     `json:"hasAttachments"`
	Body           graphBody `json:"body"`
}

func graphAddress(list []graphRecipient) string {
	parts := make([]string, 0, len(list))
	for _, r := range list {
		addr := strings.TrimSpace(r.EmailAddress.Address)
		if addr == "" {
			continue
		}
		parts = append(parts, (&mail.Address{Name: r.EmailAddress.Name, Address: addr}).String())
	}
	return strings.Join(parts, ", ")
}

func (p *Provider) getMessageBody(ctx context.Context, id string) (*graphMessageBody, error) {
	q := url.Values{}
	q.Set("$select", "id,subject,from,toRecipients,ccRecipients,replyTo,sentDateTime,receivedDateTime,hasAttachments,body,internetMessageHeaders")
	var out graphMessageBody
	if err := p.getJSONURL(ctx, p.endpoint(graphMessagePath(id, ""), q), &out); err != nil {
		return nil, err
	}
	if out.ID == "" {
		out.ID = id
	}
	return &out, nil
}

func (p *Provider) listAttachments(ctx context.Context, id string) ([]graphAttachment, error) {
	q := url.Values{}
	q.Set("$select", "id,name,contentType,size,isInline,contentId")
	var out graphAttachmentList
	if err := p.getJSONURL(ctx, p.endpoint(graphMessagePath(id, "/attachments"), q), &out); err != nil {
		return nil, err
	}
	return out.Value, nil
}

func (p *Provider) fetchAttachment(ctx context.Context, messageID, attachmentID string) ([]byte, error) {
	path := graphMessagePath(messageID, "/attachments/"+url.PathEscape(attachmentID)+"/$value")
	_, _, data, err := p.doURLWithAccept(ctx, http.MethodGet, p.endpoint(path, nil), nil, "", "*/*", maxRawResponse)
	if err != nil {
		return nil, err
	}
	return data, nil
}

type graphInlineResult struct {
	data []byte
	ok   bool
}

func (p *Provider) fetchInlineAttachments(ctx context.Context, messageID string, attachments []graphAttachment) []graphInlineResult {
	results := make([]graphInlineResult, len(attachments))
	if len(attachments) == 0 {
		return results
	}
	sem := make(chan struct{}, attachmentFetchConcurrency)
	var wg sync.WaitGroup
	for i, att := range attachments {
		wg.Add(1)
		go func(i int, att graphAttachment) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			data, err := p.fetchAttachment(ctx, messageID, att.ID)
			if err != nil {
				return
			}
			results[i] = graphInlineResult{data: data, ok: true}
		}(i, att)
	}
	wg.Wait()
	return results
}

func graphCidSet(html string) map[string]bool {
	out := map[string]bool{}
	lower := strings.ToLower(html)
	idx := 0
	for {
		i := strings.Index(lower[idx:], "cid:")
		if i < 0 {
			break
		}
		start := idx + i + 4
		end := start
		for end < len(lower) {
			c := lower[end]
			if c == '"' || c == '\'' || c == '>' || c == ')' || c == '<' || c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				break
			}
			end++
		}
		if end > start {
			raw := strings.TrimSpace(html[start:end])
			if u, err := url.PathUnescape(raw); err == nil {
				raw = u
			}
			raw = strings.Trim(raw, "<>")
			if raw != "" {
				out[strings.ToLower(raw)] = true
			}
		}
		idx = end
		if idx >= len(lower) {
			break
		}
	}
	return out
}

func graphBaseHeaders(m *graphMessageBody) []bodyfmt.Header {
	headers := make([]bodyfmt.Header, 0, 16)
	add := func(name, value string) {
		if strings.TrimSpace(value) != "" {
			headers = append(headers, bodyfmt.Header{Name: name, Value: value})
		}
	}
	if m.From != nil {
		add("From", (&mail.Address{Name: m.From.EmailAddress.Name, Address: m.From.EmailAddress.Address}).String())
	}
	add("To", graphAddress(m.ToRecipients))
	add("Cc", graphAddress(m.CcRecipients))
	if len(m.ReplyTo) > 0 {
		add("Reply-To", graphAddress(m.ReplyTo))
	}
	add("Subject", m.Subject)
	if t, ok := parseGraphTime(m.ReceivedDateTime); ok {
		add("Date", t.Format(time.RFC1123Z))
	}
	seen := map[string]bool{
		"from": true, "to": true, "cc": true, "reply-to": true, "subject": true,
		"date": true, "content-type": true, "content-transfer-encoding": true,
		"mime-version": true, "content-disposition": true, "content-id": true,
	}
	for _, h := range m.InternetMessageHeaders {
		if seen[strings.ToLower(strings.TrimSpace(h.Name))] {
			continue
		}
		add(h.Name, h.Value)
	}
	return headers
}

// FetchBody builds display MIME from the Graph projection, requesting the
// original when needed to preserve embedded images.
func (p *Provider) FetchBody(ctx context.Context, providerID string) (domain.BodyContent, error) {
	id := strings.TrimSpace(providerID)
	if id == "" {
		return domain.BodyContent{}, fmt.Errorf("%w: graph message id is required", domain.ErrInvalid)
	}
	m, err := p.getMessageBody(ctx, id)
	if err != nil {
		return domain.BodyContent{}, err
	}
	var attachments []graphAttachment
	if m.HasAttachments != nil && *m.HasAttachments {
		attachments, err = p.listAttachments(ctx, id)
		if err != nil {
			return domain.BodyContent{}, err
		}
	}
	html := ""
	if strings.EqualFold(m.Body.ContentType, "html") {
		html = m.Body.Content
	}
	cids := graphCidSet(html)
	var embedded []graphAttachment
	var downloadable []domain.AttachmentInfo
	for _, att := range attachments {
		cid := strings.Trim(strings.TrimSpace(att.ContentID), "<>")
		if att.IsInline && cid != "" && cids[strings.ToLower(cid)] && strings.HasPrefix(strings.ToLower(att.ContentType), "image/") {
			embedded = append(embedded, att)
			continue
		}
		downloadable = append(downloadable, domain.AttachmentInfo{
			Ref: att.ID, Filename: att.Name, ContentType: att.ContentType,
			Size: att.Size, Inline: att.IsInline,
		})
	}
	// Body-only messages already have everything needed in the message body.
	// Fetch the exact raw message on demand only when inline images must be
	// preserved in the cached MIME.
	if len(downloadable) == 0 && len(embedded) > 0 {
		raw, err := p.FetchRaw(ctx, id)
		if err != nil {
			return domain.BodyContent{}, err
		}
		return domain.BodyContent{Raw: raw, Complete: true}, nil
	}
	var bodyEntity []byte
	if strings.EqualFold(m.Body.ContentType, "html") {
		bodyEntity = bodyfmt.SinglePart(bodyfmt.Part{
			ContentType: "text/html; charset=utf-8", Data: []byte(m.Body.Content), EncodeBase64: true,
		})
	} else {
		bodyEntity = bodyfmt.SinglePart(bodyfmt.Part{
			ContentType: "text/plain; charset=utf-8", Data: []byte(m.Body.Content), EncodeBase64: true,
		})
	}
	if len(embedded) > 0 {
		fetched := p.fetchInlineAttachments(ctx, id, embedded)
		entities := [][]byte{bodyEntity}
		var totalBytes int64
		for i, att := range embedded {
			if !fetched[i].ok {
				continue
			}
			if totalBytes+int64(len(fetched[i].data)) > maxRawResponse {
				continue
			}
			totalBytes += int64(len(fetched[i].data))
			entities = append(entities, bodyfmt.SinglePart(bodyfmt.Part{
				ContentType: att.ContentType, ContentID: att.ContentID,
				Disposition: "inline", Filename: att.Name, Data: fetched[i].data, EncodeBase64: true,
			}))
		}
		if len(entities) > 1 {
			ct, body := bodyfmt.MultipartRaw("related", entities...)
			bodyEntity = []byte("Content-Type: " + ct + "\r\n\r\n" + string(body))
		}
	}
	// Graph's hasAttachments excludes inline attachments. CID references
	// and non-body MIME containers therefore still require the original.
	mediaType, _, _ := strings.Cut(graphHeader(m.InternetMessageHeaders, "Content-Type"), ";")
	plainBody := false
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "", "text/plain", "text/html", "multipart/alternative":
		plainBody = true
	}
	knownBody := strings.EqualFold(m.Body.ContentType, "html") || strings.EqualFold(m.Body.ContentType, "text")
	forwardSafe := m.HasAttachments != nil && !*m.HasAttachments && knownBody && plainBody &&
		len(cids) == 0 && graphHeader(m.InternetMessageHeaders, "Content-Disposition") == ""
	return domain.BodyContent{
		Raw:         bodyfmt.Message(graphBaseHeaders(m), bodyEntity),
		Attachments: downloadable,
		Complete:    false,
		ForwardSafe: forwardSafe,
	}, nil
}

func (p *Provider) FetchAttachment(ctx context.Context, providerID, partID string) ([]byte, string, error) {
	id := strings.TrimSpace(providerID)
	if id == "" || strings.TrimSpace(partID) == "" {
		return nil, "", fmt.Errorf("%w: graph message and attachment ids are required", domain.ErrInvalid)
	}
	data, err := p.fetchAttachment(ctx, id, partID)
	if err != nil {
		return nil, "", err
	}
	return data, "", nil
}

// graphSubscriptionRequest is the Microsoft Graph subscription payload.
type graphSubscriptionRequest struct {
	ChangeType               string `json:"changeType"`
	NotificationURL          string `json:"notificationUrl"`
	LifecycleNotificationURL string `json:"lifecycleNotificationUrl,omitempty"`
	Resource                 string `json:"resource"`
	ExpirationDateTime       string `json:"expirationDateTime"`
	ClientState              string `json:"clientState"`
}

type graphSubscriptionResponse struct {
	ID                 string `json:"id"`
	ExpirationDateTime string `json:"expirationDateTime"`
}

func parseGraphExpiration(raw string) time.Time {
	t, _ := parseGraphTime(raw)
	return t
}

func (p *Provider) CreateInboxSubscription(ctx context.Context, notificationURL, lifecycleURL, clientState string, expiration time.Time) (domain.PushSubscription, error) {
	if strings.TrimSpace(notificationURL) == "" || strings.TrimSpace(clientState) == "" {
		return domain.PushSubscription{}, fmt.Errorf("%w: subscription callback and state are required", domain.ErrInvalid)
	}
	body, _ := json.Marshal(graphSubscriptionRequest{
		ChangeType:               "created,updated",
		NotificationURL:          notificationURL,
		LifecycleNotificationURL: lifecycleURL,
		Resource:                 "/me/mailfolders('inbox')/messages",
		ExpirationDateTime:       expiration.UTC().Format(time.RFC3339),
		ClientState:              clientState,
	})
	_, _, respBody, err := p.do(ctx, http.MethodPost, "/subscriptions", nil, body, "application/json", 1<<20)
	if err != nil {
		return domain.PushSubscription{}, err
	}
	var resp graphSubscriptionResponse
	if err := json.Unmarshal(respBody, &resp); err != nil || resp.ID == "" {
		return domain.PushSubscription{}, fmt.Errorf("%w: graph returned an invalid subscription", domain.ErrUnavailable)
	}
	return domain.PushSubscription{ID: resp.ID, Expiration: parseGraphExpiration(resp.ExpirationDateTime)}, nil
}

func (p *Provider) RenewSubscription(ctx context.Context, id string, expiration time.Time) (time.Time, error) {
	if strings.TrimSpace(id) == "" {
		return time.Time{}, fmt.Errorf("%w: subscription id is required", domain.ErrInvalid)
	}
	body, _ := json.Marshal(map[string]string{"expirationDateTime": expiration.UTC().Format(time.RFC3339)})
	_, _, respBody, err := p.do(ctx, http.MethodPatch, "/subscriptions/"+url.PathEscape(id), nil, body, "application/json", 1<<20)
	if err != nil {
		return time.Time{}, err
	}
	var resp graphSubscriptionResponse
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return time.Time{}, fmt.Errorf("%w: graph returned an invalid subscription", domain.ErrUnavailable)
	}
	out := parseGraphExpiration(resp.ExpirationDateTime)
	if out.IsZero() {
		out = expiration
	}
	return out, nil
}

func (p *Provider) DeleteSubscription(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return nil
	}
	_, _, _, err := p.do(ctx, http.MethodDelete, "/subscriptions/"+url.PathEscape(id), nil, nil, "", 1<<20)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	return nil
}
