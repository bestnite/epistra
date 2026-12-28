package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
	"mail/internal/textsafe"
)

const (
	retryBaseDelay = 30 * time.Second
	maxRetryDelay  = time.Hour
	maxRetryAfter  = time.Hour
)

// DeliveryResult is the outcome of one processed job in a delivery pass.
type DeliveryResult struct {
	JobID         string `json:"jobId"`
	DestinationID string `json:"destinationId"`
	Status        string `json:"status"` // sent, pending, failed, canceled, skipped
	Attempts      int    `json:"attempts"`
	HTTPStatus    int    `json:"httpStatus,omitempty"`
	Error         string `json:"error,omitempty"`
}

// DeliveryReport summarizes one DeliverDue pass.
type DeliveryReport struct {
	Paused   bool             `json:"paused,omitempty"`
	Checked  int              `json:"checked"`
	Sent     int              `json:"sent"`
	Retrying int              `json:"retrying"`
	Failed   int              `json:"failed"`
	Canceled int              `json:"canceled"`
	Results  []DeliveryResult `json:"results,omitempty"`
}

func ntfyURL(dest *domain.Destination) string {
	return strings.TrimRight(strings.TrimSpace(dest.Endpoint), "/") + "/" + url.PathEscape(strings.TrimSpace(dest.Topic))
}

func validHeaderName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '!' || c == '#' || c == '$' || c == '%' || c == '&' || c == '\'' || c == '*' ||
			c == '+' || c == '-' || c == '.' || c == '^' || c == '_' || c == '`' || c == '|' || c == '~'
		if !ok {
			return false
		}
	}
	switch strings.ToLower(name) {
	case "host", "content-length", "content-type", "transfer-encoding", "connection", "x-event-id", "title", "priority", "click", "authorization":
		return false
	}
	return true
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var t interface{ Timeout() bool }
	if errors.As(err, &t) && t.Timeout() {
		return true
	}
	return false
}

func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(value); err == nil {
		if secs < 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(value); err == nil {
		d := t.Sub(now)
		if d < 0 {
			return 0, false
		}
		return d, true
	}
	return 0, false
}

type httpOutcome struct {
	status        int
	retryAfter    time.Duration
	hasRetryAfter bool
	errCategory   string
	interrupted   bool
}

func (e *Engine) doHTTP(ctx context.Context, service string, makeReq func(context.Context) (*http.Request, error)) httpOutcome {
	if e.clientFor == nil {
		return httpOutcome{errCategory: "client_unavailable"}
	}
	timeout := e.requestTimeout(ctx)
	client := e.clientFor(service, timeout)
	if client == nil {
		return httpOutcome{errCategory: "client_unavailable"}
	}
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := makeReq(attemptCtx)
	if err != nil {
		if ctx.Err() != nil {
			return httpOutcome{interrupted: true, errCategory: "canceled"}
		}
		return httpOutcome{errCategory: "request_build_failed"}
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return httpOutcome{interrupted: true, errCategory: "canceled"}
		}
		if isTimeoutError(err) || errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
			return httpOutcome{errCategory: "timeout"}
		}
		return httpOutcome{errCategory: "network_error"}
	}
	defer resp.Body.Close()
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	status := resp.StatusCode
	if status >= 200 && status < 300 {
		return httpOutcome{status: status}
	}
	out := httpOutcome{status: status, errCategory: "http_status_" + strconv.Itoa(status)}
	if v := resp.Header.Get("Retry-After"); v != "" {
		if d, ok := parseRetryAfter(v, e.clock()); ok {
			out.retryAfter = d
			out.hasRetryAfter = true
		}
	}
	if status == http.StatusTooManyRequests && service == KindTelegram && !out.hasRetryAfter {
		if d := parseTelegramRetryAfter(rawBody); d > 0 {
			out.retryAfter = d
			out.hasRetryAfter = true
		}
	}
	return out
}

// parseTelegramRetryAfter extracts Telegram Bot API parameters.retry_after on
// a 429 response. The body is bounded by the caller and never logged.
func parseTelegramRetryAfter(raw []byte) time.Duration {
	var env struct {
		Parameters struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return 0
	}
	if env.Parameters.RetryAfter <= 0 {
		return 0
	}
	return time.Duration(env.Parameters.RetryAfter) * time.Second
}

