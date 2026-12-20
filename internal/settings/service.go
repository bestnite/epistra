package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"mail/internal/domain"
)

// Store is the narrow persistence surface the settings service needs. The
// concrete *domain.Store satisfies it structurally, and tests can supply fakes.
type Store interface {
	Settings() domain.SettingRepo
	Mailboxes() domain.MailboxRepo
	Rules() domain.RuleRepo
	Destinations() domain.DestinationRepo
}

// Service resolves and mutates typed, inheritable settings.
type Service struct {
	st Store
}

// New builds a settings service over st. A nil store is tolerated for read-only
// registry/default use.
func New(st Store) *Service {
	return &Service{st: st}
}

func (s *Service) settingsRepo() domain.SettingRepo {
	if s == nil || s.st == nil {
		return nil
	}
	return s.st.Settings()
}

func (s *Service) mailboxesRepo() domain.MailboxRepo {
	if s == nil || s.st == nil {
		return nil
	}
	return s.st.Mailboxes()
}

func (s *Service) rulesRepo() domain.RuleRepo {
	if s == nil || s.st == nil {
		return nil
	}
	return s.st.Rules()
}

func (s *Service) destinationsRepo() domain.DestinationRepo {
	if s == nil || s.st == nil {
		return nil
	}
	return s.st.Destinations()
}

func copyRaw(raw []byte) json.RawMessage {
	if raw == nil {
		return nil
	}
	return append(json.RawMessage(nil), raw...)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (s *Service) getSetting(ctx context.Context, repo domain.SettingRepo, scope Scope, owner, key string) (json.RawMessage, error) {
	if repo == nil {
		return nil, nil
	}
	st, err := repo.Get(ctx, string(scope), owner, key)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if st == nil {
		return nil, nil
	}
	raw := json.RawMessage(st.Value)
	if !json.Valid(raw) {
		return nil, fmt.Errorf("settings: stored value for %s is not valid JSON: %w", key, domain.ErrInvalid)
	}
	return copyRaw(raw), nil
}

func (s *Service) listSettingMap(ctx context.Context, repo domain.SettingRepo, scope Scope, owner string) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	if repo == nil {
		return out, nil
	}
	rows, err := repo.List(ctx, string(scope), owner)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.Key == "" || row.Scope != "" && row.Scope != string(scope) {
			continue
		}
		def, ok := lookupDefinition(row.Key)
		if !ok || !supportsScope(def, scope) {
			continue
		}
		raw := json.RawMessage(row.Value)
		if !json.Valid(raw) {
			return nil, fmt.Errorf("settings: stored value for %s is not valid JSON: %w", row.Key, domain.ErrInvalid)
		}
		out[row.Key] = copyRaw(raw)
	}
	return out, nil
}

func (s *Service) putSetting(ctx context.Context, scope Scope, owner, key string, value json.RawMessage, at time.Time) error {
	repo := s.settingsRepo()
	if repo == nil {
		return fmt.Errorf("%w: settings store unavailable", domain.ErrUnavailable)
	}
	return repo.Put(ctx, &domain.Setting{
		Scope:     string(scope),
		OwnerID:   owner,
		Key:       key,
		Value:     string(value),
		UpdatedAt: at,
	})
}

func (s *Service) deleteSetting(ctx context.Context, scope Scope, owner, key string) error {
	repo := s.settingsRepo()
	if repo == nil {
		return fmt.Errorf("%w: settings store unavailable", domain.ErrUnavailable)
	}
	err := repo.Delete(ctx, string(scope), owner, key)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	return nil
}

func buildResolved(def Definition, global, mailbox json.RawMessage, mailboxAllowed bool) Resolved {
	defVal := copyRaw(def.Default)
	res := Resolved{
		Key:     def.Key,
		Value:   copyRaw(defVal),
		Source:  "default",
		Default: defVal,
	}
	if len(global) > 0 {
		g := copyRaw(global)
		res.Global = &g
		res.Value = copyRaw(g)
		res.Source = "global"
	}
	if mailboxAllowed && len(mailbox) > 0 {
		m := copyRaw(mailbox)
		res.Mailbox = &m
		res.Value = copyRaw(m)
		res.Source = "mailbox"
	}
	return res
}

