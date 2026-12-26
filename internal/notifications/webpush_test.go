package notifications

import (
	"context"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

// memMetaRepo is a minimal in-memory MetaRepo for VAPID key manager tests.
type memMetaRepo struct {
	mu   sync.Mutex
	data map[string]string
}

func newMemMetaRepo() *memMetaRepo { return &memMetaRepo{data: map[string]string{}} }

func (m *memMetaRepo) Get(ctx context.Context, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[key]
	if !ok {
		return "", domain.ErrNotFound
	}
	return v, nil
}

func (m *memMetaRepo) Set(ctx context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = value
	return nil
}

func (m *memMetaRepo) Delete(ctx context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	return nil
}

type testSealer struct{}

func (testSealer) seal(plain []byte, aad string) (string, error) {
	return "sealed:" + aad + ":" + base64.RawURLEncoding.EncodeToString(plain), nil
}

func (testSealer) open(ciphertext, aad string) ([]byte, error) {
	prefix := "sealed:" + aad + ":"
	if !strings.HasPrefix(ciphertext, prefix) {
		return nil, errors.New("cannot open")
	}
	return base64.RawURLEncoding.DecodeString(strings.TrimPrefix(ciphertext, prefix))
}

type prefixedSealer struct{ prefix string }

func (s prefixedSealer) seal(plain []byte, aad string) (string, error) {
	return s.prefix + ":" + aad + ":" + base64.RawURLEncoding.EncodeToString(plain), nil
}

func (s prefixedSealer) open(ciphertext, aad string) ([]byte, error) {
	prefix := s.prefix + ":" + aad + ":"
	if !strings.HasPrefix(ciphertext, prefix) {
		return nil, errors.New("cannot open")
	}
	return base64.RawURLEncoding.DecodeString(strings.TrimPrefix(ciphertext, prefix))
}

func TestRotateVAPIDKeyPreservesKeyPair(t *testing.T) {
	meta := newMemMetaRepo()
	oldSealer := prefixedSealer{prefix: "old"}
	newSealer := prefixedSealer{prefix: "new"}
	ctx := context.Background()
	manager := NewVAPIDKeyManager(meta, oldSealer.seal, oldSealer.open)
	priv, pub, err := manager.Keys(ctx)
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	if err := RotateVAPIDKey(ctx, meta, oldSealer.open, newSealer.seal); err != nil {
		t.Fatalf("RotateVAPIDKey: %v", err)
	}
	rotated := NewVAPIDKeyManager(meta, newSealer.seal, newSealer.open)
	priv2, pub2, err := rotated.Keys(ctx)
	if err != nil {
		t.Fatalf("Keys after rotation: %v", err)
	}
	if priv2 != priv || pub2 != pub {
		t.Fatal("VAPID key pair changed during master key rotation")
	}
	// Rotating an installation that never created VAPID keys is a no-op.
	if err := RotateVAPIDKey(ctx, newMemMetaRepo(), oldSealer.open, newSealer.seal); err != nil {
		t.Fatalf("RotateVAPIDKey missing key: %v", err)
	}
}

func TestVAPIDKeyManagerPersistsAndReusesKeys(t *testing.T) {
	meta := newMemMetaRepo()
	sealer := testSealer{}
	manager := NewVAPIDKeyManager(meta, sealer.seal, sealer.open)
	ctx := context.Background()

	priv, pub, err := manager.Keys(ctx)
	if err != nil {
		t.Fatalf("Keys: %v", err)
	}
	if priv == "" || pub == "" {
		t.Fatal("empty VAPID key pair")
	}
	raw, err := meta.Get(ctx, vapidMetaKey)
	if err != nil {
		t.Fatalf("meta.Get: %v", err)
	}
	if strings.Contains(raw, priv) {
		t.Fatal("stored meta contains the plaintext private key")
	}
	var rec vapidRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		t.Fatalf("stored record: %v", err)
	}
	if rec.PublicKey != pub || rec.PrivateKeyCiphertext == "" {
		t.Fatalf("stored record = %+v", rec)
	}

	priv2, pub2, err := manager.Keys(ctx)
	if err != nil {
		t.Fatalf("Keys again: %v", err)
	}
	if priv2 != priv || pub2 != pub {
		t.Fatal("VAPID keys changed on reuse")
	}

	// A damaged ciphertext is an error, not a silent rotation.
	if err := meta.Set(ctx, vapidMetaKey, `{"version":1,"publicKey":"x","privateKeyCiphertext":"broken"}`); err != nil {
		t.Fatalf("meta.Set: %v", err)
	}
	if _, _, err := manager.Keys(ctx); err == nil {
		t.Fatal("expected an error for an unreadable stored VAPID key")
	}
	after, _ := meta.Get(ctx, vapidMetaKey)
	if !strings.Contains(after, `"broken"`) {
		t.Fatal("VAPID manager overwrote an unreadable stored key")
	}
}

