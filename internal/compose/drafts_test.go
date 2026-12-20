package compose

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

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

func TestCreateDraftInsertsSignatureOnce(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	logo := uploadBytes(t, env, GlobalMailbox, makePNG(t, 2, 2), "logo.png", "image/png", true)
	env.settings.setGlobal(t, settings.KeySignature, map[string]any{
		"html":            `<p>Signature <img data-upload-id="` + logo.ID + `" alt="Logo"></p>`,
		"text":            "Plain Signature",
		"inlineUploadIds": []string{logo.ID},
	})

	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Subject:   "hello",
		To:        []domain.Address{{Email: "alice@example.com"}},
		BodyHTML:  "<p>Authored body</p>",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !d.SignatureAuto {
		t.Fatal("SignatureAuto should be true")
	}
	if strings.Count(d.BodyHTML, "Signature") != 1 {
		t.Fatalf("signature not inserted once: %s", d.BodyHTML)
	}
	if strings.Index(d.BodyHTML, "Authored body") > strings.Index(d.BodyHTML, "Signature") {
		t.Fatalf("signature must follow authored content: %s", d.BodyHTML)
	}
	if !strings.HasPrefix(d.BodyHTML, "<p>Authored body</p>\n<div data-mail-signature=\"auto\" class=\"mail-signature-block\">") {
		t.Fatalf("body/signature wrapper = %s", d.BodyHTML)
	}
	if len(d.InlineUploadIDs) != 1 || d.InlineUploadIDs[0] == logo.ID {
		t.Fatalf("signature image not snapshotted: %+v", d.InlineUploadIDs)
	}
	snap, err := env.svc.UploadInfo(ctx, d.InlineUploadIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if snap.MailboxID != "mb1" || snap.DraftID != d.ID || !snap.Inline {
		t.Fatalf("snapshot upload = %+v", snap)
	}

	// Blank new drafts receive the signature as their initial body.
	blank, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModeRich})
	if err != nil {
		t.Fatal(err)
	}
	if !blank.SignatureAuto || !strings.Contains(blank.BodyHTML, "Signature") || len(blank.InlineUploadIDs) != 1 {
		t.Fatalf("blank draft signature = %+v", blank)
	}

	env.settings.setGlobal(t, settings.KeySignature, map[string]any{
		"html":            "<p>HTML Sig</p>",
		"text":            "Plain Sig",
		"inlineUploadIds": []string{},
	})
	plain, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModePlain, BodyText: "plain body"})
	if err != nil {
		t.Fatal(err)
	}
	if !plain.SignatureAuto || plain.BodyHTML != "" || plain.BodyText != "plain body\n\nPlain Sig" {
		t.Fatalf("plain signature = %+v", plain)
	}
}

