package compose

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

func TestUploadInlineRasterFormats(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"png", makePNG(t, 4, 4), "image/png"},
		{"jpeg", makeJPEG(t), "image/jpeg"},
		{"gif", makeGIF(t), "image/gif"},
		{"webp", tinyWebP, "image/webp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := uploadBytes(t, env, "mb1", tc.data, "pic."+tc.name, "application/octet-stream", true)
			if !u.Inline || u.ContentType != tc.want || u.Size != int64(len(tc.data)) || u.SHA256 == "" || u.StorageKey == "" {
				t.Fatalf("upload = %+v", u)
			}
			if !env.files.Exists(u.StorageKey) {
				t.Fatal("private file not stored")
			}
			content, err := env.svc.GetUploadContent(ctx, u.ID)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(content.Reader)
			_ = content.Reader.Close()
			if err != nil || !bytes.Equal(got, tc.data) {
				t.Fatalf("content mismatch err=%v", err)
			}
			if content.Upload.ContentType != tc.want {
				t.Fatalf("preview content type = %q", content.Upload.ContentType)
			}
		})
	}
}

func TestUploadInlineRejectsActiveAndInvalidContent(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	for name, data := range map[string][]byte{
		"svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"html": []byte(`<html><body><script>alert(1)</script></body></html>`),
		"text": []byte("just text"),
	} {
		_, err := env.svc.UploadFile(ctx, UploadInput{
			Reader:              bytes.NewReader(data),
			Filename:            name + ".png",
			DeclaredContentType: "image/png",
			MailboxID:           "mb1",
			Inline:              true,
		})
		if err == nil {
			t.Errorf("%s: expected inline rejection", name)
			continue
		}
		if findFieldError(t, err, "file") == nil {
			t.Errorf("%s: error = %v, want field file", name, err)
		}
	}
	if len(env.store.uploads) != 0 {
		t.Fatalf("rejected uploads left rows: %d", len(env.store.uploads))
	}

	// Pixel dimensions above the inline limit are rejected even though the
	// bytes decode as PNG.
	wide := makePNG(t, MaxInlineWidth+8, 1)
	_, err := env.svc.UploadFile(ctx, UploadInput{
		Reader:    bytes.NewReader(wide),
		Filename:  "wide.png",
		MailboxID: "mb1",
		Inline:    true,
	})
	if err == nil || findFieldError(t, err, "file") == nil {
		t.Fatalf("wide upload err = %v, want validation", err)
	}
}

func TestUploadOversizeBudget(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	env.settings.setGlobal(t, settings.KeyUploadBudgetMB, 1)

	over := bytes.Repeat([]byte("a"), 1*1024*1024+1)
	_, err := env.svc.UploadFile(ctx, UploadInput{
		Reader:    bytes.NewReader(over),
		Filename:  "big.bin",
		MailboxID: "mb1",
	})
	var tooLarge *TooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("err = %v, want *TooLargeError", err)
	}
	if !errors.Is(err, domain.ErrTooLarge) {
		t.Fatal("TooLargeError must unwrap to domain.ErrTooLarge")
	}
	if tooLarge.LimitMB != 1 || tooLarge.LimitBytes != 1024*1024 {
		t.Fatalf("limit = %+v", tooLarge)
	}
	if len(env.store.uploads) != 0 {
		t.Fatal("oversize upload left a row")
	}
	// Exactly at the limit is accepted.
	exact := bytes.Repeat([]byte("b"), 1*1024*1024)
	u, err := env.svc.UploadFile(ctx, UploadInput{
		Reader:    bytes.NewReader(exact),
		Filename:  "exact.bin",
		MailboxID: "mb1",
	})
	if err != nil {
		t.Fatalf("exact budget rejected: %v", err)
	}
	if u.Size != int64(len(exact)) {
		t.Fatalf("size = %d", u.Size)
	}
}

