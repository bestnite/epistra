package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
	"mail/internal/settings"
)

// settingDefinitionView enriches registry metadata with the resolved value for
// the selected mailbox (or global view).
type settingDefinitionView struct {
	settings.Definition
	Value   json.RawMessage  `json:"value"`
	Source  string           `json:"source"`
	Global  *json.RawMessage `json:"global,omitempty"`
	Mailbox *json.RawMessage `json:"mailbox,omitempty"`
}

type settingsOverrides struct {
	Global  map[string]json.RawMessage `json:"global"`
	Mailbox map[string]json.RawMessage `json:"mailbox"`
}

type settingsResponse struct {
	MailboxID   string                  `json:"mailboxId"`
	Definitions []settingDefinitionView `json:"definitions"`
	Snapshot    *settings.Snapshot      `json:"snapshot"`
	Overrides   settingsOverrides       `json:"overrides"`
}

func buildSettingsResponse(ctx context.Context, core *app.Core, mailboxID string) (*settingsResponse, error) {
	if core == nil || core.Settings == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "settings service is unavailable")
	}
	mailboxID = strings.TrimSpace(mailboxID)
	snapshot, err := core.Settings.Snapshot(ctx, mailboxID)
	if err != nil {
		return nil, MapError(err)
	}
	defs := core.Settings.Registry()
	views := make([]settingDefinitionView, 0, len(defs))
	for _, def := range defs {
		view := settingDefinitionView{Definition: def}
		if resolved, ok := snapshot.Items[def.Key]; ok {
			view.Value = resolved.Value
			view.Source = resolved.Source
			view.Global = resolved.Global
			view.Mailbox = resolved.Mailbox
			if len(view.Value) == 0 {
				view.Value = resolved.Default
			}
		} else {
			view.Value = def.Default
			view.Source = "default"
		}
		views = append(views, view)
	}
	globalOverrides, err := core.Settings.ListOverrides(ctx, settings.ScopeGlobal, "global")
	if err != nil {
		return nil, MapError(err)
	}
	if globalOverrides == nil {
		globalOverrides = map[string]json.RawMessage{}
	}
	mailboxOverrides := map[string]json.RawMessage{}
	if mailboxID != "" {
		mailboxOverrides, err = core.Settings.ListOverrides(ctx, settings.ScopeMailbox, mailboxID)
		if err != nil {
			return nil, MapError(err)
		}
		if mailboxOverrides == nil {
			mailboxOverrides = map[string]json.RawMessage{}
		}
	}
	return &settingsResponse{
		MailboxID:   mailboxID,
		Definitions: views,
		Snapshot:    snapshot,
		Overrides: settingsOverrides{
			Global:  globalOverrides,
			Mailbox: mailboxOverrides,
		},
	}, nil
}

func (s *Server) applySettingsChanged(ctx context.Context) error {
	if s == nil || s.RT == nil {
		return APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	if err := s.RT.SettingsChanged(ctx); err != nil {
		return MapError(err)
	}
	return nil
}

type settingsGetInput struct {
	Session   string `cookie:"mail_session"`
	MailboxID string `query:"mailboxId"`
}

type settingsGetOutput struct {
	Body *settingsResponse
}

func (s *Server) handleSettingsGet(ctx context.Context, in *settingsGetInput) (*settingsGetOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	resp, err := buildSettingsResponse(ctx, core, in.MailboxID)
	if err != nil {
		return nil, err
	}
	return &settingsGetOutput{Body: resp}, nil
}

type settingsPutInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Scope     string                     `json:"scope"`
		OwnerID   string                     `json:"ownerId,omitempty"`
		MailboxID string                     `json:"mailboxId,omitempty"`
		Values    map[string]json.RawMessage `json:"values"`
	}
}

func settingsKeysTouchSecurity(keys []string) bool {
	for _, key := range keys {
		if strings.HasPrefix(strings.TrimSpace(key), "security.") {
			return true
		}
	}
	return false
}

