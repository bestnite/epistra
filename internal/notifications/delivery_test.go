package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

func webhookPreviewEnv(t *testing.T, fx *httpFixture, privacy string) (*testEnv, *domain.Mailbox, *domain.Destination) {
	t.Helper()
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client {
		return fx.server.Client()
	})
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	env.settings.setGlobal(settings.KeyNotifyCatchUp, 24)
	mb := env.addMailbox("mb")
	dest := env.addDestination(&domain.Destination{ID: "hook", Kind: KindWebhook, Enabled: true, PrivacyMax: privacy, Endpoint: fx.server.URL + "/hook"})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})
	return env, mb, dest
}

func TestProcessArrivalLedgerDecisionsAndDedupe(t *testing.T) {
	fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
		return 200, nil, "{}"
	})
	env, mb, _ := webhookPreviewEnv(t, fx, PrivacySubject)
	now := env.clock.Now()
	ctx := context.Background()

	// Notifications disabled.
	env.settings.setGlobal(settings.KeyNotifyEnabled, false)
	env.process(mb, env.message("p1", "a@b.test", "hello", now), ArrivalOptions{Now: now})
	rec := env.arrival(mb.ID, "p1")
	if rec.Kind != "arrival" || rec.Decision != DecisionDisabled || len(rec.NotificationJobIDs) != 0 {
		t.Fatalf("disabled ledger=%+v", rec)
	}
	if len(env.jobs()) != 0 {
		t.Fatalf("disabled arrival created jobs")
	}

	// Unread-only policy.
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{})
	readMsg := env.message("p2", "a@b.test", "hello", now)
	readMsg.Unread = false
	env.process(mb, readMsg, ArrivalOptions{Now: now})
	if r := env.arrival(mb.ID, "p2"); r.Decision != DecisionRead || r.Kind != "arrival" {
		t.Fatalf("read ledger=%+v", r)
	}

	// No destination fallback = silence.
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, false)
	env.process(mb, env.message("p3", "a@b.test", "hello", now), ArrivalOptions{Now: now})
	if r := env.arrival(mb.ID, "p3"); r.Decision != DecisionNoDestination {
		t.Fatalf("no destination ledger=%+v", r)
	}

	// Configure a fallback destination.
	dest := env.addDestination(&domain.Destination{ID: "fb", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: fx.server.URL + "/fb"})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})

	// Catch-up age cutoff.
	env.process(mb, env.message("p4", "a@b.test", "old mail", now.Add(-25*time.Hour)), ArrivalOptions{Now: now})
	if r := env.arrival(mb.ID, "p4"); r.Kind != "old" || r.Decision != DecisionOld || len(r.NotificationJobIDs) != 0 {
		t.Fatalf("catch-up old ledger=%+v", r)
	}
	env.process(mb, env.message("p5", "a@b.test", "recent mail", now.Add(-23*time.Hour)), ArrivalOptions{Now: now})
	r5 := env.arrival(mb.ID, "p5")
	if r5.Decision != DecisionFallback || len(r5.NotificationJobIDs) != 1 || len(r5.DestinationIDs) != 1 {
		t.Fatalf("recent fallback ledger=%+v", r5)
	}
	zeroTime := env.message("p6", "a@b.test", "no receipt time", time.Time{})
	env.process(mb, zeroTime, ArrivalOptions{Now: now})
	if r := env.arrival(mb.ID, "p6"); r.Decision != DecisionOld {
		t.Fatalf("zero received time ledger=%+v", r)
	}

	// Baseline is silent and dedupes later replay of the same provider id.
	env.process(mb, env.message("p7", "a@b.test", "unread recent", now), ArrivalOptions{Kind: "baseline", Now: now})
	r7 := env.arrival(mb.ID, "p7")
	if r7.Kind != "baseline" || r7.Decision != DecisionBaseline || len(r7.NotificationJobIDs) != 0 {
		t.Fatalf("baseline ledger=%+v", r7)
	}
	jobsBefore := len(env.jobs())
	dup := env.process(mb, env.message("p7", "a@b.test", "unread recent", now), ArrivalOptions{Now: now})
	if dup.ID != r7.ID || len(env.jobs()) != jobsBefore {
		t.Fatalf("baseline replay produced new record/jobs: dup=%+v jobs=%d", dup, len(env.jobs())-jobsBefore)
	}

	// A message already present in the cache is still eligible because
	// eligibility depends on the ledger, not the cache.
	preCached := &domain.MessageMeta{ID: domain.MessageID(mb.ID, "p8"), MailboxID: mb.ID, ProviderID: "p8", Subject: "cached first", FromAddress: "a@b.test", ReceivedAt: now, Unread: true}
	if err := env.store.Messages().UpsertMessage(ctx, preCached); err != nil {
		t.Fatal(err)
	}
	env.process(mb, env.message("p8", "a@b.test", "cached first", now), ArrivalOptions{Now: now})
	if r := env.arrival(mb.ID, "p8"); r.Decision != DecisionFallback || len(r.NotificationJobIDs) != 1 {
		t.Fatalf("cached-first arrival ledger=%+v", r)
	}

	// Reason-excluded candidates are recorded silently as old.
	env.process(mb, env.message("p9", "a@b.test", "flag sync", now), ArrivalOptions{Reason: "flags_only", Now: now})
	if r := env.arrival(mb.ID, "p9"); r.Kind != "old" || r.Decision != DecisionOld || len(r.NotificationJobIDs) != 0 {
		t.Fatalf("flag-only ledger=%+v", r)
	}

	// Received before the previous boundary minus overlap is old mail moved back.
	env.process(mb, env.message("p10", "a@b.test", "moved back", now.Add(-20*time.Minute)), ArrivalOptions{Now: now, Since: now.Add(-10 * time.Minute), Overlap: 5 * time.Minute})
	if r := env.arrival(mb.ID, "p10"); r.Kind != "old" || r.Decision != DecisionOld {
		t.Fatalf("stale moved-back ledger=%+v", r)
	}
	env.process(mb, env.message("p11", "a@b.test", "fresh after boundary", now.Add(-14*time.Minute)), ArrivalOptions{Now: now, Since: now.Add(-10 * time.Minute), Overlap: 5 * time.Minute})
	if r := env.arrival(mb.ID, "p11"); r.Decision != DecisionFallback || len(r.NotificationJobIDs) != 1 {
		t.Fatalf("fresh boundary ledger=%+v", r)
	}

	// Replay of the same provider id returns the existing ledger row and creates
	// no duplicates even if settings have since changed (the ledger short-circuits
	// before routing is evaluated).
	jobsBefore = len(env.jobs())
	env.settings.setGlobal(settings.KeyNotifyEnabled, false)
	replay := env.process(mb, env.message("p11", "a@b.test", "fresh after boundary", now.Add(-14*time.Minute)), ArrivalOptions{Now: now, Since: now.Add(-10 * time.Minute), Overlap: 5 * time.Minute})
	if replay.ID != env.arrival(mb.ID, "p11").ID || replay.Decision != DecisionFallback || len(env.jobs()) != jobsBefore {
		t.Fatalf("replay duplicated or re-evaluated ledger/jobs: %+v", replay)
	}
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)

	env.process(mb, env.message("p12", "a@b.test", "old kind", now), ArrivalOptions{Kind: "old", Now: now})
	if r := env.arrival(mb.ID, "p12"); r.Kind != "old" || r.Decision != DecisionOld || len(r.NotificationJobIDs) != 0 {
		t.Fatalf("explicit old ledger=%+v", r)
	}
	env.process(mb, env.message("p13", "a@b.test", "rebuild kind", now), ArrivalOptions{Kind: "rebuild", Now: now})
	if r := env.arrival(mb.ID, "p13"); r.Kind != "rebuild" || r.Decision != DecisionRebuild || len(r.NotificationJobIDs) != 0 {
		t.Fatalf("rebuild ledger=%+v", r)
	}

	// Rule-muted arrivals are ledgered without jobs.
	mutedRule := env.addRule(domain.Rule{ID: "mute-news", Position: 1, Enabled: true, MatchSubject: []string{"secret"}, Action: "mute"})
	env.process(mb, env.message("p14", "a@b.test", "SECRET stuff", now), ArrivalOptions{Now: now})
	if r := env.arrival(mb.ID, "p14"); r.Decision != DecisionMuted || r.RuleID != mutedRule.ID || len(r.NotificationJobIDs) != 0 {
		t.Fatalf("muted ledger=%+v", r)
	}

	// Identity and event id are deterministic and the event id is opaque.
	jobs := env.jobs()
	if len(jobs) == 0 {
		t.Fatal("expected jobs")
	}
	for _, job := range jobs {
		if job.MessageID == "" || !strings.HasPrefix(job.MessageID, "m_") {
			t.Fatalf("unexpected message id %q", job.MessageID)
		}
	}
	r11 := env.arrival(mb.ID, "p11")
	wantEvent := EventID(mb.ID, "p11")
	wantMessage := domain.MessageID(mb.ID, "p11")
	if r11.MessageID != wantMessage {
		t.Fatalf("ledger message id=%q want %q", r11.MessageID, wantMessage)
	}
	for _, id := range r11.NotificationJobIDs {
		j, err := env.store.Jobs().GetJob(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if j.EventID != wantEvent || j.MessageID != wantMessage {
			t.Fatalf("job identity event=%q message=%q", j.EventID, j.MessageID)
		}
		if j.MaxAttempts != 4 {
			t.Fatalf("max attempts=%d want 4", j.MaxAttempts)
		}
		if !strings.HasPrefix(j.EventID, "evt_") || strings.Contains(j.EventID, "p11") {
			t.Fatalf("event id not opaque: %q", j.EventID)
		}
	}

	if _, err := env.engine.ProcessArrival(ctx, env.store, mb, &domain.MessageMeta{Subject: "x"}, ArrivalOptions{Now: now}); !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("missing provider id err=%v", err)
	}
}

