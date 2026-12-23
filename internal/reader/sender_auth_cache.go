package reader

import (
	"context"
	"time"
)

// evidence returns cached positive aligned-DKIM evidence for one immutable
// messageContent. Concurrent callers coalesce on one verification flight.
// Only verified evidence is retained (until senderAuthCacheTTL); rejected
// results and failed or canceled checks are never cached. Waiters retry with
// their own context when a leader fails or is canceled, while a definitive
// rejection is shared only with the waiters of that flight.
func (c *senderAuthCache) evidence(ctx context.Context, now func() time.Time, verify func(context.Context) senderAuthOutcome) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		c.mu.Lock()
		if c.verified && now().Before(c.expiresAt) {
			c.mu.Unlock()
			return true
		}
		if c.verified {
			c.verified = false
		}
		if flight := c.flight; flight != nil {
			c.mu.Unlock()
			select {
			case <-flight.done:
				switch flight.outcome {
				case senderAuthVerified:
					return true
				case senderAuthRejected:
					return false
				default:
					continue
				}
			case <-ctx.Done():
				return false
			}
		}
		flight := &senderAuthFlight{done: make(chan struct{})}
		c.flight = flight
		c.mu.Unlock()

		outcome := verify(ctx)
		if ctx.Err() != nil {
			outcome = senderAuthUnknown
		}
		finished := now()
		c.mu.Lock()
		if c.flight == flight {
			c.flight = nil
		}
		if outcome == senderAuthVerified {
			c.verified = true
			c.expiresAt = finished.Add(senderAuthCacheTTL)
		}
		flight.outcome = outcome
		c.mu.Unlock()
		close(flight.done)
		return outcome == senderAuthVerified
	}
}
