package graph

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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

func findHeaderBlock(raw []byte) ([]byte, int) {
	iCRLF := bytes.Index(raw, []byte("\r\n\r\n"))
	iLF := bytes.Index(raw, []byte("\n\n"))
	switch {
	case iCRLF >= 0 && (iLF < 0 || iCRLF <= iLF):
		return raw[:iCRLF], iCRLF
	case iLF >= 0:
		return raw[:iLF], iLF
	default:
		return nil, -1
	}
}

func hasHeader(block []byte, name string) bool {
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

// insertBccHeader adds a Bcc header to a submission copy without modifying
// raw or duplicating an existing Bcc header.
func insertBccHeader(raw []byte, recipients []string) ([]byte, error) {
	if len(recipients) == 0 {
		return raw, nil
	}
	block, idx := findHeaderBlock(raw)
	if idx < 0 {
		return nil, fmt.Errorf("%w: raw message has no header terminator", domain.ErrInvalid)
	}
	if hasHeader(block, "Bcc") {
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

func providerIDFromLocation(header http.Header) string {
	if header == nil {
		return ""
	}
	loc := strings.TrimSpace(header.Get("Location"))
	if loc == "" {
		return ""
	}
	u, err := url.Parse(loc)
	if err != nil {
		return ""
	}
	path := strings.Trim(u.Path, "/")
	if idx := strings.LastIndex(path, "/"); idx >= 0 {
		path = path[idx+1:]
	}
	return path
}

// Send submits MIME content to Graph /me/sendMail with Content-Type text/plain
// and a standard-base64 body. Graph returns 202 Accepted and manages the Sent
// copy. HTTP errors are rejected and lost responses are unknown; nothing is
// retried automatically.
func (p *Provider) Send(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
	if len(msg.Raw) == 0 {
		return domain.SendResult{Status: domain.SendRejected, Error: "message is empty"},
			fmt.Errorf("%w: outgoing message has no raw content", domain.ErrInvalid)
	}
	if int64(len(msg.Raw)) > p.maxSendBytes {
		return domain.SendResult{Status: domain.SendRejected, Error: "message exceeds graph size limit"},
			fmt.Errorf("%w: message exceeds graph size limit", domain.ErrTooLarge)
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
		return domain.SendResult{Status: domain.SendRejected, Error: "message exceeds graph size limit"},
			fmt.Errorf("%w: message exceeds graph size limit", domain.ErrTooLarge)
	}
	encoded := base64.StdEncoding.EncodeToString(submissionRaw)
	status, header, _, err := p.do(ctx, http.MethodPost, "/me/sendMail", nil, []byte(encoded), "text/plain", 1<<20)
	if status >= 200 && status < 300 {
		return domain.SendResult{
			Status:            domain.SendAccepted,
			ProviderMessageID: providerIDFromLocation(header),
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
