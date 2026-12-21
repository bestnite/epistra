package reader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"mail/internal/domain"
	"mail/internal/settings"
)

const oneClickURL = "https://lists.example.com/unsub?token=SECRET123"

func oneClickRaw(extraHeaders string) []byte {
	headers := "List-Unsubscribe: <" + oneClickURL + ">\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n" + extraHeaders
	return htmlMessage(headers, `<p>Newsletter body</p>`)
}

func (e *testEnv) prepare(method string, uriIndex int) (*PrepareResult, error) {
	return e.svc.PrepareUnsubscribe(context.Background(), "sess1", e.msgID, method, uriIndex)
}

func (e *testEnv) confirm(actionID string) (*ConfirmResult, error) {
	return e.svc.ConfirmUnsubscribe(context.Background(), "sess1", actionID)
}

func TestUnsubscribeOptionsOrderingAndHeaders(t *testing.T) {
	headers := "List-ID: News <news.example.com>\r\n" +
		"List-Unsubscribe: <mailto:unsub@example.com?subject=unsubscribe&body=remove%20me>, " +
		"<https://lists.example.com/unsub?id=1>, <https://backup.example.com/u2>, " +
		"<http://insecure.example/u3>, <mailto:bad@example.com?cc=evil@example.com>\r\n"
	e := newTestEnv(t, htmlMessage(headers, `<p>Body</p>`), baseCaps())
	d := e.detail("html")
	u := d.Viewer.Shortcuts.Unsubscribe
	if !u.Visible || u.ListID != "news.example.com" || u.BlockedReason != "" {
		t.Fatalf("unsubscribe shortcut = %+v", u)
	}
	if u.OneClickReason != "missing_post" {
		t.Errorf("oneClickReason = %q", u.OneClickReason)
	}
	if len(u.Options) != 3 {
		t.Fatalf("options = %+v", u.Options)
	}
	if u.Options[0].Method != "mailto" || u.Options[0].Address != "unsub@example.com" || u.Options[0].Host != "example.com" || u.Options[0].URIIndex != 0 || !u.Options[0].Eligible {
		t.Errorf("mailto option = %+v", u.Options[0])
	}
	if u.Options[1].Method != "https" || u.Options[1].Host != "lists.example.com" || u.Options[1].URIIndex != 1 {
		t.Errorf("https option 1 = %+v", u.Options[1])
	}
	if u.Options[2].Method != "https" || u.Options[2].Host != "backup.example.com" || u.Options[2].URIIndex != 2 {
		t.Errorf("https option 2 = %+v", u.Options[2])
	}
	if e.dkimCount() != 0 || e.poster.count() != 0 || len(e.attempts()) != 0 {
		t.Errorf("Detail performed DKIM/poster/attempts: %d/%d/%d", e.dkimCount(), e.poster.count(), len(e.attempts()))
	}

	// Conflicting duplicate List-Unsubscribe headers suppress all options.
	dup := "List-Unsubscribe: <https://a.example/u>\r\nList-Unsubscribe: <https://b.example/u>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"
	e2 := newTestEnv(t, htmlMessage(dup, `<p>To unsubscribe <a href="https://a.example/u">click</a></p>`), baseCaps())
	u2 := e2.detail("html").Viewer.Shortcuts.Unsubscribe
	if u2.BlockedReason != "conflicting_headers" || len(u2.Options) != 0 || u2.Visible || len(u2.BodyHintLinkIDs) != 0 {
		t.Errorf("conflicting headers shortcut = %+v", u2)
	}
	if _, err := e2.prepare("https", 0); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "conflicting_headers" {
		t.Errorf("prepare conflicting headers = %v reason=%q", err, ReasonOf(err))
	}

	// Duplicate List-Unsubscribe-Post headers also conflict.
	dupPost := "List-Unsubscribe: <https://a.example/u>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"
	e3 := newTestEnv(t, htmlMessage(dupPost, `<p>Body</p>`), baseCaps())
	u3 := e3.detail("html").Viewer.Shortcuts.Unsubscribe
	if u3.BlockedReason != "conflicting_headers" || len(u3.Options) != 0 {
		t.Errorf("duplicate post headers = %+v", u3)
	}

	// Malformed List-Unsubscribe header.
	e4 := newTestEnv(t, htmlMessage("List-Unsubscribe: <https://a.example/u\r\n", `<p>Body</p>`), baseCaps())
	u4 := e4.detail("html").Viewer.Shortcuts.Unsubscribe
	if u4.BlockedReason != "malformed_headers" || len(u4.Options) != 0 {
		t.Errorf("malformed header shortcut = %+v", u4)
	}

	// Post without List-Unsubscribe.
	e5 := newTestEnv(t, htmlMessage("List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n", `<p>Body</p>`), baseCaps())
	u5 := e5.detail("html").Viewer.Shortcuts.Unsubscribe
	if u5.BlockedReason != "invalid_headers" || len(u5.Options) != 0 {
		t.Errorf("post without list header = %+v", u5)
	}

	// Hidden shortcut.
	e6 := newTestEnv(t, oneClickRaw(""), baseCaps())
	e6.settings.setBool("mb1", settings.KeyShowUnsubscribe, false)
	u6 := e6.detail("html").Viewer.Shortcuts.Unsubscribe
	if u6.Visible || len(u6.Options) != 0 {
		t.Errorf("hidden shortcut = %+v", u6)
	}
	if _, err := e6.prepare("one_click", 0); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "unsubscribe_hidden" {
		t.Errorf("hidden prepare = %v reason=%q", err, ReasonOf(err))
	}
}

