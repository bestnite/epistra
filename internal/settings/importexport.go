package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"mail/internal/domain"
)

// ExportDoc is the versioned, non-secret settings export format.
type ExportDoc struct {
	Version    int                        `json:"version"`
	ExportedAt time.Time                  `json:"exportedAt"`
	Global     map[string]json.RawMessage `json:"global"`
	Mailboxes  []MailboxExport            `json:"mailboxes,omitempty"`
	Rules      []domain.Rule              `json:"rules,omitempty"`
	Exceptions *domain.PrivacyExceptions  `json:"exceptions,omitempty"`
}

// MailboxExport carries one mailbox's overrides in an export document.
type MailboxExport struct {
	ID     string                     `json:"id"`
	Name   string                     `json:"name"`
	Email  string                     `json:"email"`
	Values map[string]json.RawMessage `json:"values"`
}

// ImportOptions controls how references in an imported document are remapped.
type ImportOptions struct {
	IncludeExceptions bool              `json:"includeExceptions"`
	MailboxMap        map[string]string `json:"mailboxMap,omitempty"`
	DestinationMap    map[string]string `json:"destinationMap,omitempty"`
}

// ImportChange summarizes one setting that an import would write.
type ImportChange struct {
	Scope   Scope           `json:"scope"`
	OwnerID string          `json:"ownerId"`
	Key     string          `json:"key"`
	Old     json.RawMessage `json:"old"`
	New     json.RawMessage `json:"new"`
}

// ImportPreview reports what an import would do. Unresolved references are
// skipped or disabled, never guessed.
type ImportPreview struct {
	Valid                    bool                `json:"valid"`
	Errors                   []domain.FieldError `json:"errors,omitempty"`
	SettingsChanged          []ImportChange      `json:"settingsChanged"`
	NewAutomaticImageHosts   []string            `json:"newAutomaticImageHosts"`
	UnresolvedMailboxIDs     []string            `json:"unresolvedMailboxIds"`
	UnresolvedDestinationIDs []string            `json:"unresolvedDestinationIds"`
	RulesDisabled            int                 `json:"rulesDisabled"`
}

// Export builds a non-secret export of global and mailbox overrides, ordered
// notification rules and, only when explicitly selected, privacy exceptions.
// Built-in defaults are not exported. Secrets, destinations, sessions, mail,
// temporary grants and action history are never part of an export.
func (s *Service) Export(ctx context.Context, includeExceptions bool) (*ExportDoc, error) {
	doc := &ExportDoc{
		Version:    1,
		ExportedAt: time.Now().UTC(),
		Global:     map[string]json.RawMessage{},
	}
	repo := s.settingsRepo()
	if repo != nil {
		rows, err := repo.List(ctx, string(ScopeGlobal), "global")
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.Key == KeyPrivacyExceptions {
				continue
			}
			def, ok := lookupDefinition(row.Key)
			if !ok || !supportsScope(def, ScopeGlobal) {
				continue
			}
			raw, err := decodeStoredValue(row.Key, row.Value)
			if err != nil {
				return nil, err
			}
			doc.Global[row.Key] = raw
		}
	}
	if mbRepo := s.mailboxesRepo(); mbRepo != nil {
		mailboxes, err := mbRepo.ListMailboxes(ctx)
		if err != nil {
			return nil, err
		}
		sort.SliceStable(mailboxes, func(i, j int) bool {
			if mailboxes[i].SortOrder != mailboxes[j].SortOrder {
				return mailboxes[i].SortOrder < mailboxes[j].SortOrder
			}
			return mailboxes[i].ID < mailboxes[j].ID
		})
		for _, mb := range mailboxes {
			if repo == nil {
				break
			}
			rows, err := repo.List(ctx, string(ScopeMailbox), mb.ID)
			if err != nil {
				return nil, err
			}
			values := map[string]json.RawMessage{}
			for _, row := range rows {
				if row.Key == KeyPrivacyExceptions {
					continue
				}
				def, ok := lookupDefinition(row.Key)
				if !ok || !supportsScope(def, ScopeMailbox) {
					continue
				}
				raw, err := decodeStoredValue(row.Key, row.Value)
				if err != nil {
					return nil, err
				}
				values[row.Key] = raw
			}
			if len(values) > 0 {
				doc.Mailboxes = append(doc.Mailboxes, MailboxExport{
					ID:     mb.ID,
					Name:   mb.Name,
					Email:  mb.Email,
					Values: values,
				})
			}
		}
	}
	if rulesRepo := s.rulesRepo(); rulesRepo != nil {
		rules, err := rulesRepo.ListRules(ctx)
		if err != nil {
			return nil, err
		}
		if len(rules) > 0 {
			doc.Rules = append([]domain.Rule(nil), rules...)
		}
	}
	if includeExceptions {
		exDoc, err := s.loadAllExceptions(ctx)
		if err != nil {
			return nil, err
		}
		doc.Exceptions = exDoc
	}
	return doc, nil
}

