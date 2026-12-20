package gmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"mail/internal/domain"
)

func collectBccRecipients(msg domain.OutgoingMessage) ([]string, error) {
	out := make([]string, 0, len(msg.Bcc)+len(msg.DirectTo))
	seen := make(map[string]bool, len(msg.Bcc)+len(msg.DirectTo))
	add := func(raw string) error {
		if strings.ContainsAny(raw, "\r\n\x00") {
			return fmt.Errorf("%w: invalid bcc recipient", domain.ErrInvalid)
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil
		}
		a, err := domain.ParseAddress(raw)
		if err != nil {
			return fmt.Errorf("%w: invalid bcc recipient", domain.ErrInvalid)
		}
		key := strings.ToLower(a.Email)
		if seen[key] {
			return nil
		}
		seen[key] = true
		out = append(out, a.Email)
		return nil
	}
	for _, a := range msg.Bcc {
		if err := add(a.Email); err != nil {
			return nil, err
		}
	}
	for _, d := range msg.DirectTo {
		if err := add(d); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func headerBlock(raw []byte) ([]byte, int, int) {
	iCRLF := bytes.Index(raw, []byte("\r\n\r\n"))
	iLF := bytes.Index(raw, []byte("\n\n"))
	idx, sepLen := -1, 0
	switch {
	case iCRLF >= 0 && (iLF < 0 || iCRLF <= iLF):
		idx, sepLen = iCRLF, 4
	case iLF >= 0:
		idx, sepLen = iLF, 2
	}
	if idx < 0 {
		return nil, -1, 0
	}
	return raw[:idx], idx, sepLen
}

func headerPresent(block []byte, name string) bool {
	for _, line := range bytes.Split(block, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(string(line[:colon])), name) {
			return true
		}
	}
	return false
}

// insertBccHeader returns a submission copy with a Bcc header when recipients
// are present and the raw message has no Bcc header. The input slice is never
// modified.
func insertBccHeader(raw []byte, recipients []string) ([]byte, error) {
	if len(recipients) == 0 {
		return raw, nil
	}
	block, idx, _ := headerBlock(raw)
	if idx < 0 {
		return nil, fmt.Errorf("%w: raw message has no header terminator", domain.ErrInvalid)
	}
	if headerPresent(block, "Bcc") {
		return raw, nil
	}
	eol := "\r\n"
	if !bytes.Contains(block, []byte("\r\n")) {
		eol = "\n"
	}
	line := "Bcc: " + strings.Join(recipients, ", ")
	out := make([]byte, 0, len(raw)+len(eol)+len(line))
	out = append(out, raw[:idx]...)
	out = append(out, eol...)
	out = append(out, line...)
	out = append(out, raw[idx:]...)
	return out, nil
}

func sendRejectionError(ae *APIError) string {
	if ae == nil {
		return "provider rejected request"
	}
	code := ae.Code
	if code == "" || code == strconv.Itoa(ae.StatusCode) {
		return fmt.Sprintf("provider rejected request (HTTP %d)", ae.StatusCode)
	}
	return fmt.Sprintf("provider rejected request (HTTP %d, %s)", ae.StatusCode, code)
}

// Send submits the frozen MIME message through Gmail messages.send. Gmail
// manages the Sent copy. HTTP error responses are rejected, lost responses
// after submission are unknown, and nothing is retried automatically.
func (p *Provider) Send(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
	if len(msg.Raw) == 0 {
		return domain.SendResult{Status: domain.SendRejected, Error: "message is empty"},
			fmt.Errorf("%w: outgoing message has no raw content", domain.ErrInvalid)
	}
	if int64(len(msg.Raw)) > p.maxSendBytes {
		return domain.SendResult{Status: domain.SendRejected, Error: "message exceeds gmail size limit"},
			fmt.Errorf("%w: message exceeds gmail size limit", domain.ErrTooLarge)
	}
	recipients, err := collectBccRecipients(msg)
	if err != nil {
		return domain.SendResult{Status: domain.SendRejected, Error: "invalid recipient"}, err
	}
	submissionRaw, err := insertBccHeader(msg.Raw, recipients)
	if err != nil {
		return domain.SendResult{Status: domain.SendRejected, Error: "invalid message headers"}, err
	}
	if int64(len(submissionRaw)) > p.maxSendBytes {
		return domain.SendResult{Status: domain.SendRejected, Error: "message exceeds gmail size limit"},
			fmt.Errorf("%w: message exceeds gmail size limit", domain.ErrTooLarge)
	}
	payload, err := json.Marshal(struct {
		Raw string `json:"raw"`
	}{Raw: base64.RawURLEncoding.EncodeToString(submissionRaw)})
	if err != nil {
		return domain.SendResult{Status: domain.SendRejected, Error: "message could not be encoded"},
			fmt.Errorf("%w: message could not be encoded", domain.ErrInvalid)
	}
	status, _, respBody, err := p.do(ctx, http.MethodPost, "/users/me/messages/send", nil, payload, "application/json", 1<<20)
	if status >= 200 && status < 300 {
		var resp struct {
			ID string `json:"id"`
		}
		if len(respBody) > 0 {
			_ = json.Unmarshal(respBody, &resp)
		}
		return domain.SendResult{
			Status:            domain.SendAccepted,
			ProviderMessageID: strings.TrimSpace(resp.ID),
		}, nil
	}
	if err == nil {
		return domain.SendResult{Status: domain.SendUnknown, Warning: "outcome_unknown", Error: "unexpected_response"}, nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return domain.SendResult{Status: domain.SendRejected, Error: sendRejectionError(apiErr)}, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return domain.SendResult{Status: domain.SendUnknown, Warning: "outcome_unknown", Error: "network_timeout"}, nil
	}
	var te *transportError
	if errors.As(err, &te) {
		if te.ambiguous {
			msg := "connection_lost"
			if te.timeout {
				msg = "network_timeout"
			}
			return domain.SendResult{Status: domain.SendUnknown, Warning: "outcome_unknown", Error: msg}, nil
		}
		return domain.SendResult{Status: domain.SendRejected, Error: "provider_unreachable"}, nil
	}
	if errors.Is(err, domain.ErrUnauthorized) {
		return domain.SendResult{Status: domain.SendRejected, Error: "authentication_failed"}, nil
	}
	if errors.Is(err, domain.ErrRateLimited) || errors.Is(err, domain.ErrUnavailable) {
		return domain.SendResult{Status: domain.SendRejected, Error: "provider_unavailable"}, nil
	}
	return domain.SendResult{Status: domain.SendRejected, Error: "send_failed"}, nil
}
