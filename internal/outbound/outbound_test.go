package outbound

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mail/internal/bootstrap"
)

func TestIsPublicIP(t *testing.T) {
	tests := []struct {
		addr string
		want bool
	}{
		// Public IPv4.
		{"1.1.1.1", true},
		{"8.8.8.8", true},
		{"93.184.216.34", true},
		{"172.15.255.255", true},
		{"172.32.0.1", true},
		{"100.63.255.255", true},
		{"100.128.0.1", true},
		{"191.255.255.255", true},
		{"192.0.1.1", true},
		{"198.17.255.255", true},
		{"198.20.0.1", true},
		{"203.0.114.1", true},
		{"223.255.255.254", true},

		// Non-public IPv4.
		{"0.0.0.0", false},
		{"0.1.2.3", false},
		{"10.0.0.0", false},
		{"10.255.255.255", false},
		{"100.64.0.0", false},
		{"100.64.0.1", false},
		{"100.127.255.255", false},
		{"127.0.0.1", false},
		{"127.255.255.255", false},
		{"169.254.0.1", false},
		{"169.254.169.254", false},
		{"172.16.0.1", false},
		{"172.31.255.255", false},
		{"192.0.0.1", false},
		{"192.0.0.9", false},
		{"192.0.2.0", false},
		{"192.0.2.255", false},
		{"192.31.196.1", false},
		{"192.52.193.1", false},
		{"192.88.99.1", false},
		{"192.168.0.1", false},
		{"192.168.255.255", false},
		{"192.175.48.1", false},
		{"198.18.0.1", false},
		{"198.19.255.255", false},
		{"198.51.100.1", false},
		{"203.0.113.1", false},
		{"224.0.0.1", false},
		{"239.255.255.255", false},
		{"240.0.0.1", false},
		{"250.1.2.3", false},
		{"255.255.255.255", false},

		// Public IPv6.
		{"2606:4700:4700::1111", true},
		{"2001:4860:4860::8888", true},
		{"2a00:1450:4001:81b::200e", true},
		{"2400:cb00::1", true},
		{"2404:6800:4001:801::200e", true},

		// Non-public or special IPv6.
		{"::", false},
		{"::1", false},
		{"::127.0.0.1", false},
		{"::ffff:127.0.0.1", false},
		{"::ffff:8.8.8.8", false},
		{"::ffff:0:1.2.3.4", false},
		{"64:ff9b::808:808", false},
		{"64:ff9b:1::1", false},
		{"100::1", false},
		{"2001::1", false},
		{"2001:2::1", false},
		{"2001:db8::1", false},
		{"2002::1", false},
		{"3fff::1", false},
		{"fc00::1", false},
		{"fd12:3456:789a::1", false},
		{"fe80::1", false},
		{"fe80::1%eth0", false},
		{"fec0::1", false},
		{"ff02::1", false},
		{"2606:4700:4700::1111%eth0", false},
	}
	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			addr, err := netip.ParseAddr(tt.addr)
			if err != nil {
				t.Fatalf("ParseAddr(%q): %v", tt.addr, err)
			}
			if got := IsPublicIP(addr); got != tt.want {
				t.Fatalf("IsPublicIP(%s) = %v, want %v", tt.addr, got, tt.want)
			}
		})
	}
	var invalid netip.Addr
	if IsPublicIP(invalid) {
		t.Fatal("IsPublicIP(invalid) = true")
	}
}

func TestValidatePublicHTTPSURLAccepts(t *testing.T) {
	tests := []struct {
		raw      string
		hostname string
	}{
		{"https://example.com", "example.com"},
		{"https://example.com/", "example.com"},
		{"https://Example.COM/path?x=1", "example.com"},
		{"HTTPS://Example.COM/path", "example.com"},
		{"https://example.com:443/path", "example.com"},
		{"https://example.com:443", "example.com"},
		{"https://example.com./a", "example.com"},
		{"https://sub.example.com:443/a%20b?q=x%23y", "sub.example.com"},
		{"https://8.8.8.8/x", "8.8.8.8"},
		{"https://127.0.0.1/", "127.0.0.1"},
		{"https://localhost/", "localhost"},
		{"https://[2606:4700:4700:0:0:0:0:1111]/", "2606:4700:4700::1111"},
		{"https://[2606:4700:4700::1111]:443/", "2606:4700:4700::1111"},
		{"https://[::ffff:8.8.8.8]/", "::ffff:8.8.8.8"},
		{"https://bücher.example/", "xn--bcher-kva.example"},
		{"https://xn--bcher-kva.example/", "xn--bcher-kva.example"},
		{"https://example.com/path%2Fwith%2Fencoded/slashes?q=%E2%9C%93", "example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := ValidatePublicHTTPSURL(tt.raw)
			if err != nil {
				t.Fatalf("ValidatePublicHTTPSURL(%q) error: %v", tt.raw, err)
			}
			if got != tt.hostname {
				t.Fatalf("ValidatePublicHTTPSURL(%q) = %q, want %q", tt.raw, got, tt.hostname)
			}
		})
	}
}

