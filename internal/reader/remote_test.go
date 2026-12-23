package reader

import (
	"context"
	"errors"
	"strings"
	"testing"

	"mail/internal/domain"
	"mail/internal/settings"
)

const remoteHTML = `<p><img src="https://logo.example.net/a.png" alt="Logo"></p>` +
	`<p><img src="https://track.example.com/open?token=SECRET" alt="Pixel"></p>`

func rawMessage(headers, body string) []byte {
	base := "From: Sender <sender@example.com>\r\n" +
		"To: me@example.org\r\n" +
		"Subject: Test message\r\n" +
		"Date: Tue, 15 Apr 2025 10:30:00 +0800\r\n" +
		"Message-ID: <m1@example.com>\r\n" +
		"MIME-Version: 1.0\r\n"
	return []byte(base + headers + "\r\n" + body)
}

func htmlMessage(extraHeaders, htmlBody string) []byte {
	return rawMessage(extraHeaders+"Content-Type: text/html; charset=utf-8\r\n", htmlBody)
}

func (e *testEnv) clearExceptions() {
	e.settings.mu.Lock()
	defer e.settings.mu.Unlock()
	e.settings.globalEx = nil
	e.settings.mbEx = map[string][]domain.PrivacyException{}
	e.settings.resolves = nil
}

func (e *testEnv) grant(target RemoteGrantTarget, imageIDs ...int) *Detail {
	e.t.Helper()
	d, err := e.svc.GrantRemote(context.Background(), "sess1", e.msgID, target, imageIDs)
	if err != nil {
		e.t.Fatalf("GrantRemote: %v", err)
	}
	return d
}

func TestRemoteDefaultBlockAndLazyDKIM(t *testing.T) {
	e := newTestEnv(t, htmlMessage("", remoteHTML), baseCaps())
	d := e.detail("")
	r := d.Viewer.Remote
	if !r.Blocked || r.DefaultPolicy != "block" || len(r.Images) != 2 || len(r.Sites) != 2 {
		t.Fatalf("remote = %+v", r)
	}
	for _, img := range r.Images {
		if !img.Blocked || img.URL != "" {
			t.Errorf("blocked image exposed URL: %+v", img)
		}
	}
	if r.Images[1].Origin != "https://track.example.com" || r.Images[1].Alt != "Pixel" {
		t.Errorf("image metadata = %+v", r.Images[1])
	}
	for _, s := range r.Sites {
		if s.Decision != "block" || !s.Eligible || s.Count != 1 {
			t.Errorf("site = %+v", s)
		}
		if len(s.Reasons) == 0 || s.Reasons[0] != "default_block" {
			t.Errorf("site reasons = %+v", s.Reasons)
		}
		if strings.Contains(s.Origin, "SECRET") || strings.Contains(s.Host, "/") {
			t.Errorf("site leaked path/query: %+v", s)
		}
	}
	if e.dkimCount() != 0 {
		t.Errorf("default block triggered DKIM verification")
	}
	if e.poster.count() != 0 || e.sender.count() != 0 || e.store.messageWrite != 0 {
		t.Errorf("Detail had side effects")
	}
}

func TestRemoteDefaultAllowIndependentOfAuth(t *testing.T) {
	e := newTestEnv(t, htmlMessage("", remoteHTML), baseCaps())
	e.settings.setStr("", settings.KeyRemoteDefault, "allow")
	d := e.detail("html")
	r := d.Viewer.Remote
	if r.Blocked || r.DefaultPolicy != "allow" {
		t.Fatalf("remote = %+v", r)
	}
	if r.Images[0].URL != "https://logo.example.net/a.png" || r.Images[1].URL == "" {
		t.Errorf("allowed images missing URL: %+v", r.Images)
	}
	for _, s := range r.Sites {
		if s.Decision != "allow" || !s.Eligible {
			t.Errorf("site = %+v", s)
		}
	}
	if e.dkimCount() != 0 {
		t.Errorf("default allow should not require DKIM evidence")
	}
}

