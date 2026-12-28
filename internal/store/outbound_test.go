package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"mail/internal/domain"
)

func testAttempts(t *testing.T, s *Store) {
	ctx := testCtx(t)
	a1 := &domain.SendAttempt{
		ID: "at1", MailboxID: "mb1", DraftID: "dr1", DraftVersion: 1,
		IdempotencyKey: "key1", RetryOf: "at0", Status: "pending",
		Frozen:          json.RawMessage(`{"subject":"Hi","raw":"abc"}`),
		FrozenUploadIDs: []string{"u1", "u2"},
		FailedRecipients: map[string]string{
			"bad@example.com": "mailbox full",
		},
		Warning: "warn",
		Recipients: []domain.SendRecipientOutcome{
			{Address: "a@example.com", Status: "accepted"},
			{Address: "bad@example.com", Status: "rejected", Reason: "mailbox full"},
		},
		CreatedAt: at(10), UpdatedAt: at(11),
	}
	noErr(t, s.Attempts().CreateAttempt(ctx, a1))
	err := s.Attempts().CreateAttempt(ctx, a1)
	wantUniqueConflict(t, err)
	got, err := s.Attempts().GetAttempt(ctx, "at1")
	noErr(t, err)
	if !reflect.DeepEqual(got, a1) {
		t.Fatalf("attempt mismatch:\n got %+v\nwant %+v", got, a1)
	}
	_, err = s.Attempts().GetAttempt(ctx, "missing")
	wantNotFound(t, err)
	_, err = s.Attempts().GetAttemptByIdempotencyKey(ctx, "dr1", "missing")
	wantNotFound(t, err)
	_, err = s.Attempts().GetPendingAttemptForRevision(ctx, "dr1", 1)
	noErr(t, err)

	dupKey := &domain.SendAttempt{
		ID: "at2", MailboxID: "mb1", DraftID: "dr1", DraftVersion: 2,
		IdempotencyKey: "key1", Status: "accepted", CreatedAt: at(12), UpdatedAt: at(12),
	}
	err = s.Attempts().CreateAttempt(ctx, dupKey)
	wantUniqueConflict(t, err)
	byKey, err := s.Attempts().GetAttemptByIdempotencyKey(ctx, "dr1", "key1")
	noErr(t, err)
	if byKey.ID != "at1" {
		t.Fatalf("idempotency lookup = %+v", byKey)
	}
	secondPending := &domain.SendAttempt{
		ID: "at2", MailboxID: "mb1", DraftID: "dr1", DraftVersion: 1,
		IdempotencyKey: "key2", Status: "pending", CreatedAt: at(13), UpdatedAt: at(13),
	}
	err = s.Attempts().CreateAttempt(ctx, secondPending)
	wantUniqueConflict(t, err)

	// A resolved attempt frees the pending-per-revision slot.
	accepted := *a1
	accepted.Status = "accepted"
	accepted.ProviderMessageID = "prov-1"
	accepted.UpdatedAt = at(14)
	noErr(t, s.Attempts().UpdateAttempt(ctx, &accepted))
	_, err = s.Attempts().GetPendingAttemptForRevision(ctx, "dr1", 1)
	wantNotFound(t, err)
	third := &domain.SendAttempt{
		ID: "at3", MailboxID: "mb1", DraftID: "dr1", DraftVersion: 1,
		IdempotencyKey: "key3", Status: "pending", CreatedAt: at(15), UpdatedAt: at(15),
	}
	noErr(t, s.Attempts().CreateAttempt(ctx, third))
	pending, err := s.Attempts().GetPendingAttemptForRevision(ctx, "dr1", 1)
	noErr(t, err)
	if pending.ID != "at3" {
		t.Fatalf("pending revision = %+v", pending)
	}

	at4 := &domain.SendAttempt{
		ID: "at4", MailboxID: "mb1", DraftID: "dr2", DraftVersion: 1,
		IdempotencyKey: "key4", Status: "unknown", CreatedAt: at(30), UpdatedAt: at(30),
	}
	at5 := &domain.SendAttempt{
		ID: "at5", MailboxID: "mb2", DraftID: "dr9", DraftVersion: 1,
		IdempotencyKey: "key5", Status: "pending", CreatedAt: at(20), UpdatedAt: at(20),
	}
	noErr(t, s.Attempts().CreateAttempt(ctx, at4))
	noErr(t, s.Attempts().CreateAttempt(ctx, at5))

	updateMissing := *at4
	updateMissing.ID = "missing"
	err = s.Attempts().UpdateAttempt(ctx, &updateMissing)
	wantNotFound(t, err)
	conflictingUpdate := *at4
	conflictingUpdate.DraftID = "dr1"
	conflictingUpdate.IdempotencyKey = "key3"
	err = s.Attempts().UpdateAttempt(ctx, &conflictingUpdate)
	wantUniqueConflict(t, err)

	list, err := s.Attempts().ListAttempts(ctx, domain.AttemptQuery{MailboxID: "mb1", Limit: 10})
	noErr(t, err)
	if len(list) != 3 || list[0].ID != "at4" || list[1].ID != "at3" || list[2].ID != "at1" {
		t.Fatalf("attempt list by mailbox = %+v", list)
	}
	list, err = s.Attempts().ListAttempts(ctx, domain.AttemptQuery{DraftID: "dr1", Limit: 10})
	noErr(t, err)
	if len(list) != 2 || list[0].ID != "at3" || list[1].ID != "at1" {
		t.Fatalf("attempt list by draft = %+v", list)
	}
	list, err = s.Attempts().ListAttempts(ctx, domain.AttemptQuery{Statuses: []string{"unknown"}, Limit: 10})
	noErr(t, err)
	if len(list) != 1 || list[0].ID != "at4" {
		t.Fatalf("attempt list by status = %+v", list)
	}
	list, err = s.Attempts().ListAttempts(ctx, domain.AttemptQuery{UnresolvedOnly: true, Limit: 10})
	noErr(t, err)
	if len(list) != 3 || list[0].ID != "at4" || list[1].ID != "at5" || list[2].ID != "at3" {
		t.Fatalf("unresolved attempts = %+v", list)
	}
	list, err = s.Attempts().ListAttempts(ctx, domain.AttemptQuery{MailboxID: "mb1", UnresolvedOnly: true, Limit: 1})
	noErr(t, err)
	if len(list) != 1 || list[0].ID != "at4" {
		t.Fatalf("limited unresolved attempts = %+v", list)
	}
	empty, err := s.Attempts().ListAttempts(ctx, domain.AttemptQuery{MailboxID: "none", Limit: 10})
	noErr(t, err)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty attempts = %#v", empty)
	}
	count, err := s.Attempts().CountUnresolvedByMailbox(ctx, "mb1")
	noErr(t, err)
	if count != 2 {
		t.Fatalf("unresolved mb1 = %d, want 2", count)
	}
	count, err = s.Attempts().CountUnresolvedByMailbox(ctx, "mb2")
	noErr(t, err)
	if count != 1 {
		t.Fatalf("unresolved mb2 = %d, want 1", count)
	}

	changed, err := s.Attempts().MarkPendingUnknown(ctx)
	noErr(t, err)
	if changed != 2 {
		t.Fatalf("mark pending unknown = %d, want 2", changed)
	}
	changed, err = s.Attempts().MarkPendingUnknown(ctx)
	noErr(t, err)
	if changed != 0 {
		t.Fatalf("mark pending unknown second = %d, want 0", changed)
	}
	got3, err := s.Attempts().GetAttempt(ctx, "at3")
	noErr(t, err)
	got5, err := s.Attempts().GetAttempt(ctx, "at5")
	noErr(t, err)
	got1, err := s.Attempts().GetAttempt(ctx, "at1")
	noErr(t, err)
	if got3.Status != "unknown" || got5.Status != "unknown" || got1.Status != "accepted" {
		t.Fatalf("statuses after mark unknown: %s %s %s", got3.Status, got5.Status, got1.Status)
	}
	if list, _ := s.Attempts().ListAttempts(ctx, domain.AttemptQuery{DraftID: "dr9", Limit: 10}); len(list) != 1 || list[0].FailedRecipients != nil || list[0].Frozen != nil {
		t.Fatalf("nil attempt fields = %+v", list)
	}

	noErr(t, s.Attempts().DeleteAttemptsByMailbox(ctx, "mb1"))
	_, err = s.Attempts().GetAttempt(ctx, "at1")
	wantNotFound(t, err)
	_, err = s.Attempts().GetAttempt(ctx, "at4")
	wantNotFound(t, err)
	_, err = s.Attempts().GetAttempt(ctx, "at5")
	noErr(t, err)
}

