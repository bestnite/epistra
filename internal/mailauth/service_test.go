package mailauth_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/events"
	"mail/internal/mailauth"
	"mail/internal/notifications"
	"mail/internal/settings"
	"mail/internal/store"
)

type env struct {
	t        *testing.T
	ctx      context.Context
	st       domain.Store
	settings *settings.Service
	notify   *notifications.Engine
	broker   *events.Broker
	service  *mailauth.Service
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.OpenSQLite(ctx, filepath.Join(t.TempDir(), "mail.db"), 2)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	set := settings.New(st)
	notify, err := notifications.New(notifications.Options{
		Store:    st,
		Settings: set,
		DecryptSecret: func(string) (string, error) {
			return "{}", nil
		},
	})
	if err != nil {
		t.Fatalf("notifications.New: %v", err)
	}
	broker := events.New()
	svc := mailauth.New(mailauth.Options{
		Store:    st,
		Settings: set,
		Notifier: notify,
		Events:   broker,
	})
	return &env{t: t, ctx: ctx, st: st, settings: set, notify: notify, broker: broker, service: svc}
}

func (e *env) addMailbox(id string) {
	e.t.Helper()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	mb := &domain.Mailbox{
		ID:        id,
		Name:      "Primary",
		Provider:  domain.ProviderIMAP,
		Email:     id + "@example.test",
		State:     domain.MailboxActive,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := e.st.Mailboxes().CreateMailbox(e.ctx, mb); err != nil {
		e.t.Fatalf("CreateMailbox: %v", err)
	}
}

func (e *env) addDestination(id, kind string, enabled bool, privacy string) {
	e.t.Helper()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	d := &domain.Destination{
		ID:         id,
		Name:       id,
		Kind:       kind,
		Enabled:    enabled,
		PrivacyMax: privacy,
		Endpoint:   "https://example.test/hook",
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := e.st.Destinations().CreateDestination(e.ctx, d); err != nil {
		e.t.Fatalf("CreateDestination: %v", err)
	}
}

func (e *env) jobs(mailboxID string) []domain.NotificationJob {
	e.t.Helper()
	jobs, err := e.st.Jobs().ListJobs(e.ctx, domain.JobQuery{MailboxID: mailboxID})
	if err != nil {
		e.t.Fatalf("ListJobs: %v", err)
	}
	return jobs
}

func TestMarkNeedsReauthPersistsStateAndAlertsOncePerEpisode(t *testing.T) {
	e := newEnv(t)
	e.addMailbox("mb1")
	e.addDestination("d-full", notifications.KindWebhook, true, notifications.PrivacyFull)
	e.addDestination("d-disabled", notifications.KindWebhook, false, notifications.PrivacyFull)
	sub, cancel := e.broker.Subscribe()
	defer cancel()

	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	changed, err := e.service.MarkNeedsReauth(e.ctx, "mb1", now)
	if err != nil || !changed {
		t.Fatalf("MarkNeedsReauth changed=%v err=%v", changed, err)
	}
	mb, err := e.st.Mailboxes().GetMailbox(e.ctx, "mb1")
	if err != nil {
		t.Fatalf("GetMailbox: %v", err)
	}
	if mb.State != domain.MailboxNeedsReauth || mb.LastError != "reauthorization required" || mb.StatusMessage != "reauthorization required" {
		t.Fatalf("mailbox after auth failure = %+v", mb)
	}
	if !mb.UpdatedAt.Equal(now) {
		t.Fatalf("mailbox updatedAt = %v, want %v", mb.UpdatedAt, now)
	}
	jobs := e.jobs("mb1")
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d, want 1 (enabled destination only): %+v", len(jobs), jobs)
	}
	job := jobs[0]
	if job.DestinationID != "d-full" || job.MessageID != "" || job.Status != "pending" || job.MaxAttempts != 4 {
		t.Fatalf("unexpected auth alert job: %+v", job)
	}
	var payload map[string]any
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if payload["type"] != notifications.EventTypeMailboxAuthFailed || payload["mailbox_id"] != "mb1" || payload["mailbox_label"] != "Primary" {
		t.Fatalf("unexpected alert payload: %v", payload)
	}
	select {
	case ev := <-sub:
		if ev.Kind != "mailbox-changed" || ev.Data["reason"] != "auth-failed" || ev.Data["mailboxId"] != "mb1" {
			t.Fatalf("unexpected event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("missing mailbox-changed event")
	}

	// Repeated failures from other workers are idempotent and must not alert again.
	changed, err = e.service.MarkNeedsReauth(e.ctx, "mb1", now.Add(time.Minute))
	if err != nil || changed {
		t.Fatalf("repeat MarkNeedsReauth changed=%v err=%v", changed, err)
	}
	if got := len(e.jobs("mb1")); got != 1 {
		t.Fatalf("jobs after repeat = %d, want 1", got)
	}
	select {
	case ev := <-sub:
		t.Fatalf("unexpected repeated event: %+v", ev)
	default:
	}

	// Reauthorization returns the mailbox to active; a later failure is a new episode.
	mb.State = domain.MailboxActive
	mb.LastError = ""
	mb.StatusMessage = ""
	if err := e.st.Mailboxes().UpdateMailbox(e.ctx, mb); err != nil {
		t.Fatalf("UpdateMailbox active: %v", err)
	}
	changed, err = e.service.MarkNeedsReauth(e.ctx, "mb1", now.Add(2*time.Minute))
	if err != nil || !changed {
		t.Fatalf("second episode changed=%v err=%v", changed, err)
	}
	jobs = e.jobs("mb1")
	if len(jobs) != 2 || jobs[0].EventID == jobs[1].EventID {
		t.Fatalf("second episode jobs = %+v", jobs)
	}
}

func TestMarkNeedsReauthSkipsAlertsWhenDisabled(t *testing.T) {
	e := newEnv(t)
	e.addMailbox("mb1")
	e.addDestination("d-full", notifications.KindWebhook, true, notifications.PrivacyFull)
	raw, _ := json.Marshal(false)
	if err := e.settings.Set(e.ctx, settings.ScopeGlobal, "global", map[string]json.RawMessage{
		settings.KeyNotifyMailboxAuthAlerts: raw,
	}); err != nil {
		t.Fatalf("Set alert setting: %v", err)
	}
	changed, err := e.service.MarkNeedsReauth(e.ctx, "mb1", time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC))
	if err != nil || !changed {
		t.Fatalf("MarkNeedsReauth changed=%v err=%v", changed, err)
	}
	mb, err := e.st.Mailboxes().GetMailbox(e.ctx, "mb1")
	if err != nil {
		t.Fatalf("GetMailbox: %v", err)
	}
	if mb.State != domain.MailboxNeedsReauth {
		t.Fatalf("mailbox state = %q, want needs_reauth", mb.State)
	}
	if jobs := e.jobs("mb1"); len(jobs) != 0 {
		t.Fatalf("jobs with alerts disabled = %+v, want none", jobs)
	}
}