func isRetryableOutcome(o httpOutcome) bool {
	if o.status == 0 {
		return o.errCategory == "timeout" || o.errCategory == "network_error"
	}
	return o.status == 408 || o.status == 429 || o.status >= 500
}

// deliveryOptions is the frozen presentation state used for one delivery
// attempt. Privacy is always re-intersected with the destination's current cap
// before delivery; other fields come from the job snapshot.
type deliveryOptions struct {
	level       string
	priority    int
	titleFormat string
	clickLink   bool
	eventType   string
	locale      string
	actionToken string
}

// defaultClickLink preserves each channel's historical link behavior. ntfy
// links are opt-in on the destination; Webhook and Web Push payloads have
// always carried the authenticated deep link unless a rule disables it.
func defaultClickLink(dest *domain.Destination) bool {
	if strings.TrimSpace(dest.Kind) == KindNtfy {
		return dest.ClickLink
	}
	return true
}

func testDeliveryOptions(dest *domain.Destination) deliveryOptions {
	return deliveryOptions{
		level:       canonicalPrivacy(dest.PrivacyMax),
		priority:    dest.Priority,
		titleFormat: dest.TitleFormat,
		clickLink:   defaultClickLink(dest),
		eventType:   EventTypeNewMail,
	}
}

func deliveryOptionsForJob(job *domain.NotificationJob, dest *domain.Destination) deliveryOptions {
	opt := deliveryOptions{
		level:       canonicalPrivacy(dest.PrivacyMax),
		priority:    dest.Priority,
		titleFormat: dest.TitleFormat,
		clickLink:   defaultClickLink(dest),
		eventType:   EventTypeNewMail,
	}
	if job.PrivacyLevel != "" {
		opt.level = stricterPrivacy(job.PrivacyLevel, opt.level)
	}
	if job.Delivery != nil {
		opt.priority = job.Delivery.Priority
		opt.titleFormat = job.Delivery.TitleFormat
		opt.clickLink = job.Delivery.ClickLink
	}
	return opt
}

