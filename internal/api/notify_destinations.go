package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
	"mail/internal/notifications"
	"mail/internal/settings"
)

const (
	notifyDestinationNameMaxRunes = 128
	notifySecretMaxBytes          = 4096
	notifyHeaderNameMaxBytes      = 128
)

// notifyDestinationInput is the write-only destination payload. Pointer fields
// distinguish omitted values from explicit false/zero/empty values on updates.
// Every active-secret field is write-only and is never returned.
type notifyDestinationInput struct {
	Name            *string `json:"name,omitempty"`
	Kind            *string `json:"kind,omitempty"`
	Enabled         *bool   `json:"enabled,omitempty"`
	PrivacyMax      *string `json:"privacyMax,omitempty"`
	Endpoint        *string `json:"endpoint,omitempty"`
	Topic           *string `json:"topic,omitempty"`
	Priority        *int    `json:"priority,omitempty"`
	TitleFormat     *string `json:"titleFormat,omitempty"`
	ClickLink       *bool   `json:"clickLink,omitempty"`
	ChatID          *string `json:"chatId,omitempty"`
	MessageThreadID *int64  `json:"messageThreadId,omitempty"`
	Format          *string `json:"format,omitempty"`
	Silent          *bool   `json:"silent,omitempty"`
	Token           *string `json:"token,omitempty"`
	Secret          *string `json:"secret,omitempty"`
	Header          *string `json:"header,omitempty"`
	ClearSecret     *bool   `json:"clearSecret,omitempty"`
}

