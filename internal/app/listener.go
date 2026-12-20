package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/domain"
)

const defaultPendingListenerTTL = 90 * time.Second

type listenerEntry struct {
	cfg      bootstrap.ListenerConfig
	srv      *http.Server
	ln       net.Listener
	timer    *time.Timer
	deadline time.Time
}

// ListenerManager runs the active HTTP listener and implements tested,
// confirmed listener changes with automatic revert on timeout.
type ListenerManager struct {
	handler http.Handler
	bs      *bootstrap.Store

	mu         sync.Mutex
	current    *listenerEntry
	pending    *listenerEntry
	retired    []*listenerEntry
	retireStop chan struct{}
	retireOnce sync.Once
	closed     bool
	ttl        time.Duration
	onChange   func()
}

// initialListenerRetireGrace bounds how long the bootstrap listener keeps
// serving after first-run activation promoted a different saved listener.
const initialListenerRetireGrace = 2 * time.Minute

// ListenerApplyResult reports the newly bound pending listener.
type ListenerApplyResult struct {
	Host     string    `json:"host"`
	Port     int       `json:"port"`
	Deadline time.Time `json:"deadline"`
	URL      string    `json:"url"`
}

// StartHTTP chooses the initial listen address, starts serving handler in the
// background and stores the manager accessible through Listener. A profile's
// saved Listener wins over listenOverride; listenOverride is only used before
// setup. Any stale PendingListener left by a crash is cleared.
func (r *Runtime) StartHTTP(ctx context.Context, handler http.Handler, listenOverride string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.listenerMu.Lock()
	defer r.listenerMu.Unlock()
	r.mu.RLock()
	closed := r.closed
	r.mu.RUnlock()
	if closed {
		return fmt.Errorf("%w: runtime is closed", domain.ErrUnavailable)
	}
	if r.listener != nil {
		return fmt.Errorf("%w: listener is already running", domain.ErrConflict)
	}

	var cfg bootstrap.ListenerConfig
	exists, err := r.bs.Exists()
	if err != nil {
		return fmt.Errorf("app: inspect bootstrap profile: %w", err)
	}
	if exists {
		profile, err := r.bs.Load()
		if err != nil {
			return fmt.Errorf("app: load bootstrap profile: %w", err)
		}
		cfg = profile.Listener
		if profile.PendingListener != nil || !profile.PendingListenerDeadline.IsZero() {
			if _, err := r.bs.Update(func(p *bootstrap.Profile) error {
				p.PendingListener = nil
				p.PendingListenerDeadline = time.Time{}
				return nil
			}); err != nil {
				return fmt.Errorf("app: clear stale pending listener: %w", err)
			}
		}
	} else if strings.TrimSpace(listenOverride) != "" {
		host, portStr, err := net.SplitHostPort(strings.TrimSpace(listenOverride))
		if err != nil {
			return fmt.Errorf("%w: listen address must be host:port", domain.ErrInvalid)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 0 || port > 65535 {
			return fmt.Errorf("%w: invalid listen port", domain.ErrInvalid)
		}
		cfg = bootstrap.ListenerConfig{Host: host, Port: port}
	} else {
		cfg = bootstrap.ListenerConfig{Host: "127.0.0.1", Port: 8080}
	}

	ln, actual, err := bindListener(cfg.Host, cfg.Port)
	if err != nil {
		return err
	}
	m := &ListenerManager{
		handler: handler,
		bs:      r.bs,
		ttl:     defaultPendingListenerTTL,
	}
	entry := newListenerEntry(actual, ln, handler)
	m.current = entry
	m.startServing(entry)
	r.listener = m
	return nil
}

// listenerOwnsAddress reports whether this runtime's active HTTP manager
// already owns the requested bind address, so a setup bind probe can succeed
// without fighting the process's own bootstrap listener.
func (r *Runtime) listenerOwnsAddress(cfg bootstrap.ListenerConfig) bool {
	m := r.Listener()
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range []*listenerEntry{m.current, m.pending} {
		if e != nil && listenerCovers(e.cfg, cfg) {
			return true
		}
	}
	return false
}

func isWildcardHost(host string) bool {
	h := strings.TrimSpace(host)
	return h == "" || h == "0.0.0.0" || h == "::"
}

func hostEqualStrict(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if isWildcardHost(a) || isWildcardHost(b) {
		return isWildcardHost(a) && isWildcardHost(b)
	}
	if ipA, ipB := net.ParseIP(a), net.ParseIP(b); ipA != nil && ipB != nil {
		return ipA.Equal(ipB)
	}
	return strings.EqualFold(strings.TrimSuffix(a, "."), strings.TrimSuffix(b, "."))
}

func listenerCovers(owned, requested bootstrap.ListenerConfig) bool {
	if owned.Port != requested.Port {
		return false
	}
	if isWildcardHost(requested.Host) {
		return isWildcardHost(owned.Host)
	}
	if isWildcardHost(owned.Host) {
		return true
	}
	return hostEqualStrict(owned.Host, requested.Host)
}

func sameListenerConfig(a, b bootstrap.ListenerConfig) bool {
	return a.Port == b.Port && hostEqualStrict(a.Host, b.Host)
}

// preparedListener is a replacement listener socket bound before setup
// activation commits, so a port conflict is reported without persisting a
// profile whose chosen listener cannot serve.
type preparedListener struct {
	ln     net.Listener
	actual bootstrap.ListenerConfig
}

// prepareSavedListener binds cfg when it differs from the active listener.
// A nil return with nil error means no replacement is needed.
func (m *ListenerManager) prepareSavedListener(cfg bootstrap.ListenerConfig) (*preparedListener, error) {
	if m == nil {
		return nil, nil
	}
	m.mu.Lock()
	skip := m.closed || m.current == nil || sameListenerConfig(m.current.cfg, cfg)
	m.mu.Unlock()
	if skip {
		return nil, nil
	}
	ln, actual, err := bindListener(cfg.Host, cfg.Port)
	if err != nil {
		return nil, err
	}
	return &preparedListener{ln: ln, actual: actual}, nil
}

// adoptPreparedListener promotes a socket bound by prepareSavedListener and
// retires the old listener after a short grace period so the activation
// response and completion screen can still load from the old origin. It takes
// ownership of p and closes the socket on failure.
func (m *ListenerManager) adoptPreparedListener(ctx context.Context, p *preparedListener) error {
	if p == nil || p.ln == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if m == nil {
		_ = p.ln.Close()
		return fmt.Errorf("%w: listener manager unavailable", domain.ErrUnavailable)
	}
	entry := newListenerEntry(p.actual, p.ln, m.handler)
	m.mu.Lock()
	if m.closed || m.current == nil {
		m.mu.Unlock()
		_ = p.ln.Close()
		return fmt.Errorf("%w: listener manager is closed", domain.ErrUnavailable)
	}
	old := m.current
	m.current = entry
	m.retired = append(m.retired, old)
	if m.retireStop == nil {
		m.retireStop = make(chan struct{})
	}
	stop := m.retireStop
	m.mu.Unlock()

	m.startServing(entry)
	go func() {
		timer := time.NewTimer(initialListenerRetireGrace)
		defer timer.Stop()
		select {
		case <-timer.C:
			shutdownEntry(old, 5*time.Second)
		case <-stop:
		}
	}()
	return nil
}

// Listener returns the active listener manager, or nil before StartHTTP.
func (r *Runtime) Listener() *ListenerManager {
	r.listenerMu.Lock()
	defer r.listenerMu.Unlock()
	return r.listener
}

func bindListener(host string, port int) (net.Listener, bootstrap.ListenerConfig, error) {
	if port < 0 || port > 65535 {
		return nil, bootstrap.ListenerConfig{}, fmt.Errorf("%w: port must be between 0 and 65535", domain.ErrInvalid)
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, bootstrap.ListenerConfig{}, fmt.Errorf("%w: listener bind failed: %w", domain.ErrConflict, err)
	}
	actual := bootstrap.ListenerConfig{Host: host, Port: port}
	if ta, ok := ln.Addr().(*net.TCPAddr); ok {
		actual.Port = ta.Port
	} else if _, pstr, err := net.SplitHostPort(ln.Addr().String()); err == nil {
		if p, err := strconv.Atoi(pstr); err == nil {
			actual.Port = p
		}
	}
	return ln, actual, nil
}

func newListenerEntry(cfg bootstrap.ListenerConfig, ln net.Listener, handler http.Handler) *listenerEntry {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return &listenerEntry{cfg: cfg, srv: srv, ln: ln}
}

func (m *ListenerManager) startServing(entry *listenerEntry) {
	if entry == nil || entry.srv == nil || entry.ln == nil {
		return
	}
	srv, ln := entry.srv, entry.ln
	go func() {
		_ = srv.Serve(ln)
	}()
}

func shutdownEntry(entry *listenerEntry, timeout time.Duration) {
	if entry == nil {
		return
	}
	if entry.timer != nil {
		entry.timer.Stop()
	}
	if entry.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		err := entry.srv.Shutdown(ctx)
		cancel()
		if err != nil {
			_ = entry.srv.Close()
		}
	}
	if entry.ln != nil {
		_ = entry.ln.Close()
	}
}

