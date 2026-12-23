package api

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
	"mail/internal/settings"
)

type searchLocalInput struct {
	Session    string `cookie:"mail_session"`
	Q          string `query:"q"`
	MailboxID  string `query:"mailboxId"`
	FolderID   string `query:"folderId"`
	FolderRole string `query:"folderRole"`
	From       string `query:"from"`
	To         string `query:"to"`
	Cc         string `query:"cc"`
	Subject    string `query:"subject"`
	Attachment bool   `query:"attachment"`
	Match      string `query:"match"`
	Since      string `query:"since"`
	Before     string `query:"before"`
	Unread     bool   `query:"unread"`
	Flagged    bool   `query:"flagged"`
	Conditions string `query:"conditions"`
	Limit      int    `query:"limit"`
	Cursor     string `query:"cursor"`
	BeforeTime string `query:"beforeTime"`
	BeforeID   string `query:"beforeId"`
}

type searchLocalBody struct {
	Messages   []messageRow   `json:"messages"`
	Total      *int           `json:"total,omitempty"`
	NextCursor *messageCursor `json:"nextCursor,omitempty"`
}

type searchLocalOutput struct {
	Body searchLocalBody
}

func searchTextNeedle(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	return strings.ToLower(s)
}

func localAddressNeedle(raw string, emailOnly bool) (needle string, parsed bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if norm, err := domain.NormalizeEmail(s); err == nil {
		return strings.ToLower(norm), true
	}
	return strings.ToLower(s), false
}

type localSearchFilter struct {
	from          string
	to            string
	cc            string
	subject       string
	text          string
	fromParsed    bool
	toParsed      bool
	ccParsed      bool
	since         time.Time
	before        time.Time
	unreadOnly    bool
	flaggedOnly   bool
	hasAttachment bool
	matchAny      bool
	conditions    []localSearchCondition
}

type localSearchCondition struct {
	field       string
	op          string
	value       string
	valueParsed bool
	day         time.Time
	size        int64
}

func localAddrMatches(addrs []domain.Address, needle string, parsed bool) bool {
	for _, addr := range addrs {
		if strings.Contains(strings.ToLower(addr.Email), needle) {
			return true
		}
		if !parsed && strings.Contains(strings.ToLower(addr.Name), needle) {
			return true
		}
	}
	return false
}

func localTextMatches(m domain.MessageMeta, needle string) bool {
	if strings.Contains(strings.ToLower(m.Subject), needle) ||
		strings.Contains(strings.ToLower(m.FromName), needle) ||
		strings.Contains(strings.ToLower(m.FromAddress), needle) ||
		strings.Contains(strings.ToLower(m.Snippet), needle) {
		return true
	}
	return localAddrMatches(m.To, needle, false) || localAddrMatches(m.Cc, needle, false)
}

func localTextConditionMatch(value, needle, op string) bool {
	v := strings.ToLower(value)
	n := strings.ToLower(needle)
	var positive bool
	switch strings.TrimPrefix(op, "not_") {
	case domain.SearchOpContains:
		positive = strings.Contains(v, n)
	case domain.SearchOpEquals:
		positive = v == n
	case domain.SearchOpBeginsWith:
		positive = strings.HasPrefix(v, n)
	case domain.SearchOpEndsWith:
		positive = strings.HasSuffix(v, n)
	default:
		positive = false
	}
	if strings.HasPrefix(op, "not_") {
		return !positive
	}
	return positive
}

func localAddrConditionMatch(addrs []domain.Address, needle string, parsed bool, op string) bool {
	positiveOp := strings.TrimPrefix(op, "not_")
	matched := false
	for _, addr := range addrs {
		candidates := []string{addr.Email}
		if !parsed {
			candidates = append(candidates, addr.Name)
		}
		for _, candidate := range candidates {
			v := strings.ToLower(candidate)
			n := strings.ToLower(needle)
			switch positiveOp {
			case domain.SearchOpContains:
				matched = strings.Contains(v, n)
			case domain.SearchOpEquals:
				matched = v == n
			case domain.SearchOpBeginsWith:
				matched = strings.HasPrefix(v, n)
			case domain.SearchOpEndsWith:
				matched = strings.HasSuffix(v, n)
			}
			if matched {
				break
			}
		}
		if matched {
			break
		}
	}
	if strings.HasPrefix(op, "not_") {
		return !matched
	}
	return matched
}

