package settings

import (
	"encoding/json"
	"strings"
)

// Scope selects where an override is stored.
type Scope string

const (
	ScopeGlobal  Scope = "global"
	ScopeMailbox Scope = "mailbox"
)

// Kind is the value type of a setting definition.
type Kind string

const (
	KindString     Kind = "string"
	KindInt        Kind = "int"
	KindBool       Kind = "bool"
	KindStringList Kind = "string_list"
	KindJSON       Kind = "json"
	KindSignature  Kind = "signature"
	KindExceptions Kind = "exceptions"
)

// Activation describes when a changed setting takes effect. Ordinary
// preference keys are immediate; profile-level keys use reload.
const (
	ActivationImmediate = "immediate"
	ActivationReload    = "reload"
)

// Definition is the registry metadata for one typed setting. The web UI renders
// controls and labels from these fields.
type Definition struct {
	Key            string          `json:"key"`
	Section        string          `json:"section"`
	LabelKey       string          `json:"labelKey"`
	DescriptionKey string          `json:"descriptionKey"`
	Kind           Kind            `json:"kind"`
	Scopes         []Scope         `json:"scopes"`
	Default        json.RawMessage `json:"default"`
	Min            *int            `json:"min,omitempty"`
	Max            *int            `json:"max,omitempty"`
	Enum           []string        `json:"enum,omitempty"`
	Unit           string          `json:"unit,omitempty"`
	Activation     string          `json:"activation"`
	Multiline      bool            `json:"multiline"`
	Advanced       bool            `json:"advanced"`
	Sensitive      bool            `json:"-"`
}

// Resolved is the effective value of one setting together with its source and
// the raw values stored at each layer (nil when that layer has no override).
type Resolved struct {
	Key     string           `json:"key"`
	Value   json.RawMessage  `json:"value"`
	Source  string           `json:"source"` // "default", "global" or "mailbox"
	Default json.RawMessage  `json:"default"`
	Global  *json.RawMessage `json:"global"`
	Mailbox *json.RawMessage `json:"mailbox"`
}

// Snapshot is the resolved view for one mailbox (or the global view when
// MailboxID is empty).
type Snapshot struct {
	MailboxID string              `json:"mailboxId"`
	Items     map[string]Resolved `json:"items"`
}

func rawJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic("settings: marshal static default: " + err.Error())
	}
	return b
}

func intPtr(v int) *int { return &v }

func globalScopes() []Scope { return []Scope{ScopeGlobal} }

func globalMailboxScopes() []Scope { return []Scope{ScopeGlobal, ScopeMailbox} }

func labelKey(key string) string       { return "settings." + key + ".label" }
func descriptionKey(key string) string { return "settings." + key + ".description" }

func stringDef(key, section, def string, scopes []Scope, enum []string) Definition {
	return Definition{
		Key:            key,
		Section:        section,
		LabelKey:       labelKey(key),
		DescriptionKey: descriptionKey(key),
		Kind:           KindString,
		Scopes:         scopes,
		Default:        rawJSON(def),
		Enum:           enum,
		Activation:     ActivationImmediate,
	}
}

func intDef(key, section string, def, min, max int, unit string, scopes []Scope) Definition {
	return Definition{
		Key:            key,
		Section:        section,
		LabelKey:       labelKey(key),
		DescriptionKey: descriptionKey(key),
		Kind:           KindInt,
		Scopes:         scopes,
		Default:        rawJSON(def),
		Min:            intPtr(min),
		Max:            intPtr(max),
		Unit:           unit,
		Activation:     ActivationImmediate,
	}
}

func boolDef(key, section string, def bool, scopes []Scope) Definition {
	return Definition{
		Key:            key,
		Section:        section,
		LabelKey:       labelKey(key),
		DescriptionKey: descriptionKey(key),
		Kind:           KindBool,
		Scopes:         scopes,
		Default:        rawJSON(def),
		Activation:     ActivationImmediate,
	}
}

