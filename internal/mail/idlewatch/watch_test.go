package idlewatch

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

func testTLS(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
}

func TestWatchInboxSurfacesFlagFetchAndCoalesces(t *testing.T) {
	serverTLS := testTLS(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(s string) { _, _ = conn.Write([]byte(s)) }
		write("* OK test ready\r\n")
		scanner := bufio.NewScanner(conn)
		idleTag := ""
		for scanner.Scan() {
			line := scanner.Text()
			if strings.EqualFold(strings.TrimSpace(line), "DONE") {
				if idleTag != "" {
					write(idleTag + " OK idle done\r\n")
					idleTag = ""
				}
				continue
			}
			parts := strings.Fields(line)
			if len(parts) < 2 {
				continue
			}
			tag, cmd := parts[0], strings.ToUpper(parts[1])
			switch cmd {
			case "CAPABILITY":
				write("* CAPABILITY IMAP4rev1 IDLE\r\n" + tag + " OK capability done\r\n")
			case "LOGIN":
				write(tag + " OK logged in\r\n")
			case "SELECT", "EXAMINE":
				write("* 1 EXISTS\r\n* OK [UIDVALIDITY 700] ok\r\n" + tag + " OK selected\r\n")
			case "IDLE":
				idleTag = tag
				write("+ idling\r\n")
				// A burst of unilateral flag updates stands in for another
				// client marking messages read.
				go func() {
					time.Sleep(30 * time.Millisecond)
					write("* 1 FETCH (FLAGS (\\Seen))\r\n")
					time.Sleep(10 * time.Millisecond)
					write("* 1 FETCH (FLAGS (\\Seen \\Flagged))\r\n")
					time.Sleep(10 * time.Millisecond)
					write("* 1 FETCH (FLAGS (\\Seen))\r\n")
				}()
			case "LOGOUT":
				write("* BYE bye\r\n" + tag + " OK logout\r\n")
				return
			default:
				write(tag + " OK\r\n")
			}
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	pool := x509.NewCertPool()
	cert, err := x509.ParseCertificate(serverTLS.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	pool.AddCert(cert)
	clientTLS := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: "127.0.0.1"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	notified := make(chan time.Time, 8)
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- WatchInbox(ctx, Config{
			Host: "127.0.0.1", Port: addr.Port, TLSMode: "tls",
			Username: "alice@example.org", Password: "secret", TLSConfig: clientTLS,
		}, func() { notified <- time.Now() })
	}()
	select {
	case <-notified:
	case <-time.After(2 * time.Second):
		t.Fatal("flag FETCH did not notify")
	}
	select {
	case <-notified:
		t.Fatal("burst of FETCH responses was not coalesced")
	case <-time.After(350 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-watchDone:
		if err == nil || !strings.Contains(err.Error(), "context canceled") {
			t.Fatalf("WatchInbox returned %v after cancel", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WatchInbox did not stop after cancel")
	}
}
