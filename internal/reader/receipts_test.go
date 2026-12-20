package reader

import (
	"context"
	"errors"
	"strings"
	"testing"

	"mail/internal/domain"
	"mail/internal/mimeparse"
	"mail/internal/settings"
)

func receiptHTML(dntHeaders, extraHeaders string) []byte {
	return rawMessage(dntHeaders+extraHeaders+"Content-Type: text/html; charset=utf-8\r\n", `<p>Please read this</p>`)
}

func TestReceiptPolicyNeverAndAskDisplay(t *testing.T) {
	// Default policy never: request is identified but suppressed, no target shown.
	e := newTestEnv(t, receiptHTML("Disposition-Notification-To: sender@example.com\r\n", ""), baseCaps())
	d := e.detail("html")
	rc := d.Viewer.Shortcuts.Receipt
	if !rc.Requested || rc.Policy != "never" || rc.Target != "" || rc.CanSend || rc.SuppressedReason != "policy_never" || rc.AlreadySent {
		t.Errorf("receipt shortcut (never) = %+v", rc)
	}
	if !strings.Contains(rc.Limitation, "provider") {
		t.Errorf("limitation not disclosed from capability: %q", rc.Limitation)
	}
	if e.sender.count() != 0 || len(e.receipts()) != 0 || e.store.flagUpdates != 0 || e.dkimCount() != 0 {
		t.Errorf("Detail under never policy had side effects")
	}
	res, err := e.svc.SendReceipt(context.Background(), "sess1", e.msgID, "send")
	if err != nil || res.Status != "suppressed" || res.Detail != "policy_never" {
		t.Errorf("send under never = %+v err=%v", res, err)
	}
	if e.sender.count() != 0 || len(e.receipts()) != 0 {
		t.Errorf("never policy sent or claimed")
	}
	res, err = e.svc.SendReceipt(context.Background(), "sess1", e.msgID, "decline")
	if err != nil || res.Status != "declined" {
		t.Errorf("decline = %+v err=%v", res, err)
	}
	if _, err := e.svc.SendReceipt(context.Background(), "sess1", e.msgID, "maybe"); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("invalid decision error = %v", err)
	}

	// Ask policy: target and policy are shown, but Detail never sends.
	e2 := newTestEnv(t, receiptHTML("Disposition-Notification-To: Sender <sender@example.com>\r\n", ""), baseCaps())
	e2.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")
	d2 := e2.detail("html")
	rc2 := d2.Viewer.Shortcuts.Receipt
	if !rc2.Requested || rc2.Policy != "ask" || rc2.Target != "sender@example.com" || !rc2.CanSend || rc2.SuppressedReason != "" || rc2.AlreadySent {
		t.Errorf("receipt shortcut (ask) = %+v", rc2)
	}
	if e2.sender.count() != 0 || len(e2.receipts()) != 0 || e2.store.flagUpdates != 0 {
		t.Errorf("Detail under ask policy sent or wrote something")
	}
	// Explicit decline sends nothing and creates no claim.
	res, err = e2.svc.SendReceipt(context.Background(), "sess1", e2.msgID, "decline")
	if err != nil || res.Status != "declined" {
		t.Errorf("ask decline = %+v err=%v", res, err)
	}
	if e2.sender.count() != 0 || len(e2.receipts()) != 0 {
		t.Errorf("decline sent or claimed")
	}

	// Capability without read-receipt note leaves limitation empty.
	e3 := newTestEnv(t, receiptHTML("Disposition-Notification-To: sender@example.com\r\n", ""), baseCaps())
	caps := baseCaps()
	caps.ReadReceipts = false
	e3.provider.caps = caps
	if lim := e3.detail("html").Viewer.Shortcuts.Receipt.Limitation; lim != "" {
		t.Errorf("unexpected limitation without capability: %q", lim)
	}
}