func testSubscriptionKeys(t *testing.T) (p256dh, auth string) {
	t.Helper()
	priv, x, y, err := elliptic.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	_ = priv
	pub := elliptic.Marshal(elliptic.P256(), x, y)
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(pub), base64.RawURLEncoding.EncodeToString(secret)
}

func TestValidateWebPushKeys(t *testing.T) {
	p256dh, auth := testSubscriptionKeys(t)
	if err := ValidateWebPushKeys(p256dh, auth); err != nil {
		t.Fatalf("valid keys rejected: %v", err)
	}
	if err := ValidateWebPushKeys("not-a-key", auth); err == nil {
		t.Fatal("invalid p256dh accepted")
	}
	if err := ValidateWebPushKeys(p256dh, "c2hvcnQ"); err == nil {
		t.Fatal("short auth secret accepted")
	}
}

func TestBuildWebPushPayloadFitsProtocolLimitWithoutFixedCap(t *testing.T) {
	dest := &domain.Destination{Kind: KindWebPush, PrivacyMax: PrivacyFull, TitleFormat: "{subject}"}
	body := "Hello world " + strings.Repeat("x", 240)
	raw, err := buildWebPushPayload(testDeliveryOptions(dest), map[string]string{
		"subject": "Report", "from": "Alice <alice@example.test>", "to": "owner@example.test", "body_excerpt": body,
	}, "https://mail.example.test/open/token", "evt_short", false)
	if err != nil {
		t.Fatalf("buildWebPushPayload short: %v", err)
	}
	var payload webPushPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("short payload JSON: %v", err)
	}
	if !strings.HasSuffix(payload.Body, body) || strings.Contains(payload.Body, "…") {
		t.Fatalf("short body was truncated: %q", payload.Body)
	}

	huge := "Intro " + strings.Repeat("long body text ", 1000) + "END"
	raw, err = buildWebPushPayload(testDeliveryOptions(dest), map[string]string{
		"subject": "Report", "from": "Alice <alice@example.test>", "to": "owner@example.test", "body_excerpt": huge,
	}, "https://mail.example.test/open/token", "evt_huge", false)
	if err != nil {
		t.Fatalf("buildWebPushPayload huge: %v", err)
	}
	if len(raw) > webPushMaxPayloadBytes {
		t.Fatalf("payload bytes = %d, want <= %d", len(raw), webPushMaxPayloadBytes)
	}
	payload = webPushPayload{}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("huge payload JSON: %v", err)
	}
	if !strings.HasPrefix(payload.Body, "From: Alice <alice@example.test>\nTo: owner@example.test\n\nIntro long body text ") ||
		!strings.HasSuffix(payload.Body, "…") || strings.Contains(payload.Body, "END") {
		t.Fatalf("huge payload body = %q", payload.Body)
	}
}