func TestProcessArrivalRoutingNoFallthrough(t *testing.T) {
	fx := newHTTPFixture(t, nil)
	env, mb, _ := webhookPreviewEnv(t, fx, PrivacySubject)
	now := env.clock.Now()
	good := env.addDestination(&domain.Destination{ID: "good", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: fx.server.URL + "/good"})
	good2 := env.addDestination(&domain.Destination{ID: "good2", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: fx.server.URL + "/good2"})
	fallback := env.addDestination(&domain.Destination{ID: "fb", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: fx.server.URL + "/fb"})
	disabled := env.addDestination(&domain.Destination{ID: "disabled", Kind: KindWebhook, Enabled: false, PrivacyMax: PrivacySubject, Endpoint: fx.server.URL + "/disabled"})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{fallback.ID, good2.ID})
	env.addRule(domain.Rule{ID: "r1", Position: 1, Enabled: true, MatchSubject: []string{"route"}, Action: "notify", Targets: domain.RuleTargetsFromIDs([]string{"missing", disabled.ID, good.ID})})
	env.addRule(domain.Rule{ID: "r2", Position: 2, Enabled: true, MatchSubject: []string{"route"}, Action: "notify", Targets: domain.RuleTargetsFromIDs([]string{good2.ID})})
	env.addRule(domain.Rule{ID: "r3", Position: 3, Enabled: true, MatchSubject: []string{"nobody"}, Action: "notify", Targets: domain.RuleTargetsFromIDs([]string{"gone", disabled.ID})})

	env.process(mb, env.message("r1", "a@b.test", "please route this", now), ArrivalOptions{Now: now})
	rec := env.arrival(mb.ID, "r1")
	if rec.Decision != DecisionNotified || rec.RuleID != "r1" {
		t.Fatalf("ledger=%+v", rec)
	}
	if len(rec.NotificationJobIDs) != 1 || len(rec.DestinationIDs) != 1 || rec.DestinationIDs[0] != good.ID {
		t.Fatalf("routing leaked to other rule/fallback: %+v", rec)
	}
	jobs := env.jobs()
	if len(jobs) != 1 || jobs[0].DestinationID != good.ID {
		t.Fatalf("jobs=%+v", jobs)
	}

	env.process(mb, env.message("r3", "a@b.test", "nobody home", now), ArrivalOptions{Now: now})
	rec3 := env.arrival(mb.ID, "r3")
	if rec3.Decision != DecisionNoDestination || rec3.RuleID != "r3" || len(rec3.NotificationJobIDs) != 0 {
		t.Fatalf("all-disabled rule fell through: %+v", rec3)
	}
	if len(env.jobs()) != 1 {
		t.Fatalf("all-disabled rule created jobs: %d", len(env.jobs()))
	}

	env.process(mb, env.message("r4", "a@b.test", "unmatched", now), ArrivalOptions{Now: now})
	rec4 := env.arrival(mb.ID, "r4")
	if rec4.Decision != DecisionFallback || len(rec4.NotificationJobIDs) != 2 {
		t.Fatalf("fallback ledger=%+v", rec4)
	}
}