func TestPatchDraftMergesFieldsAndPreservesOthers(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	env.settings.setGlobal(t, settings.KeySignature, map[string]any{"html": "<p>Sig</p>", "text": "Sig", "inlineUploadIds": []string{}})

	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Mode:      ModeRich,
		Subject:   "original",
		To:        []domain.Address{{Email: "alice@example.com"}},
		Cc:        []domain.Address{{Email: "bob@example.com"}},
		Priority:  "high",
		BodyHTML:  "<p>hello</p>",
	})
	if err != nil {
		t.Fatal(err)
	}
	originalBody := d.BodyHTML

	subject := "updated"
	patched, err := env.svc.PatchDraft(ctx, d.ID, 1, DraftPatch{Subject: &subject})
	if err != nil {
		t.Fatal(err)
	}
	if patched.Version != 2 || patched.Subject != "updated" {
		t.Fatalf("patched = %+v", patched)
	}
	if patched.Mode != ModeRich || patched.BodyHTML != originalBody || !patched.SignatureAuto ||
		len(patched.To) != 1 || patched.To[0].Email != "alice@example.com" ||
		len(patched.Cc) != 1 || patched.Cc[0].Email != "bob@example.com" || patched.Priority != "high" {
		t.Fatalf("patch did not preserve untouched fields: %+v", patched)
	}

	empty := ""
	noRecipients := []domain.Address{}
	receipt := true
	cleared, err := env.svc.PatchDraft(ctx, d.ID, 2, DraftPatch{Subject: &empty, To: &noRecipients, RequestReceipt: &receipt})
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Version != 3 || cleared.Subject != "" || len(cleared.To) != 0 || !cleared.RequestReceipt ||
		cleared.BodyHTML != originalBody || len(cleared.Cc) != 1 {
		t.Fatalf("cleared patch = %+v", cleared)
	}

	// Stale patch returns the latest draft without mutating it.
	_, err = env.svc.PatchDraft(ctx, d.ID, 2, DraftPatch{Subject: &subject})
	var conflict *DraftConflictError
	if !errors.As(err, &conflict) || conflict.Current == nil || conflict.Current.Version != 3 {
		t.Fatalf("stale patch err = %v", err)
	}
	after, _, err := env.svc.GetDraft(ctx, d.ID)
	if err != nil || after.Version != 3 || after.Subject != "" {
		t.Fatalf("stale patch mutated draft: %+v err=%v", after, err)
	}

	// Validation failures leave the stored draft unchanged.
	badEmail := "bad address"
	_, err = env.svc.PatchDraft(ctx, d.ID, 3, DraftPatch{FromEmail: &badEmail})
	if findFieldError(t, err, "fromEmail") == nil {
		t.Fatalf("invalid patch err = %v", err)
	}
	after, _, err = env.svc.GetDraft(ctx, d.ID)
	if err != nil || after.Version != 3 {
		t.Fatalf("invalid patch mutated draft: %+v err=%v", after, err)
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

func TestMoveDraftClonesUploadsAndPreservesOtherDrafts(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	env.addMailbox(t, "mb2", "other@example.org", "Other", domain.ProviderGmail)
	ctx := context.Background()

	imgData := makePNG(t, 3, 3)
	img := uploadBytes(t, env, "mb1", imgData, "inline.png", "image/png", true)
	attData := []byte("attachment body")
	att := uploadBytes(t, env, "mb1", attData, "note.txt", "text/plain", false)
	unrelated := uploadBytes(t, env, "mb1", []byte("leave me"), "other.txt", "text/plain", false)

	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:       "mb1",
		Subject:         "Move me",
		To:              []domain.Address{{Email: "alice@example.com"}},
		BodyHTML:        `<p>Hello <img data-upload-id="` + img.ID + `" alt="pic"></p>`,
		InlineUploadIDs: []string{img.ID},
		AttachmentIDs:   []string{att.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	dup, err := env.svc.DuplicateDraft(ctx, d.ID, d.Version)
	if err != nil {
		t.Fatal(err)
	}

	moved, uploads, mapping, err := env.svc.MoveDraft(ctx, d.ID, d.Version, "mb2")
	if err != nil {
		t.Fatal(err)
	}
	if moved.ID != d.ID || moved.MailboxID != "mb2" || moved.Version != d.Version+1 || !moved.CreatedAt.Equal(d.CreatedAt) {
		t.Fatalf("moved draft = %+v", moved)
	}
	newImgID := mapping[img.ID]
	newAttID := mapping[att.ID]
	if newImgID == "" || newImgID == img.ID || newAttID == "" || newAttID == att.ID {
		t.Fatalf("upload mapping = %+v", mapping)
	}
	if len(mapping) != 2 {
		t.Fatalf("mapping should only copy referenced uploads: %+v", mapping)
	}
	if !strings.Contains(moved.BodyHTML, `data-upload-id="`+newImgID+`"`) || strings.Contains(moved.BodyHTML, img.ID) {
		t.Fatalf("body html not remapped: %s", moved.BodyHTML)
	}
	if len(moved.InlineUploadIDs) != 1 || moved.InlineUploadIDs[0] != newImgID {
		t.Fatalf("inline ids = %+v", moved.InlineUploadIDs)
	}
	if len(moved.AttachmentIDs) != 1 || moved.AttachmentIDs[0] != newAttID {
		t.Fatalf("attachment ids = %+v", moved.AttachmentIDs)
	}
	if len(uploads) != 2 {
		t.Fatalf("moved uploads = %+v", uploads)
	}
	byID := make(map[string]domain.Upload, len(uploads))
	for _, u := range uploads {
		byID[u.ID] = u
		if u.MailboxID != "mb2" || u.DraftID != moved.ID {
			t.Fatalf("moved upload ownership = %+v", u)
		}
	}
	newImg, ok := byID[newImgID]
	if !ok {
		t.Fatalf("missing cloned inline upload in %+v", uploads)
	}
	gotImg, err := env.svc.readUploadBytes(&newImg)
	if err != nil || !bytes.Equal(gotImg, imgData) {
		t.Fatalf("cloned inline bytes err=%v equal=%v", err, bytes.Equal(gotImg, imgData))
	}
	newAtt, ok := byID[newAttID]
	if !ok {
		t.Fatalf("missing cloned attachment in %+v", uploads)
	}
	gotAtt, err := env.svc.readUploadBytes(&newAtt)
	if err != nil || !bytes.Equal(gotAtt, attData) {
		t.Fatalf("cloned attachment bytes err=%v equal=%v", err, bytes.Equal(gotAtt, attData))
	}

	// Source rows stay with mb1, including the unrelated upload, and the
	// duplicate draft keeps its original references intact.
	for _, id := range []string{img.ID, att.ID, unrelated.ID} {
		u, err := env.store.Uploads().GetUpload(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if u.MailboxID != "mb1" {
			t.Fatalf("source upload %s moved to %s", id, u.MailboxID)
		}
	}
	keptDup, dupUploads, err := env.svc.GetDraft(ctx, dup.ID)
	if err != nil {
		t.Fatal(err)
	}
	if keptDup.MailboxID != "mb1" || len(dupUploads) != 2 {
		t.Fatalf("duplicate after move = %+v uploads=%+v", keptDup, dupUploads)
	}
	for _, u := range dupUploads {
		if u.ID != img.ID && u.ID != att.ID {
			t.Fatalf("duplicate upload references changed: %+v", dupUploads)
		}
	}

	// Editing and sending the moved draft uses the new mailbox and its uploads.
	updated, err := env.svc.UpdateDraft(ctx, moved.ID, moved.Version, DraftInput{
		MailboxID:       "mb2",
		Mode:            ModeRich,
		Subject:         "Moved",
		To:              []domain.Address{{Email: "alice@example.com"}},
		BodyHTML:        moved.BodyHTML,
		InlineUploadIDs: []string{newImgID},
		AttachmentIDs:   []string{newAttID},
	})
	if err != nil {
		t.Fatalf("update after move: %v", err)
	}
	p := &fakeProvider{sendFn: func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
		return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "moved_ok"}, nil
	}}
	env.providers.set("mb2", p)
	attempt, err := env.svc.SendDraft(ctx, updated.ID, updated.Version, "move-send")
	if err != nil {
		t.Fatalf("send after move: %v", err)
	}
	if attempt.MailboxID != "mb2" || attempt.Status != AttemptAccepted {
		t.Fatalf("attempt after move = %+v", attempt)
	}
	foundImg, foundAtt := false, false
	for _, id := range attempt.FrozenUploadIDs {
		if id == newImgID {
			foundImg = true
		}
		if id == newAttID {
			foundAtt = true
		}
		if id == img.ID || id == att.ID {
			t.Fatalf("attempt froze old mailbox upload %s", id)
		}
	}
	if !foundImg || !foundAtt {
		t.Fatalf("attempt uploads = %+v", attempt.FrozenUploadIDs)
	}
	if sends := p.sends(); len(sends) != 1 || !strings.Contains(string(sends[0].msg.Raw), "other@example.org") {
		t.Fatalf("provider did not receive the moved sender: %+v", sends)
	}
}

func TestMoveDraftValidatesTargetVersionBudgetAndOwnership(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	env.addMailbox(t, "mb2", "other@example.org", "Other", domain.ProviderGmail)
	env.addMailbox(t, "mb3", "third@example.org", "Third", domain.ProviderGmail)
	ctx := context.Background()

	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", BodyText: "plain"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := env.svc.MoveDraft(ctx, d.ID, d.Version, "mb_missing"); findFieldError(t, err, "mailboxId") == nil {
		t.Fatalf("unknown target err = %v", err)
	}
	if got, _, err := env.svc.GetDraft(ctx, d.ID); err != nil || got.MailboxID != "mb1" || got.Version != 1 {
		t.Fatalf("draft changed after unknown target: %+v err=%v", got, err)
	}

	att := uploadBytes(t, env, "mb1", []byte("data"), "data.txt", "text/plain", false)
	d2, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModePlain, BodyText: "x", AttachmentIDs: []string{att.ID}})
	if err != nil {
		t.Fatal(err)
	}
	beforeUploads := len(env.store.uploads)
	_, _, _, err = env.svc.MoveDraft(ctx, d2.ID, 99, "mb2")
	var conflict *DraftConflictError
	if !errors.As(err, &conflict) || conflict.Current == nil || conflict.Current.Version != 1 {
		t.Fatalf("stale move err = %v", err)
	}
	if len(env.store.uploads) != beforeUploads {
		t.Fatal("stale move created upload rows")
	}
	if got, _, _ := env.svc.GetDraft(ctx, d2.ID); got.MailboxID != "mb1" || got.Version != 1 {
		t.Fatalf("draft changed after stale move: %+v", got)
	}

	// A target mailbox with a smaller upload budget rejects copied files.
	big := uploadBytes(t, env, "mb1", bytes.Repeat([]byte("b"), 2*1024*1024), "big.bin", "application/octet-stream", false)
	d3, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:     "mb1",
		Mode:          ModePlain,
		BodyText:      "big",
		AttachmentIDs: []string{big.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	env.settings.setMailbox(t, "mb2", settings.KeyUploadBudgetMB, 1)
	beforeUploads = len(env.store.uploads)
	_, _, _, err = env.svc.MoveDraft(ctx, d3.ID, d3.Version, "mb2")
	var tooLarge *TooLargeError
	if !errors.As(err, &tooLarge) || tooLarge.LimitMB != 1 {
		t.Fatalf("over-budget move err = %v", err)
	}
	if len(env.store.uploads) != beforeUploads {
		t.Fatal("over-budget move created upload rows")
	}
	if got, _, _ := env.svc.GetDraft(ctx, d3.ID); got.MailboxID != "mb1" || got.Version != 1 {
		t.Fatalf("draft changed after over-budget move: %+v", got)
	}

	// A referenced upload owned by an unrelated mailbox is never carried over.
	foreign := uploadBytes(t, env, "mb1", []byte("foreign"), "foreign.txt", "text/plain", false)
	d4, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:     "mb1",
		Mode:          ModePlain,
		BodyText:      "foreign",
		AttachmentIDs: []string{foreign.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	row, err := env.store.Uploads().GetUpload(ctx, foreign.ID)
	if err != nil {
		t.Fatal(err)
	}
	row.MailboxID = "mb3"
	if err := env.store.Uploads().UpdateUpload(ctx, row); err != nil {
		t.Fatal(err)
	}
	beforeUploads = len(env.store.uploads)
	_, _, _, err = env.svc.MoveDraft(ctx, d4.ID, d4.Version, "mb2")
	var refErr *UploadRefError
	if !errors.As(err, &refErr) || !errors.Is(err, ErrUploadNotOwned) || refErr.Field != "attachmentIds" {
		t.Fatalf("foreign upload move err = %v", err)
	}
	if len(env.store.uploads) != beforeUploads {
		t.Fatal("foreign upload move created upload rows")
	}
}

func TestMoveDraftBlocksPendingSendAttempt(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	env.addMailbox(t, "mb2", "other@example.org", "Other", domain.ProviderGmail)
	ctx := context.Background()
	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", BodyText: "x"})
	if err != nil {
		t.Fatal(err)
	}
	attempt := &domain.SendAttempt{
		ID:             domain.NewID("att"),
		MailboxID:      "mb1",
		DraftID:        d.ID,
		DraftVersion:   d.Version,
		IdempotencyKey: "pending-move",
		Status:         AttemptPending,
		CreatedAt:      env.now,
		UpdatedAt:      env.now,
	}
	if err := env.store.Attempts().CreateAttempt(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = env.svc.MoveDraft(ctx, d.ID, d.Version, "mb2")
	var sc *SendConflictError
	if !errors.As(err, &sc) || sc.Code != SendConflictInProgress {
		t.Fatalf("pending attempt move err = %v", err)
	}
	if got, _, _ := env.svc.GetDraft(ctx, d.ID); got.MailboxID != "mb1" || got.Version != 1 {
		t.Fatalf("draft changed with pending attempt: %+v", got)
	}
}

func TestMoveDraftWaitsForInFlightSend(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	env.addMailbox(t, "mb2", "other@example.org", "Other", domain.ProviderGmail)
	ctx := context.Background()
	d, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		To:        []domain.Address{{Email: "alice@example.com"}},
		BodyText:  "hello",
		Subject:   "Move race",
	})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	p := &fakeProvider{sendFn: func(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
		close(started)
		<-release
		return domain.SendResult{Status: domain.SendAccepted, ProviderMessageID: "move_race"}, nil
	}}
	env.providers.set("mb1", p)
	sendDone := make(chan error, 1)
	go func() {
		_, err := env.svc.SendDraft(ctx, d.ID, d.Version, "move-race-send")
		sendDone <- err
	}()
	select {
	case <-started:
	case err := <-sendDone:
		t.Fatalf("send ended before dispatch: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("send did not reach provider")
	}
	moveDone := make(chan error, 1)
	go func() {
		_, _, _, err := env.svc.MoveDraft(ctx, d.ID, d.Version, "mb2")
		moveDone <- err
	}()
	select {
	case err := <-moveDone:
		close(release)
		<-sendDone
		t.Fatalf("MoveDraft finished while send was in flight: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-sendDone; err != nil {
		t.Fatalf("SendDraft: %v", err)
	}
	err = <-moveDone
	var conflict *DraftConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("MoveDraft after send err = %v, want draft conflict", err)
	}
	got, _, err := env.svc.GetDraft(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.MailboxID != "mb1" || got.Status != StatusSent {
		t.Fatalf("draft after racing move = %+v", got)
	}
}
