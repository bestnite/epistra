// Package app is the composition root. It owns the bootstrap profile,
// master-key lifecycle, active database selection, service wiring, background
// worker lifecycle, maintenance operations and the HTTP listener manager.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mail/internal/ai"
	"mail/internal/auth"
	"mail/internal/bootstrap"
	"mail/internal/compose"
	"mail/internal/crypto"
	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/files"
	"mail/internal/flagsrefresh"
	"mail/internal/headerindex"
	"mail/internal/mail/factory"
	"mail/internal/mail/oauth"
	"mail/internal/mailauth"
	"mail/internal/mutations"
	"mail/internal/notifications"
	"mail/internal/offline"
	"mail/internal/outbound"
	"mail/internal/reader"
	"mail/internal/realtime"
	"mail/internal/settings"
	"mail/internal/store"
	mailsync "mail/internal/sync"
	"mail/internal/viewstate"
)

// Options configures a Runtime.
type Options struct {
	ConfigDir string
	Version   string
	Stdout    io.Writer
	Timeout   time.Duration
}

// Core holds the initialized application services for the active database.
type Core struct {
	Store       domain.Store
	Cipher      *crypto.Cipher
	Settings    *settings.Service
	Auth        *auth.Service
	Factory     *factory.Factory
	OAuth       *oauth.Manager
	Compose     *compose.Service
	Reader      *reader.Service
	Sync        *mailsync.Scheduler
	Notify      *notifications.Engine
	Files       *files.Store
	Events      *events.Broker
	Offline     *offline.Service
	HeaderIndex *headerindex.Service
	Realtime    *realtime.Service
	Views       *viewstate.Service
	AI          *ai.Service
	Mutations   *mutations.Service

	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup
}

// Runtime owns the long-lived application state: bootstrap profile, local
// session database (for setup and recovery sessions), outbound policy and the
// currently active Core. All Core swaps are serialized by opMu.
type Runtime struct {
	opts      Options
	configDir string
	version   string
	timeout   time.Duration
	startedAt time.Time

	bs       *bootstrap.Store
	policy   *outbound.Policy
	localSt  domain.Store
	localAut *auth.Service

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu        sync.RWMutex
	core      *Core
	initErr   string
	initCause error
	closed    bool
	paused    atomic.Bool

	opMu   sync.Mutex // serializes Core swaps and mutating maintenance operations
	events *events.Broker

	// requestGate isolates maintenance operations that swap storage or keys
	// from in-flight API requests. Normal API requests hold a shared lock for
	// the duration of the request; maintenance operations take the exclusive
	// lock. Lock order is requestGate then opMu.
	requestGate sync.RWMutex

	listenerMu sync.Mutex
	listener   *ListenerManager

	setupMu        sync.Mutex
	setupValidated map[string]*setupValidationRecord
}

const (
	defaultProviderTimeout = 20 * time.Second

	initErrDatabaseUnavailable  = "database_unavailable"
	initErrInstallationMismatch = "installation_mismatch"
	initErrMasterKeyUnavailable = "master_key_unavailable"
	initErrStorageUnavailable   = "storage_unavailable"
	initErrSchemaIncompatible   = "schema_incompatible"
)

