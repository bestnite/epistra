package notifications

import (
	"encoding/json"
	"testing"

	"mail/internal/domain"
	"mail/internal/settings"
)

func testIntPtr(v int) *int          { return &v }
func testStringPtr(v string) *string { return &v }

func TestEvaluateRoutingAdjustments(t *testing.T) {
	ntfy := domain.Destination{
		ID: "ntfy", Name: "Phone", Kind: KindNtfy, Enabled: true,
		PrivacyMax: PrivacyFull, Priority: 3, TitleFormat: "base {mailbox_label}", ClickLink: true,
	}
	hook := domain.Destination{
		ID: "hook", Name: "Hook", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacyFull,
	}
	rules := []domain.Rule{
		{
			ID: "route", Position: 2, Enabled: true, MatchSubject: []string{"invoice"},
			Action: "notify",
			Targets: []domain.RuleTarget{{
				DestinationID: "ntfy",
				Priority:      testIntPtr(4),
				PrivacyMax:    testStringPtr(PrivacySubject),
				TitleFormat:   testStringPtr("route {subject}"),
			}},
		},
		{
			ID: "adjust-first", Position: 3, Enabled: true, MatchSubject: []string{"invoice"},
			Action: "adjust",
			Targets: []domain.RuleTarget{{
				DestinationID: "ntfy",
				Priority:      testIntPtr(5),
				PrivacyMax:    testStringPtr(PrivacySender),
				TitleFormat:   testStringPtr("{from}"),
				DisableLink:   true,
			}},
		},
		{
			ID: "adjust-later", Position: 4, Enabled: true, MatchSubject: []string{"invoice"},
			Action: "adjust",
			Targets: []domain.RuleTarget{{
				DestinationID: "ntfy",
				Priority:      testIntPtr(2),
				PrivacyMax:    testStringPtr(PrivacyFull),
				TitleFormat:   testStringPtr("later"),
			}},
		},
		{
			// Adjust rules never add a destination that routing did not select.
			ID: "adjust-hook", Position: 5, Enabled: true, MatchSubject: []string{"invoice"},
			Action:  "adjust",
			Targets: []domain.RuleTarget{{DestinationID: "hook", PrivacyMax: testStringPtr(PrivacyGeneric)}},
		},
		{
			ID: "adjust-no-link", Position: 6, Enabled: true, MatchSubject: []string{"nolink"},
			Action:  "adjust",
			Targets: []domain.RuleTarget{{DestinationID: "hook", DisableLink: true}},
		},
	}
	out := EvaluateRouting(RoutingInput{
		MailboxID:    "mb",
		SenderAddr:   "billing@example.org",
		SenderDomain: "example.org",
		Subject:      "Invoice ready",
		Rules:        rules,
		Destinations: []domain.Destination{ntfy, hook},
	})
	if out.Decision != DecisionNotified || out.RuleID != "route" {
		t.Fatalf("decision=%q rule=%q", out.Decision, out.RuleID)
	}
	if len(out.Destinations) != 1 {
		t.Fatalf("destinations=%+v", out.Destinations)
	}
	got := out.Destinations[0]
	if got.Destination.ID != "ntfy" || got.Priority != 5 || got.PrivacyMax != PrivacySender ||
		got.TitleFormat != "{from}" || got.ClickLink {
		t.Fatalf("effective target=%+v", got)
	}

	out = EvaluateRouting(RoutingInput{
		MailboxID:              "mb",
		SenderAddr:             "billing@example.org",
		SenderDomain:           "example.org",
		Subject:                "Other",
		Rules:                  rules,
		Destinations:           []domain.Destination{ntfy, hook},
		FallbackDestinationIDs: []string{"hook"},
	})
	if out.Decision != DecisionFallback || out.RuleID != "" || len(out.Destinations) != 1 || out.Destinations[0].Destination.ID != "hook" {
		t.Fatalf("fallback outcome=%+v", out)
	}
	if out.Destinations[0].PrivacyMax != PrivacyFull {
		t.Fatalf("unmatched adjust changed fallback privacy: %+v", out.Destinations[0])
	}
	if !out.Destinations[0].ClickLink {
		t.Fatalf("webhook fallback lost its default link: %+v", out.Destinations[0])
	}
	out = EvaluateRouting(RoutingInput{
		MailboxID:              "mb",
		SenderAddr:             "billing@example.org",
		SenderDomain:           "example.org",
		Subject:                "nolink",
		Rules:                  rules,
		Destinations:           []domain.Destination{ntfy, hook},
		FallbackDestinationIDs: []string{"hook"},
	})
	if len(out.Destinations) != 1 || out.Destinations[0].ClickLink {
		t.Fatalf("webhook adjust did not disable link: %+v", out)
	}
}

