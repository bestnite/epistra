package store

import (
	"errors"
	"reflect"
	"sync"
	"testing"

	"mail/internal/domain"
)

func testSessionsAndOAuth(t *testing.T, s *Store) {
	ctx := testCtx(t)
	sess1 := &domain.Session{
		ID: "sess1", TokenHash: "th1", CSRF: "csrf1", Kind: "web",
		UserAgent: "test-agent", CreatedAt: at(10), LastSeenAt: at(11),
		ExpiresAt: at(100), FreshUntil: at(50),
	}
	sess2 := &domain.Session{
		ID: "sess2", TokenHash: "th2", CSRF: "csrf2", Kind: "setup",
		UserAgent: "setup-agent", CreatedAt: at(20), LastSeenAt: at(21),
		ExpiresAt: at(60),
	}
	sess3 := &domain.Session{
		ID: "sess3", TokenHash: "th3", CSRF: "csrf3", Kind: "web",
		CreatedAt: at(30), LastSeenAt: at(31), ExpiresAt: at(200),
	}
	noErr(t, s.Sessions().CreateSession(ctx, sess1))
	noErr(t, s.Sessions().CreateSession(ctx, sess2))
	noErr(t, s.Sessions().CreateSession(ctx, sess3))
	err := s.Sessions().CreateSession(ctx, sess1)
	wantUniqueConflict(t, err)
	dupHash := *sess2
	dupHash.ID = "sess-dup"
	err = s.Sessions().CreateSession(ctx, &dupHash)
	wantUniqueConflict(t, err)

	got, err := s.Sessions().GetSession(ctx, "sess1")
	noErr(t, err)
	if !reflect.DeepEqual(got, sess1) {
		t.Fatalf("session mismatch:\n got %+v\nwant %+v", got, sess1)
	}
	got, err = s.Sessions().GetSessionByTokenHash(ctx, "th1")
	noErr(t, err)
	if !reflect.DeepEqual(got, sess1) {
		t.Fatalf("session by hash mismatch: %+v", got)
	}
	_, err = s.Sessions().GetSession(ctx, "missing")
	wantNotFound(t, err)
	_, err = s.Sessions().GetSessionByTokenHash(ctx, "missing")
	wantNotFound(t, err)

	upd := *sess1
	upd.CSRF = "csrf1b"
	upd.UserAgent = "new-agent"
	upd.LastSeenAt = at(40)
	upd.ExpiresAt = at(150)
	upd.FreshUntil = at(90)
	upd.RevokedAt = at(120)
	noErr(t, s.Sessions().UpdateSession(ctx, &upd))
	got, err = s.Sessions().GetSession(ctx, "sess1")
	noErr(t, err)
	if !reflect.DeepEqual(got, &upd) {
		t.Fatalf("updated session mismatch: %+v", got)
	}
	conflictUpd := *sess2
	conflictUpd.TokenHash = "th1"
	err = s.Sessions().UpdateSession(ctx, &conflictUpd)
	wantUniqueConflict(t, err)
	missing := upd
	missing.ID = "missing"
	err = s.Sessions().UpdateSession(ctx, &missing)
	wantNotFound(t, err)

	list, err := s.Sessions().ListSessions(ctx)
	noErr(t, err)
	if len(list) != 3 || list[0].ID != "sess3" || list[1].ID != "sess2" || list[2].ID != "sess1" {
		t.Fatalf("session order = %+v", list)
	}
	noErr(t, s.Sessions().DeleteSessionsByKind(ctx, "setup"))
	list, err = s.Sessions().ListSessions(ctx)
	noErr(t, err)
	if len(list) != 2 {
		t.Fatalf("sessions after kind delete = %+v", list)
	}
	noErr(t, s.Sessions().DeleteSession(ctx, "sess3"))
	noErr(t, s.Sessions().DeleteSession(ctx, "sess3"))
	_, err = s.Sessions().GetSession(ctx, "sess3")
	wantNotFound(t, err)

	sess4 := &domain.Session{
		ID: "sess4", TokenHash: "th4", CSRF: "csrf4", Kind: "web",
		CreatedAt: at(5), ExpiresAt: at(100),
	}
	sess5 := &domain.Session{
		ID: "sess5", TokenHash: "th5", CSRF: "csrf5", Kind: "web",
		CreatedAt: at(6), ExpiresAt: at(200),
	}
	noErr(t, s.Sessions().CreateSession(ctx, sess4))
	noErr(t, s.Sessions().CreateSession(ctx, sess5))
	deleted, err := s.Sessions().DeleteExpiredSessions(ctx, at(150))
	noErr(t, err)
	if deleted != 2 { // sess1 expires exactly at 150, sess4 at 100
		t.Fatalf("expired sessions = %d, want 2", deleted)
	}
	deleted, err = s.Sessions().DeleteExpiredSessions(ctx, at(150))
	noErr(t, err)
	if deleted != 0 {
		t.Fatalf("second expired sessions = %d", deleted)
	}
	list, _ = s.Sessions().ListSessions(ctx)
	if len(list) != 1 || list[0].ID != "sess5" {
		t.Fatalf("remaining sessions = %+v", list)
	}

	// OAuth states.
	os1 := &domain.OAuthState{
		StateHash: "state1", SessionID: "sess5", Provider: "gmail", MailboxID: "mb1",
		CodeVerifierEnc: "verifier-enc", RedirectURI: "https://mail.example/api/oauth/callback/gmail",
		CreatedAt: at(10), ExpiresAt: at(100),
	}
	noErr(t, s.OAuthStates().PutOAuthState(ctx, os1))
	consumed, err := s.OAuthStates().ConsumeOAuthState(ctx, "state1")
	noErr(t, err)
	if !reflect.DeepEqual(consumed, os1) {
		t.Fatalf("oauth state mismatch:\n got %+v\nwant %+v", consumed, os1)
	}
	_, err = s.OAuthStates().ConsumeOAuthState(ctx, "state1")
	wantNotFound(t, err)
	_, err = s.OAuthStates().ConsumeOAuthState(ctx, "missing")
	wantNotFound(t, err)

	updOAuth := *os1
	updOAuth.StateHash = "state2"
	updOAuth.RedirectURI = "https://mail.example/updated"
	updOAuth.CreatedAt = at(11)
	noErr(t, s.OAuthStates().PutOAuthState(ctx, &updOAuth))
	updOAuth.RedirectURI = "https://mail.example/overwritten"
	noErr(t, s.OAuthStates().PutOAuthState(ctx, &updOAuth))
	consumed, err = s.OAuthStates().ConsumeOAuthState(ctx, "state2")
	noErr(t, err)
	if consumed.RedirectURI != "https://mail.example/overwritten" {
		t.Fatalf("oauth put did not upsert: %+v", consumed)
	}

	exp1 := &domain.OAuthState{StateHash: "exp1", SessionID: "s", Provider: "graph", CodeVerifierEnc: "v", RedirectURI: "u", CreatedAt: at(1), ExpiresAt: at(50)}
	exp2 := &domain.OAuthState{StateHash: "exp2", SessionID: "s", Provider: "graph", CodeVerifierEnc: "v", RedirectURI: "u", CreatedAt: at(1), ExpiresAt: at(100)}
	exp3 := &domain.OAuthState{StateHash: "exp3", SessionID: "s", Provider: "graph", CodeVerifierEnc: "v", RedirectURI: "u", CreatedAt: at(1), ExpiresAt: at(150)}
	noErr(t, s.OAuthStates().PutOAuthState(ctx, exp1))
	noErr(t, s.OAuthStates().PutOAuthState(ctx, exp2))
	noErr(t, s.OAuthStates().PutOAuthState(ctx, exp3))
	deleted, err = s.OAuthStates().DeleteExpiredOAuthStates(ctx, at(100))
	noErr(t, err)
	if deleted != 2 {
		t.Fatalf("expired oauth states = %d, want 2", deleted)
	}
	_, err = s.OAuthStates().ConsumeOAuthState(ctx, "exp3")
	noErr(t, err)
}

