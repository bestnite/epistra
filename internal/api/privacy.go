package api

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
	"mail/internal/settings"
)

type privacyExceptionView struct {
	Scope          string `json:"scope"`
	MailboxID      string `json:"mailboxId,omitempty"`
	Type           string `json:"type"`
	Value          string `json:"value"`
	Decision       string `json:"decision"`
	EffectiveScope string `json:"effectiveScope"`
}

type privacyExceptionsResponse struct {
	Exceptions []privacyExceptionView `json:"exceptions"`
	Global     []privacyExceptionView `json:"global"`
	Mailbox    []privacyExceptionView `json:"mailbox"`
	Effective  []privacyExceptionView `json:"effective"`
}

func privacyExceptionKey(typ, value string) string {
	return typ + "\x00" + value
}

func privacyView(ex domain.PrivacyException, scope, mailboxID, effectiveScope string) privacyExceptionView {
	return privacyExceptionView{
		Scope:          scope,
		MailboxID:      mailboxID,
		Type:           ex.Type,
		Value:          ex.Value,
		Decision:       ex.Decision,
		EffectiveScope: effectiveScope,
	}
}

func buildPrivacyResponse(ctx context.Context, core *app.Core, mailboxID string) (*privacyExceptionsResponse, error) {
	if core == nil || core.Settings == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "settings service is unavailable")
	}
	mailboxID = strings.TrimSpace(mailboxID)
	doc, err := core.Settings.Exceptions(ctx, mailboxID)
	if err != nil {
		return nil, normalizePrivacyError(err)
	}
	resp := &privacyExceptionsResponse{
		Exceptions: []privacyExceptionView{},
		Global:     []privacyExceptionView{},
		Mailbox:    []privacyExceptionView{},
		Effective:  []privacyExceptionView{},
	}

	if mailboxID != "" {
		mailboxRules := doc.ByMailbox[mailboxID]
		mbByKey := make(map[string]domain.PrivacyException, len(mailboxRules))
		for _, ex := range mailboxRules {
			mbByKey[privacyExceptionKey(ex.Type, ex.Value)] = ex
		}
		globalKeys := make(map[string]bool, len(doc.Global))
		for _, ex := range doc.Global {
			key := privacyExceptionKey(ex.Type, ex.Value)
			globalKeys[key] = true
			effectiveScope := "global"
			if _, overridden := mbByKey[key]; overridden {
				effectiveScope = "mailbox"
			}
			resp.Global = append(resp.Global, privacyView(ex, "global", "", effectiveScope))
		}
		for _, ex := range mailboxRules {
			v := privacyView(ex, "mailbox", mailboxID, "mailbox")
			resp.Mailbox = append(resp.Mailbox, v)
			resp.Exceptions = append(resp.Exceptions, v)
		}
		resp.Exceptions = append(resp.Exceptions, resp.Global...)
		// Effective list: mailbox decisions replace the global rule with the
		// same (type, value) key; mailbox-only rules are appended.
		for _, ex := range doc.Global {
			key := privacyExceptionKey(ex.Type, ex.Value)
			if mb, ok := mbByKey[key]; ok {
				resp.Effective = append(resp.Effective, privacyView(mb, "mailbox", mailboxID, "mailbox"))
			} else {
				resp.Effective = append(resp.Effective, privacyView(ex, "global", "", "global"))
			}
		}
		for _, ex := range mailboxRules {
			if globalKeys[privacyExceptionKey(ex.Type, ex.Value)] {
				continue
			}
			resp.Effective = append(resp.Effective, privacyView(ex, "mailbox", mailboxID, "mailbox"))
		}
		return resp, nil
	}

	for _, ex := range doc.Global {
		v := privacyView(ex, "global", "", "global")
		resp.Global = append(resp.Global, v)
		resp.Effective = append(resp.Effective, v)
	}
	ids := make([]string, 0, len(doc.ByMailbox))
	for id, list := range doc.ByMailbox {
		if len(list) > 0 {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		for _, ex := range doc.ByMailbox[id] {
			v := privacyView(ex, "mailbox", id, "mailbox")
			resp.Mailbox = append(resp.Mailbox, v)
		}
	}
	resp.Exceptions = append(resp.Exceptions, resp.Global...)
	resp.Exceptions = append(resp.Exceptions, resp.Mailbox...)
	return resp, nil
}

