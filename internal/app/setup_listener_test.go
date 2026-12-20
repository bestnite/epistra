package app

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"mail/internal/bootstrap"
)

func testHTTPHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func httpGetStatus(rawURL string) (int, error) {
	client := &http.Client{
		Timeout:   750 * time.Millisecond,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	resp, err := client.Get(rawURL)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 128))
	return resp.StatusCode, nil
}

// The bootstrap HTTP server already listens on the address the wizard offers
// by default. Setup validation must accept that self-owned listener instead of
// failing its bind probe with EADDRINUSE.
func TestSetupValidateAcceptsOwnBootstrapListener(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	out := &bytes.Buffer{}
	rt := mustRuntime(t, ctx, dir, out)
	defer rt.Close()
	if err := rt.StartHTTP(ctx, testHTTPHandler(), "0.0.0.0:0"); err != nil {
		t.Fatalf("StartHTTP: %v", err)
	}
	cur, ok := rt.Listener().Current()
	if !ok {
		t.Fatal("listener current missing after StartHTTP")
	}
	if cur.Port == 0 {
		t.Fatal("StartHTTP did not resolve an actual port")
	}

	code := parseSetupCode(t, out.String())
	raw, err := rt.LocalAuth().UnlockSetup(ctx, code, "127.0.0.1")
	if err != nil {
		t.Fatalf("UnlockSetup: %v", err)
	}
	sess, err := rt.LocalAuth().SetupSession(ctx, raw)
	if err != nil {
		t.Fatalf("SetupSession: %v", err)
	}
	if err := rt.LocalAuth().SetSetupPassword(ctx, sess.ID, "correct-horse-battery-staple"); err != nil {
		t.Fatalf("SetSetupPassword: %v", err)
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	req := SetupValidateRequest{
		Listener:      bootstrap.ListenerConfig{Host: "127.0.0.1", Port: cur.Port},
		PublicBaseURL: "http://localhost:" + strconv.Itoa(cur.Port),
		DataDir:       dataDir,
		Database:      bootstrap.DBConfig{Engine: "sqlite", SQLitePath: filepath.Join(dataDir, "mail.db")},
	}
	val, err := rt.SetupValidate(ctx, sess.ID, req)
	if err != nil {
		t.Fatal(err)
	}
	if val.OK || len(val.Checks) == 0 || val.Checks[0].Message != "listener_bind_failed" {
		t.Fatalf("unexpected checks: %+v", val.Checks)
	}
	req.Listener = cur
	val, err = rt.SetupValidate(ctx, sess.ID, req)
	if err != nil {
		t.Fatalf("SetupValidate: %v", err)
	}
	found := false
	for _, c := range val.Checks {
		if c.Name == "listener_bind" {
			found = true
			if !c.OK || c.Message != "" {
				t.Fatalf("self-owned listener_bind = %+v, want ok", c)
			}
		}
	}
	if !found || !val.OK {
		t.Fatalf("validation = %+v, want listener_bind ok and overall ok", val)
	}
	if _, err := rt.LocalAuth().SetSetupMasterKey(ctx, sess.ID, "generate", ""); err != nil {
		t.Fatal(err)
	}
	if err := rt.SetupActivate(ctx, sess.ID); err != nil || !rt.Ready() {
		t.Fatalf("activation with own listener: %v", err)
	}
}

// Activating setup with a listener different from the bootstrap listener
// promotes the saved listener immediately; the old bootstrap listener stays
// reachable for a short grace period so the activation response can finish.
func TestSetupActivateAdoptsSavedListenerBeforeGraceEnds(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	out := &bytes.Buffer{}
	rt := mustRuntime(t, ctx, dir, out)
	defer rt.Close()
	if err := rt.StartHTTP(ctx, testHTTPHandler(), "127.0.0.1:0"); err != nil {
		t.Fatalf("StartHTTP: %v", err)
	}
	boot, _ := rt.Listener().Current()
	if boot.Port == 0 {
		t.Fatalf("bad bootstrap listener %+v", boot)
	}
	newPort := freeLoopbackPort(t)
	if newPort == boot.Port || newPort == 0 {
		t.Fatalf("bad chosen listener port %d", newPort)
	}

	code := parseSetupCode(t, out.String())
	raw, err := rt.LocalAuth().UnlockSetup(ctx, code, "127.0.0.1")
	if err != nil {
		t.Fatalf("UnlockSetup: %v", err)
	}
	sess, err := rt.LocalAuth().SetupSession(ctx, raw)
	if err != nil {
		t.Fatalf("SetupSession: %v", err)
	}
	if err := rt.LocalAuth().SetSetupPassword(ctx, sess.ID, "correct-horse-battery-staple"); err != nil {
		t.Fatalf("SetSetupPassword: %v", err)
	}
	if _, err := rt.LocalAuth().SetSetupMasterKey(ctx, sess.ID, "generate", ""); err != nil {
		t.Fatalf("SetSetupMasterKey: %v", err)
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	val, err := rt.SetupValidate(ctx, sess.ID, SetupValidateRequest{
		Listener:      bootstrap.ListenerConfig{Host: "127.0.0.1", Port: newPort},
		PublicBaseURL: "http://localhost:" + strconv.Itoa(newPort),
		DataDir:       dataDir,
		Database:      bootstrap.DBConfig{Engine: "sqlite", SQLitePath: filepath.Join(dataDir, "mail.db")},
	})
	if err != nil || !val.OK {
		t.Fatalf("SetupValidate: val=%+v err=%v", val, err)
	}
	if err := rt.SetupActivate(ctx, sess.ID); err != nil {
		t.Fatalf("SetupActivate: %v", err)
	}
	if !rt.Ready() {
		t.Fatalf("runtime not ready after activate: %s", rt.InitError())
	}
	cur, ok := rt.Listener().Current()
	if !ok || cur.Port != newPort {
		t.Fatalf("listener after activate = %+v ok=%v, want port %d", cur, ok, newPort)
	}
	// Both the new saved listener and the just-retired bootstrap listener
	// should answer while the grace period is active.
	if status, err := httpGetStatus("http://127.0.0.1:" + strconv.Itoa(newPort) + "/ping"); err != nil || status != http.StatusOK {
		t.Fatalf("new listener probe status=%d err=%v", status, err)
	}
	if status, err := httpGetStatus("http://127.0.0.1:" + strconv.Itoa(boot.Port) + "/ping"); err != nil || status != http.StatusOK {
		t.Fatalf("bootstrap listener grace probe status=%d err=%v", status, err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// A closed manager must release both listeners and stop-retire the old one.
	if _, err := httpGetStatus("http://127.0.0.1:" + strconv.Itoa(newPort) + "/ping"); err == nil {
		t.Fatal("new listener still reachable after Close")
	}
	if _, err := httpGetStatus("http://127.0.0.1:" + strconv.Itoa(boot.Port) + "/ping"); err == nil {
		t.Fatal("bootstrap listener still reachable after Close")
	}
	time.Sleep(20 * time.Millisecond)
}