func TestRemoteExceptionPrecedenceAndBlocks(t *testing.T) {
	e := newTestEnv(t, htmlMessage("", remoteHTML), baseCaps())
	e.settings.addException("", domain.PrivacyException{Type: "resource_origin", Value: "https://logo.example.net", Decision: "allow"})
	d := e.detail("html")
	if d.Viewer.Remote.Images[0].Blocked || d.Viewer.Remote.Images[0].URL != "https://logo.example.net/a.png" {
		t.Errorf("origin allow did not apply: %+v", d.Viewer.Remote.Images[0])
	}
	if !d.Viewer.Remote.Images[1].Blocked || d.Viewer.Remote.Images[1].URL != "" {
		t.Errorf("tracker should remain blocked: %+v", d.Viewer.Remote.Images[1])
	}
	if d.Viewer.Remote.Sites[0].Decision != "allow" || d.Viewer.Remote.Sites[1].Decision != "block" {
		t.Errorf("site decisions = %+v", d.Viewer.Remote.Sites)
	}

	// Mailbox decision for the same key replaces the global decision.
	e.settings.addException("mb1", domain.PrivacyException{Type: "resource_origin", Value: "https://logo.example.net", Decision: "block"})
	d = e.detail("html")
	if !d.Viewer.Remote.Images[0].Blocked || d.Viewer.Remote.Images[0].URL != "" {
		t.Errorf("mailbox block did not replace global allow: %+v", d.Viewer.Remote.Images[0])
	}
	if !strings.Contains(d.Viewer.Remote.Images[0].Reason, "origin_block") {
		t.Errorf("reason = %q", d.Viewer.Remote.Images[0].Reason)
	}

	// Global block replaced by mailbox allow.
	e.clearExceptions()
	e.settings.addException("", domain.PrivacyException{Type: "resource_origin", Value: "https://logo.example.net", Decision: "block"})
	e.settings.addException("mb1", domain.PrivacyException{Type: "resource_origin", Value: "https://logo.example.net", Decision: "allow"})
	d = e.detail("html")
	if d.Viewer.Remote.Images[0].Blocked {
		t.Errorf("mailbox allow did not replace global block: %+v", d.Viewer.Remote.Images[0])
	}

	// Sender-domain allow requires aligned DKIM; sender allow with evidence
	// applies; explicit block on either dimension wins.
	e.clearExceptions()
	e.settings.addException("", domain.PrivacyException{Type: "sender_domain", Value: "example.com", Decision: "allow"})
	d = e.detail("html")
	if d.Viewer.Remote.Images[0].URL == "" || !strings.Contains(d.Viewer.Remote.Images[0].Reason, "sender_allow") {
		t.Errorf("sender domain allow with aligned DKIM should allow: %+v", d.Viewer.Remote.Images[0])
	}
	if e.dkimCount() == 0 {
		t.Errorf("sender allow should compute DKIM evidence")
	}

	// Unaligned signature -> no evidence -> blocked.
	e.clearExceptions()
	e.settings.addException("", domain.PrivacyException{Type: "sender_domain", Value: "example.com", Decision: "allow"})
	e.advance(senderAuthCacheTTL)
	e.setDKIM(DKIMSignature{Domain: "other.net", HeaderKeys: []string{"from", "subject"}})
	d = e.detail("html")
	if d.Viewer.Remote.Images[0].URL != "" || !strings.Contains(d.Viewer.Remote.Images[0].Reason, "sender_allow_unverified") {
		t.Errorf("unaligned DKIM should not satisfy sender allow: %+v", d.Viewer.Remote.Images[0])
	}
	// Verifier failure also yields no evidence.
	e.dkimFn = func(ctx context.Context, raw []byte) ([]DKIMSignature, error) { return nil, errors.New("dns") }
	d = e.detail("html")
	if d.Viewer.Remote.Images[0].URL != "" {
		t.Errorf("DKIM error should not allow sender: %+v", d.Viewer.Remote.Images[0])
	}
	e.dkimFn = nil
	e.setDKIM(DKIMSignature{Domain: "mail.example.com", HeaderKeys: []string{"from"}})
	d = e.detail("html")
	if d.Viewer.Remote.Images[0].URL == "" {
		t.Errorf("aligned organizational subdomain should satisfy sender allow: %+v", d.Viewer.Remote.Images[0])
	}

	// Sender decision precedes sender-domain decision.
	e.clearExceptions()
	e.settings.addException("", domain.PrivacyException{Type: "sender_domain", Value: "example.com", Decision: "block"})
	e.settings.addException("", domain.PrivacyException{Type: "sender", Value: "sender@example.com", Decision: "allow"})
	d = e.detail("html")
	if d.Viewer.Remote.Images[0].URL == "" {
		t.Errorf("exact sender allow must precede domain block: %+v", d.Viewer.Remote.Images[0])
	}
	e.settings.mu.Lock()
	resolves := append([]string(nil), e.settings.resolves...)
	e.settings.mu.Unlock()
	if len(resolves) == 0 || resolves[0] != "sender|sender@example.com" {
		t.Errorf("resolver order = %+v", resolves)
	}
	for _, r := range resolves {
		if r == "sender_domain|example.com" {
			t.Errorf("sender domain should not be resolved when exact sender matched: %+v", resolves)
		}
	}

	// Explicit domain block with valid DKIM still blocks.
	e.clearExceptions()
	e.settings.addException("", domain.PrivacyException{Type: "sender_domain", Value: "example.com", Decision: "block"})
	e.setDKIM(DKIMSignature{Domain: "example.com", HeaderKeys: []string{"from"}})
	d = e.detail("html")
	if d.Viewer.Remote.Images[0].URL != "" || !strings.Contains(d.Viewer.Remote.Images[0].Reason, "sender_block") {
		t.Errorf("block must win over DKIM: %+v", d.Viewer.Remote.Images[0])
	}

	// Origin block wins even with a valid sender allow.
	e.clearExceptions()
	e.settings.addException("", domain.PrivacyException{Type: "resource_origin", Value: "https://logo.example.net", Decision: "block"})
	e.settings.addException("", domain.PrivacyException{Type: "sender", Value: "sender@example.com", Decision: "allow"})
	e.setDKIM(DKIMSignature{Domain: "example.com", HeaderKeys: []string{"from"}})
	d = e.detail("html")
	if d.Viewer.Remote.Images[0].URL != "" || !strings.Contains(d.Viewer.Remote.Images[0].Reason, "origin_block") {
		t.Errorf("origin block must win: %+v", d.Viewer.Remote.Images[0])
	}
	if !strings.Contains(d.Viewer.Remote.Images[1].Reason, "sender_allow") || d.Viewer.Remote.Images[1].URL == "" {
		t.Errorf("tracker should be allowed by sender allow: %+v", d.Viewer.Remote.Images[1])
	}

	// Sender block wins even with an origin allow and valid DKIM.
	e.clearExceptions()
	e.settings.addException("", domain.PrivacyException{Type: "resource_origin", Value: "https://logo.example.net", Decision: "allow"})
	e.settings.addException("", domain.PrivacyException{Type: "sender", Value: "sender@example.com", Decision: "block"})
	d = e.detail("html")
	for _, img := range d.Viewer.Remote.Images {
		if img.URL != "" || !strings.Contains(img.Reason, "sender_block") {
			t.Errorf("sender block must win over origin allow: %+v", img)
		}
	}
	// A block exception for the sender prevents an origin grant from unblocking.
	if _, err := e.svc.GrantRemote(context.Background(), "sess1", e.msgID, RemoteGrantTarget{Type: "origin", Value: "https://logo.example.net"}, nil); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "blocked_by_exception" {
		t.Errorf("origin grant under sender block = %v reason=%q", err, ReasonOf(err))
	}
}

