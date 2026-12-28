package api

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
	"mail/internal/notifications"
)

var notifyWebPushClientIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

type notifyWebPushKeyOutput struct {
	Body struct {
		PublicKey string `json:"publicKey"`
	}
}

type notifyWebPushKeyInput struct {
	Session string `cookie:"mail_session"`
}

type notifyWebPushKeys struct {
	P256DH string `json:"p256dh"`
	Auth   string `json:"auth"`
}

type notifyWebPushSubscribeBody struct {
	ClientID    string            `json:"clientId"`
	Name        string            `json:"name,omitempty"`
	Endpoint    string            `json:"endpoint"`
	Keys        notifyWebPushKeys `json:"keys"`
	Enabled     *bool             `json:"enabled,omitempty"`
	PrivacyMax  *string           `json:"privacyMax,omitempty"`
	TitleFormat *string           `json:"titleFormat,omitempty"`
}

type notifyWebPushSubscribeInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    notifyWebPushSubscribeBody
}

func (s *Server) handleNotifyWebPushKey(ctx context.Context, in *notifyWebPushKeyInput) (*notifyWebPushKeyOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	if core.Notify == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "web push is unavailable")
	}
	publicKey, err := core.Notify.WebPushPublicKey(ctx)
	if err != nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "web push is unavailable")
	}
	out := &notifyWebPushKeyOutput{}
	out.Body.PublicKey = publicKey
	return out, nil
}

// handleNotifyWebPushSubscribe registers or refreshes the push subscription of
// one browser installation. The browser-generated endpoint becomes the
// destination's delivery target and the p256dh/auth pair is sealed like every
// other destination secret. A destination is matched by its stable ClientID,
// then by an identical endpoint so clearing local storage does not create a
// second alert channel for the same browser.
func (s *Server) handleNotifyWebPushSubscribe(ctx context.Context, in *notifyWebPushSubscribeInput) (*notifyDestinationOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	if core.Notify == nil || core.Store == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "notifications are unavailable")
	}
	var fields []domain.FieldError
	add := func(field, msg string) {
		fields = append(fields, domain.FieldError{Field: field, Message: msg})
	}

	clientID := strings.TrimSpace(in.Body.ClientID)
	if !notifyWebPushClientIDRe.MatchString(clientID) {
		add("clientId", "clientId must be 8-64 letters, digits, underscore or dash")
	}
	name := strings.TrimSpace(in.Body.Name)
	if name != "" {
		if valid, msg := validateNotifyDestinationName(name); msg != "" {
			add("name", msg)
		} else {
			name = valid
		}
	}
	endpoint := strings.TrimSpace(in.Body.Endpoint)
	if endpoint == "" || len(endpoint) > 2048 {
		add("endpoint", "endpoint is required and at most 2048 characters")
	}
	p256dh := strings.TrimSpace(in.Body.Keys.P256DH)
	auth := strings.TrimSpace(in.Body.Keys.Auth)
	if err := notifications.ValidateWebPushKeys(p256dh, auth); err != nil {
		add("keys", "push subscription keys are invalid")
	}
	privacy := notifications.PrivacyFull
	if in.Body.PrivacyMax != nil {
		v, msg := normalizeNotifyPrivacyMax(*in.Body.PrivacyMax)
		if msg != "" {
			add("privacyMax", msg)
		} else {
			privacy = v
		}
	}
	titleFormat := ""
	if in.Body.TitleFormat != nil {
		titleFormat = strings.TrimSpace(*in.Body.TitleFormat)
	}

	dest := &domain.Destination{
		ID:          domain.NewID("dst"),
		Name:        name,
		Kind:        notifications.KindWebPush,
		Enabled:     true,
		PrivacyMax:  privacy,
		Endpoint:    endpoint,
		ClientID:    clientID,
		TitleFormat: titleFormat,
	}
	if in.Body.Enabled != nil {
		dest.Enabled = *in.Body.Enabled
	}
	if name == "" {
		dest.Name = "Web Push"
	}
	if len(fields) == 0 {
		if err := core.Notify.ValidateDestination(ctx, dest); err != nil {
			var ve *domain.ValidationError
			if errors.As(err, &ve) {
				fields = append(fields, ve.Fields...)
			} else {
				return nil, MapError(err)
			}
		}
	}
	if len(fields) > 0 {
		return nil, ValidationError(notifyDedupeFields(fields))
	}

	existingList, err := core.Store.Destinations().ListDestinations(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	var existing *domain.Destination
	for i := range existingList {
		d := &existingList[i]
		if strings.TrimSpace(d.Kind) != notifications.KindWebPush {
			continue
		}
		if strings.TrimSpace(d.ClientID) == clientID {
			existing = d
			break
		}
	}
	if existing == nil {
		for i := range existingList {
			d := &existingList[i]
			if strings.TrimSpace(d.Kind) == notifications.KindWebPush && strings.TrimSpace(d.Endpoint) == endpoint {
				existing = d
				break
			}
		}
	}

	now := time.Now().UTC()
	if existing != nil {
		snapshot := *existing
		dest = existing
		if name != "" {
			dest.Name = name
		}
		dest.Endpoint = endpoint
		dest.ClientID = clientID
		if in.Body.PrivacyMax != nil {
			dest.PrivacyMax = privacy
		}
		if in.Body.TitleFormat != nil {
			dest.TitleFormat = titleFormat
		}
		if in.Body.Enabled != nil {
			dest.Enabled = *in.Body.Enabled
		} else {
			dest.Enabled = true
		}
		dest.UpdatedAt = now
		if err := notifySealDestinationSecret(core, dest, domain.DestinationSecret{P256DH: p256dh, Auth: auth}); err != nil {
			return nil, APIError(http.StatusInternalServerError, "internal_error", "secret could not be stored")
		}
		dest.Fingerprint = notifications.Fingerprint(dest)
		if err := core.Store.Destinations().UpdateDestinationIfUnchanged(ctx, dest, &snapshot); err != nil {
			return nil, MapError(err)
		}
	} else {
		dest.CreatedAt = now
		dest.UpdatedAt = now
		if err := notifySealDestinationSecret(core, dest, domain.DestinationSecret{P256DH: p256dh, Auth: auth}); err != nil {
			return nil, APIError(http.StatusInternalServerError, "internal_error", "secret could not be stored")
		}
		dest.Fingerprint = notifications.Fingerprint(dest)
		if err := core.Store.Destinations().CreateDestination(ctx, dest); err != nil {
			return nil, MapError(err)
		}
	}
	return &notifyDestinationOutput{Body: notifyDestinationViewFrom(dest)}, nil
}

