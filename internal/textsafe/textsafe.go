// Package textsafe holds local, non-persistent text heuristics shared by the
// reader shortcut and notification subject redaction. Detection never logs,
// indexes or transmits extracted codes.
package textsafe

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxCodeScanBytes = 64 << 10
	maxCueSpans      = 64
)

var verificationCues = []string{
	"verification code", "verify your", "verify code", "verification",
	"security code", "one-time code", "one time code", "onetime code",
	"login code", "sign-in code", "sign in code", "confirmation code",
	"access code", "authentication code", "passcode", "otp",
	"验证码", "校验码", "动态码", "动态密码", "登录码", "登录验证", "安全码", "确认码",
}

var codeRegexes = []*regexp.Regexp{
	regexp.MustCompile(`\b\d{4,8}\b`),
	regexp.MustCompile(`\b\d{3}[- ]\d{3,4}\b`),
	regexp.MustCompile(`\b[A-Za-z0-9]{4,8}[- ]?[A-Za-z0-9]{0,4}\b`),
	regexp.MustCompile(`\b[A-Z0-9]{4,8}\b`),
}

func lowerContainsCue(s string) bool {
	ls := strings.ToLower(s)
	for _, cue := range verificationCues {
		if strings.Contains(ls, cue) {
			return true
		}
	}
	return false
}

// LooksLikeVerificationSubject reports whether a subject reveals a likely
// verification code context. Notification subjects matching this are suppressed
// before preview, queueing and delivery.
func LooksLikeVerificationSubject(subject string) bool {
	s := strings.ToLower(strings.TrimSpace(subject))
	if s == "" {
		return false
	}
	for _, cue := range verificationCues {
		if !strings.Contains(s, cue) {
			continue
		}
		// A cue alone is enough to treat the subject as sensitive; codes are
		// commonly only in the body.
		return true
	}
	return false
}

func isCodeToken(tok string) bool {
	if len(tok) < 4 || len(tok) > 10 {
		return false
	}
	var digits, letters int
	for _, r := range tok {
		switch {
		case unicode.IsDigit(r):
			digits++
		case unicode.IsLetter(r):
			letters++
		case r == '-' || r == ' ':
		default:
			return false
		}
	}
	if digits == 0 {
		return false
	}
	if letters == 0 {
		// plain digit groups are codes
		d := strings.NewReplacer("-", "", " ", "").Replace(tok)
		return len(d) >= 4 && len(d) <= 8
	}
	// Alphanumeric codes: require both a digit and a letter and a compact form.
	return len(tok) <= 9 && strings.Count(tok, " ") == 0
}

// cueWindows returns the substrings within roughly 100 characters of any
// verification cue so unrelated numbers elsewhere in a message do not create
// ambiguous "codes".
func cueWindows(s string) []string {
	ls := strings.ToLower(s)
	var spans [][2]int
	for _, cue := range verificationCues {
		start := 0
		for len(spans) < maxCueSpans {
			i := strings.Index(ls[start:], cue)
			if i < 0 {
				break
			}
			i += start
			spans = append(spans, [2]int{i, i + len(cue)})
			start = i + len(cue)
		}
		if len(spans) >= maxCueSpans {
			break
		}
	}
	if len(spans) == 0 {
		return nil
	}
	var windows []string
	for _, sp := range spans {
		lo := sp[0] - 60
		if lo < 0 {
			lo = 0
		}
		hi := sp[1] + 120
		if hi > len(s) {
			hi = len(s)
		}
		// Avoid splitting a UTF-8 rune.
		for lo > 0 && !utf8.RuneStart(s[lo]) {
			lo--
		}
		for hi < len(s) && !utf8.RuneStart(s[hi]) {
			hi++
		}
		windows = append(windows, s[lo:hi])
	}
	return windows
}

func findCodeCandidatesInWindows(windows []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(tok string) {
		tok = strings.TrimSpace(strings.Trim(tok, ".,;:()[]{}<>\"'"))
		if !isCodeToken(tok) {
			return
		}
		key := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(tok))
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, tok)
	}
	for _, window := range windows {
		for _, re := range codeRegexes {
			for _, m := range re.FindAllString(window, -1) {
				add(m)
				if len(out) > 1 {
					return out
				}
			}
		}
	}
	return out
}

func truncateBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		cut = i
	}
	return s[:cut]
}

func findCodeCandidates(s string) []string {
	return findCodeCandidatesInWindows(cueWindows(s))
}

// StripQuotedLines removes quoted body text before code detection. It handles
// RFC-style ">" quotes and common reply separators; it is deliberately local and
// conservative.
func StripQuotedLines(text string) string {
	var b strings.Builder
	remaining := text
	for len(remaining) > 0 && b.Len() < maxCodeScanBytes {
		line := remaining
		if i := strings.IndexByte(remaining, '\n'); i >= 0 {
			line = remaining[:i]
			remaining = remaining[i+1:]
		} else {
			remaining = ""
		}
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, ">") {
			continue
		}
		if strings.HasPrefix(trimmed, "--") || strings.HasPrefix(trimmed, "——") {
			// Signature delimiter (RFC 3676 is "-- "); stop after it.
			if trimmed == "--" || trimmed == "-- " {
				continue
			}
		}
		room := maxCodeScanBytes - b.Len()
		if len(line) > room {
			b.WriteString(truncateBytes(line, room))
			break
		}
		b.WriteString(line)
		if b.Len() < maxCodeScanBytes {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// ExtractLikelyCode finds one unambiguous code near a verification cue in the
// subject or visible unquoted text. Quoted lines are ignored. When several
// different candidates exist the result is suppressed (ok=false).
func ExtractLikelyCode(subject, visibleText string) (code, source string, ok bool) {
	subj := truncateBytes(strings.TrimSpace(subject), maxCodeScanBytes)
	body := StripQuotedLines(visibleText)

	subjHasCue := lowerContainsCue(subj)
	bodyHasCue := lowerContainsCue(body)

	var subjCandidates, bodyCandidates []string
	if subjHasCue {
		subjCandidates = findCodeCandidates(subj)
	}
	if bodyHasCue {
		bodyCandidates = findCodeCandidates(body)
	} else if subjHasCue {
		// The body may carry the code for a subject cue ("Your code: 123456")
		// without repeating the cue.
		bodyCandidates = findCodeCandidatesInWindows([]string{body})
	}
	if !subjHasCue && !bodyHasCue {
		return "", "", false
	}

	all := map[string]bool{}
	norm := func(s string) string {
		return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(s))
	}
	subjSet := map[string]bool{}
	for _, c := range subjCandidates {
		subjSet[norm(c)] = true
		all[norm(c)] = true
	}
	bodySet := map[string]bool{}
	for _, c := range bodyCandidates {
		bodySet[norm(c)] = true
		all[norm(c)] = true
	}
	// The verification cue itself is not a code; the generic word regex can pick
	// up cue-adjacent short words (e.g. "code" has no digit so already excluded).
	if len(all) != 1 {
		return "", "", false
	}
	for key := range all {
		for _, c := range append(append([]string{}, subjCandidates...), bodyCandidates...) {
			if norm(c) == key {
				if subjSet[key] && bodySet[key] {
					return c, "subject", true
				}
				if subjSet[key] {
					return c, "subject", true
				}
				if bodySet[key] {
					return c, "body", true
				}
			}
		}
	}
	return "", "", false
}
