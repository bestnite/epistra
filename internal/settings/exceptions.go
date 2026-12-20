package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"mail/internal/domain"
)

// Privacy exception types and decisions stored under privacy.exceptions.
const (
	ExceptionSender         = "sender"
	ExceptionSenderDomain   = "sender_domain"
	ExceptionResourceOrigin = "resource_origin"
	DecisionAllow           = "allow"
	DecisionBlock           = "block"
)

func exceptionKey(typ, value string) string { return typ + "\x00" + value }

func sortExceptions(list []domain.PrivacyException) []domain.PrivacyException {
	if len(list) == 0 {
		return nil
	}
	out := append([]domain.PrivacyException(nil), list...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Type != out[j].Type {
			return out[i].Type < out[j].Type
		}
		if out[i].Value != out[j].Value {
			return out[i].Value < out[j].Value
		}
		return out[i].Decision < out[j].Decision
	})
	return out
}

// mergeExceptionLists merges keyed rules in order; a later list replaces an
// earlier decision for the same (type, value) key.
func mergeExceptionLists(lists ...[]domain.PrivacyException) []domain.PrivacyException {
	byKey := map[string]domain.PrivacyException{}
	order := make([]string, 0)
	for _, list := range lists {
		for _, ex := range list {
			k := exceptionKey(ex.Type, ex.Value)
			if _, exists := byKey[k]; !exists {
				order = append(order, k)
			}
			byKey[k] = ex
		}
	}
	if len(order) == 0 {
		return nil
	}
	out := make([]domain.PrivacyException, 0, len(order))
	for _, k := range order {
		out = append(out, byKey[k])
	}
	return sortExceptions(out)
}

func copyPrivacyExceptions(doc domain.PrivacyExceptions) domain.PrivacyExceptions {
	out := domain.PrivacyExceptions{
		Global:    append([]domain.PrivacyException(nil), doc.Global...),
		ByMailbox: make(map[string][]domain.PrivacyException, len(doc.ByMailbox)),
	}
	for id, list := range doc.ByMailbox {
		out.ByMailbox[id] = append([]domain.PrivacyException(nil), list...)
	}
	return out
}

func (s *Service) readExceptionSetting(ctx context.Context, scope Scope, owner string) (domain.PrivacyExceptions, bool, error) {
	empty := domain.PrivacyExceptions{ByMailbox: map[string][]domain.PrivacyException{}}
	repo := s.settingsRepo()
	if repo == nil {
		return empty, false, nil
	}
	st, err := repo.Get(ctx, string(scope), owner, KeyPrivacyExceptions)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return empty, false, nil
		}
		return empty, false, err
	}
	if st == nil || strings.TrimSpace(st.Value) == "" {
		return empty, false, nil
	}
	var doc domain.PrivacyExceptions
	if err := json.Unmarshal([]byte(st.Value), &doc); err != nil {
		return empty, false, fmt.Errorf("%w: stored privacy exceptions are not valid JSON", domain.ErrInvalid)
	}
	if doc.ByMailbox == nil {
		doc.ByMailbox = map[string][]domain.PrivacyException{}
	}
	doc.Global = sortExceptions(doc.Global)
	for id, list := range doc.ByMailbox {
		doc.ByMailbox[id] = sortExceptions(list)
	}
	return doc, true, nil
}

func cleanExceptionDoc(doc domain.PrivacyExceptions) domain.PrivacyExceptions {
	out := domain.PrivacyExceptions{
		Global:    sortExceptions(doc.Global),
		ByMailbox: map[string][]domain.PrivacyException{},
	}
	for id, list := range doc.ByMailbox {
		cleaned := sortExceptions(list)
		if len(cleaned) > 0 {
			out.ByMailbox[id] = cleaned
		}
	}
	return out
}

