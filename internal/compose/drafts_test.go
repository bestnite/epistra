package compose

import (
	"context"
	"errors"
	"strings"
	"testing"

	"mail/internal/domain"
	"mail/internal/settings"
)

func TestCreateAndGetDraft(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Subject:   "Hello",
		To:        []domain.Address{{Name: "Alice", Email: "alice@example.com"}},
		Cc:        []domain.Address{{Email: "BOB@Example.COM"}},
		BodyHTML:  "<p>hi</p>",
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.ID == "" || d.Version != 1 || d.Status != StatusDraft {
		t.Fatalf("unexpected draft: %+v", d)
	}
	if d.Mode != ModeRich {
		t.Fatalf("mode = %q, want rich from default", d.Mode)
	}
	if d.CreatedAt.IsZero() || !d.CreatedAt.Equal(env.now) {
		t.Fatalf("createdAt = %v", d.CreatedAt)
	}
	if len(d.To) != 1 || d.To[0].Email != "alice@example.com" || d.To[0].Name != "Alice" {
		t.Fatalf("to = %+v", d.To)
	}
	if len(d.Cc) != 1 || d.Cc[0].Email != "BOB@example.com" {
		t.Fatalf("cc not normalized: %+v", d.Cc)
	}

	got, uploads, err := env.svc.GetDraft(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != "Hello" || len(uploads) != 0 {
		t.Fatalf("got %+v uploads %d", got, len(uploads))
	}

	// Default mode is inherited from compose.mode setting.
	env.settings.setMailbox(t, "mb1", settings.KeyComposeMode, ModePlain)
	d2, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", BodyText: "plain body"})
	if err != nil {
		t.Fatal(err)
	}
	if d2.Mode != ModePlain {
		t.Fatalf("mode = %q, want plain", d2.Mode)
	}
}

func TestCreateDraftValidationAggregates(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	_, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Mode:      "fancy",
		Subject:   "bad\r\nBcc: evil@example.com",
		To:        []domain.Address{{Email: "not-an-address"}},
		Cc:        []domain.Address{{Email: "ok@example.com"}, {Email: "bad\r\n@example.com"}},
		ReplyTo:   "x@example.com\nBcc: y@example.com",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err type = %T (%v), want *domain.ValidationError", err, err)
	}
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatal("validation error must unwrap to domain.ErrInvalid")
	}
	for _, field := range []string{"mode", "subject", "to[0]", "cc[1]", "replyTo"} {
		if findFieldError(t, err, field) == nil {
			t.Errorf("missing field error for %s (have %+v)", field, ve.Fields)
		}
	}
	if len(ve.Fields) < 5 {
		t.Fatalf("expected aggregated field errors, got %+v", ve.Fields)
	}

	// Plain mode rejects HTML and inline images.
	u := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "pic.png", "image/png", true)
	_, err = env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:       "mb1",
		Mode:            ModePlain,
		BodyText:        "text",
		BodyHTML:        "<p>html</p>",
		QuoteHTML:       "<blockquote>q</blockquote>",
		InlineUploadIDs: []string{u.ID},
	})
	if err == nil {
		t.Fatal("expected plain mode validation error")
	}
	if findFieldError(t, err, "bodyHtml") == nil || findFieldError(t, err, "quoteHtml") == nil || findFieldError(t, err, "inlineUploadIds") == nil {
		t.Fatalf("plain mode errors = %+v", err)
	}

	// Empty recipients are allowed on draft save.
	if _, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModePlain, BodyText: "ok"}); err != nil {
		t.Fatalf("empty recipient draft should save: %v", err)
	}
	// Unknown mailbox.
	if _, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "nope"}); err == nil {
		t.Fatal("expected error for unknown mailbox")
	}
}

func TestPlainDraftAcceptsMovedAttachment(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	u := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "pic.png", "image/png", true)
	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:     "mb1",
		Mode:          ModePlain,
		BodyText:      "see attached",
		AttachmentIDs: []string{u.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.AttachmentIDs) != 1 || d.AttachmentIDs[0] != u.ID || len(d.InlineUploadIDs) != 0 {
		t.Fatalf("attachments = %+v inline = %+v", d.AttachmentIDs, d.InlineUploadIDs)
	}
	_, uploads, err := env.svc.GetDraft(ctx, d.ID)
	if err != nil || len(uploads) != 1 || uploads[0].ID != u.ID {
		t.Fatalf("uploads = %+v err = %v", uploads, err)
	}
}

