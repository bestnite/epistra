// Package graph implements the domain.Provider contract against the
// Microsoft Graph mail API using immutable message IDs and MIME submission.
package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"mail/internal/domain"
)

const (
	defaultBaseURL  = "https://graph.microsoft.com/v1.0"
	defaultHTTPTime = 30 * time.Second
	defaultJSONMax  = 8 << 20
	maxRawResponse  = 40 << 20
	maxSendBytes    = 3 << 20
	preferHeader    = `IdType="ImmutableId"`
	// Graph v1.0 rejects a $select that names "size" on a message
	// (RequestBroker--ParseUri), so message size stays zero for this provider.
	messageSelect = "id,conversationId,subject,from,toRecipients,ccRecipients,replyTo,receivedDateTime,sentDateTime,isRead,hasAttachments,flag,bodyPreview,parentFolderId,internetMessageHeaders"
)

// Config constructs a Microsoft Graph provider for one mailbox.
type Config struct {
	MailboxID   string
	Email       string
	BaseURL     string
	HTTPClient  *http.Client
	TokenSource func(ctx context.Context) (string, error)
	Now         func() time.Time
}

// Provider is a Microsoft Graph mail adapter. It is safe for concurrent use
// when its HTTPClient and TokenSource are.
type Provider struct {
	mailboxID    string
	email        string
	baseURL      string
	client       *http.Client
	tokenSource  func(ctx context.Context) (string, error)
	now          func() time.Time
	maxSendBytes int64

	mu          sync.Mutex
	inboxID     string
	wellKnownID map[string]string

	folderMu       sync.Mutex
	folderCache    []domain.Folder
	folderCacheAt  time.Time
	folderReusable bool
	folderLoad     *folderLoad
}

var _ domain.Provider = (*Provider)(nil)

// New returns a Graph provider. Invalid configuration surfaces on the first
// provider call.
func New(cfg Config) domain.Provider {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTime}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Provider{
		mailboxID:    cfg.MailboxID,
		email:        cfg.Email,
		baseURL:      base,
		client:       client,
		tokenSource:  cfg.TokenSource,
		now:          nowFn,
		maxSendBytes: maxSendBytes,
		wellKnownID:  make(map[string]string),
	}
}

func (p *Provider) Kind() string { return "graph" }

func (p *Provider) Close() error { return nil }

// Capabilities reports the supported Graph operations.
func (p *Provider) Capabilities(ctx context.Context) (domain.CapabilitySet, error) {
	return domain.CapabilitySet{
		Provider:            "graph",
		Labels:              false,
		Move:                true,
		Archive:             true,
		Trash:               true,
		Junk:                true,
		Flags:               true,
		Search:              true,
		BodySearch:          true,
		OneClickUnsubscribe: true,
		ReadReceipts:        true,
		RawDownload:         true,
		MaxSendBytes:        maxSendBytes,
	}, nil
}

// APIError is a sanitized Microsoft Graph error carrying the HTTP status.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	retryAfter time.Duration
}

func (e *APIError) Error() string {
	if e == nil {
		return "graph: api error"
	}
	code := e.Code
	if code == "" {
		code = strconv.Itoa(e.StatusCode)
	}
	if e.Message != "" {
		return fmt.Sprintf("graph api error: HTTP %d (%s): %s", e.StatusCode, code, e.Message)
	}
	return fmt.Sprintf("graph api error: HTTP %d (%s)", e.StatusCode, code)
}

// Is maps HTTP statuses onto the shared domain sentinels.
func (e *APIError) Is(target error) bool {
	if e == nil {
		return false
	}
	switch target {
	case domain.ErrInvalid:
		return e.StatusCode == http.StatusBadRequest || e.StatusCode == http.StatusUnprocessableEntity
	case domain.ErrUnauthorized:
		return e.StatusCode == http.StatusUnauthorized
	case domain.ErrForbidden:
		return e.StatusCode == http.StatusForbidden
	case domain.ErrNotFound:
		return e.StatusCode == http.StatusNotFound || e.StatusCode == http.StatusGone
	case domain.ErrConflict:
		return e.StatusCode == http.StatusConflict
	case domain.ErrTooLarge:
		return e.StatusCode == http.StatusRequestEntityTooLarge
	case domain.ErrRateLimited:
		return e.StatusCode == http.StatusTooManyRequests
	case domain.ErrUnavailable:
		return e.StatusCode == http.StatusRequestTimeout || e.StatusCode >= 500
	}
	return false
}

// Temporary reports whether retrying later may succeed.
func (e *APIError) Temporary() bool {
	if e == nil {
		return false
	}
	return e.StatusCode == http.StatusTooManyRequests || e.StatusCode == http.StatusRequestTimeout ||
		e.StatusCode >= 500
}

