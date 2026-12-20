package imap

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-smtp"

	"mail/internal/bootstrap"
	"mail/internal/domain"
	"mail/internal/outbound"
)

func smtpOnlyConfig(smtpSrv *testSMTPServer, sentPolicy string) Config {
	cfg := Config{
		MailboxID: "mb_test",
		Email:     "alice@example.org",
		Config: domain.ProviderConfig{
			IMAP: &domain.IMAPConfig{
				Host:       "127.0.0.1",
				Port:       1,
				TLSMode:    "tls",
				Username:   "alice@example.org",
				SentPolicy: "server",
			},
			SMTP: &domain.SMTPConfig{
				Host:     smtpSrv.host,
				Port:     smtpSrv.port,
				TLSMode:  smtpSrv.mode,
				Username: "alice@example.org",
			},
			SentPolicy: sentPolicy,
		},
		Secrets: domain.IMAPSMTPSecret{
			IMAPPassword: "imap-secret",
			SMTPPassword: "smtp-secret",
		},
		Timeout:   2 * time.Second,
		TLSConfig: testClientTLS(smtpSrv.ca),
	}
	return cfg
}

func testOutgoingMessage() domain.OutgoingMessage {
	raw := []byte("From: Alice <alice@example.org>\r\n" +
		"To: Bob <bob@example.org>\r\n" +
		"Cc: Carol <carol@example.org>\r\n" +
		"Subject: Hello from tests\r\n" +
		"Date: Wed, 02 Jan 2025 03:04:05 +0000\r\n" +
		"Message-ID: <msg-123@example.org>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Hello body without recipient addresses.\r\n")
	return domain.OutgoingMessage{
		MailboxID: "mb_test",
		From:      domain.Address{Name: "Alice", Email: "alice@example.org"},
		To:        []domain.Address{{Name: "Bob", Email: "bob@example.org"}},
		Cc:        []domain.Address{{Name: "Carol", Email: "carol@example.org"}},
		Bcc:       []domain.Address{{Name: "Hidden", Email: "bcc@example.org"}},
		ReplyTo:   "reply@example.org",
		Subject:   "Hello from tests",
		Raw:       raw,
		MessageID: "<msg-123@example.org>",
	}
}

func TestSendAcceptedAllRecipientsAndBccEnvelope(t *testing.T) {
	for _, mode := range []string{"tls", "starttls"} {
		t.Run(mode, func(t *testing.T) {
			backend := newTestSMTPBackend()
			srv := startTestSMTPServer(t, backend, mode)
			p := mustProvider(t, smtpOnlyConfig(srv, "server"))
			defer p.Close()
			msg := testOutgoingMessage()

			result, err := p.Send(context.Background(), msg)
			if err != nil {
				t.Fatalf("Send error: %v", err)
			}
			if result.Status != domain.SendAccepted {
				t.Fatalf("status = %q result=%+v", result.Status, result)
			}
			if result.ProviderMessageID != "msg-123@example.org" {
				t.Fatalf("providerMessageId = %q", result.ProviderMessageID)
			}
			if len(result.FailedRecipients) != 0 || result.Error != "" || result.Warning != "" {
				t.Fatalf("unexpected result fields: %+v", result)
			}
			wantRecipients := []string{"bob@example.org", "carol@example.org", "bcc@example.org"}
			if len(result.RecipientOutcomes) != len(wantRecipients) {
				t.Fatalf("outcomes = %+v", result.RecipientOutcomes)
			}
			for i, want := range wantRecipients {
				if result.RecipientOutcomes[i].Address != want || result.RecipientOutcomes[i].Status != "accepted" {
					t.Fatalf("outcome %d = %+v", i, result.RecipientOutcomes[i])
				}
			}

			delivered := backend.deliveredMail()
			if len(delivered) != 1 {
				t.Fatalf("delivered = %d", len(delivered))
			}
			d := delivered[0]
			if d.From != "alice@example.org" {
				t.Fatalf("MAIL FROM = %q", d.From)
			}
			if len(d.Recipients) != 3 || d.Recipients[0] != "bob@example.org" || d.Recipients[1] != "carol@example.org" || d.Recipients[2] != "bcc@example.org" {
				t.Fatalf("RCPT recipients = %v", d.Recipients)
			}
			if !bytes.Equal(d.Raw, msg.Raw) {
				t.Fatalf("delivered raw mismatch:\n%q\n%q", d.Raw, msg.Raw)
			}
			if strings.Contains(string(d.Raw), "bcc@example.org") || strings.Contains(string(d.Raw), "Bcc:") {
				t.Fatalf("Bcc leaked into raw headers")
			}

			authAttempts, _, opened, closed, dataCalls := backend.counters()
			if authAttempts != 1 || dataCalls != 1 {
				t.Fatalf("auth=%d data=%d", authAttempts, dataCalls)
			}
			waitFor(t, 2*time.Second, func() bool {
				_, _, _, c, _ := backend.counters()
				return c >= opened && opened > 0 && closed > 0
			}, "smtp sessions closed")
		})
	}
}