func TestUnsubscribeOneClickEligibilityMatrix(t *testing.T) {
	tests := []struct {
		name       string
		headers    string
		mod        func(e *testEnv)
		wantOption bool
		wantReason string
		wantBlock  string
		wantPrep   string
	}{
		{
			name:       "eligible",
			headers:    "List-Unsubscribe: <https://lists.example.com/unsub?a=1>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			wantOption: true,
			wantPrep:   "",
		},
		{
			name:       "missing post",
			headers:    "List-Unsubscribe: <https://lists.example.com/unsub>\r\n",
			wantReason: "missing_post",
			wantPrep:   "missing_post",
		},
		{
			name:       "wrong post",
			headers:    "List-Unsubscribe: <https://lists.example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click; verbose\r\n",
			wantReason: "invalid_post",
			wantPrep:   "invalid_post",
		},
		{
			name:       "encoded post not exact",
			headers:    "List-Unsubscribe: <https://lists.example.com/unsub>\r\nList-Unsubscribe-Post: =?utf-8?Q?List-Unsubscribe=3DOne-Click?=\r\n",
			wantReason: "invalid_post",
			wantPrep:   "invalid_post",
		},
		{
			name:      "duplicate list headers",
			headers:   "List-Unsubscribe: <https://a.example/u>\r\nList-Unsubscribe: <https://b.example/u>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			wantBlock: "conflicting_headers",
			wantPrep:  "conflicting_headers",
		},
		{
			name:      "duplicate post headers",
			headers:   "List-Unsubscribe: <https://lists.example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			wantBlock: "conflicting_headers",
			wantPrep:  "conflicting_headers",
		},
		{
			name:       "multiple uris",
			headers:    "List-Unsubscribe: <https://lists.example.com/unsub>, <mailto:unsub@example.com?subject=bye>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			wantReason: "multiple_uris",
			wantPrep:   "multiple_uris",
		},
		{
			name:       "http not https",
			headers:    "List-Unsubscribe: <http://lists.example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			wantReason: "not_https",
			wantPrep:   "not_https",
		},
		{
			name:       "https non-443 port",
			headers:    "List-Unsubscribe: <https://lists.example.com:8443/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			wantReason: "url_not_eligible",
			wantPrep:   "url_ineligible",
		},
		{
			name:       "private ip literal",
			headers:    "List-Unsubscribe: <https://127.0.0.1/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			wantReason: "url_not_eligible",
			wantPrep:   "url_ineligible",
		},
		{
			name:       "localhost host",
			headers:    "List-Unsubscribe: <https://localhost/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			wantReason: "url_not_eligible",
			wantPrep:   "url_ineligible",
		},
		{
			name:       "userinfo in url",
			headers:    "List-Unsubscribe: <https://user:pass@lists.example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			wantReason: "url_not_eligible",
			wantPrep:   "url_ineligible",
		},
		{
			name:    "capability absent",
			headers: "List-Unsubscribe: <https://lists.example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			mod: func(e *testEnv) {
				e.provider.mu.Lock()
				e.provider.caps.OneClickUnsubscribe = false
				e.provider.caps.OneClickReason = "adapter_lacks_evidence"
				e.provider.mu.Unlock()
			},
			wantReason: "adapter_lacks_evidence",
			wantPrep:   "adapter_lacks_evidence",
		},
		{
			name:    "capability absent without reason",
			headers: "List-Unsubscribe: <https://lists.example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			mod: func(e *testEnv) {
				e.provider.mu.Lock()
				e.provider.caps.OneClickUnsubscribe = false
				e.provider.caps.OneClickReason = ""
				e.provider.mu.Unlock()
			},
			wantReason: "capability_unavailable",
			wantPrep:   "capability_unavailable",
		},
		{
			name:    "capability error",
			headers: "List-Unsubscribe: <https://lists.example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			mod: func(e *testEnv) {
				e.provider.mu.Lock()
				e.provider.capsErr = errors.New("caps failed")
				e.provider.mu.Unlock()
			},
			wantReason: "capability_unavailable",
			wantPrep:   "capability_unavailable",
		},
		{
			name:    "setting off",
			headers: "List-Unsubscribe: <https://lists.example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			mod: func(e *testEnv) {
				e.settings.setBool("mb1", settings.KeyOneClickEnabled, false)
			},
			wantReason: "one_click_setting_disabled",
			wantPrep:   "one_click_setting_disabled",
		},
		{
			name:    "junk disables",
			headers: "List-Unsubscribe: <https://lists.example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			mod: func(e *testEnv) {
				e.cacheMeta(true, false)
			},
			wantBlock: "junk",
			wantPrep:  "junk",
		},
		{
			name:    "phishing disables",
			headers: "List-Unsubscribe: <https://lists.example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n",
			mod: func(e *testEnv) {
				e.cacheMeta(false, true)
			},
			wantBlock: "phishing",
			wantPrep:  "phishing",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, htmlMessage(tc.headers, `<p>Body</p>`), baseCaps())
			if tc.mod != nil {
				tc.mod(e)
			}
			d := e.detail("html")
			u := d.Viewer.Shortcuts.Unsubscribe
			hasOneClick := false
			for _, o := range u.Options {
				if o.Method == "one_click" {
					hasOneClick = true
					if o.Label != "Unsubscribe" || o.Host != "lists.example.com" && tc.wantReason == "" {
						t.Errorf("one_click option = %+v", o)
					}
				}
			}
			if hasOneClick != tc.wantOption {
				t.Errorf("has one_click = %v, want %v; shortcut=%+v", hasOneClick, tc.wantOption, u)
			}
			if tc.wantReason != "" && u.OneClickReason != tc.wantReason {
				t.Errorf("oneClickReason = %q, want %q", u.OneClickReason, tc.wantReason)
			}
			if tc.wantBlock != "" {
				if u.BlockedReason != tc.wantBlock || u.Visible || len(u.Options) != 0 {
					t.Errorf("blocked shortcut = %+v, want block %q", u, tc.wantBlock)
				}
			}
			if tc.wantOption && u.BlockedReason != "" {
				t.Errorf("unexpected blocked reason: %+v", u)
			}
			// Manual https option remains available whenever the single URI is
			// an ordinary valid HTTPS URL.
			if tc.headers == "List-Unsubscribe: <https://lists.example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n" &&
				tc.wantBlock == "" && tc.name != "capability absent" && tc.name != "capability absent without reason" && tc.name != "capability error" {
				foundHTTPS := false
				for _, o := range u.Options {
					if o.Method == "https" && o.Host == "lists.example.com" && o.URIIndex == 0 {
						foundHTTPS = true
					}
				}
				if !foundHTTPS {
					t.Errorf("manual https option missing: %+v", u.Options)
				}
			}
			if e.dkimCount() != 0 || e.poster.count() != 0 || len(e.attempts()) != 0 {
				t.Errorf("Detail called DKIM/poster/attempt: %d/%d/%d", e.dkimCount(), e.poster.count(), len(e.attempts()))
			}
			if tc.wantBlock != "" {
				// Prepare one_click reports missing capability/setting before junk
				// only when those come first; here everything else is satisfied.
				_, err := e.prepare("one_click", 0)
				if err == nil || !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != tc.wantPrep {
					t.Errorf("prepare one_click error = %v reason=%q, want %q", err, ReasonOf(err), tc.wantPrep)
				}
				return
			}
			res, err := e.prepare("one_click", 0)
			if tc.wantPrep != "" {
				if err == nil || !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != tc.wantPrep {
					t.Errorf("prepare one_click error = %v reason=%q, want %q", err, ReasonOf(err), tc.wantPrep)
				}
				if e.poster.count() != 0 || len(e.attempts()) != 0 {
					t.Errorf("failed prepare had side effects")
				}
				return
			}
			if err != nil {
				t.Fatalf("prepare one_click: %v", err)
			}
			if res.Kind != "confirmation" || res.ActionID == "" || res.Method != "one_click" || res.TargetHost != "lists.example.com" || res.ExpiresAt == nil {
				t.Errorf("prepare result = %+v", res)
			}
			if !res.ExpiresAt.Equal(e.now().Add(5 * time.Minute)) {
				t.Errorf("expiresAt = %v", res.ExpiresAt)
			}
			if e.poster.count() != 0 || len(e.attempts()) != 0 {
				t.Errorf("prepare must not submit or record attempts")
			}
			if e.dkimCount() == 0 {
				t.Errorf("prepare should run DKIM verification")
			}
		})
	}
}

