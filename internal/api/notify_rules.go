package api

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
	"mail/internal/notifications"
	"mail/internal/settings"
	"mail/internal/textsafe"
)

const (
	notifyRuleMatcherMaxEntries = 50
	notifyRuleMatcherMaxRunes   = 256
	notifyRuleDestinationMax    = 50
	notifyRuleIDMaxBytes        = 128
)

// notifyRuleInput is the create/update payload for one routing rule. Slices
// replace stored values on update. enabled defaults to true when omitted on
// create.
type notifyRuleInput struct {
	Enabled              *bool               `json:"enabled,omitempty"`
	MailboxID            string              `json:"mailboxId,omitempty"`
	MatchFromAddresses   []string            `json:"matchFromAddresses,omitempty"`
	MatchFromDomains     []string            `json:"matchFromDomains,omitempty"`
	MatchListIDs         []string            `json:"matchListIds,omitempty"`
	MatchSubjectContains []string            `json:"matchSubjectContains,omitempty"`
	Action               string              `json:"action,omitempty"`
	Targets              []domain.RuleTarget `json:"targets,omitempty"`
	DestinationIDs       []string            `json:"destinationIds,omitempty"`
}

// notifyRuleDTO is the public rule shape. Matcher arrays are always present so
// clients can reliably distinguish a full rule from a summary reference.
type notifyRuleDTO struct {
	ID                   string              `json:"id,omitempty"`
	Position             int                 `json:"position"`
	Enabled              bool                `json:"enabled"`
	MailboxID            string              `json:"mailboxId,omitempty"`
	MatchFromAddresses   []string            `json:"matchFromAddresses"`
	MatchFromDomains     []string            `json:"matchFromDomains"`
	MatchListIDs         []string            `json:"matchListIds"`
	MatchSubjectContains []string            `json:"matchSubjectContains"`
	Action               string              `json:"action"`
	Targets              []domain.RuleTarget `json:"targets"`
	DestinationIDs       []string            `json:"destinationIds,omitempty"`
	CreatedAt            *time.Time          `json:"createdAt,omitempty"`
	UpdatedAt            *time.Time          `json:"updatedAt,omitempty"`
}

func notifyRuleDTOFrom(r *domain.Rule) *notifyRuleDTO {
	if r == nil {
		return nil
	}
	out := &notifyRuleDTO{
		ID:                   r.ID,
		Position:             r.Position,
		Enabled:              r.Enabled,
		MailboxID:            r.MailboxID,
		MatchFromAddresses:   append([]string{}, r.MatchFromAddresses...),
		MatchFromDomains:     append([]string{}, r.MatchFromDomains...),
		MatchListIDs:         append([]string{}, r.MatchListIDs...),
		MatchSubjectContains: append([]string{}, r.MatchSubject...),
		Action:               r.Action,
		Targets:              append([]domain.RuleTarget{}, r.Targets...),
		DestinationIDs:       domain.RuleTargetIDs(r.Targets),
	}
	if !r.CreatedAt.IsZero() {
		t := r.CreatedAt.UTC()
		out.CreatedAt = &t
	}
	if !r.UpdatedAt.IsZero() {
		t := r.UpdatedAt.UTC()
		out.UpdatedAt = &t
	}
	return out
}

type notifyRuleListOutput struct {
	Body struct {
		Rules []notifyRuleDTO `json:"rules"`
	}
}

type notifyRuleOutput struct {
	Body notifyRuleDTO
}

type notifyRuleListInput struct {
	Session string `cookie:"mail_session"`
}

type notifyRuleCreateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    notifyRuleInput
}

type notifyRuleUpdateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    notifyRuleInput
}

type notifyRuleIDInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
}

type notifyRuleOrderInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		IDs []string `json:"ids"`
	}
}

type notifyRuleOrderOutput struct {
	Body struct {
		OK    bool            `json:"ok"`
		Rules []notifyRuleDTO `json:"rules"`
	}
}

type notifyOKOutput struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

func notifyMatcherLimitError(field string, count int) *domain.FieldError {
	if count > notifyRuleMatcherMaxEntries {
		return &domain.FieldError{Field: field, Message: "at most 50 entries are allowed"}
	}
	return nil
}