// notifyDestinationView is the public destination shape. It never contains
// ciphertext, tokens, bearer secrets or header names, only configured status.
type notifyDestinationView struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Kind            string    `json:"kind"`
	Enabled         bool      `json:"enabled"`
	PrivacyMax      string    `json:"privacyMax"`
	EndpointHost    string    `json:"endpointHost,omitempty"`
	Topic           string    `json:"topic,omitempty"`
	ClientID        string    `json:"clientId,omitempty"`
	Priority        int       `json:"priority,omitempty"`
	TitleFormat     string    `json:"titleFormat,omitempty"`
	ClickLink       bool      `json:"clickLink,omitempty"`
	ChatID          string    `json:"chatId,omitempty"`
	MessageThreadID int64     `json:"messageThreadId,omitempty"`
	Format          string    `json:"format,omitempty"`
	Silent          bool      `json:"silent,omitempty"`
	HasToken        bool      `json:"hasToken"`
	HasSecret       bool      `json:"hasSecret"`
	Notices         []string  `json:"notices,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

func notifyDestinationViewFrom(d *domain.Destination) notifyDestinationView {
	if d == nil {
		return notifyDestinationView{}
	}
	has := strings.TrimSpace(d.SecretCiphertext) != "" && strings.TrimSpace(d.Kind) != notifications.KindWebPush
	v := notifyDestinationView{
		ID:              d.ID,
		Name:            d.Name,
		Kind:            d.Kind,
		Enabled:         d.Enabled,
		PrivacyMax:      d.PrivacyMax,
		EndpointHost:    notifyEndpointHost(d.Endpoint),
		Topic:           d.Topic,
		ClientID:        d.ClientID,
		Priority:        d.Priority,
		TitleFormat:     d.TitleFormat,
		ClickLink:       d.ClickLink,
		ChatID:          d.ChatID,
		MessageThreadID: d.MessageThreadID,
		Format:          d.Format,
		Silent:          d.Silent,
		HasToken:        has,
		HasSecret:       has,
		Notices:         notifications.DestinationNotices(d.Kind),
		CreatedAt:       d.CreatedAt.UTC(),
		UpdatedAt:       d.UpdatedAt.UTC(),
	}
	if strings.TrimSpace(v.PrivacyMax) == "" {
		v.PrivacyMax = notifications.PrivacyGeneric
	}
	if strings.TrimSpace(d.Kind) == notifications.KindTelegram && strings.TrimSpace(v.Format) == "" {
		v.Format = notifications.FormatHTML
	}
	return v
}

func notifyEndpointHost(endpoint string) string {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u == nil {
		return ""
	}
	return u.Host
}

type notifyDestinationListOutput struct {
	Body struct {
		Destinations []notifyDestinationView `json:"destinations"`
	}
}

type notifyDestinationOutput struct {
	Body notifyDestinationView
}

type notifyDestinationListInput struct {
	Session string `cookie:"mail_session"`
}

type notifyDestinationCreateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    notifyDestinationInput
}

type notifyDestinationUpdateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    notifyDestinationInput
}

type notifyDestinationSecretBody struct {
	Token  *string `json:"token,omitempty"`
	Secret *string `json:"secret,omitempty"`
	Header *string `json:"header,omitempty"`
	Clear  *bool   `json:"clear,omitempty"`
}

type notifyDestinationSecretInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    notifyDestinationSecretBody
}

type notifyDestinationIDInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
}

type notifyDestinationDeleteOutput struct {
	Body struct {
		OK           bool  `json:"ok"`
		CanceledJobs int64 `json:"canceledJobs"`
	}
}

type notifyDestinationTestOutput struct {
	Body struct {
		OK     bool   `json:"ok"`
		Status int    `json:"status,omitempty"`
		Error  string `json:"error,omitempty"`
	}
}

func notifyDedupeFields(fields []domain.FieldError) []domain.FieldError {
	if len(fields) == 0 {
		return nil
	}
	out := make([]domain.FieldError, 0, len(fields))
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		field := strings.TrimSpace(f.Field)
		msg := strings.TrimSpace(f.Message)
		if field == "" && msg == "" {
			continue
		}
		if seen[field] {
			continue
		}
		seen[field] = true
		out = append(out, domain.FieldError{Field: field, Message: msg})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func notifyStringValue(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func notifyHasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// notifyHasUnsafeText rejects controls, format characters and Unicode line or
// paragraph separators so stored labels remain single-line plain text.
func notifyHasUnsafeText(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}

func validateNotifyDestinationName(raw string) (string, string) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", "name is required"
	}
	if !utf8.ValidString(name) || notifyHasUnsafeText(name) {
		return "", "name must not contain control characters"
	}
	if utf8.RuneCountInString(name) > notifyDestinationNameMaxRunes {
		return "", "name must be at most 128 characters"
	}
	return name, ""
}

func normalizeNotifyDestinationKind(raw string) (string, string) {
	kind := strings.ToLower(strings.TrimSpace(raw))
	switch kind {
	case notifications.KindNtfy, notifications.KindWebhook, notifications.KindTelegram:
		return kind, ""
	}
	return "", "kind must be ntfy, telegram or webhook"
}

func normalizeNotifyPrivacyMax(raw string) (string, string) {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "", notifications.PrivacyGeneric:
		return notifications.PrivacyGeneric, ""
	case notifications.PrivacyMailbox, notifications.PrivacySender, notifications.PrivacySubject, notifications.PrivacyFull:
		return value, ""
	}
	return "", "privacyMax must be generic, mailbox, sender, subject or full"
}

// notifyValidHeaderName mirrors the notification engine's header validation so
// an invalid or reserved header is rejected at save time rather than failing
// delivery later.
func notifyValidHeaderName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > notifyHeaderNameMaxBytes {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '!' || c == '#' || c == '$' || c == '%' || c == '&' || c == '\'' || c == '*' ||
			c == '+' || c == '-' || c == '.' || c == '^' || c == '_' || c == '`' || c == '|' || c == '~'
		if !ok {
			return false
		}
	}
	switch strings.ToLower(name) {
	case "host", "content-length", "content-type", "transfer-encoding", "connection",
		"x-event-id", "title", "priority", "click", "authorization":
		return false
	}
	return true
}

type notifySecretPick struct {
	value     string
	field     string
	present   bool
	header    string
	hasHeader bool
	clear     bool
}