func (s *Service) writeExceptionSetting(ctx context.Context, scope Scope, owner string, doc domain.PrivacyExceptions) error {
	clean := cleanExceptionDoc(doc)
	if len(clean.Global) == 0 && len(clean.ByMailbox) == 0 {
		return s.deleteSetting(ctx, scope, owner, KeyPrivacyExceptions)
	}
	raw := rawJSON(clean)
	return s.putSetting(ctx, scope, owner, KeyPrivacyExceptions, raw, time.Now().UTC())
}

// Exceptions returns the stored privacy exception rules. With an empty
// mailboxID it returns the global list plus every mailbox's raw byMailbox list
// (from the global row and all mailbox rows, merged keyed by type+value with
// the mailbox row winning). With a non-empty mailboxID it returns the global
// list and only that mailbox's raw byMailbox list; decisions are not collapsed
// across scopes here (use ResolveException for the effective decision).
func (s *Service) Exceptions(ctx context.Context, mailboxID string) (domain.PrivacyExceptions, error) {
	out := domain.PrivacyExceptions{
		Global:    []domain.PrivacyException{},
		ByMailbox: map[string][]domain.PrivacyException{},
	}
	if mailboxID != "" {
		if s != nil && s.st != nil {
			ok, err := s.mailboxExists(ctx, mailboxID)
			if err != nil {
				return out, err
			}
			if !ok {
				return out, fieldValidation("mailboxId", "mailbox does not exist")
			}
		}
	}
	globalDoc, _, err := s.readExceptionSetting(ctx, ScopeGlobal, "global")
	if err != nil {
		return out, err
	}
	out.Global = append(out.Global, globalDoc.Global...)
	if mailboxID != "" {
		merged := append([]domain.PrivacyException(nil), globalDoc.ByMailbox[mailboxID]...)
		mbDoc, _, err := s.readExceptionSetting(ctx, ScopeMailbox, mailboxID)
		if err != nil {
			return out, err
		}
		merged = mergeExceptionLists(merged, mbDoc.ByMailbox[mailboxID], mbDoc.Global)
		if len(merged) > 0 {
			out.ByMailbox[mailboxID] = merged
		}
		return out, nil
	}
	for id, list := range globalDoc.ByMailbox {
		merged := mergeExceptionLists(list)
		if len(merged) > 0 {
			out.ByMailbox[id] = merged
		}
	}
	if mbRepo := s.mailboxesRepo(); mbRepo != nil {
		mailboxes, err := mbRepo.ListMailboxes(ctx)
		if err != nil {
			return out, err
		}
		for _, mb := range mailboxes {
			mbDoc, _, err := s.readExceptionSetting(ctx, ScopeMailbox, mb.ID)
			if err != nil {
				return out, err
			}
			merged := mergeExceptionLists(out.ByMailbox[mb.ID], mbDoc.ByMailbox[mb.ID], mbDoc.Global)
			if len(merged) > 0 {
				out.ByMailbox[mb.ID] = merged
			} else {
				delete(out.ByMailbox, mb.ID)
			}
		}
	}
	return out, nil
}

// ResolveException resolves the exception decision for one normalized key.
// A mailbox-level decision for the same (type, value) replaces the global
// counterpart. source is "mailbox" or "global" when ok is true.
func (s *Service) ResolveException(ctx context.Context, mailboxID, typ, value string) (decision string, source string, ok bool) {
	typ = strings.ToLower(strings.TrimSpace(typ))
	normValue, err := normalizeExceptionValue(typ, value)
	if err != nil {
		return "", "", false
	}
	key := exceptionKey(typ, normValue)
	globalDoc, _, err := s.readExceptionSetting(ctx, ScopeGlobal, "global")
	if err != nil {
		return "", "", false
	}
	if mailboxID != "" {
		mbDecisions := map[string]string{}
		for _, ex := range globalDoc.ByMailbox[mailboxID] {
			mbDecisions[exceptionKey(ex.Type, ex.Value)] = ex.Decision
		}
		mbDoc, _, err := s.readExceptionSetting(ctx, ScopeMailbox, mailboxID)
		if err != nil {
			return "", "", false
		}
		for _, ex := range mbDoc.ByMailbox[mailboxID] {
			mbDecisions[exceptionKey(ex.Type, ex.Value)] = ex.Decision
		}
		for _, ex := range mbDoc.Global {
			mbDecisions[exceptionKey(ex.Type, ex.Value)] = ex.Decision
		}
		if d, found := mbDecisions[key]; found {
			return d, "mailbox", true
		}
	}
	for _, ex := range globalDoc.Global {
		if exceptionKey(ex.Type, ex.Value) == key {
			return ex.Decision, "global", true
		}
	}
	return "", "", false
}

