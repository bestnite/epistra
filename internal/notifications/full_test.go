package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"mail/internal/domain"
)

func TestFullDisclosureDeliversRecipientAndExcerpt(t *testing.T) {
	fx := newHTTPFixture(t, nil)
	env, mb, dest := webhookPreviewEnv(t, fx, PrivacyFull)
	env.engine.bodyExcerpt = func(ctx context.Context, mailboxID, messageID string) (string, error) {
		if mailboxID != mb.ID || messageID != domain.MessageID(mb.ID, "full1") {
			t.Fatalf("excerpt lookup = %q %q", mailboxID, messageID)
		}
		return "  Hello\t\nworld\x00 " + strings.Repeat("x", 240), nil
	}
	now := env.clock.Now()
	msg := env.message("full1", "alice@example.org", "Quarterly report", now)
	msg.FromName = "Alice"
	msg.To = []domain.Address{{Name: "Owner", Email: "owner@example.test"}}
	env.process(mb, msg, ArrivalOptions{Now: now})
	jobs := env.jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs=%d", len(jobs))
	}
	job := jobs[0]
	if job.PrivacyLevel != PrivacyFull || !containsString(job.AllowedFields, "to") || !containsString(job.AllowedFields, "body_excerpt") {
		t.Fatalf("full job = %+v", job)
	}
	if strings.Contains(string(job.Payload), "body_excerpt") {
		t.Fatalf("body excerpt frozen into sync payload: %s", job.Payload)
	}
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	body := decodeJSONBody(t, fx.Requests()[0].Body)
	if body["mailbox_label"] != "Personal" ||
		body["from"] != "Alice <alice@example.org>" ||
		body["to"] != "Owner <owner@example.test>" ||
		body["subject"] != "Quarterly report" {
		t.Fatalf("full body = %v", body)
	}
	excerpt, _ := body["body_excerpt"].(string)
	if !strings.HasPrefix(excerpt, "Hello world") || strings.ContainsAny(excerpt, "\x00\t\n") {
		t.Fatalf("excerpt = %q", excerpt)
	}
	wantExcerpt := "Hello world " + strings.Repeat("x", 240)
	if excerpt != wantExcerpt {
		t.Fatalf("excerpt = %q, want the complete sanitized body without an arbitrary length cap", excerpt)
	}
	_ = dest
}

func TestFullDisclosureIncludesVerificationContent(t *testing.T) {
	fx := newHTTPFixture(t, nil)
	env, mb, _ := webhookPreviewEnv(t, fx, PrivacyFull)
	called := false
	env.engine.bodyExcerpt = func(context.Context, string, string) (string, error) {
		called = true
		return "Your code is 123456", nil
	}
	now := env.clock.Now()
	msg := env.message("otp1", "alice@example.org", "Your verification code is 123456", now)
	msg.To = []domain.Address{{Email: "owner@example.test"}}
	env.process(mb, msg, ArrivalOptions{Now: now})
	job := env.jobs()[0]
	if !containsString(job.AllowedFields, "subject") || !containsString(job.AllowedFields, "body_excerpt") {
		t.Fatalf("full verification job allowed = %v", job.AllowedFields)
	}
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("full disclosure did not fetch verification excerpt")
	}
	body := decodeJSONBody(t, fx.Requests()[0].Body)
	if body["subject"] != "Your verification code is 123456" || body["body_excerpt"] != "Your code is 123456" {
		t.Fatalf("full verification content = %v", body)
	}
	if body["to"] != "owner@example.test" {
		t.Fatalf("recipient missing: %v", body)
	}
}

func TestFullDisclosureExcerptFailureStillDelivers(t *testing.T) {
	fx := newHTTPFixture(t, nil)
	env, mb, _ := webhookPreviewEnv(t, fx, PrivacyFull)
	env.engine.bodyExcerpt = func(context.Context, string, string) (string, error) {
		return "", errors.New("body unavailable")
	}
	now := env.clock.Now()
	msg := env.message("fail1", "alice@example.org", "Subject", now)
	msg.To = []domain.Address{{Email: "owner@example.test"}}
	env.process(mb, msg, ArrivalOptions{Now: now})
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	body := decodeJSONBody(t, fx.Requests()[0].Body)
	if body["subject"] != "Subject" || body["to"] != "owner@example.test" {
		t.Fatalf("delivery lost fields: %v", body)
	}
	if _, ok := body["body_excerpt"]; ok {
		t.Fatalf("failed excerpt present: %v", body)
	}
}

