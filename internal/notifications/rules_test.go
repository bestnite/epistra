package notifications

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

func basePreviewEnv(t *testing.T) (*testEnv, *domain.Mailbox) {
	t.Helper()
	env := newTestEnv(t, nil)
	mb := env.addMailbox("mb")
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	env.settings.setGlobal(settings.KeyNotifyDisclosure, PrivacySubject)
	env.settings.setGlobal(settings.KeyNotifyCatchUp, 24)
	return env, mb
}

func TestPreviewRuleOrderingAndMatching(t *testing.T) {
	env, mb := basePreviewEnv(t)
	mb2 := env.addMailbox("mb2")
	_ = mb2
	destA := env.addDestination(&domain.Destination{ID: "destA", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: "https://hook.example/a"})
	destB := env.addDestination(&domain.Destination{ID: "destB", Kind: KindNtfy, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: "https://ntfy.example", Topic: "alerts"})
	destFB := env.addDestination(&domain.Destination{ID: "destFB", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: "https://hook.example/fb"})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{destFB.ID})

	// Rules are inserted deliberately out of order; the engine must order by
	// position then id and stop at the first match.
	env.addRule(domain.Rule{ID: "r_06", Position: 6, Enabled: true, MatchSubject: []string{"alert"}, Action: "notify", DestinationIDs: []string{destA.ID}})
	env.addRule(domain.Rule{ID: "r_05", Position: 5, Enabled: false, MatchSubject: []string{"disabled"}, Action: "notify", DestinationIDs: []string{destB.ID}})
	env.addRule(domain.Rule{ID: "r_04", Position: 4, Enabled: true, MailboxID: "mb2", MatchFromAddresses: []string{"special@example.org"}, Action: "notify", DestinationIDs: []string{destA.ID}})
	env.addRule(domain.Rule{ID: "r_02a", Position: 2, Enabled: true,
		MatchFromAddresses: []string{"boss@example.org", "ceo@example.org"},
		MatchFromDomains:   []string{"example.org", "biz.example"},
		MatchListIDs:       []string{"list.example.org"},
		Action:             "notify", DestinationIDs: []string{destB.ID}})
	env.addRule(domain.Rule{ID: "r_02b", Position: 2, Enabled: true,
		MatchFromDomains: []string{"example.org"}, MatchSubject: []string{"INVOICE"},
		Action: "notify", DestinationIDs: []string{destA.ID}})
	env.addRule(domain.Rule{ID: "r_01", Position: 1, Enabled: true, MatchFromAddresses: []string{"Newsletter@Example.ORG"}, Action: "mute"})

	now := env.clock.Now()
	preview := func(req PreviewRequest) *PreviewResult {
		t.Helper()
		req.MailboxID = mb.ID
		if req.Now.IsZero() {
			req.Now = now
		}
		if req.ReceivedAt.IsZero() {
			req.ReceivedAt = now
		}
		if !req.Unread {
			req.Unread = true
		}
		res, err := env.engine.Preview(context.Background(), req)
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		return res
	}

	t.Run("first matching rule mutes and stops before invoice rule", func(t *testing.T) {
		res := preview(PreviewRequest{FromAddress: "Newsletter Team <newsletter@example.org>", Subject: "Your Invoice is ready"})
		if res.Decision != DecisionMuted || res.RuleID != "r_01" {
			t.Fatalf("got decision=%q rule=%q, want muted/r_01", res.Decision, res.RuleID)
		}
		if len(res.Destinations) != 0 {
			t.Fatalf("muted preview produced destinations: %+v", res.Destinations)
		}
	})

	t.Run("exact sender domain does not match subdomain and falls back", func(t *testing.T) {
		res := preview(PreviewRequest{FromAddress: "billing@sub.example.org", Subject: "INVOICE"})
		if res.Decision != DecisionFallback || res.RuleID != "" {
			t.Fatalf("got decision=%q rule=%q, want fallback with no rule", res.Decision, res.RuleID)
		}
		if len(res.Destinations) != 1 || res.Destinations[0].DestinationID != destFB.ID {
			t.Fatalf("unexpected fallback destinations: %+v", res.Destinations)
		}
	})

	t.Run("domain plus case-insensitive subject subset matches", func(t *testing.T) {
		res := preview(PreviewRequest{FromAddress: "Billing <billing@EXAMPLE.ORG>", Subject: "Your invoice is attached"})
		if res.Decision != DecisionNotified || res.RuleID != "r_02b" {
			t.Fatalf("got decision=%q rule=%q, want notified/r_02b", res.Decision, res.RuleID)
		}
		if len(res.Destinations) != 1 || res.Destinations[0].DestinationID != destA.ID {
			t.Fatalf("unexpected destinations: %+v", res.Destinations)
		}
		pd := res.Destinations[0]
		if !containsString(pd.AllowedFields, "mailbox_label") || !containsString(pd.AllowedFields, "from") || !containsString(pd.AllowedFields, "subject") {
			t.Fatalf("allowed fields = %v", pd.AllowedFields)
		}
		if pd.Payload["from"] != "Billing <billing@example.org>" {
			t.Fatalf("payload from = %v", pd.Payload["from"])
		}
		if pd.Payload["subject"] != "Your invoice is attached" {
			t.Fatalf("payload subject = %v", pd.Payload["subject"])
		}
	})

	t.Run("all populated fields must match with OR within a field", func(t *testing.T) {
		ok := preview(PreviewRequest{FromAddress: "ceo@example.org", ListID: "Some List <LIST.example.org>", Subject: "INVOICE"})
		if ok.Decision != DecisionNotified || ok.RuleID != "r_02a" {
			t.Fatalf("got decision=%q rule=%q, want notified/r_02a (tie broken by rule id)", ok.Decision, ok.RuleID)
		}
		// OR alternative inside MatchFromAddresses.
		orAlt := preview(PreviewRequest{FromAddress: "boss@example.org", ListID: "<list.example.org>", Subject: "hello"})
		if orAlt.RuleID != "r_02a" {
			t.Fatalf("OR alternative did not match: decision=%q rule=%q", orAlt.Decision, orAlt.RuleID)
		}
	})

	t.Run("list id must be exact parsed identifier and missing list never broadens", func(t *testing.T) {
		missing := preview(PreviewRequest{FromAddress: "boss@example.org", FromName: "list.example.org", Subject: "hello"})
		if missing.RuleID == "r_02a" {
			t.Fatalf("missing List-ID matched by sender")
		}
		displayPhrase := preview(PreviewRequest{FromAddress: "boss@example.org", ListID: "Some List", Subject: "hello"})
		if displayPhrase.RuleID == "r_02a" {
			t.Fatalf("display phrase List-ID was treated as an identifier")
		}
		wrongList := preview(PreviewRequest{FromAddress: "boss@example.org", ListID: "<other.example.org>", Subject: "hello"})
		if wrongList.RuleID == "r_02a" {
			t.Fatalf("wrong List-ID matched")
		}
		// rule r_02b still matches on domain alone? No: subject hello does not
		// contain invoice, so the fallback wins.
		if missing.Decision != DecisionFallback {
			t.Fatalf("missing list decision=%q, want fallback", missing.Decision)
		}
		if !missing.ListIDUnavailable {
			t.Fatal("preview did not flag unavailable List-ID metadata")
		}
		if orAltList := preview(PreviewRequest{FromAddress: "boss@example.org", ListID: "<list.example.org>", Subject: "hello"}); orAltList.ListIDUnavailable {
			t.Fatal("ListIDUnavailable set with parseable list id")
		}
	})

	t.Run("mailbox selector", func(t *testing.T) {
		inScope := preview(PreviewRequest{FromAddress: "special@example.org", Subject: "hi"})
		if inScope.Decision != DecisionFallback {
			t.Fatalf("mb1 should not match mb2-scoped rule: %+v", inScope)
		}
		req := PreviewRequest{MailboxID: "mb2", FromAddress: "special@example.org", Subject: "hi", Unread: true, Now: now, ReceivedAt: now}
		res, err := env.engine.Preview(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if res.Decision != DecisionNotified || res.RuleID != "r_04" {
			t.Fatalf("mb2 got decision=%q rule=%q", res.Decision, res.RuleID)
		}
	})

	t.Run("subject substring rule and disabled rule ignored", func(t *testing.T) {
		res := preview(PreviewRequest{FromAddress: "x@other.test", Subject: "SECURITY ALERT: disabled notice"})
		if res.Decision != DecisionNotified || res.RuleID != "r_06" {
			t.Fatalf("got decision=%q rule=%q, want notified/r_06", res.Decision, res.RuleID)
		}
		onlyDisabled := preview(PreviewRequest{FromAddress: "x@other.test", Subject: "disabled"})
		if onlyDisabled.RuleID == "r_05" {
			t.Fatalf("disabled rule matched")
		}
	})

	t.Run("display name never matches address or domain predicates", func(t *testing.T) {
		res := preview(PreviewRequest{FromAddress: "other@nowhere.test", FromName: "boss@example.org", Subject: "hello"})
		if res.RuleID != "" || res.Decision != DecisionFallback {
			t.Fatalf("display name caused a rule match: decision=%q rule=%q", res.Decision, res.RuleID)
		}
	})

	if len(env.jobs()) != 0 || env.store.calls["link.create"] != 0 {
		t.Fatalf("preview queued work")
	}
	if _, err := env.store.Arrivals().GetArrivalByProviderID(context.Background(), mb.ID, "any"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("preview wrote an arrival ledger row")
	}
}