func localConditionMatches(m domain.MessageMeta, cond localSearchCondition) bool {
	switch cond.field {
	case domain.SearchFieldFrom:
		return localAddrConditionMatch([]domain.Address{{Name: m.FromName, Email: m.FromAddress}}, cond.value, cond.valueParsed, cond.op)
	case domain.SearchFieldTo:
		return localAddrConditionMatch(m.To, cond.value, cond.valueParsed, cond.op)
	case domain.SearchFieldCc:
		return localAddrConditionMatch(m.Cc, cond.value, cond.valueParsed, cond.op)
	case domain.SearchFieldSubject:
		return localTextConditionMatch(m.Subject, cond.value, cond.op)
	case domain.SearchFieldDate:
		if cond.op == domain.SearchOpBefore {
			return m.ReceivedAt.Before(cond.day)
		}
		if cond.op == domain.SearchOpAfter {
			return !m.ReceivedAt.Before(cond.day.Add(24 * time.Hour))
		}
	case domain.SearchFieldSize:
		if cond.op == domain.SearchOpLarger {
			return m.Size > cond.size
		}
		if cond.op == domain.SearchOpSmaller {
			return m.Size < cond.size
		}
	case domain.SearchFieldUnread:
		if cond.op == domain.SearchOpIs {
			return m.Unread
		}
		return !m.Unread
	case domain.SearchFieldFlagged:
		if cond.op == domain.SearchOpIs {
			return m.Flagged
		}
		return !m.Flagged
	case domain.SearchFieldAttachment:
		if cond.op == domain.SearchOpIs {
			return m.HasAttachments
		}
		return !m.HasAttachments
	}
	return false
}

func localConditionsMatch(m domain.MessageMeta, conds []localSearchCondition, matchAny bool) bool {
	if len(conds) == 0 {
		return true
	}
	if matchAny {
		for _, cond := range conds {
			if localConditionMatches(m, cond) {
				return true
			}
		}
		return false
	}
	for _, cond := range conds {
		if !localConditionMatches(m, cond) {
			return false
		}
	}
	return true
}

func compileLocalSearchConditions(items []domain.SearchCondition) []localSearchCondition {
	out := make([]localSearchCondition, 0, len(items))
	for _, item := range items {
		cond := localSearchCondition{field: item.Field, op: item.Op, value: item.Value}
		switch item.Field {
		case domain.SearchFieldFrom, domain.SearchFieldTo, domain.SearchFieldCc:
			cond.value, cond.valueParsed = localAddressNeedle(item.Value, item.Field != domain.SearchFieldFrom)
		case domain.SearchFieldDate:
			if day, ok := conditionDayStart(item.Value); ok {
				cond.day = day
			}
		case domain.SearchFieldSize:
			if n, err := domain.SearchConditionBytes(item.Value); err == nil {
				cond.size = n
			}
		}
		out = append(out, cond)
	}
	return out
}