func TestReceiptSendBuildsRFC8098MDNAndDedupes(t *testing.T) {
	raw := rawMessage(
		"Disposition-Notification-To: sender@example.com\r\nContent-Type: text/html; charset=utf-8\r\n",
		`<p>Secret original body that must not be quoted</p>`)
	e := newTestEnv(t, raw, baseCaps())
	e.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")

	res, err := e.svc.SendReceipt(context.Background(), "sess1", e.msgID, "send")
	if err != nil {
		t.Fatalf("SendReceipt: %v", err)
	}
	if res.Status != "sent" || res.AttemptID != "att_1" {
		t.Errorf("SendReceipt result = %+v", res)
	}
	if e.sender.count() != 1 {
		t.Fatalf("sender calls = %d", e.sender.count())
	}
	sent := e.sender.last()
	if sent.mailboxID != "mb1" || sent.msg.MailboxID != "mb1" {
		t.Errorf("sent mailbox = %+v", sent)
	}
	if sent.msg.From.Email != "me@example.org" || len(sent.msg.To) != 1 || sent.msg.To[0].Email != "sender@example.com" {
		t.Errorf("sent envelope = From %+v To %+v", sent.msg.From, sent.msg.To)
	}
	if len(sent.msg.DirectTo) != 1 || sent.msg.DirectTo[0] != "sender@example.com" {
		t.Errorf("DirectTo = %+v", sent.msg.DirectTo)
	}
	if sent.msg.Subject != "Read receipt: Test message" {
		t.Errorf("subject = %q", sent.msg.Subject)
	}
	if len(sent.msg.Raw) == 0 {
		t.Fatalf("empty raw MDN")
	}
	if strings.Contains(string(sent.msg.Raw), "Secret original body") {
		t.Errorf("MDN quotes the original body")
	}
	parsed, err := mimeparse.Parse(sent.msg.Raw)
	if err != nil {
		t.Fatalf("parse MDN: %v", err)
	}
	if !strings.Contains(strings.ToLower(parsed.ContentType), "multipart/report") {
		t.Errorf("MDN content type = %q", parsed.ContentType)
	}
	ctHeader := parsed.RawHeader("Content-Type")
	if !strings.Contains(strings.ToLower(ctHeader), "report-type=disposition-notification") {
		t.Errorf("MDN content-type header = %q", ctHeader)
	}
	if len(parsed.Headers) < 6 || parsed.Headers[0].Name != "From" || parsed.Headers[1].Name != "To" {
		t.Errorf("MDN headers = %+v", parsed.Headers)
	}
	if parsed.From == nil || parsed.From.Email != "me@example.org" {
		t.Errorf("MDN From = %+v", parsed.From)
	}
	if len(parsed.To) != 1 || parsed.To[0].Email != "sender@example.com" {
		t.Errorf("MDN To = %+v", parsed.To)
	}
	if parsed.MessageID == "" || !strings.HasPrefix(parsed.MessageID, "<") {
		t.Errorf("MDN Message-ID = %q", parsed.MessageID)
	}
	if parsed.RawHeader("In-Reply-To") != "" && parsed.RawHeader("References") != "" {
		t.Errorf("MDN should be a fresh message")
	}
	if len(parsed.Parts) != 2 {
		t.Fatalf("MDN parts = %+v", parsed.Parts)
	}
	if parsed.Parts[0].ContentType != "text/plain" || parsed.Parts[1].ContentType != "message/disposition-notification" {
		t.Errorf("MDN part types = %+v", parsed.Parts)
	}
	human, _, _, _, err := mimeparse.PartBytes(sent.msg.Raw, parsed.Parts[0].PartID)
	if err != nil || !strings.Contains(strings.ToLower(string(human)), "displayed") {
		t.Errorf("MDN human part = %q err=%v", human, err)
	}
	mdnPart, _, _, _, err := mimeparse.PartBytes(sent.msg.Raw, parsed.Parts[1].PartID)
	if err != nil {
		t.Fatalf("MDN report part: %v", err)
	}
	mdn := string(mdnPart)
	for _, want := range []string{
		"Reporting-UA: mail-web; 1.0",
		"Final-Recipient: rfc822; me@example.org",
		"Original-Message-ID: <m1@example.com>",
		"Disposition: manual-action/MDN-sent-manually; displayed",
	} {
		if !strings.Contains(mdn, want) {
			t.Errorf("MDN report missing %q:\n%s", want, mdn)
		}
	}
	// Receipt record persisted and dedupe works.
	recs := e.receipts()
	if len(recs) != 1 || recs[0].Status != "sent" || recs[0].AttemptID != "att_1" || recs[0].Recipient != "sender@example.com" {
		t.Errorf("receipt record = %+v", recs)
	}
	res2, err := e.svc.SendReceipt(context.Background(), "sess1", e.msgID, "send")
	if err != nil || res2.Status != "already_sent" || res2.AttemptID != "att_1" {
		t.Errorf("second SendReceipt = %+v err=%v", res2, err)
	}
	if e.sender.count() != 1 || len(e.receipts()) != 1 {
		t.Errorf("second send duplicated: sender=%d receipts=%d", e.sender.count(), len(e.receipts()))
	}
	// Detail now reports AlreadySent and disables sending.
	rc := e.detail("html").Viewer.Shortcuts.Receipt
	if !rc.AlreadySent || rc.CanSend || rc.SuppressedReason != "already_sent" || rc.Target != "sender@example.com" {
		t.Errorf("receipt shortcut after send = %+v", rc)
	}
}

