package notifications

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

func TestProcessMailboxAuthFailureFreezesSystemJobs(t *testing.T) {
	env := newTestEnv(t, nil)
	mb := env.addMailbox("mb")
	mb.State = domain.MailboxNeedsReauth
	now := env.clock.Now()
	full := env.addDestination(&domain.Destination{ID: "full", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacyFull, Endpoint: "https://example.test/full"})
	env.addDestination(&domain.Destination{ID: "generic", Kind: KindNtfy, Enabled: true, PrivacyMax: PrivacyGeneric, Endpoint: "https://ntfy.example.test", Topic: "alerts"})
	env.addDestination(&domain.Destination{ID: "off", Kind: KindWebhook, Enabled: false, PrivacyMax: PrivacyFull, Endpoint: "https://example.test/off"})

	created, err := env.engine.ProcessMailboxAuthFailure(context.Background(), env.store, mb, MailboxAuthFailureOptions{Enabled: true, RetryBudget: 2, Now: now})
	if err != nil || created != 2 {
		t.Fatalf("ProcessMailboxAuthFailure created=%d err=%v", created, err)
	}
	jobs := env.jobs()
	if len(jobs) != 2 {
		t.Fatalf("jobs = %d, want 2: %+v", len(jobs), jobs)
	}
	byDest := map[string]domain.NotificationJob{}
	for _, j := range jobs {
		byDest[j.DestinationID] = j
		if j.MessageID != "" || j.Status != "pending" || j.MaxAttempts != 3 || !j.CreatedAt.Equal(now) {
			t.Fatalf("unexpected job fields: %+v", j)
		}
		var payload frozenPayload
		if err := json.Unmarshal(j.Payload, &payload); err != nil {
			t.Fatalf("payload: %v", err)
		}
		if payload.Type != EventTypeMailboxAuthFailed || payload.MailboxID != "mb" || payload.MessageID != "" {
			t.Fatalf("unexpected payload: %+v", payload)
		}
	}
	fullJob := byDest[full.ID]
	if !containsString(fullJob.AllowedFields, "mailbox_label") || !strings.Contains(string(fullJob.Payload), `"mailbox_label":"Personal"`) || !fullJob.Delivery.ClickLink {
		t.Fatalf("full privacy job = %+v payload=%s", fullJob, fullJob.Payload)
	}
	genericJob := byDest["generic"]
	if len(genericJob.AllowedFields) != 0 || strings.Contains(string(genericJob.Payload), "mailbox_label") {
		t.Fatalf("generic privacy job leaked label: %+v payload=%s", genericJob, genericJob.Payload)
	}

	// A duplicate call within the same episode reuses the event id and creates nothing new.
	again, err := env.engine.ProcessMailboxAuthFailure(context.Background(), env.store, mb, MailboxAuthFailureOptions{Enabled: true, RetryBudget: 2, Now: now})
	if err != nil || again != 0 {
		t.Fatalf("duplicate ProcessMailboxAuthFailure created=%d err=%v", again, err)
	}
	if got := len(env.jobs()); got != 2 {
		t.Fatalf("jobs after duplicate = %d, want 2", got)
	}
	if disabled, err := env.engine.ProcessMailboxAuthFailure(context.Background(), env.store, mb, MailboxAuthFailureOptions{Enabled: false, Now: now}); err != nil || disabled != 0 {
		t.Fatalf("disabled ProcessMailboxAuthFailure created=%d err=%v", disabled, err)
	}
}