func normalizeNotifyEmailList(values []string) ([]string, *domain.FieldError) {
	if len(values) == 0 {
		return nil, nil
	}
	if ferr := notifyMatcherLimitError("matchFromAddresses", len(values)); ferr != nil {
		return nil, ferr
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" {
			return nil, &domain.FieldError{Field: "matchFromAddresses", Message: "entries must be non-empty"}
		}
		if utf8.RuneCountInString(v) > notifyRuleMatcherMaxRunes || notifyHasUnsafeText(v) {
			return nil, &domain.FieldError{Field: "matchFromAddresses", Message: "entries must be at most 256 characters without control characters"}
		}
		if strings.ContainsAny(v, "<>()") {
			return nil, &domain.FieldError{Field: "matchFromAddresses", Message: "entries must be bare email addresses without display names"}
		}
		norm, err := domain.NormalizeEmail(v)
		if err != nil {
			return nil, &domain.FieldError{Field: "matchFromAddresses", Message: "entries must be bare valid email addresses"}
		}
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func normalizeNotifyDomainList(values []string) ([]string, *domain.FieldError) {
	if len(values) == 0 {
		return nil, nil
	}
	if ferr := notifyMatcherLimitError("matchFromDomains", len(values)); ferr != nil {
		return nil, ferr
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" {
			return nil, &domain.FieldError{Field: "matchFromDomains", Message: "entries must be non-empty"}
		}
		if utf8.RuneCountInString(v) > notifyRuleMatcherMaxRunes || notifyHasUnsafeText(v) {
			return nil, &domain.FieldError{Field: "matchFromDomains", Message: "entries must be at most 256 characters without control characters"}
		}
		norm, err := domain.NormalizeDomain(v)
		if err != nil {
			return nil, &domain.FieldError{Field: "matchFromDomains", Message: "entries must be valid domains"}
		}
		if domain.IsPublicSuffix(norm) {
			return nil, &domain.FieldError{Field: "matchFromDomains", Message: "entries must be exact non-public-suffix domains"}
		}
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func normalizeNotifyListIDList(values []string) ([]string, *domain.FieldError) {
	if len(values) == 0 {
		return nil, nil
	}
	if ferr := notifyMatcherLimitError("matchListIds", len(values)); ferr != nil {
		return nil, ferr
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" {
			return nil, &domain.FieldError{Field: "matchListIds", Message: "entries must be non-empty"}
		}
		if utf8.RuneCountInString(v) > notifyRuleMatcherMaxRunes || notifyHasUnsafeText(v) {
			return nil, &domain.FieldError{Field: "matchListIds", Message: "entries must be at most 256 characters without control characters"}
		}
		id := notifications.ParseListID(v)
		if id == "" || len(id) > notifyRuleMatcherMaxRunes {
			return nil, &domain.FieldError{Field: "matchListIds", Message: "entries must be exact List-ID identifiers"}
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func normalizeNotifySubjectList(values []string) ([]string, *domain.FieldError) {
	if len(values) == 0 {
		return nil, nil
	}
	if ferr := notifyMatcherLimitError("matchSubjectContains", len(values)); ferr != nil {
		return nil, ferr
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" {
			return nil, &domain.FieldError{Field: "matchSubjectContains", Message: "entries must be non-empty"}
		}
		if utf8.RuneCountInString(v) > notifyRuleMatcherMaxRunes || notifyHasUnsafeText(v) {
			return nil, &domain.FieldError{Field: "matchSubjectContains", Message: "entries must be at most 256 characters without control characters"}
		}
		key := strings.ToLower(v)
		if !seen[key] {
			seen[key] = true
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func normalizeNotifyDestinationIDList(values []string) ([]string, *domain.FieldError) {
	if len(values) == 0 {
		return nil, nil
	}
	if len(values) > notifyRuleDestinationMax {
		return nil, &domain.FieldError{Field: "destinationIds", Message: "at most 50 destination ids are allowed"}
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" {
			return nil, &domain.FieldError{Field: "destinationIds", Message: "entries must be non-empty"}
		}
		if len(v) > notifyRuleIDMaxBytes || notifyHasUnsafeText(v) {
			return nil, &domain.FieldError{Field: "destinationIds", Message: "entries must be valid destination ids"}
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// normalizeNotifyRuleTargets canonicalizes rule target values. Uniqueness and
// override constraints are checked again by ValidateRuleConfig together with
// the action-specific checks.
func normalizeNotifyRuleTargets(values []domain.RuleTarget) ([]domain.RuleTarget, []domain.FieldError) {
	var fields []domain.FieldError
	add := func(msg string) {
		fields = append(fields, domain.FieldError{Field: "targets", Message: msg})
	}
	if len(values) > notifyRuleDestinationMax {
		add("at most 50 targets are allowed")
	}
	out := make([]domain.RuleTarget, 0, len(values))
	seen := make(map[string]bool, len(values))
	for i := range values {
		t := values[i]
		t.DestinationID = strings.TrimSpace(t.DestinationID)
		if t.DestinationID == "" {
			add("target destination ids must be non-empty")
			continue
		}
		if len(t.DestinationID) > notifyRuleIDMaxBytes || notifyHasUnsafeText(t.DestinationID) {
			add("target destination ids are invalid")
			continue
		}
		if seen[t.DestinationID] {
			add("target destination ids must be unique")
			continue
		}
		seen[t.DestinationID] = true
		if t.Priority != nil {
			v := *t.Priority
			t.Priority = &v
		}
		if t.PrivacyMax != nil {
			privacy, msg := normalizeNotifyPrivacyMax(*t.PrivacyMax)
			if msg != "" {
				add(msg)
			} else {
				t.PrivacyMax = &privacy
			}
		}
		if t.TitleFormat != nil {
			v := *t.TitleFormat
			t.TitleFormat = &v
		}
		out = append(out, t)
	}
	return out, fields
}

// legacyTargetsFromIDs preserves overrides already stored for matching ids
// when an older client updates a rule using the legacy destinationIds field.
func legacyTargetsFromIDs(ids []string, previous []domain.RuleTarget) []domain.RuleTarget {
	byID := make(map[string]domain.RuleTarget, len(previous))
	for _, target := range previous {
		byID[target.DestinationID] = target
	}
	out := make([]domain.RuleTarget, 0, len(ids))
	for _, id := range ids {
		if target, ok := byID[id]; ok {
			out = append(out, target)
		} else {
			out = append(out, domain.RuleTarget{DestinationID: id})
		}
	}
	return out
}

// normalizeNotifyRuleInput validates and canonicalizes matcher values. It does
// not check that referenced destinations still exist; create/update call
// validateNotifyRuleDestinations, while dry-run preview reports missing
// targets as skipped instead.
func (s *Server) normalizeNotifyRuleInput(ctx context.Context, core *app.Core, in *notifyRuleInput, base *domain.Rule) (*domain.Rule, []domain.FieldError, error) {
	if in == nil {
		return nil, []domain.FieldError{{Field: "rule", Message: "rule is required"}}, nil
	}
	rule := &domain.Rule{Enabled: true}
	if base != nil {
		rule.ID = base.ID
		rule.Position = base.Position
		rule.Enabled = base.Enabled
		rule.CreatedAt = base.CreatedAt
		rule.UpdatedAt = base.UpdatedAt
	}
	if in.Enabled != nil {
		rule.Enabled = *in.Enabled
	}
	var fields []domain.FieldError
	add := func(field, msg string) {
		fields = append(fields, domain.FieldError{Field: field, Message: msg})
	}
	rule.Action = strings.ToLower(strings.TrimSpace(in.Action))
	switch rule.Action {
	case "mute", "notify", "adjust":
	case "":
		add("action", "action is required")
	default:
		add("action", "action must be mute, notify or adjust")
	}
	rule.MailboxID = strings.TrimSpace(in.MailboxID)
	if rule.MailboxID != "" {
		if len(rule.MailboxID) > notifyRuleIDMaxBytes || notifyHasUnsafeText(rule.MailboxID) {
			add("mailboxId", "mailboxId is invalid")
		} else if core == nil || core.Store == nil {
			add("mailboxId", "mailboxId is invalid")
		} else if _, err := core.Store.Mailboxes().GetMailbox(ctx, rule.MailboxID); err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				add("mailboxId", "mailbox does not exist")
			} else {
				return nil, nil, err
			}
		}
	}
	if vals, ferr := normalizeNotifyEmailList(in.MatchFromAddresses); ferr != nil {
		fields = append(fields, *ferr)
	} else {
		rule.MatchFromAddresses = vals
	}
	if vals, ferr := normalizeNotifyDomainList(in.MatchFromDomains); ferr != nil {
		fields = append(fields, *ferr)
	} else {
		rule.MatchFromDomains = vals
	}
	if vals, ferr := normalizeNotifyListIDList(in.MatchListIDs); ferr != nil {
		fields = append(fields, *ferr)
	} else {
		rule.MatchListIDs = vals
	}
	if vals, ferr := normalizeNotifySubjectList(in.MatchSubjectContains); ferr != nil {
		fields = append(fields, *ferr)
	} else {
		rule.MatchSubject = vals
	}
	if in.Targets != nil {
		targets, targetFields := normalizeNotifyRuleTargets(in.Targets)
		rule.Targets = targets
		fields = append(fields, targetFields...)
	} else if len(in.DestinationIDs) > 0 {
		vals, ferr := normalizeNotifyDestinationIDList(in.DestinationIDs)
		if ferr != nil {
			fields = append(fields, *ferr)
		} else {
			var previous []domain.RuleTarget
			if base != nil {
				previous = base.Targets
			}
			rule.Targets = legacyTargetsFromIDs(vals, previous)
		}
	} else {
		rule.Targets = nil
	}
	return rule, fields, nil
}

func notifyValidateRuleSyntax(r *domain.Rule) []domain.FieldError {
	if r == nil {
		return []domain.FieldError{{Field: "rule", Message: "rule is required"}}
	}
	var fields []domain.FieldError
	if err := notifications.ValidateRuleConfig(r); err != nil {
		var ve *domain.ValidationError
		if errors.As(err, &ve) {
			fields = append(fields, ve.Fields...)
		} else {
			fields = append(fields, domain.FieldError{Field: "rule", Message: "invalid rule"})
		}
	}
	return fields
}

func notifyValidateRuleDestinations(ctx context.Context, core *app.Core, r *domain.Rule) ([]domain.FieldError, error) {
	if r == nil || (r.Action != "notify" && r.Action != "adjust") || len(r.Targets) == 0 {
		return nil, nil
	}
	destinations, err := core.Store.Destinations().ListDestinations(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*domain.Destination, len(destinations))
	for i := range destinations {
		byID[destinations[i].ID] = &destinations[i]
	}
	for i := range r.Targets {
		t := &r.Targets[i]
		dest, ok := byID[t.DestinationID]
		if !ok {
			return []domain.FieldError{{Field: "targets", Message: "rule references an unknown destination"}}, nil
		}
		if t.Priority != nil && dest.Kind != notifications.KindNtfy {
			return []domain.FieldError{{Field: "targets", Message: "priority is only allowed for ntfy targets"}}, nil
		}
		if t.TitleFormat != nil && dest.Kind != notifications.KindNtfy &&
			dest.Kind != notifications.KindWebPush && dest.Kind != notifications.KindTelegram {
			return []domain.FieldError{{Field: "targets", Message: "titleFormat is not supported for this target kind"}}, nil
		}
	}
	return nil, nil
}

func notifyMaxRulePosition(rules []domain.Rule) int {
	maxPos := 0
	for i := range rules {
		if rules[i].Position > maxPos {
			maxPos = rules[i].Position
		}
	}
	return maxPos
}

func (s *Server) handleNotifyRulesList(ctx context.Context, in *notifyRuleListInput) (*notifyRuleListOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	rules, err := core.Store.Rules().ListRules(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	out := &notifyRuleListOutput{}
	out.Body.Rules = make([]notifyRuleDTO, 0, len(rules))
	for i := range rules {
		out.Body.Rules = append(out.Body.Rules, *notifyRuleDTOFrom(&rules[i]))
	}
	return out, nil
}

func (s *Server) handleNotifyRuleCreate(ctx context.Context, in *notifyRuleCreateInput) (*notifyRuleOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	if core.Store == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "notifications are unavailable")
	}
	rule, fields, err := s.normalizeNotifyRuleInput(ctx, core, &in.Body, nil)
	if err != nil {
		return nil, MapError(err)
	}
	fields = append(fields, notifyValidateRuleSyntax(rule)...)
	if len(fields) == 0 {
		destFields, err := notifyValidateRuleDestinations(ctx, core, rule)
		if err != nil {
			return nil, MapError(err)
		}
		fields = append(fields, destFields...)
	}
	if len(fields) > 0 {
		return nil, ValidationError(notifyDedupeFields(fields))
	}
	rules, err := core.Store.Rules().ListRules(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	now := time.Now().UTC()
	rule.ID = domain.NewID("rule")
	rule.Position = notifyMaxRulePosition(rules) + 1
	rule.CreatedAt = now
	rule.UpdatedAt = now
	if err := core.Store.Rules().CreateRule(ctx, rule); err != nil {
		return nil, MapError(err)
	}
	return &notifyRuleOutput{Body: *notifyRuleDTOFrom(rule)}, nil
}

func (s *Server) handleNotifyRuleUpdate(ctx context.Context, in *notifyRuleUpdateInput) (*notifyRuleOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	if core.Store == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "notifications are unavailable")
	}
	existing, err := core.Store.Rules().GetRule(ctx, in.ID)
	if err != nil {
		return nil, MapError(err)
	}
	rule, fields, err := s.normalizeNotifyRuleInput(ctx, core, &in.Body, existing)
	if err != nil {
		return nil, MapError(err)
	}
	fields = append(fields, notifyValidateRuleSyntax(rule)...)
	if len(fields) == 0 {
		destFields, err := notifyValidateRuleDestinations(ctx, core, rule)
		if err != nil {
			return nil, MapError(err)
		}
		fields = append(fields, destFields...)
	}
	if len(fields) > 0 {
		return nil, ValidationError(notifyDedupeFields(fields))
	}
	now := time.Now().UTC()
	rule.ID = existing.ID
	rule.Position = existing.Position
	rule.CreatedAt = existing.CreatedAt
	rule.UpdatedAt = now
	if err := core.Store.Rules().UpdateRule(ctx, rule); err != nil {
		return nil, MapError(err)
	}
	return &notifyRuleOutput{Body: *notifyRuleDTOFrom(rule)}, nil
}

func (s *Server) handleNotifyRuleDelete(ctx context.Context, in *notifyRuleIDInput) (*notifyOKOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	if core.Store == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "notifications are unavailable")
	}
	if _, err := core.Store.Rules().GetRule(ctx, in.ID); err != nil {
		return nil, MapError(err)
	}
	if err := core.Store.Rules().DeleteRule(ctx, in.ID); err != nil {
		return nil, MapError(err)
	}
	out := &notifyOKOutput{}
	out.Body.OK = true
	return out, nil
}

func (s *Server) handleNotifyRuleOrder(ctx context.Context, in *notifyRuleOrderInput) (*notifyRuleOrderOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	if core.Store == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "notifications are unavailable")
	}
	rules, err := core.Store.Rules().ListRules(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	valid := make(map[string]bool, len(rules))
	for i := range rules {
		valid[rules[i].ID] = true
	}
	var fields []domain.FieldError
	ids := make([]string, 0, len(in.Body.IDs))
	seen := make(map[string]bool, len(in.Body.IDs))
	bad := len(in.Body.IDs) != len(rules)
	for _, raw := range in.Body.IDs {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] || !valid[id] {
			bad = true
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if !bad && len(seen) != len(valid) {
		bad = true
	}
	if bad {
		fields = append(fields, domain.FieldError{Field: "ids", Message: "ids must contain every current rule id exactly once"})
		return nil, ValidationError(notifyDedupeFields(fields))
	}
	if len(ids) > 0 {
		if err := core.Store.Rules().ReorderRules(ctx, ids); err != nil {
			return nil, MapError(err)
		}
	}
	updated, err := core.Store.Rules().ListRules(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	out := &notifyRuleOrderOutput{}
	out.Body.OK = true
	out.Body.Rules = make([]notifyRuleDTO, 0, len(updated))
	for i := range updated {
		out.Body.Rules = append(out.Body.Rules, *notifyRuleDTOFrom(&updated[i]))
	}
	return out, nil
}

type notifyRulePreviewEvent struct {
	MailboxID  string `json:"mailboxId,omitempty"`
	From       string `json:"from,omitempty"`
	ListID     string `json:"listId,omitempty"`
	Subject    string `json:"subject,omitempty"`
	ReceivedAt string `json:"receivedAt,omitempty"`
	Unread     *bool  `json:"unread,omitempty"`
}

type notifyRulePreviewInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Rule           *notifyRuleInput       `json:"rule,omitempty"`
		RuleID         string                 `json:"ruleId,omitempty"`
		Event          notifyRulePreviewEvent `json:"event"`
		DestinationIDs []string               `json:"destinationIds,omitempty"`
	}
}

type notifyPreviewSelected struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Kind          string   `json:"kind,omitempty"`
	PrivacyMax    string   `json:"privacyMax"`
	Priority      int      `json:"priority,omitempty"`
	TitleFormat   string   `json:"titleFormat,omitempty"`
	ClickLink     bool     `json:"clickLink"`
	AllowedFields []string `json:"allowedFields"`
	Title         string   `json:"title,omitempty"`
	Body          string   `json:"body,omitempty"`
}