func TestValidatePublicHTTPSURLRejects(t *testing.T) {
	longLabel := strings.Repeat("a", 64) + ".example"
	longHost := strings.Repeat("a.", 127) + "com"
	tests := []string{
		"",
		" ",
		" https://example.com/",
		"https://example.com/ ",
		"https://example.com/\t",
		"https://example.com/\n",
		"https://example.com/\r\nX-Injected: yes",
		"https://example.com/\x00",
		"https://example.com/\x7f",
		"https://example.com/a b",
		"https://exa mple.com/",
		"https://example.com/\u00a0",
		"https://example.com/\u2028",

		"http://example.com/",
		"ftp://example.com/",
		"//example.com/",
		"/relative/path",
		"example.com",
		"https:example.com",
		"https:///path",
		"mailto:user@example.com",
		"javascript:alert(1)",
		"https://",
		"https://?query",

		"https://user:pass@example.com/",
		"https://user@example.com/",
		"https://@example.com/",
		"https://example.com@evil.example/",
		"https://user%40name@example.com/",

		"https://example.com:80/",
		"https://example.com:444/",
		"https://example.com:0443/",
		"https://example.com:0/",
		"https://example.com:65536/",
		"https://example.com:abc/",
		"https://example.com:/",
		"https://example.com:443:443/",

		"https://example.com/#frag",
		"https://example.com/#",
		"https://example.com/path?x=1#frag",

		"https://.",
		"https://.example.com/",
		"https://example..com/",
		"https://example.com../",
		"https://-example.com/",
		"https://example-.com/",
		"https://example.com.-bad/",
		"https://exa_mple.com/",
		"https://" + longLabel + "/",
		"https://" + longHost + "/",
		"https://127.1/",
		"https://999.1.1.1/",
		"https://0177.0.0.1/",
		"https://0x7f000001/",
		"https://123/",
		"https://[127.0.0.1]/",
		"https://[::1/",
		"https://::1/",
		"https://[fe80::1%25eth0]/",
		"https://[2606:4700:4700::1111%25eth0]/",
		"https://example.com%2f.evil/",
		"https://exa%6dple.com/",
		"https://example.com\\@evil.example/",
		"https://example.com\\path",
		"https://example.com/path#",
	}
	for _, raw := range tests {
		t.Run(raw, func(t *testing.T) {
			host, err := ValidatePublicHTTPSURL(raw)
			if err == nil {
				t.Fatalf("ValidatePublicHTTPSURL(%q) = %q, want error", raw, host)
			}
			if host != "" {
				t.Fatalf("ValidatePublicHTTPSURL(%q) returned host %q alongside error", raw, host)
			}
		})
	}
	// Explicitly valid bracketed IPv6 with a port is covered by the accept
	// table; make sure port 443 on a bracket literal is not rejected above.
	if _, err := ValidatePublicHTTPSURL("https://[2620:0:2d0:200::7]:443/"); err != nil {
		t.Fatalf("valid bracketed IPv6 rejected: %v", err)
	}
}

func mapLookup(addrs map[string][]string) lookupFunc {
	return func(ctx context.Context, host string) ([]netip.Addr, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		values, ok := addrs[host]
		if !ok {
			return nil, fmt.Errorf("test resolver: no record for %s", host)
		}
		out := make([]netip.Addr, 0, len(values))
		for _, value := range values {
			addr, err := netip.ParseAddr(value)
			if err != nil {
				return nil, err
			}
			out = append(out, addr)
		}
		return out, nil
	}
}

