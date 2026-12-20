package graph

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"mail/internal/domain"
)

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

func kqlValue(raw string) string {
	s := singleLine(raw)
	s = strings.NewReplacer(`"`, " ", `\`, " ").Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return `""`
	}
	simple := true
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '@' || r == '.' || r == '_' || r == '-' || r == '+':
		default:
			simple = false
		}
	}
	if simple {
		return s
	}
	return `"` + s + `"`
}

func buildKQL(q domain.SearchQuery) string {
	textTerms := make([]string, 0, 5)
	if v := singleLine(q.From); v != "" {
		textTerms = append(textTerms, "from:"+kqlValue(v))
	}
	if v := singleLine(q.To); v != "" {
		textTerms = append(textTerms, "to:"+kqlValue(v))
	}
	if v := singleLine(q.Cc); v != "" {
		textTerms = append(textTerms, "cc:"+kqlValue(v))
	}
	if v := singleLine(q.Subject); v != "" {
		textTerms = append(textTerms, "subject:"+kqlValue(v))
	}
	if v := singleLine(q.Text); v != "" {
		textTerms = append(textTerms, kqlValue(v))
	}
	inner := make([]string, 0, 8)
	if len(textTerms) > 0 {
		if q.MatchAny && len(textTerms) > 1 {
			// Parenthesize the OR group so dates and attachment filters remain
			// conjunctive with it.
			inner = append(inner, "("+strings.Join(textTerms, " OR ")+")")
		} else {
			inner = append(inner, textTerms...)
		}
	}
	if !q.Since.IsZero() {
		inner = append(inner, "received>="+q.Since.UTC().Format("2006-01-02"))
	}
	if !q.Before.IsZero() {
		inner = append(inner, "received<="+q.Before.UTC().Format("2006-01-02"))
	}
	if q.HasAttachment {
		inner = append(inner, "hasAttachments:true")
	}
	if len(inner) == 0 {
		return ""
	}
	joined := strings.Join(inner, " ")
	return `"` + strings.ReplaceAll(joined, `"`, `\"`) + `"`
}

func buildODataFilter(q domain.SearchQuery) string {
	clauses := make([]string, 0, 4)
	if !q.Since.IsZero() {
		clauses = append(clauses, "receivedDateTime ge "+q.Since.UTC().Format(time.RFC3339))
	}
	if !q.Before.IsZero() {
		clauses = append(clauses, "receivedDateTime lt "+q.Before.UTC().Format(time.RFC3339))
	}
	if q.UnreadOnly {
		clauses = append(clauses, "isRead eq false")
	}
	if q.FlaggedOnly {
		clauses = append(clauses, "flag/flagStatus eq 'flagged'")
	}
	if q.HasAttachment {
		clauses = append(clauses, "hasAttachments eq true")
	}
	return strings.Join(clauses, " and ")
}

// Search runs either Graph $search (KQL) for text/from/to/subject queries or
// an OData $filter for flag/date-only queries. Filters that Graph cannot
// combine reliably are listed in Unsupported and Partial instead of being
// silently ignored.
func (p *Provider) Search(ctx context.Context, q domain.SearchQuery) (domain.SearchPage, error) {
	folders := dedupeTrimmed(q.FolderIDs)
	var (
		unsupported []string
		partial     bool
		warning     string
		scopeFolder string
		basePath    string
	)
	switch len(folders) {
	case 0:
		basePath = "/me/messages"
	case 1:
		scopeFolder = folders[0]
		basePath = "/me/mailFolders/" + url.PathEscape(scopeFolder) + "/messages"
	default:
		// Graph search cannot scope one request to several folders; surface
		// the dropped scope explicitly rather than returning unscoped results
		// silently.
		unsupported = append(unsupported, "folderIds")
		partial = true
		basePath = "/me/messages"
	}

	hasSearchTerm := strings.TrimSpace(q.From) != "" || strings.TrimSpace(q.To) != "" || strings.TrimSpace(q.Cc) != "" ||
		strings.TrimSpace(q.Subject) != "" || strings.TrimSpace(q.Text) != ""
	limit := q.Limit
	if limit <= 0 || limit > 25 {
		limit = 25
	}
	query := url.Values{}
	query.Set("$top", strconv.Itoa(limit))
	query.Set("$select", messageSelect)
	if hasSearchTerm {
		kql := buildKQL(q)
		if kql != "" {
			query.Set("$search", kql)
		}
		if q.UnreadOnly {
			unsupported = append(unsupported, "unreadOnly")
			partial = true
		}
		if q.FlaggedOnly {
			unsupported = append(unsupported, "flaggedOnly")
			partial = true
		}
	} else {
		if filter := buildODataFilter(q); filter != "" {
			query.Set("$filter", filter)
		}
		query.Set("$orderby", "receivedDateTime desc")
	}
	if len(unsupported) > 0 {
		warning = "Microsoft Graph cannot apply these filters to this query: " + strings.Join(unsupported, ", ")
	}

	var fullURL string
	var err error
	if strings.TrimSpace(q.PageToken) != "" {
		fullURL, err = p.validateLink(q.PageToken)
	} else {
		fullURL = p.endpoint(basePath, query)
	}
	if err != nil {
		return domain.SearchPage{}, err
	}
	var resp graphListResponse
	if err := p.getJSONURL(ctx, fullURL, &resp); err != nil {
		return domain.SearchPage{}, err
	}
	seen := make(map[string]bool, len(resp.Value))
	messages := make([]domain.MessageMeta, 0, len(resp.Value))
	for i := range resp.Value {
		m := &resp.Value[i]
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		meta, ok := p.toMessageMeta(m, scopeFolder)
		if !ok {
			continue
		}
		messages = append(messages, *meta)
	}
	return domain.SearchPage{
		Messages:      messages,
		NextPageToken: strings.TrimSpace(resp.NextLink),
		Unsupported:   unsupported,
		Partial:       partial,
		Warning:       warning,
	}, nil
}