func TestUnsubscribePrepareOneClickDKIMCases(t *testing.T) {
	cases := []struct {
		name string
		mod  func(e *testEnv)
		want string
	}{
		{
			name: "no valid signature",
			mod: func(e *testEnv) {
				e.setDKIM(DKIMSignature{Domain: "example.com", HeaderKeys: []string{"from", "list-unsubscribe", "list-unsubscribe-post"}, Err: errors.New("bad sig")})
			},
			want: "dkim_invalid",
		},
		{
			name: "two valid aligned signatures",
			mod: func(e *testEnv) {
				e.setDKIM(
					DKIMSignature{Domain: "example.com", HeaderKeys: []string{"from", "list-unsubscribe", "list-unsubscribe-post"}},
					DKIMSignature{Domain: "mail.example.com", HeaderKeys: []string{"from", "list-unsubscribe", "list-unsubscribe-post"}},
				)
			},
			want: "dkim_multiple",
		},
		{
			name: "unaligned domain",
			mod: func(e *testEnv) {
				e.setDKIM(DKIMSignature{Domain: "evil.net", HeaderKeys: []string{"from", "list-unsubscribe", "list-unsubscribe-post"}})
			},
			want: "dkim_unaligned",
		},
		{
			name: "missing header coverage",
			mod: func(e *testEnv) {
				e.setDKIM(DKIMSignature{Domain: "example.com", HeaderKeys: []string{"from", "list-unsubscribe"}})
			},
			want: "dkim_missing_header_coverage",
		},
		{
			name: "missing post coverage",
			mod: func(e *testEnv) {
				e.setDKIM(DKIMSignature{Domain: "example.com", HeaderKeys: []string{"from", "list-unsubscribe-post"}})
			},
			want: "dkim_missing_header_coverage",
		},
		{
			name: "verifier error",
			mod: func(e *testEnv) {
				e.dkimFn = func(ctx context.Context, raw []byte) ([]DKIMSignature, error) { return nil, errors.New("network") }
			},
			want: "dkim_unverifiable",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, oneClickRaw(""), baseCaps())
			tc.mod(e)
			if _, err := e.prepare("one_click", 0); err == nil || !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != tc.want {
				t.Errorf("prepare error = %v reason=%q, want %q", err, ReasonOf(err), tc.want)
			}
			if e.poster.count() != 0 || len(e.attempts()) != 0 {
				t.Errorf("failed prepare dispatched or recorded something")
			}
		})
	}

	// A valid signature from an unaligned relay domain (for example Amazon SES)
	// must not block the single aligned signature that covers both list headers.
	relay := newTestEnv(t, oneClickRaw(""), baseCaps())
	relay.setDKIM(
		DKIMSignature{Domain: "example.com", HeaderKeys: []string{"from", "list-unsubscribe", "list-unsubscribe-post"}},
		DKIMSignature{Domain: "amazonses.com", HeaderKeys: []string{"from", "list-unsubscribe", "list-unsubscribe-post"}},
	)
	if _, err := relay.prepare("one_click", 0); err != nil {
		t.Errorf("unaligned relay signature should be ignored: %v", err)
	}

	// Case-insensitive header names in h= are accepted, with a valid aligned
	// signature from a subdomain organization.
	e := newTestEnv(t, oneClickRaw(""), baseCaps())
	e.setDKIM(DKIMSignature{Domain: "mail.example.com", HeaderKeys: []string{"From", "List-Unsubscribe", "List-Unsubscribe-Post"}})
	if _, err := e.prepare("one_click", 0); err != nil {
		t.Errorf("aligned subdomain with mixed-case coverage should succeed: %v", err)
	}

	// Injected URL validator rejection is reported as url_ineligible.
	e2 := newTestEnv(t, oneClickRaw(""), baseCaps())
	e2.urlValidate = func(raw string) (string, error) { return "", errors.New("blocked destination") }
	if _, err := e2.prepare("one_click", 0); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "url_ineligible" {
		t.Errorf("validator rejection = %v reason=%q", err, ReasonOf(err))
	}

	// Unaligned From domain fails even with a valid signature for example.com.
	e3 := newTestEnv(t, rawMessage("List-Unsubscribe: <"+oneClickURL+">\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\nContent-Type: text/html; charset=utf-8\r\n", "<p>x</p>"), baseCaps())
	// Rewrite the From header to a different registrable domain.
	raw := strings.Replace(string(e3.provider.raw), "From: Sender <sender@example.com>", "From: Sender <sender@example.org>", 1)
	e3.setRaw([]byte(raw))
	if _, err := e3.prepare("one_click", 0); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "dkim_unaligned" {
		t.Errorf("unaligned From = %v reason=%q", err, ReasonOf(err))
	}
}