func TestCheckHostPublicPrivateAndResolution(t *testing.T) {
	p := NewPolicy(nil)
	p.resolve = mapLookup(map[string][]string{
		"public.test":     {"93.184.216.34", "2606:4700:4700::1111"},
		"loop.test":       {"127.0.0.1"},
		"mixed.test":      {"93.184.216.34", "10.0.0.1"},
		"mapped.test":     {"::ffff:8.8.8.8"},
		"cgnat.test":      {"100.64.0.1"},
		"doc.test":        {"203.0.113.10"},
		"empty.test":      {},
		"bad.test":        {"not-an-ip"},
		"localhost":       {"127.0.0.1", "::1"},
		"dualpublic.test": {"8.8.8.8", "1.1.1.1"},
	})
	ctx := context.Background()
	for _, host := range []string{"public.test", "dualpublic.test", "93.184.216.34", "1.1.1.1", "2606:4700:4700::1111"} {
		if err := p.CheckHost(ctx, "ntfy", host, 443); err != nil {
			t.Fatalf("CheckHost(%q) = %v, want nil", host, err)
		}
	}
	for _, host := range []string{
		"loop.test", "mixed.test", "mapped.test", "cg nat.test", "empty.test", "localhost",
		"127.0.0.1", "::1", "10.0.0.1", "169.254.169.254", "100.64.0.1",
		"::ffff:8.8.8.8", "fe80::1", "203.0.113.10", "192.168.1.1", "0.0.0.0",
		"bad.test", "unknown.test",
	} {
		if host == "cg nat.test" {
			// covered by the invalid host group below
			continue
		}
		if err := p.CheckHost(ctx, "ntfy", host, 443); err == nil {
			t.Fatalf("CheckHost(%q) unexpectedly succeeded", host)
		}
	}
	for _, host := range []string{"", "bad host", "https://public.test", "user@public.test", "public.test/path", "exa%mple.test", "[::1", "a:b:c"} {
		if err := p.CheckHost(ctx, "ntfy", host, 443); err == nil {
			t.Fatalf("CheckHost invalid host %q unexpectedly succeeded", host)
		}
	}
	for _, port := range []int{0, -1, 65536, 100000} {
		if err := p.CheckHost(ctx, "ntfy", "public.test", port); err == nil {
			t.Fatalf("CheckHost accepted invalid port %d", port)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.CheckHost(canceled, "ntfy", "public.test", 443); !errors.Is(err, context.Canceled) {
		t.Fatalf("CheckHost with canceled context = %v, want context.Canceled", err)
	}
}

func TestAllowlistScopingAndLiveUpdates(t *testing.T) {
	entries := []bootstrap.AllowEntry{
		{Service: "ntfy", Host: "printer.internal", Port: 8080},
		{Service: "imap", Host: "192.168.1.20", Port: 993},
	}
	p := NewPolicy(func() []bootstrap.AllowEntry { return entries })
	p.resolve = mapLookup(map[string][]string{
		"printer.internal": {"192.168.1.20"},
		"other.internal":   {"10.0.0.5"},
		"alias.internal":   {"192.168.1.20"},
		"localhost":        {"127.0.0.1"},
	})
	ctx := context.Background()

	if err := p.CheckHost(ctx, "ntfy", "printer.internal", 8080); err != nil {
		t.Fatalf("allowlisted exact tuple rejected: %v", err)
	}
	if err := p.CheckHost(ctx, "ntfy", "PRINTER.INTERNAL", 8080); err != nil {
		t.Fatalf("allowlisted host with different case rejected: %v", err)
	}
	if err := p.CheckHost(ctx, "ntfy", "printer.internal.", 8080); err != nil {
		t.Fatalf("allowlisted host with trailing dot rejected: %v", err)
	}
	if err := p.CheckHost(ctx, "ntfy", "192.168.1.20", 8080); err == nil {
		t.Fatal("allowlist grant matched an unlisted literal host")
	}
	if err := p.CheckHost(ctx, "imap", "192.168.1.20", 993); err != nil {
		t.Fatalf("allowlisted literal host rejected: %v", err)
	}

	// Wrong service, port or host must each fail.
	for _, tc := range []struct {
		service, host string
		port          int
	}{
		{"webhook", "printer.internal", 8080},
		{"ntfy", "printer.internal", 8081},
		{"ntfy", "other.internal", 8080},
		{"ntfy", "localhost", 8080},
		{"ntfy", "alias.internal", 8080}, // resolves to allowlisted IP, but host is not exact
		{"imap", "192.168.1.20", 994},
		{"smtp", "192.168.1.20", 993},
		{"ntfy", "192.168.1.20", 993},
	} {
		if err := p.CheckHost(ctx, tc.service, tc.host, tc.port); err == nil {
			t.Fatalf("CheckHost(%s, %s, %d) unexpectedly allowed", tc.service, tc.host, tc.port)
		}
	}

	// The callback is consulted live, so adding and removing grants takes
	// effect without rebuilding the policy or clients.
	entries = append(entries, bootstrap.AllowEntry{Service: "webhook", Host: "other.internal", Port: 8443})
	if err := p.CheckHost(ctx, "webhook", "other.internal", 8443); err != nil {
		t.Fatalf("newly allowlisted target rejected: %v", err)
	}
	entries = []bootstrap.AllowEntry{{Service: "ntfy", Host: "localhost", Port: 9000}}
	if err := p.CheckHost(ctx, "ntfy", "printer.internal", 8080); err == nil {
		t.Fatal("removed allowlist grant was still accepted")
	}
	if err := p.CheckHost(ctx, "ntfy", "localhost", 9000); err != nil {
		t.Fatalf("replacement allowlist grant rejected: %v", err)
	}
	entries = nil
	if err := p.CheckHost(ctx, "ntfy", "localhost", 9000); err == nil {
		t.Fatal("cleared allowlist still allowed localhost")
	}
	noAllow := NewPolicy(nil)
	noAllow.resolve = p.resolve
	if err := noAllow.CheckHost(ctx, "ntfy", "localhost", 9000); err == nil {
		t.Fatal("policy with nil allowlist callback allowed localhost")
	}
}

func TestDialContextValidatesBeforeDialingAndPinsIP(t *testing.T) {
	ctx := context.Background()

	t.Run("pins validated IP and preserves port", func(t *testing.T) {
		p := NewPolicy(nil)
		p.resolve = mapLookup(map[string][]string{
			"pin.test": {"93.184.216.34", "2606:4700:4700::1111"},
		})
		var mu sync.Mutex
		var calls []string
		p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			mu.Lock()
			calls = append(calls, network+" "+address)
			mu.Unlock()
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		}
		conn, err := p.DialContext(ctx, "ntfy", "pin.test", 8080)
		if err != nil {
			t.Fatalf("DialContext: %v", err)
		}
		_ = conn.Close()
		mu.Lock()
		defer mu.Unlock()
		if len(calls) != 1 || calls[0] != "tcp 93.184.216.34:8080" {
			t.Fatalf("dial calls = %v, want pinned IP target", calls)
		}
	})

	t.Run("tries next validated address after dial failure", func(t *testing.T) {
		p := NewPolicy(nil)
		p.resolve = mapLookup(map[string][]string{
			"fallback.test": {"93.184.216.34", "1.1.1.1"},
		})
		var calls []string
		p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			calls = append(calls, address)
			if strings.HasPrefix(address, "93.184.216.34:") {
				return nil, errors.New("simulated connect failure")
			}
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		}
		conn, err := p.DialContext(ctx, "ntfy", "fallback.test", 443)
		if err != nil {
			t.Fatalf("DialContext fallback: %v", err)
		}
		_ = conn.Close()
		want := []string{"93.184.216.34:443", "1.1.1.1:443"}
		if len(calls) != len(want) || calls[0] != want[0] || calls[1] != want[1] {
			t.Fatalf("dial calls = %v, want %v", calls, want)
		}
	})

	t.Run("reports error when all validated addresses fail", func(t *testing.T) {
		p := NewPolicy(nil)
		p.resolve = mapLookup(map[string][]string{"fail.test": {"93.184.216.34"}})
		var calls int
		p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			calls++
			return nil, errors.New("connect failed")
		}
		if conn, err := p.DialContext(ctx, "ntfy", "fail.test", 443); err == nil || conn != nil {
			t.Fatalf("DialContext = (%v, %v), want error", conn, err)
		}
		if calls != 1 {
			t.Fatalf("dial attempts = %d, want 1", calls)
		}
	})

	t.Run("rejects private and mixed resolutions without dialing", func(t *testing.T) {
		p := NewPolicy(nil)
		p.resolve = mapLookup(map[string][]string{
			"mixed.test":  {"93.184.216.34", "10.0.0.1"},
			"mapped.test": {"::ffff:8.8.8.8"},
			"loop.test":   {"127.0.0.1"},
		})
		dialCalled := false
		p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			dialCalled = true
			return nil, errors.New("must not dial")
		}
		for _, host := range []string{"mixed.test", "mapped.test", "loop.test", "127.0.0.1", "::1", "10.0.0.1"} {
			if conn, err := p.DialContext(ctx, "ntfy", host, 443); err == nil || conn != nil {
				t.Fatalf("DialContext(%q) = (%v, %v), want rejection", host, conn, err)
			}
		}
		if dialCalled {
			t.Fatal("dial callback was invoked for a rejected target")
		}
	})

	t.Run("allowlisted private target dials resolved IP", func(t *testing.T) {
		entries := []bootstrap.AllowEntry{{Service: "ntfy", Host: "allow.test", Port: 9000}}
		p := NewPolicy(func() []bootstrap.AllowEntry { return entries })
		p.resolve = mapLookup(map[string][]string{"allow.test": {"10.1.2.3"}})
		var calls []string
		p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			calls = append(calls, address)
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		}
		conn, err := p.DialContext(ctx, "ntfy", "allow.test", 9000)
		if err != nil {
			t.Fatalf("allowlisted DialContext: %v", err)
		}
		_ = conn.Close()
		if len(calls) != 1 || calls[0] != "10.1.2.3:9000" {
			t.Fatalf("dial calls = %v, want [10.1.2.3:9000]", calls)
		}
		calls = nil
		for _, tc := range []struct {
			service, host string
			port          int
		}{
			{"webhook", "allow.test", 9000},
			{"ntfy", "allow.test", 9001},
			{"ntfy", "127.0.0.1", 9000},
		} {
			if conn, err := p.DialContext(ctx, tc.service, tc.host, tc.port); err == nil || conn != nil {
				t.Fatalf("DialContext(%+v) unexpectedly succeeded", tc)
			}
		}
		if len(calls) != 0 {
			t.Fatalf("dial called for non-allowlisted tuple: %v", calls)
		}
	})

	t.Run("invalid inputs and context cancellation", func(t *testing.T) {
		p := NewPolicy(nil)
		p.resolve = mapLookup(map[string][]string{"public.test": {"93.184.216.34"}})
		dialCalled := false
		p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			dialCalled = true
			return nil, errors.New("must not dial")
		}
		for _, port := range []int{0, -1, 65536} {
			if _, err := p.DialContext(ctx, "ntfy", "public.test", port); err == nil {
				t.Fatalf("DialContext accepted port %d", port)
			}
		}
		if _, err := p.DialContext(ctx, "ntfy", "bad host", 443); err == nil {
			t.Fatal("DialContext accepted invalid host")
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := p.DialContext(canceled, "ntfy", "public.test", 443); !errors.Is(err, context.Canceled) {
			t.Fatalf("DialContext canceled context = %v, want context.Canceled", err)
		}
		if dialCalled {
			t.Fatal("dial called for invalid input")
		}
	})

	t.Run("rejects resolver errors, empty results and invalid addresses", func(t *testing.T) {
		p := NewPolicy(nil)
		p.resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "err.test":
				return nil, errors.New("dns failure")
			case "empty.test":
				return nil, nil
			case "invalid.test":
				return []netip.Addr{{}}, nil
			}
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		for _, host := range []string{"err.test", "empty.test", "invalid.test"} {
			if _, err := p.DialContext(ctx, "ntfy", host, 443); err == nil {
				t.Fatalf("DialContext(%q) unexpectedly succeeded", host)
			}
		}
	})
}

