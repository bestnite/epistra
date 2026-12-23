package compose

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

func TestListDraftSummariesFallback(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	env.addMailbox(t, "mb2", "other@example.org", "Other", domain.ProviderGmail)
	ctx := context.Background()

	longHTML := "<p>" + strings.Repeat("rich body ", 200) + "</p><blockquote>quote only</blockquote>"
	draft, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID:     "mb1",
		Mode:          ModeRich,
		Subject:       "Rich",
		To:            []domain.Address{{Email: "alice@example.org"}},
		BodyHTML:      longHTML,
		QuoteHTML:     "<blockquote>QUOTED HTML</blockquote>",
		QuoteText:     "QUOTED TEXT",
		AttachmentIDs: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb1",
		Mode:      ModePlain,
		Subject:   "Plain",
		To:        []domain.Address{{Email: "bob@example.org"}},
		BodyText:  strings.Repeat("plain body ", 100),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.CreateDraft(ctx, DraftInput{
		MailboxID: "mb2",
		Mode:      ModePlain,
		Subject:   "Other",
		BodyText:  "other body",
	}); err != nil {
		t.Fatal(err)
	}
	// Sent and discarded rows must not appear in summaries.
	sent, err := env.svc.CreateDraft(ctx, DraftInput{MailboxID: "mb1", Mode: ModePlain, Subject: "Sent", BodyText: "sent"})
	if err != nil {
		t.Fatal(err)
	}
	sent.Status = StatusSent
	if err := env.store.UpdateDraft(ctx, sent, sent.Version); err != nil {
		t.Fatal(err)
	}

	list, err := env.svc.ListDraftSummaries(ctx, "mb1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("summaries = %d: %+v", len(list), list)
	}
	found := false
	for _, d := range list {
		if d.BodyHTML != "" || d.BodyText != "" || d.QuoteHTML != "" || d.QuoteText != "" {
			t.Fatalf("summary kept body/quote: %+v", d)
		}
		if strings.Contains(d.Preview, "<") || strings.Contains(d.Preview, "QUOTED") {
			t.Fatalf("summary preview not plain body text: %q", d.Preview)
		}
		if len([]rune(d.Preview)) > draftPreviewMaxRunes {
			t.Fatalf("summary preview too long: %d", len([]rune(d.Preview)))
		}
		if d.ID == draft.ID {
			found = true
			if d.Mode != ModeRich || d.Subject != "Rich" || !strings.HasPrefix(d.Preview, "rich body") {
				t.Fatalf("rich summary = %+v", d)
			}
		}
	}
	if !found {
		t.Fatalf("missing rich summary in %+v", list)
	}
	if _, err := env.svc.ListDraftSummaries(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing mailbox err = %v, want ErrNotFound", err)
	}

	all, err := env.svc.ListDraftSummaries(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("all summaries = %+v", all)
	}
	for _, d := range all {
		if d.BodyHTML != "" || d.BodyText != "" || d.QuoteHTML != "" || d.QuoteText != "" {
			t.Fatalf("global summary kept body/quote: %+v", d)
		}
	}

	// Existing full list still returns full content and excludes non-drafts.
	full, err := env.svc.ListDrafts(ctx, "mb1")
	if err != nil {
		t.Fatal(err)
	}
	if len(full) != 2 {
		t.Fatalf("full drafts = %d", len(full))
	}
	for _, d := range full {
		if d.ID == draft.ID && (!strings.Contains(d.BodyHTML, "rich body") || d.QuoteText != "QUOTED TEXT") {
			t.Fatalf("full draft content lost: %+v", d)
		}
	}
}

type summaryCapableStore struct {
	*fakeStore
	summaryRows   []domain.Draft
	editableRows  []domain.Draft
	summaryCalls  int
	editableCalls int
}

func (s *summaryCapableStore) Drafts() domain.DraftRepo {
	return &summaryCapableRepo{fakeStore: s.fakeStore, parent: s}
}

type summaryCapableRepo struct {
	*fakeStore
	parent *summaryCapableStore
}

func (r *summaryCapableRepo) ListDraftSummaries(ctx context.Context, mailboxID string) ([]domain.Draft, error) {
	r.parent.summaryCalls++
	out := make([]domain.Draft, 0, len(r.parent.summaryRows))
	for _, d := range r.parent.summaryRows {
		if mailboxID != "" && d.MailboxID != mailboxID {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

func (r *summaryCapableRepo) ListEditableDrafts(ctx context.Context, mailboxID string) ([]domain.Draft, error) {
	r.parent.editableCalls++
	out := make([]domain.Draft, 0, len(r.parent.editableRows))
	for _, d := range r.parent.editableRows {
		if mailboxID != "" && d.MailboxID != mailboxID {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

func TestListDraftSummariesUsesOptionalStoreCapability(t *testing.T) {
	env := newTestEnv(t)
	env.addMailbox(t, "mb1", "me@example.org", "Me", domain.ProviderGmail)
	ctx := context.Background()
	now := env.now
	store := &summaryCapableStore{
		fakeStore: env.store,
		summaryRows: []domain.Draft{
			{
				ID: "dr_a", MailboxID: "mb1", Version: 1, Mode: ModeRich, Subject: "A",
				BodyHTML: "SHOULD BE CLEARED", QuoteText: "SHOULD BE CLEARED",
				Preview: "<p>" + strings.Repeat("hello ", 120) + "<b>end</b></p>",
				Status:  StatusDraft, UpdatedAt: now,
			},
			{
				ID: "dr_b", MailboxID: "mb1", Version: 2, Mode: ModePlain, Subject: "B",
				Preview: "older body", Status: StatusDraft, UpdatedAt: now.Add(-time.Minute),
			},
			{
				ID: "dr_other", MailboxID: "mb2", Version: 1, Mode: ModePlain, Subject: "Other",
				Preview: "other", Status: StatusDraft, UpdatedAt: now,
			},
		},
		editableRows: []domain.Draft{
			{ID: "dr_a", MailboxID: "mb1", Version: 1, Mode: ModePlain, Subject: "A",
				BodyText: "full body", Status: StatusDraft, UpdatedAt: now},
		},
	}
	svc := NewService(store, env.settings, env.providers, env.files)
	svc.now = func() time.Time { return env.now }

	list, err := svc.ListDraftSummaries(ctx, "mb1")
	if err != nil {
		t.Fatal(err)
	}
	if store.summaryCalls != 1 {
		t.Fatalf("summary capability calls = %d", store.summaryCalls)
	}
	if len(list) != 2 || list[0].ID != "dr_a" || list[1].ID != "dr_b" {
		t.Fatalf("summary list order = %+v", list)
	}
	if list[0].BodyHTML != "" || list[0].QuoteText != "" {
		t.Fatalf("summary did not clear heavy fields: %+v", list[0])
	}
	if strings.Contains(list[0].Preview, "<") || !strings.HasPrefix(list[0].Preview, "hello hello") {
		t.Fatalf("summary preview = %q", list[0].Preview)
	}
	if len([]rune(list[0].Preview)) > draftPreviewMaxRunes {
		t.Fatalf("summary preview len = %d", len([]rune(list[0].Preview)))
	}

	full, err := svc.ListDrafts(ctx, "mb1")
	if err != nil {
		t.Fatal(err)
	}
	if store.editableCalls != 1 {
		t.Fatalf("editable capability calls = %d", store.editableCalls)
	}
	if len(full) != 1 || full[0].BodyText != "full body" {
		t.Fatalf("editable capability result = %+v", full)
	}
}
