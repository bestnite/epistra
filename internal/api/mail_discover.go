package api

import (
	"context"
	"encoding/xml"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/domain"
)

const (
	discoverTimeout       = 8 * time.Second
	discoverAutoConfigTO  = 4 * time.Second
	discoverAutoConfigMax = 1 << 20
)

// mailboxServerGuess is one discovered endpoint. TLSMode uses the same values
// as mailbox inputs: "tls" for implicit TLS and "starttls" for upgrade.
type mailboxServerGuess struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	TLSMode  string `json:"tlsMode"`
	Username string `json:"username,omitempty"`
}

type mailboxDiscoverResponse struct {
	IMAP   *mailboxServerGuess `json:"imap,omitempty"`
	SMTP   *mailboxServerGuess `json:"smtp,omitempty"`
	Source string              `json:"source"`
}

type discoveryResolver interface {
	LookupMX(ctx context.Context, name string) ([]*net.MX, error)
	LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error)
	LookupHost(ctx context.Context, host string) ([]string, error)
}

type discoveryHTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// providerPreset carries endpoints for a mail provider and the MX suffixes
// that identify it for custom domains.
type providerPreset struct {
	name       string
	domains    []string
	mxSuffixes []string
	imap       mailboxServerGuess
	smtp       mailboxServerGuess
}

var mailProviderPresets = []providerPreset{
	{
		name:       "gmail",
		domains:    []string{"gmail.com", "googlemail.com"},
		mxSuffixes: []string{"google.com"},
		imap:       mailboxServerGuess{Host: "imap.gmail.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.gmail.com", Port: 465, TLSMode: "tls"},
	},
	{
		name:       "outlook",
		domains:    []string{"outlook.com", "hotmail.com", "live.com", "msn.com", "hotmail.co.uk", "hotmail.fr", "hotmail.de"},
		mxSuffixes: []string{"hotmail.com"},
		imap:       mailboxServerGuess{Host: "outlook.office365.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp-mail.outlook.com", Port: 587, TLSMode: "starttls"},
	},
	{
		name:       "microsoft365",
		mxSuffixes: []string{"protection.outlook.com"},
		imap:       mailboxServerGuess{Host: "outlook.office365.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.office365.com", Port: 587, TLSMode: "starttls"},
	},
	{
		name:       "icloud",
		domains:    []string{"icloud.com", "me.com", "mac.com"},
		mxSuffixes: []string{"icloud.com"},
		imap:       mailboxServerGuess{Host: "imap.mail.me.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.mail.me.com", Port: 587, TLSMode: "starttls"},
	},
	{
		name:       "yahoo",
		domains:    []string{"yahoo.com", "ymail.com", "rocketmail.com"},
		mxSuffixes: []string{"yahoodns.net"},
		imap:       mailboxServerGuess{Host: "imap.mail.yahoo.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.mail.yahoo.com", Port: 465, TLSMode: "tls"},
	},
	{
		name:       "aol",
		domains:    []string{"aol.com"},
		mxSuffixes: []string{"mx.aol.com"},
		imap:       mailboxServerGuess{Host: "imap.aol.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.aol.com", Port: 465, TLSMode: "tls"},
	},
	{
		name:       "qq",
		domains:    []string{"qq.com", "foxmail.com"},
		mxSuffixes: []string{"qq.com"},
		imap:       mailboxServerGuess{Host: "imap.qq.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.qq.com", Port: 465, TLSMode: "tls"},
	},
	{
		name:       "163",
		domains:    []string{"163.com"},
		mxSuffixes: []string{"163.com"},
		imap:       mailboxServerGuess{Host: "imap.163.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.163.com", Port: 465, TLSMode: "tls"},
	},
	{
		name:       "126",
		domains:    []string{"126.com"},
		mxSuffixes: []string{"126.com"},
		imap:       mailboxServerGuess{Host: "imap.126.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.126.com", Port: 465, TLSMode: "tls"},
	},
	{
		name:       "yeah",
		domains:    []string{"yeah.net"},
		mxSuffixes: []string{"yeah.net"},
		imap:       mailboxServerGuess{Host: "imap.yeah.net", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.yeah.net", Port: 465, TLSMode: "tls"},
	},
	{
		name:       "fastmail",
		domains:    []string{"fastmail.com", "fastmail.fm"},
		mxSuffixes: []string{"messagingengine.com"},
		imap:       mailboxServerGuess{Host: "imap.fastmail.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.fastmail.com", Port: 465, TLSMode: "tls"},
	},
	{
		name:       "zoho",
		domains:    []string{"zoho.com", "zohomail.com"},
		mxSuffixes: []string{"zoho.com"},
		imap:       mailboxServerGuess{Host: "imap.zoho.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.zoho.com", Port: 465, TLSMode: "tls"},
	},
	{
		name:       "gmx",
		domains:    []string{"gmx.com", "gmx.net"},
		mxSuffixes: []string{"gmx.net"},
		imap:       mailboxServerGuess{Host: "imap.gmx.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.gmx.com", Port: 465, TLSMode: "tls"},
	},
	{
		name:       "yandex",
		domains:    []string{"yandex.com", "yandex.ru", "ya.ru"},
		mxSuffixes: []string{"yandex.net", "yandex.ru"},
		imap:       mailboxServerGuess{Host: "imap.yandex.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.yandex.com", Port: 465, TLSMode: "tls"},
	},
	{
		name:       "purelymail",
		domains:    []string{"purelymail.com"},
		mxSuffixes: []string{"purelymail.com"},
		imap:       mailboxServerGuess{Host: "imap.purelymail.com", Port: 993, TLSMode: "tls"},
		smtp:       mailboxServerGuess{Host: "smtp.purelymail.com", Port: 465, TLSMode: "tls"},
	},
}

func presetByDomain(domainName string) *providerPreset {
	for i := range mailProviderPresets {
		for _, d := range mailProviderPresets[i].domains {
			if d == domainName {
				return &mailProviderPresets[i]
			}
		}
	}
	return nil
}

func hostMatchesSuffix(host, suffix string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	suffix = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(suffix), "."))
	if host == "" || suffix == "" {
		return false
	}
	return host == suffix || strings.HasSuffix(host, "."+suffix)
}