func testUnsubscribeAndReceipts(t *testing.T, s *Store) {
	ctx := testCtx(t)

	_, err := s.Unsubscribes().GetUnsubscribeAttempt(ctx, "missing")
	wantNotFound(t, err)
	u1 := &domain.UnsubscribeAttempt{
		ID: "un1", MailboxID: "mb1", MessageID: "msg1", Method: "one_click",
		TargetHost: "list.example", Status: "pending", CreatedAt: at(10), UpdatedAt: at(11),
	}
	noErr(t, s.Unsubscribes().CreateUnsubscribeAttempt(ctx, u1))
	err = s.Unsubscribes().CreateUnsubscribeAttempt(ctx, u1)
	wantUniqueConflict(t, err)
	got, err := s.Unsubscribes().GetUnsubscribeAttempt(ctx, "un1")
	noErr(t, err)
	if !reflect.DeepEqual(got, u1) {
		t.Fatalf("unsubscribe mismatch:\n got %+v\nwant %+v", got, u1)
	}
	latest, err := s.Unsubscribes().LatestUnsubscribeAttempt(ctx, "mb1", "msg1", "one_click", "list.example")
	noErr(t, err)
	if !reflect.DeepEqual(latest, u1) {
		t.Fatalf("latest unsubscribe = %+v", latest)
	}
	u2 := &domain.UnsubscribeAttempt{
		ID: "un2", MailboxID: "mb1", MessageID: "msg1", Method: "one_click",
		TargetHost: "list.example", Status: "accepted", HTTPStatus: 200,
		CreatedAt: at(20), UpdatedAt: at(21),
	}
	u3 := &domain.UnsubscribeAttempt{
		ID: "un3", MailboxID: "mb1", MessageID: "msg1", Method: "https",
		TargetHost: "other.example", Status: "rejected", HTTPStatus: 400,
		Detail: "bad request", CreatedAt: at(15), UpdatedAt: at(16),
	}
	u4 := &domain.UnsubscribeAttempt{
		ID: "un4", MailboxID: "mb2", MessageID: "msg2", Method: "mailto",
		TargetHost: "list2.example", Status: "pending", CreatedAt: at(12), UpdatedAt: at(12),
	}
	for _, u := range []*domain.UnsubscribeAttempt{u2, u3, u4} {
		noErr(t, s.Unsubscribes().CreateUnsubscribeAttempt(ctx, u))
	}
	latest, err = s.Unsubscribes().LatestUnsubscribeAttempt(ctx, "mb1", "msg1", "one_click", "list.example")
	noErr(t, err)
	if latest.ID != "un2" {
		t.Fatalf("latest unsubscribe = %+v", latest)
	}
	_, err = s.Unsubscribes().LatestUnsubscribeAttempt(ctx, "mb1", "msg1", "one_click", "missing.example")
	wantNotFound(t, err)

	upd := *u1
	upd.Status = "unknown"
	upd.HTTPStatus = 504
	upd.Detail = "timeout"
	upd.UpdatedAt = at(30)
	noErr(t, s.Unsubscribes().UpdateUnsubscribeAttempt(ctx, &upd))
	got, err = s.Unsubscribes().GetUnsubscribeAttempt(ctx, "un1")
	noErr(t, err)
	if !reflect.DeepEqual(got, &upd) {
		t.Fatalf("updated unsubscribe = %+v", got)
	}
	missing := upd
	missing.ID = "missing"
	err = s.Unsubscribes().UpdateUnsubscribeAttempt(ctx, &missing)
	wantNotFound(t, err)

	list, err := s.Unsubscribes().ListUnsubscribeAttempts(ctx, "mb1", "msg1", 10)
	noErr(t, err)
	if len(list) != 3 || list[0].ID != "un2" || list[1].ID != "un3" || list[2].ID != "un1" {
		t.Fatalf("unsubscribe list = %+v", list)
	}
	list, err = s.Unsubscribes().ListUnsubscribeAttempts(ctx, "mb1", "msg1", 2)
	noErr(t, err)
	if len(list) != 2 || list[0].ID != "un2" || list[1].ID != "un3" {
		t.Fatalf("limited unsubscribe list = %+v", list)
	}
	list, err = s.Unsubscribes().ListUnsubscribeAttempts(ctx, "mb2", "", 10)
	noErr(t, err)
	if len(list) != 1 || list[0].ID != "un4" {
		t.Fatalf("mailbox unsubscribe list = %+v", list)
	}
	empty, err := s.Unsubscribes().ListUnsubscribeAttempts(ctx, "missing", "", 10)
	noErr(t, err)
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty unsubscribe list = %#v", empty)
	}

	u5 := &domain.UnsubscribeAttempt{
		ID: "un5", MailboxID: "mb1", MessageID: "msg3", Method: "one_click",
		TargetHost: "list3.example", Status: "pending", CreatedAt: at(18), UpdatedAt: at(18),
	}
	noErr(t, s.Unsubscribes().CreateUnsubscribeAttempt(ctx, u5))
	changed, err := s.Unsubscribes().MarkPendingUnsubscribeUnknown(ctx)
	noErr(t, err)
	if changed != 2 {
		t.Fatalf("mark pending unsubscribe unknown = %d, want 2", changed)
	}
	changed, err = s.Unsubscribes().MarkPendingUnsubscribeUnknown(ctx)
	noErr(t, err)
	if changed != 0 {
		t.Fatalf("second mark pending unsubscribe unknown = %d", changed)
	}
	got4, err := s.Unsubscribes().GetUnsubscribeAttempt(ctx, "un4")
	noErr(t, err)
	got2, err := s.Unsubscribes().GetUnsubscribeAttempt(ctx, "un2")
	noErr(t, err)
	if got4.Status != "unknown" || got2.Status != "accepted" {
		t.Fatalf("unsubscribe statuses: %s %s", got4.Status, got2.Status)
	}
	noErr(t, s.Unsubscribes().DeleteUnsubscribeAttemptsByMailbox(ctx, "mb1"))
	noErr(t, s.Unsubscribes().DeleteUnsubscribeAttemptsByMailbox(ctx, "mb1"))
	_, err = s.Unsubscribes().GetUnsubscribeAttempt(ctx, "un1")
	wantNotFound(t, err)
	_, err = s.Unsubscribes().GetUnsubscribeAttempt(ctx, "un4")
	noErr(t, err)

	// Receipts.
	r1 := &domain.ReceiptRecord{
		ID: "rec1", MailboxID: "mb1", MessageID: "msg1", Recipient: "r1@example.com",
		Status: "pending", CreatedAt: at(10), UpdatedAt: at(11),
	}
	inserted, existing, err := s.Receipts().ClaimReceipt(ctx, r1)
	noErr(t, err)
	if !inserted || existing != nil {
		t.Fatalf("first claim receipt inserted=%v existing=%v", inserted, existing)
	}
	dup := &domain.ReceiptRecord{
		ID: "rec-dup", MailboxID: "mb1", MessageID: "msg1", Recipient: "r1@example.com",
		Status: "failed", Detail: "changed", CreatedAt: at(99), UpdatedAt: at(99),
	}
	inserted, existing, err = s.Receipts().ClaimReceipt(ctx, dup)
	noErr(t, err)
	if inserted || existing == nil || !reflect.DeepEqual(existing, r1) {
		t.Fatalf("duplicate receipt claim inserted=%v existing=%+v", inserted, existing)
	}
	_, _, err = s.Receipts().ClaimReceipt(ctx, &domain.ReceiptRecord{
		ID: "rec1", MailboxID: "mb1", MessageID: "msg2", Recipient: "other@example.com",
		Status: "pending", CreatedAt: at(1), UpdatedAt: at(1),
	})
	wantUniqueConflict(t, err)

	r3 := &domain.ReceiptRecord{
		ID: "rec3", MailboxID: "mb1", MessageID: "msg1", Recipient: "r3@example.com",
		Status: "pending", CreatedAt: at(12), UpdatedAt: at(12),
	}
	noErr(t, func() error {
		_, _, err := s.Receipts().ClaimReceipt(ctx, r3)
		return err
	}())
	r2 := &domain.ReceiptRecord{
		ID: "rec2", MailboxID: "mb1", MessageID: "msg2", Recipient: "r2@example.com",
		Status: "pending", CreatedAt: at(13), UpdatedAt: at(13),
	}
	noErr(t, func() error {
		_, _, err := s.Receipts().ClaimReceipt(ctx, r2)
		return err
	}())

	updR := *r1
	updR.Status = "sent"
	updR.AttemptID = "at1"
	updR.Detail = "delivered"
	updR.UpdatedAt = at(20)
	noErr(t, s.Receipts().UpdateReceipt(ctx, &updR))
	recs, err := s.Receipts().ListReceiptsForMessage(ctx, "mb1", "msg1")
	noErr(t, err)
	if len(recs) != 2 || recs[0].ID != "rec1" || recs[1].ID != "rec3" || recs[0].Status != "sent" {
		t.Fatalf("receipts list = %+v", recs)
	}
	missingR := updR
	missingR.ID = "missing"
	err = s.Receipts().UpdateReceipt(ctx, &missingR)
	wantNotFound(t, err)
	conflictR := *r2
	conflictR.MessageID = "msg1"
	conflictR.Recipient = "r3@example.com"
	err = s.Receipts().UpdateReceipt(ctx, &conflictR)
	wantUniqueConflict(t, err)
	emptyRecs, err := s.Receipts().ListReceiptsForMessage(ctx, "mb1", "no-such-message")
	noErr(t, err)
	if emptyRecs == nil || len(emptyRecs) != 0 {
		t.Fatalf("empty receipts = %#v", emptyRecs)
	}
	noErr(t, s.Receipts().DeleteReceiptsByMailbox(ctx, "mb1"))
	recs, err = s.Receipts().ListReceiptsForMessage(ctx, "mb1", "msg1")
	noErr(t, err)
	if len(recs) != 0 {
		t.Fatalf("receipts after delete = %+v", recs)
	}
	inserted, existing, err = s.Receipts().ClaimReceipt(ctx, r1)
	noErr(t, err)
	if !inserted || existing != nil {
		t.Fatalf("receipt reclaim inserted=%v existing=%v", inserted, existing)
	}
}

