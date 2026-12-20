package compose

import (
	"errors"
	"fmt"
	"strings"

	"mail/internal/domain"
)

// Upload reference sentinels. They classify why a draft or send could not use
// a referenced Upload; errors.Is works on *UploadRefError and on domain.ErrInvalid.
var (
	// ErrUploadPending means the referenced upload id has no stored row yet.
	ErrUploadPending = errors.New("upload pending")
	// ErrUploadMissing means the upload row exists but its private file is gone.
	ErrUploadMissing = errors.New("upload missing")
	// ErrUploadNotOwned means the upload belongs to another mailbox or is a
	// non-inline global asset that a draft may not reference.
	ErrUploadNotOwned = errors.New("upload not owned")
	// ErrUploadFailed means the upload exists but is unusable (wrong kind, size
	// mismatch or unreadable storage).
	ErrUploadFailed = errors.New("upload failed")
	// ErrUploadInUse means DeleteUpload refused because a draft, signature or
	// unresolved attempt still references the upload.
	ErrUploadInUse = errors.New("upload in use")
)

// UploadRefError reports invalid upload references on a draft save or send.
type UploadRefError struct {
	Reason    error
	UploadIDs []string
	Field     string
	Detail    string
}

func (e *UploadRefError) Error() string {
	if e == nil {
		return "invalid upload reference"
	}
	msg := e.Reason.Error()
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	if len(e.UploadIDs) > 0 {
		msg = fmt.Sprintf("%s [%s]", msg, strings.Join(e.UploadIDs, ", "))
	}
	return msg
}

// Unwrap exposes the reason sentinel.
func (e *UploadRefError) Unwrap() error { return e.Reason }

// Is classifies upload reference failures as validation errors (domain.ErrInvalid)
// in addition to the specific sentinel.
func (e *UploadRefError) Is(target error) bool {
	if target == domain.ErrInvalid {
		return true
	}
	return errors.Is(e.Reason, target)
}

// UploadInUseError reports that an upload is still referenced.
type UploadInUseError struct {
	UploadID string
	Reason   string // "draft", "signature" or "attempt"
}

func (e *UploadInUseError) Error() string {
	if e == nil {
		return "upload in use"
	}
	return fmt.Sprintf("upload is referenced by %s", e.Reason)
}

// Unwrap maps the failure to domain.ErrConflict (HTTP 409).
func (e *UploadInUseError) Unwrap() error { return domain.ErrConflict }

// DraftConflictError reports an optimistic concurrency or state conflict and
// carries the stored draft revision so callers can offer reload or duplicate.
type DraftConflictError struct {
	Current *domain.Draft
	Reason  string
}

func (e *DraftConflictError) Error() string {
	if e == nil {
		return "draft conflict"
	}
	if e.Reason != "" {
		return "draft conflict: " + e.Reason
	}
	return "draft conflict"
}

// Unwrap maps the conflict to domain.ErrConflict (HTTP 409).
func (e *DraftConflictError) Unwrap() error { return domain.ErrConflict }

// Send conflict codes used by SendConflictError.Code.
const (
	SendConflictInProgress               = "send_in_progress"
	SendConflictRevisionAlreadyAttempted = "revision_already_attempted"
	SendConflictDraftNotSendable         = "draft_not_sendable"
	SendConflictAttemptPending           = "attempt_pending"
	SendConflictAttemptAccepted          = "attempt_accepted"
	SendConflictConfirmUnknown           = "confirm_unknown_required"
	SendConflictNothingToRetry           = "nothing_to_retry"
	SendConflictIdempotencyKeyReused     = "idempotency_key_reused"
)

// SendConflictError reports a send/retry conflict, optionally carrying the
// attempt that caused it.
type SendConflictError struct {
	Code    string
	Attempt *domain.SendAttempt
	Detail  string
}

func (e *SendConflictError) Error() string {
	if e == nil {
		return "send conflict"
	}
	if e.Detail != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Detail)
	}
	return e.Code
}

// Unwrap maps the conflict to domain.ErrConflict (HTTP 409).
func (e *SendConflictError) Unwrap() error { return domain.ErrConflict }

// TooLargeError reports a per-upload or encoded-message size limit.
type TooLargeError struct {
	LimitBytes int64
	LimitMB    int
	Detail     string
}

func (e *TooLargeError) Error() string {
	if e == nil {
		return "too large"
	}
	if e.LimitMB > 0 {
		if e.Detail != "" {
			return fmt.Sprintf("%s (limit %d MB)", e.Detail, e.LimitMB)
		}
		return fmt.Sprintf("exceeds size limit of %d MB", e.LimitMB)
	}
	if e.Detail != "" {
		return fmt.Sprintf("%s (limit %d bytes)", e.Detail, e.LimitBytes)
	}
	return fmt.Sprintf("exceeds size limit of %d bytes", e.LimitBytes)
}

// Unwrap maps the failure to domain.ErrTooLarge (HTTP 413).
func (e *TooLargeError) Unwrap() error { return domain.ErrTooLarge }
