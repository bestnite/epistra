// Package outbound provides SSRF-safe dialing and HTTP clients for
// owner-configured notification and mail endpoints, plus the isolated
// public-HTTPS client used for one-click unsubscribe submissions.
package outbound

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/idna"

	"mail/internal/bootstrap"
)

const (
	defaultHTTPTimeout     = 30 * time.Second
	publicHTTPSPort        = 443
	maxTLSHandshakeTimeout = 10 * time.Second
)

type lookupFunc func(ctx context.Context, host string) ([]netip.Addr, error)
type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Policy enforces outbound address rules. Private or special-use addresses are
// refused unless the exact (service, host, port) tuple is present in the
// live allowlist callback. Each resolution is validated and the connection is
// made to a validated IP rather than re-resolving the hostname.
type Policy struct {
	allow   func() []bootstrap.AllowEntry
	resolve lookupFunc
	dial    dialFunc
}

// NewPolicy constructs a Policy backed by the current allowlist returned by
// allow. The callback is consulted for every check or dial so web-managed
// allowlist changes apply without rebuilding clients.
func NewPolicy(allow func() []bootstrap.AllowEntry) *Policy {
	return &Policy{allow: allow}
}

// blockedPrefixes lists IPv4 and IPv6 ranges that must never be treated as
// public destinations. Some are already covered by netip helpers; keeping the
// full explicit set makes the policy auditable and future-proof.
var blockedPrefixes = mustPrefixes(
	// IPv4
	"0.0.0.0/8",          // "this network" / unspecified
	"10.0.0.0/8",         // private
	"100.64.0.0/10",      // carrier-grade NAT
	"127.0.0.0/8",        // loopback
	"169.254.0.0/16",     // link-local
	"172.16.0.0/12",      // private
	"192.0.0.0/24",       // IETF protocol assignments
	"192.0.2.0/24",       // documentation
	"192.31.196.0/24",    // AS112
	"192.52.193.0/24",    // AMT
	"192.88.99.0/24",     // deprecated 6to4 relay
	"192.168.0.0/16",     // private
	"192.175.48.0/24",    // AS112 direct delegation
	"198.18.0.0/15",      // benchmarking
	"198.51.100.0/24",    // documentation
	"203.0.113.0/24",     // documentation
	"224.0.0.0/4",        // multicast
	"240.0.0.0/4",        // reserved, including broadcast
	"255.255.255.255/32", // limited broadcast

	// IPv6
	"::/96",           // unspecified, loopback and deprecated IPv4-compatible
	"::ffff:0:0/96",   // IPv4-mapped IPv6
	"::ffff:0:0:0/96", // IPv4-translated IPv6
	"64:ff9b::/96",    // well-known NAT64 prefix
	"64:ff9b:1::/48",  // local-use NAT64 prefix
	"100::/64",        // discard-only
	"2001::/23",       // IETF protocol assignments, Teredo, benchmarking, ORCHID
	"2001:db8::/32",   // documentation
	"2002::/16",       // 6to4
	"3fff::/20",       // documentation (RFC 9637)
	"fc00::/7",        // unique local
	"fe80::/10",       // link-local
	"fec0::/10",       // deprecated site-local
	"ff00::/8",        // multicast
)

func mustPrefixes(values ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(values))
	for _, v := range values {
		out = append(out, netip.MustParsePrefix(v))
	}
	return out
}

// IsPublicIP reports whether ip is a globally routable unicast address suitable
// for an outbound public-internet connection. Loopback, private, link-local,
// multicast, unspecified, CGNAT, documentation, benchmarking, reserved,
// IPv4-mapped IPv6 and zoned addresses are rejected.
func IsPublicIP(ip netip.Addr) bool {
	if !ip.IsValid() || ip.Zone() != "" || ip.Is4In6() {
		return false
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

// CheckHost resolves host and verifies every resolved address is public. The
// address check is skipped only when the exact (service, host, port) tuple is
// in the current allowlist.
func (p *Policy) CheckHost(ctx context.Context, service, host string, port int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("outbound: invalid port %d", port)
	}
	canonical, err := canonicalHost(host)
	if err != nil {
		return fmt.Errorf("outbound: invalid host: %w", err)
	}
	addrs, err := p.resolveHost(ctx, canonical)
	if err != nil {
		return fmt.Errorf("outbound: resolve %q: %w", canonical, err)
	}
	if p.isAllowlisted(service, canonical, port) {
		return nil
	}
	for _, addr := range addrs {
		if !IsPublicIP(addr) {
			return fmt.Errorf("outbound: target %q resolves to a non-public address", canonical)
		}
	}
	return nil
}

// DialContext resolves host, validates every resolved address under the same
// public/allowlist policy as CheckHost, and dials a validated IP. A private
// result is rejected before any connection is attempted.
func (p *Policy) DialContext(ctx context.Context, service, host string, port int) (net.Conn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("outbound: invalid port %d", port)
	}
	canonical, err := canonicalHost(host)
	if err != nil {
		return nil, fmt.Errorf("outbound: invalid host: %w", err)
	}
	addrs, err := p.resolveHost(ctx, canonical)
	if err != nil {
		return nil, fmt.Errorf("outbound: resolve %q: %w", canonical, err)
	}
	if !p.isAllowlisted(service, canonical, port) {
		for _, addr := range addrs {
			if !IsPublicIP(addr) {
				return nil, fmt.Errorf("outbound: target %q resolves to a non-public address", canonical)
			}
		}
	}
	return p.dialAddrs(ctx, addrs, port, canonical)
}