func TestPreviewDecisionsAndNoFallthrough(t *testing.T) {
	env, mb := basePreviewEnv(t)
	mbID := mb.ID
	good := env.addDestination(&domain.Destination{ID: "good", Kind: KindWebhook, Enabled: true, Endpoint: "https://hook.example/good"})
	good2 := env.addDestination(&domain.Destination{ID: "good2", Kind: KindWebhook, Enabled: true, Endpoint: "https://hook.example/good2"})
	disabled := env.addDestination(&domain.Destination{ID: "disabled", Kind: KindWebhook, Enabled: false, Endpoint: "https://hook.example/disabled"})
	fallback := env.addDestination(&domain.Destination{ID: "fallback", Kind: KindWebhook, Enabled: true, Endpoint: "https://hook.example/fb"})
	_ = mbID
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{fallback.ID})
	env.addRule(domain.Rule{ID: "r1", Position: 1, Enabled: true, MatchSubject: []string{"route"}, Action: "notify", DestinationIDs: []string{"missing", disabled.ID, good.ID, good.ID, good2.ID}})
	env.addRule(domain.Rule{ID: "r2", Position: 2, Enabled: true, MatchSubject: []string{"route"}, Action: "notify", DestinationIDs: []string{good2.ID}})
	env.addRule(domain.Rule{ID: "r3", Position: 3, Enabled: true, MatchSubject: []string{"all-bad"}, Action: "notify", DestinationIDs: []string{"gone", disabled.ID}})
	env.addRule(domain.Rule{ID: "r4", Position: 4, Enabled: true, MatchSubject: []string{"mute"}, Action: "mute"})

	now := env.clock.Now()
	call := func(subject string) *PreviewResult {
		t.Helper()
		res, err := env.engine.Preview(context.Background(), PreviewRequest{MailboxID: mb.ID, FromAddress: "a@b.test", Subject: subject, ReceivedAt: now, Unread: true, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	res := call("route me")
	if res.Decision != DecisionNotified || res.RuleID != "r1" {
		t.Fatalf("decision=%q rule=%q", res.Decision, res.RuleID)
	}
	if len(res.Destinations) != 2 || res.Destinations[0].DestinationID != good.ID || res.Destinations[1].DestinationID != good2.ID {
		t.Fatalf("destinations=%+v", res.Destinations)
	}
	if len(res.Skipped) != 2 || res.Skipped[0].DestinationID != "missing" || res.Skipped[0].Reason != "missing" || res.Skipped[1].DestinationID != disabled.ID || res.Skipped[1].Reason != "disabled" {
		t.Fatalf("skipped=%+v", res.Skipped)
	}

	allBad := call("all-bad")
	if allBad.Decision != DecisionNoDestination || allBad.RuleID != "r3" || len(allBad.Destinations) != 0 {
		t.Fatalf("all-bad: decision=%q rule=%q dests=%+v", allBad.Decision, allBad.RuleID, allBad.Destinations)
	}
	if len(allBad.Skipped) != 2 {
		t.Fatalf("all-bad skipped=%+v", allBad.Skipped)
	}

	muted := call("mute me")
	if muted.Decision != DecisionMuted || muted.RuleID != "r4" || len(muted.Destinations) != 0 {
		t.Fatalf("mute: %+v", muted)
	}

	// Empty fallback list means silence.
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{})
	none := call("no rule matches")
	if none.Decision != DecisionNoDestination || len(none.Destinations) != 0 {
		t.Fatalf("empty fallback: %+v", none)
	}

	// All fallback destinations disabled/missing also yields no_destination.
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{"gone", disabled.ID})
	noneFB := call("no rule matches")
	if noneFB.Decision != DecisionNoDestination || len(noneFB.Destinations) != 0 || len(noneFB.Skipped) != 2 {
		t.Fatalf("disabled fallback: %+v", noneFB)
	}

	// Unread-only policy and old age and disabled switch are decided before routing.
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	read, err := env.engine.Preview(context.Background(), PreviewRequest{MailboxID: mb.ID, FromAddress: "a@b.test", Subject: "route", ReceivedAt: now, Unread: false, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if read.Decision != DecisionRead || len(read.Destinations) != 0 {
		t.Fatalf("read decision: %+v", read)
	}
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, false)
	// subject "route" will notify, but Make it old instead.
	old, err := env.engine.Preview(context.Background(), PreviewRequest{MailboxID: mb.ID, FromAddress: "a@b.test", Subject: "route", ReceivedAt: now.Add(-25 * time.Hour), Unread: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if old.Decision != DecisionOld {
		t.Fatalf("old decision: %+v", old)
	}
	env.settings.setGlobal(settings.KeyNotifyEnabled, false)
	disabledPreview, err := env.engine.Preview(context.Background(), PreviewRequest{MailboxID: mb.ID, FromAddress: "a@b.test", Subject: "route", ReceivedAt: now, Unread: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if disabledPreview.Decision != DecisionDisabled {
		t.Fatalf("disabled decision: %+v", disabledPreview)
	}
}

func TestPrivacyMatrixAndVerificationSuppression(t *testing.T) {
	levels := []string{PrivacyGeneric, PrivacyMailbox, PrivacySender, PrivacySubject}
	rank := map[string]int{PrivacyGeneric: 0, PrivacyMailbox: 1, PrivacySender: 2, PrivacySubject: 3}
	wantFields := map[string][]string{
		PrivacyGeneric: {},
		PrivacyMailbox: {"mailbox_label"},
		PrivacySender:  {"mailbox_label", "from"},
		PrivacySubject: {"mailbox_label", "from", "subject"},
	}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for _, disclosure := range levels {
		for _, destMax := range levels {
			t.Run(disclosure+"_"+destMax, func(t *testing.T) {
				env, mb := basePreviewEnv(t)
				env.settings.setGlobal(settings.KeyNotifyDisclosure, disclosure)
				dest := env.addDestination(&domain.Destination{ID: "d1", Kind: KindWebhook, Enabled: true, PrivacyMax: destMax, Endpoint: "https://hook.example/x"})
				env.addRule(domain.Rule{ID: "r", Position: 1, Enabled: true, Action: "notify", DestinationIDs: []string{dest.ID}})
				res, err := env.engine.Preview(context.Background(), PreviewRequest{
					MailboxID:   mb.ID,
					FromAddress: "Alice <alice@example.org>",
					FromName:    "Alice",
					Subject:     "Quarterly report",
					ReceivedAt:  now,
					Unread:      true,
					Now:         now,
				})
				if err != nil {
					t.Fatal(err)
				}
				if res.Decision != DecisionNotified || len(res.Destinations) != 1 {
					t.Fatalf("unexpected preview: %+v", res)
				}
				pd := res.Destinations[0]
				eff := disclosure
				if rank[destMax] < rank[eff] {
					eff = destMax
				}
				if pd.PrivacyLevel != eff {
					t.Fatalf("privacy level=%q want %q", pd.PrivacyLevel, eff)
				}
				want := wantFields[eff]
				if len(pd.AllowedFields) != len(want) {
					t.Fatalf("allowed=%v want %v", pd.AllowedFields, want)
				}
				for i := range want {
					if pd.AllowedFields[i] != want[i] {
						t.Fatalf("allowed=%v want %v", pd.AllowedFields, want)
					}
				}
				allowedSet := map[string]bool{}
				for _, f := range want {
					allowedSet[f] = true
				}
				for _, key := range []string{"mailbox_label", "from", "subject"} {
					_, present := pd.Payload[key]
					if present != allowedSet[key] {
						t.Fatalf("payload key %q present=%v allowed=%v payload=%v", key, present, allowedSet[key], pd.Payload)
					}
				}
				for _, forbidden := range []string{"body", "body_html", "attachments", "token", "secret", "authorization", "url"} {
					if _, ok := pd.Payload[forbidden]; ok {
						t.Fatalf("payload leaked key %q", forbidden)
					}
				}
			})
		}
	}

	t.Run("verification-like subject suppressed before preview and queue", func(t *testing.T) {
		env, mb := basePreviewEnv(t)
		dest := env.addDestination(&domain.Destination{ID: "d1", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: "https://hook.example/x"})
		env.addRule(domain.Rule{ID: "r", Position: 1, Enabled: true, Action: "notify", DestinationIDs: []string{dest.ID}})
		now := env.clock.Now()
		res, err := env.engine.Preview(context.Background(), PreviewRequest{MailboxID: mb.ID, FromAddress: "a@b.test", Subject: "Your verification code is 123456", ReceivedAt: now, Unread: true, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		if !res.SubjectSuppressed {
			t.Fatal("expected subject suppressed marker")
		}
		if len(res.Destinations) != 1 || containsString(res.Destinations[0].AllowedFields, "subject") {
			t.Fatalf("subject remained allowed: %+v", res.Destinations)
		}
		if _, ok := res.Destinations[0].Payload["subject"]; ok {
			t.Fatal("subject leaked into preview payload")
		}
		msg := env.message("p1", "a@b.test", "Your verification code is 123456", now)
		env.process(mb, msg, ArrivalOptions{Now: now})
		jobs := env.jobs()
		if len(jobs) != 1 {
			t.Fatalf("jobs=%d", len(jobs))
		}
		if containsString(jobs[0].AllowedFields, "subject") {
			t.Fatalf("job allowed subject: %v", jobs[0].AllowedFields)
		}
		if strings.Contains(string(jobs[0].Payload), "verification") || strings.Contains(string(jobs[0].Payload), "123456") {
			t.Fatalf("job payload leaked suppressed subject: %s", jobs[0].Payload)
		}
	})

	t.Run("control characters stripped from header-derived values", func(t *testing.T) {
		env, mb := basePreviewEnv(t)
		mb.Name = "Work\r\nInbox\x00Team"
		dest := env.addDestination(&domain.Destination{ID: "d1", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: "https://hook.example/x"})
		env.addRule(domain.Rule{ID: "r", Position: 1, Enabled: true, Action: "notify", DestinationIDs: []string{dest.ID}})
		now := env.clock.Now()
		msg := env.message("p1", "alice@example.org", "Quarterly\r\nReport\x1b[31m", now)
		msg.FromName = "Alice\r\nEvil"
		res, err := env.engine.Preview(context.Background(), PreviewRequest{MailboxID: mb.ID, FromAddress: msg.FromAddress, FromName: msg.FromName, Subject: msg.Subject, ReceivedAt: now, Unread: true, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		pd := res.Destinations[0]
		for _, key := range []string{"mailbox_label", "from", "subject"} {
			v, _ := pd.Payload[key].(string)
			if strings.ContainsAny(v, "\r\n\x00\x1b") {
				t.Fatalf("field %q retained control chars: %q", key, v)
			}
		}
		if pd.Payload["mailbox_label"] != "Work Inbox Team" {
			t.Fatalf("mailbox_label=%q", pd.Payload["mailbox_label"])
		}
		if pd.Payload["from"] != "Alice Evil <alice@example.org>" {
			t.Fatalf("from=%q", pd.Payload["from"])
		}
		if pd.Payload["subject"] != "Quarterly Report [31m" {
			t.Fatalf("subject=%q", pd.Payload["subject"])
		}
	})
}

func TestValidationHelpers(t *testing.T) {
	if got := DestinationNotices(KindNtfy); len(got) != 1 || got[0] != NoticeNtfyTopicNotAccessControl {
		t.Fatalf("ntfy notices=%v", got)
	}
	if got := DestinationNotices(KindWebhook); len(got) != 0 {
		t.Fatalf("webhook notices=%v", got)
	}
	if err := ValidateTitleFormat(""); err != nil {
		t.Fatalf("empty title format rejected: %v", err)
	}
	if err := ValidateTitleFormat("{mailbox_label}: {from}"); err != nil {
		t.Fatalf("valid title format rejected: %v", err)
	}
	for _, bad := range []string{"{unknown}", "open {", "stray }", "bad\nnewline", strings.Repeat("a", 201), "{}"} {
		if err := ValidateTitleFormat(bad); err == nil {
			t.Fatalf("title format %q accepted", bad)
		}
	}
	if err := ValidateRuleConfig(&domain.Rule{Action: "notify", DestinationIDs: []string{"d1"}, MatchFromDomains: []string{"example.org"}, MatchListIDs: []string{"<list.example.org>"}}); err != nil {
		t.Fatalf("valid rule rejected: %v", err)
	}
	badRules := []*domain.Rule{
		{Action: "other", DestinationIDs: []string{"d"}},
		{Action: "notify"},
		{Action: "notify", DestinationIDs: []string{"d"}, MatchFromAddresses: []string{"Name <a@b.test>"}},
		{Action: "notify", DestinationIDs: []string{"d"}, MatchFromDomains: []string{"com"}},
		{Action: "notify", DestinationIDs: []string{"d"}, MatchListIDs: []string{"Just A Display Name"}},
		{Action: "notify", DestinationIDs: []string{"d"}, MatchSubject: []string{"   "}},
	}
	for i, r := range badRules {
		if err := ValidateRuleConfig(r); err == nil {
			t.Fatalf("bad rule %d accepted", i)
		}
	}

	valid := []*domain.Destination{
		{Kind: KindWebhook, Endpoint: "https://hook.example/path?x=1", PrivacyMax: PrivacySubject},
		{Kind: KindNtfy, Endpoint: "https://ntfy.example", Topic: "mail_alert-1", Priority: 5, TitleFormat: "{mailbox_label}", PrivacyMax: PrivacyMailbox},
	}
	for i, d := range valid {
		if err := ValidateDestinationConfig(d); err != nil {
			t.Fatalf("valid destination %d rejected: %v", i, err)
		}
	}
	bad := []*domain.Destination{
		{Kind: "smtp", Endpoint: "https://x.test"},
		{Kind: KindWebhook, Endpoint: "http://x.test"},
		{Kind: KindWebhook, Endpoint: "https://user@x.test"},
		{Kind: KindWebhook, Endpoint: "https://x.test/#frag"},
		{Kind: KindNtfy, Endpoint: "https://ntfy.example", Topic: "has space"},
		{Kind: KindNtfy, Endpoint: "https://ntfy.example", Topic: "slash/topic"},
		{Kind: KindNtfy, Endpoint: "https://ntfy.example", Topic: strings.Repeat("a", 65)},
		{Kind: KindNtfy, Endpoint: "https://ntfy.example", Topic: "ok", Priority: 6},
		{Kind: KindNtfy, Endpoint: "https://ntfy.example?x=1", Topic: "ok"},
		{Kind: KindWebhook, Endpoint: "https://x.test", PrivacyMax: "everything"},
		{Kind: KindNtfy, Endpoint: "https://ntfy.example", Topic: "ok", TitleFormat: "{body}"},
	}
	for i, d := range bad {
		if err := ValidateDestinationConfig(d); err == nil {
			t.Fatalf("bad destination %d accepted", i)
		}
	}

	// The engine delegates policy checks to the injected validator.
	env := newTestEnv(t, nil)
	d := &domain.Destination{Kind: KindNtfy, Endpoint: "http://127.0.0.1:8080", Topic: "ok", PrivacyMax: PrivacyGeneric}
	env.engine.validateEndpoint = func(ctx context.Context, service, endpoint string) error {
		if service != KindNtfy {
			t.Fatalf("service=%q", service)
		}
		return errors.New("blocked")
	}
	if err := env.engine.ValidateDestination(context.Background(), d); err == nil {
		t.Fatal("blocked endpoint accepted")
	}
	env.engine.validateEndpoint = func(ctx context.Context, service, endpoint string) error { return nil }
	if err := env.engine.ValidateDestination(context.Background(), d); err != nil {
		t.Fatalf("allowlisted http endpoint rejected: %v", err)
	}
}

func TestTestDestinationSynthetic(t *testing.T) {
	fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
		return 200, map[string]string{}, `{"ok":true}`
	})
	timeouts := []time.Duration{}
	services := []string{}
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client {
		services = append(services, service)
		timeouts = append(timeouts, timeout)
		return fx.server.Client()
	})
	env.settings.setGlobal(settings.KeyRequestTimeout, 7)
	env.paused = true // explicit tests must work while paused
	mb := env.addMailbox("mb")
	_ = mb
	dest := env.addDestination(&domain.Destination{ID: "hook", Kind: KindWebhook, Enabled: false, Endpoint: fx.server.URL + "/hook", PrivacyMax: PrivacyGeneric})
	env.addSecret(dest, domain.DestinationSecret{Token: "whsec_test"})

	res, err := env.engine.TestDestination(context.Background(), dest.ID)
	if err != nil {
		t.Fatalf("TestDestination: %v", err)
	}
	if !res.OK || res.HTTPStatus != 200 || res.EventID == "" || res.Error != "" {
		t.Fatalf("result=%+v", res)
	}
	reqs := fx.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests=%d", len(reqs))
	}
	req := reqs[0]
	if req.Method != http.MethodPost || req.Path != "/hook" {
		t.Fatalf("request=%s %s", req.Method, req.Path)
	}
	if req.Header.Get("Authorization") != "Bearer whsec_test" || req.Header.Get("X-Event-ID") != res.EventID {
		t.Fatalf("headers=%v", req.Header)
	}
	body := decodeJSONBody(t, req.Body)
	if body["version"] != "1" || body["event_id"] != res.EventID || body["type"] != "test" {
		t.Fatalf("body=%v", body)
	}
	if _, ok := body["url"]; ok {
		t.Fatalf("test payload contained a link: %v", body)
	}
	for _, k := range []string{"mailbox_label", "from", "subject"} {
		if _, ok := body[k]; ok {
			t.Fatalf("test payload contained %q", k)
		}
	}
	if _, ok := body["received_at"].(string); !ok {
		t.Fatalf("missing received_at: %v", body)
	}
	if len(services) != 1 || services[0] != KindWebhook || len(timeouts) != 1 || timeouts[0] != 7*time.Second {
		t.Fatalf("client calls services=%v timeouts=%v", services, timeouts)
	}
	if len(env.jobs()) != 0 || len(env.store.links) != 0 || env.store.calls["link.create"] != 0 {
		t.Fatalf("TestDestination wrote jobs/links")
	}
	if _, err := env.store.Arrivals().GetArrivalByProviderID(context.Background(), "mb", "x"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatal("TestDestination wrote arrival ledger")
	}

	// ntfy synthetic test.
	ntfy := env.addDestination(&domain.Destination{ID: "phone", Kind: KindNtfy, Enabled: true, Endpoint: fx.server.URL, Topic: "alerts", Priority: 4, ClickLink: true, PrivacyMax: PrivacyGeneric})
	env.addSecret(ntfy, domain.DestinationSecret{Token: "tk_abc"})
	res2, err := env.engine.TestDestination(context.Background(), ntfy.ID)
	if err != nil || !res2.OK {
		t.Fatalf("ntfy test result=%+v err=%v", res2, err)
	}
	reqs = fx.Requests()
	nreq := reqs[len(reqs)-1]
	if nreq.Path != "/alerts" || nreq.Header.Get("Title") != "Test notification" || nreq.Header.Get("Priority") != "4" {
		t.Fatalf("ntfy request path=%q headers=%v", nreq.Path, nreq.Header)
	}
	if nreq.Header.Get("Authorization") != "Bearer tk_abc" || nreq.Header.Get("Click") != "" {
		t.Fatalf("ntfy headers=%v", nreq.Header)
	}
	if string(nreq.Body) != "This is a test notification." {
		t.Fatalf("ntfy body=%q", nreq.Body)
	}
	if len(env.store.links) != 0 {
		t.Fatal("test created a notification link")
	}

	// Missing destination.
	if _, err := env.engine.TestDestination(context.Background(), "nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing destination err=%v", err)
	}

	// Secret decryption failure becomes a sanitized result, no request.
	before := fx.Count()
	broken := env.addDestination(&domain.Destination{ID: "broken", Kind: KindWebhook, Enabled: true, Endpoint: fx.server.URL + "/hook"})
	broken.SecretCiphertext = "missing-cipher"
	env.store.destinations[broken.ID] = cloneDest(broken)
	r3, err := env.engine.TestDestination(context.Background(), broken.ID)
	if err != nil || r3.OK || r3.Error != "secret_unavailable" || fx.Count() != before {
		t.Fatalf("broken secret result=%+v err=%v requests=%d", r3, err, fx.Count()-before)
	}

	// HTTP failure is reported without an error and without leaking the body.
	failFx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
		return 500, map[string]string{}, "sensitive upstream failure"
	})
	env.client = func(service string, timeout time.Duration) *http.Client { return failFx.server.Client() }
	destFail := env.addDestination(&domain.Destination{ID: "fail", Kind: KindWebhook, Enabled: true, Endpoint: failFx.server.URL + "/hook"})
	r4, err := env.engine.TestDestination(context.Background(), destFail.ID)
	if err != nil || r4.OK || r4.HTTPStatus != 500 || r4.Error != "http_status_500" {
		t.Fatalf("failure result=%+v err=%v", r4, err)
	}
	if strings.Contains(r4.Error, "sensitive") {
		t.Fatalf("error leaked response body: %q", r4.Error)
	}

	// Invalid destination returns a validation error and sends nothing.
	invalid := &domain.Destination{ID: "bad", Kind: KindNtfy, Enabled: true, Endpoint: "https://ntfy.example", Topic: "has space"}
	env.store.destinations[invalid.ID] = cloneDest(invalid)
	failCount := failFx.Count()
	if _, err := env.engine.TestDestination(context.Background(), invalid.ID); err == nil {
		t.Fatal("invalid destination accepted")
	}
	if failFx.Count() != failCount {
		t.Fatal("invalid destination sent a request")
	}
}

type failingSettings struct{}

func (failingSettings) Int(ctx context.Context, mailboxID, key string) (int, error) {
	return 0, errors.New("settings db must not be queried inside a transaction")
}
func (failingSettings) Bool(ctx context.Context, mailboxID, key string) (bool, error) {
	return false, errors.New("settings db must not be queried inside a transaction")
}
func (failingSettings) String(ctx context.Context, mailboxID, key string) (string, error) {
	return "", errors.New("settings db must not be queried inside a transaction")
}
func (failingSettings) Strings(ctx context.Context, mailboxID, key string) ([]string, error) {
	return nil, errors.New("settings db must not be queried inside a transaction")
}

func TestProcessArrivalUsesSettingsSnapshotWithoutSettingsReads(t *testing.T) {
	env, mb := basePreviewEnv(t)
	dest := env.addDestination(&domain.Destination{ID: "snap", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: "https://hook.example/snap"})
	now := env.clock.Now()
	snap := &ArrivalSettings{
		Enabled:                true,
		UnreadOnly:             true,
		Disclosure:             PrivacySubject,
		CatchUpHours:           24,
		FallbackDestinationIDs: []string{dest.ID},
		RetryBudget:            1,
	}
	env.engine.settings = failingSettings{}
	rec, err := env.engine.ProcessArrival(context.Background(), env.store, mb, env.message("snap1", "alice@example.org", "Snapshot path", now), ArrivalOptions{Now: now, Settings: snap})
	if err != nil {
		t.Fatalf("ProcessArrival with snapshot queried settings: %v", err)
	}
	if rec.Decision != DecisionFallback || len(rec.NotificationJobIDs) != 1 {
		t.Fatalf("ledger=%+v", rec)
	}
	jobs := env.jobs()
	if len(jobs) != 1 || jobs[0].MaxAttempts != 2 {
		t.Fatalf("jobs=%+v", jobs)
	}
}
