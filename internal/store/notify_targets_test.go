package store

import (
	"context"
	"reflect"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestRuleTargetsAndJobDeliveryRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := openTestSQLite(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	priority := 5
	privacy := "subject"
	title := "{from}: {subject}"
	rule := &domain.Rule{
		ID: "adj", Position: 1, Enabled: true, Action: "adjust",
		Targets: []domain.RuleTarget{{
			DestinationID: "d1", Priority: &priority, PrivacyMax: &privacy,
			TitleFormat: &title, DisableLink: true,
		}},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.Rules().CreateRule(ctx, rule); err != nil {
		t.Fatal(err)
	}
	got, err := s.Rules().GetRule(ctx, "adj")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Targets, rule.Targets) {
		t.Fatalf("targets = %+v, want %+v", got.Targets, rule.Targets)
	}

	// A pre-migration row has no targets_json and falls back to destination ids.
	if _, err := s.exec(ctx, `INSERT INTO rules (
		id, position, enabled, mailbox_id, match_from_addresses_json,
		match_from_domains_json, match_list_ids_json, match_subject_json, action,
		destination_ids_json, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"legacy", 2, 1, "", "[]", "[]", "[]", "[]", "notify",
		`["d1","d2"]`, ms(now), ms(now)); err != nil {
		t.Fatal(err)
	}
	legacy, err := s.Rules().GetRule(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if got := domain.RuleTargetIDs(legacy.Targets); !reflect.DeepEqual(got, []string{"d1", "d2"}) {
		t.Fatalf("legacy targets = %v", got)
	}

	job := &domain.NotificationJob{
		ID: "j1", EventID: "ev1", DestinationID: "d1", MailboxID: "mb1",
		MessageID: "m1", Status: "pending", MaxAttempts: 3,
		PrivacyLevel: "subject", Delivery: &domain.DeliveryParams{
			Priority: 5, TitleFormat: "{from}: {subject}", ClickLink: true,
		},
		CreatedAt: now, UpdatedAt: now,
	}
	if ok, err := s.Jobs().CreateJob(ctx, job); err != nil || !ok {
		t.Fatalf("CreateJob = %v, %v", ok, err)
	}
	gotJob, err := s.Jobs().GetJob(ctx, "j1")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotJob.Delivery, job.Delivery) {
		t.Fatalf("delivery = %+v, want %+v", gotJob.Delivery, job.Delivery)
	}
}
