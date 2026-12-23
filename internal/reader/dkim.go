package reader

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/emersion/go-msgauth/dkim"

	"mail/internal/domain"
	"mail/internal/settings"
)

// DefaultDKIMVerify verifies DKIM signatures on raw using go-msgauth. DNS TXT
// lookups run under the supplied context; no other network access occurs.
func DefaultDKIMVerify(ctx context.Context, raw []byte) ([]DKIMSignature, error) {
	return verifyDKIM(ctx, raw, func(ctx context.Context, domain string) ([]string, error) {
		return net.DefaultResolver.LookupTXT(ctx, domain)
	})
}

func verifyDKIM(ctx context.Context, raw []byte, lookupTXT func(context.Context, string) ([]string, error)) ([]DKIMSignature, error) {
	verifs, err := dkim.VerifyWithOptions(bytes.NewReader(raw), &dkim.VerifyOptions{
		LookupTXT: func(domain string) ([]string, error) {
			return lookupTXT(ctx, domain)
		},
		MaxVerifications: 8,
	})
	if err != nil {
		return nil, err
	}
	out := make([]DKIMSignature, 0, len(verifs))
	for _, v := range verifs {
		out = append(out, DKIMSignature{
			Domain:     v.Domain,
			HeaderKeys: append([]string(nil), v.HeaderKeys...),
			Err:        v.Err,
		})
	}
	return out, nil
}

// hasHeaderKey reports whether DKIM h= covered name (case-insensitive).
func hasHeaderKey(keys []string, name string) bool {
	for _, k := range keys {
		if strings.EqualFold(strings.TrimSpace(k), name) {
			return true
		}
	}
	return false
}

// senderAuthEvidence reports whether raw carries at least one valid DKIM
// signature whose signing domain aligns with the From domain. It is called
// lazily only when a sender-based allow/grant needs authentication evidence.
func (s *Service) senderAuthEvidence(ctx context.Context, lm *loadedMessage) bool {
	if lm == nil || lm.parsed == nil || lm.parsed.From == nil || s.cfg.DKIMVerify == nil {
		return false
	}
	if lm.prefetching && lm.partial && len(lm.attachments) > 0 {
		// DKIM covers the complete MIME body; a reduced prefetch with omitted
		// attachment payloads cannot provide valid evidence without downloading
		// those payloads. A body-only partial message has no omitted
		// attachments, so verificationRaw can safely fetch its original raw
		// MIME on demand.
		return false
	}
	fromDomain := domain.DomainOfEmail(lm.parsed.From.Email)
	if fromDomain == "" {
		return false
	}
	verify := func(ctx context.Context) senderAuthOutcome {
		vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		raw := lm.raw
		if lm.partial {
			full, ferr := s.verificationRaw(vctx, lm)
			if ferr != nil {
				return senderAuthUnknown
			}
			raw = full
		}
		sigs, err := s.cfg.DKIMVerify(vctx, raw)
		if err != nil || vctx.Err() != nil {
			return senderAuthUnknown
		}
		for _, sig := range sigs {
			if sig.Err == nil && sig.Domain != "" && domain.SenderDomainAligned(sig.Domain, fromDomain) {
				return senderAuthVerified
			}
		}
		return senderAuthRejected
	}
	if lm.senderAuth != nil {
		now := s.now
		if now == nil {
			now = time.Now
		}
		return lm.senderAuth.evidence(ctx, now, verify)
	}
	return verify(ctx) == senderAuthVerified
}

// verifyOneClickDKIM requires exactly one valid DKIM signature aligned with
// From that covers both List-Unsubscribe and List-Unsubscribe-Post. Valid
// signatures from unaligned relay domains (for example Amazon SES) are ignored.
func (s *Service) verifyOneClickDKIM(ctx context.Context, lm *loadedMessage) error {
	if lm == nil || lm.parsed == nil || lm.parsed.From == nil {
		return unsupported("sender_missing", "message has no valid From address")
	}
	fromDomain := domain.DomainOfEmail(lm.parsed.From.Email)
	if fromDomain == "" {
		return unsupported("sender_missing", "message has no valid From domain")
	}
	if s.cfg.DKIMVerify == nil {
		return unsupported("dkim_unverifiable", "DKIM verification unavailable")
	}
	vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw := lm.raw
	if lm.partial {
		full, ferr := s.verificationRaw(vctx, lm)
		if ferr != nil {
			return unsupported("dkim_unverifiable", "anchor message content is unavailable")
		}
		raw = full
	}
	sigs, err := s.cfg.DKIMVerify(vctx, raw)
	if err != nil {
		return unsupported("dkim_unverifiable", "DKIM verification failed")
	}
	var valid, aligned []DKIMSignature
	for _, sig := range sigs {
		if sig.Err != nil {
			continue
		}
		valid = append(valid, sig)
		if sig.Domain != "" && domain.SenderDomainAligned(sig.Domain, fromDomain) {
			aligned = append(aligned, sig)
		}
	}
	if len(valid) == 0 {
		return unsupported("dkim_invalid", "no valid DKIM signature")
	}
	if len(aligned) == 0 {
		return unsupported("dkim_unaligned", "DKIM signing domain is not aligned with From")
	}
	if len(aligned) != 1 {
		return unsupported("dkim_multiple", "more than one valid aligned DKIM signature")
	}
	sig := aligned[0]
	if !hasHeaderKey(sig.HeaderKeys, "list-unsubscribe") || !hasHeaderKey(sig.HeaderKeys, "list-unsubscribe-post") {
		return unsupported("dkim_missing_header_coverage", "DKIM signature does not cover both list headers")
	}
	return nil
}

