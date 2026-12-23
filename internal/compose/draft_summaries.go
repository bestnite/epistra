package compose

import (
	"context"
	"sort"
	"strings"

	"mail/internal/domain"
)

const draftPreviewMaxRunes = 400

// editableDraftLister is an optional store capability that filters editable
// drafts in SQL. Stores without it fall back to paging every draft and
// filtering in memory.
type editableDraftLister interface {
	ListEditableDrafts(ctx context.Context, mailboxID string) ([]domain.Draft, error)
}

// draftSummaryLister is an optional store capability that returns header
// fields plus a bounded preview without loading full body or quote columns.
type draftSummaryLister interface {
	ListDraftSummaries(ctx context.Context, mailboxID string) ([]domain.Draft, error)
}

// ListDraftSummaries returns editable drafts ordered newest updated first with
// header fields and a bounded plain-text preview. Full body and quote fields
// are intentionally empty; callers fetch GetDraft for complete content.
func (s *Service) ListDraftSummaries(ctx context.Context, mailboxID string) ([]domain.Draft, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	mailboxID = strings.TrimSpace(mailboxID)
	if mailboxID != "" {
		if _, err := s.lookupMailbox(ctx, mailboxID); err != nil {
			return nil, err
		}
	}
	var out []domain.Draft
	var err error
	repo, projected := s.store.Drafts().(draftSummaryLister)
	if projected {
		out, err = repo.ListDraftSummaries(ctx, mailboxID)
	} else {
		out, err = s.ListDrafts(ctx, mailboxID)
	}
	if err != nil {
		return nil, err
	}
	// Both list methods return editable drafts ordered by update time.
	for i := range out {
		d := &out[i]
		if projected {
			d.Preview = draftPreviewText(d.Mode, d.Preview)
		} else {
			raw := d.BodyText
			if strings.TrimSpace(raw) == "" {
				raw = htmlToText(d.BodyHTML)
			}
			d.Preview = boundedPreviewText(raw)
		}
		d.BodyHTML, d.BodyText, d.QuoteHTML, d.QuoteText = "", "", "", ""
	}
	return out, nil
}

// draftPreviewText normalizes a store projection into a bounded plain-text
// preview. Rich previews that still contain HTML markup are converted first.
func draftPreviewText(mode, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if mode == ModeRich && strings.Contains(raw, "<") {
		raw = htmlToText(raw)
	}
	return boundedPreviewText(raw)
}

func boundedPreviewText(raw string) string {
	text := strings.Join(strings.Fields(raw), " ")
	if text == "" {
		return ""
	}
	runes := []rune(text)
	if len(runes) > draftPreviewMaxRunes {
		text = strings.TrimSpace(string(runes[:draftPreviewMaxRunes]))
	}
	return text
}

func sortDraftsByUpdated(out []domain.Draft) {
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
}