func TestUnsubscribePrepareHTTPSAndMailto(t *testing.T) {
	headers := "List-Unsubscribe: <mailto:unsub@example.com?subject=unsubscribe%20me&body=please%20remove%20me>, <https://lists.example.com/unsub?id=1>\r\n"
	e := newTestEnv(t, htmlMessage(headers, `<p>Body</p>`), baseCaps())

	res, err := e.prepare("https", 1)
	if err != nil {
		t.Fatalf("prepare https: %v", err)
	}
	if res.Kind != "open" || res.Method != "https" || res.URL != "https://lists.example.com/unsub?id=1" || res.Host != "lists.example.com" || res.Warning == "" {
		t.Errorf("prepare https result = %+v", res)
	}
	if e.poster.count() != 0 || len(e.attempts()) != 0 {
		t.Errorf("prepare https submitted or recorded")
	}
	if _, err := e.prepare("https", 0); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "invalid_uri_index" {
		t.Errorf("prepare https on mailto index = %v reason=%q", err, ReasonOf(err))
	}
	if _, err := e.prepare("https", 9); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("out-of-range index = %v", err)
	}

	res, err = e.prepare("mailto", 0)
	if err != nil {
		t.Fatalf("prepare mailto: %v", err)
	}
	if res.Kind != "draft" || res.DraftID != "draft_test_1" || res.Recipient != "unsub@example.com" {
		t.Errorf("prepare mailto result = %+v", res)
	}
	if len(e.drafts.calls) != 1 {
		t.Fatalf("draft calls = %+v", e.drafts.calls)
	}
	call := e.drafts.calls[0]
	if call.mailboxID != "mb1" || call.recipient != "unsub@example.com" || call.subject != "unsubscribe me" || call.body != "please remove me" {
		t.Errorf("draft call = %+v", call)
	}
	if e.sender.count() != 0 || e.poster.count() != 0 {
		t.Errorf("prepare mailto sent something")
	}
	if _, err := e.prepare("mailto", 1); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "invalid_uri_index" {
		t.Errorf("prepare mailto on https index = %v reason=%q", err, ReasonOf(err))
	}

	invalid := []struct {
		name string
		uri  string
	}{
		{"cc header", "mailto:unsub@example.com?cc=evil@example.com"},
		{"bcc header", "mailto:unsub@example.com?bcc=evil@example.com"},
		{"to header", "mailto:unsub@example.com?to=other@example.com"},
		{"crlf injection", "mailto:unsub@example.com?body=hello%0D%0AX-Evil:%20yes"},
		{"duplicate subject", "mailto:unsub@example.com?subject=a&subject=b"},
		{"multiple recipients", "mailto:a@example.com,b@example.com"},
		{"invalid recipient", "mailto:not-an-address"},
		{"invalid encoding", "mailto:unsub@example.com?body=%ZZ"},
		{"oversized body", "mailto:unsub@example.com?body=" + strings.Repeat("a", maxMailtoBody+1)},
		{"header name with space", "mailto:unsub@example.com?sub%20ject=x"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			raw := htmlMessage("List-Unsubscribe: <"+tc.uri+">\r\n", `<p>Body</p>`)
			e2 := newTestEnv(t, raw, baseCaps())
			u := e2.detail("html").Viewer.Shortcuts.Unsubscribe
			if len(u.Options) != 0 {
				t.Errorf("invalid mailto offered as option: %+v", u.Options)
			}
			if _, err := e2.prepare("mailto", 0); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "invalid_mailto" {
				t.Errorf("prepare invalid mailto = %v reason=%q", err, ReasonOf(err))
			}
			if len(e2.drafts.calls) != 0 {
				t.Errorf("draft created for invalid mailto")
			}
		})
	}

	// A valid mailto with no query parts is accepted with empty subject/body.
	e3 := newTestEnv(t, htmlMessage("List-Unsubscribe: <mailto:unsub@example.com>\r\n", `<p>Body</p>`), baseCaps())
	res, err = e3.prepare("mailto", 0)
	if err != nil || res.Kind != "draft" || res.Recipient != "unsub@example.com" {
		t.Errorf("bare mailto prepare = %+v err=%v", res, err)
	}
	if call := e3.drafts.calls[0]; call.subject != "" || call.body != "" {
		t.Errorf("bare mailto call = %+v", call)
	}

	// Conflicting headers block manual prepares too.
	dup := "List-Unsubscribe: <https://a.example/u>\r\nList-Unsubscribe: <https://b.example/u>\r\n"
	e4 := newTestEnv(t, htmlMessage(dup, `<p>Body</p>`), baseCaps())
	if _, err := e4.prepare("https", 0); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "conflicting_headers" {
		t.Errorf("manual prepare with conflicting headers = %v", err)
	}
	if _, err := e4.prepare("mailto", 0); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "conflicting_headers" {
		t.Errorf("mailto prepare with conflicting headers = %v", err)
	}

	// Unknown method rejected.
	if _, err := e.prepare("bogus", 0); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("bogus method = %v", err)
	}
}

