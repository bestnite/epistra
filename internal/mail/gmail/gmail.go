// Package gmail implements the domain.Provider contract against the Gmail
// REST API. It reads metadata with format=metadata, never marks messages read
// during listing, and submits MIME messages with messages.send.
package gmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mail/internal/domain"
)

const (
	defaultBaseURL  = "https://gmail.googleapis.com/gmail/v1"
	defaultHTTPTime = 30 * time.Second
	defaultJSONMax  = 8 << 20
	maxRawResponse  = 48 << 20
	maxDecodedRaw   = 40 << 20
	maxSendBytes    = 25 << 20
)

// Config constructs a Gmail provider for one mailbox.
type Config struct {
	MailboxID   string
	Email       string
	BaseURL     string
	HTTPClient  *http.Client
	TokenSource func(ctx context.Context) (string, error)
	Now         func() time.Time
	IMAPHost    string
	IMAPPort    int
	// Quota shares the per-mailbox Gmail REST quota bucket across provider
	// instances. Nil disables pacing (used by direct adapter tests).
	Quota *QuotaLimiter
}

// Provider is a Gmail API adapter. It is safe for concurrent use when its
// HTTPClient and TokenSource are.
type Provider struct {
	mailboxID    string
	email        string
	baseURL      string
	client       *http.Client
	tokenSource  func(ctx context.Context) (string, error)
	now          func() time.Time
	quota        *QuotaLimiter
	maxSendBytes int64
	imapHost     string
	imapPort     int
	archiveMu    sync.Mutex
	archiveCache map[string]*domain.MessageMeta
	archiveOrder []string
	archiveBytes int64
}

var _ domain.Provider = (*Provider)(nil)

// New returns a Gmail provider. It never fails; invalid configuration surfaces
// on the first provider call.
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
		quota:        cfg.Quota,
		maxSendBytes: maxSendBytes,
		imapHost:     cfg.IMAPHost,
		imapPort:     cfg.IMAPPort,
	}
}

func (p *Provider) Kind() string { return "gmail" }

func (p *Provider) Close() error { return nil }

