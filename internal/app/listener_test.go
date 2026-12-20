package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/domain"
)

func testMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "pong")
	})
	return mux
}

func getBody(rawURL string) (string, error) {
	client := &http.Client{
		Timeout:   500 * time.Millisecond,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	resp, err := client.Get(rawURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128))
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func listenerURLFor(cfg bootstrap.ListenerConfig) string {
	return fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)
}

func TestListenerManagerStartApplyConfirmClose(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	rt := inst.rt
	defer rt.Close()

	stale := bootstrap.ListenerConfig{Host: "127.0.0.1", Port: 65001}
	if _, err := rt.Bootstrap().Update(func(p *bootstrap.Profile) error {
		p.Listener = bootstrap.ListenerConfig{Host: "127.0.0.1", Port: 0}
		p.PendingListener = &stale
		p.PendingListenerDeadline = time.Now().Add(time.Minute)
		return nil
	}); err != nil {
		t.Fatalf("prepare profile: %v", err)
	}
	if err := rt.StartHTTP(ctx, testMux(), "ignored-override"); err != nil {
		t.Fatalf("StartHTTP: %v", err)
	}
	m := rt.Listener()
	if m == nil {
		t.Fatal("Listener() nil after StartHTTP")
	}
	cur, ok := m.Current()
	if !ok || cur.Host != "127.0.0.1" || cur.Port == 0 {
		t.Fatalf("Current = %+v ok=%v", cur, ok)
	}
	if _, _, pending := m.Pending(); pending {
		t.Fatal("stale pending listener should be cleared")
	}
	profile, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("load profile: %v", err)
	}
	if profile.PendingListener != nil || !profile.PendingListenerDeadline.IsZero() {
		t.Fatalf("stale pending fields not cleared: %+v", profile)
	}
	if body, err := getBody(listenerURLFor(cur) + "/ping"); err != nil || body != "pong" {
		t.Fatalf("initial listener = %q err=%v", body, err)
	}

	// Test bind/close detects an occupied port and accepts an ephemeral port.
	occ, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	occPort := occ.Addr().(*net.TCPAddr).Port
	if err := m.Test("127.0.0.1", occPort); err == nil {
		t.Fatal("Test succeeded on occupied port")
	}
	if err := m.Test("127.0.0.1", 0); err != nil {
		t.Fatalf("Test ephemeral port: %v", err)
	}
	_ = occ.Close()

	m.SetPendingTTL(5 * time.Second)
	before := time.Now()
	res, err := m.Apply(ctx, "127.0.0.1", 0)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if res.Host != "127.0.0.1" || res.Port == 0 {
		t.Fatalf("Apply result = %+v", res)
	}
	if res.Deadline.Before(before.Add(4*time.Second)) || res.Deadline.After(time.Now().Add(6*time.Second)) {
		t.Fatalf("Apply deadline out of range: %v", res.Deadline)
	}
	if res.URL != fmt.Sprintf("http://127.0.0.1:%d", res.Port) {
		t.Fatalf("Apply URL = %q", res.URL)
	}
	pc, deadline, pending := m.Pending()
	if !pending || pc.Host != "127.0.0.1" || pc.Port != res.Port || !deadline.Equal(res.Deadline) {
		t.Fatalf("Pending = %+v %v %v", pc, deadline, pending)
	}
	profile, err = rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("load profile after apply: %v", err)
	}
	if profile.PendingListener == nil || *profile.PendingListener != pc || !profile.PendingListenerDeadline.Equal(res.Deadline) {
		t.Fatalf("pending not persisted: %+v", profile)
	}
	if profile.Listener.Port == res.Port {
		t.Fatal("profile Listener promoted before Confirm")
	}
	if body, err := getBody(res.URL + "/ping"); err != nil || body != "pong" {
		t.Fatalf("new listener = %q err=%v", body, err)
	}
	if body, err := getBody(listenerURLFor(cur) + "/ping"); err != nil || body != "pong" {
		t.Fatalf("old listener during pending = %q err=%v", body, err)
	}
	if _, err := m.Apply(ctx, "127.0.0.1", 0); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("second Apply while pending = %v, want conflict", err)
	}

	if err := m.Confirm(ctx); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	cur2, ok := m.Current()
	if !ok || cur2.Port != res.Port || cur2.Host != "127.0.0.1" {
		t.Fatalf("Current after confirm = %+v ok=%v", cur2, ok)
	}
	if _, _, pending := m.Pending(); pending {
		t.Fatal("pending remains after Confirm")
	}
	profile, err = rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("load profile after confirm: %v", err)
	}
	if profile.Listener != cur2 || profile.PendingListener != nil || !profile.PendingListenerDeadline.IsZero() {
		t.Fatalf("profile after confirm = %+v", profile)
	}
	if body, err := getBody(res.URL + "/ping"); err != nil || body != "pong" {
		t.Fatalf("confirmed listener = %q err=%v", body, err)
	}
	if _, err := getBody(listenerURLFor(cur) + "/ping"); err == nil {
		t.Fatal("old listener still serving after Confirm")
	}
	if err := m.Confirm(ctx); err == nil {
		t.Fatal("second Confirm succeeded")
	}

	// Close stops both current and pending listeners.
	res3, err := m.Apply(ctx, "127.0.0.1", 0)
	if err != nil {
		t.Fatalf("Apply before Close: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, ok := m.Current(); ok {
		t.Fatal("Current still set after Close")
	}
	if body, err := getBody(res3.URL + "/ping"); err == nil {
		t.Fatalf("pending listener still served after Close: %q", body)
	}
	if _, err := getBody(res.URL + "/ping"); err == nil {
		t.Fatal("current listener still served after Close")
	}
	if err := m.Test("127.0.0.1", 0); err == nil {
		t.Fatal("Test after Close succeeded")
	}
	if _, err := m.Apply(ctx, "127.0.0.1", 0); err == nil {
		t.Fatal("Apply after Close succeeded")
	}
}

