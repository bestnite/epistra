package notifications

import (
	"context"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"mail/internal/domain"
)

const (
	// vapidMetaKey stores the installation VAPID key pair in the meta table.
	vapidMetaKey = "webpush_vapid_key"
	// vapidAAD binds the sealed VAPID private key to its purpose.
	vapidAAD = "webpush:vapid"
	// webPushMaxPayloadBytes is the largest plaintext JSON payload that
	// fits webpush-go's 4096-byte encrypted record: 4096 - 16 GCM tag -
	// 86-byte encryption header (salt, record size, key length and public
	// key) - 1 delimiter byte.
	webPushMaxPayloadBytes = 3993
	// webPushTTL keeps queued push messages deliverable for one day, matching
	// the default notification catch-up window.
	webPushTTL = 24 * time.Hour
)

type vapidRecord struct {
	Version              int    `json:"version"`
	PublicKey            string `json:"publicKey"`
	PrivateKeyCiphertext string `json:"privateKeyCiphertext"`
}

// VAPIDKeyManager loads (or lazily creates) the installation Web Push VAPID
// key pair. The private key is sealed with the installation cipher before it
// is written to the meta table; only the public key is returned unencrypted.
type VAPIDKeyManager struct {
	meta domain.MetaRepo
	seal func(plaintext []byte, aad string) (string, error)
	open func(ciphertext, aad string) ([]byte, error)
	mu   sync.Mutex
}

// NewVAPIDKeyManager builds a manager over the meta repository and the
// installation cipher callbacks.
func NewVAPIDKeyManager(meta domain.MetaRepo, seal func([]byte, string) (string, error), open func(string, string) ([]byte, error)) *VAPIDKeyManager {
	return &VAPIDKeyManager{meta: meta, seal: seal, open: open}
}

// Keys returns the base64url raw private and public VAPID keys, creating and
// persisting a new pair on first use. A stored key that cannot be opened is an
// error, never a silent rotation: rotating would invalidate every browser
// subscription already registered with the old public key.
func (m *VAPIDKeyManager) Keys(ctx context.Context) (string, string, error) {
	if m == nil || m.meta == nil || m.seal == nil || m.open == nil {
		return "", "", errors.New("webpush: vapid key store unavailable")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	raw, err := m.meta.Get(ctx, vapidMetaKey)
	if err == nil && strings.TrimSpace(raw) != "" {
		var rec vapidRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return "", "", errors.New("webpush: stored vapid key is invalid")
		}
		private, err := m.open(rec.PrivateKeyCiphertext, vapidAAD)
		if err != nil {
			return "", "", errors.New("webpush: stored vapid key cannot be opened")
		}
		if strings.TrimSpace(rec.PublicKey) == "" || len(private) == 0 {
			return "", "", errors.New("webpush: stored vapid key is incomplete")
		}
		return string(private), rec.PublicKey, nil
	}
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return "", "", err
	}

	privateKey, publicKey, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		return "", "", err
	}
	sealed, err := m.seal([]byte(privateKey), vapidAAD)
	if err != nil {
		return "", "", err
	}
	rec := vapidRecord{Version: 1, PublicKey: publicKey, PrivateKeyCiphertext: sealed}
	rawBytes, err := json.Marshal(rec)
	if err != nil {
		return "", "", err
	}
	if err := m.meta.Set(ctx, vapidMetaKey, string(rawBytes)); err != nil {
		return "", "", err
	}
	return privateKey, publicKey, nil
}