func decodeStoredValue(key, value string) (json.RawMessage, error) {
	raw := json.RawMessage(value)
	if !json.Valid(raw) {
		return nil, fmt.Errorf("settings: stored value for %s is not valid JSON: %w", key, domain.ErrInvalid)
	}
	return copyRaw(raw), nil
}

type plannedSetting struct {
	scope Scope
	owner string
	key   string
	value json.RawMessage
}

type importPlan struct {
	settings     []plannedSetting
	replaceRules bool
	rules        []domain.Rule
	exceptions   *domain.PrivacyExceptions
}

func newImportPreview() *ImportPreview {
	return &ImportPreview{
		SettingsChanged:          []ImportChange{},
		NewAutomaticImageHosts:   []string{},
		UnresolvedMailboxIDs:     []string{},
		UnresolvedDestinationIDs: []string{},
	}
}

func jsonRawEqual(a, b []byte) bool {
	var ca, cb bytes.Buffer
	if err := json.Compact(&ca, a); err != nil {
		return false
	}
	if err := json.Compact(&cb, b); err != nil {
		return false
	}
	return bytes.Equal(ca.Bytes(), cb.Bytes())
}

func remapSettingValue(def Definition, raw json.RawMessage, opts ImportOptions) json.RawMessage {
	switch def.Key {
	case KeyDefaultMailbox:
		if isJSONNull(raw) {
			return raw
		}
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return raw
		}
		if mapped, ok := opts.MailboxMap[v]; ok {
			v = mapped
		}
		return rawJSON(v)
	case KeyNotifyFallback:
		list, err := decodeStringList(bytes.TrimSpace(raw))
		if err != nil {
			return raw
		}
		out := make([]string, 0, len(list))
		for _, id := range list {
			if mapped, ok := opts.DestinationMap[id]; ok {
				id = mapped
			}
			out = append(out, id)
		}
		return rawJSON(out)
	default:
		return raw
	}
}

func resolveMailboxTarget(src string, opts ImportOptions, existing map[string]domain.Mailbox, haveRepo bool) (string, bool) {
	target := src
	if mapped, ok := opts.MailboxMap[src]; ok {
		target = mapped
	}
	if target == "" {
		return "", false
	}
	if !haveRepo {
		return target, true
	}
	_, ok := existing[target]
	return target, ok
}

func automaticImageHostLabel(ex domain.PrivacyException) string {
	switch ex.Type {
	case ExceptionSender:
		return ex.Value
	case ExceptionSenderDomain:
		return ex.Value
	case ExceptionResourceOrigin:
		u, err := url.Parse(ex.Value)
		if err != nil {
			return ""
		}
		return strings.ToLower(u.Hostname())
	default:
		return ""
	}
}

func (s *Service) recordSettingChange(ctx context.Context, preview *ImportPreview, ps plannedSetting) error {
	repo := s.settingsRepo()
	existing, err := s.getSetting(ctx, repo, ps.scope, ps.owner, ps.key)
	if err != nil {
		return err
	}
	if len(existing) > 0 && jsonRawEqual(existing, ps.value) {
		return nil
	}
	var oldValue json.RawMessage
	if ps.scope == ScopeGlobal {
		oldValue, err = s.Effective(ctx, "", ps.key)
	} else {
		oldValue, err = s.Effective(ctx, ps.owner, ps.key)
	}
	if err != nil {
		return err
	}
	preview.SettingsChanged = append(preview.SettingsChanged, ImportChange{
		Scope:   ps.scope,
		OwnerID: ps.owner,
		Key:     ps.key,
		Old:     copyRaw(oldValue),
		New:     copyRaw(ps.value),
	})
	return nil
}