// updateNotifyWebPushDestination permits the owner to rename, enable/disable
// and adjust the privacy cap or title format of a browser subscription. The
// subscription endpoint and keys belong to the browser and can only change
// through the subscribe endpoint.
func (s *Server) updateNotifyWebPushDestination(ctx context.Context, core *app.Core, existing *domain.Destination, in *notifyDestinationInput) (*notifyDestinationOutput, error) {
	var fields []domain.FieldError
	add := func(field, msg string) {
		fields = append(fields, domain.FieldError{Field: field, Message: msg})
	}
	if in.Kind != nil && strings.ToLower(strings.TrimSpace(*in.Kind)) != notifications.KindWebPush {
		add("kind", "kind cannot be changed for web push destinations")
	}
	if in.Endpoint != nil || in.Topic != nil || in.Priority != nil || in.ClickLink != nil {
		add("endpoint", "web push subscription fields are managed by the browser")
	}
	if notifyDestinationHasSecretInput(in) {
		add("secret", "web push subscriptions are managed by the browser")
	}
	dest := *existing
	snapshot := *existing
	if in.Name != nil {
		name, msg := validateNotifyDestinationName(*in.Name)
		if msg != "" {
			add("name", msg)
		} else {
			dest.Name = name
		}
	}
	if in.Enabled != nil {
		dest.Enabled = *in.Enabled
	}
	if in.PrivacyMax != nil {
		privacy, msg := normalizeNotifyPrivacyMax(*in.PrivacyMax)
		if msg != "" {
			add("privacyMax", msg)
		} else {
			dest.PrivacyMax = privacy
		}
	}
	if in.TitleFormat != nil {
		dest.TitleFormat = strings.TrimSpace(*in.TitleFormat)
	}
	if len(fields) == 0 {
		if err := core.Notify.ValidateDestination(ctx, &dest); err != nil {
			var ve *domain.ValidationError
			if errors.As(err, &ve) {
				fields = append(fields, ve.Fields...)
			} else {
				return nil, MapError(err)
			}
		}
	}
	if len(fields) > 0 {
		return nil, ValidationError(notifyDedupeFields(fields))
	}
	dest.UpdatedAt = time.Now().UTC()
	dest.Fingerprint = notifications.Fingerprint(&dest)
	if err := core.Store.Destinations().UpdateDestinationIfUnchanged(ctx, &dest, &snapshot); err != nil {
		return nil, MapError(err)
	}
	return &notifyDestinationOutput{Body: notifyDestinationViewFrom(&dest)}, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "notifications-webpush-key",
			Method:      http.MethodGet,
			Path:        "/api/notifications/webpush/key",
			Summary:     "Get the installation VAPID public key for browser push subscriptions",
			Tags:        []string{"notifications"},
			Errors:      []int{401, 409, 503},
		}, s.handleNotifyWebPushKey)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "notifications-webpush-subscribe",
			Method:      http.MethodPost,
			Path:        "/api/notifications/webpush/subscribe",
			Summary:     "Register or refresh a browser Web Push subscription as a notification destination",
			Tags:        []string{"notifications"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleNotifyWebPushSubscribe)
	})
}
