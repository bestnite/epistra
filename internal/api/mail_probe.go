package api

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"mail/internal/domain"
	"mail/internal/mail/imap"
	"mail/internal/outbound"
)

type mailboxImapInput struct {
	Host                 string `json:"host,omitempty"`
	Port                 int    `json:"port,omitempty"`
	TLSMode              string `json:"tlsMode,omitempty"`
	Username             string `json:"username,omitempty"`
	Password             string `json:"password,omitempty"`
	ReuseSmtpCredentials bool   `json:"reuseSmtpCredentials,omitempty"`
	ReuseCredentials     bool   `json:"reuseCredentials,omitempty"`
	SentPolicy           string `json:"sentPolicy,omitempty"`
	SentFolderID         string `json:"sentFolderId,omitempty"`
}

type mailboxSmtpInput struct {
	Host                 string `json:"host,omitempty"`
	Port                 int    `json:"port,omitempty"`
	TLSMode              string `json:"tlsMode,omitempty"`
	Username             string `json:"username,omitempty"`
	Password             string `json:"password,omitempty"`
	ReuseImapCredentials bool   `json:"reuseImapCredentials,omitempty"`
	ReuseCredentials     bool   `json:"reuseCredentials,omitempty"`
}

type mailboxInputBody struct {
	Name                 string            `json:"name,omitempty"`
	Email                string            `json:"email,omitempty"`
	DisplayName          string            `json:"displayName,omitempty"`
	IMAP                 *mailboxImapInput `json:"imap,omitempty"`
	SMTP                 *mailboxSmtpInput `json:"smtp,omitempty"`
	SentPolicy           string            `json:"sentPolicy,omitempty"`
	SentFolderID         string            `json:"sentFolderId,omitempty"`
	FolderMapping        map[string]string `json:"folderMapping,omitempty"`
	ReuseCredentials     bool              `json:"reuseCredentials,omitempty"`
	ReuseImapCredentials bool              `json:"reuseImapCredentials,omitempty"`
	ReuseSmtpCredentials bool              `json:"reuseSmtpCredentials,omitempty"`
}

type normalizedMailboxInput struct {
	Name          string
	Email         string
	DisplayName   string
	IMAPHost      string
	IMAPPort      int
	IMAPTLSMode   string
	IMAPUser      string
	IMAPPass      string
	SMTPHost      string
	SMTPPort      int
	SMTPTLSMode   string
	SMTPUser      string
	SMTPPass      string
	Reuse         bool
	SentPolicy    string
	SentFolderID  string
	FolderMapping map[string]string
}

