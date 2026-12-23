// Package imap implements the manual IMAP/SMTP mail provider adapter.
// Connections only use implicit TLS or mandatory STARTTLS; credentials are
// never sent over an unencrypted connection.
package imap

import (
	"context"
	"crypto/tls"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"mail/internal/domain"
	"mail/internal/outbound"
)

const (
	defaultTimeout         = 20 * time.Second
	maxSendBytes     int64 = 25 << 20
	maxRawBytes      int64 = 40 << 20
	maxPageLimit           = 0 // list/sync page size is caller-controlled
	defaultPageLimit       = 50
	searchPageLimit        = 25
	baselineMaxUIDs        = 5000
)

// Config is the constructor input for the IMAP/SMTP adapter. Config.TLSConfig
// is an optional test override; production callers leave it nil so the
// system root pool and the endpoint hostname are used for verification.
type Config struct {
	MailboxID string
	Email     string
	Config    domain.ProviderConfig
	Secrets   domain.IMAPSMTPSecret
	Policy    *outbound.Policy
	Timeout   time.Duration
	TLSConfig *tls.Config // optional test override only
}

type adapter struct {
	mailboxID string
	email     string

	imapCfg  domain.IMAPConfig
	smtpCfg  domain.SMTPConfig
	imapPass string
	smtpPass string

	mapping    map[string]string
	sentPolicy string

	policy  *outbound.Policy
	timeout time.Duration
	baseTLS *tls.Config

	sessionMu sync.Mutex
	scope     *imapScope
}

// New validates cfg, stores a defensive copy and returns a domain.Provider
// implementing the manual IMAP/SMTP connection.
func New(cfg Config) (domain.Provider, error) {
	a := &adapter{
		mailboxID: cfg.MailboxID,
		email:     strings.TrimSpace(cfg.Email),
		policy:    cfg.Policy,
		timeout:   cfg.Timeout,
	}
	if a.timeout <= 0 {
		a.timeout = defaultTimeout
	}
	if cfg.TLSConfig != nil {
		a.baseTLS = cfg.TLSConfig.Clone()
	}
	if cfg.Config.FolderMapping != nil {
		a.mapping = make(map[string]string, len(cfg.Config.FolderMapping))
		for k, v := range cfg.Config.FolderMapping {
			a.mapping[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}

	var fields []domain.FieldError
	add := func(field, msg string) {
		fields = append(fields, domain.FieldError{Field: field, Message: msg})
	}

	if cfg.Config.IMAP == nil {
		add("imap", "imap configuration is required")
	} else {
		a.imapCfg = *cfg.Config.IMAP
		a.imapCfg.Host = strings.TrimSpace(a.imapCfg.Host)
		a.imapCfg.Username = strings.TrimSpace(a.imapCfg.Username)
		a.imapCfg.TLSMode = strings.TrimSpace(a.imapCfg.TLSMode)
		a.imapCfg.SentPolicy = strings.TrimSpace(a.imapCfg.SentPolicy)
		if !validHost(a.imapCfg.Host) {
			add("imap.host", "host is required and must not contain whitespace, control characters or URL syntax")
		}
		if a.imapCfg.Port < 1 || a.imapCfg.Port > 65535 {
			add("imap.port", "port must be between 1 and 65535")
		}
		if a.imapCfg.TLSMode != "tls" && a.imapCfg.TLSMode != "starttls" {
			add("imap.tlsMode", "tlsMode must be \"tls\" or \"starttls\"")
		}
		if a.imapCfg.Username == "" {
			add("imap.username", "username is required")
		}
		if a.imapCfg.SentPolicy != "" && a.imapCfg.SentPolicy != "server" && a.imapCfg.SentPolicy != "append" {
			add("imap.sentPolicy", "sentPolicy must be \"server\" or \"append\"")
		}
		if cfg.Secrets.IMAPPassword == "" {
			add("imap.password", "password is required")
		}
	}
	if cfg.Config.SMTP == nil {
		add("smtp", "smtp configuration is required")
	} else {
		a.smtpCfg = *cfg.Config.SMTP
		a.smtpCfg.Host = strings.TrimSpace(a.smtpCfg.Host)
		a.smtpCfg.Username = strings.TrimSpace(a.smtpCfg.Username)
		a.smtpCfg.TLSMode = strings.TrimSpace(a.smtpCfg.TLSMode)
		if !validHost(a.smtpCfg.Host) {
			add("smtp.host", "host is required and must not contain whitespace, control characters or URL syntax")
		}
		if a.smtpCfg.Port < 1 || a.smtpCfg.Port > 65535 {
			add("smtp.port", "port must be between 1 and 65535")
		}
		if a.smtpCfg.TLSMode != "tls" && a.smtpCfg.TLSMode != "starttls" {
			add("smtp.tlsMode", "tlsMode must be \"tls\" or \"starttls\"")
		}
		if a.smtpCfg.Username == "" {
			add("smtp.username", "username is required")
		}
	}

	if cfg.Config.IMAP != nil && cfg.Config.SMTP != nil {
		a.imapPass = cfg.Secrets.IMAPPassword
		if cfg.Config.SMTP.ReuseIMAP || cfg.Config.IMAP.ReuseSMTP {
			a.smtpPass = cfg.Secrets.IMAPPassword
		} else {
			a.smtpPass = cfg.Secrets.SMTPPassword
		}
	}

	providerPolicy := strings.TrimSpace(cfg.Config.SentPolicy)
	if providerPolicy != "" && providerPolicy != "server" && providerPolicy != "append" {
		add("sentPolicy", "sentPolicy must be \"server\" or \"append\"")
	}
	a.sentPolicy = providerPolicy
	if a.sentPolicy == "" && cfg.Config.IMAP != nil {
		a.sentPolicy = a.imapCfg.SentPolicy
	}
	if a.sentPolicy == "" {
		a.sentPolicy = "server"
	}

	if len(fields) > 0 {
		return nil, &domain.ValidationError{Fields: fields}
	}
	return a, nil
}

func validHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.ContainsAny(host, "/@?#") {
		return false
	}
	for _, r := range host {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func stripHostBrackets(host string) string {
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		return host[1 : len(host)-1]
	}
	return host
}

// tlsFor returns a per-connection TLS configuration that enforces TLS 1.2 or
// newer and certificate verification, unless an explicit test override was
// supplied (which is still cloned and never weakens verification).
func (a *adapter) tlsFor(host string) *tls.Config {
	var c *tls.Config
	if a.baseTLS != nil {
		c = a.baseTLS.Clone()
	} else {
		c = &tls.Config{}
	}
	if c.MinVersion == 0 || c.MinVersion < tls.VersionTLS12 {
		c.MinVersion = tls.VersionTLS12
	}
	c.InsecureSkipVerify = false
	if c.ServerName == "" {
		c.ServerName = stripHostBrackets(host)
	}
	return c
}

func (a *adapter) dialRaw(ctx context.Context, service, host string, port int) (net.Conn, error) {
	host = stripHostBrackets(host)
	if a.policy != nil {
		return a.policy.DialContext(ctx, service, host, port)
	}
	d := &net.Dialer{Timeout: a.timeout, KeepAlive: 30 * time.Second}
	return d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
}

func (a *adapter) opContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(parent, a.timeout)
}

func (a *adapter) Kind() string { return string(domain.ProviderIMAP) }

// Close releases adapter resources. Ordinary operations keep their own
// connections and clean them up; an explicit BeginSession scope is closed
// here as a fallback when its release function is not called.
func (a *adapter) Close() error {
	a.closeScope(nil)
	return nil
}