func TestMailboxAuthFailureDeliveryUsesConnectionLinkAndIgnoresNewMailSetting(t *testing.T) {
	fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
		return 200, nil, `{"id":"ok"}`
	})
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client {
		return fx.server.Client()
	})
	// New-mail notifications are disabled; the system alert still delivers.
	env.settings.setGlobal(settings.KeyNotifyEnabled, false)
	mb := env.addMailbox("mb")
	mb.State = domain.MailboxNeedsReauth
	env.addDestination(&domain.Destination{
		ID: "hook", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacyFull,
		Endpoint: fx.server.URL + "/hook", ClickLink: true,
	})
	now := env.clock.Now()
	if created, err := env.engine.ProcessMailboxAuthFailure(context.Background(), env.store, mb, MailboxAuthFailureOptions{Enabled: true, RetryBudget: 1, Now: now}); err != nil || created != 1 {
		t.Fatalf("ProcessMailboxAuthFailure created=%d err=%v", created, err)
	}
	report, err := env.engine.DeliverDue(context.Background())
	if err != nil {
		t.Fatalf("DeliverDue: %v", err)
	}
	if report.Checked != 1 || report.Sent != 1 {
		t.Fatalf("report = %+v", report)
	}
	reqs := fx.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	body := decodeJSONBody(t, reqs[0].Body)
	if body["type"] != EventTypeMailboxAuthFailed || body["mailbox_label"] != "Personal" {
		t.Fatalf("unexpected webhook body: %v", body)
	}
	if body["url"] != "https://mail.example.test/settings/connections" {
		t.Fatalf("url = %v", body["url"])
	}
	for _, key := range []string{"from", "to", "subject", "body_excerpt"} {
		if _, ok := body[key]; ok {
			t.Fatalf("system alert body included %s: %v", key, body)
		}
	}
}

func TestMailboxAuthFailureDeliveryCanceledWhenAlertsDisabled(t *testing.T) {
	fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
		return 200, nil, `{"id":"ok"}`
	})
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client {
		return fx.server.Client()
	})
	mb := env.addMailbox("mb")
	mb.State = domain.MailboxNeedsReauth
	env.addDestination(&domain.Destination{
		ID: "hook", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacyFull,
		Endpoint: fx.server.URL + "/hook",
	})
	now := env.clock.Now()
	if created, err := env.engine.ProcessMailboxAuthFailure(context.Background(), env.store, mb, MailboxAuthFailureOptions{Enabled: true, Now: now}); err != nil || created != 1 {
		t.Fatalf("ProcessMailboxAuthFailure created=%d err=%v", created, err)
	}
	env.settings.setGlobal(settings.KeyNotifyMailboxAuthAlerts, false)
	report, err := env.engine.DeliverDue(context.Background())
	if err != nil {
		t.Fatalf("DeliverDue: %v", err)
	}
	if report.Canceled != 1 || fx.Count() != 0 {
		t.Fatalf("report=%+v requests=%d", report, fx.Count())
	}
	jobs := env.jobs()
	if len(jobs) != 1 || jobs[0].Status != "canceled" || jobs[0].LastError != "auth_alerts_disabled" {
		t.Fatalf("job = %+v", jobs)
	}
}

func TestMailboxAuthFailureChannelRendering(t *testing.T) {
	fields := map[string]string{"mailbox_label": "Personal"}
	if got := renderEventTitle(EventTypeMailboxAuthFailed, PrivacyFull, "", fields); got != "Reauthorization required: Personal" {
		t.Fatalf("title = %q", got)
	}
	if got := renderEventTitle(EventTypeMailboxAuthFailed, PrivacyGeneric, "", nil); got != "Mailbox reauthorization required" {
		t.Fatalf("generic title = %q", got)
	}
	if got := buildEventNtfyBody(EventTypeMailboxAuthFailed, PrivacyFull, fields); !strings.Contains(got, "Mailbox: Personal") || !strings.Contains(got, "Reauthorize in Settings") {
		t.Fatalf("ntfy body = %q", got)
	}
	opt := deliveryOptions{level: PrivacyFull, clickLink: true, eventType: EventTypeMailboxAuthFailed, locale: "en"}
	raw, err := buildWebPushPayload(opt, fields, "https://mail.example.test/settings/connections", "evt_alert", false)
	if err != nil {
		t.Fatalf("buildWebPushPayload: %v", err)
	}
	var push webPushPayload
	if err := json.Unmarshal(raw, &push); err != nil {
		t.Fatalf("push json: %v", err)
	}
	if push.Title != "Reauthorization required: Personal" || !strings.Contains(push.Body, "Reauthorize in Settings") || push.URL != "https://mail.example.test/settings/connections" {
		t.Fatalf("webpush payload = %+v", push)
	}
	text, mode := telegramText(&domain.Destination{Format: FormatHTML}, opt, fields, false)
	if mode != "HTML" || !strings.Contains(text, "<b>Reauthorization required: Personal</b>") || !strings.Contains(text, "Reauthorize in Settings") {
		t.Fatalf("telegram text = %q mode=%q", text, mode)
	}
}