func TestListenerManagerAutoRevert(t *testing.T) {
	ctx := context.Background()
	inst := newInstallation(t, ctx)
	rt := inst.rt
	defer rt.Close()
	if _, err := rt.Bootstrap().Update(func(p *bootstrap.Profile) error {
		p.Listener = bootstrap.ListenerConfig{Host: "127.0.0.1", Port: 0}
		return nil
	}); err != nil {
		t.Fatalf("prepare profile: %v", err)
	}
	if err := rt.StartHTTP(ctx, testMux(), ""); err != nil {
		t.Fatalf("StartHTTP: %v", err)
	}
	m := rt.Listener()
	cur, _ := m.Current()
	m.SetPendingTTL(150 * time.Millisecond)
	res, err := m.Apply(ctx, "127.0.0.1", 0)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if body, err := getBody(res.URL + "/ping"); err != nil || body != "pong" {
		t.Fatalf("pending listener not serving: %q %v", body, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, _, pending := m.Pending(); !pending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending listener did not auto-revert")
		}
		time.Sleep(15 * time.Millisecond)
	}
	// New listener must stop serving and the old listener must stay up.
	stopBy := time.Now().Add(time.Second)
	for {
		if _, err := getBody(res.URL + "/ping"); err != nil {
			break
		}
		if time.Now().After(stopBy) {
			t.Fatal("reverted listener still serving")
		}
		time.Sleep(15 * time.Millisecond)
	}
	if body, err := getBody(listenerURLFor(cur) + "/ping"); err != nil || body != "pong" {
		t.Fatalf("old listener after revert = %q err=%v", body, err)
	}
	curAfter, ok := m.Current()
	if !ok || curAfter.Port != cur.Port {
		t.Fatalf("Current changed on revert: %+v ok=%v", curAfter, ok)
	}
	profile, err := rt.Bootstrap().Load()
	if err != nil {
		t.Fatalf("load profile: %v", err)
	}
	if profile.PendingListener != nil || !profile.PendingListenerDeadline.IsZero() {
		t.Fatalf("pending fields not cleared on revert: %+v", profile)
	}
	if profile.Listener.Host != "127.0.0.1" || profile.Listener.Port != 0 {
		t.Fatalf("Listener changed on revert: %+v", profile.Listener)
	}
}

func TestListenerStartHTTPUninitializedUsesOverride(t *testing.T) {
	ctx := context.Background()
	rt := mustRuntime(t, ctx, t.TempDir(), &httpTestWriter{})
	defer rt.Close()
	if err := rt.StartHTTP(ctx, testMux(), "127.0.0.1:0"); err != nil {
		t.Fatalf("StartHTTP uninitialized: %v", err)
	}
	m := rt.Listener()
	cur, ok := m.Current()
	if !ok || cur.Host != "127.0.0.1" || cur.Port == 0 {
		t.Fatalf("Current = %+v ok=%v", cur, ok)
	}
	if body, err := getBody(listenerURLFor(cur) + "/ping"); err != nil || body != "pong" {
		t.Fatalf("uninitialized listener = %q err=%v", body, err)
	}
	if _, err := m.Apply(ctx, "127.0.0.1", 0); err == nil {
		t.Fatal("Apply without initialized profile succeeded")
	}
	if _, _, pending := m.Pending(); pending {
		t.Fatal("pending set after rejected Apply")
	}
	if err := rt.StartHTTP(ctx, testMux(), "127.0.0.1:0"); err == nil {
		t.Fatal("second StartHTTP succeeded")
	}
}

type httpTestWriter struct{}

func (*httpTestWriter) Write(p []byte) (int, error) {
	if !strings.Contains(string(p), "Mail setup code:") {
		return len(p), nil
	}
	return len(p), nil
}