// buildDeliveryRequest renders the definitive outbound request from frozen
// field values. Only fields already intersected with current permissions may
// be present in fields. Secrets are added only as headers.
func buildDeliveryRequest(ctx context.Context, dest *domain.Destination, secret *domain.DestinationSecret, eventID, typ string, receivedAt time.Time, fields map[string]string, deepURL string, isTest bool, opt deliveryOptions) (*http.Request, error) {
	var req *http.Request
	var err error
	switch strings.TrimSpace(dest.Kind) {
	case KindNtfy:
		title := "Test notification"
		body := "This is a test notification."
		if !isTest {
			title = renderEventTitle(opt.eventType, opt.level, opt.titleFormat, fields)
			body = buildEventNtfyBody(opt.eventType, opt.level, fields)
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, ntfyURL(dest), strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
		req.Header.Set("Title", title)
		if opt.priority >= 1 && opt.priority <= 5 {
			req.Header.Set("Priority", strconv.Itoa(opt.priority))
		}
		if !isTest && opt.clickLink && deepURL != "" {
			req.Header.Set("Click", deepURL)
		}
		if secret != nil && secret.Token != "" {
			req.Header.Set("Authorization", "Bearer "+secret.Token)
		}
	case KindWebhook:
		body, err := buildWebhookJSON(eventID, typ, receivedAt, deepURL, fields)
		if err != nil {
			return nil, err
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(dest.Endpoint), strings.NewReader(string(body)))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if secret != nil && secret.Token != "" {
			if secret.Header != "" {
				req.Header.Set(secret.Header, secret.Token)
			} else {
				req.Header.Set("Authorization", "Bearer "+secret.Token)
			}
		}
	case KindTelegram:
		req, err = buildTelegramRequest(ctx, dest, secret, fields, deepURL, isTest, opt)
		if err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("unsupported destination kind")
	}
	req.Header.Set("User-Agent", "mail-notifications/1")
	req.Header.Set("X-Event-ID", eventID)
	return req, nil
}

type preflight struct {
	dest            *domain.Destination
	secret          *domain.DestinationSecret
	fields          map[string]string
	frozen          frozenPayload
	opt             deliveryOptions
	cancelReason    string
	failureCategory string
}

// preflight revalidates everything that must hold before every attempt:
// notifications and destination enabled, destination identity (fingerprint)
// unchanged, endpoint allowed and allowed optional fields re-intersected with
// the destination's current disclosure limit. Full-level targets fetch the
// plain-text body excerpt here, after the sync transaction has committed.
func (e *Engine) preflight(ctx context.Context, job *domain.NotificationJob) (*preflight, error) {
	dest, err := e.store.Destinations().GetDestination(ctx, job.DestinationID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return &preflight{cancelReason: "destination_removed"}, nil
		}
		return nil, err
	}
	if _, err := e.store.Mailboxes().GetMailbox(ctx, job.MailboxID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return &preflight{cancelReason: "mailbox_removed"}, nil
		}
		return nil, err
	}
	frozen := decodeFrozenPayload(job.Payload, job)
	if frozen.Type == EventTypeMailboxAuthFailed {
		enabled, err := e.settings.Bool(ctx, "", settings.KeyNotifyMailboxAuthAlerts)
		if err != nil {
			return nil, err
		}
		if !enabled {
			return &preflight{cancelReason: "auth_alerts_disabled"}, nil
		}
	} else {
		enabled, err := e.settings.Bool(ctx, job.MailboxID, settings.KeyNotifyEnabled)
		if err != nil {
			return nil, err
		}
		if !enabled {
			return &preflight{cancelReason: "notifications_disabled"}, nil
		}
	}
	if !dest.Enabled {
		return &preflight{cancelReason: "destination_disabled"}, nil
	}
	if job.EndpointHash != "" && Fingerprint(dest) != job.EndpointHash {
		return &preflight{cancelReason: "destination_changed"}, nil
	}
	if err := e.ValidateDestination(ctx, dest); err != nil {
		return &preflight{cancelReason: "destination_invalid"}, nil
	}
	opt := deliveryOptionsForJob(job, dest)
	opt.eventType = frozen.Type
	if opt.eventType == "" {
		opt.eventType = EventTypeNewMail
	}
	level := opt.level
	fields, _ := effectiveDeliveryFields(job.AllowedFields, level, &frozen)
	if permittedFields(level)["body_excerpt"] &&
		hasListValue(job.AllowedFields, "body_excerpt") &&
		!textsafe.LooksLikeVerificationSubject(frozen.Subject) {
		limit := bodyExcerptLimit(dest)
		if e.bodyExcerpt != nil {
			excerpt, err := e.bodyExcerpt(ctx, job.MailboxID, job.MessageID)
			if err == nil {
				excerpt = sanitizeText(excerpt)
				if limit > 0 {
					excerpt = truncateRunes(excerpt, limit)
				}
				if excerpt != "" {
					fields["body_excerpt"] = excerpt
				}
			}
		}
		if strings.TrimSpace(dest.Kind) == KindTelegram &&
			normaliseTelegramFormat(dest.Format) == FormatHTML && e.bodyExcerptHTML != nil {
			if raw, err := e.bodyExcerptHTML(ctx, job.MailboxID, job.MessageID); err == nil {
				if rich := sanitizeTelegramHTML(raw, limit); rich != "" {
					fields["body_excerpt_html"] = rich
				}
			}
		}
	}
	pre := &preflight{dest: dest, fields: fields, frozen: frozen, opt: opt}
	secret, err := e.loadSecret(dest)
	if err != nil {
		pre.failureCategory = "secret_unavailable"
		if err.Error() == "secret_invalid" {
			pre.failureCategory = "secret_invalid"
		}
		return pre, nil
	}
	pre.secret = secret
	return pre, nil
}

