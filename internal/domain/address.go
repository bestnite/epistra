package domain

import (
	"errors"
	"net/mail"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// ParseAddress parses a single mailbox address and normalizes the address
// portion. Display names are preserved only in Address.Name; matching code must
// use Address.Email.
func ParseAddress(input string) (Address, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return Address{}, errors.New("empty address")
	}
	a, err := mail.ParseAddress(input)
	if err != nil {
		return Address{}, err
	}
	local, domainPart, ok := splitEmail(a.Address)
	if !ok {
		return Address{}, errors.New("invalid address")
	}
	normDomain, err := NormalizeDomain(domainPart)
	if err != nil {
		return Address{}, err
	}
	return Address{Name: strings.TrimSpace(a.Name), Email: local + "@" + normDomain}, nil
}

// ParseAddressList parses a comma-separated address list.
func ParseAddressList(input string) ([]Address, error) {
	list, err := mail.ParseAddressList(strings.TrimSpace(input))
	if err != nil {
		return nil, err
	}
	out := make([]Address, 0, len(list))
	for _, a := range list {
		parsed, err := ParseAddress(a.String())
		if err != nil {
			return nil, err
		}
		out = append(out, parsed)
	}
	return out, nil
}

// NormalizeEmail validates and normalizes a bare address. Display-name input is
// rejected: matching never trusts display names.
func NormalizeEmail(input string) (string, error) {
	a, err := mail.ParseAddress(strings.TrimSpace(input))
	if err != nil {
		return "", err
	}
	local, domainPart, ok := splitEmail(a.Address)
	if !ok {
		return "", errors.New("invalid address")
	}
	d, err := NormalizeDomain(domainPart)
	if err != nil {
		return "", err
	}
	return strings.ToLower(local) + "@" + d, nil
}

// splitEmail splits a bare addr-spec without relying on unvalidated display
// names. The domain part is returned as written for later IDNA normalization.
func splitEmail(addr string) (local, domainPart string, ok bool) {
	addr = strings.TrimSpace(addr)
	at := strings.LastIndex(addr, "@")
	if at <= 0 || at == len(addr)-1 {
		return "", "", false
	}
	return strings.TrimSpace(addr[:at]), strings.TrimSpace(addr[at+1:]), true
}

// NormalizeDomain lowercases and IDNA-normalizes a domain, removing any trailing
// dot. Public suffix or registrability is not required here.
func NormalizeDomain(input string) (string, error) {
	d := strings.TrimSpace(strings.TrimSuffix(input, "."))
	if d == "" {
		return "", errors.New("empty domain")
	}
	ascii, err := idna.Lookup.ToASCII(d)
	if err != nil {
		return "", err
	}
	ascii = strings.ToLower(ascii)
	if len(ascii) > 253 || strings.ContainsAny(ascii, " \t\r\n/@\\:") {
		return "", errors.New("invalid domain")
	}
	for _, label := range strings.Split(ascii, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", errors.New("invalid domain label")
		}
	}
	return ascii, nil
}

// IsPublicSuffix reports whether d is an ICANN public suffix (e.g. "com" or
// "co.uk"). Such values are rejected as sender or broad domain rules.
func IsPublicSuffix(d string) bool {
	norm, err := NormalizeDomain(d)
	if err != nil {
		return false
	}
	suffix, _ := publicsuffix.PublicSuffix(norm)
	return suffix == norm
}

// OrganizationalDomain returns the eTLD+1 registrable domain for alignment
// checks. For IP addresses or unknown suffixes it falls back to the normalized
// input.
func OrganizationalDomain(d string) string {
	norm, err := NormalizeDomain(d)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(d))
	}
	org, err := publicsuffix.EffectiveTLDPlusOne(norm)
	if err != nil {
		return norm
	}
	return org
}

// DomainOfEmail returns the normalized domain of a valid address.
func DomainOfEmail(emailAddr string) string {
	local, d, ok := splitEmail(emailAddr)
	if !ok || local == "" {
		return ""
	}
	norm, err := NormalizeDomain(d)
	if err != nil {
		return ""
	}
	return norm
}

// SenderDomainAligned checks relaxed alignment between a DKIM signing domain
// (d=) and the From domain: exact match or the same registrable domain.
func SenderDomainAligned(signingDomain, fromDomain string) bool {
	sd, err := NormalizeDomain(signingDomain)
	if err != nil {
		return false
	}
	fd, err := NormalizeDomain(fromDomain)
	if err != nil {
		return false
	}
	if sd == fd {
		return true
	}
	return OrganizationalDomain(sd) == OrganizationalDomain(fd)
}

// StripControlChars removes ASCII control characters except space from header
// text destined for plain-text notifications or display.
func StripControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			switch r {
			case '\t':
				b.WriteByte(' ')
			case '\r', '\n':
				b.WriteByte(' ')
			}
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}