func TestWebhookDeliverySchemaLinkAndStableEventID(t *testing.T) {
	fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
		return 200, nil, `{"id":"ok"}`
	})
	env, mb, dest := webhookPreviewEnv(t, fx, PrivacySubject)
	now := env.clock.Now()
	env.addSecret(dest, domain.DestinationSecret{Token: "whsec_abc"})
	msg := env.message("g1", "alice@example.org", "Quarterly \"report\"\nReady", now)
	msg.FromName = "Alice"
	env.process(mb, msg, ArrivalOptions{Now: now})

	jobs := env.jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs=%d", len(jobs))
	}
	job := jobs[0]
	if job.Status != "pending" || job.Attempts != 0 || job.PrivacyLevel != PrivacySubject || !containsString(job.AllowedFields, "subject") {
		t.Fatalf("frozen job=%+v", job)
	}
	if job.EndpointHash != Fingerprint(dest) {
		t.Fatalf("endpoint hash mismatch")
	}
	if !strings.Contains(string(job.Payload), "alice@example.org") || strings.Contains(string(job.Payload), "\nReady") {
		t.Fatalf("frozen payload unexpected: %s", job.Payload)
	}

	report, err := env.engine.DeliverDue(context.Background())
	if err != nil {
		t.Fatalf("DeliverDue: %v", err)
	}
	if report.Checked != 1 || report.Sent != 1 || len(report.Results) != 1 || report.Results[0].Status != "sent" {
		t.Fatalf("report=%+v", report)
	}
	reqs := fx.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests=%d", len(reqs))
	}
	req := reqs[0]
	if req.Method != http.MethodPost || req.Path != "/hook" || req.Query != "" {
		t.Fatalf("request %s %s?%s", req.Method, req.Path, req.Query)
	}
	if req.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("content-type=%q", req.Header.Get("Content-Type"))
	}
	if req.Header.Get("X-Event-ID") != job.EventID || req.Header.Get("Authorization") != "Bearer whsec_abc" {
		t.Fatalf("headers=%v", req.Header)
	}
	body := decodeJSONBody(t, req.Body)
	if len(body) != 8 {
		t.Fatalf("unexpected key count/set: %v", body)
	}
	if body["version"] != "1" || body["event_id"] != job.EventID || body["type"] != "new_mail" {
		t.Fatalf("envelope=%v", body)
	}
	if body["received_at"] != now.UTC().Format(time.RFC3339) {
		t.Fatalf("received_at=%v want %v", body["received_at"], now.UTC().Format(time.RFC3339))
	}
	if body["mailbox_label"] != "Personal" {
		t.Fatalf("mailbox_label=%v", body["mailbox_label"])
	}
	if body["from"] != "Alice <alice@example.org>" {
		t.Fatalf("from=%v", body["from"])
	}
	if body["subject"] != "Quarterly \"report\" Ready" {
		t.Fatalf("subject=%v", body["subject"])
	}
	urlStr, _ := body["url"].(string)
	const prefix = "https://mail.example.test/open/"
	if !strings.HasPrefix(urlStr, prefix) {
		t.Fatalf("url=%q", urlStr)
	}
	token := strings.TrimPrefix(urlStr, prefix)
	if len(token) < 16 || strings.Contains(token, job.EventID) || strings.Contains(token, job.MessageID) {
		t.Fatalf("token not opaque: %q", token)
	}
	if len(env.store.links) != 1 {
		t.Fatalf("links=%d", len(env.store.links))
	}
	link, ok := env.store.links[HashLinkToken(token)]
	if !ok {
		t.Fatalf("link hash missing; keys=%v", keysOfLinks(env.store.links))
	}
	if link.TokenHash == token || link.MailboxID != mb.ID || link.MessageID != job.MessageID || link.ProviderID != "g1" {
		t.Fatalf("link=%+v", link)
	}
	if !link.CreatedAt.Equal(now) || !link.ExpiresAt.Equal(now.Add(30*24*time.Hour)) {
		t.Fatalf("link times created=%v expires=%v", link.CreatedAt, link.ExpiresAt)
	}
	stored, _ := env.store.Jobs().GetJob(context.Background(), job.ID)
	if stored.Status != "sent" || stored.Attempts != 1 || stored.LastHTTPStatus != 200 || stored.LastError != "" || !stored.NextAttemptAt.IsZero() || !stored.FinishedAt.Equal(now) {
		t.Fatalf("delivered job=%+v", stored)
	}
	again, err := env.engine.DeliverDue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if again.Checked != 0 || fx.Count() != 1 {
		t.Fatalf("sent job was retried: report=%+v count=%d", again, fx.Count())
	}

	t.Run("custom secret header", func(t *testing.T) {
		fx2 := newHTTPFixture(t, nil)
		env2, mb2, dest2 := webhookPreviewEnv(t, fx2, PrivacyGeneric)
		env2.addSecret(dest2, domain.DestinationSecret{Token: "key123", Header: "X-API-Key"})
		env2.process(mb2, env2.message("g2", "a@b.test", "hi", env2.clock.Now()), ArrivalOptions{Now: env2.clock.Now()})
		if _, err := env2.engine.DeliverDue(context.Background()); err != nil {
			t.Fatal(err)
		}
		req := fx2.Requests()[0]
		if req.Header.Get("X-API-Key") != "key123" || req.Header.Get("Authorization") != "" {
			t.Fatalf("custom header=%v", req.Header)
		}
		body := decodeJSONBody(t, req.Body)
		if len(body) != 5 {
			t.Fatalf("generic payload should only have envelope and url keys: %v", body)
		}
		for _, k := range []string{"mailbox_label", "from", "subject"} {
			if _, ok := body[k]; ok {
				t.Fatalf("generic payload leaked %q: %v", k, body)
			}
		}
	})

	t.Run("no public base URL omits link", func(t *testing.T) {
		fx3 := newHTTPFixture(t, nil)
		env3, mb3, _ := webhookPreviewEnv(t, fx3, PrivacySubject)
		env3.baseURL = ""
		env3.process(mb3, env3.message("g3", "a@b.test", "hi", env3.clock.Now()), ArrivalOptions{Now: env3.clock.Now()})
		if _, err := env3.engine.DeliverDue(context.Background()); err != nil {
			t.Fatal(err)
		}
		body := decodeJSONBody(t, fx3.Requests()[0].Body)
		if _, ok := body["url"]; ok {
			t.Fatalf("url present without public base URL: %v", body)
		}
		if len(env3.store.links) != 0 {
			t.Fatalf("links created without base URL")
		}
	})
}

func keysOfLinks(m map[string]*domain.NotifyLink) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestNtfyDelivery(t *testing.T) {
	fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
		return 200, nil, `{"id":"ok"}`
	})
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client {
		if service != KindNtfy {
			t.Fatalf("service=%q", service)
		}
		return fx.server.Client()
	})
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	mb := env.addMailbox("mb")
	dest := env.addDestination(&domain.Destination{
		ID: "phone", Kind: KindNtfy, Enabled: true, PrivacyMax: PrivacySender,
		Endpoint: fx.server.URL, Topic: "mail-alerts", Priority: 5,
		TitleFormat: "{mailbox_label}: {from}", ClickLink: true,
	})
	env.addSecret(dest, domain.DestinationSecret{Token: "tk_phone"})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})
	now := env.clock.Now()
	msg := env.message("n1", "bob@example.org", "Secret subject", now)
	msg.FromName = "Bob"
	env.process(mb, msg, ArrivalOptions{Now: now})
	job := env.jobs()[0]
	if containsString(job.AllowedFields, "subject") || len(job.AllowedFields) != 2 {
		t.Fatalf("privacy sender allowed=%v", job.AllowedFields)
	}
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := fx.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests=%d", len(reqs))
	}
	req := reqs[0]
	if req.Method != http.MethodPost || req.Path != "/mail-alerts" {
		t.Fatalf("request %s %s", req.Method, req.Path)
	}
	if req.Header.Get("Title") != "Personal: Bob <bob@example.org>" {
		t.Fatalf("title=%q", req.Header.Get("Title"))
	}
	if req.Header.Get("Priority") != "5" || req.Header.Get("Authorization") != "Bearer tk_phone" || req.Header.Get("X-Event-ID") != job.EventID {
		t.Fatalf("headers=%v", req.Header)
	}
	click := req.Header.Get("Click")
	if !strings.HasPrefix(click, "https://mail.example.test/open/") {
		t.Fatalf("click=%q", click)
	}
	if len(env.store.links) != 1 {
		t.Fatalf("links=%d", len(env.store.links))
	}
	if _, ok := env.store.links[HashLinkToken(strings.TrimPrefix(click, "https://mail.example.test/open/"))]; !ok {
		t.Fatal("ntfy click link not hashed in store")
	}
	if string(req.Body) != "New mail\nFrom: Bob <bob@example.org>" {
		t.Fatalf("body=%q", req.Body)
	}
	if strings.Contains(string(req.Body), "Secret subject") || req.Header.Get("Title") == "" {
		t.Fatalf("subject leaked")
	}

	t.Run("click link disabled", func(t *testing.T) {
		fx2 := newHTTPFixture(t, nil)
		env2 := newTestEnv(t, func(service string, timeout time.Duration) *http.Client { return fx2.server.Client() })
		env2.settings.setGlobal(settings.KeyNotifyEnabled, true)
		env2.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
		mb2 := env2.addMailbox("mb")
		d2 := env2.addDestination(&domain.Destination{ID: "p", Kind: KindNtfy, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: fx2.server.URL, Topic: "nofollow", Priority: 3, TitleFormat: "{subject}", ClickLink: false})
		env2.settings.setGlobal(settings.KeyNotifyFallback, []string{d2.ID})
		env2.process(mb2, env2.message("n2", "bob@example.org", "Allowed subject", env2.clock.Now()), ArrivalOptions{Now: env2.clock.Now()})
		if _, err := env2.engine.DeliverDue(context.Background()); err != nil {
			t.Fatal(err)
		}
		req := fx2.Requests()[0]
		if req.Header.Get("Click") != "" {
			t.Fatalf("click header present when disabled: %q", req.Header.Get("Click"))
		}
		if len(env2.store.links) != 0 {
			t.Fatalf("link created when click link disabled")
		}
		if req.Header.Get("Title") != "Allowed subject" {
			t.Fatalf("title=%q", req.Header.Get("Title"))
		}
		if string(req.Body) != "New mail\nFrom: bob@example.org\nSubject: Allowed subject" {
			t.Fatalf("body=%q", req.Body)
		}
	})

	t.Run("default title respects privacy", func(t *testing.T) {
		fx3 := newHTTPFixture(t, nil)
		env3 := newTestEnv(t, func(service string, timeout time.Duration) *http.Client { return fx3.server.Client() })
		env3.settings.setGlobal(settings.KeyNotifyEnabled, true)
		env3.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
		mb3 := env3.addMailbox("mb")
		d3 := env3.addDestination(&domain.Destination{ID: "p", Kind: KindNtfy, Enabled: true, PrivacyMax: PrivacyGeneric, Endpoint: fx3.server.URL, Topic: "generic"})
		env3.settings.setGlobal(settings.KeyNotifyFallback, []string{d3.ID})
		env3.process(mb3, env3.message("n3", "bob@example.org", "Secret", env3.clock.Now()), ArrivalOptions{Now: env3.clock.Now()})
		if _, err := env3.engine.DeliverDue(context.Background()); err != nil {
			t.Fatal(err)
		}
		req := fx3.Requests()[0]
		if req.Header.Get("Title") != "New mail" || string(req.Body) != "New mail" {
			t.Fatalf("generic title=%q body=%q", req.Header.Get("Title"), req.Body)
		}
		// Raising the target cap lets the label be used as the default title.
		d3.PrivacyMax = PrivacyMailbox
		env3.store.destinations[d3.ID] = cloneDest(d3)
		env3.process(mb3, env3.message("n4", "bob@example.org", "Secret", env3.clock.Now()), ArrivalOptions{Now: env3.clock.Now()})
		if _, err := env3.engine.DeliverDue(context.Background()); err != nil {
			t.Fatal(err)
		}
		req = fx3.Requests()[1]
		if req.Header.Get("Title") != "Personal" || strings.Contains(string(req.Body), "Secret") {
			t.Fatalf("mailbox title=%q body=%q", req.Header.Get("Title"), req.Body)
		}
	})
}