func TestEvaluateRoutingSuppressAndMute(t *testing.T) {
	ntfy := domain.Destination{ID: "ntfy", Kind: KindNtfy, Enabled: true, PrivacyMax: PrivacyFull}
	hook := domain.Destination{ID: "hook", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacyFull}
	route := domain.Rule{
		ID: "route", Position: 1, Enabled: true, Action: "notify",
		Targets: domain.RuleTargetsFromIDs([]string{"ntfy", "hook"}),
	}
	suppressNtfy := domain.Rule{
		ID: "suppress-ntfy", Position: 2, Enabled: true, MatchSubject: []string{"lists"},
		Action:  "adjust",
		Targets: []domain.RuleTarget{{DestinationID: "ntfy", Suppress: true}},
	}
	suppressHook := domain.Rule{
		ID: "suppress-hook", Position: 3, Enabled: true, MatchSubject: []string{"stop"},
		Action:  "adjust",
		Targets: []domain.RuleTarget{{DestinationID: "hook", Suppress: true}},
	}
	rules := []domain.Rule{route, suppressNtfy, suppressHook}

	out := EvaluateRouting(RoutingInput{
		MailboxID: "mb", Subject: "daily lists", Rules: rules,
		Destinations: []domain.Destination{ntfy, hook},
	})
	if out.Decision != DecisionNotified || len(out.Destinations) != 1 || out.Destinations[0].Destination.ID != "hook" {
		t.Fatalf("partial suppression=%+v", out)
	}
	if len(out.Skipped) != 1 || out.Skipped[0].DestinationID != "ntfy" || out.Skipped[0].Reason != "suppressed" {
		t.Fatalf("suppressed skipped=%+v", out.Skipped)
	}

	out = EvaluateRouting(RoutingInput{
		MailboxID: "mb", Subject: "daily lists stop", Rules: rules,
		Destinations: []domain.Destination{ntfy, hook},
	})
	if out.Decision != DecisionMuted || out.RuleID != "suppress-ntfy" || len(out.Destinations) != 0 {
		t.Fatalf("all suppressed=%+v", out)
	}
	if len(out.Skipped) != 2 {
		t.Fatalf("all suppressed skipped=%+v", out.Skipped)
	}
}