func TestRemoteExactOriginPortIDNNoSubdomain(t *testing.T) {
	html := `<p><img src="https://bücher.example:8443/img.png" alt="IDN"></p>` +
		`<p><img src="https://sub.logo.example.net/x.png" alt="Sub"></p>`
	e := newTestEnv(t, htmlMessage("", html), baseCaps())

	// No exception: blocked with normalized punycode origin and explicit port.
	d := e.detail("html")
	if d.Viewer.Remote.Images[0].Origin != "https://xn--bcher-kva.example:8443" {
		t.Errorf("IDN origin = %q", d.Viewer.Remote.Images[0].Origin)
	}
	e.settings.mu.Lock()
	resolves := append([]string(nil), e.settings.resolves...)
	e.settings.mu.Unlock()
	foundExact := false
	for _, r := range resolves {
		if r == "resource_origin|https://xn--bcher-kva.example:8443" {
			foundExact = true
		}
	}
	if !foundExact {
		t.Errorf("resolver did not receive normalized origin: %+v", resolves)
	}

	// Exception without the port does not match the :8443 origin.
	e.clearExceptions()
	e.settings.addException("", domain.PrivacyException{Type: "resource_origin", Value: "https://xn--bcher-kva.example", Decision: "allow"})
	e.settings.addException("", domain.PrivacyException{Type: "resource_origin", Value: "https://logo.example.net", Decision: "allow"})
	d = e.detail("html")
	if d.Viewer.Remote.Images[0].URL != "" {
		t.Errorf("origin exception without port must not match :8443: %+v", d.Viewer.Remote.Images[0])
	}
	if d.Viewer.Remote.Images[1].URL != "" {
		t.Errorf("origin allow must not expand to subdomains: %+v", d.Viewer.Remote.Images[1])
	}

	// Exact port origin allows only that image; explicit port :443 normalizes away.
	e.clearExceptions()
	e.settings.addException("", domain.PrivacyException{Type: "resource_origin", Value: "https://xn--bcher-kva.example:8443", Decision: "allow"})
	e.settings.addException("", domain.PrivacyException{Type: "resource_origin", Value: "https://sub.logo.example.net:443", Decision: "allow"})
	d = e.detail("html")
	if d.Viewer.Remote.Images[0].URL == "" || d.Viewer.Remote.Images[1].URL == "" {
		t.Errorf("exact origins should allow both: %+v", d.Viewer.Remote.Images)
	}
}