// Capabilities reports the supported Gmail operations.
func (p *Provider) Capabilities(ctx context.Context) (domain.CapabilitySet, error) {
	return domain.CapabilitySet{
		Provider:            "gmail",
		Labels:              true,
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

// APIError is a sanitized Gmail API error carrying the HTTP status.
type APIError struct {
	StatusCode  int
	Code        string
	Message     string
	retryAfter  time.Duration
	rateLimited bool
}

func (e *APIError) Error() string {
	if e == nil {
		return "gmail: api error"
	}
	code := e.Code
	if code == "" {
		code = strconv.Itoa(e.StatusCode)
	}
	if e.Message != "" {
		return fmt.Sprintf("gmail api error: HTTP %d (%s): %s", e.StatusCode, code, e.Message)
	}
	return fmt.Sprintf("gmail api error: HTTP %d (%s)", e.StatusCode, code)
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
		return e.StatusCode == http.StatusForbidden && !e.rateLimited
	case domain.ErrNotFound:
		return e.StatusCode == http.StatusNotFound || e.StatusCode == http.StatusGone
	case domain.ErrConflict:
		return e.StatusCode == http.StatusConflict
	case domain.ErrTooLarge:
		return e.StatusCode == http.StatusRequestEntityTooLarge
	case domain.ErrRateLimited:
		return e.StatusCode == http.StatusTooManyRequests || e.rateLimited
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
		e.StatusCode >= 500 || e.rateLimited
}

// RetryAfter returns the server's retry hint when present.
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
		return "gmail: request timed out"
	}
	return "gmail: request failed"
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

func sanitizeProviderMessage(s string) string {
	s = oauthSanitizeText(s)
	s = bearerPattern.ReplaceAllString(s, "Bearer [redacted]")
	s = urlPattern.ReplaceAllString(s, "[redacted-url]")
	s = emailPattern.ReplaceAllString(s, "[redacted-address]")
	if len(s) > 240 {
		s = s[:240]
	}
	return s
}

func oauthSanitizeText(s string) string {
	var b strings.Builder
	space := false
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '\t' || r == '\r' || r == '\n' {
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
	return strings.TrimSpace(b.String())
}

func sanitizeCode(raw string) string {
	raw = strings.ToUpper(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' {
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
	var env struct {
		Error json.RawMessage `json:"error"`
	}
	if len(body) > 0 && json.Unmarshal(body, &env) == nil && len(bytes.TrimSpace(env.Error)) > 0 {
		raw := bytes.TrimSpace(env.Error)
		if raw[0] == '{' {
			var obj struct {
				Code    json.RawMessage `json:"code"`
				Message string          `json:"message"`
				Status  string          `json:"status"`
				Errors  []struct {
					Reason string `json:"reason"`
				} `json:"errors"`
			}
			if json.Unmarshal(raw, &obj) == nil {
				code := obj.Status
				if code == "" && len(obj.Code) > 0 {
					code = strings.Trim(strings.TrimSpace(string(obj.Code)), `"`)
				}
				if c := sanitizeCode(code); c != "" {
					ae.Code = c
				}
				ae.Message = sanitizeProviderMessage(obj.Message)
				ae.rateLimited = quotaError(obj.Status, obj.Message, obj.Errors)
			}
		} else if raw[0] == '"' {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				if c := sanitizeCode(s); c != "" {
					ae.Code = c
				}
			}
		}
	}
	return ae
}

func quotaError(status, message string, errs []struct {
	Reason string `json:"reason"`
}) bool {
	status = strings.ToUpper(strings.TrimSpace(status))
	if status == "RESOURCE_EXHAUSTED" {
		return true
	}
	lowerMessage := strings.ToLower(message)
	if strings.Contains(lowerMessage, "quota exceeded") || strings.Contains(lowerMessage, "rate limit") {
		return true
	}
	for _, item := range errs {
		reason := strings.ToLower(strings.TrimSpace(item.Reason))
		if strings.Contains(reason, "ratelimit") || strings.Contains(reason, "quotaexceeded") ||
			reason == "dailylimitexceeded" {
			return true
		}
	}
	return false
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
		switch opErr.Op {
		case "dial":
			te.ambiguous = false
		default:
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
		return "", fmt.Errorf("%w: gmail access token is unavailable", domain.ErrUnauthorized)
	}
	tok, err := p.tokenSource(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		switch {
		case errors.Is(err, domain.ErrUnauthorized):
			return "", fmt.Errorf("%w: gmail authentication failed", domain.ErrUnauthorized)
		case errors.Is(err, domain.ErrUnavailable):
			return "", fmt.Errorf("%w: gmail authentication unavailable", domain.ErrUnavailable)
		case errors.Is(err, domain.ErrRateLimited):
			return "", fmt.Errorf("%w: gmail authentication rate limited", domain.ErrRateLimited)
		default:
			return "", fmt.Errorf("%w: gmail authentication failed", domain.ErrUnauthorized)
		}
	}
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", fmt.Errorf("%w: gmail access token is empty", domain.ErrUnauthorized)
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

// do performs one authenticated Gmail request. Errors are sanitized; response
// bodies are bounded. Non-2xx responses return an *APIError.
func (p *Provider) do(ctx context.Context, method, path string, query url.Values, body []byte, contentType string, maxBytes int64) (int, http.Header, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, nil, nil, err
	}
	if p.quota != nil {
		if err := p.quota.Wait(ctx, gmailRequestCost(method, path, query)); err != nil {
			return 0, nil, nil, err
		}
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
	req, err := http.NewRequestWithContext(ctx, method, p.endpoint(path, query), reader)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%w: gmail request could not be built", domain.ErrUnavailable)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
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
		return resp.StatusCode, resp.Header, nil, fmt.Errorf("%w: gmail response exceeded the size limit", domain.ErrUnavailable)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, resp.Header, raw, parseAPIError(resp.StatusCode, resp.Header, raw)
	}
	return resp.StatusCode, resp.Header, raw, nil
}

func decodeJSON(body []byte, dst any) error {
	if err := json.Unmarshal(body, dst); err != nil {
		return fmt.Errorf("%w: gmail returned invalid JSON", domain.ErrUnavailable)
	}
	return nil
}

func (p *Provider) doGETJSON(ctx context.Context, path string, query url.Values, dst any) error {
	_, _, body, err := p.do(ctx, http.MethodGet, path, query, nil, "", defaultJSONMax)
	if err != nil {
		return err
	}
	return decodeJSON(body, dst)
}

func (p *Provider) doPOSTJSON(ctx context.Context, path string, query url.Values, payload any, dst any) error {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("%w: gmail request could not be encoded", domain.ErrInvalid)
		}
	}
	_, _, respBody, err := p.do(ctx, http.MethodPost, path, query, body, "application/json", defaultJSONMax)
	if err != nil {
		return err
	}
	if dst != nil && len(respBody) > 0 {
		return decodeJSON(respBody, dst)
	}
	return nil
}

