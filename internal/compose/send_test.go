package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"mail/internal/domain"
)

func newSimpleDraft(t *testing.T, env *testEnv, mailboxID string, withAttachment bool) *domain.Draft {
	t.Helper()
	in := DraftInput{
		MailboxID: mailboxID,
		Mode:      ModeRich,
		Subject:   "Send test",
		To:        []domain.Address{{Name: "Alice", Email: "alice@example.com"}},
		Cc:        []domain.Address{{Email: "cc@example.com"}},
		Bcc:       []domain.Address{{Email: "bcc@example.com"}},
		BodyHTML:  "<p>Hello <strong>world</strong></p>",
	}
	if withAttachment {
		u := uploadBytes(t, env, mailboxID, []byte("attachment body"), "note.txt", "text/plain", false)
		in.AttachmentIDs = []string{u.ID}
	}
	d, err := env.svc.CreateDraft(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestSendDraftAcceptedIdempotentAndConflict(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	p := &fakeProvider{sendFn: func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
		return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov_42"}, nil
	}}
	env.providers.set("mb1", p)

	img := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "inline.png", "image/png", true)
	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Subject:   "Accepted",
		To:        []domain.Address{{Name: "Alice", Email: "alice@example.com"}},
		Cc:        []domain.Address{{Email: "cc@example.com"}},
		Bcc:       []domain.Address{{Email: "bcc@example.com"}},
		BodyHTML:  `<p>Hello <img data-upload-id="` + img.ID + `" alt="Pic"></p>`,
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := env.svc.SendDraft(ctx, d.ID, 1, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if attempt.Status != AttemptAccepted || attempt.ProviderMessageID != "prov_42" || attempt.RetryOf != "" {
		t.Fatalf("attempt = %+v", attempt)
	}
	if attempt.DraftID != d.ID || attempt.DraftVersion != 1 || attempt.IdempotencyKey != "key-1" || attempt.MailboxID != "mb1" {
		t.Fatalf("attempt linkage = %+v", attempt)
	}
	if len(attempt.FrozenUploadIDs) != 1 || attempt.FrozenUploadIDs[0] != img.ID {
		t.Fatalf("frozen upload ids = %+v", attempt.FrozenUploadIDs)
	}
	if len(attempt.Recipients) != 3 {
		t.Fatalf("synthesized recipient outcomes = %+v", attempt.Recipients)
	}
	for _, r := range attempt.Recipients {
		if r.Status != "accepted" {
			t.Fatalf("recipient outcome = %+v", r)
		}
	}
	if len(p.sends()) != 1 {
		t.Fatalf("provider sends = %d", len(p.sends()))
	}
	sent := p.sends()[0].msg
	if len(sent.Bcc) != 1 || sent.Bcc[0].Email != "bcc@example.com" {
		t.Fatalf("Bcc not handed to provider envelope: %+v", sent.Bcc)
	}
	if rawContainsHeader(string(sent.Raw), "Bcc") || strings.Contains(string(sent.Raw), "bcc@example.com") {
		t.Fatalf("Bcc leaked into raw headers")
	}

	// Frozen JSON carries raw base64, sender, recipients, Bcc, upload IDs.
	var frozen FrozenMessage
	if err := json.Unmarshal(attempt.Frozen, &frozen); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(frozen.Raw, sent.Raw) || frozen.MailboxID != "mb1" || len(frozen.Bcc) != 1 || frozen.MessageID == "" || frozen.From.Email != "me@example.org" {
		t.Fatalf("frozen snapshot wrong: %+v", frozen)
	}
	if sent.MessageID != frozen.MessageID {
		t.Fatalf("OutgoingMessage.MessageID = %q, frozen %q", sent.MessageID, frozen.MessageID)
	}

	// Draft is marked sent without a version bump and excluded from lists.
	after, _, err := env.svc.GetDraft(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != StatusSent || after.Version != 1 {
		t.Fatalf("draft after accept = %+v", after)
	}
	list, _ := env.svc.ListDrafts(ctx, "mb1")
	if len(list) != 0 {
		t.Fatalf("sent draft still listed: %+v", list)
	}
	// Read-only edit of sent draft conflicts with current stored draft.
	if _, err := env.svc.UpdateDraft(ctx, d.ID, 1, DraftInput{Subject: "edit"}); err == nil {
		t.Fatal("expected update of sent draft to conflict")
	}

	// Same key returns the same attempt and never contacts provider again.
	again, err := env.svc.SendDraft(ctx, d.ID, 1, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != attempt.ID || again.Status != AttemptAccepted {
		t.Fatalf("idempotent replay returned %+v", again)
	}
	if len(p.sends()) != 1 {
		t.Fatalf("provider contacted twice on replay: %d", len(p.sends()))
	}

	// Different key for the same revision conflicts with the terminal attempt.
	_, err = env.svc.SendDraft(ctx, d.ID, 1, "key-2")
	var sc *SendConflictError
	if !errors.As(err, &sc) {
		t.Fatalf("err = %v, want SendConflictError", err)
	}
	if sc.Code != SendConflictRevisionAlreadyAttempted || !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("conflict = %+v", sc)
	}
	if sc.Attempt == nil || sc.Attempt.ID != attempt.ID {
		t.Fatalf("conflict attempt = %+v", sc.Attempt)
	}
	if len(p.sends()) != 1 {
		t.Fatal("conflicting key contacted provider")
	}

	// Accepted attempts cannot be retried.
	_, err = env.svc.RetryAttempt(ctx, attempt.ID, "retry-1", true)
	if !errors.As(err, &sc) || sc.Code != SendConflictAttemptAccepted {
		t.Fatalf("retry accepted err = %v", err)
	}
	if len(p.sends()) != 1 {
		t.Fatal("retry accepted contacted provider")
	}

	// Stored attempt and lookup helpers.
	got, err := env.svc.GetAttempt(ctx, attempt.ID)
	if err != nil || got.Status != AttemptAccepted || got.ProviderMessageID != "prov_42" {
		t.Fatalf("GetAttempt = %+v err=%v", got, err)
	}
	listAttempts, err := env.svc.ListAttempts(ctx, domain.AttemptQuery{DraftID: d.ID})
	if err != nil || len(listAttempts) != 1 {
		t.Fatalf("ListAttempts = %+v err=%v", listAttempts, err)
	}
	if _, err := env.svc.GetAttempt(ctx, "att_missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing attempt err = %v", err)
	}
}

func TestSendDraftConflictsAndValidation(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	p := &fakeProvider{}
	env.providers.set("mb1", p)
	d := newSimpleDraft(t, env, "mb1", false)

	// Idempotency key required.
	if _, err := env.svc.SendDraft(ctx, d.ID, 1, ""); err == nil || findFieldError(t, err, "idempotencyKey") == nil {
		t.Fatalf("empty key err = %v", err)
	}
	// Version mismatch is a draft conflict carrying current draft.
	_, err := env.svc.SendDraft(ctx, d.ID, 99, "k-version")
	var dc *DraftConflictError
	if !errors.As(err, &dc) || dc.Current == nil || dc.Current.Version != 1 {
		t.Fatalf("version conflict err = %v", err)
	}
	if len(env.store.attempts) != 0 {
		t.Fatal("version conflict created an attempt")
	}

	// Pending attempt for same revision blocks a different key.
	pending := &domain.SendAttempt{
		ID: "att_pending1", MailboxID: "mb1", DraftID: d.ID, DraftVersion: 1,
		IdempotencyKey: "k-pending", Status: AttemptPending,
		CreatedAt: env.now, UpdatedAt: env.now,
	}
	if err := env.store.Attempts().CreateAttempt(ctx, pending); err != nil {
		t.Fatal(err)
	}
	_, err = env.svc.SendDraft(ctx, d.ID, 1, "k-other")
	var sc *SendConflictError
	if !errors.As(err, &sc) || sc.Code != SendConflictInProgress || sc.Attempt == nil || sc.Attempt.ID != pending.ID {
		t.Fatalf("pending conflict err = %v", err)
	}
	if len(p.sends()) != 0 {
		t.Fatal("pending conflict called provider")
	}
	// Same key as pending is idempotent and returns the pending attempt.
	same, err := env.svc.SendDraft(ctx, d.ID, 1, "k-pending")
	if err != nil || same.ID != pending.ID || same.Status != AttemptPending {
		t.Fatalf("idempotent pending replay = %+v err=%v", same, err)
	}

	// Draft without recipients: save allowed, send rejected with validation error.
	empty, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModeRich, BodyHTML: "<p>x</p>"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.svc.SendDraft(ctx, empty.ID, 1, "k-empty")
	if err == nil || findFieldError(t, err, "to") == nil {
		t.Fatalf("no recipient err = %v, want validation on to", err)
	}
	if len(env.store.attempts) != 1 { // only the manually inserted pending one
		t.Fatalf("validation created attempt: %d", len(env.store.attempts))
	}

	// Pending/missing upload references block send.
	d2 := newSimpleDraft(t, env, "mb1", false)
	// Simulate a stored draft whose HTML references an upload that does not exist.
	d2.BodyHTML = `<p><img data-upload-id="upl_missing" alt="x"></p>`
	if err := env.store.UpdateDraft(ctx, d2, d2.Version); err != nil {
		t.Fatal(err)
	}
	_, err = env.svc.SendDraft(ctx, d2.ID, 1, "k-pending-upload")
	var ure *UploadRefError
	if !errors.As(err, &ure) || !errors.Is(err, ErrUploadPending) {
		t.Fatalf("pending upload err = %v", err)
	}
	if len(env.store.attempts) != 1 {
		t.Fatal("pending upload created attempt")
	}

	// Missing file blocks send.
	att := uploadBytes(t, env, "mb1", []byte("data"), "f.txt", "text/plain", false)
	d3, _ := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1", To: []domain.Address{{Email: "a@example.com"}}, BodyText: "x", Mode: ModePlain, AttachmentIDs: []string{att.ID},
	})
	if err := env.files.Delete(att.StorageKey); err != nil {
		t.Fatal(err)
	}
	_, err = env.svc.SendDraft(ctx, d3.ID, 1, "k-missing-file")
	if !errors.As(err, &ure) || !errors.Is(err, ErrUploadMissing) {
		t.Fatalf("missing file err = %v", err)
	}
	if len(env.store.attempts) != 1 {
		t.Fatal("missing file created attempt")
	}
}

