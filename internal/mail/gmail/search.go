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

func gmailConditionTerm(cond domain.SearchCondition) (string, bool) {
	textField := func(prefix, value string, negate bool) (string, bool) {
		term := prefix + quoteGmailTerm(value)
		if negate {
			term = "-" + term
		}
		return term, true
	}
	negate := cond.Op == domain.SearchOpNotContains
	switch cond.Field {
	case domain.SearchFieldFrom:
		if cond.Op != domain.SearchOpContains && !negate {
			return "", false
		}
		return textField("from:", cond.Value, negate)
	case domain.SearchFieldTo:
		if cond.Op != domain.SearchOpContains && !negate {
			return "", false
		}
		return textField("to:", cond.Value, negate)
	case domain.SearchFieldCc:
		if cond.Op != domain.SearchOpContains && !negate {
			return "", false
		}
		return textField("cc:", cond.Value, negate)
	case domain.SearchFieldSubject:
		if cond.Op != domain.SearchOpContains && !negate {
			return "", false
		}
		return textField("subject:", cond.Value, negate)
	case domain.SearchFieldBody:
		// Gmail has no body-only operator; bare terms also match headers.
		return "", false
	case domain.SearchFieldDate:
		day, err := domain.SearchConditionDay(cond.Value)
		if err != nil {
			return "", false
		}
		switch cond.Op {
		case domain.SearchOpBefore:
			return "before:" + day.Format("2006/01/02"), true
		case domain.SearchOpAfter:
			return "after:" + day.Format("2006/01/02"), true
		}
		return "", false
	case domain.SearchFieldSize:
		n, err := domain.SearchConditionBytes(cond.Value)
		if err != nil {
			return "", false
		}
		if cond.Op == domain.SearchOpLarger {
			return "larger:" + strconv.FormatInt(n, 10), true
		}
		if cond.Op == domain.SearchOpSmaller {
			return "smaller:" + strconv.FormatInt(n, 10), true
		}
		return "", false
	case domain.SearchFieldUnread:
		if cond.Op != domain.SearchOpIs && cond.Op != domain.SearchOpIsNot {
			return "", false
		}
		if cond.Op == domain.SearchOpIs {
			return "is:unread", true
		}
		return "is:read", true
	case domain.SearchFieldFlagged:
		if cond.Op != domain.SearchOpIs && cond.Op != domain.SearchOpIsNot {
			return "", false
		}
		if cond.Op == domain.SearchOpIs {
			return "is:starred", true
		}
		return "-is:starred", true
	case domain.SearchFieldAttachment:
		if cond.Op != domain.SearchOpIs && cond.Op != domain.SearchOpIsNot {
			return "", false
		}
		if cond.Op == domain.SearchOpIs {
			return "has:attachment", true
		}
		return "-has:attachment", true
	}
	return "", false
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
	appliedConditions := make([]string, 0, len(q.Conditions))
	for _, cond := range q.Conditions {
		term, ok := gmailConditionTerm(cond)
		if !ok {
			unsupported = append(unsupported, cond.Field+":"+cond.Op)
			partial = true
			continue
		}
		appliedConditions = append(appliedConditions, term)
	}
	if len(appliedConditions) > 0 {
		if q.MatchAny && len(appliedConditions) > 1 {
			terms = append(terms, "{"+strings.Join(appliedConditions, " ")+"}")
		} else {
			terms = append(terms, appliedConditions...)
		}
	}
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
	ids := make([]string, 0, len(list.Messages))
	seen := make(map[string]bool, len(list.Messages))
	for _, ref := range list.Messages {
		id := strings.TrimSpace(ref.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
		if len(ids) >= limit {
			break
		}
	}
	messages, err := p.fetchPageMetadata(ctx, ids, false)
	if err != nil {
		return domain.SearchPage{}, err
	}
	if messages == nil {
		// Keep the empty result non-nil regardless of whether the listing
		// contained any message references.
		messages = make([]domain.MessageMeta, 0)
	}
	return domain.SearchPage{
		Messages:      messages,
		NextPageToken: list.NextPageToken,
		Unsupported:   unsupported,
		Partial:       partial,
		Warning:       warning,
	}, nil
}
