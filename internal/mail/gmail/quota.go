package gmail

import (
	"context"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Gmail's per-user quota is counted in query-cost units and enforced per
// minute. Metadata reads cost 20 units and body reads (format=full/raw) cost
// 60 units. Pace below the smallest common per-user quota (6000 units/min)
// with enough burst for a single page while keeping the rolling minute total
// under the limit. The limiter is shared per mailbox by the factory so sync,
// archive enumeration and body prefetch cannot exhaust the quota together.
const (
	gmailQuotaUnitsPerMinute = 5000
	gmailQuotaBurstUnits     = 800
	gmailMaxRequestCost      = 100
)

// QuotaLimiter is a context-aware token bucket measuring Gmail query-cost
// units. A nil limiter is a no-op.
type QuotaLimiter struct {
	mu       sync.Mutex
	rate     float64 // units per second
	capacity float64
	tokens   float64
	last     time.Time
}

// NewDefaultQuotaLimiter returns the shared per-mailbox Gmail REST limiter.
func NewDefaultQuotaLimiter() *QuotaLimiter {
	return newQuotaLimiter(gmailQuotaUnitsPerMinute, gmailQuotaBurstUnits)
}

func newQuotaLimiter(unitsPerMinute, burstUnits int) *QuotaLimiter {
	if unitsPerMinute < 1 {
		unitsPerMinute = 1
	}
	if burstUnits < 1 {
		burstUnits = 1
	}
	if burstUnits < gmailMaxRequestCost {
		burstUnits = gmailMaxRequestCost
	}
	return &QuotaLimiter{
		rate:     float64(unitsPerMinute) / 60,
		capacity: float64(burstUnits),
		tokens:   float64(burstUnits),
	}
}

// Wait reserves units, blocking until the bucket has enough tokens or ctx is
// canceled.
func (q *QuotaLimiter) Wait(ctx context.Context, units int) error {
	if q == nil {
		return nil
	}
	if units < 1 {
		units = 1
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		q.mu.Lock()
		now := time.Now()
		if q.last.IsZero() {
			q.last = now
		}
		if elapsed := now.Sub(q.last); elapsed > 0 {
			q.tokens = math.Min(q.capacity, q.tokens+elapsed.Seconds()*q.rate)
			q.last = now
		}
		if q.tokens >= float64(units) {
			q.tokens -= float64(units)
			q.mu.Unlock()
			return nil
		}
		wait := time.Duration((float64(units) - q.tokens) / q.rate * float64(time.Second))
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		q.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// waitTime reports how long Wait would block for units without consuming
// tokens. Callers use it to avoid starting a request that cannot fit inside
// the remaining context deadline.
func (q *QuotaLimiter) waitTime(units int) time.Duration {
	if q == nil {
		return 0
	}
	if units < 1 {
		units = 1
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	tokens := q.tokens
	if !q.last.IsZero() {
		if elapsed := now.Sub(q.last); elapsed > 0 {
			tokens = math.Min(q.capacity, tokens+elapsed.Seconds()*q.rate)
		}
	}
	if tokens >= float64(units) {
		return 0
	}
	if q.rate <= 0 {
		return time.Duration(math.MaxInt64)
	}
	wait := time.Duration((float64(units) - tokens) / q.rate * float64(time.Second))
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	return wait
}

// gmailRequestCost estimates the query-cost units of one Gmail REST request.
// Undocumented or rare methods use a conservative 20-unit charge.
func gmailRequestCost(method, path string, query url.Values) int {
	if method == http.MethodPost && strings.HasSuffix(path, "/messages/send") {
		return 100
	}
	if method != http.MethodGet {
		return 20
	}
	switch {
	case path == "/users/me/messages":
		return 5
	case path == "/users/me/history":
		return 2
	case path == "/users/me/profile":
		return 1
	case path == "/users/me/labels" || strings.HasPrefix(path, "/users/me/labels/"):
		return 1
	case strings.HasPrefix(path, "/users/me/messages/"):
		if strings.Contains(path, "/attachments/") {
			return 20
		}
		switch strings.ToLower(strings.TrimSpace(query.Get("format"))) {
		case "metadata", "minimal":
			return 20
		default:
			return 60
		}
	}
	return 20
}