func settingsMapTouchesSecurity(values map[string]json.RawMessage) bool {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return settingsKeysTouchSecurity(keys)
}

func (s *Server) handleSettingsPut(ctx context.Context, in *settingsPutInput) (*settingsGetOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if in.Body.Values == nil {
		in.Body.Values = map[string]json.RawMessage{}
	}
	if settingsMapTouchesSecurity(in.Body.Values) {
		if err := s.requireFreshStrict(core, sess); err != nil {
			return nil, err
		}
	}
	scope := settings.Scope(strings.TrimSpace(in.Body.Scope))
	owner := strings.TrimSpace(in.Body.OwnerID)
	mailboxFromBody := strings.TrimSpace(in.Body.MailboxID)
	var refreshMailboxID string
	switch scope {
	case settings.ScopeGlobal:
		owner = "global"
	case settings.ScopeMailbox:
		if owner == "" {
			owner = mailboxFromBody
		}
		if owner == "" {
			return nil, FieldError("ownerId", "mailbox ownerId is required")
		}
		refreshMailboxID = owner
	default:
		if owner == "" {
			owner = mailboxFromBody
		}
	}
	if err := core.Settings.Set(ctx, scope, owner, in.Body.Values); err != nil {
		return nil, MapError(err)
	}
	if err := s.applySettingsChanged(ctx); err != nil {
		return nil, err
	}
	resp, err := buildSettingsResponse(ctx, core, refreshMailboxID)
	if err != nil {
		return nil, err
	}
	return &settingsGetOutput{Body: resp}, nil
}

type settingsDeleteInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Scope   string `path:"scope"`
	OwnerID string `path:"ownerId"`
	Key     string `path:"key"`
}

func (s *Server) handleSettingsDelete(ctx context.Context, in *settingsDeleteInput) (*settingsGetOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if settingsKeysTouchSecurity([]string{in.Key}) {
		if err := s.requireFreshStrict(core, sess); err != nil {
			return nil, err
		}
	}
	scope := settings.Scope(strings.TrimSpace(in.Scope))
	owner := strings.TrimSpace(in.OwnerID)
	if err := core.Settings.Reset(ctx, scope, owner, in.Key); err != nil {
		return nil, MapError(err)
	}
	if err := s.applySettingsChanged(ctx); err != nil {
		return nil, err
	}
	refreshMailboxID := ""
	if scope == settings.ScopeMailbox {
		refreshMailboxID = owner
	}
	resp, err := buildSettingsResponse(ctx, core, refreshMailboxID)
	if err != nil {
		return nil, err
	}
	return &settingsGetOutput{Body: resp}, nil
}

type settingsResetInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Scope   string   `json:"scope"`
		OwnerID string   `json:"ownerId,omitempty"`
		Keys    []string `json:"keys,omitempty"`
	}
}

func (s *Server) handleSettingsReset(ctx context.Context, in *settingsResetInput) (*settingsGetOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if len(in.Body.Keys) == 0 || settingsKeysTouchSecurity(in.Body.Keys) {
		if err := s.requireFreshStrict(core, sess); err != nil {
			return nil, err
		}
	}
	scope := settings.Scope(strings.TrimSpace(in.Body.Scope))
	owner := strings.TrimSpace(in.Body.OwnerID)
	if scope == settings.ScopeGlobal && owner == "" {
		owner = "global"
	}
	if err := core.Settings.ResetMany(ctx, scope, owner, in.Body.Keys); err != nil {
		return nil, MapError(err)
	}
	if err := s.applySettingsChanged(ctx); err != nil {
		return nil, err
	}
	refreshMailboxID := ""
	if scope == settings.ScopeMailbox {
		refreshMailboxID = owner
	}
	resp, err := buildSettingsResponse(ctx, core, refreshMailboxID)
	if err != nil {
		return nil, err
	}
	return &settingsGetOutput{Body: resp}, nil
}

type settingsExportInput struct {
	Session           string `cookie:"mail_session"`
	IncludeExceptions bool   `query:"includeExceptions"`
}