func TestUnsubscribeConfirmFlowIdempotenceAndRedaction(t *testing.T) {
	e := newTestEnv(t, oneClickRaw(""), baseCaps())
	ctx := context.Background()
	res, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	actionID := res.ActionID

	// Wrong session is rejected without consuming the action.
	if _, err := e.svc.ConfirmUnsubscribe(ctx, "sess2", actionID); !errors.Is(err, domain.ErrForbidden) || ReasonOf(err) != "session_mismatch" {
		t.Errorf("wrong session confirm = %v reason=%q", err, ReasonOf(err))
	}
	if e.poster.count() != 0 || len(e.attempts()) != 0 {
		t.Errorf("wrong session dispatched")
	}

	cres, err := e.confirm(actionID)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if cres.Coalesced || cres.Attempt.Status != "accepted" || cres.Attempt.HTTPStatus != 200 || cres.Attempt.Method != "one_click" || cres.Attempt.TargetHost != "lists.example.com" || cres.Attempt.ID == "" {
		t.Errorf("confirm result = %+v", cres)
	}
	if e.poster.count() != 1 || e.poster.last() != oneClickURL {
		t.Errorf("poster calls = %d last=%q", e.poster.count(), e.poster.last())
	}
	// Attempt history is redacted: host only, no URL/query/token/detail.
	att := cres.Attempt
	blob := fmt.Sprintf("%+v", att)
	for _, leak := range []string{"SECRET123", "/unsub", "?", "http"} {
		if strings.Contains(blob, leak) {
			t.Errorf("attempt leaked %q: %s", leak, blob)
		}
	}
	if len(e.attempts()) != 1 || e.attempts()[0].Status != "accepted" || e.attempts()[0].TargetHost != "lists.example.com" {
		t.Errorf("stored attempts = %+v", e.attempts())
	}

	// Reusing a completed single-use action is rejected without any new POST.
	if _, err := e.confirm(actionID); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "action_used" {
		t.Errorf("repeat confirm = %v reason=%q", err, ReasonOf(err))
	}
	if e.poster.count() != 1 {
		t.Errorf("repeat confirm dispatched again: %d", e.poster.count())
	}

	// A fresh prepared action for the same target also coalesces once accepted.
	res2, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("second prepare: %v", err)
	}
	cres3, err := e.confirm(res2.ActionID)
	if err != nil {
		t.Fatalf("confirm after accepted: %v", err)
	}
	if !cres3.Coalesced || cres3.Attempt.ID != att.ID || e.poster.count() != 1 {
		t.Errorf("accepted coalesce = %+v poster=%d", cres3, e.poster.count())
	}
	_ = att

	// Detail displays the latest redacted attempt per target/method.
	d := e.detail("html")
	u := d.Viewer.Shortcuts.Unsubscribe
	if len(u.Attempts) != 1 || u.Attempts[0].Status != "accepted" || u.Attempts[0].TargetHost != "lists.example.com" {
		t.Errorf("detail attempts = %+v", u.Attempts)
	}
	htmlBlob, _ := json.Marshal(struct {
		HTML     string
		Remote   RemoteView
		Links    []Link
		Plain    string
		Attempts []domain.UnsubscribeAttempt
	}{d.Viewer.HTML, d.Viewer.Remote, d.Viewer.Links, d.Viewer.PlainText, u.Attempts})
	if strings.Contains(string(htmlBlob), "SECRET123") || strings.Contains(string(htmlBlob), "/unsub") {
		t.Errorf("viewer views/attempts expose unsubscribe URL token: %s", htmlBlob)
	}

	history, err := e.svc.UnsubscribeAttempts(ctx, "mb1", e.msgID)
	if err != nil || len(history) != 1 || history[0].TargetHost != "lists.example.com" {
		t.Errorf("UnsubscribeAttempts = %+v err=%v", history, err)
	}
	if history, err = e.svc.UnsubscribeAttempts(ctx, "", e.msgID); err != nil || len(history) != 1 {
		t.Errorf("UnsubscribeAttempts derived mailbox = %+v err=%v", history, err)
	}
	if _, err := e.svc.UnsubscribeAttempts(ctx, "", "not-a-message-id"); !errors.Is(err, domain.ErrInvalid) {
		t.Errorf("bad message id error = %v", err)
	}
}