func TestRetriesBackoffAndPermanentFailures(t *testing.T) {
	ctx := context.Background()
	t.Run("429 retry-after then 503 then success", func(t *testing.T) {
		var mu sync.Mutex
		idx := 0
		fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
			mu.Lock()
			defer mu.Unlock()
			idx++
			switch idx {
			case 1:
				return 429, map[string]string{"Retry-After": "45"}, "slow down"
			case 2:
				return 503, nil, "unavailable"
			default:
				return 200, nil, "ok"
			}
		})
		env, mb, _ := webhookPreviewEnv(t, fx, PrivacyGeneric)
		now := env.clock.Now()
		env.process(mb, env.message("t1", "a@b.test", "x", now), ArrivalOptions{Now: now})
		jobID := env.jobs()[0].ID
		wantEvent := env.jobs()[0].EventID

		report, err := env.engine.DeliverDue(ctx)
		if err != nil || report.Retrying != 1 || report.Sent != 0 {
			t.Fatalf("report=%+v err=%v", report, err)
		}
		j, _ := env.store.Jobs().GetJob(ctx, jobID)
		if j.Status != "pending" || j.Attempts != 1 || j.LastHTTPStatus != 429 || j.LastError != "http_status_429" {
			t.Fatalf("after 429 job=%+v", j)
		}
		if !j.NextAttemptAt.Equal(now.Add(45 * time.Second)) {
			t.Fatalf("Retry-After not honored: next=%v want %v", j.NextAttemptAt, now.Add(45*time.Second))
		}
		if _, err := env.engine.DeliverDue(ctx); err != nil || fx.Count() != 1 {
			t.Fatalf("retried before due: count=%d err=%v", fx.Count(), err)
		}
		env.clock.Advance(44 * time.Second)
		if _, err := env.engine.DeliverDue(ctx); err != nil || fx.Count() != 1 {
			t.Fatalf("retried 1s early: count=%d err=%v", fx.Count(), err)
		}
		env.clock.Advance(time.Second)
		if _, err := env.engine.DeliverDue(ctx); err != nil || fx.Count() != 2 {
			t.Fatalf("did not retry at due time: count=%d err=%v", fx.Count(), err)
		}
		j, _ = env.store.Jobs().GetJob(ctx, jobID)
		if j.Attempts != 2 || j.Status != "pending" || j.LastHTTPStatus != 503 || j.LastError != "http_status_503" {
			t.Fatalf("after 503 job=%+v", j)
		}
		if !j.NextAttemptAt.Equal(now.Add(45*time.Second + 60*time.Second)) {
			t.Fatalf("exponential backoff wrong: next=%v", j.NextAttemptAt)
		}
		env.clock.Advance(60 * time.Second)
		if _, err := env.engine.DeliverDue(ctx); err != nil || fx.Count() != 3 {
			t.Fatalf("third attempt count=%d err=%v", fx.Count(), err)
		}
		j, _ = env.store.Jobs().GetJob(ctx, jobID)
		if j.Status != "sent" || j.Attempts != 3 || j.LastHTTPStatus != 200 || j.LastError != "" {
			t.Fatalf("final job=%+v", j)
		}
		for _, req := range fx.Requests() {
			if req.Header.Get("X-Event-ID") != wantEvent {
				t.Fatalf("event id changed across retries: %v", req.Header.Get("X-Event-ID"))
			}
			if decodeJSONBody(t, req.Body)["event_id"] != wantEvent {
				t.Fatalf("body event_id changed")
			}
		}
	})

	t.Run("permanent 400 stops immediately", func(t *testing.T) {
		fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
			return 400, nil, "bad request with details"
		})
		env, mb, _ := webhookPreviewEnv(t, fx, PrivacyGeneric)
		now := env.clock.Now()
		env.process(mb, env.message("p400", "a@b.test", "x", now), ArrivalOptions{Now: now})
		jobID := env.jobs()[0].ID
		report, err := env.engine.DeliverDue(ctx)
		if err != nil || report.Failed != 1 {
			t.Fatalf("report=%+v err=%v", report, err)
		}
		j, _ := env.store.Jobs().GetJob(ctx, jobID)
		if j.Status != "failed" || j.Attempts != 1 || j.LastHTTPStatus != 400 || j.LastError != "http_status_400" || j.FinishedAt.IsZero() {
			t.Fatalf("failed job=%+v", j)
		}
		env.clock.Advance(time.Hour)
		if _, err := env.engine.DeliverDue(ctx); err != nil || fx.Count() != 1 {
			t.Fatalf("permanent failure retried: count=%d", fx.Count())
		}
		if strings.Contains(j.LastError, "details") {
			t.Fatal("response body leaked into LastError")
		}
	})

	t.Run("timeout is retried", func(t *testing.T) {
		fx := newHTTPFixture(t, nil)
		var calls int32
		timeoutSeen := make(chan time.Duration, 4)
		env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client {
			timeoutSeen <- timeout
			return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if atomic.AddInt32(&calls, 1) == 1 {
					return nil, context.DeadlineExceeded
				}
				return fx.server.Client().Transport.RoundTrip(r)
			})}
		})
		env.settings.setGlobal(settings.KeyRequestTimeout, 9)
		env.settings.setGlobal(settings.KeyNotifyEnabled, true)
		env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
		mb := env.addMailbox("mb")
		d := env.addDestination(&domain.Destination{ID: "h", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacyGeneric, Endpoint: fx.server.URL + "/hook"})
		env.settings.setGlobal(settings.KeyNotifyFallback, []string{d.ID})
		now := env.clock.Now()
		env.process(mb, env.message("to1", "a@b.test", "x", now), ArrivalOptions{Now: now})
		jobID := env.jobs()[0].ID
		report, err := env.engine.DeliverDue(ctx)
		if err != nil || report.Retrying != 1 {
			t.Fatalf("report=%+v err=%v", report, err)
		}
		j, _ := env.store.Jobs().GetJob(ctx, jobID)
		if j.LastError != "timeout" || j.Status != "pending" || j.LastHTTPStatus != 0 || !j.NextAttemptAt.Equal(now.Add(30*time.Second)) {
			t.Fatalf("timeout job=%+v", j)
		}
		select {
		case to := <-timeoutSeen:
			if to != 9*time.Second {
				t.Fatalf("client timeout=%v", to)
			}
		default:
			t.Fatal("ClientFor was not called")
		}
		env.clock.Advance(30 * time.Second)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		j, _ = env.store.Jobs().GetJob(ctx, jobID)
		if j.Status != "sent" || j.Attempts != 2 || fx.Count() != 1 {
			t.Fatalf("after retry job=%+v requests=%d", j, fx.Count())
		}
	})

	t.Run("max attempts exhausted", func(t *testing.T) {
		fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
			return 503, nil, "down"
		})
		env, mb, _ := webhookPreviewEnv(t, fx, PrivacyGeneric)
		env.settings.setGlobal(settings.KeyRetryBudget, 2)
		now := env.clock.Now()
		env.process(mb, env.message("m3", "a@b.test", "x", now), ArrivalOptions{Now: now})
		jobID := env.jobs()[0].ID
		if env.jobs()[0].MaxAttempts != 3 {
			t.Fatalf("max attempts=%d", env.jobs()[0].MaxAttempts)
		}
		for i := 0; i < 3; i++ {
			if _, err := env.engine.DeliverDue(ctx); err != nil {
				t.Fatal(err)
			}
			j, _ := env.store.Jobs().GetJob(ctx, jobID)
			if i < 2 {
				if j.Status != "pending" || j.Attempts != i+1 {
					t.Fatalf("attempt %d job=%+v", i+1, j)
				}
				env.clock.Advance(j.NextAttemptAt.Sub(env.clock.Now()))
			} else if j.Status != "failed" || j.Attempts != 3 || j.LastError != "http_status_503" {
				t.Fatalf("exhausted job=%+v", j)
			}
		}
		env.clock.Advance(time.Hour)
		if _, err := env.engine.DeliverDue(ctx); err != nil || fx.Count() != 3 {
			t.Fatalf("exhausted job retried: count=%d err=%v", fx.Count(), err)
		}
	})

	t.Run("retry-after capped at one hour", func(t *testing.T) {
		fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
			if index == 0 {
				return 429, map[string]string{"Retry-After": "999999"}, "later"
			}
			return 200, nil, "ok"
		})
		env, mb, _ := webhookPreviewEnv(t, fx, PrivacyGeneric)
		now := env.clock.Now()
		env.process(mb, env.message("cap", "a@b.test", "x", now), ArrivalOptions{Now: now})
		jobID := env.jobs()[0].ID
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		j, _ := env.store.Jobs().GetJob(ctx, jobID)
		if !j.NextAttemptAt.Equal(now.Add(time.Hour)) {
			t.Fatalf("cap not applied: next=%v", j.NextAttemptAt)
		}
		if d, ok := parseRetryAfter("Wed, 21 Oct 2015 07:28:00 GMT", now); ok {
			t.Fatalf("past HTTP-date accepted: %v", d)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCancellationFieldTighteningAndFrozenPrivacy(t *testing.T) {
	ctx := context.Background()

	makePending := func(t *testing.T, fx *httpFixture, privacy string) (*testEnv, *domain.Mailbox, *domain.Destination, domain.NotificationJob) {
		t.Helper()
		env, mb, dest := webhookPreviewEnv(t, fx, privacy)
		now := env.clock.Now()
		msg := env.message("m1", "alice@example.org", "Weekly report", now)
		msg.FromName = "Alice"
		env.process(mb, msg, ArrivalOptions{Now: now})
		jobs := env.jobs()
		if len(jobs) != 1 {
			t.Fatalf("pending jobs=%d", len(jobs))
		}
		return env, mb, dest, jobs[0]
	}

	t.Run("destination disabled before first attempt", func(t *testing.T) {
		fx := newHTTPFixture(t, nil)
		env, _, dest, _ := makePending(t, fx, PrivacySubject)
		dest.Enabled = false
		env.store.destinations[dest.ID] = cloneDest(dest)
		report, err := env.engine.DeliverDue(ctx)
		if err != nil || report.Canceled != 1 || report.Checked != 1 {
			t.Fatalf("report=%+v err=%v", report, err)
		}
		if fx.Count() != 0 {
			t.Fatalf("canceled job sent request")
		}
		j := env.jobs()[0]
		if j.Status != "canceled" || j.LastError != "destination_disabled" || j.Attempts != 0 {
			t.Fatalf("canceled job=%+v", j)
		}
	})

	t.Run("notifications disabled globally after enqueue", func(t *testing.T) {
		fx := newHTTPFixture(t, nil)
		env, _, _, _ := makePending(t, fx, PrivacySubject)
		env.settings.setGlobal(settings.KeyNotifyEnabled, false)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		if fx.Count() != 0 || env.jobs()[0].Status != "canceled" || env.jobs()[0].LastError != "notifications_disabled" {
			t.Fatalf("job=%+v count=%d", env.jobs()[0], fx.Count())
		}
	})

	t.Run("mailbox removed after enqueue", func(t *testing.T) {
		fx := newHTTPFixture(t, nil)
		env, mb, _, _ := makePending(t, fx, PrivacySubject)
		delete(env.store.mailboxes, mb.ID)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		if fx.Count() != 0 || env.jobs()[0].Status != "canceled" || env.jobs()[0].LastError != "mailbox_removed" {
			t.Fatalf("job=%+v count=%d", env.jobs()[0], fx.Count())
		}
	})

	t.Run("endpoint changed after enqueue", func(t *testing.T) {
		fx := newHTTPFixture(t, nil)
		env, _, dest, _ := makePending(t, fx, PrivacySubject)
		dest.Endpoint = fx.server.URL + "/different"
		env.store.destinations[dest.ID] = cloneDest(dest)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		if fx.Count() != 0 || env.jobs()[0].Status != "canceled" || env.jobs()[0].LastError != "destination_changed" {
			t.Fatalf("job=%+v count=%d", env.jobs()[0], fx.Count())
		}
	})

	t.Run("ntfy topic changed after enqueue", func(t *testing.T) {
		fx := newHTTPFixture(t, nil)
		env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client { return fx.server.Client() })
		env.settings.setGlobal(settings.KeyNotifyEnabled, true)
		env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
		mb := env.addMailbox("mb")
		dest := env.addDestination(&domain.Destination{ID: "n", Kind: KindNtfy, Enabled: true, PrivacyMax: PrivacyGeneric, Endpoint: fx.server.URL, Topic: "first"})
		env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})
		now := env.clock.Now()
		env.process(mb, env.message("nt", "a@b.test", "x", now), ArrivalOptions{Now: now})
		dest.Topic = "second"
		env.store.destinations[dest.ID] = cloneDest(dest)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		if fx.Count() != 0 || env.jobs()[0].Status != "canceled" || env.jobs()[0].LastError != "destination_changed" {
			t.Fatalf("job=%+v count=%d", env.jobs()[0], fx.Count())
		}
	})

	t.Run("destination removed", func(t *testing.T) {
		fx := newHTTPFixture(t, nil)
		env, _, dest, _ := makePending(t, fx, PrivacySubject)
		delete(env.store.destinations, dest.ID)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		if fx.Count() != 0 || env.jobs()[0].Status != "canceled" || env.jobs()[0].LastError != "destination_removed" {
			t.Fatalf("job=%+v count=%d", env.jobs()[0], fx.Count())
		}
	})

	t.Run("privacy disclosure tightened before first attempt", func(t *testing.T) {
		fx := newHTTPFixture(t, nil)
		env, _, dest, job := makePending(t, fx, PrivacySubject)
		if len(job.AllowedFields) != 3 {
			t.Fatalf("frozen allowed=%v", job.AllowedFields)
		}
		dest.PrivacyMax = PrivacyMailbox
		env.store.destinations[dest.ID] = cloneDest(dest)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		body := decodeJSONBody(t, fx.Requests()[0].Body)
		if body["mailbox_label"] != "Personal" {
			t.Fatalf("mailbox_label missing: %v", body)
		}
		for _, k := range []string{"from", "subject"} {
			if _, ok := body[k]; ok {
				t.Fatalf("%q leaked after disclosure tightened: %v", k, body)
			}
		}
		stored := env.jobs()[0]
		if len(stored.AllowedFields) != 3 {
			t.Fatalf("frozen AllowedFields changed: %v", stored.AllowedFields)
		}
	})

	t.Run("privacy tightened between attempts redacts retry", func(t *testing.T) {
		fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
			if index == 0 {
				return 503, nil, "try later"
			}
			return 200, nil, "ok"
		})
		env, _, dest, job := makePending(t, fx, PrivacySubject)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		first := decodeJSONBody(t, fx.Requests()[0].Body)
		if first["subject"] == nil || first["from"] == nil {
			t.Fatalf("first attempt missing fields: %v", first)
		}
		dest.PrivacyMax = PrivacyMailbox
		env.store.destinations[dest.ID] = cloneDest(dest)
		env.clock.Advance(30 * time.Second)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		second := decodeJSONBody(t, fx.Requests()[1].Body)
		if _, ok := second["subject"]; ok {
			t.Fatalf("subject not redacted on retry: %v", second)
		}
		if _, ok := second["from"]; ok {
			t.Fatalf("from not redacted on retry: %v", second)
		}
		if second["event_id"] != job.EventID || second["mailbox_label"] != "Personal" {
			t.Fatalf("second body=%v", second)
		}
		if env.jobs()[0].Status != "sent" {
			t.Fatalf("job status=%q", env.jobs()[0].Status)
		}
	})

	t.Run("more permissive edit never widens frozen fields", func(t *testing.T) {
		fx := newHTTPFixture(t, nil)
		env, _, dest, job := makePending(t, fx, PrivacyMailbox)
		if len(job.AllowedFields) != 1 || job.AllowedFields[0] != "mailbox_label" {
			t.Fatalf("frozen allowed=%v", job.AllowedFields)
		}
		dest.PrivacyMax = PrivacySubject
		env.store.destinations[dest.ID] = cloneDest(dest)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		body := decodeJSONBody(t, fx.Requests()[0].Body)
		if _, ok := body["from"]; ok {
			t.Fatalf("from added by permissive edit: %v", body)
		}
		if _, ok := body["subject"]; ok {
			t.Fatalf("subject added by permissive edit: %v", body)
		}
		if body["mailbox_label"] != "Personal" {
			t.Fatalf("mailbox_label missing: %v", body)
		}
	})

	t.Run("frozen verification subject is re-suppressed at delivery", func(t *testing.T) {
		fx := newHTTPFixture(t, nil)
		env, mb, dest := webhookPreviewEnv(t, fx, PrivacySubject)
		now := env.clock.Now()
		frozen, _ := json.Marshal(frozenPayload{
			EventID: "evt_manual", Type: "new_mail", MailboxID: mb.ID,
			MessageID: domain.MessageID(mb.ID, "gp"), ReceivedAt: now,
			MailboxLabel: "Personal", From: "alice@example.org",
			Subject: "Your verification code is 12345",
		})
		job := &domain.NotificationJob{
			ID: "job_manual", EventID: "evt_manual", DestinationID: dest.ID, MailboxID: mb.ID,
			MessageID: domain.MessageID(mb.ID, "gp"), Status: "pending", MaxAttempts: 4,
			NextAttemptAt: now, AllowedFields: []string{"mailbox_label", "from", "subject"},
			PrivacyLevel: PrivacySubject, Payload: frozen, EndpointHash: Fingerprint(dest),
			CreatedAt: now, UpdatedAt: now,
		}
		if _, err := env.store.Jobs().CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		body := decodeJSONBody(t, fx.Requests()[0].Body)
		if _, ok := body["subject"]; ok {
			t.Fatalf("verification subject delivered: %v", body)
		}
		if strings.Contains(string(fx.Requests()[0].Body), "12345") {
			t.Fatal("verification code leaked")
		}
		if body["from"] != "alice@example.org" || body["mailbox_label"] != "Personal" {
			t.Fatalf("other fields lost: %v", body)
		}
	})

	t.Run("canceled before later attempt and not retried", func(t *testing.T) {
		fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
			return 503, nil, "later"
		})
		env, _, dest, _ := makePending(t, fx, PrivacySubject)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		if fx.Count() != 1 || env.jobs()[0].Status != "pending" {
			t.Fatalf("first attempt did not run")
		}
		dest.Enabled = false
		env.store.destinations[dest.ID] = cloneDest(dest)
		env.clock.Advance(30 * time.Second)
		report, err := env.engine.DeliverDue(ctx)
		if err != nil || report.Canceled != 1 {
			t.Fatalf("report=%+v err=%v", report, err)
		}
		if fx.Count() != 1 {
			t.Fatalf("canceled retry sent a request")
		}
		env.clock.Advance(time.Hour)
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		if fx.Count() != 1 || env.jobs()[0].Status != "canceled" {
			t.Fatalf("canceled job was retried")
		}
	})
}

