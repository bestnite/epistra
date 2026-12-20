package imap

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"

	"mail/internal/domain"
)

type smtpSession struct {
	client *smtp.Client
	ctx    context.Context
	stop   func() bool
	cancel context.CancelFunc
	once   sync.Once
}

func (s *smtpSession) close() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		if s.client != nil {
			_ = s.client.Quit()
			_ = s.client.Close()
		}
		if s.stop != nil {
			s.stop()
		}
		if s.cancel != nil {
			s.cancel()
		}
	})
}

type sendStageError struct {
	code string
}

func (e *sendStageError) Error() string { return e.code }

func contextCategory(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return ""
}

// connectSMTP establishes a TLS-protected, PLAIN-authenticated SMTP
// connection. It never falls back to plaintext or unauthenticated submission.
func (a *adapter) connectSMTP(parent context.Context) (*smtpSession, error) {
	opCtx, cancel := a.opContext(parent)
	raw, err := a.dialRaw(opCtx, "smtp", a.smtpCfg.Host, a.smtpCfg.Port)
	if err != nil {
		code := "smtp_unavailable"
		if ctxErr := opCtx.Err(); ctxErr != nil {
			if c := contextCategory(ctxErr); c != "" {
				code = c
			} else {
				code = "timeout"
			}
		} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
			code = "timeout"
		}
		cancel()
		return nil, &sendStageError{code: code}
	}
	stop := context.AfterFunc(opCtx, func() { _ = raw.Close() })
	if deadline, ok := opCtx.Deadline(); ok {
		_ = raw.SetDeadline(deadline)
	}
	tlsCfg := a.tlsFor(a.smtpCfg.Host)

	var client *smtp.Client
	if a.smtpCfg.TLSMode == "tls" {
		tlsConn := tls.Client(raw, tlsCfg)
		if err := tlsConn.HandshakeContext(opCtx); err != nil {
			ctxErr := opCtx.Err()
			_ = raw.Close()
			stop()
			cancel()
			code := "tls_failed"
			if ctxErr != nil {
				if c := contextCategory(ctxErr); c != "" {
					code = c
				}
			} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
				code = "timeout"
			}
			return nil, &sendStageError{code: code}
		}
		client = smtp.NewClient(tlsConn)
	} else {
		c, err := smtp.NewClientStartTLS(raw, tlsCfg)
		if err != nil {
			ctxErr := opCtx.Err()
			_ = raw.Close()
			stop()
			cancel()
			code := "tls_failed"
			if ctxErr != nil {
				if c := contextCategory(ctxErr); c != "" {
					code = c
				}
			} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
				code = "timeout"
			}
			return nil, &sendStageError{code: code}
		}
		client = c
	}
	client.CommandTimeout = a.timeout
	client.SubmissionTimeout = a.timeout

	sess := &smtpSession{client: client, ctx: opCtx, stop: stop, cancel: cancel}
	if _, ok := client.TLSConnectionState(); !ok {
		sess.close()
		return nil, &sendStageError{code: "tls_failed"}
	}
	if !client.SupportsAuth("PLAIN") {
		ctxErr := opCtx.Err()
		sess.close()
		if ctxErr != nil {
			code := "timeout"
			if c := contextCategory(ctxErr); c != "" {
				code = c
			}
			return nil, &sendStageError{code: code}
		}
		return nil, &sendStageError{code: "auth_not_supported"}
	}
	if err := client.Auth(sasl.NewPlainClient("", a.smtpCfg.Username, a.smtpPass)); err != nil {
		ctxErr := opCtx.Err()
		sess.close()
		if ctxErr != nil {
			code := "timeout"
			if c := contextCategory(ctxErr); c != "" {
				code = c
			}
			return nil, &sendStageError{code: code}
		}
		return nil, &sendStageError{code: "authentication_failed"}
	}
	return sess, nil
}

func hasHeaderControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func validateOutgoing(msg domain.OutgoingMessage) (string, []string, error) {
	if len(msg.Raw) == 0 {
		return "", nil, domain.NewFieldError("message", "message content is required")
	}
	if int64(len(msg.Raw)) > maxSendBytes {
		return "", nil, domain.Errorf(domain.ErrTooLarge, "message exceeds maximum send size")
	}
	from := strings.TrimSpace(msg.From.Email)
	if from == "" || hasHeaderControl(from) {
		return "", nil, domain.NewFieldError("from", "a valid sender address is required")
	}
	if _, err := domain.NormalizeEmail(from); err != nil {
		return "", nil, domain.NewFieldError("from", "sender address is invalid")
	}

	rawRecipients := make([]string, 0)
	if len(msg.DirectTo) > 0 {
		rawRecipients = append(rawRecipients, msg.DirectTo...)
	} else {
		for _, list := range [][]domain.Address{msg.To, msg.Cc, msg.Bcc} {
			for _, addr := range list {
				rawRecipients = append(rawRecipients, addr.Email)
			}
		}
	}
	if len(rawRecipients) == 0 {
		return "", nil, domain.NewFieldError("recipients", "at least one recipient is required")
	}
	seen := make(map[string]bool, len(rawRecipients))
	recipients := make([]string, 0, len(rawRecipients))
	for _, raw := range rawRecipients {
		addr := strings.TrimSpace(raw)
		if addr == "" || hasHeaderControl(addr) {
			return "", nil, domain.NewFieldError("recipients", "recipient address is invalid")
		}
		normalized, err := domain.NormalizeEmail(addr)
		if err != nil {
			return "", nil, domain.NewFieldError("recipients", "recipient address is invalid")
		}
		if seen[normalized] {
			continue
		}
		seen[normalized] = true
		recipients = append(recipients, addr)
	}
	if len(recipients) == 0 {
		return "", nil, domain.NewFieldError("recipients", "at least one recipient is required")
	}
	return from, recipients, nil
}

func smtpCodeReason(code int) string {
	if code <= 0 {
		return "rejected"
	}
	if code/100 == 4 {
		return fmt.Sprintf("temporary_failure: %d", code)
	}
	return fmt.Sprintf("rejected: %d", code)
}

func asSMTPError(err error) (*smtp.SMTPError, bool) {
	var smtpErr *smtp.SMTPError
	if errors.As(err, &smtpErr) {
		return smtpErr, true
	}
	return nil, false
}

func allRejected(recipients []string, reason, errorText string) domain.SendResult {
	failed := make(map[string]string, len(recipients))
	outcomes := make([]domain.SendRecipientOutcome, 0, len(recipients))
	for _, rcpt := range recipients {
		failed[rcpt] = reason
		outcomes = append(outcomes, domain.SendRecipientOutcome{Address: rcpt, Status: "rejected", Reason: reason})
	}
	return domain.SendResult{
		Status:            domain.SendRejected,
		FailedRecipients:  failed,
		RecipientOutcomes: outcomes,
		Error:             errorText,
	}
}

func rejectAllIncludingAccepted(outcomes []domain.SendRecipientOutcome, failed map[string]string, fallbackReason, errorText string) domain.SendResult {
	nextFailed := make(map[string]string, len(outcomes))
	for k, v := range failed {
		nextFailed[k] = v
	}
	nextOutcomes := make([]domain.SendRecipientOutcome, 0, len(outcomes))
	for _, o := range outcomes {
		if o.Status == "accepted" {
			o.Status = "rejected"
			if fallbackReason != "" {
				o.Reason = fallbackReason
			}
			nextFailed[o.Address] = o.Reason
		} else if o.Status == "rejected" {
			if _, ok := nextFailed[o.Address]; !ok {
				nextFailed[o.Address] = o.Reason
			}
		}
		nextOutcomes = append(nextOutcomes, o)
	}
	return domain.SendResult{
		Status:            domain.SendRejected,
		FailedRecipients:  nextFailed,
		RecipientOutcomes: nextOutcomes,
		Error:             errorText,
	}
}

func unknownAfterDATA(outcomes []domain.SendRecipientOutcome, failed map[string]string, errorCode string) domain.SendResult {
	nextOutcomes := make([]domain.SendRecipientOutcome, 0, len(outcomes))
	for _, o := range outcomes {
		if o.Status == "accepted" {
			o.Status = "unknown"
			o.Reason = errorCode
		}
		nextOutcomes = append(nextOutcomes, o)
	}
	var failedCopy map[string]string
	if len(failed) > 0 {
		failedCopy = make(map[string]string, len(failed))
		for k, v := range failed {
			failedCopy[k] = v
		}
	}
	return domain.SendResult{
		Status:            domain.SendUnknown,
		FailedRecipients:  failedCopy,
		RecipientOutcomes: nextOutcomes,
		Error:             errorCode,
	}
}