func TestBuildWebPushPayloadFiltersMissingFields(t *testing.T) {
	dest := &domain.Destination{Kind: KindWebPush, TitleFormat: "{subject} · {from}"}
	raw, err := buildWebPushPayload(testDeliveryOptions(dest), map[string]string{"from": "Alice <alice@example.test>"}, "https://mail.example.test/open/token", "evt_1", false)
	if err != nil {
		t.Fatalf("buildWebPushPayload: %v", err)
	}
	var payload webPushPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("payload JSON: %v", err)
	}
	if payload.Title != "· Alice <alice@example.test>" || payload.Body != "From: Alice <alice@example.test>" {
		t.Fatalf("payload = %+v", payload)
	}
	if payload.URL != "https://mail.example.test/open/token" || payload.Tag != "evt_1" {
		t.Fatalf("payload link/tag = %+v", payload)
	}

	genericDest := &domain.Destination{Kind: KindWebPush}
	generic, err := buildWebPushPayload(testDeliveryOptions(genericDest), map[string]string{}, "", "evt_2", false)
	if err != nil {
		t.Fatalf("generic payload: %v", err)
	}
	payload = webPushPayload{}
	if err := json.Unmarshal(generic, &payload); err != nil {
		t.Fatalf("generic JSON: %v", err)
	}
	if payload.Title != "New mail" || payload.Body != "" {
		t.Fatalf("generic payload leaked fields: %+v", payload)
	}
}

func webPushTestEnv(t *testing.T, fixture *httpFixture) (*testEnv, *domain.Mailbox, *domain.Destination) {
	t.Helper()
	env := newTestEnv(t, func(service string, timeout time.Duration) *http.Client {
		return fixture.server.Client()
	})
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	env.settings.setGlobal(settings.KeyNotifyCatchUp, 24)
	mb := env.addMailbox("mb")
	dest := &domain.Destination{
		ID: "push", Kind: KindWebPush, Enabled: true, PrivacyMax: PrivacySubject,
		Endpoint: fixture.server.URL + "/push", TitleFormat: "{subject}",
	}
	env.addDestination(dest)
	p256dh, auth := testSubscriptionKeys(t)
	env.addSecret(dest, domain.DestinationSecret{P256DH: p256dh, Auth: auth})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})
	return env, mb, dest
}

func TestWebPushDeliveryRetriesAndSendsEncryptedPayload(t *testing.T) {
	fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
		if index == 0 {
			return 429, map[string]string{"Retry-After": "120"}, `rate limited`
		}
		return 201, nil, ``
	})
	env, mb, _ := webPushTestEnv(t, fx)
	now := env.clock.Now()
	ctx := context.Background()
	rec := env.process(mb, env.message("p1", "alice@example.test", "Invoice ready", now), ArrivalOptions{Now: now})
	if rec.Decision != DecisionFallback || len(rec.NotificationJobIDs) != 1 {
		t.Fatalf("arrival = %+v", rec)
	}

	report, err := env.engine.DeliverDue(ctx)
	if err != nil {
		t.Fatalf("DeliverDue: %v", err)
	}
	if report.Retrying != 1 || report.Sent != 0 {
		t.Fatalf("first report = %+v", report)
	}
	job := env.jobs()[0]
	if job.Status != "pending" || job.Attempts != 1 || job.LastHTTPStatus != 429 || job.LastError != "http_status_429" {
		t.Fatalf("job after 429 = %+v", job)
	}
	if !job.NextAttemptAt.After(now) {
		t.Fatalf("retry time not scheduled: %+v", job)
	}
	requests := fx.Requests()
	if len(requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(requests))
	}
	req := requests[0]
	if req.Method != http.MethodPost || req.Path != "/push" {
		t.Fatalf("request = %s %s", req.Method, req.Path)
	}
	if enc := req.Header.Get("Content-Encoding"); enc != "aes128gcm" {
		t.Fatalf("Content-Encoding = %q", enc)
	}
	if ttl := req.Header.Get("TTL"); ttl != "86400" {
		t.Fatalf("TTL = %q", ttl)
	}
	if authz := req.Header.Get("Authorization"); !strings.HasPrefix(authz, "vapid t=") || !strings.Contains(authz, ", k=") {
		t.Fatalf("Authorization = %q", authz)
	}
	if len(req.Body) == 0 || strings.Contains(string(req.Body), "Invoice ready") {
		t.Fatalf("push body is empty or contains plaintext")
	}

	env.clock.Advance(121 * time.Second)
	report, err = env.engine.DeliverDue(ctx)
	if err != nil {
		t.Fatalf("second DeliverDue: %v", err)
	}
	if report.Sent != 1 {
		t.Fatalf("second report = %+v", report)
	}
	job = env.jobs()[0]
	if job.Status != "sent" || job.Attempts != 2 || job.LastHTTPStatus != 201 {
		t.Fatalf("job after success = %+v", job)
	}
}