func localMetaMatches(m domain.MessageMeta, f localSearchFilter) bool {
	if f.unreadOnly && !m.Unread {
		return false
	}
	if f.flaggedOnly && !m.Flagged {
		return false
	}
	if f.hasAttachment && !m.HasAttachments {
		return false
	}
	if !f.since.IsZero() && m.ReceivedAt.Before(f.since) {
		return false
	}
	if !f.before.IsZero() && m.ReceivedAt.After(f.before) {
		return false
	}
	if !localConditionsMatch(m, f.conditions, f.matchAny) {
		return false
	}
	textChecks := make([]bool, 0, 5)
	if f.from != "" {
		match := strings.Contains(strings.ToLower(m.FromAddress), f.from)
		if !match && !f.fromParsed {
			match = strings.Contains(strings.ToLower(m.FromName), f.from)
		}
		textChecks = append(textChecks, match)
	}
	if f.to != "" {
		textChecks = append(textChecks, localAddrMatches(m.To, f.to, f.toParsed))
	}
	if f.cc != "" {
		textChecks = append(textChecks, localAddrMatches(m.Cc, f.cc, f.ccParsed))
	}
	if f.subject != "" {
		textChecks = append(textChecks, strings.Contains(strings.ToLower(m.Subject), f.subject))
	}
	if f.text != "" {
		textChecks = append(textChecks, localTextMatches(m, f.text))
	}
	if len(textChecks) == 0 {
		return true
	}
	if f.matchAny {
		for _, ok := range textChecks {
			if ok {
				return true
			}
		}
		return false
	}
	for _, ok := range textChecks {
		if !ok {
			return false
		}
	}
	return true
}

func encodeLocalSearchCursor(before time.Time, id string) string {
	raw := before.UTC().Format(time.RFC3339Nano) + "\x00" + id
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeLocalSearchCursor(cursor string) (time.Time, string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", false
	}
	parts := strings.SplitN(string(raw), "\x00", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return time.Time{}, "", false
	}
	t, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, "", false
	}
	return t.UTC(), parts[1], true
}

func (s *Server) handleSearchLocal(ctx context.Context, in *searchLocalInput) (*searchLocalOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	return s.searchLocalCore(ctx, core, in)
}