// notifyPickSecretParts normalizes the write-only secret payload for one
// destination kind. ntfy and Telegram use token, webhook keeps preferring
// secret; header is only accepted for webhook destinations.
func notifyPickSecretParts(token, secret, header *string, clear *bool, kind, clearField string) (notifySecretPick, []domain.FieldError) {
	var fields []domain.FieldError
	add := func(field, msg string) {
		fields = append(fields, domain.FieldError{Field: field, Message: msg})
	}
	tokenRaw := notifyStringValue(token)
	secretRaw := notifyStringValue(secret)
	if tokenRaw != "" && secretRaw != "" {
		add("secret", "provide only one of token or secret")
	}
	var value, field string
	switch kind {
	case notifications.KindNtfy, notifications.KindTelegram:
		if tokenRaw != "" {
			value, field = tokenRaw, "token"
		} else if secretRaw != "" {
			value, field = secretRaw, "secret"
		}
	default:
		if secretRaw != "" {
			value, field = secretRaw, "secret"
		} else if tokenRaw != "" {
			value, field = tokenRaw, "token"
		}
	}
	if kind == notifications.KindTelegram && value != "" && tokenRaw == "" && secretRaw != "" {
		add("token", "use token for a Telegram bot token")
		value, field = "", ""
	}
	if field != "" {
		switch {
		case len(value) > notifySecretMaxBytes:
			add(field, "secret value must be at most 4096 bytes")
			value = ""
		case notifyHasControl(value) || !utf8.ValidString(value):
			add(field, "secret value must not contain control characters")
			value = ""
		case kind == notifications.KindTelegram && !notifications.ValidTelegramToken(value):
			add("token", "token must be a Telegram bot token")
			value = ""
		}
	}
	headerRaw := notifyStringValue(header)
	headerValue := ""
	if headerRaw != "" {
		if kind != notifications.KindWebhook {
			add("header", "header is only supported for webhook destinations")
		} else if !notifyValidHeaderName(headerRaw) {
			add("header", "header must be a valid non-reserved HTTP header name")
		} else {
			headerValue = headerRaw
		}
	}
	isClear := clear != nil && *clear
	if isClear && (tokenRaw != "" || secretRaw != "" || headerRaw != "") {
		add(clearField, "cannot clear and replace a secret at the same time")
	}
	return notifySecretPick{
		value:     value,
		field:     field,
		present:   field != "" && value != "",
		header:    headerValue,
		hasHeader: headerRaw != "",
		clear:     isClear,
	}, fields
}

func notifyPickDestinationSecret(in *notifyDestinationInput, kind string) (notifySecretPick, []domain.FieldError) {
	if in == nil {
		return notifySecretPick{}, nil
	}
	return notifyPickSecretParts(in.Token, in.Secret, in.Header, in.ClearSecret, kind, "clearSecret")
}

func notifyDestinationHasSecretInput(in *notifyDestinationInput) bool {
	if in == nil {
		return false
	}
	return notifyStringValue(in.Token) != "" || notifyStringValue(in.Secret) != "" ||
		notifyStringValue(in.Header) != "" || (in.ClearSecret != nil && *in.ClearSecret)
}

func notifyDestinationUpdateNeedsFresh(in *notifyDestinationInput, existing *domain.Destination) bool {
	if in == nil {
		return false
	}
	if notifyDestinationHasSecretInput(in) {
		return true
	}
	if existing == nil {
		return false
	}
	if in.Kind != nil && strings.ToLower(strings.TrimSpace(*in.Kind)) != strings.ToLower(strings.TrimSpace(existing.Kind)) {
		return true
	}
	if in.Endpoint != nil && strings.TrimSpace(*in.Endpoint) != strings.TrimSpace(existing.Endpoint) {
		return true
	}
	if in.Topic != nil && strings.TrimSpace(*in.Topic) != strings.TrimSpace(existing.Topic) {
		return true
	}
	if in.ChatID != nil && strings.TrimSpace(*in.ChatID) != strings.TrimSpace(existing.ChatID) {
		return true
	}
	if in.MessageThreadID != nil && *in.MessageThreadID != existing.MessageThreadID {
		return true
	}
	return false
}