func privacyScopeOwner(scope, mailboxID string) (settings.Scope, string, error) {
	sp := settings.Scope(strings.ToLower(strings.TrimSpace(scope)))
	switch sp {
	case settings.ScopeGlobal:
		return sp, "global", nil
	case settings.ScopeMailbox:
		owner := strings.TrimSpace(mailboxID)
		if owner == "" {
			return "", "", FieldError("mailboxId", "mailboxId is required for mailbox scope")
		}
		return sp, owner, nil
	default:
		return "", "", FieldError("scope", `scope must be "global" or "mailbox"`)
	}
}

func normalizePrivacyError(err error) error {
	if err == nil {
		return nil
	}
	var ve *domain.ValidationError
	if errors.As(err, &ve) {
		fields := make([]domain.FieldError, len(ve.Fields))
		for i, f := range ve.Fields {
			field := f.Field
			switch field {
			case "confirmBroad":
				field = "confirmBroadDomain"
			case "ownerId":
				field = "mailboxId"
			}
			fields[i] = domain.FieldError{Field: field, Message: f.Message}
		}
		return ValidationError(fields)
	}
	return MapError(err)
}

func validPrivacyType(typ string) bool {
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case settings.ExceptionSender, settings.ExceptionSenderDomain, settings.ExceptionResourceOrigin:
		return true
	}
	return false
}

type privacyGetInput struct {
	Session   string `cookie:"mail_session"`
	MailboxID string `query:"mailboxId"`
}

type privacyOutput struct {
	Body *privacyExceptionsResponse
}

func (s *Server) handlePrivacyGet(ctx context.Context, in *privacyGetInput) (*privacyOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	resp, err := buildPrivacyResponse(ctx, core, in.MailboxID)
	if err != nil {
		return nil, err
	}
	return &privacyOutput{Body: resp}, nil
}

type privacyPutInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Scope              string `json:"scope"`
		MailboxID          string `json:"mailboxId,omitempty"`
		Type               string `json:"type"`
		Value              string `json:"value"`
		Decision           string `json:"decision"`
		ConfirmBroadDomain bool   `json:"confirmBroadDomain,omitempty"`
	}
}

func (s *Server) handlePrivacyPut(ctx context.Context, in *privacyPutInput) (*privacyOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	scope, owner, err := privacyScopeOwner(in.Body.Scope, in.Body.MailboxID)
	if err != nil {
		return nil, err
	}
	ex := domain.PrivacyException{
		Type:     in.Body.Type,
		Value:    in.Body.Value,
		Decision: in.Body.Decision,
	}
	if err := core.Settings.PutException(ctx, scope, owner, ex, in.Body.ConfirmBroadDomain); err != nil {
		return nil, normalizePrivacyError(err)
	}
	if err := s.applySettingsChanged(ctx); err != nil {
		return nil, err
	}
	refreshMailboxID := ""
	if scope == settings.ScopeMailbox {
		refreshMailboxID = owner
	}
	resp, err := buildPrivacyResponse(ctx, core, refreshMailboxID)
	if err != nil {
		return nil, err
	}
	return &privacyOutput{Body: resp}, nil
}

type privacyDeleteInput struct {
	Session   string `cookie:"mail_session"`
	CSRF      string `header:"X-CSRF-Token"`
	Scope     string `query:"scope"`
	MailboxID string `query:"mailboxId"`
	Type      string `query:"type"`
	Value     string `query:"value"`
}