type settingsExportOutput struct {
	ContentDisposition string `header:"Content-Disposition"`
	Body               *settings.ExportDoc
}

func (s *Server) handleSettingsExport(ctx context.Context, in *settingsExportInput) (*settingsExportOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	doc, err := core.Settings.Export(ctx, in.IncludeExceptions)
	if err != nil {
		return nil, MapError(err)
	}
	out := &settingsExportOutput{Body: doc}
	out.ContentDisposition = `attachment; filename="mail-settings.json"`
	return out, nil
}

type settingsImportInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Document *settings.ExportDoc    `json:"document"`
		Options  settings.ImportOptions `json:"options,omitempty"`
	}
}

type settingsImportPreviewOutput struct {
	Body *settings.ImportPreview
}

func (s *Server) handleSettingsImportPreview(ctx context.Context, in *settingsImportInput) (*settingsImportPreviewOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	preview, err := core.Settings.PreviewImport(ctx, in.Body.Document, in.Body.Options)
	if err != nil {
		return nil, MapError(err)
	}
	return &settingsImportPreviewOutput{Body: preview}, nil
}

type settingsImportApplyOutput struct {
	Body struct {
		Applied bool                    `json:"applied"`
		Preview *settings.ImportPreview `json:"preview"`
	}
}

func (s *Server) handleSettingsImportApply(ctx context.Context, in *settingsImportInput) (*settingsImportApplyOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	pv, err := core.Settings.PreviewImport(ctx, in.Body.Document, in.Body.Options)
	if err != nil {
		return nil, MapError(err)
	}
	if !pv.Valid {
		return nil, MapError(&domain.ValidationError{Fields: append([]domain.FieldError(nil), pv.Errors...)})
	}
	if err := s.requireFreshStrict(core, sess); err != nil {
		return nil, err
	}
	preview, err := core.Settings.Import(ctx, in.Body.Document, in.Body.Options)
	if err != nil {
		return nil, MapError(err)
	}
	if err := s.applySettingsChanged(ctx); err != nil {
		return nil, err
	}
	out := &settingsImportApplyOutput{}
	out.Body.Applied = true
	out.Body.Preview = preview
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "settings-get",
			Method:      http.MethodGet,
			Path:        "/api/settings",
			Summary:     "Get typed settings definitions, resolved snapshot and overrides",
			Tags:        []string{"settings"},
			Errors:      []int{401, 422, 503},
		}, s.handleSettingsGet)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "settings-put",
			Method:      http.MethodPut,
			Path:        "/api/settings",
			Summary:     "Validate and save settings as one unit",
			Tags:        []string{"settings"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handleSettingsPut)

		huma.Register(api, huma.Operation{
			OperationID: "settings-delete-override",
			Method:      http.MethodDelete,
			Path:        "/api/settings/{scope}/{ownerId}/{key}",
			Summary:     "Remove one override so the setting inherits again",
			Tags:        []string{"settings"},
			Errors:      []int{401, 403, 422, 503},
		}, s.handleSettingsDelete)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "settings-reset",
			Method:      http.MethodPost,
			Path:        "/api/settings/reset",
			Summary:     "Reset selected or all overrides for a scope owner",
			Tags:        []string{"settings"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handleSettingsReset)

		huma.Register(api, huma.Operation{
			OperationID: "settings-export",
			Method:      http.MethodGet,
			Path:        "/api/settings/export",
			Summary:     "Export non-secret preferences and rules",
			Tags:        []string{"settings"},
			Errors:      []int{401, 503},
		}, s.handleSettingsExport)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "settings-import-preview",
			Method:      http.MethodPost,
			Path:        "/api/settings/import/preview",
			Summary:     "Preview a settings import without writing",
			Tags:        []string{"settings"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handleSettingsImportPreview)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "settings-import",
			Method:      http.MethodPost,
			Path:        "/api/settings/import",
			Summary:     "Apply a validated settings import",
			Tags:        []string{"settings"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handleSettingsImportApply)
	})
}