func buildRegistry() []Definition {
	sig := Definition{
		Key:            KeySignature,
		Section:        "compose",
		LabelKey:       labelKey(KeySignature),
		DescriptionKey: descriptionKey(KeySignature),
		Kind:           KindSignature,
		Scopes:         globalMailboxScopes(),
		Default:        json.RawMessage(`{"html":"","text":"","inlineUploadIds":[]}`),
		Activation:     ActivationImmediate,
		Multiline:      true,
	}
	exceptions := Definition{
		Key:            KeyPrivacyExceptions,
		Section:        "privacy",
		LabelKey:       labelKey(KeyPrivacyExceptions),
		DescriptionKey: descriptionKey(KeyPrivacyExceptions),
		Kind:           KindExceptions,
		Scopes:         globalMailboxScopes(),
		Default:        json.RawMessage(`{"global":[],"byMailbox":{}}`),
		Activation:     ActivationImmediate,
	}
	scanOverlap := intDef(KeyScanOverlap, "sync", 5, 0, 60, "minutes", globalScopes())
	scanOverlap.Advanced = true
	reconcile := intDef(KeyReconcileEvery, "sync", 60, 5, 1440, "minutes", globalScopes())
	reconcile.Advanced = true

	defs := []Definition{
		stringDef(KeyLanguage, "appearance", "zh-CN", globalMailboxScopes(), []string{"zh-CN", "zh-TW", "en", "ja", "ko", "es", "fr", "de", "pt-BR", "ru"}),
		stringDef(KeyTheme, "appearance", "system", globalMailboxScopes(), []string{"system", "light", "dark"}),
		stringDef(KeyDensity, "appearance", "comfortable", globalMailboxScopes(), []string{"comfortable", "compact"}),
		stringDef(KeyLayout, "appearance", "auto", globalMailboxScopes(), []string{"auto", "split", "single"}),
		intDef(KeyPageSize, "appearance", 50, 10, 200, "rows", globalMailboxScopes()),
		stringDef(KeyDateFormat, "appearance", "yyyy-MM-dd HH:mm", globalMailboxScopes(), []string{"yyyy-MM-dd HH:mm", "MMM d, yyyy HH:mm", "dd/MM/yyyy HH:mm"}),
		boolDef(KeyRelativeDates, "appearance", true, globalMailboxScopes()),
		stringDef(KeyTimeZone, "appearance", "", globalMailboxScopes(), nil),

		intDef(KeySyncInterval, "sync", 5, 1, 1440, "minutes", globalMailboxScopes()),
		intDef(KeyHeaderIndex, "sync", 30, 5, 1440, "minutes", globalMailboxScopes()),
		boolDef(KeyPrefetchNewBodies, "sync", true, globalMailboxScopes()),
		scanOverlap,
		reconcile,

		stringDef(KeyReadingMode, "reading", "sanitized", globalMailboxScopes(), []string{"sanitized", "simplified", "text"}),
		intDef(KeyMarkReadDelay, "reading", 2, 0, 120, "seconds", globalMailboxScopes()),
		stringDef(KeyMarkReadPolicy, "reading", "delay", globalMailboxScopes(), []string{"delay", "manual"}),

		stringDef(KeyRemoteDefault, "privacy", "block", globalMailboxScopes(), []string{"block", "allow"}),
		boolDef(KeyWarnLinks, "privacy", true, globalMailboxScopes()),
		boolDef(KeyAskExternal, "privacy", false, globalMailboxScopes()),
		stringDef(KeyReceiptPolicy, "privacy", "never", globalMailboxScopes(), []string{"never", "ask"}),
		exceptions,

		boolDef(KeyShowUnsubscribe, "reader", true, globalMailboxScopes()),
		boolDef(KeyShowCodeCopy, "reader", true, globalMailboxScopes()),
		boolDef(KeyShowSenderActions, "reader", true, globalMailboxScopes()),
		boolDef(KeyShowSummaryAction, "reader", true, globalMailboxScopes()),
		boolDef(KeyOneClickEnabled, "reader", true, globalMailboxScopes()),
		boolDef(KeyCodeDetection, "reader", true, globalMailboxScopes()),

		stringDef(KeyComposeMode, "compose", "rich", globalMailboxScopes(), []string{"rich", "plain"}),
		boolDef(KeyQuoteReplies, "compose", true, globalMailboxScopes()),
		intDef(KeyAutosaveDelay, "compose", 2, 0, 30, "seconds", globalScopes()),
		sig,
		stringDef(KeyDefaultMailbox, "compose", "", globalScopes(), nil),

		boolDef(KeyNotifyEnabled, "notifications", false, globalMailboxScopes()),
		boolDef(KeyNotifyUnreadOnly, "notifications", true, globalMailboxScopes()),
		{
			Key:            KeyNotifyFallback,
			Section:        "notifications",
			LabelKey:       labelKey(KeyNotifyFallback),
			DescriptionKey: descriptionKey(KeyNotifyFallback),
			Kind:           KindStringList,
			Scopes:         globalMailboxScopes(),
			Default:        json.RawMessage(`[]`),
			Activation:     ActivationImmediate,
		},
		intDef(KeyNotifyCatchUp, "notifications", 24, 1, 168, "hours", globalMailboxScopes()),
		boolDef(KeyNotifyMailboxAuthAlerts, "notifications", true, globalScopes()),

		intDef(KeyMaxConcurrent, "limits", 4, 1, 64, "requests", globalScopes()),
		intDef(KeyMaxPerHost, "limits", 2, 1, 16, "requests", globalScopes()),
		intDef(KeyRequestTimeout, "limits", 20, 1, 120, "seconds", globalScopes()),
		intDef(KeyUploadBudgetMB, "limits", 25, 1, 200, "MB", globalScopes()),
		intDef(KeyRetryBudget, "limits", 3, 0, 10, "retries", globalScopes()),
		intDef(KeyHistoryRetention, "limits", 90, 1, 365, "days", globalScopes()),

		intDef(KeySessionLifetime, "security", 168, 1, 720, "hours", globalScopes()),
		boolDef(KeySensitiveReauth, "security", true, globalScopes()),
	}
	for i := range defs {
		switch defs[i].Key {
		case KeyRemoteDefault, KeyWarnLinks, KeyAskExternal, KeyReceiptPolicy, KeyPrivacyExceptions,
			KeyOneClickEnabled, KeyNotifyEnabled, KeyNotifyFallback:
			defs[i].Sensitive = true
		}
	}
	return defs
}