func TestSendDirectToAndDeduplicatesRecipients(t *testing.T) {
	backend := newTestSMTPBackend()
	srv := startTestSMTPServer(t, backend, "tls")
	p := mustProvider(t, smtpOnlyConfig(srv, "server"))
	defer p.Close()

	// Duplicate recipient with different local-part casing is deduped for the envelope.
	msg := testOutgoingMessage()
	msg.To = []domain.Address{{Email: "bob@example.org"}}
	msg.Cc = []domain.Address{{Email: "BOB@example.org"}}
	msg.Bcc = nil
	res, err := p.Send(context.Background(), msg)
	if err != nil || res.Status != domain.SendAccepted {
		t.Fatalf("dedupe send = %+v err=%v", res, err)
	}
	delivered := backend.deliveredMail()
	if len(delivered) != 1 || len(delivered[0].Recipients) != 1 || delivered[0].Recipients[0] != "bob@example.org" {
		t.Fatalf("dedupe recipients = %+v", delivered)
	}

	// DirectTo overrides visible recipient lists (for example MDN submission).
	msg = testOutgoingMessage()
	msg.DirectTo = []string{"direct@example.org"}
	res, err = p.Send(context.Background(), msg)
	if err != nil || res.Status != domain.SendAccepted {
		t.Fatalf("direct send = %+v err=%v", res, err)
	}
	delivered = backend.deliveredMail()
	if len(delivered) != 2 || len(delivered[1].Recipients) != 1 || delivered[1].Recipients[0] != "direct@example.org" {
		t.Fatalf("direct recipients = %+v", delivered)
	}
	if len(res.RecipientOutcomes) != 1 || res.RecipientOutcomes[0].Address != "direct@example.org" {
		t.Fatalf("direct outcomes = %+v", res.RecipientOutcomes)
	}
}

func TestSendPartialRecipientAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		reason string
	}{
		{"permanent 550", 550, "rejected: 550"},
		{"temporary 450", 450, "temporary_failure: 450"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := newTestSMTPBackend()
			backend.rcptErrs["carol@example.org"] = &smtp.SMTPError{
				Code:    tc.code,
				Message: "sensitive provider detail carol@example.org",
			}
			srv := startTestSMTPServer(t, backend, "tls")
			p := mustProvider(t, smtpOnlyConfig(srv, "server"))
			defer p.Close()

			res, err := p.Send(context.Background(), testOutgoingMessage())
			if err != nil {
				t.Fatalf("Send err: %v", err)
			}
			if res.Status != domain.SendPartial {
				t.Fatalf("status = %q res=%+v", res.Status, res)
			}
			if len(res.FailedRecipients) != 1 {
				t.Fatalf("failed recipients = %+v", res.FailedRecipients)
			}
			reason, ok := res.FailedRecipients["carol@example.org"]
			if !ok || reason != tc.reason {
				t.Fatalf("failed reason = %q ok=%v want %q", reason, ok, tc.reason)
			}
			if strings.Contains(reason, "sensitive") || strings.Contains(reason, "carol") {
				t.Fatalf("failed reason leaked provider detail: %q", reason)
			}
			if len(res.RecipientOutcomes) != 3 {
				t.Fatalf("outcomes = %+v", res.RecipientOutcomes)
			}
			if res.RecipientOutcomes[0].Status != "accepted" || res.RecipientOutcomes[1].Status != "rejected" ||
				res.RecipientOutcomes[1].Reason != tc.reason || res.RecipientOutcomes[2].Status != "accepted" {
				t.Fatalf("outcomes = %+v", res.RecipientOutcomes)
			}
			if res.ProviderMessageID != "msg-123@example.org" {
				t.Fatalf("providerMessageId = %q", res.ProviderMessageID)
			}
			delivered := backend.deliveredMail()
			if len(delivered) != 1 {
				t.Fatalf("delivered count = %d", len(delivered))
			}
			if len(delivered[0].Recipients) != 2 || delivered[0].Recipients[0] != "bob@example.org" || delivered[0].Recipients[1] != "bcc@example.org" {
				t.Fatalf("delivered recipients = %v", delivered[0].Recipients)
			}
		})
	}
}