// presetByMX infers a provider from MX records. Records are inspected in
// preference order so the most preferred mail exchanger decides the match.
func presetByMX(ctx context.Context, resolver discoveryResolver, domainName string) *providerPreset {
	if resolver == nil {
		return nil
	}
	records, err := resolver.LookupMX(ctx, domainName)
	if err != nil || len(records) == 0 {
		return nil
	}
	sorted := make([]*net.MX, 0, len(records))
	for _, r := range records {
		if r != nil {
			sorted = append(sorted, r)
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Pref < sorted[j].Pref })
	for _, record := range sorted {
		host := strings.ToLower(strings.TrimSuffix(record.Host, "."))
		for i := range mailProviderPresets {
			for _, suffix := range mailProviderPresets[i].mxSuffixes {
				if hostMatchesSuffix(host, suffix) {
					return &mailProviderPresets[i]
				}
			}
		}
	}
	return nil
}

func normalizeDiscoveredHost(raw string) string {
	host := strings.TrimSuffix(strings.TrimSpace(raw), ".")
	if host == "" || !mailCheckHost(host) {
		return ""
	}
	return strings.ToLower(host)
}

func validTLSMode(mode string) bool { return mode == "tls" || mode == "starttls" }

func defaultPortFor(serverType, tlsMode string) int {
	if serverType == "imap" {
		if tlsMode == "tls" {
			return 993
		}
		return 143
	}
	if tlsMode == "tls" {
		return 465
	}
	return 587
}

func lookupSRVServer(ctx context.Context, resolver discoveryResolver, service, domainName, tlsMode string) *mailboxServerGuess {
	if resolver == nil {
		return nil
	}
	_, records, err := resolver.LookupSRV(ctx, service, "tcp", domainName)
	if err != nil || len(records) == 0 {
		return nil
	}
	sorted := make([]*net.SRV, 0, len(records))
	for _, r := range records {
		if r != nil && r.Port > 0 && r.Port <= 65535 && r.Target != "" {
			sorted = append(sorted, r)
		}
	}
	if len(sorted) == 0 {
		return nil
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Priority != sorted[j].Priority {
			return sorted[i].Priority < sorted[j].Priority
		}
		return sorted[i].Weight > sorted[j].Weight
	})
	host := normalizeDiscoveredHost(sorted[0].Target)
	if host == "" {
		return nil
	}
	return &mailboxServerGuess{Host: host, Port: int(sorted[0].Port), TLSMode: tlsMode}
}

func discoverBySRV(ctx context.Context, resolver discoveryResolver, domainName string) (imap, smtp *mailboxServerGuess) {
	imap = lookupSRVServer(ctx, resolver, "imaps", domainName, "tls")
	if imap == nil {
		imap = lookupSRVServer(ctx, resolver, "imap", domainName, "starttls")
	}
	smtp = lookupSRVServer(ctx, resolver, "submissions", domainName, "tls")
	if smtp == nil {
		smtp = lookupSRVServer(ctx, resolver, "submission", domainName, "starttls")
	}
	return imap, smtp
}

