package reader

import (
	"testing"

	"mail/internal/settings"
)

func plainMessage(subject, body string) []byte {
	return []byte("From: sender@example.com\r\n" +
		"To: me@example.org\r\n" +
		"Subject: " + subject + "\r\n" +
		"Date: Tue, 15 Apr 2025 10:30:00 +0800\r\n" +
		"Message-ID: <code@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" + body)
}

func TestCopyCodeExtraction(t *testing.T) {
	cases := []struct {
		name       string
		raw        []byte
		available  bool
		code       string
		source     string
		modSetting func(e *testEnv)
	}{
		{
			name:      "subject code",
			raw:       plainMessage("Your verification code is 123456", "Welcome to the service."),
			available: true, code: "123456", source: "subject",
		},
		{
			name:      "body code",
			raw:       plainMessage("Sign in", "Your login code: 482913\nThanks"),
			available: true, code: "482913", source: "body",
		},
		{
			name:      "chinese cue and code",
			raw:       plainMessage("登录提醒", "您的验证码是 654321，请勿泄露"),
			available: true, code: "654321", source: "body",
		},
		{
			name:      "html bold code visible text",
			raw:       htmlMessage("", `<p>Your login code: <b>482913</b></p>`),
			available: true, code: "482913", source: "body",
		},
		{
			name:      "quoted plain ignored only quoted",
			raw:       plainMessage("Sign in", "> Your verification code is 999999\nThanks"),
			available: false,
		},
		{
			name:      "quoted html ignored with real code",
			raw:       htmlMessage("", `<blockquote><p>Your verification code is 999999</p></blockquote><p>Your verification code is 123456</p>`),
			available: true, code: "123456", source: "body",
		},
		{
			name:      "quoted html only",
			raw:       htmlMessage("", `<blockquote><p>Your verification code is 999999</p></blockquote><p>Thanks</p>`),
			available: false,
		},
		{
			name:      "ambiguous candidates",
			raw:       plainMessage("Sign in", "Your verification code is 123456 or 654321"),
			available: false,
		},
		{
			name:      "ambiguous subject and body candidates",
			raw:       plainMessage("Your verification code is 111111", "Your security code is 222222"),
			available: false,
		},
		{
			name:      "setting disables copy",
			raw:       plainMessage("Your verification code is 123456", "Welcome"),
			available: false,
			modSetting: func(e *testEnv) {
				e.settings.setBool("mb1", settings.KeyShowCodeCopy, false)
			},
		},
		{
			name:      "detection setting disables copy",
			raw:       plainMessage("Your verification code is 123456", "Welcome"),
			available: false,
			modSetting: func(e *testEnv) {
				e.settings.setBool("mb1", settings.KeyCodeDetection, false)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, tc.raw, baseCaps())
			if tc.modSetting != nil {
				tc.modSetting(e)
			}
			d := e.detail("html")
			cc := d.Viewer.Shortcuts.CopyCode
			if cc.Available != tc.available {
				t.Fatalf("available = %v, want %v (%+v)", cc.Available, tc.available, cc)
			}
			if tc.available {
				if cc.Code != tc.code || cc.Source != tc.source {
					t.Errorf("copy code = %+v, want %s/%s", cc, tc.code, tc.source)
				}
			} else if cc.Code != "" {
				t.Errorf("unavailable copy code leaked %q", cc.Code)
			}
			if tc.modSetting != nil && cc.Reason != "disabled" {
				t.Errorf("disabled reason = %q", cc.Reason)
			}
			// Detection never persists, logs or transmits anything.
			if e.store.messageWrite != 0 || e.store.flagUpdates != 0 || len(e.attempts()) != 0 || len(e.receipts()) != 0 ||
				e.sender.count() != 0 || e.poster.count() != 0 || e.dkimCount() != 0 || e.provider.mutates != 0 {
				t.Errorf("copy-code detection had side effects")
			}
		})
	}
}