// SetPendingTTL overrides the confirmation window for subsequent Apply calls.
// A non-positive duration restores the default 90-second window.
func (m *ListenerManager) SetPendingTTL(d time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if d > 0 {
		m.ttl = d
	} else {
		m.ttl = defaultPendingListenerTTL
	}
	m.mu.Unlock()
}

// Test verifies that host:port can be bound on TCP, then releases it.
func (m *ListenerManager) Test(host string, port int) error {
	if m == nil {
		return fmt.Errorf("%w: listener manager unavailable", domain.ErrUnavailable)
	}
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return fmt.Errorf("%w: listener manager closed", domain.ErrUnavailable)
	}
	ln, _, err := bindListener(host, port)
	if err != nil {
		return err
	}
	return ln.Close()
}

// Apply binds a new listener on host:port, serves the same handler on it,
// keeps the old listener alive, persists PendingListener with a deadline and
// schedules an automatic revert. It rejects a second Apply while one is
// pending.
func (m *ListenerManager) Apply(ctx context.Context, host string, port int) (*ListenerApplyResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("%w: listener manager unavailable", domain.ErrUnavailable)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, fmt.Errorf("%w: listener manager closed", domain.ErrUnavailable)
	}
	if m.pending != nil {
		return nil, fmt.Errorf("%w: pending listener already active", domain.ErrConflict)
	}
	if m.bs == nil {
		return nil, fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	ln, actual, err := bindListener(host, port)
	if err != nil {
		return nil, err
	}
	ttl := m.ttl
	if ttl <= 0 {
		ttl = defaultPendingListenerTTL
	}
	deadline := time.Now().UTC().Add(ttl)
	if _, err := m.bs.Update(func(p *bootstrap.Profile) error {
		if !p.SetupComplete {
			return fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
		}
		cfg := actual
		p.PendingListener = &cfg
		p.PendingListenerDeadline = deadline
		return nil
	}); err != nil {
		_ = ln.Close()
		if errors.Is(err, domain.ErrConflict) || errors.Is(err, bootstrap.ErrNotInitialized) {
			return nil, fmt.Errorf("%w: listener change requires an initialized profile", domain.ErrConflict)
		}
		return nil, fmt.Errorf("%w: persist pending listener", domain.ErrUnavailable)
	}

	entry := newListenerEntry(actual, ln, m.handler)
	entry.deadline = deadline
	m.pending = entry
	m.startServing(entry)
	delay := time.Until(deadline)
	if delay < 0 {
		delay = 0
	}
	entry.timer = time.AfterFunc(delay, func() { m.revert(entry) })

	return &ListenerApplyResult{
		Host:     actual.Host,
		Port:     actual.Port,
		Deadline: deadline,
		URL:      listenerURL(actual),
	}, nil
}