func hasListValue(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func (e *Engine) createLink(ctx context.Context, job *domain.NotificationJob, now time.Time) (string, error) {
	base := ""
	if e.publicBaseURL != nil {
		base = strings.TrimSpace(e.publicBaseURL())
	}
	if base == "" {
		return "", nil
	}
	const linkExpiryDays = 30
	token := domain.RandomToken(24)
	_, providerID, _ := domain.ParseMessageID(job.MessageID)
	link := &domain.NotifyLink{
		TokenHash:  HashLinkToken(token),
		MailboxID:  job.MailboxID,
		MessageID:  job.MessageID,
		ProviderID: providerID,
		CreatedAt:  now,
		ExpiresAt:  now.Add(linkExpiryDays * 24 * time.Hour),
	}
	if err := e.store.Links().CreateLink(ctx, link); err != nil {
		return "", err
	}
	return strings.TrimRight(base, "/") + "/open/" + token, nil
}

func (e *Engine) backoffDelay(attempts int, outcome httpOutcome) time.Duration {
	var delay time.Duration
	if outcome.hasRetryAfter && outcome.retryAfter > 0 {
		delay = outcome.retryAfter
		if delay > maxRetryAfter {
			delay = maxRetryAfter
		}
	} else {
		shift := attempts - 1
		if shift < 0 {
			shift = 0
		}
		if shift > 10 {
			shift = 10
		}
		delay = retryBaseDelay * time.Duration(1<<uint(shift))
		if delay > maxRetryDelay || delay <= 0 {
			delay = maxRetryDelay
		}
	}
	delay = e.jitter(delay)
	if delay > maxRetryDelay {
		delay = maxRetryDelay
	}
	if delay < time.Second {
		delay = time.Second
	}
	return delay
}

func (e *Engine) finishAttemptFailure(ctx context.Context, job *domain.NotificationJob, res DeliveryResult, status int, category string, retryable bool, retryAfter time.Duration, hasRetryAfter bool) (DeliveryResult, error) {
	now := e.clock()
	job.LastError = category
	job.LastHTTPStatus = status
	job.UpdatedAt = now
	if retryable && job.Attempts < job.MaxAttempts {
		outcome := httpOutcome{status: status, errCategory: category, retryAfter: retryAfter, hasRetryAfter: hasRetryAfter}
		delay := e.backoffDelay(job.Attempts, outcome)
		job.Status = "pending"
		job.NextAttemptAt = now.Add(delay)
		job.FinishedAt = time.Time{}
		res.Status = "pending"
	} else {
		job.Status = "failed"
		job.FinishedAt = now
		job.NextAttemptAt = time.Time{}
		res.Status = "failed"
	}
	if err := e.store.Jobs().UpdateJob(ctx, job); err != nil {
		return res, err
	}
	res.Error = category
	res.HTTPStatus = status
	res.Attempts = job.Attempts
	return res, nil
}

func (e *Engine) deliverJob(ctx context.Context, jobID string) (DeliveryResult, error) {
	if err := e.lockDelivery(ctx); err != nil {
		return DeliveryResult{JobID: jobID, Status: "skipped"}, err
	}
	defer e.unlockDelivery()

	job, err := e.store.Jobs().GetJob(ctx, jobID)
	if err != nil {
		return DeliveryResult{JobID: jobID}, err
	}
	res := DeliveryResult{JobID: job.ID, DestinationID: job.DestinationID, Attempts: job.Attempts}
	if job.Status != "pending" {
		res.Status = "skipped"
		return res, nil
	}
	now := e.clock()
	pre, err := e.preflight(ctx, job)
	if err != nil {
		return res, err
	}
	if pre.cancelReason != "" {
		job.Status = "canceled"
		job.LastError = pre.cancelReason
		job.FinishedAt = now
		job.UpdatedAt = now
		if err := e.store.Jobs().UpdateJob(ctx, job); err != nil {
			return res, err
		}
		res.Status = "canceled"
		res.Error = pre.cancelReason
		return res, nil
	}
	if pre.failureCategory != "" {
		job.Status = "failed"
		job.LastError = pre.failureCategory
		job.FinishedAt = now
		job.UpdatedAt = now
		if err := e.store.Jobs().UpdateJob(ctx, job); err != nil {
			return res, err
		}
		res.Status = "failed"
		res.Error = pre.failureCategory
		return res, nil
	}

	if job.MaxAttempts <= 0 {
		budget, err := e.retryBudget(ctx)
		if err != nil {
			return res, err
		}
		job.MaxAttempts = budget + 1
	}
	job.Attempts++
	job.Status = "sending"
	job.UpdatedAt = now
	if err := e.store.Jobs().UpdateJob(ctx, job); err != nil {
		return res, err
	}
	res.Attempts = job.Attempts

	deepURL := ""
	dest := pre.dest
	opt := pre.opt
	typ := pre.frozen.Type
	if typ == "" {
		typ = EventTypeNewMail
	}
	opt.eventType = typ
	opt.locale = e.telegramLocale(ctx, job.MailboxID)
	if e.publicBaseURL != nil && strings.TrimSpace(e.publicBaseURL()) != "" {
		if opt.clickLink {
			if typ == EventTypeMailboxAuthFailed {
				deepURL = strings.TrimRight(strings.TrimSpace(e.publicBaseURL()), "/") + "/settings/connections"
			} else {
				link, err := e.createLink(ctx, job, now)
				if err != nil {
					if ctx.Err() != nil {
						return res, ctx.Err()
					}
					return e.finishAttemptFailure(ctx, job, res, 0, "link_unavailable", true, 0, false)
				}
				deepURL = link
			}
		}
	}
	if strings.TrimSpace(dest.Kind) == KindTelegram && typ == EventTypeNewMail && job.MessageID != "" && isPrivateTelegramChat(dest.ChatID) {
		token, err := e.createTelegramAction(ctx, job, dest, now)
		if err != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			return e.finishAttemptFailure(ctx, job, res, 0, "action_unavailable", true, 0, false)
		}
		opt.actionToken = token
	}

	var outcome httpOutcome
	if strings.TrimSpace(dest.Kind) == KindWebPush {
		outcome = e.sendWebPush(ctx, dest, pre.secret, opt, job.EventID, typ, pre.frozen.ReceivedAt, pre.fields, deepURL, false)
	} else {
		outcome = e.doHTTP(ctx, dest.Kind, func(attemptCtx context.Context) (*http.Request, error) {
			return buildDeliveryRequest(attemptCtx, dest, pre.secret, job.EventID, typ, pre.frozen.ReceivedAt, pre.fields, deepURL, false, opt)
		})
	}
	if outcome.interrupted {
		// The process or request context was canceled; return the job to pending
		// without charging a retry delay so recovery is immediate next start.
		bg := context.WithoutCancel(ctx)
		job.Status = "pending"
		job.LastError = "interrupted"
		job.NextAttemptAt = e.clock()
		job.UpdatedAt = e.clock()
		_ = e.store.Jobs().UpdateJob(bg, job)
		res.Status = "pending"
		res.Error = "interrupted"
		return res, ctx.Err()
	}
	if outcome.errCategory == "" {
		done := e.clock()
		job.Status = "sent"
		job.LastError = ""
		job.LastHTTPStatus = outcome.status
		job.NextAttemptAt = time.Time{}
		job.FinishedAt = done
		job.UpdatedAt = done
		if err := e.store.Jobs().UpdateJob(ctx, job); err != nil {
			return res, err
		}
		res.Status = "sent"
		res.HTTPStatus = outcome.status
		res.Attempts = job.Attempts
		return res, nil
	}
	return e.finishAttemptFailure(ctx, job, res, outcome.status, outcome.errCategory, isRetryableOutcome(outcome), outcome.retryAfter, outcome.hasRetryAfter)
}

