package app

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"mail/internal/bootstrap"
	"mail/internal/domain"
	"mail/internal/store"
)

type testInstallation struct {
	rt            *Runtime
	configDir     string
	dataDir       string
	dbPath        string
	listenPort    int
	recoveryCred  string
	setupPassword string
	out           *bytes.Buffer
}

func mustRuntime(t *testing.T, ctx context.Context, dir string, out io.Writer) *Runtime {
	t.Helper()
	rt, err := NewRuntime(ctx, Options{
		ConfigDir: dir,
		Version:   "test-1.0",
		Stdout:    out,
		Timeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	return rt
}

var setupCodeRe = regexp.MustCompile(`Mail setup code: ([A-Z0-9-]+) \(expires `)

func parseSetupCode(t *testing.T, out string) string {
	t.Helper()
	m := setupCodeRe.FindStringSubmatch(out)
	if len(m) != 2 {
		t.Fatalf("setup code not found in output %q", out)
	}
	return m[1]
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freePort: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func newInstallation(t *testing.T, ctx context.Context) *testInstallation {
	t.Helper()
	configDir := t.TempDir()
	out := &bytes.Buffer{}
	rt := mustRuntime(t, ctx, configDir, out)
	code := parseSetupCode(t, out.String())
	rawSetup, err := rt.LocalAuth().UnlockSetup(ctx, code, "127.0.0.1")
	if err != nil {
		rt.Close()
		t.Fatalf("UnlockSetup: %v", err)
	}
	sess, err := rt.LocalAuth().SetupSession(ctx, rawSetup)
	if err != nil {
		rt.Close()
		t.Fatalf("SetupSession: %v", err)
	}
	password := "correct-horse-battery"
	if err := rt.LocalAuth().SetSetupPassword(ctx, sess.ID, password); err != nil {
		rt.Close()
		t.Fatalf("SetSetupPassword: %v", err)
	}
	recovery, err := rt.LocalAuth().SetSetupMasterKey(ctx, sess.ID, "generate", "")
	if err != nil {
		rt.Close()
		t.Fatalf("SetSetupMasterKey: %v", err)
	}
	port := freePort(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	dbPath := filepath.Join(dataDir, "mail.db")
	val, err := rt.SetupValidate(ctx, sess.ID, SetupValidateRequest{
		Listener:      bootstrap.ListenerConfig{Host: "127.0.0.1", Port: port},
		PublicBaseURL: "https://mail.example.test",
		DataDir:       dataDir,
		Database:      bootstrap.DBConfig{Engine: "sqlite", SQLitePath: dbPath},
	})
	if err != nil {
		rt.Close()
		t.Fatalf("SetupValidate: %v", err)
	}
	if val == nil || !val.OK {
		rt.Close()
		t.Fatalf("SetupValidate not OK: %+v", val)
	}
	if err := rt.SetupActivate(ctx, sess.ID); err != nil {
		rt.Close()
		t.Fatalf("SetupActivate: %v", err)
	}
	return &testInstallation{
		rt:            rt,
		configDir:     configDir,
		dataDir:       dataDir,
		dbPath:        dbPath,
		listenPort:    port,
		recoveryCred:  recovery,
		setupPassword: password,
		out:           out,
	}
}

func (ti *testInstallation) close(t *testing.T) {
	t.Helper()
	if ti.rt != nil {
		if err := ti.rt.Close(); err != nil {
			t.Fatalf("Runtime.Close: %v", err)
		}
		ti.rt = nil
	}
}

func testCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "mail test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func copySQLiteDB(t *testing.T, ctx context.Context, src, dst string) {
	t.Helper()
	if _, err := os.Stat(dst); err == nil {
		t.Fatalf("copySQLiteDB destination exists: %s", dst)
	}
	db, err := sql.Open("sqlite", sqliteRawDSN(src, "rw"))
	if err != nil {
		t.Fatalf("open sqlite source: %v", err)
	}
	defer db.Close()
	escaped := strings.ReplaceAll(dst, "'", "''")
	if _, err := db.ExecContext(ctx, "VACUUM INTO '"+escaped+"'"); err != nil {
		t.Fatalf("VACUUM INTO: %v", err)
	}
}

func openTestStore(t *testing.T, ctx context.Context, path, installationID string) domain.Store {
	t.Helper()
	st, err := store.OpenSQLite(ctx, path, 2)
	if err != nil {
		t.Fatalf("OpenSQLite %s: %v", path, err)
	}
	if err := st.Migrate(ctx); err != nil {
		st.Close()
		t.Fatalf("Migrate %s: %v", path, err)
	}
	if installationID != "" {
		if err := store.EnsureInstallation(ctx, st, installationID); err != nil {
			st.Close()
			t.Fatalf("EnsureInstallation: %v", err)
		}
	}
	return st
}
