package store

import (
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func draftSummaryFixture(id, mailboxID, mode, status, subject, bodyHTML, bodyText string, updatedAt time.Time) *domain.Draft {
	return &domain.Draft{
		ID:               id,
		MailboxID:        mailboxID,
		Version:          3,
		Mode:             mode,
		Subject:          subject,
		To:               []domain.Address{{Name: "Alice", Email: "alice@example.org"}},
		Cc:               []domain.Address{{Email: "cc@example.org"}},
		FromName:         "Sender",
		FromEmail:        "sender@example.org",
		Priority:         "high",
		RequestReceipt:   true,
		ReplyTo:          "reply@example.org",
		InReplyTo:        "<parent@example.org>",
		References:       "<root@example.org>",
		BodyHTML:         bodyHTML,
		BodyText:         bodyText,
		QuoteHTML:        "<blockquote>QUOTED HTML</blockquote>",
		QuoteText:        "QUOTED TEXT",
		InlineUploadIDs:  []string{"upl_inline"},
		AttachmentIDs:    []string{"upl_attach"},
		Status:           status,
		SignatureAuto:    true,
		UnsubscribeDraft: false,
		CreatedAt:        updatedAt.Add(-time.Hour),
		UpdatedAt:        updatedAt,
	}
}

func TestListDraftSummariesAndEditableDrafts(t *testing.T) {
	s := openTestSQLite(t)
	ctx := testCtx(t)
	noErr(t, s.Mailboxes().CreateMailbox(ctx, &domain.Mailbox{
		ID: "mb_a", Name: "A", Provider: domain.ProviderGmail, Email: "a@example.org",
		State: domain.MailboxActive, CreatedAt: at(1), UpdatedAt: at(1),
	}))
	noErr(t, s.Mailboxes().CreateMailbox(ctx, &domain.Mailbox{
		ID: "mb_b", Name: "B", Provider: domain.ProviderGmail, Email: "b@example.org",
		State: domain.MailboxActive, CreatedAt: at(1), UpdatedAt: at(1),
	}))

	longPlain := strings.Repeat("plain body ", 80)
	longRich := strings.Repeat("<p>rich body</p>", 120)
	tieAt := at(500)
	drafts := []*domain.Draft{
		draftSummaryFixture("dr_plain", "mb_a", "plain", "draft", "Plain", "", longPlain, at(300)),
		draftSummaryFixture("dr_rich", "mb_a", "rich", "draft", "Rich", longRich, "", at(400)),
		draftSummaryFixture("dr_sent", "mb_a", "plain", "sent", "Sent", "", "sent body", at(450)),
		draftSummaryFixture("dr_discarded", "mb_a", "plain", "discarded", "Discarded", "", "discarded body", at(460)),
		draftSummaryFixture("dr_b", "mb_b", "plain", "draft", "Bee", "", "b body", at(350)),
		draftSummaryFixture("dr_orphan", "mb_missing", "plain", "draft", "Orphan", "", "orphan body", at(600)),
		draftSummaryFixture("dr_tie_b", "mb_a", "plain", "draft", "Tie B", "", "tie b", tieAt),
		draftSummaryFixture("dr_tie_a", "mb_a", "plain", "draft", "Tie A", "", "tie a", tieAt),
	}
	for _, d := range drafts {
		noErr(t, s.Drafts().CreateDraft(ctx, d))
	}
	repo := s.Drafts().(*draftRepo)

	summaries, err := repo.ListDraftSummaries(ctx, "mb_a")
	noErr(t, err)
	wantA := []string{"dr_tie_a", "dr_tie_b", "dr_rich", "dr_plain"}
	if len(summaries) != len(wantA) {
		t.Fatalf("summaries mb_a = %d rows: %+v", len(summaries), summaries)
	}
	for i, id := range wantA {
		if summaries[i].ID != id {
			t.Fatalf("summary order[%d] = %q, want %q", i, summaries[i].ID, id)
		}
	}
	byID := make(map[string]domain.Draft, len(summaries))
	for _, d := range summaries {
		byID[d.ID] = d
		if d.BodyHTML != "" || d.BodyText != "" || d.QuoteHTML != "" || d.QuoteText != "" {
			t.Fatalf("summary %q loaded body/quote fields: %+v", d.ID, d)
		}
		if strings.Contains(d.Preview, "QUOTED") {
			t.Fatalf("summary %q preview contains quote: %q", d.ID, d.Preview)
		}
		if d.Preview == "" {
			t.Fatalf("summary %q preview is empty", d.ID)
		}
	}
	if len([]rune(byID["dr_plain"].Preview)) > 400 {
		t.Fatalf("plain preview not bounded: %d runes", len([]rune(byID["dr_plain"].Preview)))
	}
	if len([]rune(byID["dr_rich"].Preview)) > 1200 {
		t.Fatalf("rich preview not bounded: %d runes", len([]rune(byID["dr_rich"].Preview)))
	}
	if !strings.HasPrefix(strings.TrimSpace(byID["dr_plain"].Preview), "plain body") {
		t.Fatalf("plain preview = %q", byID["dr_plain"].Preview)
	}
	if !strings.HasPrefix(byID["dr_rich"].Preview, "<p>rich body</p>") {
		t.Fatalf("rich preview = %q", byID["dr_rich"].Preview)
	}
	plain := byID["dr_plain"]
	if plain.Version != 3 || plain.Mode != "plain" || plain.Subject != "Plain" ||
		plain.FromName != "Sender" || plain.FromEmail != "sender@example.org" ||
		plain.Priority != "high" || !plain.RequestReceipt || plain.ReplyTo != "reply@example.org" ||
		len(plain.To) != 1 || plain.To[0].Email != "alice@example.org" ||
		len(plain.Cc) != 1 || len(plain.InlineUploadIDs) != 1 || len(plain.AttachmentIDs) != 1 ||
		plain.Status != "draft" || !plain.SignatureAuto {
		t.Fatalf("summary header fields lost: %+v", plain)
	}

	allSummaries, err := repo.ListDraftSummaries(ctx, "")
	noErr(t, err)
	wantAll := []string{"dr_tie_a", "dr_tie_b", "dr_rich", "dr_b", "dr_plain"}
	if len(allSummaries) != len(wantAll) {
		t.Fatalf("global summaries = %+v", allSummaries)
	}
	for i, id := range wantAll {
		if allSummaries[i].ID != id {
			t.Fatalf("global summary order[%d] = %q, want %q", i, allSummaries[i].ID, id)
		}
	}

	editable, err := repo.ListEditableDrafts(ctx, "mb_a")
	noErr(t, err)
	if len(editable) != len(wantA) {
		t.Fatalf("editable mb_a = %d rows: %+v", len(editable), editable)
	}
	for i, id := range wantA {
		if editable[i].ID != id {
			t.Fatalf("editable order[%d] = %q, want %q", i, editable[i].ID, id)
		}
	}
	fullPlain := editable[3]
	if fullPlain.ID != "dr_plain" || fullPlain.BodyText != longPlain ||
		fullPlain.QuoteText != "QUOTED TEXT" || fullPlain.QuoteHTML == "" {
		t.Fatalf("editable draft did not keep full content: id=%q body=%d quote=%q",
			fullPlain.ID, len(fullPlain.BodyText), fullPlain.QuoteText)
	}

	allEditable, err := repo.ListEditableDrafts(ctx, "")
	noErr(t, err)
	if len(allEditable) != len(wantAll) {
		t.Fatalf("global editable = %+v", allEditable)
	}
	for i, id := range wantAll {
		if allEditable[i].ID != id {
			t.Fatalf("global editable order[%d] = %q, want %q", i, allEditable[i].ID, id)
		}
	}

	missing, err := repo.ListDraftSummaries(ctx, "mb_none")
	noErr(t, err)
	if missing == nil || len(missing) != 0 {
		t.Fatalf("missing summaries = %#v", missing)
	}
}
