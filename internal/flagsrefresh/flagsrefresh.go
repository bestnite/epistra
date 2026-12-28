// Package flagsrefresh shares on-demand folder flag refreshes across workers.
// It pulls a provider flag snapshot, applies it through flagsync, persists the
// provider flag version and publishes one mailbox-changed event when local
// state actually changed.
package flagsrefresh

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/flagsync"
	"mail/internal/mutationgen"
)

// Providers opens a provider for one mailbox. The returned provider is closed
// by the service after RefreshFolder completes.
type Providers interface {
	ForMailbox(ctx context.Context, mb *domain.Mailbox) (domain.Provider, error)
}

// Options configures a Service.
type Options struct {
	Store     domain.Store
	Providers Providers
	Events    *events.Broker
	Now       func() time.Time
}

// Result reports what one refresh did and the version now in effect.
type Result struct {
	Changed bool
	Version string
}

type refreshKey struct {
	mailboxID string
	folderID  string
}

type call struct {
	done  chan struct{}
	res   Result
	err   error
	stale bool
}

// Service coalesces concurrent refreshes for the same mailbox and folder.
type Service struct {
	opts  Options
	mu    sync.Mutex
	calls map[refreshKey]*call
}

// New returns a Service using opts.
func New(opts Options) *Service {
	return &Service{opts: opts, calls: make(map[refreshKey]*call)}
}

func (s *Service) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now().UTC()
	}
	return time.Now().UTC()
}

// versionKey returns the meta key that stores one folder's provider flag
// version. The folder id is hashed so arbitrary provider folder ids stay safe
// inside the key.
func versionKey(mailboxID, folderID string) string {
	sum := sha256.Sum256([]byte(folderID))
	return "flags.version." + mailboxID + "." + hex.EncodeToString(sum[:16])
}

func metaGet(ctx context.Context, meta domain.MetaRepo, key string) (string, error) {
	v, err := meta.Get(ctx, key)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return "", nil
		}
		return "", err
	}
	return v, nil
}

func metaDelete(ctx context.Context, meta domain.MetaRepo, key string) error {
	err := meta.Delete(ctx, key)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	return nil
}

// RefreshFolder loads the mailbox, opens a provider for it and refreshes one
// folder. Concurrent calls for the same mailbox and folder share one provider
// request; a waiter's canceled context never cancels the running call.
func (s *Service) RefreshFolder(ctx context.Context, mailboxID, folderID string, force bool) (Result, error) {
	key := refreshKey{mailboxID: mailboxID, folderID: folderID}
	return s.do(ctx, key, func(runCtx context.Context) (Result, bool, error) {
		mb, err := s.opts.Store.Mailboxes().GetMailbox(runCtx, mailboxID)
		if err != nil {
			return Result{}, false, err
		}
		prov, err := s.opts.Providers.ForMailbox(runCtx, mb)
		if err != nil {
			return Result{}, false, err
		}
		defer func() { _ = prov.Close() }()
		return s.refresh(runCtx, mb, prov, folderID, force)
	})
}

// RefreshFolderWithProvider refreshes one folder using a caller-owned provider.
// The caller remains responsible for closing prov.
func (s *Service) RefreshFolderWithProvider(ctx context.Context, mb *domain.Mailbox, prov domain.Provider, folderID string, force bool) (Result, error) {
	if mb == nil {
		return Result{}, errors.New("flagsrefresh: nil mailbox")
	}
	key := refreshKey{mailboxID: mb.ID, folderID: folderID}
	return s.do(ctx, key, func(runCtx context.Context) (Result, bool, error) {
		return s.refresh(runCtx, mb, prov, folderID, force)
	})
}

// do runs fn once per key at a time. Callers arriving while fn is in flight
// wait for its result unless their own context ends first. When the shared run
// skipped work because a local mutation made its provider snapshot stale, a
// waiter runs again instead of inheriting the skipped result.
func (s *Service) do(ctx context.Context, key refreshKey, fn func(context.Context) (Result, bool, error)) (Result, error) {
	for {
		s.mu.Lock()
		if existing, ok := s.calls[key]; ok {
			s.mu.Unlock()
			select {
			case <-existing.done:
				if !existing.stale {
					return existing.res, existing.err
				}
				if err := ctx.Err(); err != nil {
					return Result{}, err
				}
				continue
			case <-ctx.Done():
				return Result{}, ctx.Err()
			}
		}
		c := &call{done: make(chan struct{})}
		s.calls[key] = c
		s.mu.Unlock()

		res, stale, err := fn(ctx)
		s.mu.Lock()
		if s.calls[key] == c {
			delete(s.calls, key)
		}
		c.res, c.err, c.stale = res, err, stale
		s.mu.Unlock()
		close(c.done)
		return res, err
	}
}