func TestSendAllRejectedSkipsDataAndSentAppend(t *testing.T) {
	imapBackend := newTestIMAPBackend()
	imapBackend.addMailbox("INBOX", 1100)
	imapBackend.addMailbox("Sent", 1101)
	imapSrv := startTestIMAPServer(t, imapBackend, "tls", false)

	backend := newTestSMTPBackend()
	for _, rcpt := range []string{"bob@example.org", "carol@example.org", "bcc@example.org"} {
		backend.rcptErrs[rcpt] = &smtp.SMTPError{Code: 550, Message: "no such user"}
	}
	smtpSrv := startTestSMTPServer(t, backend, "tls")
	cfg := testConfig(imapSrv, smtpSrv, "append")
	p := mustProvider(t, cfg)
	defer p.Close()

	res, err := p.Send(context.Background(), testOutgoingMessage())
	if err != nil {
		t.Fatalf("Send err: %v", err)
	}
	if res.Status != domain.SendRejected {
		t.Fatalf("status = %q res=%+v", res.Status, res)
	}
	if res.Error == "" || res.ProviderMessageID != "" {
		t.Fatalf("rejected result fields = %+v", res)
	}
	if len(res.FailedRecipients) != 3 || len(res.RecipientOutcomes) != 3 {
		t.Fatalf("rejected recipients: failed=%+v outcomes=%+v", res.FailedRecipients, res.RecipientOutcomes)
	}
	for _, rcpt := range []string{"bob@example.org", "carol@example.org", "bcc@example.org"} {
		if res.FailedRecipients[rcpt] != "rejected: 550" {
			t.Fatalf("failed reason for %s = %q", rcpt, res.FailedRecipients[rcpt])
		}
	}
	for _, o := range res.RecipientOutcomes {
		if o.Status != "rejected" || o.Reason != "rejected: 550" {
			t.Fatalf("outcome = %+v", o)
		}
	}
	_, _, _, _, dataCalls := backend.counters()
	if dataCalls != 0 {
		t.Fatalf("DATA must not be sent when all recipients are rejected, dataCalls=%d", dataCalls)
	}
	if len(backend.receivedMail()) != 0 || len(backend.deliveredMail()) != 0 {
		t.Fatalf("rejected send reached DATA")
	}
	if len(imapBackend.mailboxMessages("Sent")) != 0 {
		t.Fatalf("rejected send must not be appended to Sent")
	}
}

func TestSendDataFinalRejectionIsRejected(t *testing.T) {
	for _, code := range []int{554, 451} {
		backend := newTestSMTPBackend()
		backend.dataErr = &smtp.SMTPError{Code: code, Message: "sensitive transaction failure"}
		srv := startTestSMTPServer(t, backend, "tls")
		p := mustProvider(t, smtpOnlyConfig(srv, "server"))
		defer p.Close()

		res, err := p.Send(context.Background(), testOutgoingMessage())
		if err != nil {
			t.Fatalf("Send err: %v", err)
		}
		if res.Status != domain.SendRejected {
			t.Fatalf("code=%d status = %q res=%+v", code, res.Status, res)
		}
		if res.Error != "data_rejected" || res.ProviderMessageID != "" {
			t.Fatalf("code=%d result = %+v", code, res)
		}
		wantReason := smtpCodeReason(code)
		if len(res.FailedRecipients) != 3 || len(res.RecipientOutcomes) != 3 {
			t.Fatalf("code=%d failed=%+v outcomes=%+v", code, res.FailedRecipients, res.RecipientOutcomes)
		}
		for _, o := range res.RecipientOutcomes {
			if o.Status != "rejected" || o.Reason != wantReason {
				t.Fatalf("code=%d outcome = %+v want %q", code, o, wantReason)
			}
		}
		for rcpt, reason := range res.FailedRecipients {
			if reason != wantReason || strings.Contains(reason, "sensitive") {
				t.Fatalf("code=%d failed reason for %s = %q", code, rcpt, reason)
			}
		}
		_, _, _, _, dataCalls := backend.counters()
		if dataCalls != 1 {
			t.Fatalf("code=%d dataCalls = %d", code, dataCalls)
		}
		if len(backend.deliveredMail()) != 0 {
			t.Fatalf("code=%d rejected DATA recorded as delivered", code)
		}
	}
}