func testStats(t *testing.T, s *Store) {
	ctx := testCtx(t)
	empty, err := s.Stats().CacheStats(ctx)
	noErr(t, err)
	if !reflect.DeepEqual(empty, domain.CacheStats{}) {
		t.Fatalf("initial stats = %+v", empty)
	}
	for _, id := range []string{"mb1", "mb2"} {
		noErr(t, s.Mailboxes().CreateMailbox(ctx, &domain.Mailbox{
			ID: id, Name: id, Provider: domain.ProviderIMAP, Email: id + "@example.com",
			State: domain.MailboxActive, CreatedAt: at(1), UpdatedAt: at(1),
		}))
	}
	noErr(t, s.Messages().UpsertMessages(ctx, []domain.MessageMeta{
		{MailboxID: "mb1", ProviderID: "p1", Subject: "one", Size: 100, ReceivedAt: at(10)},
		{MailboxID: "mb2", ProviderID: "p2", Subject: "two", Size: 250, ReceivedAt: at(11)},
	}))
	noErr(t, s.Drafts().CreateDraft(ctx, &domain.Draft{ID: "d1", MailboxID: "mb1", Version: 1, Mode: "rich", Status: "draft", CreatedAt: at(1), UpdatedAt: at(1)}))
	noErr(t, s.Drafts().CreateDraft(ctx, &domain.Draft{ID: "d2", MailboxID: "mb2", Version: 1, Mode: "plain", Status: "draft", CreatedAt: at(2), UpdatedAt: at(2)}))
	noErr(t, s.Uploads().CreateUpload(ctx, &domain.Upload{ID: "u1", MailboxID: "mb1", Filename: "a", ContentType: "text/plain", Size: 10, CreatedAt: at(1), UpdatedAt: at(1)}))
	noErr(t, s.Uploads().CreateUpload(ctx, &domain.Upload{ID: "u2", MailboxID: "mb2", Filename: "b", ContentType: "text/plain", Size: 20, CreatedAt: at(2), UpdatedAt: at(2)}))
	for _, j := range []*domain.NotificationJob{
		{ID: "j1", EventID: "e1", DestinationID: "dest1", MailboxID: "mb1", MessageID: "m1", Status: "pending", CreatedAt: at(1), UpdatedAt: at(1)},
		{ID: "j2", EventID: "e2", DestinationID: "dest2", MailboxID: "mb1", MessageID: "m1", Status: "pending", CreatedAt: at(2), UpdatedAt: at(2)},
		{ID: "j3", EventID: "e3", DestinationID: "dest1", MailboxID: "mb1", MessageID: "m1", Status: "failed", CreatedAt: at(3), UpdatedAt: at(3)},
		{ID: "j4", EventID: "e4", DestinationID: "dest1", MailboxID: "mb1", MessageID: "m1", Status: "sent", CreatedAt: at(4), UpdatedAt: at(4)},
		{ID: "j5", EventID: "e5", DestinationID: "dest1", MailboxID: "mb1", MessageID: "m1", Status: "canceled", CreatedAt: at(5), UpdatedAt: at(5)},
	} {
		inserted, err := s.Jobs().CreateJob(ctx, j)
		noErr(t, err)
		if !inserted {
			t.Fatalf("stats job %s not inserted", j.ID)
		}
	}
	for _, a := range []*domain.SendAttempt{
		{ID: "a1", MailboxID: "mb1", DraftID: "d1", DraftVersion: 1, IdempotencyKey: "k1", Status: "pending", CreatedAt: at(1), UpdatedAt: at(1)},
		{ID: "a2", MailboxID: "mb1", DraftID: "d1", DraftVersion: 2, IdempotencyKey: "k2", Status: "unknown", CreatedAt: at(2), UpdatedAt: at(2)},
		{ID: "a3", MailboxID: "mb1", DraftID: "d1", DraftVersion: 3, IdempotencyKey: "k3", Status: "accepted", CreatedAt: at(3), UpdatedAt: at(3)},
		{ID: "a4", MailboxID: "mb2", DraftID: "d2", DraftVersion: 1, IdempotencyKey: "k4", Status: "rejected", CreatedAt: at(4), UpdatedAt: at(4)},
		{ID: "a5", MailboxID: "mb2", DraftID: "d2", DraftVersion: 2, IdempotencyKey: "k5", Status: "pending", CreatedAt: at(5), UpdatedAt: at(5)},
	} {
		noErr(t, s.Attempts().CreateAttempt(ctx, a))
	}
	want := domain.CacheStats{
		Messages: 2, MessageBytes: 350, Mailboxes: 2, Drafts: 2,
		Uploads: 2, UploadBytes: 30, PendingJobs: 2, FailedJobs: 1,
		UnresolvedAug: 3,
	}
	got, err := s.Stats().CacheStats(ctx)
	noErr(t, err)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stats = %+v, want %+v", got, want)
	}
}