func TestRemoteIneligibleImages(t *testing.T) {
	html := `<p><img src="http://insecure.example/x.png" alt="HTTP"></p>` +
		`<p><img src="https://user:pass@secret.example/x.png?token=T" alt="Creds"></p>` +
		`<blockquote><img src="https://quoted.example/pixel.gif" alt="Quoted"></blockquote>`
	e := newTestEnv(t, htmlMessage("", html), baseCaps())
	e.settings.setStr("", settings.KeyRemoteDefault, "allow")
	d := e.detail("html")
	imgs := d.Viewer.Remote.Images
	if len(imgs) != 3 {
		t.Fatalf("images = %+v", imgs)
	}
	if imgs[0].Blocked != true || imgs[0].URL != "" || !strings.Contains(imgs[0].Reason, "not_https") {
		t.Errorf("http image = %+v", imgs[0])
	}
	if imgs[1].Blocked != true || imgs[1].URL != "" || !strings.Contains(imgs[1].Reason, "userinfo") {
		t.Errorf("userinfo image = %+v", imgs[1])
	}
	if imgs[2].Blocked != true || imgs[2].URL != "" || !strings.Contains(imgs[2].Reason, "quoted") {
		t.Errorf("quoted image = %+v", imgs[2])
	}
	for _, s := range d.Viewer.Remote.Sites {
		if s.Eligible {
			t.Errorf("ineligible site marked eligible: %+v", s)
		}
	}
	// No credentials or tokens in exposed origins.
	for _, s := range d.Viewer.Remote.Sites {
		if strings.Contains(s.Origin, "pass") || strings.Contains(s.Origin, "token") || strings.Contains(s.Host, "@") {
			t.Errorf("site leaked credentials: %+v", s)
		}
	}
}