func TestUnsubscribeConfirmRejectedAllowsFreshFlow(t *testing.T) {
	e := newTestEnv(t, oneClickRaw(""), baseCaps())

	r1, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare 1: %v", err)
	}
	r2, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare 2: %v", err)
	}
	e.poster.status = 400
	c1, err := e.confirm(r1.ActionID)
	if err != nil {
		t.Fatalf("confirm 1: %v", err)
	}
	if c1.Attempt.Status != "rejected" || c1.Attempt.HTTPStatus != 400 || c1.Attempt.Detail != "http_400" {
		t.Errorf("rejected attempt = %+v", c1)
	}
	// The concurrently prepared action coalesces to the rejection (no retry).
	c2, err := e.confirm(r2.ActionID)
	if err != nil {
		t.Fatalf("confirm 2: %v", err)
	}
	if !c2.Coalesced || c2.Attempt.ID != c1.Attempt.ID || e.poster.count() != 1 {
		t.Errorf("stale action coalesce = %+v poster=%d", c2, e.poster.count())
	}
	// A freshly prepared action after the rejection may dispatch again.
	r3, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare 3: %v", err)
	}
	e.poster.status = 200
	c3, err := e.confirm(r3.ActionID)
	if err != nil {
		t.Fatalf("confirm 3: %v", err)
	}
	if c3.Coalesced || c3.Attempt.Status != "accepted" || e.poster.count() != 2 {
		t.Errorf("fresh flow after rejection = %+v poster=%d", c3, e.poster.count())
	}

	// Unknown outcome never retries automatically, even with a fresh action.
	e2 := newTestEnv(t, oneClickRaw(""), baseCaps())
	e2.poster.err = context.DeadlineExceeded
	a1, err := e2.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare unknown: %v", err)
	}
	u1, err := e2.confirm(a1.ActionID)
	if err != nil {
		t.Fatalf("confirm unknown: %v", err)
	}
	if u1.Attempt.Status != "unknown" || e2.poster.count() != 1 {
		t.Errorf("unknown attempt = %+v poster=%d", u1, e2.poster.count())
	}
	a2, err := e2.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("re-prepare after unknown: %v", err)
	}
	u2, err := e2.confirm(a2.ActionID)
	if err != nil {
		t.Fatalf("re-confirm after unknown: %v", err)
	}
	if !u2.Coalesced || u2.Attempt.Status != "unknown" || u2.Attempt.ID != u1.Attempt.ID || e2.poster.count() != 1 {
		t.Errorf("unknown must not auto-retry: %+v poster=%d", u2, e2.poster.count())
	}
}

func TestUnsubscribeConfirmTimeoutAndPending(t *testing.T) {
	e := newTestEnv(t, oneClickRaw(""), baseCaps())
	e.svc.dispatchTimeout = 40 * time.Millisecond
	e.poster = &fakePoster{status: 200, block: true, started: make(chan struct{}), release: make(chan struct{})}
	e.svc.cfg.OneClickPoster = e.poster
	res, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	cres, err := e.confirm(res.ActionID)
	if err != nil {
		t.Fatalf("confirm timeout: %v", err)
	}
	if cres.Attempt.Status != "unknown" || cres.Attempt.Detail != "timeout" {
		t.Errorf("timeout attempt = %+v", cres)
	}
	if len(e.attempts()) != 1 || e.attempts()[0].Status != "unknown" {
		t.Errorf("stored timeout attempt = %+v", e.attempts())
	}

	// Existing pending attempt from another tab coalesces without dispatching.
	e2 := newTestEnv(t, oneClickRaw(""), baseCaps())
	repo := e2.store.Unsubscribes()
	pend := &domain.UnsubscribeAttempt{
		ID: "unsub_pending", MailboxID: "mb1", MessageID: e2.msgID, Method: "one_click",
		TargetHost: "lists.example.com", Status: "pending", CreatedAt: e2.now(), UpdatedAt: e2.now(),
	}
	if err := repo.CreateUnsubscribeAttempt(context.Background(), pend); err != nil {
		t.Fatalf("seed pending: %v", err)
	}
	r2, err := e2.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare pending: %v", err)
	}
	c2, err := e2.confirm(r2.ActionID)
	if err != nil {
		t.Fatalf("confirm pending: %v", err)
	}
	if !c2.Coalesced || c2.Attempt.Status != "pending" || c2.Attempt.ID != "unsub_pending" || e2.poster.count() != 0 {
		t.Errorf("pending coalesce = %+v poster=%d", c2, e2.poster.count())
	}
}