func notifySealDestinationSecret(core *app.Core, dest *domain.Destination, sec domain.DestinationSecret) error {
	if core == nil || core.Cipher == nil || dest == nil {
		return errors.New("secret storage unavailable")
	}
	raw, err := json.Marshal(sec)
	if err != nil {
		return err
	}
	sealed, err := core.Cipher.Seal(raw, notifications.SecretAAD(dest.ID))
	if err != nil {
		return err
	}
	dest.SecretCiphertext = sealed
	return nil
}

func notifyOpenDestinationSecret(core *app.Core, dest *domain.Destination) (domain.DestinationSecret, error) {
	var sec domain.DestinationSecret
	if core == nil || core.Cipher == nil || dest == nil || dest.SecretCiphertext == "" {
		return sec, errors.New("secret unavailable")
	}
	plain, err := core.Cipher.Open(dest.SecretCiphertext, notifications.SecretAAD(dest.ID))
	if err != nil {
		return sec, err
	}
	if err := json.Unmarshal(plain, &sec); err != nil {
		return sec, err
	}
	return sec, nil
}

// notifySanitizeErrorCode restricts stored or reported delivery error text to
// known sanitized categories. Unknown values become a generic category rather
// than echoing arbitrary text, endpoints or credentials.
func notifySanitizeErrorCode(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "http_status_") {
		code := strings.TrimPrefix(s, "http_status_")
		if len(code) == 3 {
			allDigits := true
			for i := 0; i < len(code); i++ {
				if code[i] < '0' || code[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return s
			}
		}
	}
	switch s {
	case "timeout", "network_error", "client_unavailable", "request_build_failed",
		"canceled", "interrupted", "secret_unavailable", "secret_invalid", "link_unavailable",
		"destination_removed", "destination_disabled", "destination_changed", "destination_invalid",
		"notifications_disabled", "mailbox_removed", "canceled_by_owner", "delivery_failed",
		"vapid_unavailable", "subscription_invalid", "payload_invalid":
		return s
	}
	return "delivery_failed"
}