func (s *Service) resolve(ctx context.Context, def Definition, mailboxID string) (Resolved, error) {
	repo := s.settingsRepo()
	var global, mailbox json.RawMessage
	if repo != nil {
		var err error
		global, err = s.getSetting(ctx, repo, ScopeGlobal, "global", def.Key)
		if err != nil {
			return Resolved{}, err
		}
		if mailboxID != "" && supportsScope(def, ScopeMailbox) {
			mailbox, err = s.getSetting(ctx, repo, ScopeMailbox, mailboxID, def.Key)
			if err != nil {
				return Resolved{}, err
			}
		}
	}
	return buildResolved(def, global, mailbox, mailboxID != ""), nil
}

// Effective resolves the effective JSON value of key for mailboxID (empty for
// the global view).
func (s *Service) Effective(ctx context.Context, mailboxID, key string) (json.RawMessage, error) {
	def, ok := lookupDefinition(key)
	if !ok {
		return nil, fieldValidation(key, "unknown setting key")
	}
	res, err := s.resolve(ctx, def, mailboxID)
	if err != nil {
		return nil, err
	}
	return res.Value, nil
}

func (s *Service) effectiveTyped(ctx context.Context, mailboxID, key string, want Kind) (json.RawMessage, error) {
	def, ok := lookupDefinition(key)
	if !ok {
		return nil, fieldValidation(key, "unknown setting key")
	}
	if def.Kind != want {
		return nil, fmt.Errorf("%w: setting %s is %s, not %s", domain.ErrInvalid, key, def.Kind, want)
	}
	return s.Effective(ctx, mailboxID, key)
}

// String returns the effective string value of key.
func (s *Service) String(ctx context.Context, mailboxID, key string) (string, error) {
	raw, err := s.effectiveTyped(ctx, mailboxID, key, KindString)
	if err != nil {
		return "", err
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("%w: setting %s is not a string", domain.ErrInvalid, key)
	}
	return v, nil
}

// Int returns the effective integer value of key.
func (s *Service) Int(ctx context.Context, mailboxID, key string) (int, error) {
	raw, err := s.effectiveTyped(ctx, mailboxID, key, KindInt)
	if err != nil {
		return 0, err
	}
	var v int
	if err := json.Unmarshal(raw, &v); err != nil {
		return 0, fmt.Errorf("%w: setting %s is not an integer", domain.ErrInvalid, key)
	}
	return v, nil
}

// Bool returns the effective boolean value of key.
func (s *Service) Bool(ctx context.Context, mailboxID, key string) (bool, error) {
	raw, err := s.effectiveTyped(ctx, mailboxID, key, KindBool)
	if err != nil {
		return false, err
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return false, fmt.Errorf("%w: setting %s is not a boolean", domain.ErrInvalid, key)
	}
	return v, nil
}

// Strings returns the effective string-list value of key. Lists replace rather
// than merge across scopes.
func (s *Service) Strings(ctx context.Context, mailboxID, key string) ([]string, error) {
	raw, err := s.effectiveTyped(ctx, mailboxID, key, KindStringList)
	if err != nil {
		return nil, err
	}
	var v []string
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("%w: setting %s is not a string list", domain.ErrInvalid, key)
	}
	if v == nil {
		v = []string{}
	}
	return v, nil
}

// Snapshot returns every registered setting resolved for mailboxID. An empty
// mailboxID returns the global/default view with Mailbox fields nil; a
// non-empty mailboxID must identify an existing mailbox when the mailbox repo is
// available.
func (s *Service) Snapshot(ctx context.Context, mailboxID string) (*Snapshot, error) {
	if mailboxID != "" {
		if s == nil || s.st == nil {
			return nil, fieldValidation("mailboxId", "mailbox does not exist")
		}
		ok, err := s.mailboxExists(ctx, mailboxID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fieldValidation("mailboxId", "mailbox does not exist")
		}
	}
	snap := &Snapshot{
		MailboxID: mailboxID,
		Items:     make(map[string]Resolved, len(registryDefs)),
	}
	repo := s.settingsRepo()
	globalRows, err := s.listSettingMap(ctx, repo, ScopeGlobal, "global")
	if err != nil {
		return nil, err
	}
	var mailboxRows map[string]json.RawMessage
	if mailboxID != "" {
		mailboxRows, err = s.listSettingMap(ctx, repo, ScopeMailbox, mailboxID)
		if err != nil {
			return nil, err
		}
	}
	for _, def := range registryDefs {
		var g, m json.RawMessage
		if v, ok := globalRows[def.Key]; ok {
			g = v
		}
		if mailboxID != "" && supportsScope(def, ScopeMailbox) {
			if v, ok := mailboxRows[def.Key]; ok {
				m = v
			}
		}
		snap.Items[def.Key] = buildResolved(def, g, m, mailboxID != "")
	}
	return snap, nil
}