func TestSendDraftProviderStatuses(t *testing.T) {
	ctx := context.Background()

	t.Run("partial then retry failed recipients", func(t *testing.T) {
		env := newTestEnv(t)
		env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderIMAP)
		calls := 0
		var lastDirect []string
		p := &fakeProvider{}
		p.sendFn = func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
			calls++
			lastDirect = append([]string(nil), msg.DirectTo...)
			if calls == 1 {
				return domain.SendResult{
					Status:            domain.SendPartial,
					ProviderMessageID: "prov-partial",
					FailedRecipients:  map[string]string{"bob@example.com": "550 mailbox unavailable"},
					RecipientOutcomes: []domain.SendRecipientOutcome{
						{Address: "alice@example.com", Status: "accepted"},
						{Address: "bob@example.com", Status: "rejected", Reason: "550 mailbox unavailable"},
					},
					Warning: "partial_acceptance",
				}, nil
			}
			return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov-retry"}, nil
		}
		env.providers.set("mb1", p)
		d, err := env.svc.CreateDraft(ctx, DraftInput{
			MailboxID: "mb1",
			Subject:   "Partial",
			To:        []domain.Address{{Email: "alice@example.com"}},
			Cc:        []domain.Address{{Email: "bob@example.com"}},
			BodyHTML:  "<p>hi</p>",
		})
		if err != nil {
			t.Fatal(err)
		}
		a1, err := env.svc.SendDraft(ctx, d.ID, 1, "key-partial")
		if err != nil {
			t.Fatal(err)
		}
		if a1.Status != AttemptPartial || a1.ProviderMessageID != "prov-partial" || a1.Warning != "partial_acceptance" || a1.FailedRecipients["bob@example.com"] != "550 mailbox unavailable" {
			t.Fatalf("partial attempt = %+v", a1)
		}
		if len(a1.Recipients) != 2 {
			t.Fatalf("recipient outcomes = %+v", a1.Recipients)
		}
		// Draft stays available at the same version.
		after, _, _ := env.svc.GetDraft(ctx, d.ID)
		if after.Status != StatusDraft || after.Version != 1 {
			t.Fatalf("draft after partial = %+v", after)
		}
		// A different key for the same revision cannot resend automatically.
		_, err = env.svc.SendDraft(ctx, d.ID, 1, "key-other")
		var sc *SendConflictError
		if !errors.As(err, &sc) || sc.Code != SendConflictRevisionAlreadyAttempted || sc.Attempt == nil || sc.Attempt.ID != a1.ID {
			t.Fatalf("terminal conflict err = %v", err)
		}
		if calls != 1 {
			t.Fatalf("calls after conflict = %d", calls)
		}

		// Explicit retry: only failed recipients via DirectTo.
		a2, err := env.svc.RetryAttempt(ctx, a1.ID, "retry-partial", false)
		if err != nil {
			t.Fatal(err)
		}
		if a2.RetryOf != a1.ID || a2.Status != AttemptAccepted || a2.ProviderMessageID != "prov-retry" || calls != 2 {
			t.Fatalf("retry attempt = %+v calls=%d", a2, calls)
		}
		if len(lastDirect) != 1 || lastDirect[0] != "bob@example.com" {
			t.Fatalf("partial retry DirectTo = %+v", lastDirect)
		}
		var rf FrozenMessage
		if err := json.Unmarshal(a2.Frozen, &rf); err != nil {
			t.Fatal(err)
		}
		if len(rf.DirectTo) != 1 || rf.DirectTo[0] != "bob@example.com" {
			t.Fatalf("frozen retry DirectTo = %+v", rf.DirectTo)
		}
		if len(rf.To) != 1 || rf.To[0].Email != "alice@example.com" || len(rf.Cc) != 1 {
			t.Fatalf("retry frozen lost original headers: %+v", rf)
		}
		// Accepted retry marks the draft sent.
		after, _, _ = env.svc.GetDraft(ctx, d.ID)
		if after.Status != StatusSent || after.Version != 1 {
			t.Fatalf("draft after accepted retry = %+v", after)
		}
		// Repeating the retry with the same key returns the same attempt.
		again, err := env.svc.RetryAttempt(ctx, a1.ID, "retry-partial", false)
		if err != nil || again.ID != a2.ID || calls != 2 {
			t.Fatalf("retry idempotency: attempt=%+v err=%v calls=%d", again, err, calls)
		}
	})

	t.Run("rejected retry full", func(t *testing.T) {
		env := newTestEnv(t)
		env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderIMAP)
		calls := 0
		p := &fakeProvider{}
		p.sendFn = func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
			calls++
			if calls == 1 {
				return domain.SendResult{Status: domain.SendRejected, Error: "550 rejected"}, nil
			}
			if len(msg.DirectTo) != 0 {
				t.Errorf("full retry must not restrict DirectTo: %+v", msg.DirectTo)
			}
			return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov-ok"}, nil
		}
		env.providers.set("mb1", p)
		d := newSimpleDraft(t, env, "mb1", false)
		a1, err := env.svc.SendDraft(ctx, d.ID, 1, "k-reject")
		if err != nil {
			t.Fatal(err)
		}
		if a1.Status != AttemptRejected || a1.Error != "550 rejected" {
			t.Fatalf("rejected attempt = %+v", a1)
		}
		if len(a1.FailedRecipients) == 0 || len(a1.Recipients) != 3 {
			t.Fatalf("rejected details = failed %+v outcomes %+v", a1.FailedRecipients, a1.Recipients)
		}
		after, _, _ := env.svc.GetDraft(ctx, d.ID)
		if after.Status != StatusDraft {
			t.Fatalf("draft changed on rejection: %+v", after)
		}
		a2, err := env.svc.RetryAttempt(ctx, a1.ID, "k-retry", false)
		if err != nil {
			t.Fatal(err)
		}
		if a2.RetryOf != a1.ID || a2.Status != AttemptAccepted || calls != 2 {
			t.Fatalf("rejected retry = %+v calls=%d", a2, calls)
		}
		after, _, _ = env.svc.GetDraft(ctx, d.ID)
		if after.Status != StatusSent {
			t.Fatalf("draft not sent after accepted retry: %+v", after)
		}
	})

	t.Run("unknown never auto retried and requires confirmation", func(t *testing.T) {
		env := newTestEnv(t)
		env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
		calls := 0
		p := &fakeProvider{}
		p.sendFn = func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
			calls++
			if calls == 1 {
				return domain.SendResult{}, context.DeadlineExceeded
			}
			if len(msg.DirectTo) != 0 {
				t.Errorf("unknown retry should resend full envelope, got DirectTo %+v", msg.DirectTo)
			}
			return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov-after-unknown"}, nil
		}
		env.providers.set("mb1", p)
		d := newSimpleDraft(t, env, "mb1", false)
		a1, err := env.svc.SendDraft(ctx, d.ID, 1, "k-unknown")
		if err != nil {
			t.Fatal(err)
		}
		if a1.Status != AttemptUnknown || a1.Error != "timeout" || a1.Warning == "" {
			t.Fatalf("unknown attempt = %+v", a1)
		}
		if calls != 1 || len(p.sends()) != 1 {
			t.Fatal("automatic resend happened")
		}
		after, _, _ := env.svc.GetDraft(ctx, d.ID)
		if after.Status != StatusDraft {
			t.Fatalf("draft changed on unknown: %+v", after)
		}
		// No confirm → conflict code confirm_unknown_required, no send.
		_, err = env.svc.RetryAttempt(ctx, a1.ID, "retry-u1", false)
		var sc *SendConflictError
		if !errors.As(err, &sc) || sc.Code != SendConflictConfirmUnknown || sc.Attempt == nil || sc.Attempt.ID != a1.ID {
			t.Fatalf("unconfirmed unknown retry err = %v", err)
		}
		if calls != 1 {
			t.Fatal("unconfirmed retry contacted provider")
		}
		// Confirm → new attempt with duplicate warning, full resend.
		a2, err := env.svc.RetryAttempt(ctx, a1.ID, "retry-u2", true)
		if err != nil {
			t.Fatal(err)
		}
		if a2.RetryOf != a1.ID || a2.Status != AttemptAccepted || a2.Warning == "" || !strings.Contains(strings.ToLower(a2.Warning), "duplicate") {
			t.Fatalf("confirmed unknown retry = %+v", a2)
		}
		if calls != 2 {
			t.Fatalf("calls = %d, want 2", calls)
		}
		// Original attempt remains unknown and unchanged.
		orig, _ := env.svc.GetAttempt(ctx, a1.ID)
		if orig.Status != AttemptUnknown {
			t.Fatalf("original unknown attempt mutated: %+v", orig)
		}
		after, _, _ = env.svc.GetDraft(ctx, d.ID)
		if after.Status != StatusSent {
			t.Fatalf("draft not sent after confirmed retry: %+v", after)
		}
	})

	t.Run("transport error maps unknown without leaking error text", func(t *testing.T) {
		env := newTestEnv(t)
		env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderIMAP)
		p := &fakeProvider{sendFn: func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
			return domain.SendResult{}, errors.New("dial failed for secret-user@example.com and secret body")
		}}
		env.providers.set("mb1", p)
		d := newSimpleDraft(t, env, "mb1", false)
		a, err := env.svc.SendDraft(ctx, d.ID, 1, "k-transport")
		if err != nil {
			t.Fatal(err)
		}
		if a.Status != AttemptUnknown || a.Error != "transport_ambiguous" {
			t.Fatalf("attempt = %+v", a)
		}
		if strings.Contains(a.Error, "secret") || strings.Contains(a.Warning, "secret") {
			t.Fatalf("provider error text leaked: %+v", a)
		}
		if len(p.sends()) != 1 {
			t.Fatal("error triggered automatic retry")
		}
	})

	t.Run("provider acquisition failure rejected and retryable", func(t *testing.T) {
		env := newTestEnv(t)
		env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderIMAP)
		p := &fakeProvider{}
		env.providers.set("mb1", p)
		env.providers.err = errors.New("no adapter")
		d := newSimpleDraft(t, env, "mb1", false)
		a, err := env.svc.SendDraft(ctx, d.ID, 1, "k-provider-fail")
		if err != nil {
			t.Fatal(err)
		}
		if a.Status != AttemptRejected || a.Error != "provider_unavailable" {
			t.Fatalf("attempt = %+v", a)
		}
		env.providers.err = nil
		a2, err := env.svc.RetryAttempt(ctx, a.ID, "k-provider-retry", false)
		if err != nil {
			t.Fatal(err)
		}
		if a2.Status != AttemptAccepted || a2.RetryOf != a.ID {
			t.Fatalf("retry = %+v", a2)
		}
	})
}