// DeliverDue makes one delivery pass over due pending jobs. It respects the
// injected Paused gate and returns after each due job has been attempted once.
// A failure on one job or channel never affects another job.
func (e *Engine) DeliverDue(ctx context.Context) (DeliveryReport, error) {
	report := DeliveryReport{Results: []DeliveryResult{}}
	if e.paused != nil && e.paused() {
		report.Paused = true
		return report, nil
	}
	now := e.clock()
	seen := map[string]bool{}
	const batch = 50
	for {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		jobs, err := e.store.Jobs().ListDueJobs(ctx, now, batch)
		if err != nil {
			return report, err
		}
		progressed := false
		for i := range jobs {
			job := &jobs[i]
			if seen[job.ID] {
				continue
			}
			seen[job.ID] = true
			if job.Status != "pending" || job.NextAttemptAt.After(now) {
				continue
			}
			res, err := e.deliverJob(ctx, job.ID)
			if err != nil {
				if ctx.Err() != nil {
					return report, ctx.Err()
				}
				return report, err
			}
			if res.Status == "skipped" {
				continue
			}
			report.Checked++
			switch res.Status {
			case "sent":
				report.Sent++
			case "pending":
				report.Retrying++
			case "failed":
				report.Failed++
			case "canceled":
				report.Canceled++
			}
			report.Results = append(report.Results, res)
			progressed = true
		}
		if !progressed || len(jobs) < batch {
			break
		}
	}
	return report, nil
}