func TestPerChannelIsolationAndNoResend(t *testing.T) {
	var failing atomic.Bool
	failing.Store(true)
	fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
		if req.Path == "/fail" && failing.Load() {
			return 500, nil, "upstream broken"
		}
		return 200, nil, "ok"
	})
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client { return fx.server.Client() })
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	mb := env.addMailbox("mb")
	failDest := env.addDestination(&domain.Destination{ID: "a", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: fx.server.URL + "/fail"})
	okDest := env.addDestination(&domain.Destination{ID: "b", Kind: KindWebhook, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: fx.server.URL + "/ok"})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{failDest.ID, okDest.ID})
	now := env.clock.Now()
	env.process(mb, env.message("iso1", "a@b.test", "x", now), ArrivalOptions{Now: now})
	if len(env.jobs()) != 2 {
		t.Fatalf("jobs=%d", len(env.jobs()))
	}
	report, err := env.engine.DeliverDue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Checked != 2 || report.Sent != 1 || report.Retrying != 1 {
		t.Fatalf("report=%+v", report)
	}
	counts := map[string]int{}
	for _, req := range fx.Requests() {
		counts[req.Path]++
	}
	if counts["/fail"] != 1 || counts["/ok"] != 1 {
		t.Fatalf("counts=%v", counts)
	}
	// Later retry of the failed channel must not resend the successful one.
	failing.Store(false)
	env.clock.Advance(30 * time.Second)
	report, err = env.engine.DeliverDue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if report.Checked != 1 || report.Sent != 1 || report.Retrying != 0 {
		t.Fatalf("retry report=%+v", report)
	}
	counts = map[string]int{}
	for _, req := range fx.Requests() {
		counts[req.Path]++
	}
	if counts["/fail"] != 2 || counts["/ok"] != 1 {
		t.Fatalf("successful channel was resent: counts=%v", counts)
	}
	rec := env.arrival(mb.ID, "iso1")
	if rec.Decision != DecisionFallback || len(rec.NotificationJobIDs) != 2 {
		t.Fatalf("ledger mutated by failed channel: %+v", rec)
	}
}