func TestSendDraftSizeLimitByProvider(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	env.addMailbox(t, "mb_graph", "me@example.org", "Me", domain.ProviderGraph)
	env.addMailbox(t, "mb_gmail", "me@example.org", "Me", domain.ProviderGmail)
	pGraph := &fakeProvider{}
	pGmail := &fakeProvider{}
	env.providers.set("mb_graph", pGraph)
	env.providers.set("mb_gmail", pGmail)

	// 2.9 MiB attachment becomes ~3.87 MiB base64: over Graph's 3.5 MiB raw cap
	// but well under Gmail's 25 MiB raw cap.
	payload := bytes.Repeat([]byte("a"), 2900*1024)
	uGraph := uploadBytes(t, env, "mb_graph", payload, "big.bin", "application/octet-stream", false)
	dGraph, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb_graph", Mode: ModePlain, To: []domain.Address{{Email: "a@example.com"}},
		BodyText: "see attached", AttachmentIDs: []string{uGraph.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.svc.SendDraft(ctx, dGraph.ID, 1, "k-big-graph")
	var tooLarge *TooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("graph oversize err = %v, want TooLargeError", err)
	}
	if !errors.Is(err, domain.ErrTooLarge) || tooLarge.LimitBytes != GraphMaxRawBytes {
		t.Fatalf("too large = %+v", tooLarge)
	}
	if len(env.store.attempts) != 0 {
		t.Fatalf("oversize created attempt before rejection: %d", len(env.store.attempts))
	}
	if len(pGraph.sends()) != 0 {
		t.Fatal("oversize contacted provider")
	}

	uGmail := uploadBytes(t, env, "mb_gmail", payload, "big.bin", "application/octet-stream", false)
	dGmail, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb_gmail", Mode: ModePlain, To: []domain.Address{{Email: "a@example.com"}},
		BodyText: "see attached", AttachmentIDs: []string{uGmail.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := env.svc.SendDraft(ctx, dGmail.ID, 1, "k-big-gmail")
	if err != nil {
		t.Fatalf("gmail send failed: %v", err)
	}
	if a.Status != AttemptAccepted || len(pGmail.sends()) != 1 {
		t.Fatalf("gmail attempt = %+v", a)
	}
	if int64(len(pGmail.sends()[0].msg.Raw)) > GmailMaxRawBytes {
		t.Fatalf("unexpected gmail raw size %d", len(pGmail.sends()[0].msg.Raw))
	}
	if int64(len(pGmail.sends()[0].msg.Raw)) <= GraphMaxRawBytes {
		t.Fatalf("test payload too small: raw=%d", len(pGmail.sends()[0].msg.Raw))
	}
}

func TestSendRaw(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderIMAP)
	ctx := context.Background()
	p := &fakeProvider{sendFn: func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
		return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "prov-raw"}, nil
	}}
	env.providers.set("mb1", p)

	raw := []byte("From: me@example.org\r\nTo: sender@example.com\r\nSubject: Read receipt\r\nMessage-ID: <mdn1@example.org>\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nOK\r\n")
	attempt, err := env.svc.SendRaw(ctx, "mb1", domain.OutgoingMessage{
		MailboxID: "mb1",
		Raw:       raw,
		Subject:   "Read receipt",
		MessageID: "<mdn1@example.org>",
		DirectTo:  []string{"sender@example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if attempt.DraftID != "" || attempt.DraftVersion != 0 || attempt.Status != AttemptAccepted || attempt.ProviderMessageID != "prov-raw" || attempt.MailboxID != "mb1" {
		t.Fatalf("raw attempt = %+v", attempt)
	}
	if len(attempt.Frozen) == 0 || attempt.IdempotencyKey == "" {
		t.Fatalf("raw attempt freeze/idempotency = %+v", attempt)
	}
	var frozen FrozenMessage
	if err := json.Unmarshal(attempt.Frozen, &frozen); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(frozen.Raw, raw) || len(frozen.DirectTo) != 1 || frozen.From.Email != "me@example.org" || frozen.MailboxID != "mb1" {
		t.Fatalf("raw frozen = %+v", frozen)
	}
	sends := p.sends()
	if len(sends) != 1 || !bytes.Equal(sends[0].msg.Raw, raw) || len(sends[0].msg.DirectTo) != 1 || sends[0].msg.DirectTo[0] != "sender@example.com" {
		t.Fatalf("provider received wrong raw message: %+v", sends)
	}
	// Multiple raw attempts do not collide.
	if _, err := env.svc.SendRaw(ctx, "mb1", domain.OutgoingMessage{Raw: raw, To: []domain.Address{{Email: "x@example.com"}}}); err != nil {
		t.Fatalf("second raw send failed: %v", err)
	}
	if len(p.sends()) != 2 {
		t.Fatalf("raw sends = %d", len(p.sends()))
	}
	// Validation and not found.
	if _, err := env.svc.SendRaw(ctx, "mb1", domain.OutgoingMessage{}); err == nil || findFieldError(t, err, "raw") == nil {
		t.Fatalf("empty raw err = %v", err)
	}
	if _, err := env.svc.SendRaw(ctx, "mb_missing", domain.OutgoingMessage{Raw: raw}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing mailbox err = %v", err)
	}
	if _, err := env.svc.SendRaw(ctx, "mb1", domain.OutgoingMessage{Raw: raw, To: []domain.Address{{Email: "a@example.com"}}, Subject: "bad\r\nsubj"}); err == nil || findFieldError(t, err, "subject") == nil {
		t.Fatalf("subject injection err = %v", err)
	}
}

func TestSendDraftContextCanceledMapsUnknown(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderIMAP)
	ctx, cancel := context.WithCancel(context.Background())
	p := &fakeProvider{sendFn: func(sendCtx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
		cancel()
		return domain.SendResult{}, sendCtx.Err()
	}}
	env.providers.set("mb1", p)
	d := newSimpleDraft(t, env, "mb1", false)
	attempt, err := env.svc.SendDraft(ctx, d.ID, 1, "k-canceled")
	if err != nil {
		t.Fatal(err)
	}
	if attempt.Status != AttemptUnknown || attempt.Error != "canceled" {
		t.Fatalf("canceled attempt = %+v", attempt)
	}
	if len(p.sends()) != 1 {
		t.Fatalf("sends = %d", len(p.sends()))
	}
	after, _, _ := env.svc.GetDraft(ctx, d.ID)
	if after.Status != StatusDraft {
		t.Fatalf("draft after unknown cancel = %+v", after)
	}
}

func TestSendDraftZeroSizeLimitConstants(t *testing.T) {
	if GmailMaxRawBytes != 25*1024*1024 || DefaultMaxRawBytes != 25*1024*1024 {
		t.Fatalf("gmail/default limits = %d/%d", GmailMaxRawBytes, DefaultMaxRawBytes)
	}
	if MaxRawBytesForProvider(domain.ProviderGraph) != 3670016 || MaxRawBytesForProvider(domain.ProviderIMAP) != DefaultMaxRawBytes {
		t.Fatal("provider limit mapping wrong")
	}
	// Unknown error classifier covers cancellation.
	if got := classifySendError(context.Background(), context.Canceled); got != "canceled" {
		t.Fatalf("classify canceled = %q", got)
	}
	if got := classifySendError(context.Background(), context.DeadlineExceeded); got != "timeout" {
		t.Fatalf("classify deadline = %q", got)
	}
	if got := classifySendError(context.Background(), errors.New("boom")); got != "transport_ambiguous" {
		t.Fatalf("classify generic = %q", got)
	}
}