type autoConfigDocument struct {
	Provider struct {
		Incoming []autoConfigServer `xml:"incomingServer"`
		Outgoing []autoConfigServer `xml:"outgoingServer"`
	} `xml:"emailProvider"`
}

type autoConfigServer struct {
	Type       string `xml:"type,attr"`
	Hostname   string `xml:"hostname"`
	Port       string `xml:"port"`
	SocketType string `xml:"socketType"`
	Username   string `xml:"username"`
}

func autoConfigTLSMode(socketType string) string {
	switch strings.ToLower(strings.TrimSpace(socketType)) {
	case "ssl", "tls":
		return "tls"
	case "starttls":
		return "starttls"
	default:
		return ""
	}
}

func expandAutoConfigUsername(raw, email, localPart, domainName string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	value = strings.ReplaceAll(value, "%EMAILADDRESS%", email)
	value = strings.ReplaceAll(value, "%EMAILLOCALPART%", localPart)
	value = strings.ReplaceAll(value, "%EMAILDOMAIN%", domainName)
	if strings.Contains(value, "%") || len(value) > mailMaxFieldLen || mailHasControl(value) {
		return ""
	}
	return value
}

func autoConfigServerToGuess(s *autoConfigServer, serverType, email, localPart, domainName string) *mailboxServerGuess {
	if s == nil {
		return nil
	}
	host := normalizeDiscoveredHost(s.Hostname)
	tlsMode := autoConfigTLSMode(s.SocketType)
	if host == "" || !validTLSMode(tlsMode) {
		return nil
	}
	port := 0
	if rawPort := strings.TrimSpace(s.Port); rawPort != "" {
		if parsed, err := strconv.Atoi(rawPort); err == nil {
			port = parsed
		}
	}
	if port < 1 || port > 65535 {
		port = defaultPortFor(serverType, tlsMode)
	}
	return &mailboxServerGuess{
		Host:     host,
		Port:     port,
		TLSMode:  tlsMode,
		Username: expandAutoConfigUsername(s.Username, email, localPart, domainName),
	}
}

func parseAutoConfig(data []byte, email, localPart, domainName string) (imap, smtp *mailboxServerGuess) {
	var doc autoConfigDocument
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, nil
	}
	for i := range doc.Provider.Incoming {
		s := &doc.Provider.Incoming[i]
		if strings.EqualFold(strings.TrimSpace(s.Type), "imap") {
			if guess := autoConfigServerToGuess(s, "imap", email, localPart, domainName); guess != nil {
				imap = guess
				break
			}
		}
	}
	for i := range doc.Provider.Outgoing {
		s := &doc.Provider.Outgoing[i]
		if strings.EqualFold(strings.TrimSpace(s.Type), "smtp") {
			if guess := autoConfigServerToGuess(s, "smtp", email, localPart, domainName); guess != nil {
				smtp = guess
				break
			}
		}
	}
	return imap, smtp
}

func fetchAutoConfigDocument(ctx context.Context, client discoveryHTTPClient, target string) ([]byte, bool) {
	if client == nil {
		return nil, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Accept", "application/xml, text/xml")
	req.Header.Set("User-Agent", "Mail/1.0 (autoconfig discovery)")
	resp, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, discoverAutoConfigMax+1))
	if err != nil || len(data) == 0 || len(data) > discoverAutoConfigMax {
		return nil, false
	}
	return data, true
}

func discoverByAutoConfig(ctx context.Context, client discoveryHTTPClient, email, localPart, domainName string) (imap, smtp *mailboxServerGuess) {
	if client == nil {
		return nil, nil
	}
	query := url.QueryEscape(email)
	targets := []string{
		"https://autoconfig." + domainName + "/mail/config-v1.1.xml?emailaddress=" + query,
		"https://" + domainName + "/.well-known/autoconfig/mail/config-v1.1.xml?emailaddress=" + query,
	}
	for _, target := range targets {
		if ctx.Err() != nil {
			return nil, nil
		}
		data, ok := fetchAutoConfigDocument(ctx, client, target)
		if !ok {
			continue
		}
		i, s := parseAutoConfig(data, email, localPart, domainName)
		if i != nil || s != nil {
			return i, s
		}
	}
	return nil, nil
}