// PutException validates, normalizes and stores one exception in the given
// scope. sender_domain rules require confirmBroad=true and public suffixes are
// rejected. An existing rule with the same (type, normalized value) in the same
// scope is replaced.
func (s *Service) PutException(ctx context.Context, scope Scope, ownerID string, ex domain.PrivacyException, confirmBroad bool) error {
	normScope, owner, verr := s.normalizeScope(ctx, scope, ownerID)
	if verr != nil {
		return verr
	}
	norm, err := normalizeException(ex)
	if err != nil {
		if ve, ok := err.(*domain.ValidationError); ok {
			return ve
		}
		return fieldValidation("value", err.Error())
	}
	if norm.Type == ExceptionSenderDomain && !confirmBroad {
		return fieldValidation("confirmBroad", "sender domain rules require explicit confirmation")
	}
	if s.settingsRepo() == nil {
		return fmt.Errorf("%w: settings store unavailable", domain.ErrUnavailable)
	}
	doc, _, err := s.readExceptionSetting(ctx, normScope, owner)
	if err != nil {
		return err
	}
	key := exceptionKey(norm.Type, norm.Value)
	replace := func(list []domain.PrivacyException) []domain.PrivacyException {
		out := make([]domain.PrivacyException, 0, len(list)+1)
		for _, item := range list {
			if exceptionKey(item.Type, item.Value) != key {
				out = append(out, item)
			}
		}
		out = append(out, norm)
		return sortExceptions(out)
	}
	if normScope == ScopeGlobal {
		doc.Global = replace(doc.Global)
	} else {
		doc.ByMailbox[owner] = replace(doc.ByMailbox[owner])
	}
	return s.writeExceptionSetting(ctx, normScope, owner, doc)
}

// DeleteException removes one exception rule from the given scope/owner.
// Deleting a rule that does not exist is a no-op.
func (s *Service) DeleteException(ctx context.Context, scope Scope, ownerID, typ, value string) error {
	normScope, owner, verr := s.normalizeScope(ctx, scope, ownerID)
	if verr != nil {
		return verr
	}
	typ = strings.ToLower(strings.TrimSpace(typ))
	switch typ {
	case ExceptionSender, ExceptionSenderDomain, ExceptionResourceOrigin:
	default:
		return fieldValidation("type", "exception type must be sender, sender_domain or resource_origin")
	}
	normValue, err := normalizeExceptionValue(typ, value)
	if err != nil {
		return fieldValidation("value", err.Error())
	}
	if s.settingsRepo() == nil {
		return fmt.Errorf("%w: settings store unavailable", domain.ErrUnavailable)
	}
	key := exceptionKey(typ, normValue)
	remove := func(list []domain.PrivacyException) []domain.PrivacyException {
		out := make([]domain.PrivacyException, 0, len(list))
		for _, item := range list {
			if exceptionKey(item.Type, item.Value) != key {
				out = append(out, item)
			}
		}
		return out
	}
	doc, exists, err := s.readExceptionSetting(ctx, normScope, owner)
	if err != nil || !exists {
		return err
	}
	if normScope == ScopeGlobal {
		doc.Global = remove(doc.Global)
	} else {
		doc.ByMailbox[owner] = remove(doc.ByMailbox[owner])
	}
	return s.writeExceptionSetting(ctx, normScope, owner, doc)
}