func TestSendUnknownAfterDATA(t *testing.T) {
	t.Run("abrupt close after data", func(t *testing.T) {
		backend := newTestSMTPBackend()
		backend.closeAfterData = true
		srv := startTestSMTPServer(t, backend, "tls")
		p := mustProvider(t, smtpOnlyConfig(srv, "server"))
		defer p.Close()

		res, err := p.Send(context.Background(), testOutgoingMessage())
		if err != nil {
			t.Fatalf("Send err: %v", err)
		}
		if res.Status != domain.SendUnknown {
			t.Fatalf("status = %q res=%+v", res.Status, res)
		}
		if res.Error == "" || res.ProviderMessageID != "" {
			t.Fatalf("unknown result = %+v", res)
		}
		if len(res.RecipientOutcomes) != 3 {
			t.Fatalf("outcomes = %+v", res.RecipientOutcomes)
		}
		for _, o := range res.RecipientOutcomes {
			if o.Status != "unknown" {
				t.Fatalf("outcome = %+v", o)
			}
		}
		_, _, _, _, dataCalls := backend.counters()
		if dataCalls != 1 {
			t.Fatalf("must not retry automatically; dataCalls=%d", dataCalls)
		}
		if len(backend.receivedMail()) != 1 {
			t.Fatalf("expected one DATA attempt")
		}
	})

	t.Run("timeout after data", func(t *testing.T) {
		backend := newTestSMTPBackend()
		backend.hangAfterData = 300 * time.Millisecond
		srv := startTestSMTPServer(t, backend, "tls")
		cfg := smtpOnlyConfig(srv, "server")
		cfg.Timeout = 100 * time.Millisecond
		p := mustProvider(t, cfg)
		defer p.Close()

		start := time.Now()
		res, err := p.Send(context.Background(), testOutgoingMessage())
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Send err: %v", err)
		}
		if res.Status != domain.SendUnknown {
			t.Fatalf("status = %q res=%+v", res.Status, res)
		}
		if res.Error != "timeout" {
			t.Fatalf("error = %q res=%+v", res.Error, res)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("timeout took too long: %v", elapsed)
		}
		_, _, _, _, dataCalls := backend.counters()
		if dataCalls != 1 {
			t.Fatalf("must not retry automatically; dataCalls=%d", dataCalls)
		}
	})

	t.Run("context canceled after data", func(t *testing.T) {
		backend := newTestSMTPBackend()
		backend.hangAfterData = 400 * time.Millisecond
		srv := startTestSMTPServer(t, backend, "tls")
		cfg := smtpOnlyConfig(srv, "server")
		cfg.Timeout = 2 * time.Second
		p := mustProvider(t, cfg)
		defer p.Close()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(80 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		res, err := p.Send(ctx, testOutgoingMessage())
		if err != nil {
			t.Fatalf("Send err: %v", err)
		}
		if res.Status != domain.SendUnknown {
			t.Fatalf("status = %q res=%+v", res.Status, res)
		}
		if res.Error != "canceled" {
			t.Fatalf("error = %q res=%+v", res.Error, res)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("cancel did not interrupt promptly")
		}
		_, _, _, _, dataCalls := backend.counters()
		if dataCalls != 1 {
			t.Fatalf("must not retry automatically; dataCalls=%d", dataCalls)
		}
	})
}