func testDestinationsRulesJobsLinks(t *testing.T, s *Store) {
	ctx := testCtx(t)

	// Destinations.
	d2 := &domain.Destination{
		ID: "dest2", Name: "Second", Kind: "webhook", Enabled: true,
		PrivacyMax: "mailbox", Endpoint: "https://hooks.example/second",
		CreatedAt: at(5), UpdatedAt: at(6),
	}
	d1 := &domain.Destination{
		ID: "dest1", Name: "First", Kind: "ntfy", Enabled: true,
		PrivacyMax: "subject", Endpoint: "https://ntfy.example", Topic: "mail",
		Priority: 3, TitleFormat: "New mail", ClickLink: true,
		SecretCiphertext: "secret-cipher", Fingerprint: "fp-1",
		CreatedAt: at(10), UpdatedAt: at(11),
	}
	noErr(t, s.Destinations().CreateDestination(ctx, d2))
	noErr(t, s.Destinations().CreateDestination(ctx, d1))
	err := s.Destinations().CreateDestination(ctx, d1)
	wantUniqueConflict(t, err)
	gotD1, err := s.Destinations().GetDestination(ctx, "dest1")
	noErr(t, err)
	if gotD1.Name != "First" || gotD1.Kind != "ntfy" || !gotD1.Enabled || gotD1.PrivacyMax != "subject" ||
		gotD1.Endpoint != "https://ntfy.example" || gotD1.Topic != "mail" || gotD1.Priority != 3 ||
		gotD1.TitleFormat != "New mail" || !gotD1.ClickLink || gotD1.SecretCiphertext != "secret-cipher" ||
		gotD1.Fingerprint != "fp-1" || !gotD1.HasSecret || !gotD1.HasToken {
		t.Fatalf("destination fields = %+v", gotD1)
	}
	_, err = s.Destinations().GetDestination(ctx, "missing")
	wantNotFound(t, err)
	listD, err := s.Destinations().ListDestinations(ctx)
	noErr(t, err)
	if len(listD) != 2 || listD[0].ID != "dest2" || listD[1].ID != "dest1" {
		t.Fatalf("destination order = %+v", listD)
	}
	updD1 := *gotD1
	updD1.Name = "First updated"
	updD1.Enabled = false
	updD1.SecretCiphertext = ""
	updD1.UpdatedAt = at(20)
	noErr(t, s.Destinations().UpdateDestination(ctx, &updD1))
	gotD1, err = s.Destinations().GetDestination(ctx, "dest1")
	noErr(t, err)
	if gotD1.Name != "First updated" || gotD1.Enabled || gotD1.HasSecret || gotD1.HasToken || gotD1.SecretCiphertext != "" {
		t.Fatalf("updated destination = %+v", gotD1)
	}
	missingD := updD1
	missingD.ID = "missing"
	err = s.Destinations().UpdateDestination(ctx, &missingD)
	wantNotFound(t, err)
	noErr(t, s.Destinations().DeleteDestination(ctx, "dest2"))
	noErr(t, s.Destinations().DeleteDestination(ctx, "dest2"))
	_, err = s.Destinations().GetDestination(ctx, "dest2")
	wantNotFound(t, err)

	// Rules.
	rB := &domain.Rule{
		ID: "rule_b", Position: 1, Enabled: true, MailboxID: "mb1",
		MatchFromAddresses: []string{"a@example.com"},
		MatchFromDomains:   []string{"example.com"},
		MatchListIDs:       []string{"list.example"},
		MatchSubject:       []string{"invoice"},
		Action:             "notify",
		Targets:            domain.RuleTargetsFromIDs([]string{"dest1"}),
		CreatedAt:          at(1), UpdatedAt: at(2),
	}
	rA := &domain.Rule{
		ID: "rule_a", Position: 1, Enabled: false, MailboxID: "",
		MatchFromAddresses: nil, MatchFromDomains: []string{},
		MatchListIDs: nil, MatchSubject: nil,
		Action: "mute", Targets: nil,
		CreatedAt: at(3), UpdatedAt: at(4),
	}
	r0 := &domain.Rule{
		ID: "rule_0", Position: 0, Enabled: true,
		MatchSubject: []string{"urgent"}, Action: "notify",
		Targets: domain.RuleTargetsFromIDs([]string{"dest1"}), CreatedAt: at(5), UpdatedAt: at(6),
	}
	for _, rule := range []*domain.Rule{rB, rA, r0} {
		noErr(t, s.Rules().CreateRule(ctx, rule))
	}
	err = s.Rules().CreateRule(ctx, rB)
	wantUniqueConflict(t, err)
	gotRule, err := s.Rules().GetRule(ctx, "rule_b")
	noErr(t, err)
	if !reflect.DeepEqual(gotRule, rB) {
		t.Fatalf("rule mismatch:\n got %+v\nwant %+v", gotRule, rB)
	}
	gotRuleA, err := s.Rules().GetRule(ctx, "rule_a")
	noErr(t, err)
	if gotRuleA.MatchFromAddresses != nil || gotRuleA.MatchFromDomains == nil || len(gotRuleA.MatchFromDomains) != 0 || gotRuleA.Targets != nil {
		t.Fatalf("rule nil/empty preservation: %+v", gotRuleA)
	}
	_, err = s.Rules().GetRule(ctx, "missing")
	wantNotFound(t, err)
	rules, err := s.Rules().ListRules(ctx)
	noErr(t, err)
	if len(rules) != 3 || rules[0].ID != "rule_0" || rules[1].ID != "rule_a" || rules[2].ID != "rule_b" {
		t.Fatalf("rules order = %+v", rules)
	}
	updRule := *gotRule
	updRule.Action = "mute"
	updRule.MatchSubject = []string{"receipt"}
	updRule.UpdatedAt = at(25)
	noErr(t, s.Rules().UpdateRule(ctx, &updRule))
	gotRule, err = s.Rules().GetRule(ctx, "rule_b")
	noErr(t, err)
	if !reflect.DeepEqual(gotRule, &updRule) {
		t.Fatalf("rule update = %+v", gotRule)
	}
	missingRule := updRule
	missingRule.ID = "missing"
	err = s.Rules().UpdateRule(ctx, &missingRule)
	wantNotFound(t, err)
	noErr(t, s.Rules().ReorderRules(ctx, []string{"rule_b", "rule_a", "rule_0"}))
	rules, err = s.Rules().ListRules(ctx)
	noErr(t, err)
	if len(rules) != 3 || rules[0].ID != "rule_b" || rules[0].Position != 0 ||
		rules[1].ID != "rule_a" || rules[1].Position != 1 ||
		rules[2].ID != "rule_0" || rules[2].Position != 2 {
		t.Fatalf("reordered rules = %+v", rules)
	}
	err = s.Rules().ReorderRules(ctx, []string{"rule_a", "missing"})
	wantNotFound(t, err)
	rules, err = s.Rules().ListRules(ctx)
	noErr(t, err)
	if rules[0].ID != "rule_b" || rules[1].ID != "rule_a" || rules[1].Position != 1 {
		t.Fatalf("reorder rollback failed: %+v", rules)
	}
	noErr(t, s.Rules().ReorderRules(ctx, nil))
	noErr(t, s.Rules().DeleteRule(ctx, "rule_a"))
	noErr(t, s.Rules().DeleteRule(ctx, "rule_a"))
	_, err = s.Rules().GetRule(ctx, "rule_a")
	wantNotFound(t, err)

	// Notification jobs.
	j1 := &domain.NotificationJob{
		ID: "j1", EventID: "ev1", DestinationID: "dest1", MailboxID: "mb1",
		MessageID: "m1", Status: "pending", Attempts: 1, MaxAttempts: 5,
		NextAttemptAt: at(100), AllowedFields: []string{"mailbox_label", "subject"},
		PrivacyLevel: "subject", Payload: json.RawMessage(`{"event":"ev1","v":1}`),
		EndpointHash: "hash-1", CreatedAt: at(10), UpdatedAt: at(11),
	}
	inserted, err := s.Jobs().CreateJob(ctx, j1)
	noErr(t, err)
	if !inserted {
		t.Fatal("first CreateJob inserted=false")
	}
	dupJob := *j1
	dupJob.ID = "j-dup"
	dupJob.PrivacyLevel = "generic"
	dupJob.CreatedAt = at(99)
	inserted, err = s.Jobs().CreateJob(ctx, &dupJob)
	noErr(t, err)
	if inserted {
		t.Fatal("duplicate CreateJob inserted=true")
	}
	_, err = s.Jobs().GetJob(ctx, "j-dup")
	wantNotFound(t, err)
	gotJ1, err := s.Jobs().GetJob(ctx, "j1")
	noErr(t, err)
	if !reflect.DeepEqual(gotJ1, j1) {
		t.Fatalf("job mismatch:\n got %+v\nwant %+v", gotJ1, j1)
	}
	_, err = s.Jobs().GetJob(ctx, "missing")
	wantNotFound(t, err)
	pkDup := &domain.NotificationJob{
		ID: "j1", EventID: "ev-pk", DestinationID: "dest1", MailboxID: "mb1",
		MessageID: "m-pk", Status: "pending", MaxAttempts: 1, CreatedAt: at(1), UpdatedAt: at(1),
	}
	_, err = s.Jobs().CreateJob(ctx, pkDup)
	wantUniqueConflict(t, err)

	j2 := &domain.NotificationJob{
		ID: "j2", EventID: "ev1", DestinationID: "dest2", MailboxID: "mb1",
		MessageID: "m1", Status: "pending", MaxAttempts: 5, NextAttemptAt: at(150),
		CreatedAt: at(12), UpdatedAt: at(12),
	}
	j3 := &domain.NotificationJob{
		ID: "j3", EventID: "ev2", DestinationID: "dest1", MailboxID: "mb1",
		MessageID: "m2", Status: "pending", MaxAttempts: 5, NextAttemptAt: at(50),
		CreatedAt: at(13), UpdatedAt: at(13),
	}
	j4 := &domain.NotificationJob{
		ID: "j4", EventID: "ev3", DestinationID: "dest1", MailboxID: "mb1",
		MessageID: "m3", Status: "sent", MaxAttempts: 5, NextAttemptAt: at(20),
		CreatedAt: at(14), UpdatedAt: at(14),
	}
	j5 := &domain.NotificationJob{
		ID: "j5", EventID: "ev4", DestinationID: "dest2", MailboxID: "mb2",
		MessageID: "m4", Status: "failed", Attempts: 5, MaxAttempts: 5,
		NextAttemptAt: at(30), CreatedAt: at(15), UpdatedAt: at(15),
	}
	j6 := &domain.NotificationJob{
		ID: "j6", EventID: "ev5", DestinationID: "dest2", MailboxID: "mb1",
		MessageID: "m5", Status: "pending", MaxAttempts: 5, NextAttemptAt: at(1000),
		CreatedAt: at(16), UpdatedAt: at(16),
	}
	j7 := &domain.NotificationJob{
		ID: "j7", EventID: "ev6", DestinationID: "dest2", MailboxID: "mb1",
		MessageID: "m6", Status: "pending", MaxAttempts: 5, NextAttemptAt: at(120),
		CreatedAt: at(17), UpdatedAt: at(17),
	}
	for _, j := range []*domain.NotificationJob{j2, j3, j4, j5, j6, j7} {
		ok, err := s.Jobs().CreateJob(ctx, j)
		noErr(t, err)
		if !ok {
			t.Fatalf("CreateJob %s inserted=false", j.ID)
		}
	}

	sending := *gotJ1
	sending.Status = "sending"
	sending.Attempts = 2
	sending.NextAttemptAt = at(300)
	sending.LastError = "timeout"
	sending.LastHTTPStatus = 504
	sending.UpdatedAt = at(35)
	noErr(t, s.Jobs().UpdateJob(ctx, &sending))
	gotJ1, err = s.Jobs().GetJob(ctx, "j1")
	noErr(t, err)
	if !reflect.DeepEqual(gotJ1, &sending) {
		t.Fatalf("updated job = %+v", gotJ1)
	}
	missingJob := sending
	missingJob.ID = "missing"
	err = s.Jobs().UpdateJob(ctx, &missingJob)
	wantNotFound(t, err)

	jobs, err := s.Jobs().ListJobs(ctx, domain.JobQuery{Limit: 10})
	noErr(t, err)
	if len(jobs) != 7 || jobs[0].ID != "j7" || jobs[6].ID != "j1" {
		t.Fatalf("jobs order = %+v", jobs)
	}
	jobs, err = s.Jobs().ListJobs(ctx, domain.JobQuery{MailboxID: "mb1", Limit: 10})
	noErr(t, err)
	if len(jobs) != 6 {
		t.Fatalf("mb1 jobs = %+v", jobs)
	}
	for _, j := range jobs {
		if j.MailboxID != "mb1" {
			t.Fatalf("mailbox filter leaked %+v", j)
		}
	}
	jobs, err = s.Jobs().ListJobs(ctx, domain.JobQuery{DestinationID: "dest1", Statuses: []string{"pending"}, Limit: 10})
	noErr(t, err)
	if len(jobs) != 1 || jobs[0].ID != "j3" {
		t.Fatalf("dest1 pending jobs = %+v", jobs)
	}
	jobs, err = s.Jobs().ListJobs(ctx, domain.JobQuery{Statuses: []string{"failed", "sent"}, Limit: 10})
	noErr(t, err)
	if len(jobs) != 2 || jobs[0].ID != "j5" || jobs[1].ID != "j4" {
		t.Fatalf("terminal jobs = %+v", jobs)
	}
	jobs, err = s.Jobs().ListJobs(ctx, domain.JobQuery{Limit: 2})
	noErr(t, err)
	if len(jobs) != 2 || jobs[0].ID != "j7" || jobs[1].ID != "j6" {
		t.Fatalf("limited jobs = %+v", jobs)
	}

	due, err := s.Jobs().ListDueJobs(ctx, at(200), 10)
	noErr(t, err)
	if len(due) != 3 || due[0].ID != "j3" || due[1].ID != "j7" || due[2].ID != "j2" {
		t.Fatalf("due jobs = %+v", due)
	}
	due, err = s.Jobs().ListDueJobs(ctx, at(120), 10)
	noErr(t, err)
	if len(due) != 2 || due[0].ID != "j3" || due[1].ID != "j7" {
		t.Fatalf("due jobs boundary = %+v", due)
	}
	due, err = s.Jobs().ListDueJobs(ctx, at(200), 1)
	noErr(t, err)
	if len(due) != 1 || due[0].ID != "j3" {
		t.Fatalf("limited due jobs = %+v", due)
	}

	canceled, err := s.Jobs().CancelJobsByDestination(ctx, "dest1", "destination removed")
	noErr(t, err)
	if canceled != 1 {
		t.Fatalf("canceled = %d, want 1", canceled)
	}
	gotJ3, err := s.Jobs().GetJob(ctx, "j3")
	noErr(t, err)
	if gotJ3.Status != "canceled" || gotJ3.LastError != "destination removed" || gotJ3.FinishedAt.IsZero() {
		t.Fatalf("canceled job = %+v", gotJ3)
	}
	gotJ1, _ = s.Jobs().GetJob(ctx, "j1")
	if gotJ1.Status != "sending" {
		t.Fatalf("sending job changed: %+v", gotJ1)
	}
	gotJ2, _ := s.Jobs().GetJob(ctx, "j2")
	if gotJ2.Status != "pending" {
		t.Fatalf("other destination job changed: %+v", gotJ2)
	}
	canceled, err = s.Jobs().CancelJobsByDestination(ctx, "dest1", "again")
	noErr(t, err)
	if canceled != 0 {
		t.Fatalf("second cancel = %d", canceled)
	}
	noErr(t, s.Jobs().DeleteJobsByMailbox(ctx, "mb2"))
	jobs, err = s.Jobs().ListJobs(ctx, domain.JobQuery{MailboxID: "mb2", Limit: 10})
	noErr(t, err)
	if jobs == nil || len(jobs) != 0 {
		t.Fatalf("mb2 jobs after delete = %#v", jobs)
	}

	// Notify links.
	l1 := &domain.NotifyLink{
		TokenHash: "h1", MailboxID: "mb1", MessageID: "m1", ProviderID: "p1",
		CreatedAt: at(10), ExpiresAt: at(100),
	}
	l2 := &domain.NotifyLink{
		TokenHash: "h2", MailboxID: "mb1", MessageID: "m2", ProviderID: "p2",
		CreatedAt: at(11), ExpiresAt: at(50),
	}
	l3 := &domain.NotifyLink{
		TokenHash: "h3", MailboxID: "mb2", MessageID: "m3", ProviderID: "p3",
		CreatedAt: at(12), ExpiresAt: at(200),
	}
	for _, l := range []*domain.NotifyLink{l1, l2, l3} {
		noErr(t, s.Links().CreateLink(ctx, l))
	}
	err = s.Links().CreateLink(ctx, l1)
	wantUniqueConflict(t, err)
	gotLink, err := s.Links().GetLink(ctx, "h1")
	noErr(t, err)
	if !reflect.DeepEqual(gotLink, l1) {
		t.Fatalf("link mismatch: %+v", gotLink)
	}
	_, err = s.Links().GetLink(ctx, "missing")
	wantNotFound(t, err)
	deleted, err := s.Links().DeleteExpiredLinks(ctx, at(50))
	noErr(t, err)
	if deleted != 1 {
		t.Fatalf("expired links = %d, want 1", deleted)
	}
	_, err = s.Links().GetLink(ctx, "h2")
	wantNotFound(t, err)
	_, err = s.Links().GetLink(ctx, "h1")
	noErr(t, err)
	noErr(t, s.Links().DeleteLinksByMailbox(ctx, "mb1"))
	_, err = s.Links().GetLink(ctx, "h1")
	wantNotFound(t, err)
	_, err = s.Links().GetLink(ctx, "h3")
	noErr(t, err)
	noErr(t, s.Links().DeleteLinksByMailbox(ctx, "missing"))
}