func (s *Service) refresh(ctx context.Context, mb *domain.Mailbox, prov domain.Provider, folderID string, force bool) (Result, bool, error) {
	if mb == nil || prov == nil {
		return Result{}, false, errors.New("flagsrefresh: mailbox and provider are required")
	}
	conditional, hasConditional := prov.(interface {
		FolderFlagSnapshotIfChanged(ctx context.Context, folderID, since string, force bool) (domain.FolderFlagSnapshot, string, bool, error)
	})
	snapshotter, hasSnapshotter := prov.(domain.FolderFlagSnapshotter)
	if !hasConditional && !hasSnapshotter {
		return Result{}, false, nil
	}

	meta := s.opts.Store.Meta()
	key := versionKey(mb.ID, folderID)
	stored, err := metaGet(ctx, meta, key)
	if err != nil {
		return Result{}, false, err
	}
	// Capture the mutation generation before the provider request. Snapshots
	// that arrive after a confirmed local mutation are stale and must not
	// overwrite the newer local state or advance the stored flag version.
	gen, err := mutationgen.Read(ctx, s.opts.Store, mb.ID)
	if err != nil {
		return Result{}, false, err
	}

	var (
		snapshot    domain.FolderFlagSnapshot
		nextVersion string
		changed     bool
	)
	if hasConditional {
		snapshot, nextVersion, changed, err = conditional.FolderFlagSnapshotIfChanged(ctx, folderID, stored, force || stored == "")
		if err != nil {
			return Result{}, false, err
		}
	} else {
		snapshot, err = snapshotter.FolderFlagSnapshot(ctx, folderID)
		if err != nil {
			return Result{}, false, err
		}
		changed = true
	}
	current, err := mutationgen.StillCurrent(ctx, s.opts.Store, mb.ID, gen)
	if err != nil {
		return Result{}, false, err
	}
	if !current {
		return Result{Changed: false, Version: stored}, true, nil
	}

	if hasConditional && !changed {
		if nextVersion != "" && nextVersion != stored {
			if cur, cerr := mutationgen.StillCurrent(ctx, s.opts.Store, mb.ID, gen); cerr != nil {
				return Result{}, false, cerr
			} else if !cur {
				return Result{Changed: false, Version: stored}, true, nil
			}
			if err := meta.Set(ctx, key, nextVersion); err != nil {
				return Result{}, false, err
			}
		}
		version := nextVersion
		if version == "" {
			version = stored
		}
		return Result{Changed: false, Version: version}, false, nil
	}

	applier := flagsync.Applier{Store: s.opts.Store, Now: s.now}
	applied, current, err := applier.ApplyIfCurrent(ctx, mb.ID, folderID, snapshot, gen)
	if err != nil {
		return Result{}, false, err
	}
	if !current {
		return Result{Changed: false, Version: stored}, true, nil
	}
	if applied.Changed && s.opts.Events != nil {
		s.opts.Events.Publish("mailbox-changed", map[string]any{
			"mailboxId": mb.ID,
			"reason":    "messages-changed",
		})
	}
	if !hasConditional {
		return Result{Changed: applied.Changed}, false, nil
	}
	if cur, cerr := mutationgen.StillCurrent(ctx, s.opts.Store, mb.ID, gen); cerr != nil {
		return Result{}, false, cerr
	} else if !cur {
		// A local mutation landed after the apply transaction committed; keep
		// the old provider version so the next refresh re-reads the folder.
		return Result{Changed: applied.Changed, Version: stored}, true, nil
	}
	version := nextVersion
	if nextVersion != "" {
		if err := meta.Set(ctx, key, nextVersion); err != nil {
			return Result{}, false, err
		}
	} else {
		if err := metaDelete(ctx, meta, key); err != nil {
			return Result{}, false, err
		}
		version = ""
	}
	return Result{Changed: applied.Changed, Version: version}, false, nil
}