// RotateVAPIDKey re-seals the stored VAPID private key when the installation
// master key is rotated. A missing VAPID key is not an error: the key pair may
// never have been created. It must run inside the same transaction as the
// other master-key rotation updates so a failure leaves the old key usable.
func RotateVAPIDKey(ctx context.Context, meta domain.MetaRepo, oldOpen func(ciphertext, aad string) ([]byte, error), newSeal func(plaintext []byte, aad string) (string, error)) error {
	if meta == nil || oldOpen == nil || newSeal == nil {
		return errors.New("webpush: vapid rotation unavailable")
	}
	raw, err := meta.Get(ctx, vapidMetaKey)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var rec vapidRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return errors.New("vapid_key_invalid")
	}
	plain, err := oldOpen(rec.PrivateKeyCiphertext, vapidAAD)
	if err != nil {
		return errors.New("vapid_decryption_failed")
	}
	sealed, err := newSeal(plain, vapidAAD)
	if err != nil {
		return errors.New("vapid_encryption_failed")
	}
	rec.PrivateKeyCiphertext = sealed
	rawBytes, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return meta.Set(ctx, vapidMetaKey, string(rawBytes))
}

// ValidateWebPushKeys decodes and validates a browser PushSubscription key
// pair: p256dh must be an uncompressed P-256 point (65 bytes) and auth must be
// the 16-byte subscription authentication secret. Both accept padded or
// unpadded base64url, matching what browsers return from getKey().
func ValidateWebPushKeys(p256dh, auth string) error {
	pub, err := decodePushKey(p256dh)
	if err != nil || len(pub) != 65 || pub[0] != 0x04 {
		return errors.New("invalid p256dh key")
	}
	x, y := elliptic.Unmarshal(elliptic.P256(), pub)
	if x == nil || y == nil {
		return errors.New("invalid p256dh key")
	}
	secret, err := decodePushKey(auth)
	if err != nil || len(secret) != 16 {
		return errors.New("invalid auth secret")
	}
	return nil
}

func decodePushKey(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 256 {
		return nil, errors.New("empty key")
	}
	if b, err := base64.RawURLEncoding.DecodeString(raw); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(raw)
}

// webPushPayload is the JSON body encrypted for the service worker push
// handler. Only privacy-filtered fields are ever placed in it.
type webPushPayload struct {
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	URL   string `json:"url,omitempty"`
	Tag   string `json:"tag,omitempty"`
}

func buildWebPushPayload(opt deliveryOptions, fields map[string]string, deepURL, eventID string, isTest bool) ([]byte, error) {
	title := "Test notification"
	body := "This is a test notification."
	if !isTest {
		title = renderEventTitle(opt.eventType, opt.level, opt.titleFormat, fields)
		body = buildEventWebPushBody(opt.eventType, opt.level, fields)
	}
	return marshalWebPushPayload(webPushPayload{Title: title, Body: body, URL: deepURL, Tag: eventID})
}