// ClearExceptions removes every exception rule for the given scope/owner.
// Clearing global keeps mailbox-specific rules intact, and clearing one mailbox
// keeps global rules and other mailboxes' rules intact.
func (s *Service) ClearExceptions(ctx context.Context, scope Scope, ownerID string) error {
	normScope, owner, verr := s.normalizeScope(ctx, scope, ownerID)
	if verr != nil {
		return verr
	}
	if s.settingsRepo() == nil {
		return fmt.Errorf("%w: settings store unavailable", domain.ErrUnavailable)
	}
	if normScope == ScopeGlobal {
		doc, exists, err := s.readExceptionSetting(ctx, ScopeGlobal, "global")
		if err != nil || !exists {
			return err
		}
		doc.Global = nil
		return s.writeExceptionSetting(ctx, ScopeGlobal, "global", doc)
	}
	doc, exists, err := s.readExceptionSetting(ctx, ScopeMailbox, owner)
	if err != nil {
		return err
	}
	if exists {
		delete(doc.ByMailbox, owner)
		if err := s.writeExceptionSetting(ctx, ScopeMailbox, owner, doc); err != nil {
			return err
		}
	}
	// Also drop any mailbox-scoped copy that may live in the global row.
	globalDoc, gexists, err := s.readExceptionSetting(ctx, ScopeGlobal, "global")
	if err != nil {
		return err
	}
	if gexists {
		if _, found := globalDoc.ByMailbox[owner]; found {
			delete(globalDoc.ByMailbox, owner)
			if err := s.writeExceptionSetting(ctx, ScopeGlobal, "global", globalDoc); err != nil {
				return err
			}
		}
	}
	return nil
}

// loadAllExceptions returns the merged global + per-mailbox exception document
// for export (mailbox rows replace the same key in the global row).
func (s *Service) loadAllExceptions(ctx context.Context) (*domain.PrivacyExceptions, error) {
	result := &domain.PrivacyExceptions{
		Global:    []domain.PrivacyException{},
		ByMailbox: map[string][]domain.PrivacyException{},
	}
	globalDoc, _, err := s.readExceptionSetting(ctx, ScopeGlobal, "global")
	if err != nil {
		return nil, err
	}
	result.Global = append(result.Global, globalDoc.Global...)
	for id, list := range globalDoc.ByMailbox {
		merged := mergeExceptionLists(list)
		if len(merged) > 0 {
			result.ByMailbox[id] = merged
		}
	}
	if mbRepo := s.mailboxesRepo(); mbRepo != nil {
		mailboxes, err := mbRepo.ListMailboxes(ctx)
		if err != nil {
			return nil, err
		}
		for _, mb := range mailboxes {
			mbDoc, _, err := s.readExceptionSetting(ctx, ScopeMailbox, mb.ID)
			if err != nil {
				return nil, err
			}
			merged := mergeExceptionLists(result.ByMailbox[mb.ID], mbDoc.ByMailbox[mb.ID], mbDoc.Global)
			if len(merged) > 0 {
				result.ByMailbox[mb.ID] = merged
			} else {
				delete(result.ByMailbox, mb.ID)
			}
		}
	}
	return result, nil
}

// currentExceptionAllowKeys collects every normalized allow key currently
// stored in global or mailbox scopes.
func (s *Service) currentExceptionAllowKeys(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	doc, err := s.loadAllExceptions(ctx)
	if err != nil {
		return nil, err
	}
	add := func(list []domain.PrivacyException) {
		for _, ex := range list {
			if ex.Decision == DecisionAllow {
				out[exceptionKey(ex.Type, ex.Value)] = true
			}
		}
	}
	add(doc.Global)
	for _, list := range doc.ByMailbox {
		add(list)
	}
	return out, nil
}
