package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/auth"
	"mail/internal/compose"
	"mail/internal/domain"
	"mail/internal/reader"
	"mail/internal/sync"
)

// ErrorItem is one field-level failure in an API error envelope.
type ErrorItem struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// ErrorEnvelope is the single JSON error shape returned by every /api route,
// including Huma request validation failures and raw-route errors.
type ErrorEnvelope struct {
	Status  int            `json:"status"`
	Title   string         `json:"title"`
	Detail  string         `json:"detail"`
	Code    string         `json:"code,omitempty"`
	Errors  []ErrorItem    `json:"errors,omitempty"`
	Extra   map[string]any `json:"-"`
	headers http.Header
	cause   error
}

// Error implements error.
func (e *ErrorEnvelope) Error() string {
	if e == nil {
		return ""
	}
	if e.Detail != "" {
		return e.Detail
	}
	return e.Title
}

// GetStatus implements huma.StatusError.
func (e *ErrorEnvelope) GetStatus() int {
	if e == nil || e.Status == 0 {
		return http.StatusInternalServerError
	}
	return e.Status
}

// GetHeaders implements huma.HeadersError. It carries response headers such as
// Retry-After for rate-limit failures.
func (e *ErrorEnvelope) GetHeaders() http.Header {
	if e == nil || e.headers == nil {
		return http.Header{}
	}
	return e.headers
}