func listenerURL(cfg bootstrap.ListenerConfig) string {
	host := cfg.Host
	switch host {
	case "", "0.0.0.0", "::":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(cfg.Port))
}

func (m *ListenerManager) revert(entry *listenerEntry) {
	if entry == nil {
		return
	}
	m.mu.Lock()
	if m.closed || m.pending != entry {
		m.mu.Unlock()
		return
	}
	m.pending = nil
	if entry.timer != nil {
		entry.timer.Stop()
	}
	m.mu.Unlock()

	shutdownEntry(entry, 2*time.Second)
	if m.bs != nil {
		_, _ = m.bs.Update(func(p *bootstrap.Profile) error {
			if p.PendingListener != nil && *p.PendingListener == entry.cfg {
				p.PendingListener = nil
				p.PendingListenerDeadline = time.Time{}
			}
			return nil
		})
	}
}

// Confirm promotes the pending listener to the saved profile listener and
// shuts down the old listener. It is valid only while an unexpired pending
// listener exists.
func (m *ListenerManager) Confirm(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m == nil {
		return fmt.Errorf("%w: listener manager unavailable", domain.ErrUnavailable)
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return fmt.Errorf("%w: listener manager closed", domain.ErrUnavailable)
	}
	entry := m.pending
	if entry == nil {
		m.mu.Unlock()
		return fmt.Errorf("%w: no pending listener", domain.ErrConflict)
	}
	if !time.Now().Before(entry.deadline) {
		m.mu.Unlock()
		m.revert(entry)
		return fmt.Errorf("%w: pending listener expired", domain.ErrConflict)
	}
	if m.bs == nil {
		m.mu.Unlock()
		return fmt.Errorf("%w: bootstrap store unavailable", domain.ErrUnavailable)
	}
	if _, err := m.bs.Update(func(p *bootstrap.Profile) error {
		if !p.SetupComplete {
			return fmt.Errorf("%w: setup is not complete", domain.ErrConflict)
		}
		p.Listener = entry.cfg
		p.PendingListener = nil
		p.PendingListenerDeadline = time.Time{}
		return nil
	}); err != nil {
		m.mu.Unlock()
		if errors.Is(err, domain.ErrConflict) {
			return err
		}
		return fmt.Errorf("%w: persist confirmed listener", domain.ErrUnavailable)
	}
	if entry.timer != nil {
		entry.timer.Stop()
	}
	old := m.current
	m.current = entry
	m.pending = nil
	m.mu.Unlock()

	if old != nil && old != entry {
		shutdownEntry(old, 3*time.Second)
	}
	return nil
}