type gmailLabel struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Type           string `json:"type"`
	MessagesTotal  *int64 `json:"messagesTotal"`
	MessagesUnread *int64 `json:"messagesUnread"`
}

type labelsResponse struct {
	Labels []gmailLabel `json:"labels"`
}

func (p *Provider) listLabels(ctx context.Context) ([]gmailLabel, error) {
	var resp labelsResponse
	if err := p.doGETJSON(ctx, "/users/me/labels", nil, &resp); err != nil {
		return nil, err
	}
	return resp.Labels, nil
}

func stableFolderID(mailboxID, labelID string) string {
	return "gfb_" + base64.RawURLEncoding.EncodeToString([]byte(mailboxID+"\x00"+labelID))
}

func gmailRole(labelID string) domain.FolderRole {
	switch strings.ToUpper(strings.TrimSpace(labelID)) {
	case "INBOX":
		return domain.FolderInbox
	case "SENT":
		return domain.FolderSent
	case "DRAFT":
		return domain.FolderDrafts
	case "TRASH":
		return domain.FolderTrash
	case "SPAM":
		return domain.FolderJunk
	default:
		return domain.FolderOther
	}
}

func roleRank(role domain.FolderRole) int {
	switch role {
	case domain.FolderInbox:
		return 0
	case domain.FolderSent:
		return 1
	case domain.FolderDrafts:
		return 2
	case domain.FolderJunk:
		return 3
	case domain.FolderTrash:
		return 4
	case domain.FolderArchive:
		return 5
	default:
		return 6
	}
}

// ListFolders maps Gmail labels onto folders. Gmail's archive is the absence
// of INBOX and therefore has no folder of its own.
func (p *Provider) ListFolders(ctx context.Context) ([]domain.Folder, error) {
	labels, err := p.listLabels(ctx)
	if err != nil {
		return nil, err
	}
	now := p.now()
	seen := make(map[string]bool, len(labels))
	folders := make([]domain.Folder, 0, len(labels))
	for _, l := range labels {
		if l.ID == "" || seen[l.ID] {
			continue
		}
		seen[l.ID] = true
		name := strings.TrimSpace(l.Name)
		if name == "" {
			name = l.ID
		}
		f := domain.Folder{
			ID:         stableFolderID(p.mailboxID, l.ID),
			MailboxID:  p.mailboxID,
			ProviderID: l.ID,
			Name:       name,
			Role:       gmailRole(l.ID),
			UpdatedAt:  now,
		}
		if l.MessagesTotal != nil || l.MessagesUnread != nil {
			f.CountsKnown = true
			if l.MessagesTotal != nil {
				f.TotalCount = int(*l.MessagesTotal)
			}
			if l.MessagesUnread != nil {
				f.UnreadCount = int(*l.MessagesUnread)
			}
		}
		folders = append(folders, f)
	}
	sort.SliceStable(folders, func(i, j int) bool {
		ri, rj := roleRank(folders[i].Role), roleRank(folders[j].Role)
		if ri != rj {
			return ri < rj
		}
		ni, nj := strings.ToLower(folders[i].Name), strings.ToLower(folders[j].Name)
		if ni != nj {
			return ni < nj
		}
		return folders[i].ProviderID < folders[j].ProviderID
	})
	for i := range folders {
		folders[i].SortOrder = i
	}
	return folders, nil
}

// FolderCounts returns the label list with authoritative total/unread counts.
func (p *Provider) FolderCounts(ctx context.Context) ([]domain.Folder, error) {
	return p.ListFolders(ctx)
}