func (s *Server) handleNotifyDestinationsList(ctx context.Context, in *notifyDestinationListInput) (*notifyDestinationListOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	destinations, err := core.Store.Destinations().ListDestinations(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	out := &notifyDestinationListOutput{}
	out.Body.Destinations = make([]notifyDestinationView, 0, len(destinations))
	for i := range destinations {
		out.Body.Destinations = append(out.Body.Destinations, notifyDestinationViewFrom(&destinations[i]))
	}
	return out, nil
}

func (s *Server) handleNotifyDestinationCreate(ctx context.Context, in *notifyDestinationCreateInput) (*notifyDestinationOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if core.Notify == nil || core.Store == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "notifications are unavailable")
	}
	if notifyDestinationHasSecretInput(&in.Body) {
		if err := s.requireFresh(ctx, core, sess); err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC()
	dest := &domain.Destination{
		ID:         domain.NewID("dst"),
		PrivacyMax: notifications.PrivacyFull,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	var fields []domain.FieldError
	add := func(field, msg string) {
		fields = append(fields, domain.FieldError{Field: field, Message: msg})
	}

	name, msg := validateNotifyDestinationName(notifyStringValue(in.Body.Name))
	if msg != "" {
		add("name", msg)
	} else {
		dest.Name = name
	}
	kind, msg := normalizeNotifyDestinationKind(notifyStringValue(in.Body.Kind))
	if msg != "" {
		add("kind", msg)
	} else {
		dest.Kind = kind
	}
	if in.Body.Enabled != nil {
		dest.Enabled = *in.Body.Enabled
	}
	if in.Body.PrivacyMax != nil {
		privacy, msg := normalizeNotifyPrivacyMax(*in.Body.PrivacyMax)
		if msg != "" {
			add("privacyMax", msg)
		} else {
			dest.PrivacyMax = privacy
		}
	}
	if in.Body.Endpoint != nil {
		dest.Endpoint = strings.TrimSpace(*in.Body.Endpoint)
	}
	if in.Body.Topic != nil {
		dest.Topic = strings.TrimSpace(*in.Body.Topic)
	}
	if in.Body.Priority != nil {
		dest.Priority = *in.Body.Priority
	} else if dest.Kind == notifications.KindNtfy {
		dest.Priority = 3
	}
	if in.Body.TitleFormat != nil {
		dest.TitleFormat = *in.Body.TitleFormat
	}
	if in.Body.ClickLink != nil {
		dest.ClickLink = *in.Body.ClickLink
	}
	if in.Body.ChatID != nil {
		dest.ChatID = strings.TrimSpace(*in.Body.ChatID)
	}
	if in.Body.MessageThreadID != nil {
		dest.MessageThreadID = *in.Body.MessageThreadID
	}
	if in.Body.Format != nil {
		dest.Format = strings.ToLower(strings.TrimSpace(*in.Body.Format))
	}
	if in.Body.Silent != nil {
		dest.Silent = *in.Body.Silent
	}
	if dest.Kind == notifications.KindTelegram {
		dest.Endpoint = ""
		dest.Topic = ""
		dest.Priority = 0
		if dest.Format == "" {
			dest.Format = notifications.FormatHTML
		}
		if in.Body.Silent == nil {
			dest.Silent = true
		}
		if in.Body.ClickLink == nil {
			dest.ClickLink = true
		}
	}

	if dest.Kind != "" {
		if err := core.Notify.ValidateDestination(ctx, dest); err != nil {
			var ve *domain.ValidationError
			if errors.As(err, &ve) {
				fields = append(fields, ve.Fields...)
			} else {
				return nil, MapError(err)
			}
		}
	}
	sec, secFields := notifyPickDestinationSecret(&in.Body, dest.Kind)
	fields = append(fields, secFields...)
	if len(secFields) == 0 && sec.hasHeader && !sec.present && !sec.clear {
		add("header", "header requires a token or secret")
	}
	if dest.Kind == notifications.KindTelegram && len(secFields) == 0 {
		switch {
		case sec.clear:
			add("token", "bot token cannot be cleared for a Telegram destination")
		case !sec.present:
			add("token", "bot token is required")
		}
	}
	if len(fields) > 0 {
		return nil, ValidationError(notifyDedupeFields(fields))
	}

	if sec.present {
		if err := notifySealDestinationSecret(core, dest, domain.DestinationSecret{Token: sec.value, Header: sec.header}); err != nil {
			return nil, APIError(http.StatusInternalServerError, "internal_error", "secret could not be stored")
		}
	}
	dest.Fingerprint = notifications.Fingerprint(dest)
	if err := core.Store.Destinations().CreateDestination(ctx, dest); err != nil {
		return nil, MapError(err)
	}
	if core.Notify != nil {
		core.Notify.WakeTelegramActions()
	}
	return &notifyDestinationOutput{Body: notifyDestinationViewFrom(dest)}, nil
}

func (s *Server) handleNotifyDestinationUpdate(ctx context.Context, in *notifyDestinationUpdateInput) (*notifyDestinationOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if core.Notify == nil || core.Store == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "notifications are unavailable")
	}
	existing, err := core.Store.Destinations().GetDestination(ctx, in.ID)
	if err != nil {
		return nil, MapError(err)
	}
	if notifyDestinationUpdateNeedsFresh(&in.Body, existing) {
		if err := s.requireFresh(ctx, core, sess); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(existing.Kind) == notifications.KindWebPush {
		return s.updateNotifyWebPushDestination(ctx, core, existing, &in.Body)
	}

	dest := *existing
	var fields []domain.FieldError
	add := func(field, msg string) {
		fields = append(fields, domain.FieldError{Field: field, Message: msg})
	}
	if in.Body.Name != nil {
		name, msg := validateNotifyDestinationName(*in.Body.Name)
		if msg != "" {
			add("name", msg)
		} else {
			dest.Name = name
		}
	}
	if in.Body.Kind != nil {
		kind, msg := normalizeNotifyDestinationKind(*in.Body.Kind)
		if msg != "" {
			add("kind", msg)
		} else {
			dest.Kind = kind
		}
	}
	if in.Body.Enabled != nil {
		dest.Enabled = *in.Body.Enabled
	}
	if in.Body.PrivacyMax != nil {
		privacy, msg := normalizeNotifyPrivacyMax(*in.Body.PrivacyMax)
		if msg != "" {
			add("privacyMax", msg)
		} else {
			dest.PrivacyMax = privacy
		}
	}
	if in.Body.Endpoint != nil {
		dest.Endpoint = strings.TrimSpace(*in.Body.Endpoint)
	}
	if in.Body.Topic != nil {
		dest.Topic = strings.TrimSpace(*in.Body.Topic)
	}
	if in.Body.Priority != nil {
		dest.Priority = *in.Body.Priority
	}
	if in.Body.TitleFormat != nil {
		dest.TitleFormat = *in.Body.TitleFormat
	}
	if in.Body.ClickLink != nil {
		dest.ClickLink = *in.Body.ClickLink
	}
	if in.Body.ChatID != nil {
		dest.ChatID = strings.TrimSpace(*in.Body.ChatID)
	}
	if in.Body.MessageThreadID != nil {
		dest.MessageThreadID = *in.Body.MessageThreadID
	}
	if in.Body.Format != nil {
		dest.Format = strings.ToLower(strings.TrimSpace(*in.Body.Format))
	}
	if in.Body.Silent != nil {
		dest.Silent = *in.Body.Silent
	}
	if dest.Kind == notifications.KindTelegram {
		dest.Endpoint = ""
		dest.Topic = ""
		dest.Priority = 0
		if dest.Format == "" {
			dest.Format = notifications.FormatHTML
		}
		if existing.Kind != notifications.KindTelegram {
			if in.Body.Silent == nil {
				dest.Silent = true
			}
			if in.Body.ClickLink == nil {
				dest.ClickLink = true
			}
		}
	}

	if dest.Kind != "" {
		if err := core.Notify.ValidateDestination(ctx, &dest); err != nil {
			var ve *domain.ValidationError
			if errors.As(err, &ve) {
				fields = append(fields, ve.Fields...)
			} else {
				return nil, MapError(err)
			}
		}
	}
	sec, secFields := notifyPickDestinationSecret(&in.Body, dest.Kind)
	fields = append(fields, secFields...)
	if dest.Kind == notifications.KindTelegram && len(secFields) == 0 {
		switch {
		case sec.clear:
			add("token", "bot token cannot be cleared for a Telegram destination")
		case !sec.present && (dest.SecretCiphertext == "" || existing.Kind != notifications.KindTelegram):
			add("token", "bot token is required")
		}
	}
	if len(fields) > 0 {
		return nil, ValidationError(notifyDedupeFields(fields))
	}

	switch {
	case sec.clear:
		dest.SecretCiphertext = ""
	case sec.present:
		if err := notifySealDestinationSecret(core, &dest, domain.DestinationSecret{Token: sec.value, Header: sec.header}); err != nil {
			return nil, APIError(http.StatusInternalServerError, "internal_error", "secret could not be stored")
		}
	case sec.hasHeader:
		if dest.SecretCiphertext == "" {
			return nil, ValidationError([]domain.FieldError{{Field: "header", Message: "header requires an existing token or secret"}})
		}
		existingSec, err := notifyOpenDestinationSecret(core, existing)
		if err != nil {
			return nil, APIError(http.StatusInternalServerError, "internal_error", "stored secret is unavailable")
		}
		existingSec.Header = sec.header
		if err := notifySealDestinationSecret(core, &dest, existingSec); err != nil {
			return nil, APIError(http.StatusInternalServerError, "internal_error", "secret could not be stored")
		}
	}

	now := time.Now().UTC()
	dest.UpdatedAt = now
	dest.Fingerprint = notifications.Fingerprint(&dest)
	if err := core.Store.Destinations().UpdateDestinationIfUnchanged(ctx, &dest, existing); err != nil {
		return nil, MapError(err)
	}
	if dest.Kind == notifications.KindTelegram && (notifyDestinationHasSecretInput(&in.Body) || dest.ChatID != existing.ChatID) {
		if st, ok := core.Store.(domain.TelegramInteractionStore); ok {
			_ = st.TelegramActions().DeleteTelegramActionsByDestination(ctx, dest.ID)
		}
	}
	if core.Notify != nil {
		core.Notify.WakeTelegramActions()
	}
	return &notifyDestinationOutput{Body: notifyDestinationViewFrom(&dest)}, nil
}