// HTTPClient returns a client for service with redirects disabled, no proxy,
// no cookie jar and TLS verification enabled. Every dial re-resolves the target
// and applies the Policy, including the live private allowlist.
func (p *Policy) HTTPClient(service string, timeout time.Duration) *http.Client {
	effective := effectiveTimeout(timeout)
	transport := newTransport(effective, func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := splitDialAddress(address)
		if err != nil {
			return nil, err
		}
		return p.DialContext(ctx, service, host, port)
	})
	return &http.Client{
		Transport:     transport,
		CheckRedirect: noRedirects,
		Timeout:       effective,
		Jar:           nil,
	}
}

// PublicHTTPSClient returns an isolated client for one-click unsubscribe
// submissions and similar server-side public HTTPS requests. It accepts only
// https URLs without credentials on port 443, never uses the private allowlist,
// rejects non-public resolved addresses, pins the connection to a validated IP,
// preserves the URL hostname for TLS verification/SNI, and disables redirects,
// proxies, cookies and credential/referrer headers.
func (p *Policy) PublicHTTPSClient(timeout time.Duration) *http.Client {
	effective := effectiveTimeout(timeout)
	transport := newTransport(effective, func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := splitDialAddress(address)
		if err != nil {
			return nil, err
		}
		if port != publicHTTPSPort {
			return nil, fmt.Errorf("outbound: public HTTPS client requires port %d", publicHTTPSPort)
		}
		canonical, err := normalizeURLHost(host)
		if err != nil {
			return nil, fmt.Errorf("outbound: invalid host: %w", err)
		}
		addrs, err := p.resolveHost(ctx, canonical)
		if err != nil {
			return nil, fmt.Errorf("outbound: resolve %q: %w", canonical, err)
		}
		for _, addr := range addrs {
			if !IsPublicIP(addr) {
				return nil, fmt.Errorf("outbound: target %q resolves to a non-public address", canonical)
			}
		}
		return p.dialAddrs(ctx, addrs, publicHTTPSPort, canonical)
	})
	return &http.Client{
		Transport:     &publicHTTPSRoundTripper{base: transport},
		CheckRedirect: noRedirects,
		Timeout:       effective,
		Jar:           nil,
	}
}

func noRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func effectiveTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return defaultHTTPTimeout
	}
	return timeout
}

func newTransport(timeout time.Duration, dial func(context.Context, string, string) (net.Conn, error)) *http.Transport {
	tlsTimeout := timeout
	if tlsTimeout > maxTLSHandshakeTimeout {
		tlsTimeout = maxTLSHandshakeTimeout
	}
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           dial,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: false},
		TLSHandshakeTimeout:   tlsTimeout,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: time.Second,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
	}
}

// publicHTTPSRoundTripper enforces URL-level rules before the underlying
// transport can dial or add any implicit state.
type publicHTTPSRoundTripper struct {
	base *http.Transport
}

func (rt *publicHTTPSRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, errors.New("outbound: request has no URL")
	}
	if _, err := validateParsedPublicHTTPSURL(req.URL); err != nil {
		return nil, err
	}
	safe := req.Clone(req.Context())
	stripSensitiveHeaders(safe.Header)
	return rt.base.RoundTrip(safe)
}

// CloseIdleConnections delegates to the wrapped transport so callers can close
// pooled connections through http.Client.CloseIdleConnections.
func (rt *publicHTTPSRoundTripper) CloseIdleConnections() {
	if rt.base != nil {
		rt.base.CloseIdleConnections()
	}
}

func stripSensitiveHeaders(h http.Header) {
	if h == nil {
		return
	}
	for name := range h {
		switch {
		case strings.EqualFold(name, "Cookie"),
			strings.EqualFold(name, "Cookie2"),
			strings.EqualFold(name, "Authorization"),
			strings.EqualFold(name, "Proxy-Authorization"),
			strings.EqualFold(name, "Referer"):
			delete(h, name)
		}
	}
}