// searchLocalCore is the shared local metadata search implementation used by
// the HTTP handler and the MCP search_messages tool.
func (s *Server) searchLocalCore(ctx context.Context, core *app.Core, in *searchLocalInput) (*searchLocalOutput, error) {
	mailboxID := strings.TrimSpace(in.MailboxID)
	folderID := strings.TrimSpace(in.FolderID)
	text := strings.TrimSpace(in.Q)
	fromRaw := strings.TrimSpace(in.From)
	toRaw := strings.TrimSpace(in.To)
	ccRaw := strings.TrimSpace(in.Cc)
	subjectRaw := strings.TrimSpace(in.Subject)
	var fields []domain.FieldError
	checkField := func(field, value string) {
		if len(value) > mailMaxQueryLen || mailHasControl(value) {
			fields = append(fields, domain.FieldError{Field: field, Message: field + " is invalid"})
		}
	}
	checkField("mailboxId", mailboxID)
	checkField("folderId", folderID)
	checkField("q", text)
	checkField("from", fromRaw)
	checkField("to", toRaw)
	checkField("cc", ccRaw)
	checkField("subject", subjectRaw)
	if folderID != "" && mailboxID == "" {
		fields = append(fields, domain.FieldError{Field: "folderId", Message: "folderId requires mailboxId"})
	}
	matchAny := false
	switch strings.ToLower(strings.TrimSpace(in.Match)) {
	case "", "all":
	case "any":
		matchAny = true
	default:
		fields = append(fields, domain.FieldError{Field: "match", Message: "match is invalid"})
	}
	role := strings.ToLower(strings.TrimSpace(in.FolderRole))
	if role != "" && role != "all" && !mailValidFolderRole(role) {
		fields = append(fields, domain.FieldError{Field: "folderRole", Message: "folderRole is invalid"})
	}
	since, _, sinceErr := parseSearchTime(in.Since, false)
	if sinceErr != nil {
		fields = append(fields, domain.FieldError{Field: "since", Message: "since must be a date or RFC3339 timestamp"})
	}
	before, _, beforeErr := parseSearchTime(in.Before, true)
	if beforeErr != nil {
		fields = append(fields, domain.FieldError{Field: "before", Message: "before must be a date or RFC3339 timestamp"})
	}
	rawConditions, conditionsErr := decodeSearchConditions(in.Conditions)
	if conditionsErr != nil {
		fields = append(fields, domain.FieldError{Field: "conditions", Message: "conditions must be a JSON array"})
	}
	conditions, conditionFields := normalizeSearchConditions(rawConditions, false, "")
	fields = append(fields, conditionFields...)
	if len(fields) > 0 {
		return nil, ValidationError(fields)
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	cursorTime := time.Time{}
	cursorID := ""
	cursorApplied := false
	if raw := strings.TrimSpace(in.Cursor); raw != "" {
		if len(raw) > 2048 || mailHasControl(raw) {
			return nil, FieldError("cursor", "cursor is invalid")
		}
		t, id, ok := decodeLocalSearchCursor(raw)
		if !ok {
			return nil, FieldError("cursor", "cursor is invalid")
		}
		cursorTime, cursorID = t, id
		cursorApplied = true
	} else if strings.TrimSpace(in.BeforeTime) != "" {
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(in.BeforeTime))
		if err != nil {
			return nil, FieldError("beforeTime", "beforeTime must be RFC3339")
		}
		cursorTime = t.UTC()
		cursorID = strings.TrimSpace(in.BeforeID)
		if len(cursorID) > mailMaxFieldLen || mailHasControl(cursorID) {
			return nil, FieldError("beforeId", "beforeId is invalid")
		}
		cursorApplied = true
	}

	fromNeedle, fromParsed := localAddressNeedle(fromRaw, false)
	toNeedle, toParsed := localAddressNeedle(toRaw, true)
	ccNeedle, ccParsed := localAddressNeedle(ccRaw, true)
	subjectNeedle := searchTextNeedle(subjectRaw)
	textNeedle := searchTextNeedle(text)
	filter := localSearchFilter{
		from:          fromNeedle,
		to:            toNeedle,
		cc:            ccNeedle,
		subject:       subjectNeedle,
		text:          textNeedle,
		fromParsed:    fromParsed,
		toParsed:      toParsed,
		ccParsed:      ccParsed,
		since:         since,
		before:        before,
		unreadOnly:    in.Unread,
		flaggedOnly:   in.Flagged,
		hasAttachment: in.Attachment,
		matchAny:      matchAny,
		conditions:    compileLocalSearchConditions(conditions),
	}
	searchPrefilter := ""
	if !matchAny {
		searchPrefilter = text
	}

	roleFilter := domain.FolderRole("")
	if role != "" && role != "all" {
		roleFilter = domain.FolderRole(role)
	}
	matched := make([]domain.MessageMeta, 0, limit)
	scanTime, scanID := cursorTime, cursorID
	lastScannedTime := time.Time{}
	lastScannedID := ""
	scanned := 0
	exhausted := false
	for page := 0; page < mailMaxScanPages && scanned < mailMaxScanRows; page++ {
		pageLimit := mailMaxScanRows - scanned
		if pageLimit > 500 {
			pageLimit = 500
		}
		rows, err := core.Store.Messages().ListMessages(ctx, domain.MessageQuery{
			MailboxID:   mailboxID,
			FolderID:    folderID,
			FolderRole:  roleFilter,
			UnreadOnly:  in.Unread,
			FlaggedOnly: in.Flagged,
			Search:      searchPrefilter,
			BeforeTime:  scanTime,
			BeforeID:    scanID,
			Limit:       pageLimit,
		})
		if err != nil {
			return nil, MapError(err)
		}
		if len(rows) == 0 {
			exhausted = true
			break
		}
		for _, m := range rows {
			scanned++
			if localMetaMatches(m, filter) {
				matched = append(matched, m)
				if len(matched) > limit {
					break
				}
			}
		}
		if len(matched) > limit {
			break
		}
		last := rows[len(rows)-1]
		scanTime = last.ReceivedAt
		scanID = last.ID
		lastScannedTime = last.ReceivedAt
		lastScannedID = last.ID
		if len(rows) < pageLimit {
			exhausted = true
			break
		}
	}
	hasMore := len(matched) > limit
	if hasMore {
		matched = matched[:limit]
	}
	mailboxes, err := mailboxesByID(ctx, core)
	if err != nil {
		return nil, MapError(err)
	}
	outRows := make([]messageRow, 0, len(matched))
	for _, m := range matched {
		mb := mailboxes[m.MailboxID]
		outRows = append(outRows, makeMessageRow(m, mb.Name, mb.Email))
	}
	out := &searchLocalOutput{}
	out.Body.Messages = outRows
	if hasMore && len(matched) > 0 {
		last := matched[len(matched)-1]
		out.Body.NextCursor = &messageCursor{BeforeTime: last.ReceivedAt.UTC(), BeforeID: last.ID}
	} else if exhausted {
		// total is only known when the scan started at the beginning of the
		// result set. A cursor request has already skipped earlier matches.
		if !cursorApplied {
			total := len(outRows)
			out.Body.Total = &total
		}
	} else if lastScannedID != "" {
		// The scan budget ran out before reaching the end of the result set.
		// Resume after the last scanned row so no rows are skipped or repeated.
		out.Body.NextCursor = &messageCursor{BeforeTime: lastScannedTime.UTC(), BeforeID: lastScannedID}
	}
	return out, nil
}