func TestUpdateDestinationIfUnchangedCAS(t *testing.T) {
	ctx := testCtx(t)
	s := openTestSQLite(t)
	d := &domain.Destination{
		ID: "dest-cas", Name: "Name", Kind: "webhook", Enabled: true,
		PrivacyMax: "mailbox", Endpoint: "https://hooks.example/cas",
		CreatedAt: at(1), UpdatedAt: at(1),
	}
	noErr(t, s.Destinations().CreateDestination(ctx, d))
	stale, err := s.Destinations().GetDestination(ctx, d.ID)
	noErr(t, err)
	fresh := *stale
	fresh.Name = "Winner"
	fresh.UpdatedAt = at(2)
	noErr(t, s.Destinations().UpdateDestinationIfUnchanged(ctx, &fresh, stale))
	// The stale snapshot must no longer match.
	loser := *stale
	loser.Name = "Loser"
	loser.UpdatedAt = at(3)
	if err := s.Destinations().UpdateDestinationIfUnchanged(ctx, &loser, stale); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale CAS err = %v, want ErrConflict", err)
	}
	got, err := s.Destinations().GetDestination(ctx, d.ID)
	noErr(t, err)
	if got.Name != "Winner" {
		t.Fatalf("name = %q, want Winner", got.Name)
	}
}