func TestUploadOrdinaryAttachmentAndFilenameSanitization(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	data := []byte("%PDF-1.4 fake")
	u := uploadBytes(t, env, "mb1", data, "..\\..\\evil\r\n\"report\".pdf", "application/pdf", false)
	if u.Inline {
		t.Fatal("attachment marked inline")
	}
	if strings.ContainsAny(u.Filename, `/\`) || strings.ContainsAny(u.Filename, "\r\n\"") {
		t.Fatalf("filename not sanitized: %q", u.Filename)
	}
	if u.Filename != "evil_report_.pdf" {
		t.Fatalf("filename = %q", u.Filename)
	}
	// Non-inline uploads are never served through the inline preview endpoint.
	if _, err := env.svc.GetUploadContent(ctx, u.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("GetUploadContent(non-inline) err = %v, want not found", err)
	}
	// Empty declared type falls back to sniffing.
	html := []byte("<html><body>hi</body></html>")
	u2 := uploadBytes(t, env, "mb1", html, "page.html", "", false)
	if !strings.HasPrefix(u2.ContentType, "text/html") {
		t.Fatalf("detected content type = %q", u2.ContentType)
	}
}

func TestUploadOwnershipAndGlobalRules(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	env.addMailbox(t, "mb2", "other@example.org", "Other", domain.ProviderGmail)
	ctx := context.Background()

	otherUpload := uploadBytes(t, env, "mb2", makePNG(t, 2, 2), "other.png", "image/png", true)
	att := uploadBytes(t, env, "mb2", []byte("data"), "doc.txt", "text/plain", false)

	// mb1 cannot reference mb2's uploads.
	for field, in := range map[string]DraftInput{
		"inlineUploadIds": {MailboxID: "mb1", BodyHTML: `<p>x</p><img data-upload-id="` + otherUpload.ID + `" alt="x">`},
		"attachmentIds":   {MailboxID: "mb1", Mode: ModePlain, BodyText: "x", AttachmentIDs: []string{otherUpload.ID}},
	} {
		_, err := env.svc.CreateDraft(ctx, in)
		var ure *UploadRefError
		if !errors.As(err, &ure) || !errors.Is(err, ErrUploadNotOwned) {
			t.Errorf("%s: err = %v, want ErrUploadNotOwned", field, err)
		}
	}
	_, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModePlain, BodyText: "x", AttachmentIDs: []string{att.ID}})
	if !errors.Is(err, ErrUploadNotOwned) {
		t.Fatalf("cross-mailbox attachment err = %v", err)
	}

	// Global uploads must be inline images and can be referenced by any draft.
	_, err = env.svc.UploadFile(ctx, UploadInput{Reader: bytes.NewReader([]byte("x")), Filename: "a.txt", MailboxID: GlobalMailbox, Inline: false})
	if err == nil || findFieldError(t, err, "mailboxId") == nil {
		t.Fatalf("non-inline global upload err = %v", err)
	}
	global := uploadBytes(t, env, GlobalMailbox, makePNG(t, 3, 3), "logo.png", "image/png", true)
	if global.MailboxID != GlobalMailbox {
		t.Fatal("global upload wrong scope")
	}
	if _, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		BodyHTML:  `<p>sig</p><img data-upload-id="` + global.ID + `" alt="logo">`,
	}); err != nil {
		t.Fatalf("global inline reference should be allowed: %v", err)
	}
	// Non-inline global attachment is rejected if somehow present.
	global.Inline = false
	if err := env.store.Uploads().UpdateUpload(ctx, global); err != nil {
		t.Fatal(err)
	}
	_, err = env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModePlain, BodyText: "x", AttachmentIDs: []string{global.ID}})
	if !errors.Is(err, ErrUploadNotOwned) {
		t.Fatalf("non-inline global attachment err = %v", err)
	}

	// Referencing an unknown upload reports pending; removing a stored file
	// reports missing; wrong kind for inline reports failed.
	_, err = env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", BodyHTML: `<img data-upload-id="upl_missing" alt="x">`})
	if !errors.Is(err, ErrUploadPending) {
		t.Fatalf("unknown upload err = %v, want ErrUploadPending", err)
	}
	ownAtt := uploadBytes(t, env, "mb1", []byte("note"), "note.txt", "text/plain", false)
	_, err = env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", BodyHTML: `<img data-upload-id="` + ownAtt.ID + `" alt="x">`})
	if !errors.Is(err, ErrUploadFailed) {
		t.Fatalf("non-inline used as inline err = %v, want ErrUploadFailed", err)
	}
	ownInline := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "ok.png", "image/png", true)
	if err := os.Remove(env.files.Root() + "/" + ownInline.StorageKey); err != nil {
		t.Fatal(err)
	}
	_, err = env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", BodyHTML: `<img data-upload-id="` + ownInline.ID + `" alt="x">`})
	if !errors.Is(err, ErrUploadMissing) {
		t.Fatalf("missing file err = %v, want ErrUploadMissing", err)
	}
}

func TestUploadDBFailureCleansFile(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	env.store.failCreateUpload = errors.New("db down")
	_, err := env.svc.UploadFile(ctx, UploadInput{
		Reader:    bytes.NewReader(makePNG(t, 2, 2)),
		Filename:  "a.png",
		MailboxID: "mb1",
		Inline:    true,
	})
	if err == nil {
		t.Fatal("expected DB error")
	}
	entries, _ := os.ReadDir(env.files.Root())
	if len(entries) != 0 {
		t.Fatalf("file not cleaned up after row failure: %d entries", len(entries))
	}
}

func TestDeleteUploadReferences(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	// Referenced by a saved draft.
	inDraft := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "d.png", "image/png", true)
	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", BodyHTML: `<p>x</p><img data-upload-id="` + inDraft.ID + `" alt="d">`})
	if err != nil {
		t.Fatal(err)
	}
	err = env.svc.DeleteUpload(ctx, inDraft.ID)
	var inUse *UploadInUseError
	if !errors.As(err, &inUse) || inUse.Reason != "draft" || !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("draft-referenced delete err = %v", err)
	}

	// Referenced by signature setting.
	inSig := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "s.png", "image/png", true)
	env.settings.setGlobal(t, settings.KeySignature, map[string]any{
		"html":            `<p>sig</p><img data-upload-id="` + inSig.ID + `" alt="sig">`,
		"text":            "sig",
		"inlineUploadIds": []string{inSig.ID},
	})
	err = env.svc.DeleteUpload(ctx, inSig.ID)
	if !errors.As(err, &inUse) || inUse.Reason != "signature" {
		t.Fatalf("signature-referenced delete err = %v", err)
	}

	// Referenced by an unresolved attempt.
	inAttempt := uploadBytes(t, env, "mb1", []byte("att"), "a.txt", "text/plain", false)
	attempt := &domain.SendAttempt{
		ID:              domain.NewID("att"),
		MailboxID:       "mb1",
		DraftID:         d.ID,
		DraftVersion:    d.Version,
		IdempotencyKey:  "pending-key",
		Status:          AttemptPending,
		FrozenUploadIDs: []string{inAttempt.ID},
		CreatedAt:       env.now,
		UpdatedAt:       env.now,
	}
	if err := env.store.Attempts().CreateAttempt(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	err = env.svc.DeleteUpload(ctx, inAttempt.ID)
	if !errors.As(err, &inUse) || inUse.Reason != "attempt" {
		t.Fatalf("attempt-referenced delete err = %v", err)
	}

	// Unreferenced upload deletes file + row.
	free := uploadBytes(t, env, "mb1", []byte("free"), "f.txt", "text/plain", false)
	if err := env.svc.DeleteUpload(ctx, free.ID); err != nil {
		t.Fatal(err)
	}
	if env.files.Exists(free.StorageKey) {
		t.Fatal("file still exists")
	}
	if _, err := env.svc.UploadInfo(ctx, free.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("row still exists: %v", err)
	}
	if err := env.svc.DeleteUpload(ctx, "upl_nope"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing delete err = %v", err)
	}
}

func TestCleanupOrphansKeepsReferences(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	// Old referenced uploads.
	uDraft := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "draft.png", "image/png", true)
	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", BodyHTML: `<img data-upload-id="` + uDraft.ID + `" alt="d">`})
	if err != nil {
		t.Fatal(err)
	}
	uSigList := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "sig1.png", "image/png", true)
	uSigHTML := uploadBytes(t, env, "mb1", makePNG(t, 2, 2), "sig2.png", "image/png", true)
	env.settings.setGlobal(t, settings.KeySignature, map[string]any{
		"html":            `<p>sig</p><img data-upload-id="` + uSigHTML.ID + `" alt="s">`,
		"inlineUploadIds": []string{uSigList.ID},
	})
	uPending := uploadBytes(t, env, "mb1", []byte("pending"), "p.txt", "text/plain", false)
	uUnknown := uploadBytes(t, env, "mb1", []byte("unknown"), "u.txt", "text/plain", false)
	uPartial := uploadBytes(t, env, "mb1", []byte("partial"), "partial.txt", "text/plain", false)
	pAttempt := &domain.SendAttempt{
		ID: "att_pending", MailboxID: "mb1", DraftID: d.ID, DraftVersion: d.Version,
		IdempotencyKey: "k-pending", Status: AttemptPending, FrozenUploadIDs: []string{uPending.ID},
		CreatedAt: env.now, UpdatedAt: env.now,
	}
	uAttempt := &domain.SendAttempt{
		ID: "att_unknown", MailboxID: "mb1", DraftID: "", DraftVersion: 0,
		IdempotencyKey: "k-unknown", Status: AttemptUnknown, FrozenUploadIDs: []string{uUnknown.ID},
		CreatedAt: env.now, UpdatedAt: env.now,
	}
	partialAttempt := &domain.SendAttempt{
		ID: "att_partial", MailboxID: "mb1", DraftID: "", DraftVersion: 0,
		IdempotencyKey: "k-partial", Status: AttemptPartial, FrozenUploadIDs: []string{uPartial.ID},
		CreatedAt: env.now, UpdatedAt: env.now,
	}
	if err := env.store.Attempts().CreateAttempt(ctx, pAttempt); err != nil {
		t.Fatal(err)
	}
	if err := env.store.Attempts().CreateAttempt(ctx, uAttempt); err != nil {
		t.Fatal(err)
	}
	if err := env.store.Attempts().CreateAttempt(ctx, partialAttempt); err != nil {
		t.Fatal(err)
	}
	uOld := uploadBytes(t, env, "mb1", []byte("old"), "old.txt", "text/plain", false)

	// Fresh orphan created after the grace cutoff.
	env.advance(2 * time.Hour)
	uNew := uploadBytes(t, env, "mb1", []byte("new"), "new.txt", "text/plain", false)

	removed, err := env.svc.CleanupOrphans(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	kept := []*domain.Upload{uDraft, uSigList, uSigHTML, uPending, uUnknown, uPartial, uNew}
	for _, u := range kept {
		if _, err := env.svc.UploadInfo(ctx, u.ID); err != nil {
			t.Errorf("referenced/fresh upload %s was purged: %v", u.ID, err)
		}
		if !env.files.Exists(u.StorageKey) {
			t.Errorf("referenced/fresh file %s removed", u.ID)
		}
	}
	if _, err := env.svc.UploadInfo(ctx, uOld.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("old orphan still has row: %v", err)
	}
	if env.files.Exists(uOld.StorageKey) {
		t.Fatal("old orphan file still present")
	}

	// A pending attempt blocks draft deletion.
	err = env.svc.DeleteDraft(ctx, d.ID)
	var sc *SendConflictError
	if !errors.As(err, &sc) || sc.Code != SendConflictInProgress {
		t.Fatalf("DeleteDraft with pending attempt err = %v", err)
	}
	// Once the pending attempt resolves, the draft can be deleted. Removing the
	// signature and waiting out the grace period reclaims all three uploads,
	// while the unknown attempt keeps its upload.
	pAttempt.Status = AttemptRejected
	if err := env.store.Attempts().UpdateAttempt(ctx, pAttempt); err != nil {
		t.Fatal(err)
	}
	if err := env.svc.DeleteDraft(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	env.settings.setGlobal(t, settings.KeySignature, map[string]any{"html": "", "text": "", "inlineUploadIds": []string{}})
	env.advance(2 * time.Hour)
	removed, err = env.svc.CleanupOrphans(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 5 { // uDraft, uSigList, uSigHTML, uPending, uNew
		t.Fatalf("second cleanup removed = %d, want 5", removed)
	}
	for _, u := range []*domain.Upload{uDraft, uSigList, uSigHTML, uPending, uNew} {
		if _, err := env.svc.UploadInfo(ctx, u.ID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("unreferenced upload %s not cleaned: %v", u.ID, err)
		}
	}
	for _, u := range []*domain.Upload{uUnknown, uPartial} {
		if _, err := env.svc.UploadInfo(ctx, u.ID); err != nil {
			t.Errorf("unresolved attempt upload %s was purged: %v", u.ID, err)
		}
	}
}

func TestCleanupOrphansKeepsUploadBoundToEditableDraft(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()

	d, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", BodyText: "editing"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := env.svc.UploadFile(ctx, UploadInput{
		Reader:    bytes.NewReader([]byte("draft-bound")),
		Filename:  "bound.txt",
		MailboxID: "mb1",
		DraftID:   d.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	u.CreatedAt = env.now.Add(-48 * time.Hour)
	if err := env.store.Uploads().UpdateUpload(ctx, u); err != nil {
		t.Fatal(err)
	}

	removed, err := env.svc.CleanupOrphans(ctx, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
	if _, err := env.svc.UploadInfo(ctx, u.ID); err != nil {
		t.Fatalf("draft-bound upload was purged: %v", err)
	}
	if !env.files.Exists(u.StorageKey) {
		t.Fatal("draft-bound file removed")
	}
}