type providerSearchQuery struct {
	From          string                   `json:"from,omitempty"`
	To            string                   `json:"to,omitempty"`
	Cc            string                   `json:"cc,omitempty"`
	Subject       string                   `json:"subject,omitempty"`
	Text          string                   `json:"text,omitempty"`
	Body          bool                     `json:"body,omitempty"`
	HasAttachment bool                     `json:"hasAttachment,omitempty"`
	MatchAny      bool                     `json:"matchAny,omitempty"`
	Since         string                   `json:"since,omitempty"`
	Before        string                   `json:"before,omitempty"`
	UnreadOnly    bool                     `json:"unreadOnly,omitempty"`
	FlaggedOnly   bool                     `json:"flaggedOnly,omitempty"`
	Conditions    []domain.SearchCondition `json:"conditions,omitempty"`
}

type providerSearchMailbox struct {
	MailboxID string `json:"mailboxId,omitempty"`
	PageToken string `json:"pageToken,omitempty"`
}

type providerSearchBody struct {
	Query      providerSearchQuery     `json:"query,omitempty"`
	Mailboxes  []providerSearchMailbox `json:"mailboxes,omitempty"`
	MailboxIDs []string                `json:"mailboxIds,omitempty"`
	Limit      int                     `json:"limit,omitempty"`
}

type searchProvidersInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    providerSearchBody
}

type providerSearchGroup struct {
	MailboxID     string       `json:"mailboxId"`
	MailboxName   string       `json:"mailboxName"`
	Status        string       `json:"status"`
	Error         string       `json:"error,omitempty"`
	Code          string       `json:"code,omitempty"`
	Unsupported   []string     `json:"unsupported,omitempty"`
	Partial       bool         `json:"partial,omitempty"`
	Warning       string       `json:"warning,omitempty"`
	Messages      []messageRow `json:"messages"`
	NextPageToken string       `json:"nextPageToken,omitempty"`
}

type searchProvidersOutput struct {
	Body struct {
		Results []providerSearchGroup `json:"results"`
	}
}

func providedSearchHostKey(mb *domain.Mailbox) string {
	if mb == nil {
		return "unknown"
	}
	switch mb.Provider {
	case domain.ProviderGmail:
		return "gmail.googleapis.com"
	case domain.ProviderGraph:
		return "graph.microsoft.com"
	case domain.ProviderIMAP:
		if mb.Config.IMAP != nil && strings.TrimSpace(mb.Config.IMAP.Host) != "" {
			return strings.ToLower(strings.TrimSpace(mb.Config.IMAP.Host))
		}
	}
	return "unknown"
}