func TestHTTPClientAllowlistedLocalRoundTrip(t *testing.T) {
	var okHits atomic.Int32
	var hopHits atomic.Int32
	var nextHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			okHits.Add(1)
			_, _ = io.WriteString(w, "hello")
		case "/hop":
			hopHits.Add(1)
			http.Redirect(w, r, "/next", http.StatusFound)
		case "/next":
			nextHits.Add(1)
			_, _ = io.WriteString(w, "followed")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse server port: %v", err)
	}

	entries := []bootstrap.AllowEntry{{Service: "ntfy", Host: "127.0.0.1", Port: port}}
	p := NewPolicy(func() []bootstrap.AllowEntry { return entries })
	const timeout = 5 * time.Second
	client := p.HTTPClient("ntfy", timeout)

	if client.Jar != nil {
		t.Fatal("HTTPClient has a cookie jar")
	}
	if client.Timeout != timeout {
		t.Fatalf("client.Timeout = %v, want %v", client.Timeout, timeout)
	}
	if err := client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect = %v, want http.ErrUseLastResponse", err)
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("HTTPClient transport type = %T, want *http.Transport", client.Transport)
	}
	if transport.Proxy != nil {
		t.Fatal("HTTPClient transport uses a proxy")
	}
	if transport.TLSClientConfig == nil || transport.TLSClientConfig.InsecureSkipVerify ||
		transport.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("unexpected TLS config: %+v", transport.TLSClientConfig)
	}
	if transport.TLSHandshakeTimeout <= 0 || transport.ResponseHeaderTimeout <= 0 || transport.IdleConnTimeout <= 0 {
		t.Fatalf("transport timeouts are not bounded: %+v", transport)
	}

	resp, err := client.Get(srv.URL + "/ok")
	if err != nil {
		t.Fatalf("allowlisted GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "hello" {
		t.Fatalf("GET /ok = status %d body %q", resp.StatusCode, body)
	}

	resp, err = client.Get(srv.URL + "/hop")
	if err != nil {
		t.Fatalf("redirecting GET returned error: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("redirect response status = %d, want 302", resp.StatusCode)
	}
	if hopHits.Load() != 1 || nextHits.Load() != 0 {
		t.Fatalf("redirect was followed: /hop hits=%d /next hits=%d", hopHits.Load(), nextHits.Load())
	}

	before := okHits.Load()
	wrongService := p.HTTPClient("webhook", timeout)
	if resp, err := wrongService.Get(srv.URL + "/ok"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("client for non-allowlisted service reached the server")
	}
	if okHits.Load() != before {
		t.Fatal("non-allowlisted service request reached the handler")
	}

	client.CloseIdleConnections()
	entries = nil
	if resp, err := client.Get(srv.URL + "/ok"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("client reached the server after allowlist removal")
	}
	if okHits.Load() != before {
		t.Fatal("request reached the handler after allowlist removal")
	}
}

func TestHTTPClientIgnoresEnvironmentProxy(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "direct")
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("https_proxy", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	p := NewPolicy(func() []bootstrap.AllowEntry {
		return []bootstrap.AllowEntry{{Service: "webhook", Host: "127.0.0.1", Port: port}}
	})
	client := p.HTTPClient("webhook", 5*time.Second)
	resp, err := client.Get(srv.URL + "/direct")
	if err != nil {
		t.Fatalf("GET with proxy environment set: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "direct" || hits.Load() != 1 {
		t.Fatalf("unexpected response %q, hits=%d", body, hits.Load())
	}
}

func TestHTTPClientTimeoutIsEnforced(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(200 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "late")
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	p := NewPolicy(func() []bootstrap.AllowEntry {
		return []bootstrap.AllowEntry{{Service: "ntfy", Host: "127.0.0.1", Port: port}}
	})
	client := p.HTTPClient("ntfy", 30*time.Millisecond)
	start := time.Now()
	resp, err := client.Get(srv.URL + "/slow")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("client.GET unexpectedly succeeded past its timeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}

	for _, timeout := range []time.Duration{0, -time.Second} {
		c := p.HTTPClient("ntfy", timeout)
		if c.Timeout <= 0 || c.Timeout == timeout {
			t.Fatalf("HTTPClient timeout %v was not replaced by a bounded default: %v", timeout, c.Timeout)
		}
	}
}

func TestPublicHTTPSClientRejectsBeforeDialing(t *testing.T) {
	allow := func() []bootstrap.AllowEntry {
		return []bootstrap.AllowEntry{
			{Service: "ntfy", Host: "private.test", Port: 443},
			{Service: "unsubscribe", Host: "private.test", Port: 443},
		}
	}
	p := NewPolicy(allow)
	p.resolve = mapLookup(map[string][]string{
		"private.test": {"10.0.0.1"},
		"mixed.test":   {"93.184.216.34", "127.0.0.1"},
		"loop.test":    {"127.0.0.1"},
		"public.test":  {"93.184.216.34"},
	})
	dialCalled := false
	p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		dialCalled = true
		return nil, errors.New("must not dial")
	}
	client := p.PublicHTTPSClient(2 * time.Second)
	if client.Jar != nil {
		t.Fatal("PublicHTTPSClient has a cookie jar")
	}
	if err := client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("PublicHTTPSClient CheckRedirect = %v", err)
	}
	rt, ok := client.Transport.(*publicHTTPSRoundTripper)
	if !ok {
		t.Fatalf("PublicHTTPSClient transport type = %T", client.Transport)
	}
	if rt.base.Proxy != nil {
		t.Fatal("PublicHTTPSClient transport uses a proxy")
	}
	if rt.base.TLSClientConfig == nil || rt.base.TLSClientConfig.InsecureSkipVerify ||
		rt.base.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.Fatalf("unexpected public TLS config: %+v", rt.base.TLSClientConfig)
	}

	rejected := []string{
		"http://public.test/",
		"https://public.test:8443/",
		"https://public.test:80/",
		"https://user:pass@public.test/",
		"https://user@public.test/",
		"https://public.test/#fragment",
		"https://public.test/#",
		"https://127.0.0.1/",
		"https://[::1]/",
		"https://localhost/",
		"https://private.test/",
		"https://mixed.test/",
		"https://loop.test/",
		"https://unknown.test/",
		"https://[fe80::1%25eth0]/",
	}
	for _, raw := range rejected {
		req, err := http.NewRequest(http.MethodPost, raw, strings.NewReader("data"))
		if err != nil {
			continue
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("PublicHTTPSClient accepted %q", raw)
		}
		if resp != nil {
			t.Fatalf("PublicHTTPSClient returned a response for rejected URL %q", raw)
		}
	}
	// Also reject a fragment set directly on the request URL.
	req, _ := http.NewRequest(http.MethodPost, "https://public.test/", strings.NewReader("data"))
	req.URL.Fragment = "frag"
	if resp, err := client.Do(req); err == nil || resp != nil {
		t.Fatalf("PublicHTTPSClient accepted URL with fragment: resp=%v err=%v", resp, err)
	}
	// A public URL reaches the dial callback, which is configured here to fail.
	req, _ = http.NewRequest(http.MethodPost, "https://public.test/", strings.NewReader("data"))
	if resp, err := client.Do(req); err == nil || resp != nil {
		t.Fatalf("expected injected dial failure, got resp=%v err=%v", resp, err)
	}
	if !dialCalled {
		t.Fatal("valid public URL did not reach the dial callback")
	}
}