func (s *Service) planImport(ctx context.Context, doc *ExportDoc, opts ImportOptions) (*ImportPreview, *importPlan, error) {
	preview := newImportPreview()
	plan := &importPlan{}
	if doc == nil {
		preview.Errors = append(preview.Errors, domain.FieldError{Field: "document", Message: "export document is required"})
		return preview, plan, nil
	}
	if doc.Version != 1 {
		preview.Errors = append(preview.Errors, domain.FieldError{Field: "version", Message: "unsupported export version"})
		return preview, plan, nil
	}
	unresolvedMailboxes := map[string]bool{}
	unresolvedDestinations := map[string]bool{}
	mbRepo := s.mailboxesRepo()
	haveMB := mbRepo != nil
	existingMailboxes := map[string]domain.Mailbox{}
	if haveMB {
		list, err := mbRepo.ListMailboxes(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, mb := range list {
			existingMailboxes[mb.ID] = mb
		}
	}
	destRepo := s.destinationsRepo()
	haveDest := destRepo != nil
	existingDests := map[string]bool{}
	if haveDest {
		list, err := destRepo.ListDestinations(ctx)
		if err != nil {
			return nil, nil, err
		}
		for _, d := range list {
			existingDests[d.ID] = true
		}
	}

	// Global settings.
	for _, key := range sortedKeys(doc.Global) {
		field := "global." + key
		if key == KeyPrivacyExceptions {
			preview.Errors = append(preview.Errors, domain.FieldError{Field: field, Message: "privacy exceptions must use the exceptions field"})
			continue
		}
		def, ok := lookupDefinition(key)
		if !ok {
			preview.Errors = append(preview.Errors, domain.FieldError{Field: field, Message: "unknown setting key"})
			continue
		}
		if !supportsScope(def, ScopeGlobal) {
			preview.Errors = append(preview.Errors, domain.FieldError{Field: field, Message: "setting is not allowed at global scope"})
			continue
		}
		raw := remapSettingValue(def, doc.Global[key], opts)
		val, err := s.validateValue(ctx, def, raw)
		if err != nil {
			preview.Errors = append(preview.Errors, domain.FieldError{Field: field, Message: err.Error()})
			continue
		}
		ps := plannedSetting{scope: ScopeGlobal, owner: "global", key: key, value: val}
		plan.settings = append(plan.settings, ps)
		if err := s.recordSettingChange(ctx, preview, ps); err != nil {
			return nil, nil, err
		}
	}

	// Per-mailbox settings.
	for _, mb := range doc.Mailboxes {
		srcID := mb.ID
		fieldPrefix := "mailboxes." + srcID
		target, ok := resolveMailboxTarget(srcID, opts, existingMailboxes, haveMB)
		if !ok {
			if srcID != "" {
				unresolvedMailboxes[srcID] = true
			} else {
				preview.Errors = append(preview.Errors, domain.FieldError{Field: "mailboxes", Message: "mailbox export is missing an id"})
			}
			continue
		}
		for _, key := range sortedKeys(mb.Values) {
			field := fieldPrefix + "." + key
			if key == KeyPrivacyExceptions {
				preview.Errors = append(preview.Errors, domain.FieldError{Field: field, Message: "privacy exceptions must use the exceptions field"})
				continue
			}
			def, ok := lookupDefinition(key)
			if !ok {
				preview.Errors = append(preview.Errors, domain.FieldError{Field: field, Message: "unknown setting key"})
				continue
			}
			if !supportsScope(def, ScopeMailbox) {
				preview.Errors = append(preview.Errors, domain.FieldError{Field: field, Message: "setting is not allowed at mailbox scope"})
				continue
			}
			raw := remapSettingValue(def, mb.Values[key], opts)
			val, err := s.validateValue(ctx, def, raw)
			if err != nil {
				preview.Errors = append(preview.Errors, domain.FieldError{Field: field, Message: err.Error()})
				continue
			}
			ps := plannedSetting{scope: ScopeMailbox, owner: target, key: key, value: val}
			plan.settings = append(plan.settings, ps)
			if err := s.recordSettingChange(ctx, preview, ps); err != nil {
				return nil, nil, err
			}
		}
	}

	// Notification rules.
	if doc.Rules != nil {
		rulesRepo := s.rulesRepo()
		if rulesRepo == nil {
			preview.Errors = append(preview.Errors, domain.FieldError{Field: "rules", Message: "rule store is unavailable"})
		} else {
			plan.replaceRules = true
			usedIDs := map[string]bool{}
			for i := range doc.Rules {
				r := doc.Rules[i]
				prefix := fmt.Sprintf("rules.%d", i)
				if r.Action != "mute" && r.Action != "notify" && r.Action != "adjust" {
					preview.Errors = append(preview.Errors, domain.FieldError{Field: prefix + ".action", Message: "rule action must be mute, notify or adjust"})
					continue
				}
				if r.Action == "mute" && len(r.Targets) > 0 {
					preview.Errors = append(preview.Errors, domain.FieldError{Field: prefix + ".targets", Message: "mute rules must not carry targets"})
					continue
				}
				if r.Action != "mute" && len(r.Targets) == 0 {
					preview.Errors = append(preview.Errors, domain.FieldError{Field: prefix + ".targets", Message: r.Action + " rules require at least one target"})
					continue
				}
				ruleTargetsValid := true
				seenTargetIDs := map[string]bool{}
				for ti := range r.Targets {
					t := &r.Targets[ti]
					id := strings.TrimSpace(t.DestinationID)
					t.DestinationID = id
					targetPrefix := fmt.Sprintf("%s.targets.%d", prefix, ti)
					if id == "" || seenTargetIDs[id] {
						preview.Errors = append(preview.Errors, domain.FieldError{Field: targetPrefix + ".destinationId", Message: "target destination ids must be non-empty and unique"})
						ruleTargetsValid = false
					}
					seenTargetIDs[id] = true
					if t.Priority != nil && (*t.Priority < 1 || *t.Priority > 5) {
						preview.Errors = append(preview.Errors, domain.FieldError{Field: targetPrefix + ".priority", Message: "priority must be between 1 and 5"})
						ruleTargetsValid = false
					}
					if t.PrivacyMax != nil {
						switch strings.ToLower(strings.TrimSpace(*t.PrivacyMax)) {
						case "generic", "mailbox", "sender", "subject", "full":
						default:
							preview.Errors = append(preview.Errors, domain.FieldError{Field: targetPrefix + ".privacyMax", Message: "privacyMax must be generic, mailbox, sender, subject or full"})
							ruleTargetsValid = false
						}
					}
					if t.Suppress && r.Action != "adjust" {
						preview.Errors = append(preview.Errors, domain.FieldError{Field: targetPrefix + ".suppress", Message: "suppress is only allowed on adjust rules"})
						ruleTargetsValid = false
					}
					if r.Action == "adjust" && t.Priority == nil && t.PrivacyMax == nil && t.TitleFormat == nil && !t.DisableLink && !t.Suppress {
						preview.Errors = append(preview.Errors, domain.FieldError{Field: targetPrefix, Message: "adjust targets must set at least one override"})
						ruleTargetsValid = false
					}
				}
				if !ruleTargetsValid {
					continue
				}
				disabledByRef := false
				if r.MailboxID != "" {
					target, ok := resolveMailboxTarget(r.MailboxID, opts, existingMailboxes, haveMB)
					if !ok {
						unresolvedMailboxes[r.MailboxID] = true
						disabledByRef = true
					} else {
						r.MailboxID = target
					}
				}
				if r.Action == "notify" || r.Action == "adjust" {
					resolved := make([]domain.RuleTarget, 0, len(r.Targets))
					seen := map[string]bool{}
					for _, targetSpec := range r.Targets {
						did := targetSpec.DestinationID
						target := did
						if mapped, ok := opts.DestinationMap[did]; ok {
							target = mapped
						}
						found := target != ""
						if found && haveDest {
							found = existingDests[target]
						}
						if !found {
							recordID := target
							if recordID == "" {
								recordID = did
							}
							unresolvedDestinations[recordID] = true
							disabledByRef = true
							continue
						}
						if !seen[target] {
							seen[target] = true
							targetSpec.DestinationID = target
							resolved = append(resolved, targetSpec)
						}
					}
					r.Targets = resolved
				}
				if disabledByRef {
					if r.Enabled {
						preview.RulesDisabled++
					}
					r.Enabled = false
				}
				if r.Action == "mute" {
					r.Targets = nil
				}
				id := r.ID
				if id == "" || usedIDs[id] {
					id = domain.NewID("rule")
					for usedIDs[id] {
						id = domain.NewID("rule")
					}
				}
				usedIDs[id] = true
				r.ID = id
				r.Position = i
				plan.rules = append(plan.rules, r)
			}
		}
	}

	// Privacy exceptions.
	if opts.IncludeExceptions && doc.Exceptions != nil {
		curAllow, err := s.currentExceptionAllowKeys(ctx)
		if err != nil {
			return nil, nil, err
		}
		newHosts := map[string]bool{}
		exPlan := &domain.PrivacyExceptions{
			Global:    []domain.PrivacyException{},
			ByMailbox: map[string][]domain.PrivacyException{},
		}
		processList := func(prefix string, list []domain.PrivacyException, mailboxTarget string) {
			for i, ex := range list {
				norm, err := normalizeException(ex)
				if err != nil {
					if ve, ok := err.(*domain.ValidationError); ok {
						for _, fe := range ve.Fields {
							preview.Errors = append(preview.Errors, domain.FieldError{
								Field:   fmt.Sprintf("%s.%d.%s", prefix, i, fe.Field),
								Message: fe.Message,
							})
						}
					} else {
						preview.Errors = append(preview.Errors, domain.FieldError{Field: fmt.Sprintf("%s.%d", prefix, i), Message: err.Error()})
					}
					continue
				}
				if mailboxTarget == "" {
					exPlan.Global = mergeExceptionLists(exPlan.Global, []domain.PrivacyException{norm})
				} else {
					exPlan.ByMailbox[mailboxTarget] = mergeExceptionLists(exPlan.ByMailbox[mailboxTarget], []domain.PrivacyException{norm})
				}
				if norm.Decision == DecisionAllow {
					if !curAllow[exceptionKey(norm.Type, norm.Value)] {
						if host := automaticImageHostLabel(norm); host != "" {
							newHosts[host] = true
						}
					}
				}
			}
		}
		processList("exceptions.global", doc.Exceptions.Global, "")
		for _, srcID := range sortedKeys(doc.Exceptions.ByMailbox) {
			target, ok := resolveMailboxTarget(srcID, opts, existingMailboxes, haveMB)
			if !ok {
				if srcID != "" {
					unresolvedMailboxes[srcID] = true
				}
				continue
			}
			processList("exceptions.byMailbox."+srcID, doc.Exceptions.ByMailbox[srcID], target)
		}
		plan.exceptions = exPlan
		preview.NewAutomaticImageHosts = sortedKeys(newHosts)
	}

	if len(unresolvedMailboxes) > 0 {
		preview.UnresolvedMailboxIDs = sortedKeys(unresolvedMailboxes)
	}
	if len(unresolvedDestinations) > 0 {
		preview.UnresolvedDestinationIDs = sortedKeys(unresolvedDestinations)
	}
	preview.Valid = len(preview.Errors) == 0
	return preview, plan, nil
}

// PreviewImport validates an export document and reports settings changes,
// mailbox/destination remaps, disabled rules and newly granted automatic image
// hosts without writing anything.
func (s *Service) PreviewImport(ctx context.Context, doc *ExportDoc, opts ImportOptions) (*ImportPreview, error) {
	preview, _, err := s.planImport(ctx, doc, opts)
	if err != nil {
		return nil, err
	}
	return preview, nil
}

// Import validates the document as a unit and applies it. Invalid documents
// apply nothing and return the preview together with *domain.ValidationError.
func (s *Service) Import(ctx context.Context, doc *ExportDoc, opts ImportOptions) (*ImportPreview, error) {
	preview, plan, err := s.planImport(ctx, doc, opts)
	if err != nil {
		return nil, err
	}
	if !preview.Valid {
		return preview, &domain.ValidationError{Fields: append([]domain.FieldError(nil), preview.Errors...)}
	}
	if s == nil || s.st == nil {
		return preview, fmt.Errorf("%w: settings store unavailable", domain.ErrUnavailable)
	}
	now := time.Now().UTC()
	apply := func(svc *Service) error {
		return svc.applyImportPlan(ctx, preview, plan, now)
	}
	if tx, ok := s.st.(interface {
		InTx(context.Context, func(domain.Store) error) error
	}); ok {
		if err := tx.InTx(ctx, func(ts domain.Store) error {
			return apply(&Service{st: ts})
		}); err != nil {
			return preview, err
		}
	} else if err := apply(s); err != nil {
		return preview, err
	}
	return preview, nil
}

func (s *Service) applyImportPlan(ctx context.Context, preview *ImportPreview, plan *importPlan, now time.Time) error {
	for _, ps := range plan.settings {
		if err := s.putSetting(ctx, ps.scope, ps.owner, ps.key, ps.value, now); err != nil {
			return err
		}
	}
	if plan.replaceRules {
		repo := s.rulesRepo()
		existing, err := repo.ListRules(ctx)
		if err != nil {
			return err
		}
		existingByID := make(map[string]domain.Rule, len(existing))
		for _, r := range existing {
			existingByID[r.ID] = r
		}
		kept := make(map[string]bool, len(plan.rules))
		orderedIDs := make([]string, 0, len(plan.rules))
		for i := range plan.rules {
			r := plan.rules[i]
			r.Position = i
			if old, ok := existingByID[r.ID]; ok {
				r.CreatedAt = old.CreatedAt
				if r.CreatedAt.IsZero() {
					r.CreatedAt = now
				}
				r.UpdatedAt = now
				if err := repo.UpdateRule(ctx, &r); err != nil {
					return err
				}
			} else {
				r.CreatedAt = now
				r.UpdatedAt = now
				if err := repo.CreateRule(ctx, &r); err != nil {
					return err
				}
			}
			kept[r.ID] = true
			orderedIDs = append(orderedIDs, r.ID)
		}
		for _, old := range existing {
			if !kept[old.ID] {
				if err := repo.DeleteRule(ctx, old.ID); err != nil && !errors.Is(err, domain.ErrNotFound) {
					return err
				}
			}
		}
		if len(orderedIDs) > 0 {
			if err := repo.ReorderRules(ctx, orderedIDs); err != nil {
				return err
			}
		}
	}
	if plan.exceptions != nil {
		if len(plan.exceptions.Global) > 0 {
			globalDoc, _, err := s.readExceptionSetting(ctx, ScopeGlobal, "global")
			if err != nil {
				return err
			}
			globalDoc.Global = mergeExceptionLists(globalDoc.Global, plan.exceptions.Global)
			if err := s.writeExceptionSetting(ctx, ScopeGlobal, "global", globalDoc); err != nil {
				return err
			}
		}
		for _, target := range sortedKeys(plan.exceptions.ByMailbox) {
			list := plan.exceptions.ByMailbox[target]
			if len(list) == 0 {
				continue
			}
			mbDoc, _, err := s.readExceptionSetting(ctx, ScopeMailbox, target)
			if err != nil {
				return err
			}
			mbDoc.ByMailbox[target] = mergeExceptionLists(mbDoc.ByMailbox[target], list)
			if err := s.writeExceptionSetting(ctx, ScopeMailbox, target, mbDoc); err != nil {
				return err
			}
		}
	}
	return nil
}