func TestUnsubscribeConfirmActionBindings(t *testing.T) {
	ctx := context.Background()

	// Expired action.
	e := newTestEnv(t, oneClickRaw(""), baseCaps())
	r, _ := e.prepare("one_click", 0)
	e.advance(6 * time.Minute)
	if _, err := e.confirm(r.ActionID); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "action_expired" {
		t.Errorf("expired action = %v reason=%q", err, ReasonOf(err))
	}
	if e.poster.count() != 0 {
		t.Errorf("expired action dispatched")
	}

	// Unknown action id.
	if _, err := e.confirm("ua_does_not_exist"); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "unknown_action" {
		t.Errorf("unknown action = %v", err)
	}

	// Raw message bytes changed after prepare.
	e2 := newTestEnv(t, oneClickRaw(""), baseCaps())
	r2, _ := e2.prepare("one_click", 0)
	changed := strings.Replace(string(e2.provider.raw), "<p>Newsletter body</p>", "<p>Newsletter body changed</p>", 1)
	e2.setRaw([]byte(changed))
	if _, err := e2.confirm(r2.ActionID); !errors.Is(err, domain.ErrConflict) || ReasonOf(err) != "message_changed" {
		t.Errorf("changed raw = %v reason=%q", err, ReasonOf(err))
	}
	if e2.poster.count() != 0 || len(e2.attempts()) != 0 {
		t.Errorf("changed raw dispatched or recorded")
	}

	// Settings fingerprint change invalidates the action.
	e3 := newTestEnv(t, oneClickRaw(""), baseCaps())
	r3, _ := e3.prepare("one_click", 0)
	e3.settings.setBool("mb1", settings.KeyShowCodeCopy, false)
	if _, err := e3.confirm(r3.ActionID); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "settings_changed" {
		t.Errorf("settings change = %v reason=%q", err, ReasonOf(err))
	}
	if e3.poster.count() != 0 {
		t.Errorf("settings-changed action dispatched")
	}

	// Capability removed after prepare.
	e4 := newTestEnv(t, oneClickRaw(""), baseCaps())
	r4, _ := e4.prepare("one_click", 0)
	e4.provider.mu.Lock()
	e4.provider.caps.OneClickUnsubscribe = false
	e4.provider.mu.Unlock()
	if _, err := e4.confirm(r4.ActionID); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "capability_unavailable" {
		t.Errorf("capability change = %v reason=%q", err, ReasonOf(err))
	}

	// URL validator now rejects the destination.
	e5 := newTestEnv(t, oneClickRaw(""), baseCaps())
	r5, _ := e5.prepare("one_click", 0)
	e5.urlValidate = func(raw string) (string, error) { return "", errors.New("blocked now") }
	if _, err := e5.confirm(r5.ActionID); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "url_ineligible" {
		t.Errorf("validator revalidation = %v reason=%q", err, ReasonOf(err))
	}
	if e5.poster.count() != 0 {
		t.Errorf("rejected validator dispatched")
	}

	// Message becomes Junk after prepare.
	e6 := newTestEnv(t, oneClickRaw(""), baseCaps())
	r6, _ := e6.prepare("one_click", 0)
	e6.cacheMeta(true, false)
	if _, err := e6.confirm(r6.ActionID); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "junk" {
		t.Errorf("junk after prepare = %v reason=%q", err, ReasonOf(err))
	}
	if e6.poster.count() != 0 {
		t.Errorf("junk confirm dispatched")
	}

	// Logout / session clear invalidates actions.
	e7 := newTestEnv(t, oneClickRaw(""), baseCaps())
	r7, _ := e7.prepare("one_click", 0)
	e7.svc.ClearSession("sess1")
	if _, err := e7.confirm(r7.ActionID); !errors.Is(err, domain.ErrInvalid) || ReasonOf(err) != "unknown_action" {
		t.Errorf("cleared session action = %v reason=%q", err, ReasonOf(err))
	}
	if e7.poster.count() != 0 {
		t.Errorf("cleared session action dispatched")
	}

	// Missing one-click dispatcher fails without recording an attempt.
	e8 := newTestEnv(t, oneClickRaw(""), baseCaps())
	r8, _ := e8.prepare("one_click", 0)
	e8.svc.cfg.OneClickPoster = nil
	if _, err := e8.confirm(r8.ActionID); !errors.Is(err, domain.ErrUnavailable) {
		t.Errorf("nil poster error = %v", err)
	}
	if len(e8.attempts()) != 0 {
		t.Errorf("nil poster recorded attempt")
	}
	_ = ctx
}

func TestUnsubscribeCoalescingConcurrentConfirmations(t *testing.T) {
	e := newTestEnv(t, oneClickRaw(""), baseCaps())
	e.poster = &fakePoster{status: 200, block: true, started: make(chan struct{}), release: make(chan struct{})}
	e.svc.cfg.OneClickPoster = e.poster
	r1, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare 1: %v", err)
	}
	r2, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare 2: %v", err)
	}

	var wg sync.WaitGroup
	results := make([]*ConfirmResult, 2)
	errs := make([]error, 2)
	start := func(i int, id string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = e.confirm(id)
		}()
	}
	start(0, r1.ActionID)
	<-e.poster.started
	start(1, r2.ActionID)
	time.Sleep(15 * time.Millisecond) // let the second confirmation reach the key gate
	close(e.poster.release)
	wg.Wait()
	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("confirm %d error: %v", i, errs[i])
		}
		if results[i].Attempt.Status != "accepted" {
			t.Errorf("confirm %d attempt = %+v", i, results[i])
		}
	}
	if e.poster.count() != 1 {
		t.Errorf("concurrent confirms dispatched %d requests", e.poster.count())
	}
	if len(e.attempts()) != 1 {
		t.Errorf("attempt rows = %d", len(e.attempts()))
	}
	coalesced := 0
	for _, r := range results {
		if r.Coalesced {
			coalesced++
		}
	}
	if coalesced != 1 {
		t.Errorf("coalesced count = %d (%+v, %+v)", coalesced, results[0], results[1])
	}

	// Two concurrent calls with the same actionId dispatch once and both get
	// the same attempt.
	e2 := newTestEnv(t, oneClickRaw(""), baseCaps())
	e2.poster = &fakePoster{status: 200, block: true, started: make(chan struct{}), release: make(chan struct{})}
	e2.svc.cfg.OneClickPoster = e2.poster
	r, err := e2.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare same action: %v", err)
	}
	var wg2 sync.WaitGroup
	res2 := make([]*ConfirmResult, 2)
	err2 := make([]error, 2)
	for i := 0; i < 2; i++ {
		i := i
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			res2[i], err2[i] = e2.confirm(r.ActionID)
		}()
	}
	<-e2.poster.started
	time.Sleep(15 * time.Millisecond)
	close(e2.poster.release)
	wg2.Wait()
	for i := range err2 {
		if err2[i] != nil {
			t.Fatalf("same action confirm %d error: %v", i, err2[i])
		}
		if res2[i].Attempt.ID != res2[0].Attempt.ID || res2[i].Attempt.Status != "accepted" {
			t.Errorf("same action result %d = %+v", i, res2[i])
		}
	}
	if e2.poster.count() != 1 || len(e2.attempts()) != 1 {
		t.Errorf("same action dispatched %d / attempts %d", e2.poster.count(), len(e2.attempts()))
	}
}