func TestPublicHTTPSClientTLSRoundTripPreservesSNIAndPinsIP(t *testing.T) {
	srv, roots := newTLSServerForHost(t, "public.test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo":
			if r.TLS == nil {
				http.Error(w, "not TLS", http.StatusInternalServerError)
				return
			}
			if got := r.TLS.ServerName; got != "public.test" {
				http.Error(w, "unexpected SNI "+got, http.StatusBadRequest)
				return
			}
			if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" ||
				r.Header.Get("Referer") != "" || r.Header.Get("Proxy-Authorization") != "" {
				http.Error(w, "sensitive header reached server", http.StatusBadRequest)
				return
			}
			body, _ := io.ReadAll(r.Body)
			if r.Method != http.MethodPost || string(body) != "List-Unsubscribe=One-Click" {
				http.Error(w, "unexpected request", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "accepted")
		case "/redirect":
			http.Redirect(w, r, "/echo", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))

	p := NewPolicy(func() []bootstrap.AllowEntry {
		// Public HTTPS client must never consult or honor this allowlist.
		return []bootstrap.AllowEntry{{Service: "unsubscribe", Host: "public.test", Port: 443}}
	})
	p.resolve = mapLookup(map[string][]string{
		"public.test": {"93.184.216.34"},
	})
	localAddr := srv.Listener.Addr().String()
	var mu sync.Mutex
	var dialCalls []string
	p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		mu.Lock()
		dialCalls = append(dialCalls, network+" "+address)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, network, localAddr)
	}

	client := p.PublicHTTPSClient(5 * time.Second)
	rt, ok := client.Transport.(*publicHTTPSRoundTripper)
	if !ok {
		t.Fatalf("transport type = %T", client.Transport)
	}
	rt.base.TLSClientConfig.RootCAs = roots

	req, err := http.NewRequest(http.MethodPost, "https://public.test/echo", strings.NewReader("List-Unsubscribe=One-Click"))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// These must be stripped before reaching the sender-controlled endpoint.
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Proxy-Authorization", "Basic secret")
	req.Header.Set("Referer", "https://mail.example.test/reader")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("PublicHTTPSClient.Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "accepted" {
		t.Fatalf("response = status %d body %q", resp.StatusCode, body)
	}
	if req.Header.Get("Cookie") == "" {
		t.Fatal("RoundTrip mutated the caller's request headers")
	}

	mu.Lock()
	if len(dialCalls) != 1 || dialCalls[0] != "tcp 93.184.216.34:443" {
		mu.Unlock()
		t.Fatalf("dial calls = %v, want pinned public IP on port 443", dialCalls)
	}
	dialCalls = nil
	mu.Unlock()

	// Redirect responses are returned without following them.
	client.CloseIdleConnections()
	req, err = http.NewRequest(http.MethodPost, "https://public.test/redirect", strings.NewReader("List-Unsubscribe=One-Click"))
	if err != nil {
		t.Fatalf("NewRequest redirect: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("redirect request returned error: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("redirect response status = %d, want 302", resp.StatusCode)
	}
	mu.Lock()
	if len(dialCalls) != 1 || dialCalls[0] != "tcp 93.184.216.34:443" {
		mu.Unlock()
		t.Fatalf("redirect was followed or dialed differently: %v", dialCalls)
	}
	mu.Unlock()

	// Explicit :443 is accepted and explicit other ports are rejected.
	req, err = http.NewRequest(http.MethodPost, "https://public.test:443/echo", strings.NewReader("List-Unsubscribe=One-Click"))
	if err != nil {
		t.Fatalf("NewRequest explicit 443: %v", err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("explicit :443 request: %v", err)
	}
	_ = resp.Body.Close()

	if _, err := client.Get("https://public.test:444/echo"); err == nil {
		t.Fatal("PublicHTTPSClient accepted port 444")
	}
}

func TestPublicHTTPSClientTimeoutDefaultsAndDefaultsAreBounded(t *testing.T) {
	p := NewPolicy(nil)
	for _, timeout := range []time.Duration{0, -5 * time.Second} {
		client := p.PublicHTTPSClient(timeout)
		if client.Timeout <= 0 || client.Timeout == timeout {
			t.Fatalf("timeout %v not replaced by bounded default: %v", timeout, client.Timeout)
		}
		if client.Timeout != defaultHTTPTimeout {
			t.Fatalf("default timeout = %v, want %v", client.Timeout, defaultHTTPTimeout)
		}
		rt, ok := client.Transport.(*publicHTTPSRoundTripper)
		if !ok {
			t.Fatalf("transport type = %T", client.Transport)
		}
		if rt.base.TLSHandshakeTimeout <= 0 || rt.base.TLSHandshakeTimeout > maxTLSHandshakeTimeout {
			t.Fatalf("TLS handshake timeout = %v, want (0, %v]", rt.base.TLSHandshakeTimeout, maxTLSHandshakeTimeout)
		}
		if rt.base.ResponseHeaderTimeout <= 0 {
			t.Fatalf("response header timeout = %v", rt.base.ResponseHeaderTimeout)
		}
		if rt.base.TLSClientConfig == nil || rt.base.TLSClientConfig.InsecureSkipVerify {
			t.Fatalf("TLS verification disabled: %+v", rt.base.TLSClientConfig)
		}
	}
	positive := p.PublicHTTPSClient(2500 * time.Millisecond)
	if positive.Timeout != 2500*time.Millisecond {
		t.Fatalf("positive timeout changed to %v", positive.Timeout)
	}
}

// newTLSServerForHost starts an HTTP server with a certificate valid for host,
// signed by a fresh test CA returned in a root pool.
func newTLSServerForHost(t *testing.T, host string, handler http.Handler) (*httptest.Server, *x509.CertPool) {
	t.Helper()
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "outbound test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf certificate: %v", err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{leafDER, caDER},
			PrivateKey:  leafKey,
		}},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	return srv, roots
}