// marshalWebPushPayload encodes the payload and, when an unrestricted body
// excerpt exceeds the protocol's encrypted record budget, shortens only the
// body (with an ellipsis) until the JSON fits. There is no fixed character cap.
func marshalWebPushPayload(payload webPushPayload) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil || len(raw) <= webPushMaxPayloadBytes {
		return raw, err
	}
	runes := []rune(payload.Body)
	if len(runes) == 0 {
		return raw, nil
	}
	fit := func(count int) ([]byte, error) {
		candidate := payload
		text := string(runes[:count])
		if count < len(runes) {
			text = strings.TrimRight(text, " \t\r\n") + "…"
		}
		candidate.Body = text
		return json.Marshal(candidate)
	}
	lo, hi := 0, len(runes)
	best := -1
	var bestRaw []byte
	for lo <= hi {
		mid := lo + (hi-lo)/2
		candidate, cerr := fit(mid)
		if cerr != nil {
			return nil, cerr
		}
		if len(candidate) <= webPushMaxPayloadBytes {
			best, bestRaw = mid, candidate
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if best < 0 {
		empty := payload
		empty.Body = ""
		return json.Marshal(empty)
	}
	return bestRaw, nil
}

func buildWebPushBody(level string, fields map[string]string) string {
	if canonicalPrivacy(level) == PrivacyFull {
		return buildFullBody(fields)
	}
	lines := make([]string, 0, 2)
	if v := fields["from"]; v != "" {
		lines = append(lines, "From: "+v)
	}
	if v := fields["subject"]; v != "" {
		lines = append(lines, "Subject: "+v)
	}
	return strings.Join(lines, "\n")
}

func (e *Engine) vapidSubject() string {
	base := ""
	if e.publicBaseURL != nil {
		base = strings.TrimSpace(e.publicBaseURL())
	}
	if strings.HasPrefix(base, "https://") {
		return strings.TrimRight(base, "/")
	}
	return "webpush@localhost"
}

// WebPushPublicKey returns the installation VAPID public key used by browsers
// when creating a push subscription. It lazily creates the key pair on first
// use.
func (e *Engine) WebPushPublicKey(ctx context.Context) (string, error) {
	if e.vapidKeys == nil {
		return "", errors.New("webpush unavailable")
	}
	_, publicKey, err := e.vapidKeys(ctx)
	if err != nil {
		return "", err
	}
	return publicKey, nil
}

// sendWebPush encrypts and posts one push message through the outbound policy
// client. It maps push-service responses onto the same outcome vocabulary as
// the ntfy and webhook HTTP paths so retry and cancellation rules stay shared.
func (e *Engine) sendWebPush(ctx context.Context, dest *domain.Destination, secret *domain.DestinationSecret, opt deliveryOptions, eventID, typ string, receivedAt time.Time, fields map[string]string, deepURL string, isTest bool) httpOutcome {
	if e.vapidKeys == nil {
		return httpOutcome{errCategory: "vapid_unavailable"}
	}
	privateKey, publicKey, err := e.vapidKeys(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return httpOutcome{interrupted: true, errCategory: "canceled"}
		}
		return httpOutcome{errCategory: "vapid_unavailable"}
	}
	if secret == nil || ValidateWebPushKeys(secret.P256DH, secret.Auth) != nil {
		return httpOutcome{errCategory: "subscription_invalid"}
	}
	payload, err := buildWebPushPayload(opt, fields, deepURL, eventID, isTest)
	if err != nil {
		return httpOutcome{errCategory: "payload_invalid"}
	}
	if e.clientFor == nil {
		return httpOutcome{errCategory: "client_unavailable"}
	}
	timeout := e.requestTimeout(ctx)
	client := e.clientFor(KindWebPush, timeout)
	if client == nil {
		return httpOutcome{errCategory: "client_unavailable"}
	}
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	sub := &webpush.Subscription{
		Endpoint: dest.Endpoint,
		Keys:     webpush.Keys{Auth: secret.Auth, P256dh: secret.P256DH},
	}
	resp, err := webpush.SendNotificationWithContext(attemptCtx, payload, sub, &webpush.Options{
		HTTPClient:      client,
		Subscriber:      e.vapidSubject(),
		TTL:             int(webPushTTL / time.Second),
		Urgency:         webpush.UrgencyNormal,
		VAPIDPublicKey:  publicKey,
		VAPIDPrivateKey: privateKey,
	})
	if err != nil {
		if ctx.Err() != nil {
			return httpOutcome{interrupted: true, errCategory: "canceled"}
		}
		if isTimeoutError(err) || errors.Is(attemptCtx.Err(), context.DeadlineExceeded) {
			return httpOutcome{errCategory: "timeout"}
		}
		return httpOutcome{errCategory: "network_error"}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8192))
	status := resp.StatusCode
	if status >= 200 && status < 300 {
		return httpOutcome{status: status}
	}
	out := httpOutcome{status: status, errCategory: "http_status_" + strconv.Itoa(status)}
	if v := resp.Header.Get("Retry-After"); v != "" {
		if d, ok := parseRetryAfter(v, e.clock()); ok {
			out.retryAfter = d
			out.hasRetryAfter = true
		}
	}
	return out
}