func (s *Server) handlePrivacyDelete(ctx context.Context, in *privacyDeleteInput) (*privacyOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	scope, owner, err := privacyScopeOwner(in.Scope, in.MailboxID)
	if err != nil {
		return nil, err
	}
	if err := core.Settings.DeleteException(ctx, scope, owner, in.Type, in.Value); err != nil {
		return nil, normalizePrivacyError(err)
	}
	if err := s.applySettingsChanged(ctx); err != nil {
		return nil, err
	}
	refreshMailboxID := ""
	if scope == settings.ScopeMailbox {
		refreshMailboxID = owner
	}
	resp, err := buildPrivacyResponse(ctx, core, refreshMailboxID)
	if err != nil {
		return nil, err
	}
	return &privacyOutput{Body: resp}, nil
}

type privacyClearInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Scope     string `json:"scope"`
		MailboxID string `json:"mailboxId,omitempty"`
		Type      string `json:"type,omitempty"`
	}
}

func (s *Server) handlePrivacyClear(ctx context.Context, in *privacyClearInput) (*privacyOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	scope, owner, err := privacyScopeOwner(in.Body.Scope, in.Body.MailboxID)
	if err != nil {
		return nil, err
	}
	typ := strings.ToLower(strings.TrimSpace(in.Body.Type))
	if typ == "" {
		if err := core.Settings.ClearExceptions(ctx, scope, owner); err != nil {
			return nil, normalizePrivacyError(err)
		}
	} else {
		if !validPrivacyType(typ) {
			return nil, FieldError("type", "exception type must be sender, sender_domain or resource_origin")
		}
		var list []domain.PrivacyException
		if scope == settings.ScopeGlobal {
			doc, err := core.Settings.Exceptions(ctx, "")
			if err != nil {
				return nil, normalizePrivacyError(err)
			}
			list = doc.Global
		} else {
			doc, err := core.Settings.Exceptions(ctx, owner)
			if err != nil {
				return nil, normalizePrivacyError(err)
			}
			list = doc.ByMailbox[owner]
		}
		// Collect first, then mutate, so iterating the read snapshot never races
		// with the writes performed by DeleteException.
		var matching []domain.PrivacyException
		for _, ex := range list {
			if strings.EqualFold(ex.Type, typ) {
				matching = append(matching, ex)
			}
		}
		for _, ex := range matching {
			if err := core.Settings.DeleteException(ctx, scope, owner, ex.Type, ex.Value); err != nil {
				return nil, normalizePrivacyError(err)
			}
		}
	}
	if err := s.applySettingsChanged(ctx); err != nil {
		return nil, err
	}
	refreshMailboxID := ""
	if scope == settings.ScopeMailbox {
		refreshMailboxID = owner
	}
	resp, err := buildPrivacyResponse(ctx, core, refreshMailboxID)
	if err != nil {
		return nil, err
	}
	return &privacyOutput{Body: resp}, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "privacy-exceptions-get",
			Method:      http.MethodGet,
			Path:        "/api/privacy/exceptions",
			Summary:     "List remote-content privacy exceptions",
			Tags:        []string{"privacy"},
			Errors:      []int{401, 422, 503},
		}, s.handlePrivacyGet)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "privacy-exceptions-put",
			Method:      http.MethodPut,
			Path:        "/api/privacy/exceptions",
			Summary:     "Create or replace one privacy exception",
			Tags:        []string{"privacy"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handlePrivacyPut)

		huma.Register(api, huma.Operation{
			OperationID: "privacy-exceptions-delete",
			Method:      http.MethodDelete,
			Path:        "/api/privacy/exceptions",
			Summary:     "Delete one privacy exception",
			Tags:        []string{"privacy"},
			Errors:      []int{400, 401, 403, 422, 503},
		}, s.handlePrivacyDelete)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "privacy-exceptions-clear",
			Method:      http.MethodPost,
			Path:        "/api/privacy/exceptions/clear",
			Summary:     "Clear privacy exceptions by scope and optional type",
			Tags:        []string{"privacy"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handlePrivacyClear)
	})
}