func (a *adapter) transportFailureCode(sess *smtpSession, ctx context.Context, err error) string {
	if c := contextCategory(err); c != "" {
		return c
	}
	if ctx != nil {
		if c := contextCategory(ctx.Err()); c != "" {
			return c
		}
	}
	if sess != nil && sess.ctx != nil {
		if c := contextCategory(sess.ctx.Err()); c != "" {
			return c
		}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return "connection_lost"
}

func (a *adapter) rejectRemainingAfterRcptFailure(outcomes []domain.SendRecipientOutcome, allRecipients []string, code string) domain.SendResult {
	nextFailed := make(map[string]string, len(allRecipients))
	reasonByAddr := make(map[string]string, len(outcomes))
	for _, o := range outcomes {
		if o.Reason != "" || o.Status == "rejected" {
			reasonByAddr[o.Address] = o.Reason
		} else {
			reasonByAddr[o.Address] = code
		}
	}
	nextOutcomes := make([]domain.SendRecipientOutcome, 0, len(allRecipients))
	for _, rcpt := range allRecipients {
		reason, ok := reasonByAddr[rcpt]
		if !ok || reason == "" {
			reason = code
		}
		nextFailed[rcpt] = reason
		nextOutcomes = append(nextOutcomes, domain.SendRecipientOutcome{Address: rcpt, Status: "rejected", Reason: reason})
	}
	return domain.SendResult{
		Status:            domain.SendRejected,
		FailedRecipients:  nextFailed,
		RecipientOutcomes: nextOutcomes,
		Error:             code,
	}
}

// Send submits one frozen RFC 5322 message through authenticated SMTP. All
// submission outcomes (accepted, partial, rejected, unknown) are returned in
// SendResult with a nil error; local validation or size failures return an
// error. A rejected Sent-copy append is reported in Warning and never changes
// an accepted/partial submission.
func (a *adapter) Send(ctx context.Context, msg domain.OutgoingMessage) (domain.SendResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	from, recipients, err := validateOutgoing(msg)
	if err != nil {
		code := "invalid_message"
		if errors.Is(err, domain.ErrTooLarge) {
			code = "message_too_large"
		}
		return domain.SendResult{Status: domain.SendRejected, Error: code}, err
	}
	if a.smtpPass == "" {
		return domain.SendResult{Status: domain.SendRejected, Error: "smtp_credentials_missing"},
			domain.Errorf(domain.ErrUnauthorized, "smtp credentials are not configured")
	}

	sess, err := a.connectSMTP(ctx)
	if err != nil {
		code := "smtp_unavailable"
		var stageErr *sendStageError
		if errors.As(err, &stageErr) {
			code = stageErr.code
		} else if c := contextCategory(err); c != "" {
			code = c
		}
		return allRejected(recipients, code, code), nil
	}
	defer sess.close()

	if err := sess.client.Mail(from, nil); err != nil {
		if smtpErr, ok := asSMTPError(err); ok {
			code := "sender_rejected"
			reason := smtpCodeReason(smtpErr.Code)
			return allRejected(recipients, reason, code), nil
		}
		code := a.transportFailureCode(sess, ctx, err)
		return allRejected(recipients, code, code), nil
	}

	outcomes := make([]domain.SendRecipientOutcome, 0, len(recipients))
	var failed map[string]string
	accepted := make([]string, 0, len(recipients))
	for _, rcpt := range recipients {
		err := sess.client.Rcpt(rcpt, nil)
		if err == nil {
			accepted = append(accepted, rcpt)
			outcomes = append(outcomes, domain.SendRecipientOutcome{Address: rcpt, Status: "accepted"})
			continue
		}
		if smtpErr, ok := asSMTPError(err); ok {
			reason := smtpCodeReason(smtpErr.Code)
			if failed == nil {
				failed = make(map[string]string)
			}
			failed[rcpt] = reason
			outcomes = append(outcomes, domain.SendRecipientOutcome{Address: rcpt, Status: "rejected", Reason: reason})
			continue
		}
		// Transport failure during RCPT processing: DATA was never started,
		// so the submission is definitively rejected for all recipients.
		code := a.transportFailureCode(sess, ctx, err)
		return a.rejectRemainingAfterRcptFailure(outcomes, recipients, code), nil
	}
	if len(accepted) == 0 {
		return domain.SendResult{
			Status:            domain.SendRejected,
			FailedRecipients:  failed,
			RecipientOutcomes: outcomes,
			Error:             "all_recipients_rejected",
		}, nil
	}

	dataCmd, err := sess.client.Data()
	if err != nil {
		if smtpErr, ok := asSMTPError(err); ok {
			reason := smtpCodeReason(smtpErr.Code)
			return rejectAllIncludingAccepted(outcomes, failed, reason, "data_rejected"), nil
		}
		code := a.transportFailureCode(sess, ctx, err)
		return rejectAllIncludingAccepted(outcomes, failed, code, code), nil
	}
	if _, err := dataCmd.Write(msg.Raw); err != nil {
		if smtpErr, ok := asSMTPError(err); ok {
			reason := smtpCodeReason(smtpErr.Code)
			return rejectAllIncludingAccepted(outcomes, failed, reason, "data_rejected"), nil
		}
		code := a.transportFailureCode(sess, ctx, err)
		return unknownAfterDATA(outcomes, failed, code), nil
	}
	if _, err := dataCmd.CloseWithResponse(); err != nil {
		if smtpErr, ok := asSMTPError(err); ok {
			// A 4xx/5xx final DATA response is a definitive rejection, not an
			// ambiguous network outcome.
			reason := smtpCodeReason(smtpErr.Code)
			return rejectAllIncludingAccepted(outcomes, failed, reason, "data_rejected"), nil
		}
		code := a.transportFailureCode(sess, ctx, err)
		return unknownAfterDATA(outcomes, failed, code), nil
	}

	status := domain.SendAccepted
	if len(failed) > 0 {
		status = domain.SendPartial
	}
	result := domain.SendResult{
		Status:            status,
		ProviderMessageID: extractMessageID(msg.Raw),
		FailedRecipients:  failed,
		RecipientOutcomes: outcomes,
	}
	// Finish the SMTP conversation before performing the optional IMAP append.
	sess.close()
	if a.sentPolicy == "append" {
		if appendErr := a.appendSent(ctx, msg.Raw); appendErr != nil {
			result.Warning = "sent copy could not be appended: " + appendErrorCategory(appendErr)
		}
	}
	return result, nil
}

func (a *adapter) sentFolderName() string {
	if v := a.mappedFolder(domain.FolderSent); v != "" {
		return v
	}
	if v := strings.TrimSpace(a.imapCfg.SentFolderID); v != "" {
		return v
	}
	return "Sent"
}

func (a *adapter) appendSent(ctx context.Context, raw []byte) error {
	sess, err := a.connectIMAP(ctx)
	if err != nil {
		return err
	}
	defer sess.close()
	cmd := sess.client.Append(a.sentFolderName(), int64(len(raw)), &imap.AppendOptions{
		Flags: []imap.Flag{imap.FlagSeen},
		Time:  time.Now().UTC(),
	})
	if _, err := cmd.Write(raw); err != nil {
		_ = cmd.Close()
		return normalizeIMAPError(sess.ctx, err)
	}
	if err := cmd.Close(); err != nil {
		return normalizeIMAPError(sess.ctx, err)
	}
	if _, err := cmd.Wait(); err != nil {
		return normalizeIMAPError(sess.ctx, err)
	}
	return nil
}

func appendErrorCategory(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, domain.ErrUnauthorized):
		return "authentication_failed"
	case errors.Is(err, domain.ErrUnsupported):
		return "unsupported"
	case errors.Is(err, domain.ErrNotFound):
		return "folder_unavailable"
	case errors.Is(err, domain.ErrTooLarge):
		return "too_large"
	default:
		return "unavailable"
	}
}

// extractMessageID returns the first Message-ID header from the raw message
// without surrounding angle brackets (empty when absent or malformed).
func extractMessageID(raw []byte) string {
	const maxHeaderBytes = 512 << 10
	limited := raw
	if len(limited) > maxHeaderBytes {
		limited = limited[:maxHeaderBytes]
	}
	reader := textproto.NewReader(bufio.NewReader(bytes.NewReader(limited)))
	header, err := reader.ReadMIMEHeader()
	if err != nil && len(header) == 0 {
		return ""
	}
	value := strings.TrimSpace(header.Get("Message-Id"))
	if strings.HasPrefix(value, "<") && strings.HasSuffix(value, ">") && len(value) >= 2 {
		value = strings.TrimSpace(value[1 : len(value)-1])
	}
	if hasHeaderControl(value) {
		return ""
	}
	return value
}