// NewRuntime constructs the runtime composition root. When no profile exists
// it generates a one-time setup console code and prints it to Options.Stdout.
// When a profile exists it attempts to open the configured database and build
// the Core; failures leave the runtime initialized but degraded so recovery
// sessions can still repair the installation.
func NewRuntime(ctx context.Context, opts Options) (*Runtime, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultProviderTimeout
	}

	dir, err := resolveConfigDir(opts.ConfigDir)
	if err != nil {
		return nil, err
	}

	r := &Runtime{
		opts:           opts,
		configDir:      dir,
		version:        opts.Version,
		timeout:        timeout,
		startedAt:      time.Now().UTC(),
		bs:             bootstrap.NewStore(dir),
		setupValidated: make(map[string]*setupValidationRecord),
		events:         events.New(),
	}
	r.policy = outbound.NewPolicy(func() []bootstrap.AllowEntry {
		p, err := r.bs.Load()
		if err != nil || p == nil {
			return nil
		}
		return p.PrivateAllowlist
	})

	localPath := filepath.Join(dir, "local-sessions.db")
	localStore, err := store.OpenSQLite(ctx, localPath, 2)
	if err != nil {
		return nil, fmt.Errorf("app: open local session store: %w", err)
	}
	if err := localStore.Migrate(ctx); err != nil {
		_ = localStore.Close()
		return nil, fmt.Errorf("app: migrate local session store: %w", err)
	}
	r.localSt = localStore
	r.localAut = auth.New(localStore, r.bs, nil)
	r.baseCtx, r.baseCancel = context.WithCancel(context.Background())

	exists, err := r.bs.Exists()
	if err != nil {
		r.closeLocal()
		return nil, fmt.Errorf("app: inspect bootstrap profile: %w", err)
	}
	if exists {
		if _, err := r.bs.Load(); err != nil {
			r.closeLocal()
			return nil, fmt.Errorf("app: load bootstrap profile: %w", err)
		}
		r.initializeFromProfile(ctx)
		return r, nil
	}

	code, expiresAt, err := r.localAut.GenerateSetupCode()
	if err != nil {
		r.closeLocal()
		return nil, fmt.Errorf("app: generate setup code: %w", err)
	}
	fmt.Fprintf(opts.Stdout, "Mail setup code: %s (expires %s)\n", code, expiresAt.UTC().Format(time.RFC3339))
	return r, nil
}

func resolveConfigDir(raw string) (string, error) {
	dir := strings.TrimSpace(raw)
	if dir == "" {
		if ud, err := os.UserConfigDir(); err == nil && ud != "" {
			dir = filepath.Join(ud, "mail")
		} else if home, err := os.UserHomeDir(); err == nil && home != "" {
			dir = filepath.Join(home, ".config", "mail")
		} else {
			return "", errors.New("app: configuration directory is required")
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("app: resolve configuration directory: %w", err)
	}
	abs = filepath.Clean(abs)
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return "", fmt.Errorf("app: create configuration directory: %w", err)
	}
	if err := os.Chmod(abs, 0o700); err != nil {
		return "", fmt.Errorf("app: secure configuration directory: %w", err)
	}
	return abs, nil
}

func (r *Runtime) closeLocal() {
	if r.baseCancel != nil {
		r.baseCancel()
	}
	if r.localSt != nil {
		_ = r.localSt.Close()
	}
}

// initializeFromProfile opens the configured database and wires the Core. It
// never returns fatal errors; failures are recorded as sanitized categories
// while the Runtime remains usable for recovery sessions.
func (r *Runtime) initializeFromProfile(ctx context.Context) {
	profile, err := r.bs.Load()
	if err != nil {
		r.setInitFailure(initErrDatabaseUnavailable, err)
		return
	}
	key, err := r.bs.MasterKey()
	if err != nil {
		r.setInitFailure(initErrMasterKeyUnavailable, err)
		return
	}
	cipher, err := crypto.NewCipher(key)
	if err != nil {
		r.setInitFailure(initErrMasterKeyUnavailable, err)
		return
	}
	st, category, err := r.openProfileStore(ctx, profile)
	if err != nil {
		r.setInitFailure(category, err)
		return
	}
	fs, err := files.New(filepath.Join(profile.DataDir, "files"))
	if err != nil {
		_ = st.Close()
		r.setInitFailure(initErrStorageUnavailable, err)
		return
	}
	core, err := r.assembleCore(profile, st, cipher, fs)
	if err != nil {
		_ = st.Close()
		r.setInitFailure(initErrStorageUnavailable, err)
		return
	}
	if err := r.runStartupRecovery(ctx, core); err != nil {
		_ = st.Close()
		r.setInitFailure(initErrDatabaseUnavailable, err)
		return
	}
	r.installCore(core, true)
}