func TestUpdateDraftVersionConflict(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Subject: "v1", BodyText: "one"})
	if err != nil {
		t.Fatal(err)
	}
	env.advance(1)
	updated, err := env.svc.UpdateDraft(ctx, d.ID, 1, DraftInput{Subject: "v2", BodyText: "two"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Version != 2 || updated.Subject != "v2" {
		t.Fatalf("updated = %+v", updated)
	}
	if !updated.CreatedAt.Equal(d.CreatedAt) {
		t.Fatal("CreatedAt must be preserved")
	}

	_, err = env.svc.UpdateDraft(ctx, d.ID, 1, DraftInput{Subject: "stale", BodyText: "three"})
	var conflict *DraftConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v, want *DraftConflictError", err)
	}
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatal("draft conflict must unwrap to domain.ErrConflict")
	}
	if conflict.Current == nil || conflict.Current.Version != 2 || conflict.Current.Subject != "v2" {
		t.Fatalf("conflict current = %+v", conflict.Current)
	}
	// Stored draft must remain at v2.
	cur, _, _ := env.svc.GetDraft(ctx, d.ID)
	if cur.Version != 2 || cur.Subject != "v2" {
		t.Fatalf("stored changed on conflict: %+v", cur)
	}
}

func TestDuplicateDraft(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Subject:   "Original",
		To:        []domain.Address{{Email: "a@example.com"}},
		BodyHTML:  "<p>body</p>",
	})
	if err != nil {
		t.Fatal(err)
	}
	env.advance(1)
	cp, err := env.svc.DuplicateDraft(ctx, d.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if cp.ID == d.ID || cp.Version != 1 || cp.Status != StatusDraft || cp.Subject != "Original" {
		t.Fatalf("duplicate = %+v", cp)
	}
	if !cp.CreatedAt.Equal(env.now) {
		t.Fatalf("duplicate timestamps not fresh: %v", cp.CreatedAt)
	}
	if len(cp.To) != 1 || cp.To[0].Email != "a@example.com" || cp.BodyHTML != "<p>body</p>" {
		t.Fatalf("duplicate content = %+v", cp)
	}
	// Wrong expected version conflicts.
	_, err = env.svc.DuplicateDraft(ctx, d.ID, 99)
	var conflict *DraftConflictError
	if !errors.As(err, &conflict) || conflict.Current == nil || conflict.Current.Version != 1 {
		t.Fatalf("duplicate conflict err = %v", err)
	}
	// Original remains unchanged at v1.
	orig, _, _ := env.svc.GetDraft(ctx, d.ID)
	if orig.Version != 1 {
		t.Fatalf("original version changed: %d", orig.Version)
	}
}

func TestDeleteDraftBlockedByPendingAttempt(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Subject: "s", To: []domain.Address{{Email: "a@example.com"}}, BodyText: "b"})
	if err != nil {
		t.Fatal(err)
	}
	attempt := &domain.SendAttempt{
		ID:             domain.NewID("att"),
		MailboxID:      "mb1",
		DraftID:        d.ID,
		DraftVersion:   d.Version,
		IdempotencyKey: "k1",
		Status:         AttemptPending,
		CreatedAt:      env.now,
		UpdatedAt:      env.now,
	}
	if err := env.store.Attempts().CreateAttempt(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	err = env.svc.DeleteDraft(ctx, d.ID)
	var sc *SendConflictError
	if !errors.As(err, &sc) || sc.Code != SendConflictInProgress || !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("delete pending err = %v", err)
	}
	if sc.Attempt == nil || sc.Attempt.ID != attempt.ID {
		t.Fatalf("conflict attempt = %+v", sc.Attempt)
	}
	// After the attempt resolves, deletion is allowed.
	attempt.Status = AttemptRejected
	if err := env.store.Attempts().UpdateAttempt(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	if err := env.svc.DeleteDraft(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.svc.GetDraft(ctx, d.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("deleted draft still readable: %v", err)
	}
}

func TestListDraftsExcludesSentAndDiscarded(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	d1, _ := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Subject: "one", BodyText: "1"})
	env.advance(1)
	d2, _ := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Subject: "two", BodyText: "2"})
	env.advance(1)
	d3, _ := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Subject: "three", BodyText: "3"})
	// Mark one sent and one discarded directly.
	sent, _ := env.store.GetDraft(ctx, d2.ID)
	sent.Status = StatusSent
	if err := env.store.UpdateDraft(ctx, sent, sent.Version); err != nil {
		t.Fatal(err)
	}
	disc, _ := env.store.GetDraft(ctx, d3.ID)
	disc.Status = StatusDiscarded
	if err := env.store.UpdateDraft(ctx, disc, disc.Version); err != nil {
		t.Fatal(err)
	}
	list, err := env.svc.ListDrafts(ctx, "mb1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != d1.ID {
		t.Fatalf("list = %+v", list)
	}
	all, err := env.svc.ListDrafts(ctx, "")
	if err != nil || len(all) != 1 || all[0].ID != d1.ID {
		t.Fatalf("aggregate list = %+v err = %v", all, err)
	}
}