// ValidatePublicHTTPSURL validates raw as an absolute public-HTTPS-style URL:
// the https scheme, no userinfo, an empty or 443 port, a valid host, and no
// fragment, whitespace or control characters. It returns the normalized
// hostname (lowercase ASCII/IDNA, no trailing dot, canonical IP literal).
// Public-address resolution is enforced by PublicHTTPSClient at connect time.
func ValidatePublicHTTPSURL(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("outbound: URL is empty")
	}
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", errors.New("outbound: URL contains forbidden whitespace or control characters")
		}
		if r == '\\' {
			return "", errors.New("outbound: URL must not contain backslashes")
		}
	}
	if strings.Contains(raw, "#") {
		return "", errors.New("outbound: URL must not contain a fragment")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("outbound: invalid URL: %w", err)
	}
	return validateParsedPublicHTTPSURL(u)
}

func validateParsedPublicHTTPSURL(u *url.URL) (string, error) {
	if u == nil {
		return "", errors.New("outbound: URL is nil")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", errors.New("outbound: URL must use https")
	}
	if u.Opaque != "" {
		return "", errors.New("outbound: opaque URL is not allowed")
	}
	if u.User != nil {
		return "", errors.New("outbound: URL credentials are not allowed")
	}
	if u.Fragment != "" || u.RawFragment != "" {
		return "", errors.New("outbound: URL must not contain a fragment")
	}
	for _, part := range []string{u.Scheme, u.Host, u.Path, u.RawPath, u.RawQuery} {
		if containsControl(part) {
			return "", errors.New("outbound: URL contains forbidden control characters")
		}
		if strings.ContainsRune(part, '\\') {
			return "", errors.New("outbound: URL must not contain backslashes")
		}
	}
	if containsSpaceOrControl(u.Host) {
		return "", errors.New("outbound: invalid host")
	}
	return splitAndNormalizeURLHostPort(u.Host)
}

func containsControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func containsSpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func splitAndNormalizeURLHostPort(hostport string) (string, error) {
	if hostport == "" {
		return "", errors.New("outbound: URL host is empty")
	}
	if containsSpaceOrControl(hostport) {
		return "", errors.New("outbound: invalid host")
	}
	var hostname string
	if strings.HasPrefix(hostport, "[") {
		end := strings.IndexByte(hostport, ']')
		if end < 0 || end == 1 {
			return "", errors.New("outbound: invalid IPv6 host")
		}
		literal := hostport[1:end]
		rest := hostport[end+1:]
		if strings.ContainsAny(literal, "[]") || strings.ContainsAny(rest, "[]") {
			return "", errors.New("outbound: invalid host")
		}
		addr, err := netip.ParseAddr(literal)
		if err != nil || !addr.Is6() {
			return "", errors.New("outbound: brackets are only valid for IPv6 literals")
		}
		switch rest {
		case "":
		case ":443":
		default:
			return "", errors.New("outbound: URL port must be empty or 443")
		}
		hostname = literal
	} else {
		if strings.ContainsAny(hostport, "[]") {
			return "", errors.New("outbound: invalid host")
		}
		if strings.Count(hostport, ":") > 1 {
			return "", errors.New("outbound: invalid host")
		}
		if idx := strings.IndexByte(hostport, ':'); idx >= 0 {
			hostname = hostport[:idx]
			if hostport[idx+1:] != "443" {
				return "", errors.New("outbound: URL port must be empty or 443")
			}
		} else {
			hostname = hostport
		}
	}
	if hostname == "" {
		return "", errors.New("outbound: URL host is empty")
	}
	return normalizeURLHost(hostname)
}

func normalizeURLHost(host string) (string, error) {
	normalized, err := normalizeHost(host, false)
	if err != nil {
		return "", err
	}
	if addr, err := netip.ParseAddr(normalized); err == nil && addr.Zone() != "" {
		return "", errors.New("outbound: IPv6 zones are not allowed")
	}
	return normalized, nil
}

func canonicalHost(host string) (string, error) {
	return normalizeHost(host, true)
}