func normalizeMailboxInput(raw *mailboxInputBody, requireIdentity bool) (*normalizedMailboxInput, []domain.FieldError) {
	var fields []domain.FieldError
	if raw == nil {
		return nil, []domain.FieldError{{Field: "body", Message: "request body is required"}}
	}
	out := &normalizedMailboxInput{}

	if requireIdentity {
		emailRaw := strings.TrimSpace(raw.Email)
		if emailRaw == "" {
			fields = append(fields, domain.FieldError{Field: "email", Message: "email is required"})
		} else if len(emailRaw) > 320 || mailHasControl(emailRaw) {
			fields = append(fields, domain.FieldError{Field: "email", Message: "email is invalid"})
		} else if norm, err := domain.NormalizeEmail(emailRaw); err != nil {
			fields = append(fields, domain.FieldError{Field: "email", Message: "email is invalid"})
		} else {
			out.Email = norm
		}
		name := strings.TrimSpace(raw.Name)
		if name == "" && out.Email != "" {
			if at := strings.IndexByte(out.Email, '@'); at > 0 {
				name = out.Email[:at]
			}
		}
		if name == "" {
			name = "Mailbox"
		}
		if len(name) > mailMaxNameLen || !utf8.ValidString(name) || mailHasControl(name) {
			fields = append(fields, domain.FieldError{Field: "name", Message: "name is invalid"})
		} else {
			out.Name = name
		}
		display := strings.TrimSpace(raw.DisplayName)
		if display == "" {
			display = out.Name
		}
		if len(display) > mailMaxNameLen || !utf8.ValidString(display) || mailHasControl(display) {
			fields = append(fields, domain.FieldError{Field: "displayName", Message: "displayName is invalid"})
		} else {
			out.DisplayName = display
		}
	} else {
		emailRaw := strings.TrimSpace(raw.Email)
		if emailRaw == "" {
			out.Email = "test@example.invalid"
		} else if len(emailRaw) > 320 || mailHasControl(emailRaw) {
			fields = append(fields, domain.FieldError{Field: "email", Message: "email is invalid"})
		} else if norm, err := domain.NormalizeEmail(emailRaw); err != nil {
			fields = append(fields, domain.FieldError{Field: "email", Message: "email is invalid"})
		} else {
			out.Email = norm
		}
		if name := strings.TrimSpace(raw.Name); name != "" {
			if len(name) > mailMaxNameLen || mailHasControl(name) {
				fields = append(fields, domain.FieldError{Field: "name", Message: "name is invalid"})
			} else {
				out.Name = name
			}
		}
		if display := strings.TrimSpace(raw.DisplayName); display != "" {
			if len(display) > mailMaxNameLen || mailHasControl(display) {
				fields = append(fields, domain.FieldError{Field: "displayName", Message: "displayName is invalid"})
			} else {
				out.DisplayName = display
			}
		}
	}

	reuse := raw.ReuseCredentials || raw.ReuseImapCredentials || raw.ReuseSmtpCredentials
	if raw.IMAP == nil {
		fields = append(fields, domain.FieldError{Field: "imap", Message: "incoming IMAP configuration is required"})
	} else {
		im := raw.IMAP
		reuse = reuse || im.ReuseSmtpCredentials || im.ReuseCredentials
		out.IMAPHost = strings.TrimSpace(im.Host)
		if !mailCheckHost(out.IMAPHost) {
			fields = append(fields, domain.FieldError{Field: "imap.host", Message: "host is required and must be a valid hostname or IP address"})
		}
		out.IMAPPort = im.Port
		if out.IMAPPort < 1 || out.IMAPPort > 65535 {
			fields = append(fields, domain.FieldError{Field: "imap.port", Message: "port must be between 1 and 65535"})
		}
		out.IMAPTLSMode = strings.ToLower(strings.TrimSpace(im.TLSMode))
		if out.IMAPTLSMode != "tls" && out.IMAPTLSMode != "starttls" {
			fields = append(fields, domain.FieldError{Field: "imap.tlsMode", Message: `tlsMode must be "tls" or "starttls"`})
		}
		out.IMAPUser = strings.TrimSpace(im.Username)
		if out.IMAPUser == "" {
			fields = append(fields, domain.FieldError{Field: "imap.username", Message: "username is required"})
		} else if len(out.IMAPUser) > mailMaxFieldLen || mailHasControl(out.IMAPUser) {
			fields = append(fields, domain.FieldError{Field: "imap.username", Message: "username is invalid"})
		}
		out.IMAPPass = im.Password
		if out.IMAPPass == "" {
			fields = append(fields, domain.FieldError{Field: "imap.password", Message: "password is required"})
		} else if !mailCheckPassword(out.IMAPPass) {
			fields = append(fields, domain.FieldError{Field: "imap.password", Message: "password is invalid"})
		}
	}

	if raw.SMTP == nil {
		fields = append(fields, domain.FieldError{Field: "smtp", Message: "outgoing SMTP configuration is required"})
	} else {
		sm := raw.SMTP
		reuse = reuse || sm.ReuseImapCredentials || sm.ReuseCredentials
		out.SMTPHost = strings.TrimSpace(sm.Host)
		if !mailCheckHost(out.SMTPHost) {
			fields = append(fields, domain.FieldError{Field: "smtp.host", Message: "host is required and must be a valid hostname or IP address"})
		}
		out.SMTPPort = sm.Port
		if out.SMTPPort < 1 || out.SMTPPort > 65535 {
			fields = append(fields, domain.FieldError{Field: "smtp.port", Message: "port must be between 1 and 65535"})
		}
		out.SMTPTLSMode = strings.ToLower(strings.TrimSpace(sm.TLSMode))
		if out.SMTPTLSMode != "tls" && out.SMTPTLSMode != "starttls" {
			fields = append(fields, domain.FieldError{Field: "smtp.tlsMode", Message: `tlsMode must be "tls" or "starttls"`})
		}
		out.SMTPUser = strings.TrimSpace(sm.Username)
		if out.SMTPUser == "" && reuse && raw.IMAP != nil {
			out.SMTPUser = out.IMAPUser
		}
		if out.SMTPUser == "" {
			fields = append(fields, domain.FieldError{Field: "smtp.username", Message: "username is required"})
		} else if len(out.SMTPUser) > mailMaxFieldLen || mailHasControl(out.SMTPUser) {
			fields = append(fields, domain.FieldError{Field: "smtp.username", Message: "username is invalid"})
		}
		if reuse {
			out.SMTPPass = out.IMAPPass
		} else {
			out.SMTPPass = sm.Password
			if out.SMTPPass == "" {
				fields = append(fields, domain.FieldError{Field: "smtp.password", Message: "password is required"})
			} else if !mailCheckPassword(out.SMTPPass) {
				fields = append(fields, domain.FieldError{Field: "smtp.password", Message: "password is invalid"})
			}
		}
	}
	out.Reuse = reuse

	policyRaw := strings.TrimSpace(raw.SentPolicy)
	if policyRaw == "" && raw.IMAP != nil {
		policyRaw = strings.TrimSpace(raw.IMAP.SentPolicy)
	}
	if policyRaw == "" {
		policyRaw = "server"
	}
	if policyRaw != "server" && policyRaw != "append" {
		fields = append(fields, domain.FieldError{Field: "sentPolicy", Message: `sentPolicy must be "server" or "append"`})
	} else {
		out.SentPolicy = policyRaw
	}
	folderID := strings.TrimSpace(raw.SentFolderID)
	if folderID == "" && raw.IMAP != nil {
		folderID = strings.TrimSpace(raw.IMAP.SentFolderID)
	}
	if folderID != "" && (len(folderID) > mailMaxFieldLen || mailHasControl(folderID)) {
		fields = append(fields, domain.FieldError{Field: "sentFolderId", Message: "sentFolderId is invalid"})
	} else if out.SentPolicy == "append" {
		out.SentFolderID = folderID
	}

	mapping, mapFields := normalizeFolderMapping(raw.FolderMapping)
	if len(mapFields) > 0 {
		fields = append(fields, mapFields...)
	} else {
		out.FolderMapping = mapping
	}
	if len(fields) > 0 {
		return nil, fields
	}
	return out, nil
}