// Unwrap exposes the original error for errors.Is / errors.As.
func (e *ErrorEnvelope) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// MarshalJSON emits the base envelope fields plus any Extra top-level fields
// (for example a conflicting draft or send attempt). Extra cannot replace core
// envelope keys.
func (e *ErrorEnvelope) MarshalJSON() ([]byte, error) {
	type envelopeAlias ErrorEnvelope
	base, err := json.Marshal((*envelopeAlias)(e))
	if err != nil {
		return nil, err
	}
	if len(e.Extra) == 0 {
		return base, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(base, &fields); err != nil {
		return nil, err
	}
	for key, value := range e.Extra {
		if _, exists := fields[key]; exists {
			continue
		}
		if !validExtraKey(key) {
			continue
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		fields[key] = raw
	}
	return json.Marshal(fields)
}

func validExtraKey(key string) bool {
	if key == "" {
		return false
	}
	for _, r := range key {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// defaultErrorTitle returns the frontend-recognized snake_case error title for
// an HTTP status.
func defaultErrorTitle(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_input"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusMethodNotAllowed:
		return "method_not_allowed"
	case http.StatusConflict:
		return "conflict"
	case http.StatusRequestEntityTooLarge:
		return "too_large"
	case http.StatusUnprocessableEntity:
		return "validation_failed"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusServiceUnavailable:
		return "unavailable"
	case http.StatusGatewayTimeout:
		return "timeout"
	}
	if text := http.StatusText(status); text != "" {
		return strings.ToLower(strings.ReplaceAll(text, " ", "_"))
	}
	return "error"
}

// newEnvelope builds an error envelope without a cause.
func newEnvelope(status int, title, code, detail string) *ErrorEnvelope {
	if title == "" {
		title = defaultErrorTitle(status)
	}
	return &ErrorEnvelope{Status: status, Title: title, Code: code, Detail: detail}
}

// APIError builds a sanitized JSON error with the given HTTP status, optional
// machine code and detail. When code is non-empty it is also used as the
// envelope title so clients can switch on either field.
func APIError(status int, code, detail string) error {
	code = strings.TrimSpace(code)
	title := defaultErrorTitle(status)
	if code != "" {
		title = code
	}
	return &ErrorEnvelope{Status: status, Title: title, Code: code, Detail: detail}
}

// APIErrorExtra builds an APIError carrying extra top-level fields (for
// example current draft or unresolved attempt counts). Core envelope keys
// cannot be overridden by extra.
func APIErrorExtra(status int, code, detail string, extra map[string]any) error {
	err := APIError(status, code, detail).(*ErrorEnvelope)
	if len(extra) > 0 {
		err.Extra = make(map[string]any, len(extra))
		for k, v := range extra {
			err.Extra[k] = v
		}
	}
	return err
}

// ValidationError builds a 422 validation envelope from field errors.
func ValidationError(fields []domain.FieldError) error {
	err := newEnvelope(http.StatusUnprocessableEntity, "validation_failed", "", "validation failed")
	err.Errors = fieldItems(fields)
	return err
}

// FieldError builds a 422 validation envelope for one field.
func FieldError(field, message string) error {
	err := newEnvelope(http.StatusUnprocessableEntity, "validation_failed", "", "validation failed")
	err.Errors = []ErrorItem{{Field: field, Message: message}}
	return err
}

func fieldItems(fields []domain.FieldError) []ErrorItem {
	out := make([]ErrorItem, 0, len(fields))
	for _, f := range fields {
		field := strings.TrimSpace(f.Field)
		message := strings.TrimSpace(f.Message)
		if field == "" && message == "" {
			continue
		}
		out = append(out, ErrorItem{Field: field, Message: message})
	}
	return out
}

func withRetryAfter(err *ErrorEnvelope, wait time.Duration) *ErrorEnvelope {
	if wait < 0 {
		wait = 0
	}
	seconds := int64(math.Ceil(wait.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	if err.headers == nil {
		err.headers = make(http.Header)
	}
	err.headers.Set("Retry-After", fmt.Sprintf("%d", seconds))
	return err
}

// normalizeField turns a Huma validation location ("body.to[0].email",
// "query.limit", "path.id", "header.X-CSRF-Token") into a form field name
// suitable for direct UI mapping while preserving nested indexing.
func normalizeField(location string) string {
	loc := strings.TrimSpace(location)
	for _, prefix := range []string{"body.", "query.", "path.", "header.", "cookie.", "form."} {
		if strings.HasPrefix(loc, prefix) {
			return strings.TrimPrefix(loc, prefix)
		}
	}
	return loc
}

// sanitizeDetail keeps only single-line text without control characters and
// bounds its length. It is used for known-safe validation and conflict details,
// never for raw unexpected errors.
func sanitizeDetail(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		if b.Len() >= 400 {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// MapError converts domain, auth, compose, reader and sync errors into the
// public JSON error envelope. Unknown errors become a sanitized 500 without
// exposing their text. Huma calls this automatically for handler errors
// through the NewErrorWithContext override below, but handlers may also return
// MapError(err) explicitly.
func MapError(err error) error {
	if err == nil {
		return nil
	}
	var existing *ErrorEnvelope
	if errors.As(err, &existing) {
		return normalizeEnvelope(existing)
	}

	var validation *domain.ValidationError
	if errors.As(err, &validation) {
		return validationErrorFromFields(validation.Fields)
	}

	var rateLimit *auth.RateLimitError
	if errors.As(err, &rateLimit) {
		e := newEnvelope(http.StatusTooManyRequests, "rate_limited", "rate_limited", "too many attempts, try again later")
		e.cause = err
		return withRetryAfter(e, rateLimit.RetryAfter)
	}

	var freshAuth *auth.FreshAuthError
	if errors.As(err, &freshAuth) {
		e := newEnvelope(http.StatusForbidden, "reauth_required", "reauth_required", "fresh authentication required")
		e.cause = err
		return e
	}

	var draftConflict *compose.DraftConflictError
	if errors.As(err, &draftConflict) {
		e := newEnvelope(http.StatusConflict, "draft_conflict", "draft_conflict", "draft revision conflict")
		e.cause = err
		if draftConflict.Current != nil {
			e.Extra = map[string]any{"current": wrNormalizeDraft(draftConflict.Current)}
		}
		return e
	}

	var sendConflict *compose.SendConflictError
	if errors.As(err, &sendConflict) {
		code := strings.TrimSpace(sendConflict.Code)
		if code == "" {
			code = "conflict"
		}
		detail := sanitizeDetail(sendConflict.Detail)
		if detail == "" {
			detail = "send conflict"
		}
		e := newEnvelope(http.StatusConflict, code, code, detail)
		e.cause = err
		extra := map[string]any{}
		if sendConflict.Attempt != nil {
			extra["attempt"] = wrAttemptViewOf(sendConflict.Attempt)
		}
		if len(extra) > 0 {
			e.Extra = extra
		}
		return e
	}

	var tooLarge *compose.TooLargeError
	if errors.As(err, &tooLarge) {
		detail := sanitizeDetail(tooLarge.Error())
		if detail == "" {
			detail = "request is too large"
		}
		e := newEnvelope(http.StatusRequestEntityTooLarge, "too_large", "too_large", detail)
		e.cause = err
		extra := map[string]any{}
		if tooLarge.LimitBytes > 0 {
			extra["limitBytes"] = tooLarge.LimitBytes
		}
		if tooLarge.LimitMB > 0 {
			extra["limitMB"] = tooLarge.LimitMB
		}
		if len(extra) > 0 {
			e.Extra = extra
		}
		return e
	}

	var uploadInUse *compose.UploadInUseError
	if errors.As(err, &uploadInUse) {
		detail := "upload is still referenced"
		switch uploadInUse.Reason {
		case "draft":
			detail = "upload is still referenced by a saved draft"
		case "signature":
			detail = "upload is still referenced by a signature"
		case "attempt":
			detail = "upload is still referenced by a send attempt"
		}
		e := newEnvelope(http.StatusConflict, "upload_in_use", "upload_in_use", detail)
		e.cause = err
		e.Extra = map[string]any{"uploadId": uploadInUse.UploadID, "reason": uploadInUse.Reason}
		return e
	}

	var uploadRef *compose.UploadRefError
	if errors.As(err, &uploadRef) {
		field := uploadRef.Field
		if field == "" {
			field = "uploads"
		}
		message := sanitizeDetail(uploadRef.Detail)
		if message == "" && uploadRef.Reason != nil {
			message = uploadRef.Reason.Error()
		}
		if message == "" {
			message = "invalid upload reference"
		}
		e := newEnvelope(http.StatusUnprocessableEntity, "validation_failed", "", "validation failed")
		e.cause = err
		e.Errors = []ErrorItem{{Field: field, Message: message}}
		if len(uploadRef.UploadIDs) > 0 {
			e.Extra = map[string]any{"uploadIds": append([]string(nil), uploadRef.UploadIDs...)}
		}
		return e
	}

	var reasonErr *reader.ReasonError
	if errors.As(err, &reasonErr) {
		return mapReasonError(reasonErr)
	}

	var syncErr *sync.SyncError
	if errors.As(err, &syncErr) {
		category := strings.TrimSpace(syncErr.Category)
		if category == "" {
			category = "sync_failed"
		}
		if category == "paused" {
			e := newEnvelope(http.StatusConflict, "workers_paused", "workers_paused", "background workers are paused")
			e.cause = err
			return e
		}
		status := http.StatusServiceUnavailable
		if category == "timeout" {
			status = http.StatusGatewayTimeout
			return withCause(newEnvelope(status, "timeout", "timeout", "upstream request timed out"), err)
		}
		return withCause(newEnvelope(status, "unavailable", "unavailable", "sync is temporarily unavailable"), err)
	}

	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return withCause(newEnvelope(http.StatusGatewayTimeout, "timeout", "timeout", "request timed out"), err)
	}

	switch {
	case errors.Is(err, domain.ErrNotFound):
		return withCause(newEnvelope(http.StatusNotFound, "not_found", "not_found", "not found"), err)
	case errors.Is(err, domain.ErrUnauthorized):
		return withCause(newEnvelope(http.StatusUnauthorized, "unauthorized", "unauthorized", "authentication required"), err)
	case errors.Is(err, domain.ErrForbidden):
		return withCause(newEnvelope(http.StatusForbidden, "forbidden", "forbidden", "forbidden"), err)
	case errors.Is(err, domain.ErrConflict):
		return withCause(newEnvelope(http.StatusConflict, "conflict", "conflict", "conflict"), err)
	case errors.Is(err, domain.ErrInvalid):
		return withCause(newEnvelope(http.StatusBadRequest, "invalid_input", "invalid_input", "invalid input"), err)
	case errors.Is(err, domain.ErrTooLarge):
		return withCause(newEnvelope(http.StatusRequestEntityTooLarge, "too_large", "too_large", "request is too large"), err)
	case errors.Is(err, domain.ErrUnsupported):
		return withCause(newEnvelope(http.StatusUnprocessableEntity, "unsupported", "unsupported", "operation is not supported"), err)
	case errors.Is(err, domain.ErrUnavailable):
		return withCause(newEnvelope(http.StatusServiceUnavailable, "unavailable", "unavailable", "service is temporarily unavailable"), err)
	case errors.Is(err, domain.ErrRateLimited):
		e := newEnvelope(http.StatusTooManyRequests, "rate_limited", "rate_limited", "too many requests, try again later")
		return withCause(withRetryAfterDefault(e), err)
	case errors.Is(err, domain.ErrDisabled):
		return withCause(newEnvelope(http.StatusForbidden, "disabled", "disabled", "feature is disabled"), err)
	}

	return &ErrorEnvelope{
		Status: http.StatusInternalServerError,
		Title:  "internal_error",
		Code:   "internal_error",
		Detail: "internal server error",
	}
}

func withCause(e *ErrorEnvelope, cause error) *ErrorEnvelope {
	e.cause = cause
	return e
}

func withRetryAfterDefault(e *ErrorEnvelope) *ErrorEnvelope {
	if e.headers == nil {
		e.headers = make(http.Header)
	}
	if e.headers.Get("Retry-After") == "" {
		e.headers.Set("Retry-After", "1")
	}
	return e
}

func validationErrorFromFields(fields []domain.FieldError) *ErrorEnvelope {
	e := newEnvelope(http.StatusUnprocessableEntity, "validation_failed", "", "validation failed")
	e.Errors = fieldItems(fields)
	return e
}

func normalizeEnvelope(e *ErrorEnvelope) *ErrorEnvelope {
	if e.Status == 0 {
		e.Status = http.StatusInternalServerError
	}
	if e.Title == "" {
		e.Title = defaultErrorTitle(e.Status)
	}
	if e.Detail == "" {
		e.Detail = e.Title
	}
	return e
}

func mapReasonError(re *reader.ReasonError) *ErrorEnvelope {
	status := http.StatusUnprocessableEntity
	title := "unsupported"
	detail := "operation is not supported"
	if re != nil && re.Sentinel != nil {
		switch {
		case errors.Is(re.Sentinel, domain.ErrNotFound):
			status, title, detail = http.StatusNotFound, "not_found", "not found"
		case errors.Is(re.Sentinel, domain.ErrUnauthorized):
			status, title, detail = http.StatusUnauthorized, "unauthorized", "authentication required"
		case errors.Is(re.Sentinel, domain.ErrForbidden):
			status, title, detail = http.StatusForbidden, "forbidden", "forbidden"
		case errors.Is(re.Sentinel, domain.ErrConflict):
			status, title, detail = http.StatusConflict, "conflict", "conflict"
		case errors.Is(re.Sentinel, domain.ErrInvalid):
			status, title, detail = http.StatusUnprocessableEntity, "invalid_input", "invalid input"
		case errors.Is(re.Sentinel, domain.ErrTooLarge):
			status, title, detail = http.StatusRequestEntityTooLarge, "too_large", "request is too large"
		case errors.Is(re.Sentinel, domain.ErrUnavailable):
			status, title, detail = http.StatusServiceUnavailable, "unavailable", "unavailable"
		case errors.Is(re.Sentinel, domain.ErrRateLimited):
			status, title, detail = http.StatusTooManyRequests, "rate_limited", "rate limited"
		case errors.Is(re.Sentinel, domain.ErrDisabled):
			status, title, detail = http.StatusForbidden, "disabled", "disabled"
		}
	}
	code := strings.TrimSpace(re.Reason)
	e := newEnvelope(status, title, code, detail)
	if re != nil {
		e.cause = re
		if msg := sanitizeDetail(re.Message); msg != "" {
			e.Detail = msg
		}
		if code != "" {
			e.Extra = map[string]any{"reason": code}
		}
	}
	return e
}

// newHumaError replaces huma.NewError so every validation/internal error is
// serialized as an ErrorEnvelope.
func newHumaError(status int, message string, errs ...error) huma.StatusError {
	// Huma calls NewError(0, "") at registration time to discover the schema of
	// error responses. Return a valid empty envelope for that probe.
	if status == 0 && message == "" && len(errs) == 0 {
		return &ErrorEnvelope{}
	}

	// Handler errors that do not implement StatusError reach Huma's generic
	// branch as NewErrorWithContext(ctx, 500, "unexpected error occurred", err).
	// Map known domain/service errors to their proper status and sanitize all
	// unknown errors.
	if len(errs) == 1 && (status == http.StatusInternalServerError || status == 0) &&
		(message == "unexpected error occurred" || message == "") {
		mapped := MapError(errs[0])
		if env, ok := mapped.(*ErrorEnvelope); ok {
			return normalizeEnvelope(env)
		}
	}

	title := defaultErrorTitle(status)
	detail := sanitizeDetail(message)
	if detail == "" {
		detail = http.StatusText(status)
	}
	if status >= http.StatusInternalServerError && message != "validation failed" {
		detail = "internal server error"
	}
	env := newEnvelope(status, title, "", detail)
	// Internal failures never echo wrapped error text or request values. Only
	// client validation errors carry per-field details.
	if status >= http.StatusInternalServerError {
		return env
	}
	var items []ErrorItem
	for _, err := range errs {
		if err == nil {
			continue
		}
		items = append(items, errorItemsFrom(err)...)
	}
	if len(items) > 0 {
		env.Errors = items
	}
	return env
}

func errorItemsFrom(err error) []ErrorItem {
	var env *ErrorEnvelope
	if errors.As(err, &env) {
		return append([]ErrorItem(nil), env.Errors...)
	}
	var validation *domain.ValidationError
	if errors.As(err, &validation) {
		return fieldItems(validation.Fields)
	}
	var detailer huma.ErrorDetailer
	if errors.As(err, &detailer) {
		d := detailer.ErrorDetail()
		if d == nil {
			return nil
		}
		field := normalizeField(d.Location)
		message := sanitizeDetail(d.Message)
		if field == "" && message == "" {
			return nil
		}
		return []ErrorItem{{Field: field, Message: message}}
	}
	msg := sanitizeDetail(err.Error())
	if msg == "" {
		return nil
	}
	return []ErrorItem{{Message: msg}}
}

func init() {
	huma.NewError = newHumaError
	huma.NewErrorWithContext = func(_ huma.Context, status int, msg string, errs ...error) huma.StatusError {
		return newHumaError(status, msg, errs...)
	}
}