func providerSearchErrorGroup(mailboxID, mailboxName string, err error, opCtx context.Context) providerSearchGroup {
	group := providerSearchGroup{
		MailboxID:   mailboxID,
		MailboxName: mailboxName,
		Status:      "error",
		Messages:    []messageRow{},
	}
	if errors.Is(err, context.DeadlineExceeded) || (opCtx != nil && errors.Is(opCtx.Err(), context.DeadlineExceeded)) {
		group.Status = "timeout"
		group.Code = "timeout"
		group.Error = "upstream request timed out"
		return group
	}
	code := providerErrorCategory(err)
	envCode, envDetail := mailErrorDetail(err)
	if envCode != "" && envCode != "internal_error" {
		code = envCode
	}
	if code == "" || code == "provider_error" {
		code = "provider_error"
		group.Error = "search failed"
	} else if envDetail != "" && envDetail != "internal server error" && envDetail != "search failed" {
		group.Error = envDetail
	} else {
		switch code {
		case "timeout":
			group.Status = "timeout"
			group.Error = "upstream request timed out"
		case "reauthorization_required":
			group.Error = "mailbox requires reauthorization"
		case "rate_limited":
			group.Error = "too many requests, try again later"
		case "unavailable":
			group.Error = "provider is temporarily unavailable"
		case "unsupported":
			group.Error = "search is not supported"
		case "not_found":
			group.Error = "mailbox not found"
		default:
			group.Error = "search failed"
		}
	}
	group.Code = code
	return group
}

func (s *Server) handleSearchProviders(ctx context.Context, in *searchProvidersInput) (*searchProvidersOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	return s.searchProvidersCore(ctx, core, in)
}

// searchProvidersCore is the shared provider search implementation used by
// the HTTP handler and the MCP search_messages tool.
func (s *Server) searchProvidersCore(ctx context.Context, core *app.Core, in *searchProvidersInput) (*searchProvidersOutput, error) {
	var factory mailboxProviderFactory
	if core != nil && core.Factory != nil {
		factory = core.Factory
	}
	return s.searchProvidersWithFactory(ctx, core, factory, in)
}