type probeFolder struct {
	ProviderID  string
	Name        string
	Role        domain.FolderRole
	UnreadCount int
	TotalCount  int
	CountsKnown bool
}

type imapProbeResult struct {
	OK      bool
	Error   string
	Folders []probeFolder
}

type smtpProbeResult struct {
	OK    bool
	Error string
}

type probeResults struct {
	IMAP imapProbeResult
	SMTP smtpProbeResult
}

func (in *normalizedMailboxInput) providerConfig() domain.ProviderConfig {
	return domain.ProviderConfig{
		IMAP: &domain.IMAPConfig{
			Host:         in.IMAPHost,
			Port:         in.IMAPPort,
			TLSMode:      in.IMAPTLSMode,
			Username:     in.IMAPUser,
			ReuseSMTP:    in.Reuse,
			SentPolicy:   in.SentPolicy,
			SentFolderID: in.SentFolderID,
		},
		SMTP: &domain.SMTPConfig{
			Host:      in.SMTPHost,
			Port:      in.SMTPPort,
			TLSMode:   in.SMTPTLSMode,
			Username:  in.SMTPUser,
			ReuseIMAP: in.Reuse,
		},
		FolderMapping: in.FolderMapping,
		SentPolicy:    in.SentPolicy,
	}
}

func (in *normalizedMailboxInput) secrets() domain.IMAPSMTPSecret {
	secret := domain.IMAPSMTPSecret{IMAPPassword: in.IMAPPass, SMTPPassword: in.SMTPPass}
	if in.Reuse {
		secret.SMTPPassword = in.IMAPPass
	}
	return secret
}

func incomingProbeError(ctx context.Context, err error) string {
	if err == nil {
		return "incoming connection test failed"
	}
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return "request timed out"
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return "request canceled"
	}
	switch {
	case errors.Is(err, domain.ErrUnauthorized):
		return "authentication failed"
	case errors.Is(err, domain.ErrForbidden):
		return "authorization failed"
	case errors.Is(err, domain.ErrUnsupported):
		return "unsupported operation"
	case errors.Is(err, domain.ErrRateLimited):
		return "rate limited"
	case errors.Is(err, domain.ErrInvalid):
		return "invalid configuration"
	case errors.Is(err, domain.ErrTooLarge):
		return "response too large"
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "tls") || strings.Contains(lower, "starttls") {
		return "TLS handshake failed"
	}
	if errors.Is(err, domain.ErrUnavailable) {
		return "connection failed"
	}
	return "incoming connection test failed"
}

func runIncomingProbe(parent context.Context, policy *outbound.Policy, in *normalizedMailboxInput) imapProbeResult {
	prov, err := imap.New(imap.Config{
		MailboxID: "test",
		Email:     in.Email,
		Config:    in.providerConfig(),
		Secrets:   in.secrets(),
		Policy:    policy,
		Timeout:   mailProbeTimeout,
	})
	if err != nil {
		return imapProbeResult{OK: false, Error: incomingProbeError(parent, err)}
	}
	defer prov.Close()
	ctx, cancel := context.WithTimeout(parent, mailProbeTimeout)
	defer cancel()
	folders, err := prov.ListFolders(ctx)
	if err != nil {
		return imapProbeResult{OK: false, Error: incomingProbeError(ctx, err)}
	}
	out := make([]probeFolder, 0, len(folders))
	for _, f := range folders {
		if strings.TrimSpace(f.ProviderID) == "" {
			continue
		}
		out = append(out, probeFolder{
			ProviderID:  f.ProviderID,
			Name:        f.Name,
			Role:        mailNormalizeFolderRole(string(f.Role)),
			UnreadCount: f.UnreadCount,
			TotalCount:  f.TotalCount,
			CountsKnown: f.CountsKnown,
		})
	}
	return imapProbeResult{OK: true, Folders: out}
}

func isNetTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func smtpDialErrorText(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || isNetTimeout(err) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return "request timed out"
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return "request canceled"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "host could not be resolved"
	}
	return "connection failed"
}

func smtpStartTLSErrorText(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || isNetTimeout(err) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return "request timed out"
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return "request canceled"
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "doesn't support starttls") || strings.Contains(lower, "does not support starttls") {
		return "STARTTLS is not supported"
	}
	var smtpErr *smtp.SMTPError
	if errors.As(err, &smtpErr) {
		return "STARTTLS failed"
	}
	if strings.Contains(lower, "tls") || strings.Contains(lower, "certificate") {
		return "TLS handshake failed"
	}
	return "connection failed"
}

func smtpTLSHandshakeErrorText(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || isNetTimeout(err) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return "request timed out"
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return "request canceled"
	}
	return "TLS handshake failed"
}

func smtpCommandErrorText(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || isNetTimeout(err) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return "request timed out"
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return "request canceled"
	}
	var smtpErr *smtp.SMTPError
	if errors.As(err, &smtpErr) {
		if smtpErr.Code == 421 || smtpErr.Code == 454 {
			return "server temporarily unavailable"
		}
		return "server rejected the connection"
	}
	return "connection failed"
}

func smtpAuthErrorText(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || isNetTimeout(err) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
		return "request timed out"
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return "request canceled"
	}
	var smtpErr *smtp.SMTPError
	if errors.As(err, &smtpErr) {
		switch smtpErr.Code {
		case 421, 454:
			return "authentication temporarily unavailable"
		case 530, 534, 535, 538, 504:
			return "authentication failed"
		default:
			if smtpErr.Code >= 500 {
				return "authentication failed"
			}
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "request timed out"
	}
	return "authentication failed"
}

// runOutgoingProbe authenticates to SMTP over mandatory TLS and issues EHLO +
// AUTH PLAIN only. It never sends MAIL, RCPT, or DATA.
func runOutgoingProbe(parent context.Context, policy *outbound.Policy, in *normalizedMailboxInput) smtpProbeResult {
	ctx, cancel := context.WithTimeout(parent, mailProbeTimeout)
	defer cancel()
	fail := func(msg string) smtpProbeResult { return smtpProbeResult{OK: false, Error: msg} }

	var conn net.Conn
	var err error
	if policy != nil {
		conn, err = policy.DialContext(ctx, "smtp", in.SMTPHost, in.SMTPPort)
	} else {
		d := &net.Dialer{Timeout: mailProbeTimeout}
		conn, err = d.DialContext(ctx, "tcp", net.JoinHostPort(in.SMTPHost, strconv.Itoa(in.SMTPPort)))
	}
	if err != nil {
		return fail(smtpDialErrorText(ctx, err))
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	host := stripHostBrackets(in.SMTPHost)
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	var client *smtp.Client
	if in.SMTPTLSMode == "tls" {
		tlsConn := tls.Client(conn, tlsCfg)
		if handErr := tlsConn.HandshakeContext(ctx); handErr != nil {
			return fail(smtpTLSHandshakeErrorText(ctx, handErr))
		}
		client = smtp.NewClient(tlsConn)
	} else {
		c, startErr := smtp.NewClientStartTLS(conn, tlsCfg)
		if startErr != nil {
			return fail(smtpStartTLSErrorText(ctx, startErr))
		}
		client = c
	}
	defer client.Close()
	if _, ok := client.TLSConnectionState(); !ok {
		return fail("TLS handshake failed")
	}
	client.CommandTimeout = mailProbeTimeout
	client.SubmissionTimeout = mailProbeTimeout
	if err := client.Hello("localhost"); err != nil {
		return fail(smtpCommandErrorText(ctx, err))
	}
	if !client.SupportsAuth("PLAIN") {
		return fail("AUTH PLAIN is not supported")
	}
	if err := client.Auth(sasl.NewPlainClient("", in.SMTPUser, in.SMTPPass)); err != nil {
		return fail(smtpAuthErrorText(ctx, err))
	}
	_ = client.Quit()
	return smtpProbeResult{OK: true}
}

func runMailboxProbes(ctx context.Context, policy *outbound.Policy, in *normalizedMailboxInput) probeResults {
	imapCh := make(chan imapProbeResult, 1)
	smtpCh := make(chan smtpProbeResult, 1)
	go func() { imapCh <- runIncomingProbe(ctx, policy, in) }()
	go func() { smtpCh <- runOutgoingProbe(ctx, policy, in) }()
	return probeResults{IMAP: <-imapCh, SMTP: <-smtpCh}
}
