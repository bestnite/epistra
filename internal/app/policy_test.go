package app

import (
	"context"
	"errors"
	"testing"

	"mail/internal/bootstrap"
	"mail/internal/domain"
)

func TestPolicyReadsLiveAllowlistAndValidationEndpoint(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	defer inst.close(t)
	rt := inst.rt

	// Loopback is refused until the exact (service, host, port) is allowlisted.
	if err := rt.Policy().CheckHost(ctx, "ntfy", "127.0.0.1", 8080); err == nil {
		t.Fatal("policy allowed loopback without allowlist entry")
	}
	if _, err := rt.Bootstrap().Update(func(p *bootstrap.Profile) error {
		p.PrivateAllowlist = []bootstrap.AllowEntry{{Service: "ntfy", Host: "127.0.0.1", Port: 8080}}
		return nil
	}); err != nil {
		t.Fatalf("update allowlist: %v", err)
	}
	if err := rt.Policy().CheckHost(ctx, "ntfy", "127.0.0.1", 8080); err != nil {
		t.Fatalf("policy did not see live allowlist: %v", err)
	}
	if err := rt.Policy().CheckHost(ctx, "webhook", "127.0.0.1", 8080); err == nil {
		t.Fatal("allowlist grant leaked to another service")
	}
	if err := rt.validateNotificationEndpoint(ctx, "ntfy", "http://127.0.0.1:8080/topic"); err != nil {
		t.Fatalf("allowlisted http endpoint rejected: %v", err)
	}
	if err := rt.validateNotificationEndpoint(ctx, "webhook", "http://127.0.0.1:8080/hook"); err == nil {
		t.Fatal("non-allowlisted http webhook accepted")
	}
	if err := rt.validateNotificationEndpoint(ctx, "ntfy", "http://127.0.0.1:9090/topic"); err == nil {
		t.Fatal("allowlist entry matched wrong port")
	}

	// Live validation through the notifications engine used by the API.
	dest := &domain.Destination{ID: "d1", Name: "Local", Kind: "ntfy", Endpoint: "http://127.0.0.1:8080/topic", Topic: "topic1", PrivacyMax: "generic"}
	core, err := rt.Core()
	if err != nil {
		t.Fatalf("Core: %v", err)
	}
	if err := core.Notify.ValidateDestination(ctx, dest); err != nil {
		t.Fatalf("ValidateDestination allowlisted: %v", err)
	}
	dest.Endpoint = "http://127.0.0.1:8081/topic"
	if err := core.Notify.ValidateDestination(ctx, dest); err == nil {
		t.Fatal("ValidateDestination accepted non-allowlisted http")
	}
	if _, err := rt.Bootstrap().Update(func(p *bootstrap.Profile) error {
		p.PrivateAllowlist = nil
		return nil
	}); err != nil {
		t.Fatalf("clear allowlist: %v", err)
	}
	if err := rt.Policy().CheckHost(ctx, "ntfy", "127.0.0.1", 8080); err == nil {
		t.Fatal("policy still allowed loopback after allowlist removal")
	}
	if _, err := rt.RelocateDataDir(ctx, "/tmp/never"); err == nil || !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("relocate while running = %v", err)
	}
}