func testConcurrency(t *testing.T, s *Store) {
	ctx := testCtx(t)

	// Concurrent optimistic draft updates: exactly one wins.
	draft := &domain.Draft{
		ID: "cd", MailboxID: "mb1", Version: 1, Mode: "rich", Subject: "initial",
		Status: "draft", CreatedAt: at(1), UpdatedAt: at(1),
	}
	noErr(t, s.Drafts().CreateDraft(ctx, draft))
	updates := []*domain.Draft{
		{ID: "cd", MailboxID: "mb1", Version: 2, Mode: "rich", Subject: "one", Status: "draft", CreatedAt: at(1), UpdatedAt: at(2)},
		{ID: "cd", MailboxID: "mb1", Version: 2, Mode: "rich", Subject: "two", Status: "draft", CreatedAt: at(1), UpdatedAt: at(2)},
	}
	start := make(chan struct{})
	errs := make([]error, len(updates))
	var wg sync.WaitGroup
	for i := range updates {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = s.Drafts().UpdateDraft(ctx, updates[i], 1)
		}(i)
	}
	close(start)
	wg.Wait()
	wins, conflicts := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, domain.ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected draft update error: %v", err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("draft concurrency wins=%d conflicts=%d errs=%v", wins, conflicts, errs)
	}
	gotDraft, err := s.Drafts().GetDraft(ctx, "cd")
	noErr(t, err)
	if gotDraft.Version != 2 || (gotDraft.Subject != "one" && gotDraft.Subject != "two") {
		t.Fatalf("winning draft = %+v", gotDraft)
	}

	// Concurrent pending attempts for one revision: one wins.
	attempts := []*domain.SendAttempt{
		{ID: "ca1", MailboxID: "mb1", DraftID: "cd", DraftVersion: 1, IdempotencyKey: "ck1", Status: "pending", CreatedAt: at(10), UpdatedAt: at(10)},
		{ID: "ca2", MailboxID: "mb1", DraftID: "cd", DraftVersion: 1, IdempotencyKey: "ck2", Status: "pending", CreatedAt: at(10), UpdatedAt: at(10)},
	}
	start = make(chan struct{})
	errs = make([]error, len(attempts))
	for i := range attempts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = s.Attempts().CreateAttempt(ctx, attempts[i])
		}(i)
	}
	close(start)
	wg.Wait()
	wins, conflicts = 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, domain.ErrConflict):
			conflicts++
		default:
			t.Fatalf("unexpected attempt create error: %v", err)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("attempt concurrency wins=%d conflicts=%d errs=%v", wins, conflicts, errs)
	}
	if _, err := s.Attempts().GetPendingAttemptForRevision(ctx, "cd", 1); err != nil {
		t.Fatalf("pending attempt missing: %v", err)
	}

	// Concurrent arrival claims.
	arrivals := []*domain.ArrivalRecord{
		{ID: "ca-a1", MailboxID: "mb1", ProviderID: "dup-provider", Kind: "arrival", Decision: "notified", RecordedAt: at(1)},
		{ID: "ca-a2", MailboxID: "mb1", ProviderID: "dup-provider", Kind: "arrival", Decision: "muted", RecordedAt: at(1)},
	}
	start = make(chan struct{})
	arrErr := make([]error, 2)
	arrInserted := make([]bool, 2)
	arrExisting := make([]*domain.ArrivalRecord, 2)
	for i := range arrivals {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			arrInserted[i], arrExisting[i], arrErr[i] = s.Arrivals().ClaimArrival(ctx, arrivals[i])
		}(i)
	}
	close(start)
	wg.Wait()
	ins, dupCount := 0, 0
	for i := 0; i < 2; i++ {
		noErr(t, arrErr[i])
		if arrInserted[i] {
			ins++
			if arrExisting[i] != nil {
				t.Fatalf("winner returned existing %+v", arrExisting[i])
			}
		} else {
			dupCount++
			if arrExisting[i] == nil || arrExisting[i].ProviderID != "dup-provider" {
				t.Fatalf("loser missing existing: %+v", arrExisting[i])
			}
		}
	}
	if ins != 1 || dupCount != 1 {
		t.Fatalf("arrival concurrency inserted=%d duplicate=%d", ins, dupCount)
	}

	// Concurrent job creation dedupe.
	jobs := []*domain.NotificationJob{
		{ID: "cj1", EventID: "ce", DestinationID: "cdest", MailboxID: "mb1", MessageID: "m", Status: "pending", CreatedAt: at(1), UpdatedAt: at(1)},
		{ID: "cj2", EventID: "ce", DestinationID: "cdest", MailboxID: "mb1", MessageID: "m", Status: "pending", CreatedAt: at(1), UpdatedAt: at(1)},
	}
	start = make(chan struct{})
	jobErr := make([]error, 2)
	jobInserted := make([]bool, 2)
	for i := range jobs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			jobInserted[i], jobErr[i] = s.Jobs().CreateJob(ctx, jobs[i])
		}(i)
	}
	close(start)
	wg.Wait()
	ins, dupCount = 0, 0
	for i := 0; i < 2; i++ {
		noErr(t, jobErr[i])
		if jobInserted[i] {
			ins++
		} else {
			dupCount++
		}
	}
	if ins != 1 || dupCount != 1 {
		t.Fatalf("job concurrency inserted=%d duplicate=%d", ins, dupCount)
	}
	jobList, err := s.Jobs().ListJobs(ctx, domain.JobQuery{DestinationID: "cdest", Limit: 10})
	noErr(t, err)
	if len(jobList) != 1 {
		t.Fatalf("duplicate jobs persisted: %+v", jobList)
	}

	// Concurrent receipt claims.
	receipts := []*domain.ReceiptRecord{
		{ID: "cr1", MailboxID: "mb1", MessageID: "rm", Recipient: "r@example.com", Status: "pending", CreatedAt: at(1), UpdatedAt: at(1)},
		{ID: "cr2", MailboxID: "mb1", MessageID: "rm", Recipient: "r@example.com", Status: "pending", CreatedAt: at(1), UpdatedAt: at(1)},
	}
	start = make(chan struct{})
	recErr := make([]error, 2)
	recInserted := make([]bool, 2)
	recExisting := make([]*domain.ReceiptRecord, 2)
	for i := range receipts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			recInserted[i], recExisting[i], recErr[i] = s.Receipts().ClaimReceipt(ctx, receipts[i])
		}(i)
	}
	close(start)
	wg.Wait()
	ins, dupCount = 0, 0
	for i := 0; i < 2; i++ {
		noErr(t, recErr[i])
		if recInserted[i] {
			ins++
		} else {
			dupCount++
			if recExisting[i] == nil || recExisting[i].Recipient != "r@example.com" {
				t.Fatalf("receipt loser existing = %+v", recExisting[i])
			}
		}
	}
	if ins != 1 || dupCount != 1 {
		t.Fatalf("receipt concurrency inserted=%d duplicate=%d", ins, dupCount)
	}

	// Concurrent OAuth state consumption: one consumes, one gets not found.
	state := &domain.OAuthState{
		StateHash: "consume-race", SessionID: "s", Provider: "gmail",
		CodeVerifierEnc: "v", RedirectURI: "u", CreatedAt: at(1), ExpiresAt: at(10),
	}
	noErr(t, s.OAuthStates().PutOAuthState(ctx, state))
	start = make(chan struct{})
	consumeErr := make([]error, 2)
	consumed := make([]*domain.OAuthState, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			consumed[i], consumeErr[i] = s.OAuthStates().ConsumeOAuthState(ctx, "consume-race")
		}(i)
	}
	close(start)
	wg.Wait()
	successes, notFounds := 0, 0
	for i := 0; i < 2; i++ {
		switch {
		case consumeErr[i] == nil:
			successes++
			if consumed[i] == nil || consumed[i].StateHash != "consume-race" {
				t.Fatalf("consumed state = %+v", consumed[i])
			}
		case errors.Is(consumeErr[i], domain.ErrNotFound):
			notFounds++
		default:
			t.Fatalf("unexpected consume error: %v", consumeErr[i])
		}
	}
	if successes != 1 || notFounds != 1 {
		t.Fatalf("oauth consume race successes=%d notFound=%d errs=%v", successes, notFounds, consumeErr)
	}
}