func TestUnsubscribeDraftRules(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	id, err := env.svc.CreateUnsubscribeDraft(ctx, "mb1", "list@example.org", "unsubscribe", "unsubscribe me")
	if err != nil {
		t.Fatal(err)
	}
	d, _, err := env.svc.GetDraft(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if d.Mode != ModePlain || !d.UnsubscribeDraft || d.SignatureAuto || d.BodyHTML != "" || len(d.To) != 1 || d.To[0].Email != "list@example.org" || d.BodyText != "unsubscribe me" {
		t.Fatalf("unsubscribe draft = %+v", d)
	}

	for _, tc := range []struct {
		name      string
		recipient string
		subject   string
		body      string
		field     string
	}{
		{"multiple recipients", "a@example.org, b@example.org", "s", "b", "recipient"},
		{"header injection subject", "a@example.org", "hi\r\nBcc: x@example.org", "b", "subject"},
		{"header injection recipient", "a@example.org\r\nBcc: x@example.org", "s", "b", "recipient"},
		{"missing recipient", "", "s", "b", "recipient"},
	} {
		_, err := env.svc.CreateUnsubscribeDraft(ctx, "mb1", tc.recipient, tc.subject, tc.body)
		if err == nil {
			t.Errorf("%s: expected error", tc.name)
			continue
		}
		var ve *domain.ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("%s: err = %v, want validation error", tc.name, err)
			continue
		}
		if findFieldError(t, err, tc.field) == nil {
			t.Errorf("%s: missing field %s in %+v", tc.name, tc.field, ve.Fields)
		}
	}

	// Unsubscribe drafts reject rich/html/quote/attachments/signature on save.
	_, err = env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:        "mb1",
		Mode:             ModeRich,
		To:               []domain.Address{{Email: "list@example.org"}},
		BodyHTML:         "<p>x</p>",
		UnsubscribeDraft: true,
	})
	if err == nil {
		t.Fatal("expected rich unsubscribe draft rejection")
	}
	if findFieldError(t, err, "mode") == nil || findFieldError(t, err, "bodyHtml") == nil {
		t.Fatalf("errors = %+v", err)
	}

	// Even a plain draft update cannot add a signature to an unsubscribe draft.
	_, err = env.svc.UpdateDraft(ctx, id, 1, DraftInput{
		Mode:          ModePlain,
		To:            []domain.Address{{Email: "list@example.org"}},
		BodyText:      "unsubscribe me",
		SignatureAuto: true,
	})
	if err == nil || findFieldError(t, err, "signatureAuto") == nil {
		t.Fatalf("expected signatureAuto validation error, got %v", err)
	}

	// Unsubscribe never carries HTML even when requested through CreateDraft.
	d2, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:        "mb1",
		To:               []domain.Address{{Email: "list@example.org"}},
		BodyText:         "plain",
		UnsubscribeDraft: true,
	})
	if err != nil || d2.Mode != ModePlain || strings.TrimSpace(d2.BodyHTML) != "" {
		t.Fatalf("d2 = %+v err = %v", d2, err)
	}
}

func TestUpdateDraftToPlainWithMovedAttachments(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	img := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "inline.png", "image/png", true)
	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:       "mb1",
		Subject:         "Convert",
		To:              []domain.Address{{Email: "a@example.com"}},
		BodyHTML:        `<p>hello <img data-upload-id="` + img.ID + `" alt="pic"></p>`,
		InlineUploadIDs: []string{img.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := env.svc.UpdateDraft(ctx, d.ID, 1, DraftInput{
		Subject:       "Converted",
		Mode:          ModePlain,
		To:            []domain.Address{{Email: "a@example.com"}},
		BodyText:      "hello\n> quoted",
		AttachmentIDs: []string{img.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Version != 2 || updated.Mode != ModePlain || updated.BodyHTML != "" || updated.QuoteHTML != "" || len(updated.InlineUploadIDs) != 0 {
		t.Fatalf("updated = %+v", updated)
	}
	if len(updated.AttachmentIDs) != 1 || updated.AttachmentIDs[0] != img.ID {
		t.Fatalf("attachments = %+v", updated.AttachmentIDs)
	}
	// Still rejecting stale version after conversion.
	_, err = env.svc.UpdateDraft(ctx, d.ID, 1, DraftInput{Mode: ModePlain, BodyText: "stale"})
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("stale update err = %v", err)
	}
	// Old inline reference cannot be resurrected in plain mode.
	_, err = env.svc.UpdateDraft(ctx, d.ID, 2, DraftInput{Mode: ModePlain, BodyText: "x", InlineUploadIDs: []string{img.ID}})
	if err == nil || findFieldError(t, err, "inlineUploadIds") == nil {
		t.Fatalf("plain inline err = %v", err)
	}
	_ = strings.TrimSpace
}