func TestReceiptFailureNeverResendsAndStatusMapping(t *testing.T) {
	e := newTestEnv(t, receiptHTML("Disposition-Notification-To: sender@example.com\r\n", ""), baseCaps())
	e.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")
	e.sender.attempt = &domain.SendAttempt{ID: "att_fail", Status: string(domain.SendRejected)}
	res, err := e.svc.SendReceipt(context.Background(), "sess1", e.msgID, "send")
	if err != nil || res.Status != "failed" || res.AttemptID != "att_fail" {
		t.Errorf("rejected send = %+v err=%v", res, err)
	}
	if len(e.receipts()) != 1 || e.receipts()[0].Status != "failed" {
		t.Errorf("failed record = %+v", e.receipts())
	}
	// Even after a failure, no second receipt is ever sent for this recipient.
	e.sender.attempt = &domain.SendAttempt{ID: "att_ok", Status: string(domain.SendAccepted)}
	res2, err := e.svc.SendReceipt(context.Background(), "sess1", e.msgID, "send")
	if err != nil || res2.Status != "suppressed" || res2.Detail != "already_attempted" {
		t.Errorf("second send after failure = %+v err=%v", res2, err)
	}
	if e.sender.count() != 1 {
		t.Errorf("receipt after failure was resent: %d", e.sender.count())
	}
	rc := e.detail("html").Viewer.Shortcuts.Receipt
	if rc.CanSend || rc.AlreadySent || rc.SuppressedReason != "already_attempted" {
		t.Errorf("shortcut after failed send = %+v", rc)
	}

	// Unknown send outcome maps to unknown.
	e2 := newTestEnv(t, receiptHTML("Disposition-Notification-To: sender@example.com\r\n", ""), baseCaps())
	e2.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")
	e2.sender.attempt = &domain.SendAttempt{ID: "att_unknown", Status: string(domain.SendUnknown)}
	res, err = e2.svc.SendReceipt(context.Background(), "sess1", e2.msgID, "send")
	if err != nil || res.Status != "unknown" || res.AttemptID != "att_unknown" {
		t.Errorf("unknown send = %+v err=%v", res, err)
	}
	if recs := e2.receipts(); len(recs) != 1 || recs[0].Status != "unknown" {
		t.Errorf("unknown receipt record = %+v", recs)
	}
	// Sender error with no attempt -> failed; partial -> failed.
	e3 := newTestEnv(t, receiptHTML("Disposition-Notification-To: sender@example.com\r\n", ""), baseCaps())
	e3.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")
	e3.sender.attempt = nil
	e3.sender.err = errors.New("provider down")
	res, err = e3.svc.SendReceipt(context.Background(), "sess1", e3.msgID, "send")
	if err != nil || res.Status != "failed" || res.AttemptID != "" {
		t.Errorf("send error = %+v err=%v", res, err)
	}
	e4 := newTestEnv(t, receiptHTML("Disposition-Notification-To: sender@example.com\r\n", ""), baseCaps())
	e4.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")
	e4.sender.attempt = &domain.SendAttempt{ID: "att_partial", Status: string(domain.SendPartial)}
	res, err = e4.svc.SendReceipt(context.Background(), "sess1", e4.msgID, "send")
	if err != nil || res.Status != "failed" || res.AttemptID != "att_partial" {
		t.Errorf("partial send = %+v err=%v", res, err)
	}
}