// KeysRequireFreshAuth reports whether changing, deleting or resetting any of
// the keys bypasses the owner's security, privacy or notification controls and
// therefore requires fresh authentication (strictly for security.* keys).
func KeysRequireFreshAuth(keys []string) bool {
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if strings.HasPrefix(key, "security.") {
			return true
		}
		if def, ok := registryByKey[key]; ok && def.Sensitive {
			return true
		}
	}
	return false
}

var registryDefs = buildRegistry()

var registryByKey = func() map[string]Definition {
	m := make(map[string]Definition, len(registryDefs))
	for _, d := range registryDefs {
		m[d.Key] = d
	}
	return m
}()

// Registry returns every preference key with its metadata in stable order.
func (s *Service) Registry() []Definition {
	out := make([]Definition, len(registryDefs))
	for i, d := range registryDefs {
		out[i] = cloneDefinition(d)
	}
	return out
}

func cloneDefinition(d Definition) Definition {
	out := d
	out.Scopes = append([]Scope(nil), d.Scopes...)
	if d.Min != nil {
		v := *d.Min
		out.Min = &v
	}
	if d.Max != nil {
		v := *d.Max
		out.Max = &v
	}
	out.Enum = append([]string(nil), d.Enum...)
	out.Default = append(json.RawMessage(nil), d.Default...)
	return out
}

func lookupDefinition(key string) (Definition, bool) {
	d, ok := registryByKey[key]
	return d, ok
}

func supportsScope(d Definition, scope Scope) bool {
	for _, sc := range d.Scopes {
		if sc == scope {
			return true
		}
	}
	return false
}