func (s *Server) handleNotifyDestinationSecret(ctx context.Context, in *notifyDestinationSecretInput) (*notifyDestinationOutput, error) {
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
	dest, err := core.Store.Destinations().GetDestination(ctx, in.ID)
	if err != nil {
		return nil, MapError(err)
	}
	snapshot := *dest
	if strings.TrimSpace(dest.Kind) == notifications.KindWebPush {
		return nil, ValidationError([]domain.FieldError{{Field: "secret", Message: "web push subscriptions are managed by the browser"}})
	}
	sec, fields := notifyPickSecretParts(in.Body.Token, in.Body.Secret, in.Body.Header, in.Body.Clear, dest.Kind, "clear")
	if len(fields) > 0 {
		return nil, ValidationError(notifyDedupeFields(fields))
	}
	if dest.Kind == notifications.KindTelegram && sec.clear {
		return nil, ValidationError([]domain.FieldError{{Field: "token", Message: "bot token cannot be cleared for a Telegram destination"}})
	}
	switch {
	case sec.clear:
		dest.SecretCiphertext = ""
	case sec.present:
		if err := notifySealDestinationSecret(core, dest, domain.DestinationSecret{Token: sec.value, Header: sec.header}); err != nil {
			return nil, APIError(http.StatusInternalServerError, "internal_error", "secret could not be stored")
		}
	case sec.hasHeader:
		if dest.SecretCiphertext == "" {
			return nil, ValidationError([]domain.FieldError{{Field: "header", Message: "header requires an existing token or secret"}})
		}
		existingSec, err := notifyOpenDestinationSecret(core, dest)
		if err != nil {
			return nil, APIError(http.StatusInternalServerError, "internal_error", "stored secret is unavailable")
		}
		existingSec.Header = sec.header
		if err := notifySealDestinationSecret(core, dest, existingSec); err != nil {
			return nil, APIError(http.StatusInternalServerError, "internal_error", "secret could not be stored")
		}
	default:
		field := "secret"
		if dest.Kind == notifications.KindNtfy || dest.Kind == notifications.KindTelegram {
			field = "token"
		}
		return nil, ValidationError([]domain.FieldError{{Field: field, Message: "a token or secret is required unless clearing"}})
	}
	dest.UpdatedAt = time.Now().UTC()
	dest.Fingerprint = notifications.Fingerprint(dest)
	if err := core.Store.Destinations().UpdateDestinationIfUnchanged(ctx, dest, &snapshot); err != nil {
		return nil, MapError(err)
	}
	if dest.Kind == notifications.KindTelegram && sec.present {
		if st, ok := core.Store.(domain.TelegramInteractionStore); ok {
			_ = st.TelegramActions().DeleteTelegramActionsByDestination(ctx, dest.ID)
		}
	}
	if core.Notify != nil {
		core.Notify.WakeTelegramActions()
	}
	return &notifyDestinationOutput{Body: notifyDestinationViewFrom(dest)}, nil
}