func TestWebPushExpiredSubscriptionFailsWithoutRetry(t *testing.T) {
	fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
		return 410, nil, `gone`
	})
	env, mb, _ := webPushTestEnv(t, fx)
	now := env.clock.Now()
	env.process(mb, env.message("p1", "alice@example.test", "Hello", now), ArrivalOptions{Now: now})
	report, err := env.engine.DeliverDue(context.Background())
	if err != nil {
		t.Fatalf("DeliverDue: %v", err)
	}
	if report.Failed != 1 || report.Retrying != 0 {
		t.Fatalf("report = %+v", report)
	}
	job := env.jobs()[0]
	if job.Status != "failed" || job.LastHTTPStatus != 410 || !job.NextAttemptAt.IsZero() {
		t.Fatalf("job = %+v", job)
	}
	env.clock.Advance(24 * time.Hour)
	if _, err := env.engine.DeliverDue(context.Background()); err != nil {
		t.Fatalf("DeliverDue after failure: %v", err)
	}
	if fx.Count() != 1 {
		t.Fatalf("expired subscription retried: requests = %d", fx.Count())
	}
}

func TestWebPushInvalidSecretFailsBeforeNetwork(t *testing.T) {
	fx := newHTTPFixture(t, func(index int, req capturedRequest) (int, map[string]string, string) {
		return 201, nil, ``
	})
	env, mb, dest := webPushTestEnv(t, fx)
	env.addSecret(dest, domain.DestinationSecret{P256DH: "bad", Auth: "bad"})
	now := env.clock.Now()
	env.process(mb, env.message("p1", "alice@example.test", "Hello", now), ArrivalOptions{Now: now})
	report, err := env.engine.DeliverDue(context.Background())
	if err != nil {
		t.Fatalf("DeliverDue: %v", err)
	}
	if report.Failed != 1 {
		t.Fatalf("report = %+v", report)
	}
	job := env.jobs()[0]
	if job.Status != "failed" || job.LastError != "secret_invalid" {
		t.Fatalf("job = %+v", job)
	}
	if fx.Count() != 0 {
		t.Fatalf("invalid subscription reached the network: %d", fx.Count())
	}
	res, err := env.engine.TestDestination(context.Background(), dest.ID)
	if err != nil {
		t.Fatalf("TestDestination: %v", err)
	}
	if res.OK || res.Error != "secret_invalid" {
		t.Fatalf("TestDestination = %+v", res)
	}
}

func TestPreviewIncludesWebPushDestination(t *testing.T) {
	env := newTestEnv(t, nil)
	env.settings.setGlobal(settings.KeyNotifyEnabled, true)
	env.settings.setGlobal(settings.KeyNotifyUnreadOnly, true)
	mb := env.addMailbox("mb")
	dest := env.addDestination(&domain.Destination{ID: "push", Kind: KindWebPush, Enabled: true, PrivacyMax: PrivacySubject, Endpoint: "https://push.example.test/x", TitleFormat: "{subject}"})
	env.settings.setGlobal(settings.KeyNotifyFallback, []string{dest.ID})
	res, err := env.engine.Preview(context.Background(), PreviewRequest{
		MailboxID: mb.ID, FromAddress: "a@b.test", Subject: "Hi", ReceivedAt: env.clock.Now(), Unread: true,
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if len(res.Destinations) != 1 || res.Destinations[0].Kind != KindWebPush || res.Destinations[0].Title != "Hi" {
		t.Fatalf("preview = %+v", res.Destinations)
	}
}