// ListOverrides returns the raw override values stored for exactly one scope
// and owner. Unknown/unregistered stored keys and keys not valid at that scope
// are not returned.
func (s *Service) ListOverrides(ctx context.Context, scope Scope, ownerID string) (map[string]json.RawMessage, error) {
	normScope, owner, verr := s.normalizeScope(ctx, scope, ownerID)
	if verr != nil {
		return nil, verr
	}
	repo := s.settingsRepo()
	return s.listSettingMap(ctx, repo, normScope, owner)
}

// Set validates every value as a unit before writing any of them. Unknown keys,
// wrong kinds, out-of-range values, wrong scopes and missing mailbox owners
// reject the entire save with *domain.ValidationError.
//
// privacy.exceptions is intentionally rejected here: use PutException,
// DeleteException and ClearExceptions so keyed merging and value normalization
// are always applied.
func (s *Service) Set(ctx context.Context, scope Scope, ownerID string, values map[string]json.RawMessage) error {
	normScope, owner, verr := s.normalizeScope(ctx, scope, ownerID)
	if verr != nil {
		return verr
	}
	repo := s.settingsRepo()
	if repo == nil {
		if len(values) == 0 {
			return nil
		}
		return fmt.Errorf("%w: settings store unavailable", domain.ErrUnavailable)
	}
	keys := sortedKeys(values)
	var fields []domain.FieldError
	validated := make(map[string]json.RawMessage, len(keys))
	for _, key := range keys {
		def, ok := lookupDefinition(key)
		if !ok {
			fields = append(fields, domain.FieldError{Field: key, Message: "unknown setting key"})
			continue
		}
		if key == KeyPrivacyExceptions {
			fields = append(fields, domain.FieldError{Field: key, Message: "privacy.exceptions is managed through the exception helpers"})
			continue
		}
		if !supportsScope(def, normScope) {
			fields = append(fields, domain.FieldError{Field: key, Message: fmt.Sprintf("setting is not allowed at %s scope", normScope)})
			continue
		}
		val, err := s.validateValue(ctx, def, values[key])
		if err != nil {
			fields = append(fields, domain.FieldError{Field: key, Message: err.Error()})
			continue
		}
		validated[key] = val
	}
	if len(fields) > 0 {
		return &domain.ValidationError{Fields: fields}
	}
	now := time.Now().UTC()
	for _, key := range keys {
		if err := s.putSetting(ctx, normScope, owner, key, validated[key], now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) validateResetKey(key string, scope Scope) *domain.ValidationError {
	def, ok := lookupDefinition(key)
	if !ok {
		return fieldValidation(key, "unknown setting key")
	}
	if !supportsScope(def, scope) {
		return fieldValidation(key, fmt.Sprintf("setting is not allowed at %s scope", scope))
	}
	return nil
}

// Reset removes one override so the setting inherits again.
func (s *Service) Reset(ctx context.Context, scope Scope, ownerID, key string) error {
	normScope, owner, verr := s.normalizeScope(ctx, scope, ownerID)
	if verr != nil {
		return verr
	}
	if verr := s.validateResetKey(key, normScope); verr != nil {
		return verr
	}
	return s.deleteSetting(ctx, normScope, owner, key)
}

// ResetMany removes the named overrides as a unit. An empty keys slice resets
// every stored override for the scope and owner.
func (s *Service) ResetMany(ctx context.Context, scope Scope, ownerID string, keys []string) error {
	normScope, owner, verr := s.normalizeScope(ctx, scope, ownerID)
	if verr != nil {
		return verr
	}
	repo := s.settingsRepo()
	if repo == nil {
		return fmt.Errorf("%w: settings store unavailable", domain.ErrUnavailable)
	}
	if len(keys) == 0 {
		rows, err := repo.List(ctx, string(normScope), owner)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := s.deleteSetting(ctx, normScope, owner, row.Key); err != nil {
				return err
			}
		}
		return nil
	}
	var fields []domain.FieldError
	seen := make(map[string]bool, len(keys))
	unique := make([]string, 0, len(keys))
	for _, key := range keys {
		if seen[key] {
			continue
		}
		seen[key] = true
		if verr := s.validateResetKey(key, normScope); verr != nil {
			fields = append(fields, verr.Fields...)
			continue
		}
		unique = append(unique, key)
	}
	if len(fields) > 0 {
		return validationFromFields(fields)
	}
	for _, key := range unique {
		if err := s.deleteSetting(ctx, normScope, owner, key); err != nil {
			return err
		}
	}
	return nil
}