func (s *Server) handleNotifyDestinationDelete(ctx context.Context, in *notifyDestinationIDInput) (*notifyDestinationDeleteOutput, error) {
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
	if _, err := core.Store.Destinations().GetDestination(ctx, in.ID); err != nil {
		return nil, MapError(err)
	}
	var canceled int64
	err = core.Store.InTx(ctx, func(st domain.Store) error {
		n, err := st.Jobs().CancelJobsByDestination(ctx, in.ID, "destination_removed")
		if err != nil {
			return err
		}
		canceled = n
		if err := settings.PruneNotifyFallbackDestination(ctx, st, in.ID); err != nil {
			return err
		}
		if ts, ok := st.(domain.TelegramInteractionStore); ok {
			if err := ts.TelegramActions().DeleteTelegramActionsByDestination(ctx, in.ID); err != nil {
				return err
			}
		}
		return st.Destinations().DeleteDestination(ctx, in.ID)
	})
	if err != nil {
		return nil, MapError(err)
	}
	if core.Notify != nil {
		core.Notify.WakeTelegramActions()
	}
	out := &notifyDestinationDeleteOutput{}
	out.Body.OK = true
	out.Body.CanceledJobs = canceled
	return out, nil
}

func (s *Server) handleNotifyDestinationTest(ctx context.Context, in *notifyDestinationIDInput) (*notifyDestinationTestOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if core.Notify == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "notifications are unavailable")
	}
	res, err := core.Notify.TestDestination(ctx, in.ID)
	if err != nil {
		return nil, MapError(err)
	}
	out := &notifyDestinationTestOutput{}
	out.Body.OK = res.OK
	out.Body.Status = res.HTTPStatus
	if !res.OK {
		out.Body.Error = notifySanitizeErrorCode(res.Error)
	}
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "notifications-destinations-list",
			Method:      http.MethodGet,
			Path:        "/api/notifications/destinations",
			Summary:     "List notification destinations without secret values",
			Tags:        []string{"notifications"},
			Errors:      []int{401, 409, 503},
		}, s.handleNotifyDestinationsList)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "notifications-destinations-create",
			Method:      http.MethodPost,
			Path:        "/api/notifications/destinations",
			Summary:     "Create a notification destination; secrets are write-only",
			Tags:        []string{"notifications"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleNotifyDestinationCreate)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "notifications-destinations-update",
			Method:      http.MethodPut,
			Path:        "/api/notifications/destinations/{id}",
			Summary:     "Update a notification destination and validate its outbound target",
			Tags:        []string{"notifications"},
			Errors:      []int{400, 401, 403, 404, 409, 422, 503},
		}), s.handleNotifyDestinationUpdate)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "notifications-destinations-secret",
			Method:      http.MethodPost,
			Path:        "/api/notifications/destinations/{id}/secret",
			Summary:     "Set, rotate or revoke a destination secret (fresh auth required)",
			Tags:        []string{"notifications"},
			Errors:      []int{400, 401, 403, 404, 409, 422, 503},
		}), s.handleNotifyDestinationSecret)

		huma.Register(api, huma.Operation{
			OperationID: "notifications-destinations-delete",
			Method:      http.MethodDelete,
			Path:        "/api/notifications/destinations/{id}",
			Summary:     "Cancel pending jobs and delete a notification destination (fresh auth required)",
			Tags:        []string{"notifications"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleNotifyDestinationDelete)

		huma.Register(api, huma.Operation{
			OperationID: "notifications-destinations-test",
			Method:      http.MethodPost,
			Path:        "/api/notifications/destinations/{id}/test",
			Summary:     "Send a synthetic test notification without recording a mail event or job",
			Tags:        []string{"notifications"},
			Errors:      []int{401, 403, 404, 409, 422, 503},
		}, s.handleNotifyDestinationTest)
	})
}