// assembleCore wires every service for one opened store without starting
// background workers.
func (r *Runtime) assembleCore(profile *bootstrap.Profile, st domain.Store, cipher *crypto.Cipher, fs *files.Store) (*Core, error) {
	set := settings.New(st)
	authSvc := auth.New(st, r.bs, cipher)
	fac := factory.New(factory.Deps{
		Store:     st,
		Cipher:    cipher,
		Bootstrap: r.bs,
		Policy:    r.policy,
		Timeout:   r.timeout,
	})
	oauthMgr := oauth.NewManager(st, r.bs, cipher, r.policy, r.publicBaseURL)
	composeSvc := compose.NewService(st, set, fac, fs)
	poster := &oneClickPoster{policy: r.policy}
	readerCacheFiles, err := files.New(filepath.Join(profile.DataDir, "reader-cache"))
	if err != nil {
		return nil, err
	}
	readerSvc := reader.NewService(reader.Config{
		Store:          st,
		Settings:       set,
		Providers:      fac,
		RawSender:      composeSvc,
		DraftCreator:   composeSvc,
		OneClickPoster: poster,
		CacheFiles:     readerCacheFiles,
		ImageFiles:     readerCacheFiles,
		ImageClient:    r.policy.PublicHTTPSClient(r.timeout),
	})
	composeSvc.SetContentCache(readerSvc)
	vapid := notifications.NewVAPIDKeyManager(
		st.Meta(),
		func(plaintext []byte, aad string) (string, error) { return cipher.Seal(plaintext, aad) },
		func(ciphertext, aad string) ([]byte, error) { return cipher.Open(ciphertext, aad) },
	)
	var mutationSvc *mutations.Service
	notifyEngine, err := notifications.New(notifications.Options{
		Store:    st,
		Settings: set,
		DecryptSecretFor: func(destinationID, ciphertext string) (string, error) {
			plain, err := cipher.Open(ciphertext, notifications.SecretAAD(destinationID))
			if err != nil {
				return "", err
			}
			return string(plain), nil
		},
		ClientFor: func(service string, timeout time.Duration) *http.Client {
			return r.policy.HTTPClient(service, timeout)
		},
		ValidateEndpoint: r.validateNotificationEndpoint,
		PublicBaseURL:    r.publicBaseURL,
		VAPIDKeys:        vapid.Keys,
		BodyExcerpt: func(ctx context.Context, mailboxID, messageID string) (string, error) {
			_ = mailboxID
			return readerSvc.Excerpt(ctx, messageID)
		},
		BodyExcerptHTML: func(ctx context.Context, mailboxID, messageID string) (string, error) {
			_ = mailboxID
			return readerSvc.ExcerptHTML(ctx, messageID)
		},
		EnqueueMutation: func(ctx context.Context, in notifications.TelegramMutationRequest) (*notifications.TelegramMutationOutput, error) {
			if mutationSvc == nil {
				return nil, domain.Errorf(domain.ErrUnavailable, "mutation queue is unavailable")
			}
			out, err := mutationSvc.Enqueue(ctx, mutations.Input{
				RequestID: in.RequestID,
				IDs:       in.IDs,
				Op:        in.Op,
			})
			if err != nil {
				return nil, err
			}
			results := make([]notifications.TelegramMutationResult, 0, len(out.Results))
			for _, r := range out.Results {
				results = append(results, notifications.TelegramMutationResult{
					ID: r.ID, Status: r.Status, Error: r.Error, Unsupported: r.Unsupported,
				})
			}
			return &notifications.TelegramMutationOutput{Results: results}, nil
		},
		Paused: r.Paused,
	})
	if err != nil {
		return nil, err
	}
	authFailures := mailauth.New(mailauth.Options{
		Store:    st,
		Settings: set,
		Notifier: notifyEngine,
		Events:   r.events,
		Clock:    time.Now,
	})
	fac.SetAuthFailures(authFailures)
	throttle := mailsync.NewThrottle(4, 2)
	mutationSvc = mutations.New(mutations.Options{
		Store:        st,
		Settings:     set,
		Providers:    fac,
		Limiter:      throttle,
		Events:       r.events,
		AuthFailures: authFailures,
		Paused:       r.Paused,
	})
	headerIndexSvc := headerindex.New(headerindex.Options{
		Store:        st,
		Providers:    fac,
		Settings:     set,
		Limiter:      throttle,
		Events:       r.events,
		AuthFailures: authFailures,
		Paused:       r.Paused,
	})
	offlineSvc := offline.New(offline.Options{
		Store:        st,
		Providers:    fac,
		Prefetcher:   readerSvc,
		Events:       r.events,
		AuthFailures: authFailures,
		Paused:       r.Paused,
		Limiter:      throttle,
	})
	scheduler, err := mailsync.New(mailsync.Options{
		Store:         st,
		Settings:      set,
		Providers:     fac,
		Notifications: notifyEngine,
		Prefetcher:    offlineSvc,
		AuthFailures:  authFailures,
		Events:        r.events,
		Paused:        r.Paused,
		Throttle:      throttle,
	})
	if err != nil {
		return nil, err
	}
	viewsSvc := viewstate.New(90*time.Second, time.Now)
	flagsSvc := flagsrefresh.New(flagsrefresh.Options{
		Store:     st,
		Providers: fac,
		Events:    r.events,
	})
	realtimeSvc := realtime.New(realtime.Options{
		Store:        st,
		Providers:    fac,
		AuthFailures: authFailures,
		Trigger: func(ctx context.Context, mailboxID string) error {
			// TriggerInbox waits for an already-running check instead of
			// dropping the hint; if it coalesced into that run, start one
			// fresh check afterwards so mail that arrived during the run is
			// still picked up immediately.
			res, err := scheduler.TriggerInbox(ctx, mailboxID)
			if err == nil && res.Coalesced {
				_, err = scheduler.TriggerInbox(ctx, mailboxID)
			}
			return err
		},
		HintInbox:     headerIndexSvc.HintInbox,
		Events:        r.events,
		PublicBaseURL: r.publicBaseURL,
		Paused:        r.Paused,
		Flags:         flagsSvc,
		Views:         viewsSvc,
	})
	aiSvc := ai.New(ai.Config{
		Store:  st,
		Reader: readerSvc,
		Cipher: cipher,
		Events: r.events,
	})
	return &Core{
		Store:       st,
		Cipher:      cipher,
		Settings:    set,
		Auth:        authSvc,
		Factory:     fac,
		OAuth:       oauthMgr,
		Compose:     composeSvc,
		Reader:      readerSvc,
		Sync:        scheduler,
		Notify:      notifyEngine,
		Files:       fs,
		Events:      r.events,
		Offline:     offlineSvc,
		HeaderIndex: headerIndexSvc,
		Realtime:    realtimeSvc,
		Views:       viewsSvc,
		AI:          aiSvc,
		Mutations:   mutationSvc,
	}, nil
}

