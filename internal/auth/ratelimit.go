package auth

import (
	"fmt"
	"sync"
	"time"

	"mail/internal/domain"
)

const (
	defaultLimiterWindow = 15 * time.Minute
	defaultLimiterMaxKey = 1024
)

// RateLimitError is returned when authentication attempts are temporarily
// rejected by an in-memory rate limiter. It unwraps to domain.ErrRateLimited
// and carries the suggested retry delay for a Retry-After response header.
type RateLimitError struct {
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	wait := e.RetryAfter
	if wait < 0 {
		wait = 0
	}
	secs := int64((wait + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return fmt.Sprintf("%s: retry after %ds", domain.ErrRateLimited.Error(), secs)
}

// Unwrap preserves domain.ErrRateLimited in the error chain.
func (e *RateLimitError) Unwrap() error { return domain.ErrRateLimited }

// FreshAuthError reports that a sensitive operation needs fresh
// authentication. It unwraps to domain.ErrForbidden; Reason is
// "reauth_required" unless a caller supplied another fixed reason.
type FreshAuthError struct {
	Reason string
}

func (e *FreshAuthError) Error() string {
	reason := e.Reason
	if reason == "" {
		reason = "reauth_required"
	}
	return fmt.Sprintf("%s: %s", domain.ErrForbidden.Error(), reason)
}

// Unwrap preserves domain.ErrForbidden in the error chain.
func (e *FreshAuthError) Unwrap() error { return domain.ErrForbidden }

// rateLimiter tracks failed attempts per key with an observation window and
// exponential lockout backoff. It is safe for concurrent use and keeps a
// bounded number of keys. Time comes from the injected clock.
type rateLimiter struct {
	mu        sync.Mutex
	now       func() time.Time
	limit     int
	window    time.Duration
	baseDelay time.Duration
	maxDelay  time.Duration
	maxKeys   int
	entries   map[string]*rateEntry
	ops       int
}

type rateEntry struct {
	failures     int
	windowStart  time.Time
	blockedUntil time.Time
	lastFailure  time.Time
}

func newRateLimiter(now func() time.Time, limit int, window, baseDelay, maxDelay time.Duration) *rateLimiter {
	l := &rateLimiter{
		now:       now,
		entries:   make(map[string]*rateEntry),
		maxKeys:   defaultLimiterMaxKey,
		window:    window,
		baseDelay: baseDelay,
		maxDelay:  maxDelay,
		limit:     limit,
	}
	l.normalizePolicy()
	return l
}

func (l *rateLimiter) normalizePolicy() {
	if l.limit < 1 {
		l.limit = 1
	}
	if l.window <= 0 {
		l.window = defaultLimiterWindow
	}
	if l.baseDelay <= 0 {
		l.baseDelay = time.Second
	}
	if l.maxDelay < l.baseDelay {
		l.maxDelay = l.baseDelay
	}
	if l.maxKeys < 1 {
		l.maxKeys = defaultLimiterMaxKey
	}
	if l.entries == nil {
		l.entries = make(map[string]*rateEntry)
	}
}

// configure replaces the limiter policy and clears pending state. It is used
// by tests and by callers that want tighter limits for a subclass of attempts.
func (l *rateLimiter) configure(limit int, window, baseDelay, maxDelay time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limit = limit
	l.window = window
	l.baseDelay = baseDelay
	l.maxDelay = maxDelay
	l.normalizePolicy()
	l.entries = make(map[string]*rateEntry)
	l.ops = 0
}

// allow reports whether key may attempt now. When blocked it also returns how
// long remains until the next attempt is permitted.
func (l *rateLimiter) allow(key string) (time.Duration, bool) {
	if l == nil {
		return 0, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e, ok := l.entries[key]
	if !ok {
		return 0, true
	}
	if now.Before(e.blockedUntil) {
		return e.blockedUntil.Sub(now), false
	}
	if !e.windowStart.IsZero() && now.Sub(e.windowStart) >= l.window {
		delete(l.entries, key)
		return 0, true
	}
	return 0, true
}

// recordFailure counts one failed attempt for key and extends the lockout
// according to the configured threshold and exponential backoff.
func (l *rateLimiter) recordFailure(key string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e, ok := l.entries[key]
	if !ok {
		if len(l.entries) >= l.maxKeys {
			l.evictLocked()
		}
		e = &rateEntry{}
		l.entries[key] = e
	}
	if e.windowStart.IsZero() || now.Sub(e.windowStart) >= l.window {
		e.failures = 0
		e.windowStart = now
	}
	e.failures++
	e.lastFailure = now
	if e.failures >= l.limit {
		until := now.Add(l.delayFor(e.failures - l.limit))
		if until.After(e.blockedUntil) {
			e.blockedUntil = until
		}
	}
	l.ops++
	if l.ops%64 == 0 {
		l.cleanupLocked(now)
	}
}

// reset clears accumulated failures for key after a successful attempt.
func (l *rateLimiter) reset(key string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	delete(l.entries, key)
	l.mu.Unlock()
}

func (l *rateLimiter) delayFor(extra int) time.Duration {
	d := l.baseDelay
	for i := 0; i < extra; i++ {
		if d >= l.maxDelay {
			return l.maxDelay
		}
		if d > l.maxDelay/2 {
			return l.maxDelay
		}
		d *= 2
	}
	if d > l.maxDelay {
		return l.maxDelay
	}
	return d
}

func (l *rateLimiter) cleanupLocked(now time.Time) {
	for key, e := range l.entries {
		if now.Before(e.blockedUntil) {
			continue
		}
		if !e.windowStart.IsZero() && now.Sub(e.windowStart) >= l.window {
			delete(l.entries, key)
		}
	}
}

func (l *rateLimiter) evictLocked() {
	var oldestKey string
	var oldest time.Time
	first := true
	for key, e := range l.entries {
		last := e.lastFailure
		if last.IsZero() {
			last = e.windowStart
		}
		if first || last.Before(oldest) {
			first = false
			oldest = last
			oldestKey = key
		}
	}
	if oldestKey != "" {
		delete(l.entries, oldestKey)
	}
}