func TestValidatePublicHTTPSURLDoesNotMutateOrResolve(t *testing.T) {
	// The validator is syntactic; it must accept a private literal and let the
	// client's resolution/dial checks reject it. This guards against callers
	// assuming URL validation alone grants network access.
	host, err := ValidatePublicHTTPSURL("https://127.0.0.1:443/path")
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("ValidatePublicHTTPSURL private literal = (%q, %v)", host, err)
	}
}

func TestPolicyNilAllowlistAndNilContext(t *testing.T) {
	p := NewPolicy(nil)
	p.resolve = mapLookup(map[string][]string{"public.test": {"93.184.216.34"}})
	if err := p.CheckHost(nil, "ntfy", "public.test", 443); err != nil {
		t.Fatalf("CheckHost with nil context: %v", err)
	}
	p.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if ctx == nil {
			t.Error("dial received nil context")
		}
		return nil, errors.New("simulated dial failure")
	}
	conn, err := p.DialContext(nil, "ntfy", "public.test", 443)
	if conn != nil {
		_ = conn.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "simulated dial failure") {
		t.Fatalf("DialContext with nil context = (%v, %v), want simulated dial failure", conn, err)
	}
}

func TestStripSensitiveHeaders(t *testing.T) {
	h := http.Header{}
	h.Set("Cookie", "a=b")
	h.Set("Cookie2", "c=d")
	h.Set("Authorization", "Bearer x")
	h.Set("Proxy-Authorization", "Basic y")
	h.Set("Referer", "https://mail.example/")
	h.Set("Content-Type", "application/x-www-form-urlencoded")
	h.Set("User-Agent", "mail-test")
	h["cookie"] = []string{"lower=case"}
	h["authorization"] = []string{"Bearer lower"}
	stripSensitiveHeaders(h)
	for _, name := range []string{"Cookie", "Cookie2", "Authorization", "Proxy-Authorization", "Referer"} {
		if got := h.Get(name); got != "" {
			t.Fatalf("header %s not stripped: %q", name, got)
		}
	}
	if len(h["cookie"]) != 0 || len(h["authorization"]) != 0 {
		t.Fatal("lowercase sensitive header keys were not stripped")
	}
	if h.Get("Content-Type") == "" || h.Get("User-Agent") == "" {
		t.Fatal("non-sensitive headers were stripped")
	}
	stripSensitiveHeaders(nil)
}