func TestReplayJob(t *testing.T) {
	ctx := context.Background()

	t.Run("confirmation, revalidation and same event id", func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
			mu.Lock()
			defer mu.Unlock()
			n++
			if n == 1 {
				return 400, nil, "rejected"
			}
			return 200, nil, "ok"
		})
		env, mb, _ := webhookPreviewEnv(t, fx, PrivacySubject)
		now := env.clock.Now()
		env.process(mb, env.message("rp1", "a@b.test", "x", now), ArrivalOptions{Now: now})
		jobID := env.jobs()[0].ID
		wantEvent := env.jobs()[0].EventID
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		if env.jobs()[0].Status != "failed" || fx.Count() != 1 {
			t.Fatalf("job not failed")
		}
		if _, err := env.engine.ReplayJob(ctx, jobID, false); !errors.Is(err, ErrConfirmationRequired) {
			t.Fatalf("unconfirmed replay err=%v", err)
		}
		if fx.Count() != 1 {
			t.Fatal("unconfirmed replay sent request")
		}
		replayed, err := env.engine.ReplayJob(ctx, jobID, true)
		if err != nil {
			t.Fatalf("ReplayJob: %v", err)
		}
		if replayed == nil || replayed.ID != jobID || replayed.Status != "sent" || replayed.Attempts != 2 {
			t.Fatalf("replayed job=%+v", replayed)
		}
		reqs := fx.Requests()
		if len(reqs) != 2 {
			t.Fatalf("requests=%d", len(reqs))
		}
		for _, req := range reqs {
			if req.Header.Get("X-Event-ID") != wantEvent || decodeJSONBody(t, req.Body)["event_id"] != wantEvent {
				t.Fatalf("event id changed on replay")
			}
		}
		if _, err := env.engine.ReplayJob(ctx, jobID, true); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("replay of sent job err=%v", err)
		}
		if fx.Count() != 2 {
			t.Fatal("replaying sent job sent request")
		}
	})

	t.Run("changed endpoint cancels instead of redirecting", func(t *testing.T) {
		fx1 := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
			return 400, nil, "no"
		})
		fx2 := newHTTPFixture(t, nil)
		env, mb, dest := webhookPreviewEnv(t, fx1, PrivacySubject)
		now := env.clock.Now()
		env.process(mb, env.message("rp2", "a@b.test", "x", now), ArrivalOptions{Now: now})
		jobID := env.jobs()[0].ID
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		dest.Endpoint = fx2.server.URL + "/new"
		env.store.destinations[dest.ID] = cloneDest(dest)
		job, err := env.engine.ReplayJob(ctx, jobID, true)
		if !errors.Is(err, domain.ErrConflict) || err == nil || !strings.Contains(err.Error(), "destination_changed") {
			t.Fatalf("replay changed endpoint err=%v job=%+v", err, job)
		}
		if job == nil || job.Status != "canceled" || job.LastError != "destination_changed" {
			t.Fatalf("job=%+v", job)
		}
		if fx2.Count() != 0 || fx1.Count() != 1 {
			t.Fatalf("request sent to changed endpoint: new=%d old=%d", fx2.Count(), fx1.Count())
		}
		if _, err := env.engine.ReplayJob(ctx, jobID, true); !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("replay of canceled job err=%v", err)
		}
	})

	t.Run("disabled destination cancels replay", func(t *testing.T) {
		fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
			return 400, nil, "no"
		})
		env, mb, dest := webhookPreviewEnv(t, fx, PrivacySubject)
		now := env.clock.Now()
		env.process(mb, env.message("rp3", "a@b.test", "x", now), ArrivalOptions{Now: now})
		jobID := env.jobs()[0].ID
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		dest.Enabled = false
		env.store.destinations[dest.ID] = cloneDest(dest)
		job, err := env.engine.ReplayJob(ctx, jobID, true)
		if !errors.Is(err, domain.ErrConflict) || err == nil || !strings.Contains(err.Error(), "destination_disabled") {
			t.Fatalf("err=%v job=%+v", err, job)
		}
		if fx.Count() != 1 || job.Status != "canceled" {
			t.Fatalf("replayed disabled destination requests=%d job=%+v", fx.Count(), job)
		}
	})

	t.Run("replay honors tightened privacy", func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
			mu.Lock()
			defer mu.Unlock()
			n++
			if n == 1 {
				return 400, nil, "no"
			}
			return 200, nil, "ok"
		})
		env, mb, dest := webhookPreviewEnv(t, fx, PrivacySubject)
		now := env.clock.Now()
		msg := env.message("rp4", "alice@example.org", "Sensitive subject", now)
		env.process(mb, msg, ArrivalOptions{Now: now})
		jobID := env.jobs()[0].ID
		if _, err := env.engine.DeliverDue(ctx); err != nil {
			t.Fatal(err)
		}
		dest.PrivacyMax = PrivacyMailbox
		env.store.destinations[dest.ID] = cloneDest(dest)
		job, err := env.engine.ReplayJob(ctx, jobID, true)
		if err != nil || job.Status != "sent" {
			t.Fatalf("replay err=%v job=%+v", err, job)
		}
		reqs := fx.Requests()
		if len(reqs) != 2 {
			t.Fatalf("requests=%d", len(reqs))
		}
		first := decodeJSONBody(t, reqs[0].Body)
		second := decodeJSONBody(t, reqs[1].Body)
		if first["subject"] == nil || second["subject"] != nil || second["from"] != nil {
			t.Fatalf("replay did not redact: first=%v second=%v", first, second)
		}
		if second["mailbox_label"] != "Personal" || second["event_id"] != first["event_id"] {
			t.Fatalf("second body=%v", second)
		}
	})
}