func TestReceiptSuppressionReceiptMessageAutoAndJunk(t *testing.T) {
	mdnRaw := []byte("From: sender@example.com\r\n" +
		"To: me@example.org\r\n" +
		"Subject: Read receipt: Hello\r\n" +
		"Disposition-Notification-To: sender@example.com\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/report; report-type=disposition-notification; boundary=\"b\"\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nhuman\r\n" +
		"--b\r\nContent-Type: message/disposition-notification\r\n\r\nDisposition: manual-action/MDN-sent-manually; displayed\r\n--b--\r\n")
	e := newTestEnv(t, mdnRaw, baseCaps())
	e.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")
	rc := e.detail("html").Viewer.Shortcuts.Receipt
	if !rc.Requested || rc.SuppressedReason != "receipt_message" || rc.CanSend || rc.Target != "" {
		t.Errorf("receipt-message shortcut = %+v", rc)
	}
	res, err := e.svc.SendReceipt(context.Background(), "sess1", e.msgID, "send")
	if err != nil || res.Status != "suppressed" || res.Detail != "receipt_message" {
		t.Errorf("receipt-to-receipt send = %+v err=%v", res, err)
	}
	if e.sender.count() != 0 || len(e.receipts()) != 0 {
		t.Errorf("answered a receipt")
	}

	// Auto-Submitted (anything other than "no") suppresses.
	e2 := newTestEnv(t, receiptHTML("Disposition-Notification-To: sender@example.com\r\nAuto-Submitted: auto-replied\r\n", ""), baseCaps())
	e2.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")
	rc2 := e2.detail("html").Viewer.Shortcuts.Receipt
	if rc2.SuppressedReason != "auto_submitted" || rc2.CanSend {
		t.Errorf("auto-submitted shortcut = %+v", rc2)
	}
	res, err = e2.svc.SendReceipt(context.Background(), "sess1", e2.msgID, "send")
	if err != nil || res.Status != "suppressed" || res.Detail != "auto_submitted" || e2.sender.count() != 0 {
		t.Errorf("auto-submitted send = %+v err=%v sender=%d", res, err, e2.sender.count())
	}

	// Auto-Submitted: no is ordinary mail.
	e3 := newTestEnv(t, receiptHTML("Disposition-Notification-To: sender@example.com\r\nAuto-Submitted: no\r\n", ""), baseCaps())
	e3.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")
	if rc3 := e3.detail("html").Viewer.Shortcuts.Receipt; !rc3.CanSend || rc3.SuppressedReason != "" {
		t.Errorf("auto-submitted no should be eligible: %+v", rc3)
	}

	// Junk and phishing disable receipts.
	e4 := newTestEnv(t, receiptHTML("Disposition-Notification-To: sender@example.com\r\n", ""), baseCaps())
	e4.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")
	e4.cacheMeta(true, false)
	rc4 := e4.detail("html").Viewer.Shortcuts.Receipt
	if rc4.SuppressedReason != "junk" || rc4.CanSend || rc4.Target != "" {
		t.Errorf("junk receipt shortcut = %+v", rc4)
	}
	res, err = e4.svc.SendReceipt(context.Background(), "sess1", e4.msgID, "send")
	if err != nil || res.Status != "suppressed" || res.Detail != "junk" || e4.sender.count() != 0 {
		t.Errorf("junk receipt send = %+v err=%v", res, err)
	}
	e5 := newTestEnv(t, receiptHTML("Disposition-Notification-To: sender@example.com\r\n", ""), baseCaps())
	e5.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")
	e5.cacheMeta(false, true)
	if rc5 := e5.detail("html").Viewer.Shortcuts.Receipt; rc5.SuppressedReason != "phishing" || rc5.CanSend {
		t.Errorf("phishing receipt shortcut = %+v", rc5)
	}
	res, err = e5.svc.SendReceipt(context.Background(), "sess1", e5.msgID, "send")
	if err != nil || res.Status != "suppressed" || res.Detail != "phishing" {
		t.Errorf("phishing receipt send = %+v err=%v", res, err)
	}
}

func TestReceiptAmbiguousTargets(t *testing.T) {
	cases := []struct {
		name    string
		headers string
		reason  string
		target  string
		canSend bool
	}{
		{
			name:    "two headers",
			headers: "Disposition-Notification-To: a@example.com\r\nDisposition-Notification-To: b@example.org\r\n",
			reason:  "multiple_targets",
		},
		{
			name:    "two addresses one header",
			headers: "Disposition-Notification-To: a@example.com, b@example.org\r\n",
			reason:  "ambiguous_target",
		},
		{
			name:    "invalid address",
			headers: "Disposition-Notification-To: Not An Address\r\n",
			reason:  "ambiguous_target",
		},
		{
			name:    "display name single valid",
			headers: "Disposition-Notification-To: \"Owner\" <owner@example.com>\r\n",
			target:  "owner@example.com",
			canSend: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, receiptHTML(tc.headers, ""), baseCaps())
			e.settings.setStr("mb1", settings.KeyReceiptPolicy, "ask")
			rc := e.detail("html").Viewer.Shortcuts.Receipt
			if !rc.Requested || rc.CanSend != tc.canSend || rc.SuppressedReason != tc.reason {
				t.Errorf("shortcut = %+v", rc)
			}
			if tc.canSend {
				if rc.Target != tc.target {
					t.Errorf("target = %q", rc.Target)
				}
				res, err := e.svc.SendReceipt(context.Background(), "sess1", e.msgID, "send")
				if err != nil || res.Status != "sent" || e.sender.count() != 1 {
					t.Errorf("send = %+v err=%v sender=%d", res, err, e.sender.count())
				}
				if sent := e.sender.last(); sent == nil || len(sent.msg.To) != 1 || sent.msg.To[0].Email != tc.target {
					t.Errorf("sent to = %+v", sent)
				}
				return
			}
			if rc.Target != "" {
				t.Errorf("ambiguous target was exposed: %q", rc.Target)
			}
			res, err := e.svc.SendReceipt(context.Background(), "sess1", e.msgID, "send")
			if err != nil || res.Status != "suppressed" || res.Detail != tc.reason {
				t.Errorf("send = %+v err=%v", res, err)
			}
			if e.sender.count() != 0 || len(e.receipts()) != 0 {
				t.Errorf("ambiguous receipt sent/claimed")
			}
		})
	}
}