// ReplayJob re-queues a terminal failed job for the same destination after
// explicit confirmation and makes one delivery attempt synchronously. The job
// row and event id are reused; the retry budget is extended from the current
// attempt count. If the destination was removed, disabled or changed since
// enqueue, or notifications are off, the job is canceled instead of being sent
// to a different target.
func (e *Engine) ReplayJob(ctx context.Context, jobID string, confirm bool) (*domain.NotificationJob, error) {
	if !confirm {
		return nil, ErrConfirmationRequired
	}
	if err := e.lockDelivery(ctx); err != nil {
		return nil, err
	}
	job, err := e.store.Jobs().GetJob(ctx, jobID)
	if err != nil {
		e.unlockDelivery()
		return nil, err
	}
	if job.Status != "failed" {
		e.unlockDelivery()
		return job, fmt.Errorf("%w: only terminal failed jobs can be replayed", domain.ErrConflict)
	}
	now := e.clock()
	pre, err := e.preflight(ctx, job)
	if err != nil {
		e.unlockDelivery()
		return nil, err
	}
	if pre.cancelReason != "" || pre.failureCategory != "" {
		reason := pre.cancelReason
		if reason == "" {
			reason = pre.failureCategory
		}
		job.Status = "canceled"
		job.LastError = reason
		job.FinishedAt = now
		job.UpdatedAt = now
		err := e.store.Jobs().UpdateJob(ctx, job)
		e.unlockDelivery()
		if err != nil {
			return nil, err
		}
		return job, fmt.Errorf("%w: %s", domain.ErrConflict, reason)
	}
	budget, err := e.retryBudget(ctx)
	if err != nil {
		e.unlockDelivery()
		return nil, err
	}
	job.Status = "pending"
	job.NextAttemptAt = now
	job.FinishedAt = time.Time{}
	job.LastError = ""
	job.LastHTTPStatus = 0
	job.MaxAttempts = job.Attempts + budget + 1
	job.UpdatedAt = now
	if err := e.store.Jobs().UpdateJob(ctx, job); err != nil {
		e.unlockDelivery()
		return nil, err
	}
	e.unlockDelivery()
	if _, err := e.deliverJob(ctx, jobID); err != nil {
		return nil, err
	}
	return e.store.Jobs().GetJob(ctx, jobID)
}

// PruneExpiredLinks removes notification links whose retention elapsed.
func (e *Engine) PruneExpiredLinks(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = e.clock()
	}
	return e.store.Links().DeleteExpiredLinks(ctx, now)
}

// RecoverInterrupted returns jobs left in "sending" by an interrupted process
// to pending (or failed when the attempt budget was exhausted).
func (e *Engine) RecoverInterrupted(ctx context.Context, olderThan time.Time) (int64, error) {
	now := e.clock()
	if olderThan.IsZero() {
		olderThan = now
	}
	jobs, err := e.store.Jobs().ListJobs(ctx, domain.JobQuery{Statuses: []string{"sending"}, Limit: 1000})
	if err != nil {
		return 0, err
	}
	var count int64
	for i := range jobs {
		job := &jobs[i]
		if !job.UpdatedAt.Before(olderThan) {
			continue
		}
		maxAttempts := job.MaxAttempts
		if maxAttempts <= 0 {
			budget, err := e.retryBudget(ctx)
			if err != nil {
				return count, err
			}
			maxAttempts = budget + 1
		}
		if job.Attempts >= maxAttempts {
			job.Status = "failed"
			job.FinishedAt = now
		} else {
			job.Status = "pending"
			job.NextAttemptAt = now
		}
		job.LastError = "interrupted"
		job.UpdatedAt = now
		if err := e.store.Jobs().UpdateJob(ctx, job); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

// Run blocks running the background delivery worker until ctx is canceled.
// The first pass runs immediately; later passes follow PollInterval.
func (e *Engine) Run(ctx context.Context) {
	lastPrune := time.Time{}
	e.workerTick(ctx, &lastPrune)
	timer := time.NewTimer(e.pollInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			e.workerTick(ctx, &lastPrune)
			timer.Reset(e.pollInterval)
		}
	}
}

// Start launches Run on a background goroutine and returns immediately.
func (e *Engine) Start(ctx context.Context) {
	go e.Run(ctx)
}

func (e *Engine) workerTick(ctx context.Context, lastPrune *time.Time) {
	if ctx.Err() != nil {
		return
	}
	now := e.clock()
	_, _ = e.DeliverDue(ctx)
	if lastPrune.IsZero() || now.Sub(*lastPrune) >= time.Minute {
		_, _ = e.PruneExpiredLinks(ctx, now)
		if repo := e.telegramActionRepo(); repo != nil {
			_, _ = repo.DeleteExpiredTelegramActions(ctx, now)
		}
		*lastPrune = now
	}
}