func TestDeliverPausedWorkerRecoveryAndLinkPrune(t *testing.T) {
	ctx := context.Background()
	t.Run("paused gate blocks background delivery", func(t *testing.T) {
		fx := newHTTPFixture(t, nil)
		env, mb, _ := webhookPreviewEnv(t, fx, PrivacySubject)
		now := env.clock.Now()
		env.process(mb, env.message("pz", "a@b.test", "x", now), ArrivalOptions{Now: now})
		env.paused = true
		report, err := env.engine.DeliverDue(ctx)
		if err != nil || !report.Paused || report.Checked != 0 || fx.Count() != 0 {
			t.Fatalf("paused report=%+v err=%v", report, err)
		}
		if env.jobs()[0].Status != "pending" {
			t.Fatalf("paused delivery changed job: %+v", env.jobs()[0])
		}
		env.paused = false
		report, err = env.engine.DeliverDue(ctx)
		if err != nil || report.Sent != 1 || fx.Count() != 1 {
			t.Fatalf("unpaused report=%+v err=%v", report, err)
		}
	})

	t.Run("worker Run delivers and stops on cancel", func(t *testing.T) {
		hit := make(chan struct{}, 1)
		fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
			select {
			case hit <- struct{}{}:
			default:
			}
			return 200, nil, "ok"
		})
		env, mb, _ := webhookPreviewEnv(t, fx, PrivacySubject)
		now := env.clock.Now()
		env.process(mb, env.message("w1", "a@b.test", "x", now), ArrivalOptions{Now: now})
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			env.engine.Run(runCtx)
			close(done)
		}()
		select {
		case <-hit:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("worker did not deliver due job")
		}
		deadline := time.Now().Add(2 * time.Second)
		for env.jobs()[0].Status != "sent" {
			if time.Now().After(deadline) {
				cancel()
				t.Fatalf("worker job=%+v", env.jobs()[0])
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("worker did not stop after cancel")
		}
	})

	t.Run("recover interrupted sending jobs", func(t *testing.T) {
		env, mb, _ := webhookPreviewEnv(t, newHTTPFixture(t, nil), PrivacyGeneric)
		now := env.clock.Now()
		mk := func(id string, attempts, max int) {
			job := &domain.NotificationJob{ID: id, EventID: "evt_" + id, DestinationID: "d", MailboxID: mb.ID, MessageID: domain.MessageID(mb.ID, id), Status: "sending", Attempts: attempts, MaxAttempts: max, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute)}
			if _, err := env.store.Jobs().CreateJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			// force the exact status/attempts (CreateJob keeps them)
		}
		mk("j1", 1, 4)
		mk("j2", 4, 4)
		pending := &domain.NotificationJob{ID: "j3", EventID: "evt_j3", DestinationID: "d", MailboxID: mb.ID, MessageID: domain.MessageID(mb.ID, "j3"), Status: "pending", Attempts: 0, MaxAttempts: 4, NextAttemptAt: now.Add(time.Hour), CreatedAt: now, UpdatedAt: now}
		if _, err := env.store.Jobs().CreateJob(ctx, pending); err != nil {
			t.Fatal(err)
		}
		n, err := env.engine.RecoverInterrupted(ctx, now.Add(-30*time.Second))
		if err != nil || n != 2 {
			t.Fatalf("recovered=%d err=%v", n, err)
		}
		j1, _ := env.store.Jobs().GetJob(ctx, "j1")
		j2, _ := env.store.Jobs().GetJob(ctx, "j2")
		j3, _ := env.store.Jobs().GetJob(ctx, "j3")
		if j1.Status != "pending" || j1.LastError != "interrupted" || !j1.NextAttemptAt.Equal(now) || j1.Attempts != 1 {
			t.Fatalf("j1=%+v", j1)
		}
		if j2.Status != "failed" || j2.LastError != "interrupted" || j2.FinishedAt.IsZero() {
			t.Fatalf("j2=%+v", j2)
		}
		if j3.Status != "pending" || !j3.NextAttemptAt.Equal(now.Add(time.Hour)) {
			t.Fatalf("j3=%+v", j3)
		}
	})

	t.Run("prune expired links", func(t *testing.T) {
		env := newTestEnv(t, nil)
		now := env.clock.Now()
		expired := &domain.NotifyLink{TokenHash: "expired", MailboxID: "mb", MessageID: "m1", ProviderID: "p1", CreatedAt: now.Add(-48 * time.Hour), ExpiresAt: now.Add(-time.Hour)}
		valid := &domain.NotifyLink{TokenHash: "valid", MailboxID: "mb", MessageID: "m2", ProviderID: "p2", CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
		if err := env.store.Links().CreateLink(ctx, expired); err != nil {
			t.Fatal(err)
		}
		if err := env.store.Links().CreateLink(ctx, valid); err != nil {
			t.Fatal(err)
		}
		n, err := env.engine.PruneExpiredLinks(ctx, now)
		if err != nil || n != 1 {
			t.Fatalf("pruned=%d err=%v", n, err)
		}
		if _, ok := env.store.links["expired"]; ok {
			t.Fatal("expired link retained")
		}
		if _, ok := env.store.links["valid"]; !ok {
			t.Fatal("valid link pruned")
		}
	})
}