func TestUnsubscribeBodyHintsAndNoListMethod(t *testing.T) {
	html := `<p>To unsubscribe from these emails, <a href="https://lists.example.com/unsub?t=1">click here</a>.</p>` +
		`<p>` + strings.Repeat("filler text ", 20) + `<a href="https://example.com/privacy">Privacy policy</a></p>`
	e := newTestEnv(t, htmlMessage("", html), baseCaps())
	d := e.detail("html")
	u := d.Viewer.Shortcuts.Unsubscribe
	if len(u.Options) != 0 {
		t.Fatalf("unexpected options: %+v", u.Options)
	}
	if len(u.BodyHintLinkIDs) != 1 || u.BodyHintLinkIDs[0] != 1 || !u.Visible {
		t.Errorf("body hints = %+v visible=%v", u.BodyHintLinkIDs, u.Visible)
	}
	if len(d.Viewer.Links) != 2 || !strings.Contains(d.Viewer.Links[0].Href, "lists.example.com") {
		t.Errorf("links = %+v", d.Viewer.Links)
	}
	// Body hint is not a list command.
	if _, err := e.prepare("https", 0); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "no_unsubscribe_header" {
		t.Errorf("prepare on body hint = %v reason=%q", err, ReasonOf(err))
	}
	if e.dkimCount() != 0 || e.poster.count() != 0 {
		t.Errorf("body hint triggered network/dkim")
	}

	// Chinese cue.
	e2 := newTestEnv(t, htmlMessage("", `<p>点击<a href="https://lists.example.com/out?t=2">这里退订</a></p>`), baseCaps())
	u2 := e2.detail("html").Viewer.Shortcuts.Unsubscribe
	if len(u2.BodyHintLinkIDs) != 1 || u2.BodyHintLinkIDs[0] != 1 {
		t.Errorf("chinese hint = %+v", u2.BodyHintLinkIDs)
	}

	// Quoted link is not a body hint.
	e3 := newTestEnv(t, htmlMessage("", `<blockquote><p>To unsubscribe <a href="https://q.example/u">click</a></p></blockquote>`), baseCaps())
	u3 := e3.detail("html").Viewer.Shortcuts.Unsubscribe
	if len(u3.BodyHintLinkIDs) != 0 || u3.Visible {
		t.Errorf("quoted hint leaked: %+v", u3)
	}

	// When a usable list method exists, no body hint is reported.
	e4 := newTestEnv(t, oneClickRaw(""), baseCaps())
	u4 := e4.detail("html").Viewer.Shortcuts.Unsubscribe
	if len(u4.BodyHintLinkIDs) != 0 || len(u4.Options) == 0 {
		t.Errorf("unexpected body hint with list header: %+v", u4)
	}
}

func TestUnsubscribeAttemptsRedactionAndLatestPerTarget(t *testing.T) {
	e := newTestEnv(t, oneClickRaw(""), baseCaps())
	now := e.now()
	repo := e.store.Unsubscribes()
	// Seed an older rejected attempt and a newer accepted attempt for the same key.
	old := &domain.UnsubscribeAttempt{ID: "unsub_old", MailboxID: "mb1", MessageID: e.msgID, Method: "one_click", TargetHost: "lists.example.com", Status: "rejected", HTTPStatus: 400, Detail: "http_400", CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute)}
	newer := &domain.UnsubscribeAttempt{ID: "unsub_new", MailboxID: "mb1", MessageID: e.msgID, Method: "one_click", TargetHost: "lists.example.com", Status: "accepted", HTTPStatus: 200, CreatedAt: now, UpdatedAt: now}
	if err := repo.CreateUnsubscribeAttempt(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateUnsubscribeAttempt(context.Background(), newer); err != nil {
		t.Fatal(err)
	}
	// Another target host and a URL-like corrupt row are redacted.
	other := &domain.UnsubscribeAttempt{ID: "unsub_other", MailboxID: "mb1", MessageID: e.msgID, Method: "https", TargetHost: "other.example", Status: "unknown", CreatedAt: now, UpdatedAt: now}
	dirty := &domain.UnsubscribeAttempt{ID: "unsub_dirty", MailboxID: "mb1", MessageID: e.msgID, Method: "mailto", TargetHost: "https://evil.example/path?token=SECRET", Status: "rejected", Detail: "https://evil.example/?token=SECRET", CreatedAt: now, UpdatedAt: now}
	_ = repo.CreateUnsubscribeAttempt(context.Background(), other)
	_ = repo.CreateUnsubscribeAttempt(context.Background(), dirty)

	d := e.detail("html")
	atts := d.Viewer.Shortcuts.Unsubscribe.Attempts
	if len(atts) != 3 {
		t.Fatalf("latest attempts = %+v", atts)
	}
	seen := map[string]domain.UnsubscribeAttempt{}
	for _, a := range atts {
		seen[a.Method] = a
	}
	if a := seen["one_click"]; a.ID != "unsub_new" || a.Status != "accepted" {
		t.Errorf("latest per key = %+v", a)
	}
	if _, ok := seen["https"]; !ok {
		t.Errorf("missing other target: %+v", seen)
	}
	if a := seen["mailto"]; strings.Contains(a.TargetHost, "/") || strings.Contains(a.TargetHost, "?") || strings.Contains(a.Detail, "https://") {
		t.Errorf("corrupt row not redacted: %+v", a)
	}
	// Full history method still lists all rows, redacted.
	history, err := e.svc.UnsubscribeAttempts(context.Background(), "mb1", e.msgID)
	if err != nil || len(history) != 4 {
		t.Errorf("history = %+v err=%v", history, err)
	}
	for _, a := range history {
		if strings.Contains(a.TargetHost, "SECRET") || strings.Contains(a.Detail, "SECRET") {
			t.Errorf("history leaked token: %+v", a)
		}
	}
}
