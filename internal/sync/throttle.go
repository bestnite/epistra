package sync

import (
	"context"
	"sync"
)

// Throttle is an app-wide concurrency limiter with a global cap and a per-host
// cap. It is shared by scheduled and manual sync runs. Waiters block on a
// broadcast channel that is closed whenever capacity changes or is released,
// so context cancellation is honored without polling or sleeping.
type Throttle struct {
	mu          sync.Mutex
	totalCap    int
	perHostCap  int
	activeTotal int
	activeHost  map[string]int
	changed     chan struct{}
}

// NewThrottle creates a limiter with the given caps (minimum 1).
func NewThrottle(totalCap, perHostCap int) *Throttle {
	if totalCap < 1 {
		totalCap = 1
	}
	if perHostCap < 1 {
		perHostCap = 1
	}
	return &Throttle{
		totalCap:   totalCap,
		perHostCap: perHostCap,
		activeHost: map[string]int{},
		changed:    make(chan struct{}),
	}
}

func (t *Throttle) notifyLocked() {
	close(t.changed)
	t.changed = make(chan struct{})
}

// SetLimits updates the caps. Active leases are honored; new acquisitions use
// the new caps immediately and waiters are woken.
func (t *Throttle) SetLimits(totalCap, perHostCap int) {
	if totalCap < 1 {
		totalCap = 1
	}
	if perHostCap < 1 {
		perHostCap = 1
	}
	t.mu.Lock()
	if t.totalCap != totalCap || t.perHostCap != perHostCap {
		t.totalCap = totalCap
		t.perHostCap = perHostCap
		t.notifyLocked()
	}
	t.mu.Unlock()
}

// Acquire blocks until one global slot and one slot for host are available or
// ctx is canceled. It must be paired with Release(host).
func (t *Throttle) Acquire(ctx context.Context, host string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		t.mu.Lock()
		if t.activeTotal < t.totalCap && t.activeHost[host] < t.perHostCap {
			t.activeTotal++
			t.activeHost[host]++
			t.mu.Unlock()
			return nil
		}
		ch := t.changed
		t.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

// Release returns one global slot and one slot for host.
func (t *Throttle) Release(host string) {
	t.mu.Lock()
	if t.activeTotal > 0 {
		t.activeTotal--
	}
	if n := t.activeHost[host]; n > 1 {
		t.activeHost[host] = n - 1
	} else {
		delete(t.activeHost, host)
	}
	t.notifyLocked()
	t.mu.Unlock()
}

// Snapshot reports currently active global and per-host leases.
func (t *Throttle) Snapshot() (total int, perHost map[string]int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	perHost = make(map[string]int, len(t.activeHost))
	for h, n := range t.activeHost {
		perHost[h] = n
	}
	return t.activeTotal, perHost
}
