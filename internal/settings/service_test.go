package settings

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"mail/internal/domain"
)

type fakeSettingsRepo struct {
	rows map[string]domain.Setting
}

func settingKey(scope, owner, key string) string { return scope + "\x00" + owner + "\x00" + key }

func (f *fakeSettingsRepo) Get(_ context.Context, scope, owner, key string) (*domain.Setting, error) {
	row, ok := f.rows[settingKey(scope, owner, key)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := row
	return &cp, nil
}

func (f *fakeSettingsRepo) Put(_ context.Context, s *domain.Setting) error {
	f.rows[settingKey(s.Scope, s.OwnerID, s.Key)] = *s
	return nil
}

func (f *fakeSettingsRepo) Delete(_ context.Context, scope, owner, key string) error {
	k := settingKey(scope, owner, key)
	if _, ok := f.rows[k]; !ok {
		return domain.ErrNotFound
	}
	delete(f.rows, k)
	return nil
}

func (f *fakeSettingsRepo) List(_ context.Context, scope, owner string) ([]domain.Setting, error) {
	out := []domain.Setting{}
	for _, row := range f.rows {
		if row.Scope == scope && row.OwnerID == owner {
			out = append(out, row)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (f *fakeSettingsRepo) DeleteOwner(_ context.Context, owner string) error {
	for k, row := range f.rows {
		if row.OwnerID == owner {
			delete(f.rows, k)
		}
	}
	return nil
}

type fakeMailboxRepo struct {
	rows map[string]domain.Mailbox
}

func (f *fakeMailboxRepo) CreateMailbox(_ context.Context, m *domain.Mailbox) error {
	f.rows[m.ID] = *m
	return nil
}

func (f *fakeMailboxRepo) UpdateMailbox(_ context.Context, m *domain.Mailbox) error {
	if _, ok := f.rows[m.ID]; !ok {
		return domain.ErrNotFound
	}
	f.rows[m.ID] = *m
	return nil
}

func (f *fakeMailboxRepo) GetMailbox(_ context.Context, id string) (*domain.Mailbox, error) {
	m, ok := f.rows[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := m
	return &cp, nil
}

func (f *fakeMailboxRepo) ListMailboxes(_ context.Context) ([]domain.Mailbox, error) {
	out := make([]domain.Mailbox, 0, len(f.rows))
	for _, m := range f.rows {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (f *fakeMailboxRepo) DeleteMailbox(_ context.Context, id string) error {
	if _, ok := f.rows[id]; !ok {
		return domain.ErrNotFound
	}
	delete(f.rows, id)
	return nil
}

func (f *fakeMailboxRepo) GetCredential(context.Context, string) (*domain.MailboxCredential, error) {
	return nil, domain.ErrNotFound
}
func (f *fakeMailboxRepo) PutCredential(context.Context, *domain.MailboxCredential) error { return nil }
func (f *fakeMailboxRepo) DeleteCredential(context.Context, string) error                 { return nil }

type fakeRuleRepo struct {
	rows map[string]domain.Rule
}

func (f *fakeRuleRepo) CreateRule(_ context.Context, r *domain.Rule) error {
	if _, exists := f.rows[r.ID]; exists {
		return domain.ErrConflict
	}
	f.rows[r.ID] = *r
	return nil
}

func (f *fakeRuleRepo) UpdateRule(_ context.Context, r *domain.Rule) error {
	if _, ok := f.rows[r.ID]; !ok {
		return domain.ErrNotFound
	}
	f.rows[r.ID] = *r
	return nil
}

func (f *fakeRuleRepo) GetRule(_ context.Context, id string) (*domain.Rule, error) {
	r, ok := f.rows[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := r
	return &cp, nil
}

func (f *fakeRuleRepo) ListRules(context.Context) ([]domain.Rule, error) {
	out := make([]domain.Rule, 0, len(f.rows))
	for _, r := range f.rows {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Position != out[j].Position {
			return out[i].Position < out[j].Position
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (f *fakeRuleRepo) DeleteRule(_ context.Context, id string) error {
	if _, ok := f.rows[id]; !ok {
		return domain.ErrNotFound
	}
	delete(f.rows, id)
	return nil
}

func (f *fakeRuleRepo) ReorderRules(_ context.Context, ids []string) error {
	for pos, id := range ids {
		r, ok := f.rows[id]
		if !ok {
			return domain.ErrNotFound
		}
		r.Position = pos
		f.rows[id] = r
	}
	return nil
}

type fakeDestinationRepo struct {
	rows map[string]domain.Destination
}

func (f *fakeDestinationRepo) CreateDestination(_ context.Context, d *domain.Destination) error {
	f.rows[d.ID] = *d
	return nil
}

func (f *fakeDestinationRepo) UpdateDestination(_ context.Context, d *domain.Destination) error {
	if _, ok := f.rows[d.ID]; !ok {
		return domain.ErrNotFound
	}
	f.rows[d.ID] = *d
	return nil
}

func (f *fakeDestinationRepo) UpdateDestinationIfUnchanged(_ context.Context, d *domain.Destination, expected *domain.Destination) error {
	cur, ok := f.rows[d.ID]
	if !ok {
		return domain.ErrNotFound
	}
	if expected == nil || cur.UpdatedAt != expected.UpdatedAt || cur.Fingerprint != expected.Fingerprint || cur.SecretCiphertext != expected.SecretCiphertext {
		return domain.ErrConflict
	}
	f.rows[d.ID] = *d
	return nil
}

func (f *fakeDestinationRepo) GetDestination(_ context.Context, id string) (*domain.Destination, error) {
	d, ok := f.rows[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := d
	return &cp, nil
}

func (f *fakeDestinationRepo) ListDestinations(context.Context) ([]domain.Destination, error) {
	out := make([]domain.Destination, 0, len(f.rows))
	for _, d := range f.rows {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeDestinationRepo) DeleteDestination(_ context.Context, id string) error {
	if _, ok := f.rows[id]; !ok {
		return domain.ErrNotFound
	}
	delete(f.rows, id)
	return nil
}

type fakeStore struct {
	settings     *fakeSettingsRepo
	mailboxes    *fakeMailboxRepo
	rules        *fakeRuleRepo
	destinations *fakeDestinationRepo
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		settings:     &fakeSettingsRepo{rows: map[string]domain.Setting{}},
		mailboxes:    &fakeMailboxRepo{rows: map[string]domain.Mailbox{}},
		rules:        &fakeRuleRepo{rows: map[string]domain.Rule{}},
		destinations: &fakeDestinationRepo{rows: map[string]domain.Destination{}},
	}
}

func (f *fakeStore) Settings() domain.SettingRepo         { return f.settings }
func (f *fakeStore) Mailboxes() domain.MailboxRepo        { return f.mailboxes }
func (f *fakeStore) Rules() domain.RuleRepo               { return f.rules }
func (f *fakeStore) Destinations() domain.DestinationRepo { return f.destinations }

func rawValue(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustSet(t *testing.T, s *Service, scope Scope, owner string, values map[string]any) {
	t.Helper()
	raw := make(map[string]json.RawMessage, len(values))
	for k, v := range values {
		raw[k] = rawValue(t, v)
	}
	if err := s.Set(context.Background(), scope, owner, raw); err != nil {
		t.Fatalf("Set(%s,%s) failed: %v", scope, owner, err)
	}
}

func mustMB(t *testing.T, st *fakeStore, id, name, email string, order int) {
	t.Helper()
	if err := st.mailboxes.CreateMailbox(context.Background(), &domain.Mailbox{
		ID: id, Name: name, Email: email, SortOrder: order,
	}); err != nil {
		t.Fatal(err)
	}
}

func mustDest(t *testing.T, st *fakeStore, id string) {
	t.Helper()
	if err := st.destinations.CreateDestination(context.Background(), &domain.Destination{ID: id, Name: id, Kind: "ntfy"}); err != nil {
		t.Fatal(err)
	}
}

func asValidation(t *testing.T, err error) *domain.ValidationError {
	t.Helper()
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	var ve *domain.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("expected *domain.ValidationError, got %T: %v", err, err)
	}
	if !errors.Is(err, domain.ErrInvalid) {
		t.Fatalf("validation error must unwrap to ErrInvalid: %v", err)
	}
	return ve
}

func TestRegistryCompletenessAndDefaults(t *testing.T) {
	expected := []string{
		KeyLanguage, KeyTheme, KeyDensity, KeyLayout, KeyPageSize, KeyDateFormat, KeyRelativeDates, KeyTimeZone,
		KeySyncInterval, KeyHeaderIndex, KeyScanOverlap, KeyReconcileEvery, KeyPrefetchNewBodies,
		KeyReadingMode, KeyMarkReadDelay, KeyMarkReadPolicy,
		KeyRemoteDefault, KeyWarnLinks, KeyAskExternal, KeyReceiptPolicy, KeyPrivacyExceptions,
		KeyShowUnsubscribe, KeyShowCodeCopy, KeyShowSenderActions, KeyShowSummaryAction, KeyOneClickEnabled, KeyCodeDetection,
		KeyComposeMode, KeyQuoteReplies, KeyAutosaveDelay, KeySignature, KeyDefaultMailbox,
		KeyNotifyEnabled, KeyNotifyUnreadOnly, KeyNotifyFallback, KeyNotifyCatchUp, KeyNotifyMailboxAuthAlerts,
		KeyMaxConcurrent, KeyMaxPerHost, KeyRequestTimeout, KeyUploadBudgetMB, KeyRetryBudget, KeyHistoryRetention,
		KeySessionLifetime, KeySensitiveReauth,
	}
	st := newFakeStore()
	s := New(st)
	reg := s.Registry()
	if len(reg) != len(expected) {
		t.Fatalf("registry has %d definitions, want %d", len(reg), len(expected))
	}
	seen := map[string]bool{}
	ctx := context.Background()
	for _, def := range reg {
		if seen[def.Key] {
			t.Fatalf("duplicate key %s", def.Key)
		}
		seen[def.Key] = true
		if def.Section == "" || def.LabelKey == "" || def.DescriptionKey == "" || def.Activation != ActivationImmediate {
			t.Errorf("%s: missing metadata: %+v", def.Key, def)
		}
		if len(def.Scopes) == 0 || def.Default == nil || def.Kind == "" {
			t.Errorf("%s: missing kind/scopes/default", def.Key)
		}
		if _, err := s.validateValue(ctx, def, def.Default); err != nil {
			t.Errorf("%s: default %s invalid: %v", def.Key, def.Default, err)
		}
	}
	for _, k := range expected {
		if !seen[k] {
			t.Errorf("registry missing key %s", k)
		}
	}
	// Mailbox capability flags on representative keys.
	byKey := map[string]Definition{}
	for _, d := range reg {
		byKey[d.Key] = d
	}
	if supportsScope(byKey[KeySyncInterval], ScopeMailbox) == false || supportsScope(byKey[KeyMaxConcurrent], ScopeMailbox) {
		t.Errorf("scope flags wrong for sync/limits")
	}
	if !byKey[KeyScanOverlap].Advanced || !byKey[KeyReconcileEvery].Advanced {
		t.Errorf("scan overlap and reconcile should be advanced")
	}
	wantLanguages := []string{"zh-CN", "zh-TW", "en", "ja", "ko", "es", "fr", "de", "pt-BR", "ru"}
	if !reflect.DeepEqual(byKey[KeyLanguage].Enum, wantLanguages) {
		t.Errorf("language enum = %v, want %v", byKey[KeyLanguage].Enum, wantLanguages)
	}
	// Registry marshals with camelCase web keys.
	b, _ := json.Marshal(byKey[KeySyncInterval])
	for _, tag := range []string{`"key"`, `"section"`, `"labelKey"`, `"descriptionKey"`, `"kind"`, `"scopes"`, `"default"`, `"min"`, `"max"`, `"unit"`, `"activation"`, `"multiline"`, `"advanced"`} {
		if !strings.Contains(string(b), tag) {
			t.Errorf("definition JSON missing %s: %s", tag, b)
		}
	}
	rb, _ := json.Marshal(Resolved{Key: KeySyncInterval})
	for _, tag := range []string{`"key"`, `"value"`, `"source"`, `"default"`, `"global"`, `"mailbox"`} {
		if !strings.Contains(string(rb), tag) {
			t.Errorf("resolved JSON missing %s: %s", tag, rb)
		}
	}
}

func TestInheritanceResolution(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	mustMB(t, st, "mb1", "Personal", "p@example.com", 1)
	mustMB(t, st, "mb2", "Receipts", "r@example.com", 2)
	s := New(st)

	mustSet(t, s, ScopeGlobal, "global", map[string]any{KeySyncInterval: 5})
	mustSet(t, s, ScopeMailbox, "mb1", map[string]any{KeySyncInterval: 1})
	if v, _ := s.Int(ctx, "mb1", KeySyncInterval); v != 1 {
		t.Fatalf("mb1 interval = %d, want 1", v)
	}
	if v, _ := s.Int(ctx, "mb2", KeySyncInterval); v != 5 {
		t.Fatalf("mb2 inherited interval = %d, want 5", v)
	}
	mustSet(t, s, ScopeGlobal, "global", map[string]any{KeySyncInterval: 15})
	if v, _ := s.Int(ctx, "mb1", KeySyncInterval); v != 1 {
		t.Fatalf("mb1 interval after global change = %d, want 1", v)
	}
	if v, _ := s.Int(ctx, "mb2", KeySyncInterval); v != 15 {
		t.Fatalf("mb2 inherited interval after global change = %d, want 15", v)
	}
	if err := s.Reset(ctx, ScopeMailbox, "mb1", KeySyncInterval); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Int(ctx, "mb1", KeySyncInterval); v != 15 {
		t.Fatalf("mb1 after reset = %d, want inherited 15", v)
	}
	raw, err := s.Effective(ctx, "mb1", KeySyncInterval)
	if err != nil || string(raw) != "15" {
		t.Fatalf("Effective = %s, %v", raw, err)
	}

	// Snapshot global view and mailbox view.
	snap, err := s.Snapshot(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	item := snap.Items[KeySyncInterval]
	if item.Source != "global" || item.Mailbox != nil || item.Global == nil || string(item.Value) != "15" {
		t.Fatalf("global snapshot item: %+v", item)
	}
	mustSet(t, s, ScopeMailbox, "mb1", map[string]any{KeySyncInterval: 1})
	snap, err = s.Snapshot(ctx, "mb1")
	if err != nil {
		t.Fatal(err)
	}
	item = snap.Items[KeySyncInterval]
	if item.Source != "mailbox" || item.Mailbox == nil || string(item.Value) != "1" || string(*item.Mailbox) != "1" {
		t.Fatalf("mailbox snapshot item: %+v", item)
	}
	if snap.MailboxID != "mb1" {
		t.Fatalf("snapshot mailboxId = %q", snap.MailboxID)
	}
	if _, err := s.Snapshot(ctx, "missing"); err == nil {
		t.Fatal("Snapshot with missing mailbox should fail")
	}
	// Convenience accessors.
	mustSet(t, s, ScopeGlobal, "global", map[string]any{KeyLanguage: "en", KeyWarnLinks: false})
	if v, err := s.String(ctx, "", KeyLanguage); err != nil || v != "en" {
		t.Fatalf("String = %q, %v", v, err)
	}
	if v, err := s.Bool(ctx, "", KeyWarnLinks); err != nil || v != false {
		t.Fatalf("Bool = %v, %v", v, err)
	}
	if _, err := s.String(ctx, "", KeyWarnLinks); err == nil {
		t.Fatal("String on bool must fail")
	}
}

func TestExplicitFalseZeroEmptyAndListReplacement(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	mustMB(t, st, "mb1", "Personal", "p@example.com", 1)
	mustDest(t, st, "d1")
	mustDest(t, st, "d2")
	s := New(st)

	// Explicit values equal to defaults are still stored overrides.
	mustSet(t, s, ScopeGlobal, "global", map[string]any{
		KeyAskExternal:    false,
		KeyRetryBudget:    0,
		KeyTimeZone:       "",
		KeyNotifyFallback: []string{},
	})
	for _, key := range []string{KeyAskExternal, KeyRetryBudget, KeyTimeZone, KeyNotifyFallback} {
		res, err := s.resolve(ctx, registryByKey[key], "")
		if err != nil {
			t.Fatal(err)
		}
		if res.Source != "global" {
			t.Errorf("%s source = %q, want global", key, res.Source)
		}
	}
	if v, _ := s.Bool(ctx, "", KeyAskExternal); v != false {
		t.Fatalf("ask external = %v", v)
	}
	if v, _ := s.Int(ctx, "", KeyRetryBudget); v != 0 {
		t.Fatalf("retry budget = %d", v)
	}
	if v, _ := s.String(ctx, "", KeyTimeZone); v != "" {
		t.Fatalf("timezone = %q", v)
	}
	if v, _ := s.Strings(ctx, "", KeyNotifyFallback); len(v) != 0 {
		t.Fatalf("fallback = %v", v)
	}
	// Mailbox false override.
	mustSet(t, s, ScopeGlobal, "global", map[string]any{KeyWarnLinks: true})
	mustSet(t, s, ScopeMailbox, "mb1", map[string]any{KeyWarnLinks: false})
	if v, _ := s.Bool(ctx, "mb1", KeyWarnLinks); v != false {
		t.Fatalf("mailbox false override lost")
	}
	// Lists replace, never merge.
	mustSet(t, s, ScopeGlobal, "global", map[string]any{KeyNotifyFallback: []string{"d1"}})
	mustSet(t, s, ScopeMailbox, "mb1", map[string]any{KeyNotifyFallback: []string{"d2"}})
	if v, _ := s.Strings(ctx, "mb1", KeyNotifyFallback); !reflect.DeepEqual(v, []string{"d2"}) {
		t.Fatalf("mailbox list = %v, want [d2]", v)
	}
	mustSet(t, s, ScopeMailbox, "mb1", map[string]any{KeyNotifyFallback: []string{}})
	if v, _ := s.Strings(ctx, "mb1", KeyNotifyFallback); len(v) != 0 {
		t.Fatalf("empty mailbox list should replace global, got %v", v)
	}
}

func TestSetValidationIsAtomic(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	mustMB(t, st, "mb1", "Personal", "p@example.com", 1)
	mustDest(t, st, "d1")
	s := New(st)

	failCases := []struct {
		name   string
		scope  Scope
		owner  string
		values map[string]any
		field  string
	}{
		{"unknown key", ScopeGlobal, "global", map[string]any{"no.such": 1}, "no.such"},
		{"wrong type", ScopeGlobal, "global", map[string]any{KeyPageSize: "50"}, KeyPageSize},
		{"out of range low", ScopeGlobal, "global", map[string]any{KeyPageSize: 9}, KeyPageSize},
		{"out of range high", ScopeGlobal, "global", map[string]any{KeyPageSize: 201}, KeyPageSize},
		{"bad enum", ScopeGlobal, "global", map[string]any{KeyTheme: "blue"}, KeyTheme},
		{"bad timezone", ScopeGlobal, "global", map[string]any{KeyTimeZone: "Mars/Olympus"}, KeyTimeZone},
		{"bad bool", ScopeGlobal, "global", map[string]any{KeyWarnLinks: "true"}, KeyWarnLinks},
		{"null int", ScopeGlobal, "global", map[string]any{KeyPageSize: nil}, KeyPageSize},
		{"bad list", ScopeGlobal, "global", map[string]any{KeyNotifyFallback: []any{1}}, KeyNotifyFallback},
		{"missing destination", ScopeGlobal, "global", map[string]any{KeyNotifyFallback: []string{"nope"}}, KeyNotifyFallback},
		{"missing default mailbox", ScopeGlobal, "global", map[string]any{KeyDefaultMailbox: "nope"}, KeyDefaultMailbox},
		{"global-only at mailbox", ScopeMailbox, "mb1", map[string]any{KeyMaxConcurrent: 8}, KeyMaxConcurrent},
		{"missing mailbox owner", ScopeMailbox, "", map[string]any{KeyTheme: "dark"}, "ownerId"},
		{"nonexistent mailbox owner", ScopeMailbox, "missing", map[string]any{KeyTheme: "dark"}, "ownerId"},
		{"bad scope", Scope("weird"), "global", map[string]any{KeyTheme: "dark"}, "scope"},
		{"global wrong owner", ScopeGlobal, "mb1", map[string]any{KeyTheme: "dark"}, "ownerId"},
		{"privacy exceptions generic", ScopeGlobal, "global", map[string]any{KeyPrivacyExceptions: map[string]any{"global": []any{}}}, KeyPrivacyExceptions},
	}
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			raw := map[string]json.RawMessage{}
			for k, v := range tc.values {
				raw[k] = rawValue(t, v)
			}
			err := s.Set(ctx, tc.scope, tc.owner, raw)
			ve := asValidation(t, err)
			if len(ve.Fields) == 0 || ve.Fields[0].Field != tc.field {
				t.Fatalf("fields = %+v, want field %s", ve.Fields, tc.field)
			}
		})
	}

	// Bad compose.signature variants.
	badSigs := []any{
		map[string]any{"html": "<script>alert(1)</script>", "text": "", "inlineUploadIds": []string{}},
		map[string]any{"html": "<iframe src=\"x\"></iframe>", "text": "", "inlineUploadIds": []string{}},
		map[string]any{"html": "<object data=\"x\"></object>", "text": "", "inlineUploadIds": []string{}},
		map[string]any{"html": "<style>body{}</style>", "text": "", "inlineUploadIds": []string{}},
		map[string]any{"html": "<img src=x onerror=alert(1)>", "text": "", "inlineUploadIds": []string{}},
		map[string]any{"html": "<img src=\"https://tracker.example/x.png\">", "text": "", "inlineUploadIds": []string{}},
		map[string]any{"html": "<img srcset=\"https://tracker.example/x.png 1x\">", "text": "", "inlineUploadIds": []string{}},
		map[string]any{"html": "<a href=\"data:image/svg+xml,<svg onload=alert(1)>\">x</a>", "text": "", "inlineUploadIds": []string{}},
		map[string]any{"html": "<div>ok</div>", "text": strings.Repeat("x", maxSignatureTextBytes+1), "inlineUploadIds": []string{}},
		map[string]any{"html": strings.Repeat("x", maxSignatureHTMLBytes+1), "text": "", "inlineUploadIds": []string{}},
		map[string]any{"html": "", "text": "", "inlineUploadIds": []any{1}},
		map[string]any{"html": "", "text": "", "inlineUploadIds": []string{""}},
		map[string]any{"html": "", "text": "", "inlineUploadIds": []string{}, "extra": true},
		"not an object",
	}
	for i, sig := range badSigs {
		err := s.Set(ctx, ScopeGlobal, "global", map[string]json.RawMessage{KeySignature: rawValue(t, sig)})
		ve := asValidation(t, err)
		if len(ve.Fields) != 1 || ve.Fields[0].Field != KeySignature {
			t.Fatalf("signature case %d: fields %+v", i, ve.Fields)
		}
	}

	// Valid signature accepted and normalized.
	validSig := map[string]any{"html": `<p>Regards <img src="cid:logo"></p>`, "text": "Regards", "inlineUploadIds": []string{"up_1"}}
	mustSet(t, s, ScopeGlobal, "global", map[string]any{KeySignature: validSig})

	// Multi-error save touches nothing.
	raw := map[string]json.RawMessage{
		KeyTheme:    rawValue(t, "dark"),
		KeyPageSize: rawValue(t, 999),
	}
	ve := asValidation(t, s.Set(ctx, ScopeGlobal, "global", raw))
	if len(ve.Fields) != 1 || ve.Fields[0].Field != KeyPageSize {
		t.Fatalf("multi-error fields = %+v", ve.Fields)
	}
	if _, err := st.settings.Get(ctx, "global", "global", KeyTheme); !errors.Is(err, domain.ErrNotFound) {
		t.Fatal("invalid save must not persist the valid sibling value")
	}
	raw[KeyTheme] = rawValue(t, "blue")
	ve = asValidation(t, s.Set(ctx, ScopeGlobal, "global", raw))
	if len(ve.Fields) != 2 {
		t.Fatalf("expected two aggregated errors, got %+v", ve.Fields)
	}
	// Valid default mailbox and destination.
	mustSet(t, s, ScopeGlobal, "global", map[string]any{KeyDefaultMailbox: "mb1", KeyNotifyFallback: []string{"d1"}})
	if v, _ := s.String(ctx, "", KeyDefaultMailbox); v != "mb1" {
		t.Fatalf("default mailbox = %q", v)
	}
}

func TestResetManyAndListOverrides(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	mustMB(t, st, "mb1", "Personal", "p@example.com", 1)
	s := New(st)
	mustSet(t, s, ScopeGlobal, "global", map[string]any{KeyTheme: "dark", KeyLanguage: "en", KeyPageSize: 20})
	mustSet(t, s, ScopeMailbox, "mb1", map[string]any{KeyTheme: "light", KeyPageSize: 30})
	// Direct unknown/global-only rows should be filtered from ListOverrides.
	_ = st.settings.Put(ctx, &domain.Setting{Scope: "mailbox", OwnerID: "mb1", Key: "bogus", Value: "1"})
	_ = st.settings.Put(ctx, &domain.Setting{Scope: "mailbox", OwnerID: "mb1", Key: KeyMaxConcurrent, Value: "8"})

	ov, err := s.ListOverrides(ctx, ScopeMailbox, "mb1")
	if err != nil {
		t.Fatal(err)
	}
	if len(ov) != 2 || string(ov[KeyPageSize]) != "30" || string(ov[KeyTheme]) != `"light"` {
		t.Fatalf("mailbox overrides = %v", ov)
	}
	ov, _ = s.ListOverrides(ctx, ScopeGlobal, "")
	if len(ov) != 3 {
		t.Fatalf("global overrides = %v", ov)
	}
	if _, err := s.ListOverrides(ctx, ScopeGlobal, "other"); err == nil {
		t.Fatal("ListOverrides global with non-global owner must fail")
	}

	// ResetMany specific keys validates as a unit.
	err = s.ResetMany(ctx, ScopeGlobal, "global", []string{KeyTheme, "unknown.key"})
	asValidation(t, err)
	if v, _ := s.Int(ctx, "", KeyPageSize); v != 20 {
		t.Fatal("failed ResetMany must not delete valid key")
	}
	if err := s.ResetMany(ctx, ScopeGlobal, "global", []string{KeyTheme}); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.String(ctx, "", KeyTheme); v != "system" {
		t.Fatalf("theme after reset = %q", v)
	}
	if v, _ := s.String(ctx, "mb1", KeyTheme); v != "light" {
		t.Fatalf("mailbox override should survive global reset, got %q", v)
	}
	// Empty keys resets all overrides for owner only.
	if err := s.ResetMany(ctx, ScopeGlobal, "global", nil); err != nil {
		t.Fatal(err)
	}
	ov, _ = s.ListOverrides(ctx, ScopeGlobal, "global")
	if len(ov) != 0 {
		t.Fatalf("global overrides after full reset = %v", ov)
	}
	ov, _ = s.ListOverrides(ctx, ScopeMailbox, "mb1")
	if len(ov) != 2 {
		t.Fatalf("mailbox overrides should be untouched: %v", ov)
	}
	// Reset forces inherited value.
	if v, _ := s.String(ctx, "", KeyLanguage); v != "zh-CN" {
		t.Fatalf("language after global reset = %q, want default", v)
	}
}

func TestPrivacyExceptions(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	mustMB(t, st, "mb1", "Personal", "p@example.com", 1)
	mustMB(t, st, "mb2", "Receipts", "r@example.com", 2)
	s := New(st)

	// Sender normalization and display-name rejection.
	if err := s.PutException(ctx, ScopeGlobal, "global", domain.PrivacyException{Type: "sender", Value: "Alice@Example.COM", Decision: "allow"}, false); err != nil {
		t.Fatal(err)
	}
	dec, src, ok := s.ResolveException(ctx, "mb1", "sender", "ALICE@example.com")
	if !ok || dec != "allow" || src != "global" {
		t.Fatalf("resolved = %q %q %v", dec, src, ok)
	}
	err := s.PutException(ctx, ScopeGlobal, "global", domain.PrivacyException{Type: "sender", Value: "Alice <alice@example.com>", Decision: "allow"}, false)
	ve := asValidation(t, err)
	if ve.Fields[0].Field != "value" {
		t.Fatalf("display name field = %+v", ve.Fields)
	}
	// Sender domain requires broad confirmation and rejects public suffixes.
	err = s.PutException(ctx, ScopeGlobal, "global", domain.PrivacyException{Type: "sender_domain", Value: "Example.COM", Decision: "allow"}, false)
	ve = asValidation(t, err)
	if ve.Fields[0].Field != "confirmBroad" {
		t.Fatalf("confirmBroad field = %+v", ve.Fields)
	}
	err = s.PutException(ctx, ScopeGlobal, "global", domain.PrivacyException{Type: "sender_domain", Value: "co.uk", Decision: "allow"}, true)
	asValidation(t, err)
	if err := s.PutException(ctx, ScopeGlobal, "global", domain.PrivacyException{Type: "sender_domain", Value: "Example.COM", Decision: "allow"}, true); err != nil {
		t.Fatal(err)
	}
	if dec, src, ok := s.ResolveException(ctx, "", "sender_domain", "example.com"); !ok || dec != "allow" || src != "global" {
		t.Fatalf("domain resolve = %q %q %v", dec, src, ok)
	}
	// Resource origins normalize lower host and drop default port; reject paths and non-HTTPS.
	badOrigins := []string{"http://cdn.example.com", "https://cdn.example.com/path", "https://cdn.example.com?x=1", "https://user@cdn.example.com", "https://cdn.example.com#frag"}
	for _, origin := range badOrigins {
		err := s.PutException(ctx, ScopeGlobal, "global", domain.PrivacyException{Type: "resource_origin", Value: origin, Decision: "allow"}, false)
		asValidation(t, err)
	}
	if err := s.PutException(ctx, ScopeGlobal, "global", domain.PrivacyException{Type: "resource_origin", Value: "https://CDN.Example.com:443/", Decision: "allow"}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.PutException(ctx, ScopeGlobal, "global", domain.PrivacyException{Type: "resource_origin", Value: "https://Img.Example.com:8443", Decision: "allow"}, false); err != nil {
		t.Fatal(err)
	}
	ex, _ := s.Exceptions(ctx, "")
	foundDefault, foundPort := false, false
	for _, e := range ex.Global {
		if e.Type == "resource_origin" && e.Value == "https://cdn.example.com" {
			foundDefault = true
		}
		if e.Type == "resource_origin" && e.Value == "https://img.example.com:8443" {
			foundPort = true
		}
	}
	if !foundDefault || !foundPort {
		t.Fatalf("normalized origins missing: %+v", ex.Global)
	}
	// Mailbox decision replaces global counterpart for the same key.
	if err := s.PutException(ctx, ScopeMailbox, "mb1", domain.PrivacyException{Type: "resource_origin", Value: "https://cdn.example.com", Decision: "block"}, false); err != nil {
		t.Fatal(err)
	}
	if dec, src, ok := s.ResolveException(ctx, "mb1", "resource_origin", "https://cdn.example.com/"); !ok || dec != "block" || src != "mailbox" {
		t.Fatalf("mailbox override = %q %q %v", dec, src, ok)
	}
	if dec, src, ok := s.ResolveException(ctx, "mb2", "resource_origin", "https://cdn.example.com"); !ok || dec != "allow" || src != "global" {
		t.Fatalf("mb2 global = %q %q %v", dec, src, ok)
	}
	// Replacing same key in same scope updates, no duplicates.
	if err := s.PutException(ctx, ScopeGlobal, "global", domain.PrivacyException{Type: "sender", Value: "alice@example.com", Decision: "block"}, false); err != nil {
		t.Fatal(err)
	}
	count := 0
	ex, _ = s.Exceptions(ctx, "")
	for _, e := range ex.Global {
		if e.Type == "sender" && e.Value == "alice@example.com" {
			count++
			if e.Decision != "block" {
				t.Fatalf("decision not replaced: %+v", e)
			}
		}
	}
	if count != 1 {
		t.Fatalf("sender rule duplicated: %d", count)
	}
	// Raw Exceptions view with mailbox id includes global + that mailbox only.
	exMB, err := s.Exceptions(ctx, "mb1")
	if err != nil {
		t.Fatal(err)
	}
	if len(exMB.Global) == 0 || len(exMB.ByMailbox["mb1"]) != 1 || len(exMB.ByMailbox["mb2"]) != 0 {
		t.Fatalf("Exceptions(mb1) = %+v", exMB)
	}
	// Delete mailbox exception restores global inheritance.
	if err := s.DeleteException(ctx, ScopeMailbox, "mb1", "resource_origin", "https://cdn.example.com"); err != nil {
		t.Fatal(err)
	}
	if dec, src, ok := s.ResolveException(ctx, "mb1", "resource_origin", "https://cdn.example.com"); !ok || dec != "allow" || src != "global" {
		t.Fatalf("after delete = %q %q %v", dec, src, ok)
	}
	// Add another mailbox rule, then clear scopes independently.
	if err := s.PutException(ctx, ScopeMailbox, "mb1", domain.PrivacyException{Type: "sender", Value: "bob@example.org", Decision: "allow"}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.PutException(ctx, ScopeMailbox, "mb2", domain.PrivacyException{Type: "sender", Value: "carol@example.org", Decision: "allow"}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearExceptions(ctx, ScopeGlobal, "global"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.ResolveException(ctx, "", "resource_origin", "https://cdn.example.com"); ok {
		t.Fatal("global exceptions should be cleared")
	}
	if dec, src, ok := s.ResolveException(ctx, "mb1", "sender", "bob@example.org"); !ok || dec != "allow" || src != "mailbox" {
		t.Fatalf("mailbox rule lost after global clear: %q %q %v", dec, src, ok)
	}
	if err := s.ClearExceptions(ctx, ScopeMailbox, "mb1"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.ResolveException(ctx, "mb1", "sender", "bob@example.org"); ok {
		t.Fatal("mb1 exceptions should be cleared")
	}
	if dec, _, ok := s.ResolveException(ctx, "mb2", "sender", "carol@example.org"); !ok || dec != "allow" {
		t.Fatal("other mailbox exceptions must survive")
	}
}

func TestExportImportDefaultsAndNoSecrets(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	mustMB(t, st, "mb1", "Personal", "p@example.com", 1)
	mustMB(t, st, "mb2", "Receipts", "r@example.com", 2)
	mustDest(t, st, "d1")
	s := New(st)
	mustSet(t, s, ScopeGlobal, "global", map[string]any{KeyLanguage: "en", KeyTheme: "light"})
	mustSet(t, s, ScopeMailbox, "mb1", map[string]any{KeySyncInterval: 1})
	if err := s.PutException(ctx, ScopeGlobal, "global", domain.PrivacyException{Type: "sender", Value: "a@example.com", Decision: "allow"}, false); err != nil {
		t.Fatal(err)
	}
	if err := s.PutException(ctx, ScopeMailbox, "mb1", domain.PrivacyException{Type: "resource_origin", Value: "https://cdn.example.com", Decision: "allow"}, false); err != nil {
		t.Fatal(err)
	}
	now := nowForTest()
	_ = st.rules.CreateRule(ctx, &domain.Rule{ID: "r2", Position: 2, Enabled: true, Action: "mute", CreatedAt: now, UpdatedAt: now})
	_ = st.rules.CreateRule(ctx, &domain.Rule{ID: "r1", Position: 1, Enabled: true, Action: "notify", Targets: domain.RuleTargetsFromIDs([]string{"d1"}), CreatedAt: now, UpdatedAt: now})

	doc, err := s.Export(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Version != 1 || doc.ExportedAt.IsZero() || doc.Exceptions != nil {
		t.Fatalf("export header/exceptions wrong: %+v", doc)
	}
	if _, ok := doc.Global[KeyPrivacyExceptions]; ok {
		t.Fatal("global map must exclude privacy.exceptions")
	}
	if string(doc.Global[KeyLanguage]) != `"en"` || string(doc.Global[KeyTheme]) != `"light"` {
		t.Fatalf("global export = %v", doc.Global)
	}
	if len(doc.Mailboxes) != 1 || doc.Mailboxes[0].ID != "mb1" || doc.Mailboxes[0].Name != "Personal" || doc.Mailboxes[0].Email != "p@example.com" {
		t.Fatalf("mailbox export = %+v", doc.Mailboxes)
	}
	if string(doc.Mailboxes[0].Values[KeySyncInterval]) != "1" {
		t.Fatalf("mailbox values = %v", doc.Mailboxes[0].Values)
	}
	if len(doc.Rules) != 2 || doc.Rules[0].ID != "r1" || doc.Rules[1].ID != "r2" {
		t.Fatalf("rules export order = %+v", doc.Rules)
	}
	// No forbidden secret fields in serialized export.
	b, _ := json.Marshal(doc)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"secrets", "destinations", "sessions", "credentials", "password", "token", "secret", "exceptions"} {
		if _, ok := top[forbidden]; ok {
			t.Errorf("export contains forbidden top-level field %q", forbidden)
		}
	}
	for _, bad := range []string{"secretCiphertext", "passwordHash", "accessToken", "refreshToken"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("export JSON contains secret marker %q", bad)
		}
	}
	// Including exceptions exports them separately, not in Global.
	doc2, err := s.Export(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if doc2.Exceptions == nil || len(doc2.Exceptions.Global) != 1 || len(doc2.Exceptions.ByMailbox["mb1"]) != 1 {
		t.Fatalf("exceptions export = %+v", doc2.Exceptions)
	}
	if _, ok := doc2.Global[KeyPrivacyExceptions]; ok {
		t.Fatal("global map must still exclude privacy.exceptions")
	}
}

func nowForTest() (t time.Time) { return time.Now().UTC() }

func TestImportRemapsAndDisablesUnresolved(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	mustMB(t, st, "mb-new", "New", "new@example.com", 1)
	mustDest(t, st, "dest-new")
	s := New(st)

	doc := &ExportDoc{
		Version: 1,
		Global: map[string]json.RawMessage{
			KeyLanguage:       rawValue(t, "en"),
			KeyNotifyFallback: rawValue(t, []string{"d-old"}),
			KeyDefaultMailbox: rawValue(t, "mb-old"),
		},
		Mailboxes: []MailboxExport{
			{ID: "mb-old", Name: "Old", Email: "old@example.com", Values: map[string]json.RawMessage{KeySyncInterval: rawValue(t, 1)}},
			{ID: "mb-gone", Name: "Gone", Email: "gone@example.com", Values: map[string]json.RawMessage{KeySyncInterval: rawValue(t, 9)}},
		},
		Rules: []domain.Rule{
			{ID: "r-old", Enabled: true, MailboxID: "mb-old", Action: "notify", Targets: domain.RuleTargetsFromIDs([]string{"d-old"}), MatchSubject: []string{"invoice"}},
		},
	}
	opts := ImportOptions{
		MailboxMap:     map[string]string{"mb-old": "mb-new"},
		DestinationMap: map[string]string{"d-old": "dest-new"},
	}
	prev, err := s.PreviewImport(ctx, doc, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !prev.Valid || len(prev.Errors) != 0 {
		t.Fatalf("preview invalid: %+v", prev)
	}
	if !reflect.DeepEqual(prev.UnresolvedMailboxIDs, []string{"mb-gone"}) {
		t.Fatalf("unresolved mailboxes = %v", prev.UnresolvedMailboxIDs)
	}
	if len(prev.UnresolvedDestinationIDs) != 0 || prev.RulesDisabled != 0 {
		t.Fatalf("unexpected unresolved dests/rules: %+v", prev)
	}
	// Check settings changes: global language, fallback remapped, default mailbox remapped, mailbox remap.
	changes := map[string]ImportChange{}
	for _, c := range prev.SettingsChanged {
		changes[string(c.Scope)+"|"+c.OwnerID+"|"+c.Key] = c
	}
	if c, ok := changes["global|global|"+KeyLanguage]; !ok || string(c.Old) != `"zh-CN"` || string(c.New) != `"en"` {
		t.Fatalf("language change = %+v", changes)
	}
	if c := changes["global|global|"+KeyNotifyFallback]; string(c.New) != `["dest-new"]` {
		t.Fatalf("fallback remap new = %s", c.New)
	}
	if c := changes["global|global|"+KeyDefaultMailbox]; string(c.New) != `"mb-new"` {
		t.Fatalf("default mailbox remap new = %s", c.New)
	}
	if c, ok := changes["mailbox|mb-new|"+KeySyncInterval]; !ok || string(c.New) != "1" {
		t.Fatalf("mailbox change = %+v", changes)
	}
	if _, ok := changes["mailbox|mb-new|"+KeyDefaultMailbox]; ok {
		t.Fatal("global-only key must not import at mailbox scope")
	}
	// Preview wrote nothing.
	if ov, _ := s.ListOverrides(ctx, ScopeGlobal, "global"); len(ov) != 0 {
		t.Fatalf("preview mutated store: %v", ov)
	}

	applied, err := s.Import(ctx, doc, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !applied.Valid || applied.RulesDisabled != 0 {
		t.Fatalf("applied preview = %+v", applied)
	}
	if v, _ := s.String(ctx, "", KeyLanguage); v != "en" {
		t.Fatalf("language = %q", v)
	}
	if v, _ := s.String(ctx, "", KeyDefaultMailbox); v != "mb-new" {
		t.Fatalf("default mailbox = %q", v)
	}
	if v, _ := s.Strings(ctx, "", KeyNotifyFallback); !reflect.DeepEqual(v, []string{"dest-new"}) {
		t.Fatalf("fallback = %v", v)
	}
	if v, _ := s.Int(ctx, "mb-new", KeySyncInterval); v != 1 {
		t.Fatalf("mb-new interval = %d", v)
	}
	rules, _ := st.rules.ListRules(ctx)
	if len(rules) != 1 || rules[0].ID != "r-old" || rules[0].MailboxID != "mb-new" || !reflect.DeepEqual(domain.RuleTargetIDs(rules[0].Targets), []string{"dest-new"}) || !rules[0].Enabled {
		t.Fatalf("imported rule = %+v", rules)
	}

	// Unresolved references disable rules and remaining entries are skipped.
	doc2 := &ExportDoc{
		Version: 1,
		Global:  map[string]json.RawMessage{},
		Rules: []domain.Rule{
			{ID: "r-dest", Enabled: true, Action: "notify", Targets: domain.RuleTargetsFromIDs([]string{"missing-dest"})},
			{ID: "r-mb", Enabled: true, MailboxID: "missing-mb", Action: "notify", Targets: domain.RuleTargetsFromIDs([]string{"dest-new"})},
			{ID: "r-ok", Enabled: true, Action: "mute"},
		},
	}
	prev2, err := s.PreviewImport(ctx, doc2, ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !prev2.Valid {
		t.Fatalf("unresolved refs should not invalidate import: %+v", prev2.Errors)
	}
	if prev2.RulesDisabled != 2 {
		t.Fatalf("rulesDisabled = %d, want 2", prev2.RulesDisabled)
	}
	if !reflect.DeepEqual(prev2.UnresolvedMailboxIDs, []string{"missing-mb"}) || !reflect.DeepEqual(prev2.UnresolvedDestinationIDs, []string{"missing-dest"}) {
		t.Fatalf("unresolved = %v / %v", prev2.UnresolvedMailboxIDs, prev2.UnresolvedDestinationIDs)
	}
	ap2, err := s.Import(ctx, doc2, ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ap2.RulesDisabled != 2 {
		t.Fatalf("applied rulesDisabled = %d", ap2.RulesDisabled)
	}
	rules, _ = st.rules.ListRules(ctx)
	byID := map[string]domain.Rule{}
	for _, r := range rules {
		byID[r.ID] = r
	}
	if byID["r-dest"].Enabled || len(byID["r-dest"].Targets) != 0 {
		t.Fatalf("r-dest should be disabled without dangling refs: %+v", byID["r-dest"])
	}
	if byID["r-mb"].Enabled {
		t.Fatalf("r-mb should be disabled: %+v", byID["r-mb"])
	}
	if !byID["r-ok"].Enabled || byID["r-ok"].Action != "mute" {
		t.Fatalf("r-ok = %+v", byID["r-ok"])
	}
	if _, exists := byID["r-old"]; exists {
		t.Fatal("full rule import should remove rules absent from the document")
	}
}

func TestImportPreviewExceptionsAndAutomaticHosts(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	mustMB(t, st, "mb1", "Personal", "p@example.com", 1)
	mustMB(t, st, "mb-new", "New", "n@example.com", 2)
	s := New(st)
	if err := s.PutException(ctx, ScopeGlobal, "global", domain.PrivacyException{Type: "resource_origin", Value: "https://existing.example", Decision: "allow"}, false); err != nil {
		t.Fatal(err)
	}
	doc := &ExportDoc{
		Version: 1,
		Global:  map[string]json.RawMessage{},
		Exceptions: &domain.PrivacyExceptions{
			Global: []domain.PrivacyException{
				{Type: "sender", Value: "user@example.com", Decision: "allow"},
				{Type: "sender_domain", Value: "cdn.example.org", Decision: "allow"},
				{Type: "resource_origin", Value: "https://existing.example", Decision: "allow"},
				{Type: "resource_origin", Value: "https://blocked.example", Decision: "block"},
			},
			ByMailbox: map[string][]domain.PrivacyException{
				"mb1": {{Type: "resource_origin", Value: "https://Tracker.Example:8443", Decision: "allow"}},
			},
		},
	}
	// Without includeExceptions nothing is previewed or granted.
	prev, err := s.PreviewImport(ctx, doc, ImportOptions{IncludeExceptions: false})
	if err != nil {
		t.Fatal(err)
	}
	if !prev.Valid || len(prev.NewAutomaticImageHosts) != 0 {
		t.Fatalf("exceptions should be ignored when not included: %+v", prev)
	}
	if _, err := s.Import(ctx, doc, ImportOptions{IncludeExceptions: false}); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := s.ResolveException(ctx, "mb1", "sender", "user@example.com"); ok {
		t.Fatal("exceptions imported when IncludeExceptions=false")
	}
	prev, err = s.PreviewImport(ctx, doc, ImportOptions{IncludeExceptions: true})
	if err != nil {
		t.Fatal(err)
	}
	if !prev.Valid {
		t.Fatalf("preview errors: %+v", prev.Errors)
	}
	wantHosts := []string{"cdn.example.org", "tracker.example", "user@example.com"}
	if !reflect.DeepEqual(prev.NewAutomaticImageHosts, wantHosts) {
		t.Fatalf("new hosts = %v, want %v", prev.NewAutomaticImageHosts, wantHosts)
	}
	opts := ImportOptions{IncludeExceptions: true, MailboxMap: map[string]string{"mb1": "mb-new"}}
	prev, err = s.PreviewImport(ctx, doc, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !prev.Valid {
		t.Fatalf("mapped preview errors: %+v", prev.Errors)
	}
	if _, err := s.Import(ctx, doc, opts); err != nil {
		t.Fatal(err)
	}
	if dec, src, ok := s.ResolveException(ctx, "mb-new", "resource_origin", "https://tracker.example:8443"); !ok || dec != "allow" || src != "mailbox" {
		t.Fatalf("imported mailbox exception = %q %q %v", dec, src, ok)
	}
	if dec, src, ok := s.ResolveException(ctx, "", "sender", "user@example.com"); !ok || dec != "allow" || src != "global" {
		t.Fatalf("imported global exception = %q %q %v", dec, src, ok)
	}
	if dec, _, ok := s.ResolveException(ctx, "", "resource_origin", "https://blocked.example"); !ok || dec != "block" {
		t.Fatalf("imported block = %q %v", dec, ok)
	}

	// Invalid exceptions mark the preview invalid and block all writes.
	badDoc := &ExportDoc{
		Version: 1,
		Global:  map[string]json.RawMessage{KeyTheme: rawValue(t, "dark")},
		Exceptions: &domain.PrivacyExceptions{
			Global: []domain.PrivacyException{
				{Type: "sender_domain", Value: "co.uk", Decision: "allow"},
				{Type: "sender", Value: "Bob <bob@example.com>", Decision: "allow"},
			},
		},
	}
	prevBad, err := s.PreviewImport(ctx, badDoc, ImportOptions{IncludeExceptions: true})
	if err != nil {
		t.Fatal(err)
	}
	if prevBad.Valid || len(prevBad.Errors) != 2 {
		t.Fatalf("invalid exceptions preview = %+v", prevBad)
	}
	apBad, err := s.Import(ctx, badDoc, ImportOptions{IncludeExceptions: true})
	asValidation(t, err)
	if apBad == nil || apBad.Valid {
		t.Fatal("Import should return the invalid preview and validation error")
	}
	if v, _ := s.String(ctx, "", KeyTheme); v != "system" {
		t.Fatal("invalid import must not apply valid sibling settings")
	}
}

func TestImportInvalidDocumentAppliesNothing(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	mustMB(t, st, "mb1", "Personal", "p@example.com", 1)
	s := New(st)

	doc := &ExportDoc{
		Version: 1,
		Global: map[string]json.RawMessage{
			KeyLanguage:   rawValue(t, "en"),
			KeyPageSize:   rawValue(t, 999),
			"unknown.key": rawValue(t, 1),
		},
		Mailboxes: []MailboxExport{{ID: "mb1", Values: map[string]json.RawMessage{KeyMaxConcurrent: rawValue(t, 4)}}},
	}
	prev, err := s.PreviewImport(ctx, doc, ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if prev.Valid || len(prev.Errors) != 3 {
		t.Fatalf("expected 3 errors, got %+v", prev)
	}
	ap, err := s.Import(ctx, doc, ImportOptions{})
	asValidation(t, err)
	if ap == nil || ap.Valid {
		t.Fatal("Import invalid result")
	}
	if ov, _ := s.ListOverrides(ctx, ScopeGlobal, "global"); len(ov) != 0 {
		t.Fatalf("invalid import wrote global overrides: %v", ov)
	}
	if ov, _ := s.ListOverrides(ctx, ScopeMailbox, "mb1"); len(ov) != 0 {
		t.Fatalf("invalid import wrote mailbox overrides: %v", ov)
	}
	// Unsupported versions and missing documents are rejected.
	badVer := &ExportDoc{Version: 2}
	prev, err = s.PreviewImport(ctx, badVer, ImportOptions{})
	if err != nil || prev.Valid || len(prev.Errors) != 1 || prev.Errors[0].Field != "version" {
		t.Fatalf("bad version preview = %+v, %v", prev, err)
	}
	prev, err = s.PreviewImport(ctx, nil, ImportOptions{})
	if err != nil || prev.Valid || len(prev.Errors) != 1 {
		t.Fatalf("nil doc preview = %+v, %v", prev, err)
	}
	// Importing exported data round-trips into a fresh store.
	docOK := &ExportDoc{
		Version: 1,
		Global: map[string]json.RawMessage{
			KeyLanguage: rawValue(t, "en"),
			KeyTheme:    rawValue(t, "dark"),
			KeySignature: rawValue(t, map[string]any{
				"html": "<p>Bye</p>", "text": "Bye", "inlineUploadIds": []string{"up_1"},
			}),
		},
		Mailboxes: []MailboxExport{{ID: "mb1", Name: "Personal", Email: "p@example.com", Values: map[string]json.RawMessage{KeySyncInterval: rawValue(t, 7)}}},
	}
	if _, err := s.Import(ctx, docOK, ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	exported, err := s.Export(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if string(exported.Global[KeyLanguage]) != `"en"` || string(exported.Global[KeyTheme]) != `"dark"` ||
		len(exported.Mailboxes) != 1 || string(exported.Mailboxes[0].Values[KeySyncInterval]) != "7" {
		t.Fatalf("round-trip export = %+v", exported)
	}
}

func TestRuleImportUpdatesExistingAndReorders(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	mustMB(t, st, "mb1", "Personal", "p@example.com", 1)
	mustDest(t, st, "d1")
	s := New(st)
	now := nowForTest()
	_ = st.rules.CreateRule(ctx, &domain.Rule{ID: "keep", Position: 0, Enabled: true, Action: "mute", CreatedAt: now, UpdatedAt: now})
	_ = st.rules.CreateRule(ctx, &domain.Rule{ID: "r1", Position: 1, Enabled: true, Action: "mute", CreatedAt: now, UpdatedAt: now})
	doc := &ExportDoc{
		Version: 1,
		Global:  map[string]json.RawMessage{},
		Rules: []domain.Rule{
			{ID: "r1", Enabled: true, Action: "notify", Targets: domain.RuleTargetsFromIDs([]string{"d1"})},
			{ID: "", Enabled: true, Action: "mute"},
		},
	}
	prev, err := s.PreviewImport(ctx, doc, ImportOptions{})
	if err != nil || !prev.Valid {
		t.Fatalf("preview = %+v, %v", prev, err)
	}
	if _, err := s.Import(ctx, doc, ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	rules, _ := st.rules.ListRules(ctx)
	if len(rules) != 2 {
		t.Fatalf("rules = %+v", rules)
	}
	if rules[0].ID != "r1" || rules[0].Position != 0 || rules[0].Action != "notify" || !reflect.DeepEqual(domain.RuleTargetIDs(rules[0].Targets), []string{"d1"}) {
		t.Fatalf("updated rule = %+v", rules[0])
	}
	if rules[1].Position != 1 || rules[1].Action != "mute" || !strings.HasPrefix(rules[1].ID, "rule_") {
		t.Fatalf("new rule = %+v", rules[1])
	}
	if !rules[0].CreatedAt.Equal(now) {
		t.Fatalf("CreatedAt not preserved on update: %+v", rules[0].CreatedAt)
	}
}

func TestAdjustRuleExportImportAndLegacyRuleJSON(t *testing.T) {
	ctx := context.Background()
	st := newFakeStore()
	mustDest(t, st, "d1")
	s := New(st)
	now := nowForTest()
	priority := 5
	privacy := "subject"
	title := "{from}: {subject}"
	if err := st.rules.CreateRule(ctx, &domain.Rule{
		ID: "adj", Position: 0, Enabled: true, Action: "adjust",
		Targets: []domain.RuleTarget{{
			DestinationID: "d1", Priority: &priority, PrivacyMax: &privacy,
			TitleFormat: &title, DisableLink: true,
		}},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	doc, err := s.Export(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Rules) != 1 || doc.Rules[0].Action != "adjust" || len(doc.Rules[0].Targets) != 1 {
		t.Fatalf("exported rules = %+v", doc.Rules)
	}
	target := doc.Rules[0].Targets[0]
	if target.DestinationID != "d1" || target.Priority == nil || *target.Priority != 5 ||
		target.PrivacyMax == nil || *target.PrivacyMax != "subject" ||
		target.TitleFormat == nil || *target.TitleFormat != "{from}: {subject}" || !target.DisableLink {
		t.Fatalf("exported target = %+v", target)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var round ExportDoc
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatal(err)
	}
	preview, err := s.PreviewImport(ctx, &round, ImportOptions{})
	if err != nil || !preview.Valid {
		t.Fatalf("adjust rule roundtrip preview = %+v, %v", preview, err)
	}

	// Older exports used destinationIds and no targets. They import as
	// override-free targets.
	var legacy ExportDoc
	if err := json.Unmarshal([]byte(`{"version":1,"global":{},"rules":[{"id":"legacy","position":12,"enabled":true,"action":"notify","destinationIds":["d1"]}]}`), &legacy); err != nil {
		t.Fatal(err)
	}
	preview, err = s.PreviewImport(ctx, &legacy, ImportOptions{})
	if err != nil || !preview.Valid {
		t.Fatalf("legacy rule import preview = %+v, %v", preview, err)
	}
	if _, err := s.Import(ctx, &legacy, ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	rules, err := st.rules.ListRules(ctx)
	if err != nil || len(rules) != 1 {
		t.Fatalf("imported rules = %+v, %v", rules, err)
	}
	if rules[0].ID != "legacy" || len(rules[0].Targets) != 1 || rules[0].Targets[0].DestinationID != "d1" ||
		rules[0].Targets[0].Priority != nil {
		t.Fatalf("legacy rule = %+v", rules[0])
	}
}