func TestNtfyTitlePlaceholderInjection(t *testing.T) {
	fx := newHTTPFixture(t, nil)
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client { return fx.server.Client() })
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	mb := env.addMailbox("mb")
	mb.Name = "{subject}"
	dest := env.addDestination(&domain.Destination{ID: "p", Kind: KindNtfy, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: fx.server.URL, Topic: "inject", TitleFormat: "{mailbox_label}"})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})
	now := env.clock.Now()
	env.process(mb, env.message("inj", "bob@example.org", "SECRET-SUBJECT", now), ArrivalOptions{Now: now})
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	req := fx.Requests()[0]
	if req.Header.Get("Title") != "{subject}" {
		t.Fatalf("title value was re-expanded: %q", req.Header.Get("Title"))
	}
	if strings.Contains(req.Header.Get("Title"), "SECRET-SUBJECT") {
		t.Fatal("subject leaked through placeholder injection")
	}
}

func TestRuleOverridesAreFrozenIntoJobDelivery(t *testing.T) {
	fx := newHTTPFixture(t, nil)
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client { return fx.server.Client() })
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	env.settings.setGlobal(settings.KeyNotifyCatchUp, 24)
	mb := env.addMailbox("mb")
	dest := env.addDestination(&domain.Destination{
		ID: "p", Name: "Phone", Kind: KindNtfy, Enabled: true, PrivacyMax: PrivacyFull,
		Endpoint: fx.server.URL, Topic: "alerts", Priority: 2,
		TitleFormat: "base {mailbox_label}", ClickLink: true,
	})
	env.addRule(domain.Rule{
		ID: "r", Position: 1, Enabled: true, MatchSubject: []string{"invoice"},
		Action: "notify",
		Targets: []domain.RuleTarget{{
			DestinationID: dest.ID,
			Priority:      testIntPtr(5),
			PrivacyMax:    testStringPtr(PrivacySubject),
			TitleFormat:   testStringPtr("{from}: {subject}"),
		}},
	})
	now := env.clock.Now()
	env.process(mb, env.message("frozen1", "alice@example.org", "Invoice ready", now), ArrivalOptions{Now: now})
	jobs := env.jobs()
	if len(jobs) != 1 {
		t.Fatalf("jobs=%d", len(jobs))
	}
	job := jobs[0]
	if job.PrivacyLevel != PrivacySubject || job.Delivery == nil ||
		job.Delivery.Priority != 5 || job.Delivery.TitleFormat != "{from}: {subject}" || !job.Delivery.ClickLink {
		t.Fatalf("frozen delivery=%+v job=%+v", job.Delivery, job)
	}

	// Changing destination presentation fields after queueing must not rewrite
	// the already frozen job. The destination identity stays unchanged.
	changed := *dest
	changed.Priority = 1
	changed.TitleFormat = "changed {mailbox_label}"
	changed.ClickLink = false
	if err := env.store.Destinations().UpdateDestination(context.Background(), &changed); err != nil {
		t.Fatal(err)
	}
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := fx.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests=%d", len(reqs))
	}
	req := reqs[0]
	if req.Header.Get("Title") != "alice@example.org: Invoice ready" {
		t.Fatalf("title=%q", req.Header.Get("Title"))
	}
	if req.Header.Get("Priority") != "5" {
		t.Fatalf("priority=%q", req.Header.Get("Priority"))
	}
	if req.Header.Get("Click") == "" {
		t.Fatal("frozen click-link setting was not delivered")
	}
	if !strings.Contains(string(req.Body), "Subject: Invoice ready") {
		t.Fatalf("body=%q", req.Body)
	}
}

func TestAdjustRuleCanDisableWebhookLink(t *testing.T) {
	fx := newHTTPFixture(t, nil)
	env, mb, dest := webhookPreviewEnv(t, fx, PrivacySubject)
	env.addRule(domain.Rule{
		ID: "no-link", Position: 1, Enabled: true, MatchSubject: []string{"nolink"},
		Action:  "adjust",
		Targets: []domain.RuleTarget{{DestinationID: dest.ID, DisableLink: true}},
	})
	now := env.clock.Now()
	env.process(mb, env.message("nolink1", "alice@example.org", "A nolink subject", now), ArrivalOptions{Now: now})
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := fx.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests=%d", len(reqs))
	}
	body := decodeJSONBody(t, reqs[0].Body)
	if _, ok := body["url"]; ok {
		t.Fatalf("disabled webhook link was still included: %v", body)
	}
	if body["subject"] != "A nolink subject" {
		t.Fatalf("webhook body = %v", body)
	}
}