func TestSendSentCopyPolicies(t *testing.T) {
	for _, tc := range []struct {
		name      string
		folders   []string
		configure func(cfg *Config)
		want      string
	}{
		{
			name:    "append with folder mapping",
			folders: []string{"INBOX", "Sent Items"},
			configure: func(cfg *Config) {
				cfg.Config.FolderMapping = map[string]string{"sent": "Sent Items"}
			},
			want: "Sent Items",
		},
		{
			name:    "append with SentFolderID",
			folders: []string{"INBOX", "Outbox"},
			configure: func(cfg *Config) {
				cfg.Config.IMAP.SentFolderID = "Outbox"
			},
			want: "Outbox",
		},
		{
			name:    "append default Sent folder",
			folders: []string{"INBOX", "Sent"},
			configure: func(cfg *Config) {
			},
			want: "Sent",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imapBackend := newTestIMAPBackend()
			for i, name := range tc.folders {
				imapBackend.addMailbox(name, uint32(1200+i))
			}
			imapSrv := startTestIMAPServer(t, imapBackend, "tls", false)
			smtpBackend := newTestSMTPBackend()
			smtpSrv := startTestSMTPServer(t, smtpBackend, "tls")
			cfg := testConfig(imapSrv, smtpSrv, "append")
			tc.configure(&cfg)
			p := mustProvider(t, cfg)
			defer p.Close()

			msg := testOutgoingMessage()
			res, err := p.Send(context.Background(), msg)
			if err != nil {
				t.Fatalf("Send err: %v", err)
			}
			if res.Status != domain.SendAccepted || res.Warning != "" || res.ProviderMessageID != "msg-123@example.org" {
				t.Fatalf("result = %+v", res)
			}
			if len(smtpBackend.deliveredMail()) != 1 {
				t.Fatalf("expected one SMTP delivery")
			}
			appended := imapBackend.mailboxMessages(tc.want)
			if len(appended) != 1 {
				t.Fatalf("folder %q appended count = %d", tc.want, len(appended))
			}
			if !bytes.Equal(appended[0].raw, msg.Raw) {
				t.Fatalf("appended raw mismatch")
			}
			if !hasFlag(appended[0].flags, imap.FlagSeen) {
				t.Fatalf("appended message flags = %v, want Seen", appended[0].flags)
			}
			if appended[0].internalDate.IsZero() || time.Since(appended[0].internalDate) > time.Minute {
				t.Fatalf("appended internal date = %v", appended[0].internalDate)
			}
			// Nothing appended anywhere else.
			total := 0
			for _, f := range tc.folders {
				total += len(imapBackend.mailboxMessages(f))
			}
			if total != 1 {
				t.Fatalf("total appended messages = %d", total)
			}
			logins, opened, _, _, _, _ := imapBackend.counters()
			if logins < 1 {
				t.Fatalf("expected IMAP append connection")
			}
			waitFor(t, 2*time.Second, func() bool {
				_, _, closed, _, _, _ := imapBackend.counters()
				return closed >= opened
			}, "append sessions closed")
		})
	}

	t.Run("append failure is a warning on accepted send", func(t *testing.T) {
		imapBackend := newTestIMAPBackend()
		imapBackend.addMailbox("INBOX", 1250)
		imapSrv := startTestIMAPServer(t, imapBackend, "tls", false)
		smtpBackend := newTestSMTPBackend()
		smtpSrv := startTestSMTPServer(t, smtpBackend, "tls")
		cfg := testConfig(imapSrv, smtpSrv, "append")
		p := mustProvider(t, cfg)
		defer p.Close()

		res, err := p.Send(context.Background(), testOutgoingMessage())
		if err != nil {
			t.Fatalf("Send err: %v", err)
		}
		if res.Status != domain.SendAccepted {
			t.Fatalf("status = %q res=%+v", res.Status, res)
		}
		if res.ProviderMessageID != "msg-123@example.org" {
			t.Fatalf("providerMessageId = %q", res.ProviderMessageID)
		}
		if !strings.HasPrefix(res.Warning, "sent copy could not be appended: ") {
			t.Fatalf("warning = %q", res.Warning)
		}
		if strings.Contains(res.Warning, "secret") || strings.Contains(res.Warning, "Sent") && strings.Contains(res.Warning, "127.0.0.1") {
			t.Fatalf("warning not sanitized: %q", res.Warning)
		}
		_, _, _, _, dataCalls := smtpBackend.counters()
		if dataCalls != 1 || len(smtpBackend.deliveredMail()) != 1 {
			t.Fatalf("accepted send must not be resent on append failure")
		}
		if len(imapBackend.mailboxMessages("INBOX")) != 0 {
			t.Fatalf("unexpected INBOX messages")
		}
	})

	t.Run("server policy skips append even if imap unreachable", func(t *testing.T) {
		smtpBackend := newTestSMTPBackend()
		smtpSrv := startTestSMTPServer(t, smtpBackend, "tls")
		cfg := smtpOnlyConfig(smtpSrv, "server")
		p := mustProvider(t, cfg)
		defer p.Close()

		res, err := p.Send(context.Background(), testOutgoingMessage())
		if err != nil {
			t.Fatalf("Send err: %v", err)
		}
		if res.Status != domain.SendAccepted || res.Warning != "" {
			t.Fatalf("server policy result = %+v", res)
		}
		if len(smtpBackend.deliveredMail()) != 1 {
			t.Fatalf("expected SMTP delivery")
		}
	})
}