func TestValidateRuleConfigTargets(t *testing.T) {
	valid := []domain.Rule{
		{Action: "notify", Targets: []domain.RuleTarget{{DestinationID: "a", Priority: testIntPtr(5), PrivacyMax: testStringPtr(PrivacySubject), TitleFormat: testStringPtr("{subject}"), DisableLink: true}}},
		{Action: "adjust", Targets: []domain.RuleTarget{{DestinationID: "a", Suppress: true}}},
		{Action: "adjust", Targets: []domain.RuleTarget{{DestinationID: "a", Priority: testIntPtr(1)}}},
		{Action: "mute"},
	}
	for i := range valid {
		if err := ValidateRuleConfig(&valid[i]); err != nil {
			t.Fatalf("valid rule %d rejected: %v", i, err)
		}
	}
	invalid := []domain.Rule{
		{Action: "notify"},
		{Action: "adjust"},
		{Action: "mute", Targets: domain.RuleTargetsFromIDs([]string{"a"})},
		{Action: "adjust", Targets: []domain.RuleTarget{{DestinationID: "a"}}},
		{Action: "notify", Targets: []domain.RuleTarget{{DestinationID: "a", Suppress: true}}},
		{Action: "notify", Targets: []domain.RuleTarget{{DestinationID: "a"}, {DestinationID: "a"}}},
		{Action: "notify", Targets: []domain.RuleTarget{{DestinationID: "a", Priority: testIntPtr(6)}}},
		{Action: "notify", Targets: []domain.RuleTarget{{DestinationID: "a", PrivacyMax: testStringPtr("everything")}}},
		{Action: "notify", Targets: []domain.RuleTarget{{DestinationID: "a", TitleFormat: testStringPtr("{body}")}}},
		{Action: "other", Targets: domain.RuleTargetsFromIDs([]string{"a"})},
	}
	for i := range invalid {
		if err := ValidateRuleConfig(&invalid[i]); err == nil {
			t.Fatalf("invalid rule %d accepted: %+v", i, invalid[i])
		}
	}

	var legacy domain.Rule
	if err := json.Unmarshal([]byte(`{"action":"notify","destinationIds":["a","b"]}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if len(legacy.Targets) != 2 || legacy.Targets[0].DestinationID != "a" || legacy.Targets[1].DestinationID != "b" {
		t.Fatalf("legacy destinationIds did not convert: %+v", legacy.Targets)
	}
}

func TestProcessArrivalFreezesRuleOverrides(t *testing.T) {
	env, mb := basePreviewEnv(t)
	dest := env.addDestination(&domain.Destination{
		ID: "ntfy", Name: "Phone", Kind: KindNtfy, Enabled: true, PrivacyMax: PrivacyFull,
		Priority: 2, TitleFormat: "base", ClickLink: true, Endpoint: "https://ntfy.example", Topic: "alerts",
	})
	env.addRule(domain.Rule{
		ID: "route", Position: 1, Enabled: true, MatchSubject: []string{"invoice"},
		Action: "notify",
		Targets: []domain.RuleTarget{{
			DestinationID: dest.ID,
			Priority:      testIntPtr(4),
			PrivacyMax:    testStringPtr(PrivacySubject),
			TitleFormat:   testStringPtr("route title"),
		}},
	})
	env.addRule(domain.Rule{
		ID: "adjust", Position: 2, Enabled: true, MatchSubject: []string{"invoice"},
		Action: "adjust",
		Targets: []domain.RuleTarget{{
			DestinationID: dest.ID,
			Priority:      testIntPtr(5),
			PrivacyMax:    testStringPtr(PrivacySender),
			TitleFormat:   testStringPtr("{mailbox_label}"),
			DisableLink:   true,
		}},
	})
	now := env.clock.Now()
	rec := env.process(mb, env.message("p-invoice", "billing@example.org", "Invoice ready", now), ArrivalOptions{Now: now})
	if rec.Decision != DecisionNotified {
		t.Fatalf("arrival decision=%q", rec.Decision)
	}
	jobs := env.jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs=%d", len(jobs))
	}
	job := jobs[0]
	if job.PrivacyLevel != PrivacySender || job.Delivery == nil ||
		job.Delivery.Priority != 5 || job.Delivery.TitleFormat != "{mailbox_label}" || job.Delivery.ClickLink {
		t.Fatalf("frozen job params=%+v delivery=%+v", job.PrivacyLevel, job.Delivery)
	}
}

func TestProcessArrivalSuppressAllMutesWithoutFallback(t *testing.T) {
	env, mb := basePreviewEnv(t)
	dest := env.addDestination(&domain.Destination{
		ID: "ntfy", Kind: KindNtfy, Enabled: true, PrivacyMax: PrivacySubject,
		Endpoint: "https://ntfy.example", Topic: "alerts",
	})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})
	env.addRule(domain.Rule{
		ID: "route", Position: 1, Enabled: true, MatchSubject: []string{"route"},
		Action: "notify", Targets: domain.RuleTargetsFromIDs([]string{dest.ID}),
	})
	env.addRule(domain.Rule{
		ID: "suppress", Position: 2, Enabled: true, MatchSubject: []string{"stop"},
		Action: "adjust", Targets: []domain.RuleTarget{{DestinationID: dest.ID, Suppress: true}},
	})
	now := env.clock.Now()
	rec := env.process(mb, env.message("suppressed1", "a@b.test", "route stop", now), ArrivalOptions{Now: now})
	if rec.Decision != DecisionMuted || rec.RuleID != "suppress" || len(rec.NotificationJobIDs) != 0 || len(rec.DestinationIDs) != 0 {
		t.Fatalf("suppressed arrival=%+v", rec)
	}
	if len(env.jobs()) != 0 {
		t.Fatalf("suppressed arrival created jobs: %+v", env.jobs())
	}
}