// RetryAfter returns the provider's retry hint when present.
func (e *APIError) RetryAfter() time.Duration {
	if e == nil {
		return 0
	}
	return e.retryAfter
}

type transportError struct {
	ambiguous bool
	timeout   bool
}

func (e *transportError) Error() string {
	if e.timeout {
		return "graph: request timed out"
	}
	return "graph: request failed"
}

func (e *transportError) Unwrap() error {
	if e.timeout {
		return context.DeadlineExceeded
	}
	return domain.ErrUnavailable
}

var (
	emailPattern  = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	bearerPattern = regexp.MustCompile(`(?i)bearer\s+\S+`)
	urlPattern    = regexp.MustCompile(`(?i)https?://\S+`)
)

func sanitizeMessage(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if b.Len() > 0 {
				space = true
			}
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
		if b.Len() >= 260 {
			break
		}
	}
	out := strings.TrimSpace(b.String())
	out = bearerPattern.ReplaceAllString(out, "Bearer [redacted]")
	out = urlPattern.ReplaceAllString(out, "[redacted-url]")
	out = emailPattern.ReplaceAllString(out, "[redacted-address]")
	if len(out) > 200 {
		out = out[:200]
	}
	return out
}

func sanitizeCode(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
			b.WriteRune(r)
		}
		if b.Len() >= 64 {
			break
		}
	}
	return b.String()
}

func parseAPIError(status int, header http.Header, body []byte) *APIError {
	ae := &APIError{StatusCode: status, Code: strconv.Itoa(status)}
	if header != nil {
		if ra := strings.TrimSpace(header.Get("Retry-After")); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
				if secs > 3600 {
					secs = 3600
				}
				ae.retryAfter = time.Duration(secs) * time.Second
			}
		}
	}
	if len(body) > 0 {
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &env) == nil {
			if c := sanitizeCode(env.Error.Code); c != "" {
				ae.Code = c
			}
			ae.Message = sanitizeMessage(env.Error.Message)
		}
	}
	return ae
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func classifyTransportError(err error) *transportError {
	te := &transportError{}
	if errors.Is(err, context.DeadlineExceeded) || isTimeoutError(err) {
		te.timeout = true
		te.ambiguous = true
		return te
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		te.ambiguous = true
		return te
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Op == "dial" {
			te.ambiguous = false
		} else {
			te.ambiguous = true
		}
		return te
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "eof") || strings.Contains(lower, "reset") || strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "timeout") {
		te.ambiguous = true
		if strings.Contains(lower, "timeout") {
			te.timeout = true
		}
	}
	return te
}

func (p *Provider) authToken(ctx context.Context) (string, error) {
	if p.tokenSource == nil {
		return "", fmt.Errorf("%w: graph access token is unavailable", domain.ErrUnauthorized)
	}
	tok, err := p.tokenSource(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		switch {
		case errors.Is(err, domain.ErrUnauthorized):
			return "", fmt.Errorf("%w: graph authentication failed", domain.ErrUnauthorized)
		case errors.Is(err, domain.ErrUnavailable):
			return "", fmt.Errorf("%w: graph authentication unavailable", domain.ErrUnavailable)
		case errors.Is(err, domain.ErrRateLimited):
			return "", fmt.Errorf("%w: graph authentication rate limited", domain.ErrRateLimited)
		default:
			return "", fmt.Errorf("%w: graph authentication failed", domain.ErrUnauthorized)
		}
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", fmt.Errorf("%w: graph access token is empty", domain.ErrUnauthorized)
	}
	return tok, nil
}

func (p *Provider) endpoint(path string, query url.Values) string {
	full := p.baseURL + "/" + strings.TrimLeft(path, "/")
	if len(query) > 0 {
		full += "?" + query.Encode()
	}
	return full
}

// validateLink ensures a Graph @odata.nextLink stays on the configured base
// origin and path prefix so the bearer token is never sent elsewhere.
func (p *Provider) validateLink(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	base, err := url.Parse(p.baseURL)
	if err != nil {
		return "", fmt.Errorf("%w: graph base URL is invalid", domain.ErrUnavailable)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: graph pagination link is invalid", domain.ErrUnavailable)
	}
	if !u.IsAbs() {
		u = base.ResolveReference(u)
	}
	if u.User != nil || !strings.EqualFold(u.Scheme, base.Scheme) || !strings.EqualFold(u.Host, base.Host) {
		return "", fmt.Errorf("%w: graph pagination link points to an unexpected origin", domain.ErrUnavailable)
	}
	basePath := strings.TrimRight(base.Path, "/")
	if basePath != "" && u.Path != basePath && !strings.HasPrefix(u.Path, basePath+"/") {
		return "", fmt.Errorf("%w: graph pagination link escapes the API base", domain.ErrUnavailable)
	}
	return u.String(), nil
}