func TestSendValidationAuthTLSAndPolicy(t *testing.T) {
	t.Run("local validation does not connect", func(t *testing.T) {
		backend := newTestSMTPBackend()
		srv := startTestSMTPServer(t, backend, "tls")
		p := mustProvider(t, smtpOnlyConfig(srv, "server"))
		defer p.Close()
		ctx := context.Background()

		cases := []struct {
			name   string
			mutate func(m *domain.OutgoingMessage)
			want   error
		}{
			{"empty raw", func(m *domain.OutgoingMessage) { m.Raw = nil }, nil},
			{"invalid from", func(m *domain.OutgoingMessage) { m.From.Email = "not-an-address" }, nil},
			{"from with newline", func(m *domain.OutgoingMessage) { m.From.Email = "alice@example.org\r\nX: y" }, nil},
			{"recipient with newline", func(m *domain.OutgoingMessage) {
				m.To = []domain.Address{{Email: "bob@example.org\r\nRCPT TO:<evil@example.org>"}}
			}, nil},
			{"invalid recipient", func(m *domain.OutgoingMessage) { m.To = []domain.Address{{Email: "bad"}} }, nil},
			{"no recipients", func(m *domain.OutgoingMessage) {
				m.To, m.Cc, m.Bcc, m.DirectTo = nil, nil, nil, nil
			}, nil},
			{"too large", func(m *domain.OutgoingMessage) {
				m.Raw = make([]byte, maxSendBytes+1)
			}, domain.ErrTooLarge},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				msg := testOutgoingMessage()
				tc.mutate(&msg)
				res, err := p.Send(ctx, msg)
				if err == nil {
					t.Fatalf("expected validation error, got result %+v", res)
				}
				if res.Status != domain.SendRejected {
					t.Fatalf("result status = %q", res.Status)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Fatalf("error = %v want %v", err, tc.want)
				}
			})
		}
		_, _, opened, _, dataCalls := backend.counters()
		if opened != 0 || dataCalls != 0 {
			t.Fatalf("validation opened connections=%d data=%d", opened, dataCalls)
		}
	})

	t.Run("missing smtp password is rejected locally", func(t *testing.T) {
		backend := newTestSMTPBackend()
		srv := startTestSMTPServer(t, backend, "tls")
		cfg := smtpOnlyConfig(srv, "server")
		cfg.Secrets.SMTPPassword = ""
		p := mustProvider(t, cfg)
		defer p.Close()
		res, err := p.Send(context.Background(), testOutgoingMessage())
		if res.Status != domain.SendRejected || res.Error != "smtp_credentials_missing" || !errors.Is(err, domain.ErrUnauthorized) {
			t.Fatalf("missing password result=%+v err=%v", res, err)
		}
		_, _, opened, _, _ := backend.counters()
		if opened != 0 {
			t.Fatalf("should not connect without password")
		}
	})

	t.Run("reuse imap credentials for smtp", func(t *testing.T) {
		backend := newTestSMTPBackend()
		backend.pass = "reuse-secret"
		srv := startTestSMTPServer(t, backend, "tls")
		cfg := smtpOnlyConfig(srv, "server")
		cfg.Config.SMTP.ReuseIMAP = true
		cfg.Secrets.IMAPPassword = "reuse-secret"
		cfg.Secrets.SMTPPassword = "wrong-password"
		p := mustProvider(t, cfg)
		defer p.Close()
		res, err := p.Send(context.Background(), testOutgoingMessage())
		if err != nil || res.Status != domain.SendAccepted {
			t.Fatalf("reuse credentials send = %+v err=%v", res, err)
		}
	})

	t.Run("wrong password is rejected without data", func(t *testing.T) {
		backend := newTestSMTPBackend()
		srv := startTestSMTPServer(t, backend, "tls")
		cfg := smtpOnlyConfig(srv, "server")
		cfg.Secrets.SMTPPassword = "wrong-password"
		p := mustProvider(t, cfg)
		defer p.Close()
		res, err := p.Send(context.Background(), testOutgoingMessage())
		if err != nil {
			t.Fatalf("Send err = %v", err)
		}
		if res.Status != domain.SendRejected || res.Error != "authentication_failed" {
			t.Fatalf("wrong password result = %+v", res)
		}
		if len(res.FailedRecipients) != 3 {
			t.Fatalf("failed recipients = %+v", res.FailedRecipients)
		}
		authAttempts, authFailures, _, _, dataCalls := backend.counters()
		if authAttempts == 0 || authFailures == 0 || dataCalls != 0 {
			t.Fatalf("auth attempts=%d failures=%d data=%d", authAttempts, authFailures, dataCalls)
		}
	})

	t.Run("starttls required rejects plaintext-only server", func(t *testing.T) {
		backend := newTestSMTPBackend()
		srv := startTestSMTPServer(t, backend, "plain")
		cfg := smtpOnlyConfig(srv, "server")
		cfg.Config.SMTP.TLSMode = "starttls"
		p := mustProvider(t, cfg)
		defer p.Close()
		res, err := p.Send(context.Background(), testOutgoingMessage())
		if err != nil {
			t.Fatalf("Send err = %v", err)
		}
		if res.Status != domain.SendRejected || res.Error != "tls_failed" {
			t.Fatalf("plaintext starttls result = %+v", res)
		}
		authAttempts, _, _, _, dataCalls := backend.counters()
		if authAttempts != 0 || dataCalls != 0 {
			t.Fatalf("plaintext auth attempted=%d data=%d", authAttempts, dataCalls)
		}
	})

	t.Run("implicit tls rejects plaintext-only server", func(t *testing.T) {
		backend := newTestSMTPBackend()
		srv := startTestSMTPServer(t, backend, "plain")
		cfg := smtpOnlyConfig(srv, "server")
		cfg.Config.SMTP.TLSMode = "tls"
		p := mustProvider(t, cfg)
		defer p.Close()
		res, err := p.Send(context.Background(), testOutgoingMessage())
		if err != nil {
			t.Fatalf("Send err = %v", err)
		}
		if res.Status != domain.SendRejected || res.Error != "tls_failed" {
			t.Fatalf("plaintext tls result = %+v", res)
		}
		authAttempts, _, _, _, dataCalls := backend.counters()
		if authAttempts != 0 || dataCalls != 0 {
			t.Fatalf("plaintext auth attempted=%d data=%d", authAttempts, dataCalls)
		}
	})

	t.Run("outbound policy applies to smtp dial", func(t *testing.T) {
		backend := newTestSMTPBackend()
		srv := startTestSMTPServer(t, backend, "tls")

		cfgDeny := smtpOnlyConfig(srv, "server")
		cfgDeny.Policy = outbound.NewPolicy(func() []bootstrap.AllowEntry { return nil })
		pDeny := mustProvider(t, cfgDeny)
		defer pDeny.Close()
		res, err := pDeny.Send(context.Background(), testOutgoingMessage())
		if err != nil {
			t.Fatalf("deny send err = %v", err)
		}
		if res.Status != domain.SendRejected || res.Error != "smtp_unavailable" {
			t.Fatalf("deny policy result = %+v", res)
		}
		authAttempts, _, _, _, dataCalls := backend.counters()
		if authAttempts != 0 || dataCalls != 0 {
			t.Fatalf("policy-denied send contacted smtp: auth=%d data=%d", authAttempts, dataCalls)
		}

		cfgAllow := smtpOnlyConfig(srv, "server")
		cfgAllow.Policy = outbound.NewPolicy(func() []bootstrap.AllowEntry {
			return []bootstrap.AllowEntry{{Service: "smtp", Host: "127.0.0.1", Port: srv.port}}
		})
		pAllow := mustProvider(t, cfgAllow)
		defer pAllow.Close()
		res, err = pAllow.Send(context.Background(), testOutgoingMessage())
		if err != nil || res.Status != domain.SendAccepted {
			t.Fatalf("allowlisted smtp send = %+v err=%v", res, err)
		}
	})
}