func TestRemoteOneTimeGrantsAndRevocation(t *testing.T) {
	e := newTestEnv(t, htmlMessage("", remoteHTML), baseCaps())
	ctx := context.Background()

	d := e.grant(RemoteGrantTarget{Type: "origin", Origin: "https://logo.example.net"})
	if d.Viewer.Remote.Images[0].Blocked || d.Viewer.Remote.Images[0].URL != "https://logo.example.net/a.png" {
		t.Fatalf("origin grant did not refresh Detail: %+v", d.Viewer.Remote.Images[0])
	}
	if !strings.Contains(d.Viewer.Remote.Images[0].Reason, "one_time_grant") {
		t.Errorf("grant reason = %q", d.Viewer.Remote.Images[0].Reason)
	}
	if !d.Viewer.Remote.Sites[0].OneTimeGranted || d.Viewer.Remote.Sites[0].Decision != "allow" {
		t.Errorf("site grant state = %+v", d.Viewer.Remote.Sites[0])
	}
	if !d.Viewer.Remote.Images[1].Blocked || d.Viewer.Remote.Images[1].URL != "" || d.Viewer.Remote.Sites[1].OneTimeGranted {
		t.Errorf("unrelated site affected by grant: %+v", d.Viewer.Remote.Images[1])
	}

	// Same session keeps the in-memory grant across reads; another session does not.
	if e.detail("html").Viewer.Remote.Images[0].Blocked {
		t.Errorf("grant should persist in the session view until revoked")
	}
	other, err := e.svc.Detail(ctx, "sess2", e.msgID, "html")
	if err != nil {
		t.Fatalf("Detail sess2: %v", err)
	}
	if !other.Viewer.Remote.Images[0].Blocked {
		t.Errorf("grant leaked to another session")
	}

	if err := e.svc.RevokeRemote(ctx, "sess1", e.msgID); err != nil {
		t.Fatalf("RevokeRemote: %v", err)
	}
	if !e.detail("html").Viewer.Remote.Images[0].Blocked {
		t.Errorf("revoke did not clear grant")
	}

	// ClearSession (logout/revocation) drops grants.
	_ = e.grant(RemoteGrantTarget{Type: "origin", Value: "https://logo.example.net"})
	if e.detail("html").Viewer.Remote.Images[0].Blocked {
		t.Errorf("grant failed")
	}
	e.svc.ClearSession("sess1")
	if !e.detail("html").Viewer.Remote.Images[0].Blocked {
		t.Errorf("ClearSession did not clear grant")
	}

	// Invalid and irrelevant targets are rejected.
	if _, err := e.svc.GrantRemote(ctx, "sess1", e.msgID, RemoteGrantTarget{Type: "origin", Value: "https://not-in-message.example"}, nil); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "target_not_relevant" {
		t.Errorf("irrelevant origin error = %v reason=%q", err, ReasonOf(err))
	}
	if _, err := e.svc.GrantRemote(ctx, "sess1", e.msgID, RemoteGrantTarget{Type: "sender", Value: "other@example.com"}, nil); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "target_not_relevant" {
		t.Errorf("irrelevant sender error = %v reason=%q", err, ReasonOf(err))
	}
	if _, err := e.svc.GrantRemote(ctx, "sess1", e.msgID, RemoteGrantTarget{Type: "bogus", Value: "x"}, nil); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("bogus target error = %v", err)
	}
	if _, err := e.svc.GrantRemote(ctx, "", e.msgID, RemoteGrantTarget{Type: "origin", Value: "https://logo.example.net"}, nil); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("empty session grant error = %v", err)
	}
}