func (r *Runtime) runStartupRecovery(ctx context.Context, core *Core) error {
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := core.Store.Attempts().MarkPendingUnknown(rctx); err != nil {
		return err
	}
	if _, err := core.Store.Unsubscribes().MarkPendingUnsubscribeUnknown(rctx); err != nil {
		return err
	}
	// Single active instance: a job left in "sending" at startup cannot still
	// be in flight, so recover every such row.
	if _, err := core.Notify.RecoverInterrupted(rctx, time.Now().Add(time.Second)); err != nil {
		return err
	}
	if core.Mutations != nil {
		if err := core.Mutations.RecoverInterrupted(rctx); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) setInitFailure(category string, cause error) {
	r.mu.Lock()
	r.core = nil
	r.initErr = category
	r.initCause = cause
	r.mu.Unlock()
}

func (r *Runtime) startCoreWorkers(core *Core) {
	if core == nil || r.baseCtx == nil {
		return
	}
	bgCtx, cancel := context.WithCancel(r.baseCtx)
	core.bgCancel = cancel
	maintenance := newMaintenanceWorker(r, core)
	core.bgWG.Add(8)
	go func() {
		defer core.bgWG.Done()
		core.Mutations.Run(bgCtx)
	}()
	go func() {
		defer core.bgWG.Done()
		core.Sync.Run(bgCtx)
	}()
	go func() {
		defer core.bgWG.Done()
		core.Notify.Run(bgCtx)
	}()
	go func() {
		defer core.bgWG.Done()
		core.Notify.RunTelegramActions(bgCtx)
	}()
	go func() {
		defer core.bgWG.Done()
		maintenance.Run(bgCtx)
	}()
	go func() {
		defer core.bgWG.Done()
		core.Offline.Run(bgCtx)
	}()
	go func() {
		defer core.bgWG.Done()
		core.HeaderIndex.Run(bgCtx)
	}()
	go func() {
		defer core.bgWG.Done()
		core.Realtime.Run(bgCtx)
	}()
}

func (r *Runtime) stopCoreWorkers(core *Core) {
	if core == nil {
		return
	}
	if core.bgCancel != nil {
		core.bgCancel()
	}
	done := make(chan struct{})
	go func() {
		core.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

// installCore swaps in a newly built Core, stopping old workers and closing
// the old store only when it differs from the new one. The caller holds opMu.
func (r *Runtime) installCore(newCore *Core, startWorkers bool) *Core {
	r.mu.Lock()
	old := r.core
	r.core = newCore
	r.initErr = ""
	r.initCause = nil
	r.mu.Unlock()

	r.stopCoreWorkers(old)
	if startWorkers {
		r.startCoreWorkers(newCore)
	}
	if old != nil && old != newCore && (newCore == nil || old.Store != newCore.Store) {
		_ = old.Store.Close()
	}
	return old
}

// Close stops background workers, the listener and closes stores. It is
// idempotent.
func (r *Runtime) Close() error {
	if r == nil {
		return nil
	}
	r.opMu.Lock()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		r.opMu.Unlock()
		return nil
	}
	r.closed = true
	old := r.core
	r.core = nil
	r.mu.Unlock()

	if r.baseCancel != nil {
		r.baseCancel()
	}
	r.stopCoreWorkers(old)
	r.opMu.Unlock()

	r.listenerMu.Lock()
	lm := r.listener
	r.listenerMu.Unlock()
	var errs []error
	if lm != nil {
		if err := lm.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if old != nil {
		if err := old.Store.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if r.localSt != nil {
		if err := r.localSt.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Bootstrap returns the installation bootstrap store.
func (r *Runtime) Bootstrap() *bootstrap.Store { return r.bs }

// Policy returns the outbound network policy backed by the live profile.
func (r *Runtime) Policy() *outbound.Policy { return r.policy }

// LocalAuth returns the auth service backed by the local config-dir session
// store. It handles setup and recovery sessions even when the active database
// is unavailable.
func (r *Runtime) LocalAuth() *auth.Service { return r.localAut }

// Core returns the initialized core or a sanitized unavailable error wrapping
// domain.ErrUnavailable.
func (r *Runtime) Core() (*Core, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.core != nil && !r.closed {
		return r.core, nil
	}
	cat := r.initErr
	if cat == "" {
		if r.closed {
			cat = "closed"
		} else {
			cat = "not_initialized"
		}
	}
	return nil, fmt.Errorf("%w: %s", domain.ErrUnavailable, cat)
}

// Initialized reports whether a completed bootstrap profile exists.
func (r *Runtime) Initialized() bool {
	exists, err := r.bs.Exists()
	if err != nil || !exists {
		return false
	}
	p, err := r.bs.Load()
	return err == nil && p != nil && p.SetupComplete
}

// Ready reports whether a Core is currently available.
func (r *Runtime) Ready() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.core != nil && !r.closed
}

// InitError returns the sanitized initialization failure category, or "".
func (r *Runtime) InitError() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.initErr
}

// Version returns the build version string supplied in Options.
func (r *Runtime) Version() string { return r.version }

// StartedAt returns when the runtime was created.
func (r *Runtime) StartedAt() time.Time { return r.startedAt }

// Paused reports whether background work is paused.
func (r *Runtime) Paused() bool { return r.paused.Load() }

// SetPaused pauses or resumes background sync, retention and notification
// delivery.
func (r *Runtime) SetPaused(paused bool) { r.paused.Store(paused) }

// WorkersPaused is an alias for Paused.
func (r *Runtime) WorkersPaused() bool { return r.Paused() }

// SettingsChanged asks the scheduler to recompute due times and limits under
// the current effective settings.
func (r *Runtime) SettingsChanged(ctx context.Context) error {
	core, err := r.Core()
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return core.Sync.SettingsChanged(ctx)
}

// ConfigDir returns the absolute configuration directory.
func (r *Runtime) ConfigDir() string { return r.configDir }

// EnterRequest takes the shared request gate. Every normal API request holds
// it until the returned release function runs. It is safe on a nil Runtime.
func (r *Runtime) EnterRequest() func() {
	if r == nil {
		return func() {}
	}
	r.requestGate.RLock()
	return r.requestGate.RUnlock
}

// EnterExclusive takes the exclusive request gate, waiting for in-flight API
// requests to finish and blocking new ones until release runs. Maintenance
// methods and handlers must not already hold the shared request gate.
func (r *Runtime) EnterExclusive() func() {
	if r == nil {
		return func() {}
	}
	r.requestGate.Lock()
	return r.requestGate.Unlock
}

func (r *Runtime) publicBaseURL() string {
	p, err := r.bs.Load()
	if err != nil || p == nil {
		return ""
	}
	return p.PublicBaseURL
}

// validateNotificationEndpoint enforces HTTPS (or HTTP only for an exact
// private allowlist entry) and applies the live outbound policy.
func (r *Runtime) validateNotificationEndpoint(ctx context.Context, service, endpoint string) error {
	if service != notifications.KindNtfy && service != notifications.KindWebhook && service != notifications.KindWebPush {
		return errors.New("unsupported notification service")
	}
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u == nil || u.Host == "" || u.Hostname() == "" {
		return errors.New("invalid endpoint")
	}
	if u.User != nil {
		return errors.New("endpoint must not contain credentials")
	}
	scheme := strings.ToLower(u.Scheme)
	port := 443
	if scheme == "http" {
		port = 80
	} else if scheme != "https" {
		return errors.New("endpoint must use HTTPS")
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("invalid endpoint port")
		}
		port = n
	}
	host := u.Hostname()
	if service == notifications.KindWebPush && scheme != "https" {
		return errors.New("web push endpoints must use HTTPS")
	}
	if scheme == "http" && !r.allowlistAllows(service, host, port) {
		return errors.New("http endpoints require an exact private allowlist entry")
	}
	if err := r.policy.CheckHost(ctx, service, host, port); err != nil {
		return err
	}
	return nil
}

func (r *Runtime) allowlistAllows(service, host string, port int) bool {
	p, err := r.bs.Load()
	if err != nil || p == nil {
		return false
	}
	for _, e := range p.PrivateAllowlist {
		if e.Service == service && e.Port == port && strings.EqualFold(strings.TrimSpace(e.Host), strings.TrimSpace(host)) {
			return true
		}
	}
	return false
}

// oneClickPoster performs verified RFC 8058 submissions through the isolated
// public-HTTPS client.
type oneClickPoster struct {
	policy *outbound.Policy
}

func (p *oneClickPoster) Post(ctx context.Context, verifiedURL string) (int, bool, error) {
	if p == nil || p.policy == nil {
		return 0, false, errors.New("outbound policy unavailable")
	}
	return reader.PostOneClick(ctx, p.policy.PublicHTTPSClient(20*time.Second), verifiedURL)
}