// Pending returns the pending listener, its deadline and whether one exists.
func (m *ListenerManager) Pending() (bootstrap.ListenerConfig, time.Time, bool) {
	if m == nil {
		return bootstrap.ListenerConfig{}, time.Time{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending == nil {
		return bootstrap.ListenerConfig{}, time.Time{}, false
	}
	return m.pending.cfg, m.pending.deadline, true
}

// Current returns the active listener and whether the manager is serving.
func (m *ListenerManager) Current() (bootstrap.ListenerConfig, bool) {
	if m == nil {
		return bootstrap.ListenerConfig{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.current == nil {
		return bootstrap.ListenerConfig{}, false
	}
	return m.current.cfg, true
}

// Close stops the current and pending listeners and their timers.
func (m *ListenerManager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	cur := m.current
	pen := m.pending
	retired := append([]*listenerEntry(nil), m.retired...)
	m.retired = nil
	if m.retireStop != nil {
		m.retireOnce.Do(func() { close(m.retireStop) })
	}
	m.current = nil
	m.pending = nil
	if cur != nil && cur.timer != nil {
		cur.timer.Stop()
	}
	if pen != nil && pen.timer != nil {
		pen.timer.Stop()
	}
	m.mu.Unlock()

	shutdownEntry(pen, 2*time.Second)
	shutdownEntry(cur, 2*time.Second)
	for _, old := range retired {
		shutdownEntry(old, 2*time.Second)
	}
	return nil
}