type notifyPreviewSkipped struct {
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"`
	Reason string `json:"reason"`
}

type notifyPayloadPreview struct {
	Title   string         `json:"title,omitempty"`
	Body    string         `json:"body,omitempty"`
	Fields  []string       `json:"fields,omitempty"`
	Payload map[string]any `json:"payload,omitempty"`
}

type notifyRulePreviewResponse struct {
	Decision             string                  `json:"decision"`
	DecidingRule         *notifyRuleDTO          `json:"decidingRule,omitempty"`
	WouldBeOverriddenBy  *notifyRuleDTO          `json:"wouldBeOverriddenBy,omitempty"`
	SelectedDestinations []notifyPreviewSelected `json:"selectedDestinations"`
	SkippedTargets       []notifyPreviewSkipped  `json:"skippedTargets"`
	PayloadPreview       *notifyPayloadPreview   `json:"payloadPreview,omitempty"`
	SubjectSuppressed    bool                    `json:"subjectSuppressed"`
	ListIDUnavailable    bool                    `json:"listIdUnavailable,omitempty"`
	NotificationsEnabled bool                    `json:"notificationsEnabled"`
}

type notifyRulePreviewOutput struct {
	Body notifyRulePreviewResponse
}

type notifyPreviewFields struct {
	mailboxLabel      string
	from              string
	to                string
	subject           string
	subjectSuppressed bool
}

func notifyTruncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}

func notifyCollapseSpaces(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !space {
				b.WriteByte(' ')
				space = true
			}
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

func notifySanitizeText(s string) string {
	if s == "" {
		return ""
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\r' || r == '\n' || unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
	cleaned = domain.StripControlChars(cleaned)
	return strings.TrimSpace(notifyCollapseSpaces(cleaned))
}

func notifyFormatFrom(displayName, address string) string {
	name := notifySanitizeText(displayName)
	email := notifySanitizeText(strings.TrimSpace(address))
	if email == "" {
		return name
	}
	if a, err := domain.ParseAddress(email); err == nil {
		if name == "" {
			name = notifySanitizeText(a.Name)
		}
		email = notifySanitizeText(a.Email)
	}
	if name != "" && email != "" {
		return name + " <" + email + ">"
	}
	if email != "" {
		return email
	}
	return name
}

func notifyBuildAvailableFields(mailbox *domain.Mailbox, fromName, fromAddr, subjectRaw string) notifyPreviewFields {
	suppressed := textsafe.LooksLikeVerificationSubject(subjectRaw)
	out := notifyPreviewFields{subjectSuppressed: suppressed}
	if mailbox != nil {
		label := notifySanitizeText(mailbox.Name)
		if label == "" {
			label = notifySanitizeText(mailbox.DisplayName)
		}
		out.mailboxLabel = notifyTruncateRunes(label, 256)
		out.to = notifyTruncateRunes(notifySanitizeText(mailbox.Email), 512)
	}
	out.from = notifyTruncateRunes(notifyFormatFrom(fromName, fromAddr), 512)
	out.subject = notifyTruncateRunes(notifySanitizeText(subjectRaw), 2048)
	return out
}

type notifyPreviewOutcome struct {
	decision     string
	ruleID       string
	selected     []notifications.RoutingTarget
	skipped      []notifyPreviewSkipped
	hasListRules bool
}

func notifyRoutePreview(eval []domain.Rule, mailboxID, senderAddr, senderDomain, listID, subject string, fallbackIDs []string, destinations []domain.Destination) notifyPreviewOutcome {
	result := notifications.EvaluateRouting(notifications.RoutingInput{
		MailboxID:              mailboxID,
		SenderAddr:             senderAddr,
		SenderDomain:           senderDomain,
		ListID:                 listID,
		Subject:                subject,
		Rules:                  eval,
		Destinations:           destinations,
		FallbackDestinationIDs: fallbackIDs,
	})
	skipped := make([]notifyPreviewSkipped, 0, len(result.Skipped))
	for _, item := range result.Skipped {
		skipped = append(skipped, notifyPreviewSkipped{ID: item.DestinationID, Name: item.Name, Reason: item.Reason})
	}
	return notifyPreviewOutcome{
		decision:     result.Decision,
		ruleID:       result.RuleID,
		selected:     result.Destinations,
		skipped:      skipped,
		hasListRules: result.HasListRules,
	}
}

func notifyPrivacyRank(level string) int {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", notifications.PrivacyGeneric:
		return 0
	case notifications.PrivacyMailbox:
		return 1
	case notifications.PrivacySender:
		return 2
	case notifications.PrivacySubject:
		return 3
	case notifications.PrivacyFull:
		return 4
	default:
		return -1
	}
}

func notifyCanonicalPrivacy(level string) string {
	switch notifyPrivacyRank(level) {
	case 1:
		return notifications.PrivacyMailbox
	case 2:
		return notifications.PrivacySender
	case 3:
		return notifications.PrivacySubject
	case 4:
		return notifications.PrivacyFull
	default:
		return notifications.PrivacyGeneric
	}
}

func notifyPermittedFields(level string) map[string]bool {
	switch notifyCanonicalPrivacy(level) {
	case notifications.PrivacyMailbox:
		return map[string]bool{"mailbox_label": true}
	case notifications.PrivacySender:
		return map[string]bool{"mailbox_label": true, "from": true}
	case notifications.PrivacySubject:
		return map[string]bool{"mailbox_label": true, "from": true, "subject": true}
	case notifications.PrivacyFull:
		return map[string]bool{"mailbox_label": true, "from": true, "to": true, "subject": true, "body_excerpt": true}
	default:
		return map[string]bool{}
	}
}

var notifyTitlePlaceholderRe = regexp.MustCompile(`\{[^{}]*\}`)

func notifyRenderTitle(level, format string, fields map[string]string) string {
	if strings.TrimSpace(format) == "" {
		if notifyCanonicalPrivacy(level) == notifications.PrivacyFull {
			if v := fields["subject"]; v != "" {
				return notifyTruncateRunes(notifySanitizeText(v), 200)
			}
		}
		if v := fields["mailbox_label"]; v != "" {
			return notifyTruncateRunes(notifySanitizeText(v), 200)
		}
		return "New mail"
	}
	out := notifyTitlePlaceholderRe.ReplaceAllStringFunc(format, func(m string) string {
		name := m[1 : len(m)-1]
		if v, ok := fields[name]; ok {
			return v
		}
		return ""
	})
	out = notifySanitizeText(out)
	if out == "" {
		return "New mail"
	}
	return notifyTruncateRunes(out, 200)
}

func notifyBuildNtfyBody(level string, fields map[string]string) string {
	if notifyCanonicalPrivacy(level) == notifications.PrivacyFull {
		lines := make([]string, 0, 4)
		if v := fields["from"]; v != "" {
			lines = append(lines, "From: "+v)
		}
		if v := fields["to"]; v != "" {
			lines = append(lines, "To: "+v)
		}
		if v := fields["body_excerpt"]; v != "" {
			if len(lines) > 0 {
				lines = append(lines, "")
			}
			lines = append(lines, v)
		}
		if len(lines) > 0 {
			return strings.Join(lines, "\n")
		}
		return "New mail"
	}
	lines := []string{"New mail"}
	if v := fields["from"]; v != "" {
		lines = append(lines, "From: "+v)
	}
	if v := fields["subject"]; v != "" {
		lines = append(lines, "Subject: "+v)
	}
	return strings.Join(lines, "\n")
}

func notifyPreviewDestination(target notifications.RoutingTarget, fields notifyPreviewFields, eventID string, receivedAt time.Time) (notifyPreviewSelected, *notifyPayloadPreview) {
	dest := target.Destination
	level := notifyCanonicalPrivacy(target.PrivacyMax)
	permitted := notifyPermittedFields(level)
	allowed := make([]string, 0, 3)
	effective := make(map[string]string, 3)
	for _, f := range []string{"mailbox_label", "from", "to", "subject"} {
		if !permitted[f] {
			continue
		}
		var v string
		switch f {
		case "mailbox_label":
			v = fields.mailboxLabel
		case "from":
			v = fields.from
		case "to":
			v = fields.to
		case "subject":
			if level != notifications.PrivacyFull &&
				(fields.subjectSuppressed || textsafe.LooksLikeVerificationSubject(fields.subject)) {
				continue
			}
			v = fields.subject
		}
		if v == "" {
			continue
		}
		allowed = append(allowed, f)
		effective[f] = v
	}
	sel := notifyPreviewSelected{
		ID:            dest.ID,
		Name:          dest.Name,
		Kind:          dest.Kind,
		PrivacyMax:    level,
		Priority:      target.Priority,
		TitleFormat:   target.TitleFormat,
		ClickLink:     target.ClickLink,
		AllowedFields: allowed,
	}
	var pp *notifyPayloadPreview
	switch strings.TrimSpace(dest.Kind) {
	case notifications.KindNtfy:
		title := notifyRenderTitle(level, target.TitleFormat, effective)
		body := notifyBuildNtfyBody(level, effective)
		sel.Title = title
		sel.Body = body
		pp = &notifyPayloadPreview{Title: title, Body: body, Fields: allowed}
	case notifications.KindWebhook:
		payload := map[string]any{
			"version":     "1",
			"event_id":    eventID,
			"type":        "new_mail",
			"received_at": receivedAt.UTC().Format(time.RFC3339),
		}
		for _, f := range []string{"mailbox_label", "from", "to", "subject"} {
			if v := effective[f]; v != "" {
				payload[f] = v
			}
		}
		pp = &notifyPayloadPreview{Fields: allowed, Payload: payload}
	case notifications.KindTelegram:
		title := notifyRenderTitle(level, target.TitleFormat, effective)
		body := notifyBuildNtfyBody(level, effective)
		sel.Title = title
		sel.Body = body
		pp = &notifyPayloadPreview{Title: title, Body: body, Fields: allowed}
	}
	return sel, pp
}

func notifyPreviewDecision(decision string, selected int) string {
	switch decision {
	case notifications.DecisionNotified, notifications.DecisionFallback:
		if selected > 0 {
			return "notify"
		}
		return "none"
	case notifications.DecisionMuted:
		return "mute"
	case notifications.DecisionDisabled, notifications.DecisionRead, notifications.DecisionOld:
		return "silent"
	default:
		return "none"
	}
}

func (s *Server) handleNotifyRulePreview(ctx context.Context, in *notifyRulePreviewInput) (*notifyRulePreviewOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if core.Store == nil || core.Settings == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "notifications are unavailable")
	}

	body := &in.Body
	var fields []domain.FieldError
	add := func(field, msg string) {
		fields = append(fields, domain.FieldError{Field: field, Message: msg})
	}

	mailboxID := strings.TrimSpace(body.Event.MailboxID)
	var mailbox *domain.Mailbox
	if mailboxID == "" {
		add("mailboxId", "mailboxId is required")
	} else {
		mb, err := core.Store.Mailboxes().GetMailbox(ctx, mailboxID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				add("mailboxId", "mailbox does not exist")
			} else {
				return nil, MapError(err)
			}
		} else {
			mailbox = mb
		}
	}

	fromAddr, fromName := "", ""
	if raw := strings.TrimSpace(body.Event.From); raw != "" {
		addr, err := domain.ParseAddress(raw)
		if err != nil {
			add("from", "from must be a valid email address")
		} else {
			fromAddr = addr.Email
			fromName = addr.Name
		}
	}
	senderAddr := fromAddr
	if fromAddr != "" {
		if norm, err := domain.NormalizeEmail(fromAddr); err == nil {
			senderAddr = norm
		}
	}
	now := time.Now().UTC()
	receivedAt := time.Time{}
	if raw := strings.TrimSpace(body.Event.ReceivedAt); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			add("receivedAt", "receivedAt must be an RFC3339 timestamp")
		} else {
			receivedAt = parsed.UTC()
		}
	}
	if receivedAt.IsZero() {
		receivedAt = now
	}
	unread := true
	if body.Event.Unread != nil {
		unread = *body.Event.Unread
	}
	if len(fields) > 0 {
		return nil, ValidationError(notifyDedupeFields(fields))
	}

	existingRules, err := core.Store.Rules().ListRules(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	orderedRules := append([]domain.Rule(nil), existingRules...)
	sort.SliceStable(orderedRules, func(i, j int) bool {
		if orderedRules[i].Position != orderedRules[j].Position {
			return orderedRules[i].Position < orderedRules[j].Position
		}
		return orderedRules[i].ID < orderedRules[j].ID
	})
	destinations, err := core.Store.Destinations().ListDestinations(ctx)
	if err != nil {
		return nil, MapError(err)
	}

	candidateID := strings.TrimSpace(body.RuleID)
	var candidate *domain.Rule
	switch {
	case body.Rule != nil:
		var base *domain.Rule
		if candidateID != "" {
			existing, err := core.Store.Rules().GetRule(ctx, candidateID)
			if err != nil {
				return nil, MapError(err)
			}
			b := *existing
			base = &b
		}
		built, nerrs, err := s.normalizeNotifyRuleInput(ctx, core, body.Rule, base)
		if err != nil {
			return nil, MapError(err)
		}
		fields = append(fields, nerrs...)
		if len(body.DestinationIDs) > 0 {
			ids, ferr := normalizeNotifyDestinationIDList(body.DestinationIDs)
			if ferr != nil {
				fields = append(fields, *ferr)
			} else {
				built.Targets = legacyTargetsFromIDs(ids, built.Targets)
			}
		}
		fields = append(fields, notifyValidateRuleSyntax(built)...)
		if base == nil {
			built.ID = ""
			built.Position = notifyMaxRulePosition(orderedRules) + 1
		}
		candidate = built
	case candidateID != "":
		existing, err := core.Store.Rules().GetRule(ctx, candidateID)
		if err != nil {
			return nil, MapError(err)
		}
		cand := *existing
		if len(body.DestinationIDs) > 0 {
			ids, ferr := normalizeNotifyDestinationIDList(body.DestinationIDs)
			if ferr != nil {
				fields = append(fields, *ferr)
			} else {
				cand.Targets = legacyTargetsFromIDs(ids, cand.Targets)
			}
		}
		fields = append(fields, notifyValidateRuleSyntax(&cand)...)
		candidate = &cand
	}
	if len(fields) > 0 {
		return nil, ValidationError(notifyDedupeFields(fields))
	}

	eval := append([]domain.Rule(nil), orderedRules...)
	candidateIdx := -1
	if candidate != nil {
		if candidate.ID != "" {
			found := false
			for i := range eval {
				if eval[i].ID == candidate.ID {
					eval[i] = *candidate
					candidateIdx = i
					found = true
					break
				}
			}
			if !found {
				eval = append(eval, *candidate)
				candidateIdx = len(eval) - 1
			}
		} else {
			eval = append(eval, *candidate)
			candidateIdx = len(eval) - 1
		}
	}

	listID := notifications.ParseListID(body.Event.ListID)
	senderDomain := domain.DomainOfEmail(senderAddr)

	var overriddenBy *notifyRuleDTO
	if candidate != nil && candidateIdx > 0 && candidate.Enabled && candidate.Action != "adjust" &&
		notifications.RuleMatches(candidate, mailbox.ID, senderAddr, senderDomain, listID, body.Event.Subject) {
		for i := 0; i < candidateIdx; i++ {
			if eval[i].Enabled && eval[i].Action != "adjust" &&
				notifications.RuleMatches(&eval[i], mailbox.ID, senderAddr, senderDomain, listID, body.Event.Subject) {
				overriddenBy = notifyRuleDTOFrom(&eval[i])
				break
			}
		}
	}

	eventFields := notifyBuildAvailableFields(mailbox, fromName, fromAddr, body.Event.Subject)
	outcome := notifyPreviewOutcome{decision: notifications.DecisionDisabled}
	routingAttempted := false

	notificationsEnabled, err := core.Settings.Bool(ctx, mailbox.ID, settings.KeyNotifyEnabled)
	if err != nil {
		return nil, MapError(err)
	}
	// Preview is a dry run for configuring routing before alerts are turned on.
	// It always evaluates the routing table; whether notifications are
	// currently enabled is reported separately and never suppresses the
	// preview result. Delivery-age and unread gates are still reflected.
	catchUp, err := core.Settings.Int(ctx, mailbox.ID, settings.KeyNotifyCatchUp)
	if err != nil {
		return nil, MapError(err)
	}
	if catchUp <= 0 {
		catchUp = 24
	}
	cutoff := now.Add(-time.Duration(catchUp) * time.Hour)
	if receivedAt.Before(cutoff) {
		outcome.decision = notifications.DecisionOld
	} else {
		unreadOnly, err := core.Settings.Bool(ctx, mailbox.ID, settings.KeyNotifyUnreadOnly)
		if err != nil {
			return nil, MapError(err)
		}
		if unreadOnly && !unread {
			outcome.decision = notifications.DecisionRead
		} else {
			fallbackIDs, err := core.Settings.Strings(ctx, mailbox.ID, settings.KeyNotifyFallback)
			if err != nil {
				return nil, MapError(err)
			}
			outcome = notifyRoutePreview(eval, mailbox.ID, senderAddr, senderDomain, listID, body.Event.Subject, fallbackIDs, destinations)
			routingAttempted = true
		}
	}

	out := &notifyRulePreviewResponse{
		SelectedDestinations: []notifyPreviewSelected{},
		SkippedTargets:       []notifyPreviewSkipped{},
		SubjectSuppressed:    eventFields.subjectSuppressed,
		NotificationsEnabled: notificationsEnabled,
	}
	if routingAttempted {
		out.WouldBeOverriddenBy = overriddenBy
	}
	out.Decision = notifyPreviewDecision(outcome.decision, len(outcome.selected))
	if outcome.ruleID != "" {
		for i := range eval {
			if eval[i].ID == outcome.ruleID {
				out.DecidingRule = notifyRuleDTOFrom(&eval[i])
				break
			}
		}
	} else if candidate != nil && candidate.ID == "" && candidate.Enabled &&
		notifications.RuleMatches(candidate, mailbox.ID, senderAddr, senderDomain, listID, body.Event.Subject) {
		routeDecision := outcome.decision == notifications.DecisionNotified ||
			outcome.decision == notifications.DecisionMuted ||
			outcome.decision == notifications.DecisionNoDestination
		if (candidate.Action != "adjust" && routeDecision) ||
			(candidate.Action == "adjust" && outcome.decision == notifications.DecisionMuted) {
			out.DecidingRule = notifyRuleDTOFrom(candidate)
		}
	}
	if len(outcome.skipped) > 0 {
		out.SkippedTargets = append(out.SkippedTargets, outcome.skipped...)
	}
	if routingAttempted {
		out.ListIDUnavailable = outcome.hasListRules && listID == ""
	}
	eventID := notifications.EventID(mailbox.ID, "preview")
	for i, target := range outcome.selected {
		sel, pp := notifyPreviewDestination(target, eventFields, eventID, receivedAt)
		out.SelectedDestinations = append(out.SelectedDestinations, sel)
		if i == 0 {
			out.PayloadPreview = pp
		}
	}
	return &notifyRulePreviewOutput{Body: *out}, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "notifications-rules-list",
			Method:      http.MethodGet,
			Path:        "/api/notifications/rules",
			Summary:     "List routing rules in evaluation order",
			Tags:        []string{"notifications"},
			Errors:      []int{401, 409, 503},
		}, s.handleNotifyRulesList)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "notifications-rules-create",
			Method:      http.MethodPost,
			Path:        "/api/notifications/rules",
			Summary:     "Create a routing rule at the end of the order",
			Tags:        []string{"notifications"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleNotifyRuleCreate)

		// Static /order is registered before the {id} parameter route so a
		// reorder request is never captured as a rule id.
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "notifications-rules-order",
			Method:      http.MethodPut,
			Path:        "/api/notifications/rules/order",
			Summary:     "Reorder all routing rules with a complete id permutation",
			Tags:        []string{"notifications"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleNotifyRuleOrder)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "notifications-rules-update",
			Method:      http.MethodPut,
			Path:        "/api/notifications/rules/{id}",
			Summary:     "Replace a routing rule while preserving its position",
			Tags:        []string{"notifications"},
			Errors:      []int{400, 401, 403, 404, 409, 422, 503},
		}), s.handleNotifyRuleUpdate)

		huma.Register(api, huma.Operation{
			OperationID: "notifications-rules-delete",
			Method:      http.MethodDelete,
			Path:        "/api/notifications/rules/{id}",
			Summary:     "Delete a routing rule; existing mail and alerts are unchanged",
			Tags:        []string{"notifications"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleNotifyRuleDelete)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "notifications-rules-preview",
			Method:      http.MethodPost,
			Path:        "/api/notifications/rules/preview",
			Summary:     "Dry-run routing with redacted payloads; never writes or delivers",
			Tags:        []string{"notifications"},
			Errors:      []int{400, 401, 403, 404, 409, 422, 503},
		}), s.handleNotifyRulePreview)
	})
}