func TestRemoteGrantImageIDsAndSenderAuth(t *testing.T) {
	html := `<p><img src="https://cdn.example/a.png" alt="A"></p><p><img src="https://cdn.example/b.png" alt="B"></p>`
	e := newTestEnv(t, htmlMessage("", html), baseCaps())
	ctx := context.Background()

	d := e.grant(RemoteGrantTarget{Type: "origin", Value: "https://cdn.example"}, 1)
	if d.Viewer.Remote.Images[0].Blocked || !d.Viewer.Remote.Images[1].Blocked {
		t.Fatalf("imageIDs grant mismatch: %+v", d.Viewer.Remote.Images)
	}
	if d.Viewer.Remote.Images[1].URL != "" || d.Viewer.Remote.Sites[0].Decision != "block" {
		t.Errorf("partial grant leaked: %+v / %+v", d.Viewer.Remote.Images[1], d.Viewer.Remote.Sites[0])
	}
	// A second grant for the other image merges.
	d = e.grant(RemoteGrantTarget{Type: "origin", Value: "https://cdn.example"}, 2)
	if d.Viewer.Remote.Images[0].Blocked || d.Viewer.Remote.Images[1].Blocked || d.Viewer.Remote.Sites[0].Decision != "allow" {
		t.Errorf("merged grant failed: %+v", d.Viewer.Remote.Images)
	}
	if _, err := e.svc.GrantRemote(ctx, "sess1", e.msgID, RemoteGrantTarget{Type: "origin", Value: "https://cdn.example"}, []int{99}); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("unknown image id error = %v", err)
	}

	// Sender grants require aligned DKIM evidence.
	e2 := newTestEnv(t, htmlMessage("", remoteHTML), baseCaps())
	e2.setDKIM(DKIMSignature{Domain: "other.net", HeaderKeys: []string{"from"}})
	if _, err := e2.svc.GrantRemote(ctx, "sess1", e2.msgID, RemoteGrantTarget{Type: "sender", Email: "sender@example.com"}, nil); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "auth_evidence_missing" {
		t.Errorf("sender grant without aligned evidence = %v reason=%q", err, ReasonOf(err))
	}
	if _, err := e2.svc.GrantRemote(ctx, "sess1", e2.msgID, RemoteGrantTarget{Type: "sender_domain", Domain: "example.com"}, nil); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "auth_evidence_missing" {
		t.Errorf("sender_domain grant without aligned evidence = %v reason=%q", err, ReasonOf(err))
	}
	e2.setDKIM(DKIMSignature{Domain: "example.com", HeaderKeys: []string{"from"}})
	d2 := e2.grant(RemoteGrantTarget{Type: "sender_domain", Domain: "example.com"})
	if d2.Viewer.Remote.Images[0].URL == "" || !strings.Contains(d2.Viewer.Remote.Images[0].Reason, "one_time_grant") {
		t.Errorf("sender_domain grant did not allow: %+v", d2.Viewer.Remote.Images[0])
	}
	// Invalid sender domain syntax/public suffix rejected.
	if _, err := e2.svc.GrantRemote(ctx, "sess1", e2.msgID, RemoteGrantTarget{Type: "sender_domain", Domain: "com"}, nil); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("public suffix sender_domain target error = %v", err)
	}
}