// searchProvidersWithFactory is the injectable provider search implementation.
func (s *Server) searchProvidersWithFactory(ctx context.Context, core *app.Core, factory mailboxProviderFactory, in *searchProvidersInput) (*searchProvidersOutput, error) {
	body := in.Body
	var fields []domain.FieldError
	rawMailboxes := body.Mailboxes
	if len(rawMailboxes) == 0 && len(body.MailboxIDs) > 0 {
		rawMailboxes = make([]providerSearchMailbox, 0, len(body.MailboxIDs))
		for _, id := range body.MailboxIDs {
			rawMailboxes = append(rawMailboxes, providerSearchMailbox{MailboxID: id})
		}
	}
	mailboxes := make([]providerSearchMailbox, 0, len(rawMailboxes))
	seen := make(map[string]bool, len(rawMailboxes))
	for _, item := range rawMailboxes {
		id := strings.TrimSpace(item.MailboxID)
		if id == "" {
			fields = append(fields, domain.FieldError{Field: "mailboxes", Message: "mailboxId is required"})
			continue
		}
		if len(id) > mailMaxFieldLen || mailHasControl(id) {
			fields = append(fields, domain.FieldError{Field: "mailboxes", Message: "mailboxId is invalid"})
			continue
		}
		token := strings.TrimSpace(item.PageToken)
		if len(token) > mailMaxPageTokenLen || mailHasControl(token) {
			fields = append(fields, domain.FieldError{Field: "mailboxes", Message: "pageToken is invalid"})
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		mailboxes = append(mailboxes, providerSearchMailbox{MailboxID: id, PageToken: token})
	}
	if len(mailboxes) == 0 && len(fields) == 0 {
		fields = append(fields, domain.FieldError{Field: "mailboxes", Message: "at least one mailbox is required"})
	}
	if len(mailboxes) > mailMaxMailboxes {
		fields = append(fields, domain.FieldError{Field: "mailboxes", Message: "at most 20 mailboxes are allowed"})
	}

	query := body.Query
	query.From = strings.TrimSpace(query.From)
	query.To = strings.TrimSpace(query.To)
	query.Cc = strings.TrimSpace(query.Cc)
	query.Subject = strings.TrimSpace(query.Subject)
	query.Text = strings.TrimSpace(query.Text)
	checkQueryField := func(field, value string) {
		if len(value) > mailMaxQueryLen || mailHasControl(value) {
			fields = append(fields, domain.FieldError{Field: "query." + field, Message: field + " is invalid"})
		}
	}
	checkQueryField("from", query.From)
	checkQueryField("to", query.To)
	checkQueryField("cc", query.Cc)
	checkQueryField("subject", query.Subject)
	checkQueryField("text", query.Text)
	since, _, sinceErr := parseSearchTime(query.Since, false)
	if sinceErr != nil {
		fields = append(fields, domain.FieldError{Field: "query.since", Message: "since must be a date or RFC3339 timestamp"})
	}
	before, _, beforeErr := parseSearchTime(query.Before, true)
	if beforeErr != nil {
		fields = append(fields, domain.FieldError{Field: "query.before", Message: "before must be a date or RFC3339 timestamp"})
	}
	conditions, conditionFields := normalizeSearchConditions(query.Conditions, true, "query.")
	fields = append(fields, conditionFields...)
	if len(fields) > 0 {
		return nil, ValidationError(fields)
	}
	limit := body.Limit
	if limit <= 0 {
		limit = 25
	}
	if limit > mailMaxProviderLimit {
		limit = mailMaxProviderLimit
	}

	maxConcurrent := 4
	maxPerHost := 2
	timeoutSeconds := 20
	if core.Settings != nil {
		if v, err := core.Settings.Int(ctx, "", settings.KeyMaxConcurrent); err == nil && v >= 1 && v <= 64 {
			maxConcurrent = v
		}
		if v, err := core.Settings.Int(ctx, "", settings.KeyMaxPerHost); err == nil && v >= 1 && v <= 16 {
			maxPerHost = v
		}
		if v, err := core.Settings.Int(ctx, "", settings.KeyRequestTimeout); err == nil && v >= 1 && v <= 120 {
			timeoutSeconds = v
		}
	}
	globalSem := make(chan struct{}, maxConcurrent)
	var hostMu sync.Mutex
	hostSems := map[string]chan struct{}{}
	hostSem := func(host string) chan struct{} {
		hostMu.Lock()
		defer hostMu.Unlock()
		sem := hostSems[host]
		if sem == nil {
			sem = make(chan struct{}, maxPerHost)
			hostSems[host] = sem
		}
		return sem
	}
	acquire := func(sem chan struct{}) bool {
		select {
		case sem <- struct{}{}:
			return true
		case <-ctx.Done():
			return false
		}
	}

	results := make([]providerSearchGroup, len(mailboxes))
	var wg sync.WaitGroup
	for i, item := range mailboxes {
		wg.Add(1)
		go func(idx int, req providerSearchMailbox) {
			defer wg.Done()
			searchOne := func() providerSearchGroup {
				if !acquire(globalSem) {
					return providerSearchErrorGroup(req.MailboxID, "", context.Canceled, ctx)
				}
				defer func() { <-globalSem }()
				if factory == nil {
					return providerSearchGroup{
						MailboxID: req.MailboxID, Status: "error", Code: "unavailable",
						Error: "provider is unavailable", Messages: []messageRow{},
					}
				}
				mb, err := core.Store.Mailboxes().GetMailbox(ctx, req.MailboxID)
				if err != nil || mb == nil {
					if err != nil && !errors.Is(err, domain.ErrNotFound) {
						return providerSearchErrorGroup(req.MailboxID, "", err, ctx)
					}
					return providerSearchGroup{
						MailboxID: req.MailboxID, Status: "error", Code: "not_found",
						Error: "mailbox not found", Messages: []messageRow{},
					}
				}
				name := mb.Name
				if mb.State == domain.MailboxNeedsReauth {
					return providerSearchGroup{
						MailboxID: mb.ID, MailboxName: name, Status: "error", Code: "reauthorization_required",
						Error: "mailbox requires reauthorization", Messages: []messageRow{},
					}
				}
				hostSem := hostSem(providedSearchHostKey(mb))
				if !acquire(hostSem) {
					return providerSearchErrorGroup(mb.ID, name, context.Canceled, ctx)
				}
				defer func() { <-hostSem }()
				opCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
				defer cancel()
				prov, err := factory.ForMailbox(opCtx, mb)
				if err != nil {
					return providerSearchErrorGroup(mb.ID, name, err, opCtx)
				}
				defer prov.Close()
				release, err := domain.BeginProviderSession(opCtx, prov)
				if err != nil {
					return providerSearchErrorGroup(mb.ID, name, err, opCtx)
				}
				if release != nil {
					defer release()
				}
				caps, err := prov.Capabilities(opCtx)
				if err != nil {
					return providerSearchErrorGroup(mb.ID, name, err, opCtx)
				}
				if !caps.Search {
					return providerSearchGroup{
						MailboxID: mb.ID, MailboxName: name, Status: "error", Code: "unsupported",
						Error: "search is not supported for this mailbox", Messages: []messageRow{},
					}
				}
				page, err := prov.Search(opCtx, domain.SearchQuery{
					MailboxID:     mb.ID,
					From:          query.From,
					To:            query.To,
					Cc:            query.Cc,
					Subject:       query.Subject,
					Text:          query.Text,
					Body:          query.Body,
					HasAttachment: query.HasAttachment,
					MatchAny:      query.MatchAny,
					Since:         since,
					Before:        before,
					UnreadOnly:    query.UnreadOnly,
					FlaggedOnly:   query.FlaggedOnly,
					Conditions:    conditions,
					Limit:         limit,
					PageToken:     req.PageToken,
				})
				if err != nil {
					return providerSearchErrorGroup(mb.ID, name, err, opCtx)
				}
				unsupported := append([]string(nil), page.Unsupported...)
				partial := page.Partial
				if query.Body && query.Text != "" && !caps.BodySearch {
					found := false
					for _, u := range unsupported {
						if u == "body" {
							found = true
							break
						}
					}
					if !found {
						unsupported = append(unsupported, "body")
					}
					partial = true
				}
				if searchConditionsHaveBody(conditions) && !caps.BodySearch {
					unsupported = addUnsupportedUnique(unsupported, "body")
					partial = true
				}
				if len(unsupported) > 0 {
					partial = true
				}
				rows := make([]messageRow, 0, len(page.Messages))
				seenIDs := make(map[string]bool, len(page.Messages))
				for _, raw := range page.Messages {
					meta := normalizeFetchedMessageMeta(mb.ID, raw)
					if strings.TrimSpace(meta.ID) == "" || seenIDs[meta.ID] {
						continue
					}
					seenIDs[meta.ID] = true
					rows = append(rows, makeMessageRow(meta, mb.Name, mb.Email))
				}
				return providerSearchGroup{
					MailboxID:     mb.ID,
					MailboxName:   mb.Name,
					Status:        "ok",
					Unsupported:   unsupported,
					Partial:       partial,
					Warning:       sanitizeDetail(page.Warning),
					Messages:      rows,
					NextPageToken: page.NextPageToken,
				}
			}
			results[idx] = searchOne()
		}(i, item)
	}
	wg.Wait()
	out := &searchProvidersOutput{}
	out.Body.Results = results
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "search-local",
			Method:      http.MethodGet,
			Path:        "/api/search/local",
			Summary:     "Search cached message metadata locally",
			Tags:        []string{"search"},
			Errors:      []int{401, 409, 422, 503},
		}, s.handleSearchLocal)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "search-providers",
			Method:      http.MethodPost,
			Path:        "/api/search/providers",
			Summary:     "Search selected mailboxes at their providers",
			Tags:        []string{"search"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleSearchProviders)
	})
}