func TestFullDisclosureDeliversFrozenVerificationSubjectAndExcerpt(t *testing.T) {
	fx := newHTTPFixture(t, nil)
	env, mb, dest := webhookPreviewEnv(t, fx, PrivacyFull)
	called := false
	env.engine.bodyExcerpt = func(context.Context, string, string) (string, error) {
		called = true
		return "Your code is 123456", nil
	}
	now := env.clock.Now()
	frozen, _ := json.Marshal(frozenPayload{
		EventID: "evt_manual_full", Type: "new_mail", MailboxID: mb.ID,
		MessageID: domain.MessageID(mb.ID, "manual_full"), ReceivedAt: now,
		MailboxLabel: "Personal", From: "alice@example.org", To: "owner@example.test",
		Subject: "Your verification code is 12345",
	})
	job := &domain.NotificationJob{
		ID: "job_manual_full", EventID: "evt_manual_full", DestinationID: dest.ID, MailboxID: mb.ID,
		MessageID: domain.MessageID(mb.ID, "manual_full"), Status: "pending", MaxAttempts: 4,
		NextAttemptAt: now, AllowedFields: []string{"mailbox_label", "from", "to", "subject", "body_excerpt"},
		PrivacyLevel: PrivacyFull, Payload: frozen, EndpointHash: Fingerprint(dest),
		CreatedAt: now, UpdatedAt: now,
	}
	if _, err := env.store.Jobs().CreateJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("full disclosure did not fetch frozen verification excerpt")
	}
	body := decodeJSONBody(t, fx.Requests()[0].Body)
	if body["subject"] != "Your verification code is 12345" || body["body_excerpt"] != "Your code is 123456" {
		t.Fatalf("frozen full verification content = %v", body)
	}
}

func TestFullDisclosureTightenedToSubjectDropsRecipientAndExcerpt(t *testing.T) {
	fx := newHTTPFixture(t, nil)
	env, mb, dest := webhookPreviewEnv(t, fx, PrivacyFull)
	called := false
	env.engine.bodyExcerpt = func(context.Context, string, string) (string, error) {
		called = true
		return "body", nil
	}
	now := env.clock.Now()
	msg := env.message("tight1", "alice@example.org", "Subject", now)
	msg.To = []domain.Address{{Email: "owner@example.test"}}
	env.process(mb, msg, ArrivalOptions{Now: now})
	dest.PrivacyMax = PrivacySubject
	env.store.destinations[dest.ID] = cloneDest(dest)
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("excerpt fetched after destination tightened to subject")
	}
	body := decodeJSONBody(t, fx.Requests()[0].Body)
	if body["subject"] != "Subject" {
		t.Fatalf("subject missing: %v", body)
	}
	if _, ok := body["to"]; ok {
		t.Fatalf("recipient leaked: %v", body)
	}
	if _, ok := body["body_excerpt"]; ok {
		t.Fatalf("excerpt leaked: %v", body)
	}
}

func TestFullDisclosureWebPushDefaultsTitleToSubject(t *testing.T) {
	dest := &domain.Destination{Kind: KindWebPush, PrivacyMax: PrivacyFull}
	raw, err := buildWebPushPayload(testDeliveryOptions(dest), map[string]string{
		"mailbox_label": "Personal",
		"from":          "Alice <alice@example.test>",
		"to":            "Owner <owner@example.test>",
		"subject":       "Quarterly report",
		"body_excerpt":  "Hello world",
	}, "https://mail.example.test/open/token", "evt_full", false)
	if err != nil {
		t.Fatal(err)
	}
	var payload webPushPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Title != "Quarterly report" {
		t.Fatalf("title = %q", payload.Title)
	}
	wantBody := "From: Alice <alice@example.test>\nTo: Owner <owner@example.test>\n\nHello world"
	if payload.Body != wantBody {
		t.Fatalf("body = %q, want %q", payload.Body, wantBody)
	}
}

func TestProcessArrivalUsesSettingsSnapshotWithoutDisclosureSetting(t *testing.T) {
	env, mb := basePreviewEnv(t)
	dest := env.addDestination(&domain.Destination{ID: "snap_full", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacyFull, Endpoint: "https://hook.example/snap"})
	now := env.clock.Now()
	snap := &ArrivalSettings{
		Enabled:                true,
		UnreadOnly:             true,
		CatchUpHours:           24,
		FallbackDestinationIDs: []string{dest.ID},
		RetryBudget:            1,
	}
	env.engine.settings = failingSettings{}
	rec, err := env.engine.ProcessArrival(context.Background(), env.store, mb, env.message("snapfull", "alice@example.org", "Snapshot path", now), ArrivalOptions{Now: now, Settings: snap})
	if err != nil {
		t.Fatalf("ProcessArrival with snapshot queried settings: %v", err)
	}
	if rec.Decision != DecisionFallback || len(rec.NotificationJobIDs) != 1 {
		t.Fatalf("ledger=%+v", rec)
	}
	jobs := env.jobs()
	if len(jobs) != 1 || jobs[0].PrivacyLevel != PrivacyFull || !containsString(jobs[0].AllowedFields, "body_excerpt") {
		t.Fatalf("jobs=%+v", jobs)
	}
}