// ValidatePublicHTTPSURL is the default one-click destination validator. It
// accepts only public HTTPS URLs on port 443 with no userinfo, whitespace,
// backslashes or numeric/private host tricks. It performs no DNS resolution
// (the outbound client validates resolved addresses at connection time).
func ValidatePublicHTTPSURL(raw string) (string, error) {
	if raw == "" || raw != strings.TrimSpace(raw) {
		return "", errors.New("invalid url")
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", errors.New("invalid url")
	}
	if strings.ContainsAny(raw, "\\") {
		return "", errors.New("invalid url")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" || u.User != nil {
		return "", errors.New("invalid url")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", errors.New("url must be https")
	}
	if u.Port() != "" && u.Port() != "443" {
		return "", errors.New("url must use port 443")
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", errors.New("invalid port")
	}
	host := u.Hostname()
	if host == "" {
		return "", errors.New("missing host")
	}
	if strings.Contains(host, "%") {
		return "", errors.New("invalid host")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" || !isPublicIP(ip) {
			return "", errors.New("non-public host")
		}
		return strings.ToLower(ip.String()), nil
	}
	low := strings.ToLower(strings.TrimSuffix(host, "."))
	if low == "" || low == "localhost" || strings.HasSuffix(low, ".localhost") ||
		strings.HasSuffix(low, ".local") || strings.HasSuffix(low, ".internal") ||
		strings.HasSuffix(low, ".localdomain") || low == "metadata.google.internal" {
		return "", errors.New("non-public host")
	}
	norm, err := domain.NormalizeDomain(low)
	if err != nil {
		return "", errors.New("invalid host")
	}
	if isNumericHost(norm) || !strings.Contains(norm, ".") {
		return "", errors.New("non-public host")
	}
	return norm, nil
}

var nonPublicPrefixes = mustPrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16",
	"198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4",
	"240.0.0.0/4", "255.255.255.255/32",
	"::/128", "::1/128", "fc00::/7", "fe80::/10", "ff00::/8",
	"2001:db8::/32", "64:ff9b:1::/48",
)

func mustPrefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(ss))
	for _, s := range ss {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// isPublicIP reports whether addr is a globally routable unicast address.
func isPublicIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() || !addr.IsGlobalUnicast() {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// isNumericHost catches IP literals and numeric IPv4 forms (decimal, octal,
// hex and shortened) that browsers may interpret as addresses.
func isNumericHost(host string) bool {
	h := strings.Trim(strings.ToLower(host), "[]")
	if h == "" {
		return false
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return true
	}
	labels := strings.Split(h, ".")
	if len(labels) > 4 {
		return false
	}
	for _, l := range labels {
		if l == "" {
			return false
		}
		if strings.HasPrefix(l, "0x") {
			rest := l[2:]
			if rest == "" || len(rest) > 8 {
				return false
			}
			for _, r := range rest {
				if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
					return false
				}
			}
			continue
		}
		if len(l) > 1 && l[0] == '0' {
			for _, r := range l[1:] {
				if r < '0' || r > '7' {
					return false
				}
			}
			continue
		}
		for _, r := range l {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// settingsFingerprint captures the reader preferences an in-flight action was
// prepared under so a settings change invalidates confirmation.
func (s *Service) settingsFingerprint(ctx context.Context, mailboxID string) (string, error) {
	showUnsub, err := s.cfg.Settings.Bool(ctx, mailboxID, settings.KeyShowUnsubscribe)
	if err != nil {
		return "", err
	}
	oneClick, err := s.cfg.Settings.Bool(ctx, mailboxID, settings.KeyOneClickEnabled)
	if err != nil {
		return "", err
	}
	showCode, err := s.cfg.Settings.Bool(ctx, mailboxID, settings.KeyShowCodeCopy)
	if err != nil {
		return "", err
	}
	codeDetect, err := s.cfg.Settings.Bool(ctx, mailboxID, settings.KeyCodeDetection)
	if err != nil {
		return "", err
	}
	receiptPolicy, err := s.cfg.Settings.String(ctx, mailboxID, settings.KeyReceiptPolicy)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte(showUnsub2(showUnsub)))
	h.Write([]byte(showUnsub2(oneClick)))
	h.Write([]byte(showUnsub2(showCode)))
	h.Write([]byte(showUnsub2(codeDetect)))
	h.Write([]byte(receiptPolicy))
	return hex.EncodeToString(h.Sum(nil)), nil
}

func showUnsub2(b bool) string {
	if b {
		return "1|"
	}
	return "0|"
}
