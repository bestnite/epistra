// Package mailauth records mailbox authorization failures and triggers the
// owner-facing alerts that accompany them. It is shared by the OAuth token
// factory, sync scheduler, realtime watchers and background indexers so every
// entry point agrees on one mailbox state transition.
package mailauth

import (
	"context"
	"errors"
	"strings"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/notifications"
	"mail/internal/settings"
)

const reauthMessage = "reauthorization required"

// Settings is the effective-settings reader subset needed to decide whether a
// system alert is enabled and what retry budget applies.
type Settings interface {
	Bool(ctx context.Context, mailboxID, key string) (bool, error)
	Int(ctx context.Context, mailboxID, key string) (int, error)
}

// Notifier freezes system notification jobs inside the same transaction as the
// mailbox state transition.
type Notifier interface {
	ProcessMailboxAuthFailure(ctx context.Context, st notifications.Store, mailbox *domain.Mailbox, opts notifications.MailboxAuthFailureOptions) (int, error)
}

// Marker marks a mailbox as requiring reauthorization. Background services use
// this narrow interface so tests can observe the call without a full notifier.
type Marker interface {
	MarkNeedsReauth(ctx context.Context, mailboxID string, now time.Time) (bool, error)
}

// Options configures a Service.
type Options struct {
	Store    domain.Store
	Settings Settings
	Notifier Notifier
	Events   *events.Broker
	Clock    func() time.Time
}

// Service marks mailboxes as needing reauthorization and enqueues the alert
// jobs for that transition.
type Service struct {
	store    domain.Store
	settings Settings
	notifier Notifier
	events   *events.Broker
	clock    func() time.Time
}

// New builds a Service. Store is required; a nil notifier simply skips system
// alerts while still persisting the mailbox state.
func New(opts Options) *Service {
	s := &Service{
		store:    opts.Store,
		settings: opts.Settings,
		notifier: opts.Notifier,
		events:   opts.Events,
		clock:    opts.Clock,
	}
	if s.clock == nil {
		s.clock = time.Now
	}
	return s
}

// MarkNeedsReauth transitions one mailbox to needs_reauth. It returns true
// only when the mailbox was not already in that state, which makes repeated
// failures from concurrent workers idempotent and ensures one alert per
// failure episode. The state update and notification job freeze commit in one
// transaction before the mailbox-changed event is published.
func (s *Service) MarkNeedsReauth(ctx context.Context, mailboxID string, now time.Time) (bool, error) {
	if s == nil || s.store == nil || strings.TrimSpace(mailboxID) == "" {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if now.IsZero() {
		now = s.clock()
	}
	now = now.UTC()
	bg := context.WithoutCancel(ctx)

	alertEnabled := true
	if s.settings != nil {
		if v, err := s.settings.Bool(bg, "", settings.KeyNotifyMailboxAuthAlerts); err == nil {
			alertEnabled = v
		}
	}
	retryBudget := 3
	if s.settings != nil {
		if v, err := s.settings.Int(bg, "", settings.KeyRetryBudget); err == nil {
			retryBudget = v
		}
	}
	if retryBudget < 0 {
		retryBudget = 0
	}
	if retryBudget > 10 {
		retryBudget = 10
	}

	changed := false
	err := s.store.InTx(bg, func(st domain.Store) error {
		mb, err := st.Mailboxes().GetMailbox(bg, mailboxID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil
			}
			return err
		}
		if mb == nil || mb.State == domain.MailboxNeedsReauth {
			return nil
		}
		mb.State = domain.MailboxNeedsReauth
		mb.StatusMessage = reauthMessage
		mb.LastError = reauthMessage
		mb.UpdatedAt = now
		if err := st.Mailboxes().UpdateMailbox(bg, mb); err != nil {
			return err
		}
		if alertEnabled && s.notifier != nil {
			if _, err := s.notifier.ProcessMailboxAuthFailure(bg, st, mb, notifications.MailboxAuthFailureOptions{
				Enabled:     true,
				RetryBudget: retryBudget,
				Now:         now,
			}); err != nil {
				return err
			}
		}
		changed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if changed && s.events != nil {
		s.events.Publish("mailbox-changed", map[string]any{"mailboxId": mailboxID, "reason": "auth-failed"})
	}
	return changed, nil
}