func hostHasAddress(ctx context.Context, resolver discoveryResolver, host string) bool {
	if resolver == nil {
		return false
	}
	addrs, err := resolver.LookupHost(ctx, host)
	return err == nil && len(addrs) > 0
}

// discoverMailServers resolves IMAP/SMTP settings for an address without
// requiring credentials. The order is: built-in provider, MX provider match,
// DNS SRV, Mozilla autoconfig, then imap./smtp. host existence. Every network
// lookup is best effort; an empty result is reported as source "none".
func discoverMailServers(ctx context.Context, resolver discoveryResolver, client discoveryHTTPClient, emailAddr string) mailboxDiscoverResponse {
	out := mailboxDiscoverResponse{Source: "none"}
	norm, err := domain.NormalizeEmail(emailAddr)
	if err != nil {
		return out
	}
	at := strings.LastIndexByte(norm, '@')
	if at <= 0 || at == len(norm)-1 {
		return out
	}
	localPart := norm[:at]
	domainName := norm[at+1:]
	if domainName == "" {
		return out
	}

	if preset := presetByDomain(domainName); preset != nil {
		imap := preset.imap
		smtp := preset.smtp
		return mailboxDiscoverResponse{IMAP: &imap, SMTP: &smtp, Source: "provider"}
	}
	if preset := presetByMX(ctx, resolver, domainName); preset != nil {
		imap := preset.imap
		smtp := preset.smtp
		return mailboxDiscoverResponse{IMAP: &imap, SMTP: &smtp, Source: "mx"}
	}

	srvIMAP, srvSMTP := discoverBySRV(ctx, resolver, domainName)
	var autoIMAP, autoSMTP *mailboxServerGuess
	if srvIMAP == nil || srvSMTP == nil {
		autoIMAP, autoSMTP = discoverByAutoConfig(ctx, client, norm, localPart, domainName)
	}

	out.IMAP = srvIMAP
	if out.IMAP == nil {
		out.IMAP = autoIMAP
	}
	out.SMTP = srvSMTP
	if out.SMTP == nil {
		out.SMTP = autoSMTP
	}
	switch {
	case srvIMAP != nil || srvSMTP != nil:
		out.Source = "srv"
	case autoIMAP != nil || autoSMTP != nil:
		out.Source = "autoconfig"
	}
	if out.IMAP == nil && hostHasAddress(ctx, resolver, "imap."+domainName) {
		out.IMAP = &mailboxServerGuess{Host: "imap." + domainName, Port: 993, TLSMode: "tls"}
		if out.Source == "none" {
			out.Source = "guess"
		}
	}
	if out.SMTP == nil && hostHasAddress(ctx, resolver, "smtp."+domainName) {
		out.SMTP = &mailboxServerGuess{Host: "smtp." + domainName, Port: 465, TLSMode: "tls"}
		if out.Source == "none" {
			out.Source = "guess"
		}
	}
	return out
}

type mailboxDiscoverInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    struct {
		Email string `json:"email"`
	}
}

type mailboxDiscoverOutput struct {
	Body mailboxDiscoverResponse
}

func (s *Server) handleMailboxDiscover(ctx context.Context, in *mailboxDiscoverInput) (*mailboxDiscoverOutput, error) {
	if _, _, err := s.authWeb(ctx, in.Session, in.CSRF, true); err != nil {
		return nil, err
	}
	emailRaw := strings.TrimSpace(in.Body.Email)
	if emailRaw == "" {
		return nil, ValidationError([]domain.FieldError{{Field: "email", Message: "email is required"}})
	}
	if len(emailRaw) > 320 || mailHasControl(emailRaw) {
		return nil, ValidationError([]domain.FieldError{{Field: "email", Message: "email is invalid"}})
	}
	norm, err := domain.NormalizeEmail(emailRaw)
	if err != nil {
		return nil, ValidationError([]domain.FieldError{{Field: "email", Message: "email is invalid"}})
	}
	opCtx, cancel := context.WithTimeout(ctx, discoverTimeout)
	defer cancel()

	var client discoveryHTTPClient
	if s != nil && s.RT != nil {
		if policy := s.RT.Policy(); policy != nil {
			client = policy.PublicHTTPSClient(discoverAutoConfigTO)
		}
	}
	out := &mailboxDiscoverOutput{}
	out.Body = discoverMailServers(opCtx, net.DefaultResolver, client, norm)
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "mailboxes-discover",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/discover",
			Summary:     "Guess IMAP and SMTP settings for an email address",
			Tags:        []string{"mailboxes"},
			Errors:      []int{400, 401, 403, 422, 503},
		}), s.handleMailboxDiscover)
	})
}