func TestRemoteGrantNeverOverridesBlock(t *testing.T) {
	e := newTestEnv(t, htmlMessage("", remoteHTML), baseCaps())
	ctx := context.Background()
	e.settings.addException("", domain.PrivacyException{Type: "resource_origin", Value: "https://logo.example.net", Decision: "block"})

	if _, err := e.svc.GrantRemote(ctx, "sess1", e.msgID, RemoteGrantTarget{Type: "origin", Value: "https://logo.example.net"}, nil); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "blocked_by_exception" {
		t.Errorf("origin grant under block error = %v reason=%q", err, ReasonOf(err))
	}
	// A sender grant is recorded but cannot override the origin block.
	d := e.grant(RemoteGrantTarget{Type: "sender", Value: "sender@example.com"})
	if !d.Viewer.Remote.Images[0].Blocked || d.Viewer.Remote.Images[0].URL != "" || !strings.Contains(d.Viewer.Remote.Images[0].Reason, "origin_block") {
		t.Errorf("sender grant overrode origin block: %+v", d.Viewer.Remote.Images[0])
	}
	if d.Viewer.Remote.Images[1].Blocked || d.Viewer.Remote.Images[1].URL == "" {
		t.Errorf("sender grant should allow unblocked site: %+v", d.Viewer.Remote.Images[1])
	}
}

func TestRemoteJunkAndPhishingDisableEverything(t *testing.T) {
	e := newTestEnv(t, htmlMessage("", remoteHTML), baseCaps())
	e.settings.setStr("", settings.KeyRemoteDefault, "allow")
	e.cacheMeta(true, false)
	// Folder-role based junk detection too.
	e.store.mu.Lock()
	e.store.messages[e.msgID].Junk = false
	e.store.messages[e.msgID].FolderIDs = []string{"FJ"}
	e.store.folders["mb1"] = []domain.Folder{{ID: "fid", MailboxID: "mb1", ProviderID: "FJ", Role: domain.FolderJunk}}
	e.store.mu.Unlock()

	d := e.detail("html")
	if d.Viewer.RemoteContentDisabledReason != "junk" {
		t.Errorf("disabled reason = %q", d.Viewer.RemoteContentDisabledReason)
	}
	if d.Viewer.Remote.Blocked != true {
		t.Errorf("remote should be blocked")
	}
	for _, img := range d.Viewer.Remote.Images {
		if !img.Blocked || img.URL != "" || !strings.Contains(img.Reason, "junk") {
			t.Errorf("junk image = %+v", img)
		}
	}
	if d.Viewer.Shortcuts.Unsubscribe.Visible || len(d.Viewer.Shortcuts.Unsubscribe.Options) != 0 || d.Viewer.Shortcuts.Unsubscribe.BlockedReason != "junk" {
		t.Errorf("junk unsubscribe shortcut = %+v", d.Viewer.Shortcuts.Unsubscribe)
	}
	if !d.Viewer.Shortcuts.SenderActions.MuteSender || !d.Viewer.Shortcuts.SenderActions.InspectHeaders {
		t.Errorf("local actions should stay available in junk: %+v", d.Viewer.Shortcuts.SenderActions)
	}
	if _, err := e.svc.GrantRemote(context.Background(), "sess1", e.msgID, RemoteGrantTarget{Type: "origin", Value: "https://logo.example.net"}, nil); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "junk" {
		t.Errorf("grant in junk error = %v reason=%q", err, ReasonOf(err))
	}

	// Phishing takes priority.
	e.store.mu.Lock()
	e.store.messages[e.msgID].Phishing = true
	e.store.folders["mb1"] = nil
	e.store.mu.Unlock()
	d = e.detail("html")
	if d.Viewer.RemoteContentDisabledReason != "phishing" || !d.Viewer.Remote.Blocked {
		t.Errorf("phishing detail = %q blocked=%v", d.Viewer.RemoteContentDisabledReason, d.Viewer.Remote.Blocked)
	}
	if _, err := e.svc.GrantRemote(context.Background(), "sess1", e.msgID, RemoteGrantTarget{Type: "origin", Value: "https://logo.example.net"}, nil); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "phishing" {
		t.Errorf("grant in phishing error = %v reason=%q", err, ReasonOf(err))
	}
	if _, err := e.svc.PrepareUnsubscribe(context.Background(), "sess1", e.msgID, "https", 0); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "phishing" {
		t.Errorf("prepare https in phishing error = %v reason=%q", err, ReasonOf(err))
	}
}
