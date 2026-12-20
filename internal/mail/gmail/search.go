package gmail

import (
	"context"
	"net/url"
	"strconv"
	"strings"

	"mail/internal/domain"
)

func quoteGmailTerm(s string) string {
	s = singleLine(s)
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func dedupeTrimmed(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// Search translates a structured query into Gmail search operators and lists
// matching messages. Filters that Gmail cannot scope safely are reported in
// Unsupported/Partial instead of being dropped silently.
func (p *Provider) Search(ctx context.Context, q domain.SearchQuery) (domain.SearchPage, error) {
	textTerms := make([]string, 0, 5)
	if v := singleLine(q.From); v != "" {
		textTerms = append(textTerms, "from:"+quoteGmailTerm(v))
	}
	if v := singleLine(q.To); v != "" {
		textTerms = append(textTerms, "to:"+quoteGmailTerm(v))
	}
	if v := singleLine(q.Cc); v != "" {
		textTerms = append(textTerms, "cc:"+quoteGmailTerm(v))
	}
	if v := singleLine(q.Subject); v != "" {
		textTerms = append(textTerms, "subject:"+quoteGmailTerm(v))
	}
	if v := singleLine(q.Text); v != "" {
		textTerms = append(textTerms, quoteGmailTerm(v))
	}
	terms := make([]string, 0, 8)
	if len(textTerms) > 0 {
		if q.MatchAny && len(textTerms) > 1 {
			// Gmail braces group alternatives with OR semantics; dates, flags
			// and label scope stay outside the group and are ANDed.
			terms = append(terms, "{"+strings.Join(textTerms, " ")+"}")
		} else {
			terms = append(terms, textTerms...)
		}
	}
	if q.HasAttachment {
		terms = append(terms, "has:attachment")
	}
	if !q.Since.IsZero() {
		terms = append(terms, "since:"+q.Since.UTC().Format("2006/01/02"))
	}
	if !q.Before.IsZero() {
		terms = append(terms, "before:"+q.Before.UTC().Format("2006/01/02"))
	}
	if q.UnreadOnly {
		terms = append(terms, "is:unread")
	}
	if q.FlaggedOnly {
		terms = append(terms, "is:starred")
	}

	var (
		labelID     string
		unsupported []string
		partial     bool
		warning     string
	)
	folders := dedupeTrimmed(q.FolderIDs)
	switch len(folders) {
	case 0:
	case 1:
		labelID = folders[0]
	default:
		labels, err := p.listLabels(ctx)
		if err != nil {
			return domain.SearchPage{}, err
		}
		names := make(map[string]string, len(labels))
		for _, l := range labels {
			name := strings.TrimSpace(l.Name)
			if name == "" {
				name = l.ID
			}
			if l.ID != "" {
				names[l.ID] = name
			}
		}
		group := make([]string, 0, len(folders))
		missing := false
		for _, f := range folders {
			name, ok := names[f]
			if !ok || name == "" {
				missing = true
				break
			}
			group = append(group, "label:"+quoteGmailTerm(name))
		}
		if missing {
			unsupported = append(unsupported, "folderIds")
			partial = true
			warning = "folder filter could not be mapped to Gmail labels; results are not scoped to the requested folders"
		} else {
			terms = append(terms, "{"+strings.Join(group, " ")+"}")
		}
	}

	limit := q.Limit
	if limit <= 0 {
		limit = 25
	}
	if limit > 25 {
		limit = 25
	}
	query := url.Values{}
	if len(terms) > 0 {
		query.Set("q", strings.Join(terms, " "))
	}
	if labelID != "" {
		// Gmail returns messages carrying every labelIds value with AND
		// semantics, so labelIds is only used for a single-folder scope.
		query.Set("labelIds", labelID)
	}
	query.Set("maxResults", strconv.Itoa(limit))
	if q.PageToken != "" {
		query.Set("pageToken", q.PageToken)
	}
	var list messagesListResponse
	if err := p.doGETJSON(ctx, "/users/me/messages", query, &list); err != nil {
		return domain.SearchPage{}, err
	}
	messages := make([]domain.MessageMeta, 0, len(list.Messages))
	for _, ref := range list.Messages {
		if strings.TrimSpace(ref.ID) == "" {
			continue
		}
		m, err := p.fetchMetadata(ctx, ref.ID)
		if err != nil {
			return domain.SearchPage{}, err
		}
		meta, ok := p.toMessageMeta(m)
		if !ok {
			continue
		}
		messages = append(messages, *meta)
	}
	return domain.SearchPage{
		Messages:      messages,
		NextPageToken: list.NextPageToken,
		Unsupported:   unsupported,
		Partial:       partial,
		Warning:       warning,
	}, nil
}