func (p *Provider) do(ctx context.Context, method, path string, query url.Values, body []byte, contentType string, maxBytes int64) (int, http.Header, []byte, error) {
	return p.doURL(ctx, method, p.endpoint(path, query), body, contentType, maxBytes)
}

func (p *Provider) doURL(ctx context.Context, method, fullURL string, body []byte, contentType string, maxBytes int64) (int, http.Header, []byte, error) {
	return p.doURLWithAccept(ctx, method, fullURL, body, contentType, "application/json", maxBytes)
}

func (p *Provider) doURLWithAccept(ctx context.Context, method, fullURL string, body []byte, contentType, accept string, maxBytes int64) (int, http.Header, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, nil, err
	}
	if maxBytes <= 0 {
		maxBytes = defaultJSONMax
	}
	token, err := p.authToken(ctx)
	if err != nil {
		return 0, nil, nil, err
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%w: graph request could not be built", domain.ErrUnavailable)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if accept == "" {
		accept = "application/json"
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("Prefer", preferHeader)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, nil, nil, ctxErr
		}
		return 0, nil, nil, classifyTransportError(err)
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if readErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return resp.StatusCode, resp.Header, nil, ctxErr
		}
		return resp.StatusCode, resp.Header, nil, classifyTransportError(readErr)
	}
	if int64(len(raw)) > maxBytes {
		return resp.StatusCode, resp.Header, nil, fmt.Errorf("%w: graph response exceeded the size limit", domain.ErrUnavailable)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, resp.Header, raw, parseAPIError(resp.StatusCode, resp.Header, raw)
	}
	return resp.StatusCode, resp.Header, raw, nil
}

func decodeJSON(body []byte, dst any) error {
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("%w: graph returned invalid JSON", domain.ErrUnavailable)
	}
	return nil
}

func (p *Provider) getJSON(ctx context.Context, path string, query url.Values, dst any) error {
	_, _, body, err := p.do(ctx, http.MethodGet, path, query, nil, "", defaultJSONMax)
	if err != nil {
		return err
	}
	return decodeJSON(body, dst)
}

func (p *Provider) getJSONURL(ctx context.Context, fullURL string, dst any) error {
	_, _, body, err := p.doURL(ctx, http.MethodGet, fullURL, nil, "", defaultJSONMax)
	if err != nil {
		return err
	}
	return decodeJSON(body, dst)
}

func (p *Provider) sendJSON(ctx context.Context, method, path string, payload any, dst any) error {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("%w: graph request could not be encoded", domain.ErrInvalid)
		}
	}
	_, _, respBody, err := p.do(ctx, method, path, nil, body, "application/json", defaultJSONMax)
	if err != nil {
		return err
	}
	if dst != nil && len(respBody) > 0 {
		return decodeJSON(respBody, dst)
	}
	return nil
}

// resolveInbox resolves the immutable Inbox folder id once per provider.
func (p *Provider) resolveInbox(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inboxID != "" {
		return p.inboxID, nil
	}
	q := url.Values{}
	q.Set("$select", "id")
	var f graphFolder
	if err := p.getJSON(ctx, "/me/mailFolders/inbox", q, &f); err != nil {
		return "", err
	}
	id := strings.TrimSpace(f.ID)
	if id == "" {
		return "", fmt.Errorf("%w: graph inbox folder response omitted id", domain.ErrUnavailable)
	}
	p.inboxID = id
	return id, nil
}

func (p *Provider) resolveFolderID(ctx context.Context, folderOrWellKnown string) (string, error) {
	key := strings.ToLower(strings.TrimSpace(folderOrWellKnown))
	switch key {
	case "inbox":
		return p.resolveInbox(ctx)
	case "sentitems", "drafts", "deleteditems", "junkemail", "archive":
		p.mu.Lock()
		cached := p.wellKnownID[key]
		p.mu.Unlock()
		if cached != "" {
			return cached, nil
		}
		q := url.Values{}
		q.Set("$select", "id")
		var f graphFolder
		if err := p.getJSON(ctx, "/me/mailFolders/"+key, q, &f); err != nil {
			return "", err
		}
		id := strings.TrimSpace(f.ID)
		if id == "" {
			return "", fmt.Errorf("%w: graph folder response omitted id", domain.ErrUnavailable)
		}
		p.mu.Lock()
		p.wellKnownID[key] = id
		p.mu.Unlock()
		return id, nil
	default:
		if strings.TrimSpace(folderOrWellKnown) == "" {
			return "", fmt.Errorf("%w: destination folder is required", domain.ErrInvalid)
		}
		return strings.TrimSpace(folderOrWellKnown), nil
	}
}