// normalizeHost validates a hostname or IP literal and returns its canonical
// form. ASCII hostnames are lowercased; internationalized names are converted
// through IDNA Lookup. A single trailing dot is removed. Numeric-only dotted
// names that are not valid IP literals are rejected to avoid ambiguous IPv4
// interpretations.
func normalizeHost(host string, allowUnderscore bool) (string, error) {
	if host == "" {
		return "", errors.New("host is empty")
	}
	for _, r := range host {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", errors.New("host contains whitespace or control characters")
		}
	}
	if strings.HasPrefix(host, "[") || strings.HasSuffix(host, "]") {
		if len(host) < 2 || host[0] != '[' || host[len(host)-1] != ']' {
			return "", errors.New("invalid bracketed host")
		}
		inner := host[1 : len(host)-1]
		if strings.ContainsAny(inner, "[]") {
			return "", errors.New("invalid host")
		}
		addr, err := netip.ParseAddr(inner)
		if err != nil || !addr.Is6() {
			return "", errors.New("invalid IPv6 literal")
		}
		if err := validateZone(addr); err != nil {
			return "", err
		}
		return addr.String(), nil
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if err := validateZone(addr); err != nil {
			return "", err
		}
		return addr.String(), nil
	}
	if strings.ContainsAny(host, ":/\\@?#[]%") {
		return "", errors.New("invalid host")
	}
	if strings.HasSuffix(host, ".") {
		host = host[:len(host)-1]
		if host == "" {
			return "", errors.New("invalid host")
		}
	}
	var ascii string
	asciiInput := true
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			asciiInput = false
			break
		}
	}
	if asciiInput {
		ascii = strings.ToLower(host)
	} else {
		converted, err := idna.Lookup.ToASCII(host)
		if err != nil {
			return "", errors.New("invalid internationalized host")
		}
		ascii = strings.ToLower(converted)
	}
	if len(ascii) == 0 || len(ascii) > 253 {
		return "", errors.New("invalid host length")
	}
	labels := strings.Split(ascii, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return "", errors.New("invalid host label")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("invalid host label")
		}
		for _, c := range label {
			switch {
			case c >= 'a' && c <= 'z':
			case c >= '0' && c <= '9':
			case c == '-' || (c == '_' && allowUnderscore):
			default:
				return "", errors.New("invalid host character")
			}
		}
	}
	allNumeric := true
	for _, label := range labels {
		if !isNumericIPLabel(label) {
			allNumeric = false
			break
		}
	}
	if allNumeric {
		return "", errors.New("ambiguous numeric host")
	}
	return ascii, nil
}

// isNumericIPLabel reports whether an ASCII (lowercase) label could be
// interpreted as part of an IPv4 address by a browser, including decimal
// components and legacy hexadecimal (0x...) components.
func isNumericIPLabel(label string) bool {
	if strings.HasPrefix(label, "0x") {
		rest := label[2:]
		if rest == "" {
			return false
		}
		for i := 0; i < len(rest); i++ {
			c := rest[i]
			if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(label); i++ {
		if label[i] < '0' || label[i] > '9' {
			return false
		}
	}
	return true
}

func validateZone(addr netip.Addr) error {
	zone := addr.Zone()
	if zone == "" {
		return nil
	}
	for _, r := range zone {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-') {
			return errors.New("invalid IPv6 zone")
		}
	}
	return nil
}

func (p *Policy) isAllowlisted(service, host string, port int) bool {
	if p == nil || p.allow == nil {
		return false
	}
	for _, entry := range p.allow() {
		if entry.Service != service || entry.Port != port {
			continue
		}
		entryHost, err := canonicalHost(entry.Host)
		if err != nil {
			continue
		}
		if entryHost == host {
			return true
		}
	}
	return false
}

func (p *Policy) resolveHost(ctx context.Context, host string) ([]netip.Addr, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{addr}, nil
	}
	var addrs []netip.Addr
	var err error
	if p != nil && p.resolve != nil {
		addrs, err = p.resolve(ctx, host)
	} else {
		addrs, err = net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, errors.New("no addresses returned")
	}
	seen := make(map[netip.Addr]struct{}, len(addrs))
	out := make([]netip.Addr, 0, len(addrs))
	for _, addr := range addrs {
		if !addr.IsValid() {
			return nil, errors.New("resolver returned an invalid address")
		}
		if _, ok := seen[addr]; ok {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out, nil
}

func (p *Policy) dialAddrs(ctx context.Context, addrs []netip.Addr, port int, host string) (net.Conn, error) {
	var lastErr error
	for _, addr := range addrs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		target := net.JoinHostPort(addr.String(), strconv.Itoa(port))
		conn, err := p.dialAddress(ctx, "tcp", target)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no validated addresses")
	}
	return nil, fmt.Errorf("outbound: dial %q: %w", host, lastErr)
}

func (p *Policy) dialAddress(ctx context.Context, network, address string) (net.Conn, error) {
	if p != nil && p.dial != nil {
		return p.dial(ctx, network, address)
	}
	dialer := &net.Dialer{Timeout: defaultHTTPTimeout, KeepAlive: 30 * time.Second}
	return dialer.DialContext(ctx, network, address)
}

func splitDialAddress(address string) (host string, port int, err error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return "", 0, fmt.Errorf("outbound: invalid dial address: %w", err)
	}
	port, err = strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, errors.New("outbound: invalid dial port")
	}
	return host, port, nil
}
