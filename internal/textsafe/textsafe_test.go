package textsafe

import (
	"strings"
	"testing"
)

func TestLooksLikeVerificationSubject(t *testing.T) {
	cases := map[string]bool{
		"Your Google verification code is 123456": true,
		"【GitHub】您的验证码 482913":                    true,
		"Login code":                              true,
		"Invoice 2026-03":                         false,
		"Order confirmation":                      false,
		"Security alert: new sign-in":             false,
	}
	for subj, want := range cases {
		if got := LooksLikeVerificationSubject(subj); got != want {
			t.Errorf("LooksLikeVerificationSubject(%q)=%v want %v", subj, got, want)
		}
	}
}

func TestExtractLikelyCode(t *testing.T) {
	subject, body := "Your verification code", "Hello, use code 482913 to sign in.\n> Old code 111111"
	code, source, ok := ExtractLikelyCode(subject, body)
	if !ok || code != "482913" || source != "body" {
		t.Fatalf("got %q %q %v", code, source, ok)
	}
	if _, _, ok := ExtractLikelyCode("Your code", "Your code is 123456 and ref 987654"); ok {
		t.Fatal("ambiguous codes must be suppressed")
	}
	if _, _, ok := ExtractLikelyCode("Invoice", "Amount due 12345"); ok {
		t.Fatal("no cue means no code")
	}
	if _, _, ok := ExtractLikelyCode("Your code", "> 123456"); ok {
		t.Fatal("quoted codes must be ignored")
	}
	if code, source, ok := ExtractLikelyCode("Security code 778899", "Hello"); !ok || code != "778899" || source != "subject" {
		t.Fatalf("subject code: %q %q %v", code, source, ok)
	}
}

func TestExtractLikelyCodeBoundsLargeInputs(t *testing.T) {
	// Many candidate tokens in a huge body with only a subject cue must stay
	// bounded and remain ambiguous.
	body := strings.Repeat("123456 ", 20000)
	if _, _, ok := ExtractLikelyCode("Your code", body); ok {
		t.Fatal("ambiguous large candidate body must be suppressed")
	}
	// A long run of cue occurrences does not produce unbounded windows.
	cueSpam := strings.Repeat("verification code ", 5000) + "482913"
	if _, _, ok := ExtractLikelyCode("Hello", cueSpam); ok {
		t.Fatal("cue spam beyond the scan budget should not produce a code")
	}
	// A normal code near the start of a large body still parses.
	normal := strings.Repeat("filler ", 100) + "verification code 482913 " + strings.Repeat("x", 100000)
	if code, source, ok := ExtractLikelyCode("Hello", normal); !ok || code != "482913" || source != "body" {
		t.Fatalf("large body code = %q %q %v", code, source, ok)
	}
}
