package notifications

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"mail/internal/domain"
	"mail/internal/settings"
	"mail/internal/textsafe"
)

// Privacy disclosure levels, ordered from most private to most revealing.
const (
	PrivacyGeneric = "generic"
	PrivacyMailbox = "mailbox"
	PrivacySender  = "sender"
	PrivacySubject = "subject"
	PrivacyFull    = "full"
)

// Arrival decision values recorded in the durable arrival ledger.
const (
	DecisionBaseline      = "baseline"
	DecisionNotified      = "notified"
	DecisionFallback      = "fallback"
	DecisionMuted         = "muted"
	DecisionDisabled      = "disabled"
	DecisionRead          = "read"
	DecisionOld           = "old"
	DecisionNoDestination = "no_destination"
	DecisionRebuild       = "rebuild"
)

// Optional notification payload fields in canonical output order.
var fieldOrder = []string{
	string(domain.FieldMailboxLabel),
	string(domain.FieldFrom),
	string(domain.FieldTo),
	string(domain.FieldSubject),
	string(domain.FieldBodyExcerpt),
}

// maxTelegramBodyExcerptRunes allows Telegram notifications a longer body
// preview: a single message has 4096 characters available, and the title plus
// sender lines use at most about 1230 characters, leaving room for 2500
// excerpt characters plus separators and a truncation ellipsis. Other channels
// have no arbitrary excerpt length cap; Web Push fits its JSON payload to the
// protocol's encrypted record limit at delivery time.
const maxTelegramBodyExcerptRunes = 2500

func bodyExcerptLimit(dest *domain.Destination) int {
	if dest != nil && strings.TrimSpace(dest.Kind) == KindTelegram {
		return maxTelegramBodyExcerptRunes
	}
	return 0
}

var titlePlaceholderRe = regexp.MustCompile(`\{[^{}]*\}`)

type frozenPayload struct {
	EventID      string    `json:"event_id"`
	Type         string    `json:"type"`
	MailboxID    string    `json:"mailbox_id"`
	MessageID    string    `json:"message_id"`
	ReceivedAt   time.Time `json:"received_at"`
	MailboxLabel string    `json:"mailbox_label,omitempty"`
	From         string    `json:"from,omitempty"`
	To           string    `json:"to,omitempty"`
	Subject      string    `json:"subject,omitempty"`
	TitleFormat  string    `json:"title_format,omitempty"`
}

type webhookPayload struct {
	Version      string `json:"version"`
	EventID      string `json:"event_id"`
	Type         string `json:"type"`
	ReceivedAt   string `json:"received_at"`
	URL          string `json:"url,omitempty"`
	MailboxLabel string `json:"mailbox_label,omitempty"`
	From         string `json:"from,omitempty"`
	To           string `json:"to,omitempty"`
	Subject      string `json:"subject,omitempty"`
	BodyExcerpt  string `json:"body_excerpt,omitempty"`
}

// EventID returns the stable notification event identifier for one mailbox and
// provider message id. It is deterministic so retries and replays keep the same
// event id without exposing the provider identifier.
func EventID(mailboxID, providerID string) string {
	sum := sha256.Sum256([]byte(mailboxID + "\x00" + providerID))
	return "evt_" + hex.EncodeToString(sum[:16])
}

// AuthFailureEventID returns the deterministic event identifier for one
// mailbox authorization failure episode. Callers only enqueue on the transition
// into needs_reauth, so each episode produces a fresh identifier after recovery.
func AuthFailureEventID(mailboxID string, at time.Time) string {
	sum := sha256.Sum256([]byte(mailboxID + "\x00mailbox_auth_failed\x00" + at.UTC().Format(time.RFC3339Nano)))
	return "evt_" + hex.EncodeToString(sum[:16])
}

// HashLinkToken returns the hex SHA-256 hash stored in notify_links for a raw
// opaque deep-link token.
func HashLinkToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// SecretAAD returns the associated data used with the installation cipher when
// encrypting or decrypting domain.Destination.SecretCiphertext. The destination
// id is always available before the secret is sealed.
func SecretAAD(destinationID string) string {
	return "destination:" + destinationID
}

// Fingerprint hashes the non-secret routing identity of a destination (kind,
// endpoint and topic). Jobs freeze it at enqueue time so a later endpoint or
// topic change cancels delivery instead of redirecting queued mail.
func Fingerprint(d *domain.Destination) string {
	if d == nil {
		return ""
	}
	canonical := strings.ToLower(strings.TrimSpace(d.Kind)) + "\x00" +
		strings.TrimSpace(d.Endpoint) + "\x00" + strings.TrimSpace(d.Topic)
	if strings.TrimSpace(d.Kind) == KindTelegram {
		// Telegram routing identity is the chat and optional forum topic, not
		// an owner-supplied endpoint. Changing either cancels queued jobs
		// instead of redirecting already-frozen mail.
		canonical += "\x00" + strings.TrimSpace(d.ChatID) + "\x00" +
			strconv.FormatInt(d.MessageThreadID, 10)
	}
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// ParseListID extracts the exact identifier from a List-ID header value or a
// rule value. Display phrases ("News <list.example.org>") are reduced to the
// identifier inside angle brackets; a bare value containing whitespace is a
// display phrase and is rejected. Matching is case-insensitive per RFC 2919.
func ParseListID(v string) string {
	s := strings.TrimSpace(v)
	if s == "" {
		return ""
	}
	if i := strings.IndexByte(s, '<'); i >= 0 {
		j := strings.IndexByte(s[i+1:], '>')
		if j < 0 {
			return ""
		}
		s = s[i+1 : i+1+j]
	}
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, " \t\r\n<>") {
		return ""
	}
	return strings.ToLower(s)
}

// ValidateTitleFormat validates an ntfy title template. Supported placeholders
// are {mailbox_label}, {from} and {subject}; other braces are rejected. The
// rendered title is always plain text and limited to 200 characters.
func ValidateTitleFormat(format string) error {
	if !utf8.ValidString(format) {
		return domain.NewFieldError("titleFormat", "title format must be valid UTF-8")
	}
	if utf8.RuneCountInString(format) > 200 {
		return domain.NewFieldError("titleFormat", "title format must be at most 200 characters")
	}
	for _, r := range format {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return domain.NewFieldError("titleFormat", "title format must not contain control characters")
		}
	}
	allowed := map[string]bool{"mailbox_label": true, "from": true, "subject": true}
	for i := 0; i < len(format); i++ {
		switch format[i] {
		case '{':
			j := strings.IndexByte(format[i+1:], '}')
			if j < 0 {
				return domain.NewFieldError("titleFormat", "title format has an unclosed placeholder")
			}
			name := format[i+1 : i+1+j]
			if !allowed[name] {
				return domain.NewFieldError("titleFormat", "title format contains an unknown placeholder")
			}
			i = i + 1 + j
		case '}':
			return domain.NewFieldError("titleFormat", "title format has an unmatched brace")
		}
	}
	return nil
}

// ValidateRuleConfig validates the structural, privacy-relevant constraints of
// a notification rule. Referenced mailbox and destination ids are checked by
// the API against the store.
func ValidateRuleConfig(r *domain.Rule) error {
	if r == nil {
		return domain.NewFieldError("rule", "rule is required")
	}
	var fields []domain.FieldError
	add := func(field, msg string) {
		fields = append(fields, domain.FieldError{Field: field, Message: msg})
	}
	switch r.Action {
	case "mute":
		if len(r.Targets) > 0 {
			add("targets", "mute rules must not specify targets")
		}
	case "notify", "adjust":
		if len(r.Targets) == 0 {
			add("targets", r.Action+" rules require at least one target")
		}
	default:
		add("action", "action must be mute, notify or adjust")
	}
	seenDst := map[string]bool{}
	for i := range r.Targets {
		t := &r.Targets[i]
		id := strings.TrimSpace(t.DestinationID)
		if id == "" || seenDst[id] {
			add("targets", "target destination ids must be non-empty and unique")
		}
		seenDst[id] = true
		if t.Priority != nil && (*t.Priority < 1 || *t.Priority > 5) {
			add("targets", "priority must be between 1 and 5")
		}
		if t.PrivacyMax != nil && privacyRank(*t.PrivacyMax) < 0 {
			add("targets", "privacyMax must be generic, mailbox, sender, subject or full")
		}
		if t.TitleFormat != nil {
			if err := ValidateTitleFormat(*t.TitleFormat); err != nil {
				add("targets", err.Error())
			}
		}
		if t.Suppress && r.Action != "adjust" {
			add("targets", "suppress is only allowed on adjust rules")
		}
		if r.Action == "adjust" && t.Priority == nil && t.PrivacyMax == nil && t.TitleFormat == nil && !t.DisableLink && !t.Suppress {
			add("targets", "adjust targets must set at least one override")
		}
	}
	for _, v := range r.MatchFromAddresses {
		if strings.TrimSpace(v) == "" || strings.ContainsAny(v, "<>") {
			add("matchFromAddresses", "entries must be bare email addresses")
			break
		}
		if _, err := domain.NormalizeEmail(v); err != nil {
			add("matchFromAddresses", "entries must be valid email addresses")
			break
		}
	}
	for _, v := range r.MatchFromDomains {
		if strings.TrimSpace(v) == "" {
			add("matchFromDomains", "entries must be non-empty domains")
			break
		}
		d, err := domain.NormalizeDomain(v)
		if err != nil || domain.IsPublicSuffix(d) {
			add("matchFromDomains", "entries must be exact non-public-suffix domains")
			break
		}
	}
	for _, v := range r.MatchListIDs {
		if ParseListID(v) == "" {
			add("matchListIds", "entries must be List-ID identifiers")
			break
		}
	}
	for _, v := range r.MatchSubject {
		if strings.TrimSpace(v) == "" {
			add("matchSubjectContains", "entries must be non-empty text")
			break
		}
	}
	if len(fields) > 0 {
		return &domain.ValidationError{Fields: fields}
	}
	return nil
}

// ValidateDestinationConfig validates destination fields without contacting the
// network or the outbound policy. HTTPS is required for endpoints here; the
// engine's ValidateDestination lets the injected outbound policy decide when a
// private allowlist entry is acceptable.
func ValidateDestinationConfig(d *domain.Destination) error {
	return validateDestinationConfig(d, false)
}

func validateDestinationConfig(d *domain.Destination, allowHTTP bool) error {
	if d == nil {
		return domain.NewFieldError("destination", "destination is required")
	}
	var fields []domain.FieldError
	add := func(field, msg string) {
		fields = append(fields, domain.FieldError{Field: field, Message: msg})
	}
	switch strings.TrimSpace(d.Kind) {
	case KindNtfy:
		if err := validateEndpointURL(d.Endpoint, !allowHTTP, false); err != nil {
			add("endpoint", err.Error())
		}
		if !topicRe.MatchString(d.Topic) {
			add("topic", "topic must contain only letters, digits, underscore or dash and be 1-64 characters")
		}
		if d.Priority < 0 || d.Priority > 5 {
			add("priority", "priority must be between 1 and 5")
		}
		if d.TitleFormat != "" {
			if err := ValidateTitleFormat(d.TitleFormat); err != nil {
				var ve *domain.ValidationError
				if errors.As(err, &ve) {
					for _, f := range ve.Fields {
						add("titleFormat", f.Message)
					}
				} else {
					add("titleFormat", "invalid title format")
				}
			}
		}
	case KindWebhook:
		if err := validateEndpointURL(d.Endpoint, !allowHTTP, true); err != nil {
			add("endpoint", err.Error())
		}
		if d.Priority < 0 || d.Priority > 5 {
			add("priority", "priority must be between 1 and 5")
		}
	case KindWebPush:
		if err := validateEndpointURL(d.Endpoint, !allowHTTP, true); err != nil {
			add("endpoint", err.Error())
		}
		if d.TitleFormat != "" {
			if err := ValidateTitleFormat(d.TitleFormat); err != nil {
				var ve *domain.ValidationError
				if errors.As(err, &ve) {
					for _, f := range ve.Fields {
						add("titleFormat", f.Message)
					}
				} else {
					add("titleFormat", "invalid title format")
				}
			}
		}
	case KindTelegram:
		if !validTelegramChatID(d.ChatID) {
			add("chatId", "chat id must be a numeric Telegram chat id")
		}
		if d.MessageThreadID < 0 {
			add("messageThreadId", "message thread id must not be negative")
		}
		if !validTelegramFormat(d.Format) {
			add("format", "format must be html or plain")
		}
		if d.TitleFormat != "" {
			if err := ValidateTitleFormat(d.TitleFormat); err != nil {
				var ve *domain.ValidationError
				if errors.As(err, &ve) {
					for _, f := range ve.Fields {
						add("titleFormat", f.Message)
					}
				} else {
					add("titleFormat", "invalid title format")
				}
			}
		}
	default:
		add("kind", "kind must be ntfy, webhook, webpush or telegram")
	}
	if d.PrivacyMax != "" && privacyRank(d.PrivacyMax) < 0 {
		add("privacyMax", "privacyMax must be generic, mailbox, sender, subject or full")
	}
	if len(fields) > 0 {
		return &domain.ValidationError{Fields: fields}
	}
	return nil
}

var topicRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validateEndpointURL(raw string, requireHTTPS, allowQuery bool) error {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return errors.New("endpoint is required and at most 2048 characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("endpoint must be a valid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if requireHTTPS {
		if scheme != "https" {
			return errors.New("endpoint must use HTTPS")
		}
	} else if scheme != "https" && scheme != "http" {
		return errors.New("endpoint must use HTTP or HTTPS")
	}
	if u.Host == "" || u.Hostname() == "" {
		return errors.New("endpoint must include a host")
	}
	if u.User != nil {
		return errors.New("endpoint must not contain credentials")
	}
	if u.Fragment != "" {
		return errors.New("endpoint must not contain a fragment")
	}
	if !allowQuery && u.RawQuery != "" {
		return errors.New("endpoint must not contain a query string")
	}
	return nil
}

// privacyRank maps a disclosure level to its rank, or -1 when unknown.
func privacyRank(level string) int {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", PrivacyGeneric:
		return 0
	case PrivacyMailbox:
		return 1
	case PrivacySender:
		return 2
	case PrivacySubject:
		return 3
	case PrivacyFull:
		return 4
	default:
		return -1
	}
}

func canonicalPrivacy(level string) string {
	switch privacyRank(level) {
	case 1:
		return PrivacyMailbox
	case 2:
		return PrivacySender
	case 3:
		return PrivacySubject
	case 4:
		return PrivacyFull
	default:
		return PrivacyGeneric
	}
}

func permittedFields(level string) map[string]bool {
	switch canonicalPrivacy(level) {
	case PrivacyMailbox:
		return map[string]bool{"mailbox_label": true}
	case PrivacySender:
		return map[string]bool{"mailbox_label": true, "from": true}
	case PrivacySubject:
		return map[string]bool{"mailbox_label": true, "from": true, "subject": true}
	case PrivacyFull:
		return map[string]bool{"mailbox_label": true, "from": true, "to": true, "subject": true, "body_excerpt": true}
	default:
		return map[string]bool{}
	}
}

func collapseSpaces(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			if !space {
				b.WriteByte(' ')
				space = true
			}
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

// sanitizeText removes ASCII and Unicode control/format characters from
// header-derived text and collapses whitespace into single spaces.
func sanitizeText(s string) string {
	if s == "" {
		return ""
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\r' || r == '\n' || unicode.IsSpace(r) {
			return ' '
		}
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
	cleaned = domain.StripControlChars(cleaned)
	return strings.TrimSpace(collapseSpaces(cleaned))
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}

func normalizedSender(msg *domain.MessageMeta) (addr, domainPart string) {
	if msg == nil {
		return "", ""
	}
	raw := strings.TrimSpace(msg.FromAddress)
	if raw == "" {
		return "", ""
	}
	if norm, err := domain.NormalizeEmail(raw); err == nil {
		return norm, domain.DomainOfEmail(norm)
	}
	if a, err := domain.ParseAddress(raw); err == nil {
		if norm, err := domain.NormalizeEmail(a.Email); err == nil {
			return norm, domain.DomainOfEmail(norm)
		}
	}
	return "", ""
}

func formatFrom(msg *domain.MessageMeta) string {
	name := sanitizeText(msg.FromName)
	raw := strings.TrimSpace(msg.FromAddress)
	if a, err := domain.ParseAddress(raw); err == nil {
		if name == "" {
			name = sanitizeText(a.Name)
		}
		email := sanitizeText(a.Email)
		if name != "" && email != "" {
			return name + " <" + email + ">"
		}
		if email != "" {
			return email
		}
		return name
	}
	email := sanitizeText(raw)
	if name != "" && email != "" {
		return name + " <" + email + ">"
	}
	if email != "" {
		return email
	}
	return name
}

func formatAddress(a domain.Address) string {
	name := sanitizeText(a.Name)
	email := sanitizeText(a.Email)
	if name != "" && email != "" {
		return name + " <" + email + ">"
	}
	if email != "" {
		return email
	}
	return name
}

func formatRecipients(addrs []domain.Address, mailboxEmail string) string {
	parts := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if v := formatAddress(a); v != "" {
			parts = append(parts, v)
		}
	}
	if len(parts) == 0 {
		return sanitizeText(mailboxEmail)
	}
	return sanitizeText(strings.Join(parts, ", "))
}

func buildAvailableFields(mailbox *domain.Mailbox, msg *domain.MessageMeta) (map[string]string, bool) {
	suppressed := textsafe.LooksLikeVerificationSubject(msg.Subject)
	fields := map[string]string{}
	label := sanitizeText(mailbox.Name)
	if label == "" {
		label = sanitizeText(mailbox.DisplayName)
	}
	if label != "" {
		fields["mailbox_label"] = truncateRunes(label, 256)
	}
	if from := formatFrom(msg); from != "" {
		fields["from"] = truncateRunes(from, 512)
	}
	if to := formatRecipients(msg.To, mailbox.Email); to != "" {
		fields["to"] = truncateRunes(to, 512)
	}
	if !suppressed {
		if subj := sanitizeText(msg.Subject); subj != "" {
			fields["subject"] = truncateRunes(subj, 2048)
		}
	}
	return fields, suppressed
}

func matchRule(r *domain.Rule, mailboxID, senderAddr, senderDomain, listID, subject string) bool {
	if r == nil || !r.Enabled {
		return false
	}
	if r.MailboxID != "" && r.MailboxID != mailboxID {
		return false
	}
	if !matchAddresses(r.MatchFromAddresses, senderAddr) {
		return false
	}
	if !matchDomains(r.MatchFromDomains, senderDomain) {
		return false
	}
	if !matchListIDs(r.MatchListIDs, listID) {
		return false
	}
	if !matchSubjects(r.MatchSubject, subject) {
		return false
	}
	if len(r.MatchFromAddresses) == 0 && len(r.MatchFromDomains) == 0 && len(r.MatchListIDs) == 0 && len(r.MatchSubject) == 0 {
		// An entirely empty rule matches every message in its mailbox scope.
		return true
	}
	return true
}

// RuleMatches reports whether r's enabled state, mailbox scope and matcher
// fields match one candidate event.
func RuleMatches(r *domain.Rule, mailboxID, senderAddr, senderDomain, listID, subject string) bool {
	return matchRule(r, mailboxID, senderAddr, senderDomain, listID, subject)
}

func matchAddresses(values []string, candidate string) bool {
	if len(values) == 0 {
		return true
	}
	if candidate == "" {
		return false
	}
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || strings.ContainsAny(v, "<>") {
			continue
		}
		norm, err := domain.NormalizeEmail(v)
		if err != nil {
			continue
		}
		if norm == candidate {
			return true
		}
	}
	return false
}

func matchDomains(values []string, candidate string) bool {
	if len(values) == 0 {
		return true
	}
	if candidate == "" {
		return false
	}
	for _, v := range values {
		d, err := domain.NormalizeDomain(v)
		if err != nil || d == "" {
			continue
		}
		if d == candidate {
			return true
		}
	}
	return false
}

func matchListIDs(values []string, candidate string) bool {
	if len(values) == 0 {
		return true
	}
	if candidate == "" {
		return false
	}
	for _, v := range values {
		id := ParseListID(v)
		if id == "" {
			continue
		}
		if id == candidate {
			return true
		}
	}
	return false
}

func matchSubjects(patterns []string, subject string) bool {
	if len(patterns) == 0 {
		return true
	}
	has := strings.ToLower(subject)
	for _, p := range patterns {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if strings.Contains(has, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

func reasonExcludesArrival(reason string) bool {
	r := strings.ToLower(strings.TrimSpace(reason))
	if r == "" {
		return false
	}
	for _, tok := range []string{
		"flag", "label", "moved_back", "moved-back", "movedback", "move_back",
		"historical", "history_page", "reconcile", "search", "cache", "expand", "backfill",
	} {
		if strings.Contains(r, tok) {
			return true
		}
	}
	return false
}

type routeOutcome struct {
	decision     string
	ruleID       string
	destinations []RoutingTarget
	skipped      []SkippedDestination
	hasListRules bool
}

func (e *Engine) evaluateRouting(ctx context.Context, st Store, mailbox *domain.Mailbox, msg *domain.MessageMeta, fallbackIDs []string, fallbackProvided bool) (routeOutcome, error) {
	rules, err := st.Rules().ListRules(ctx)
	if err != nil {
		return routeOutcome{}, err
	}
	destinations, err := st.Destinations().ListDestinations(ctx)
	if err != nil {
		return routeOutcome{}, err
	}
	senderAddr, senderDomain := normalizedSender(msg)
	var fallback []string
	if fallbackProvided {
		fallback = fallbackIDs
	} else {
		loaded, err := e.settings.Strings(ctx, mailbox.ID, settings.KeyNotifyFallback)
		if err != nil {
			return routeOutcome{}, err
		}
		fallback = loaded
	}
	result := EvaluateRouting(RoutingInput{
		MailboxID:              mailbox.ID,
		SenderAddr:             senderAddr,
		SenderDomain:           senderDomain,
		ListID:                 ParseListID(msg.ListID),
		Subject:                msg.Subject,
		Rules:                  rules,
		Destinations:           destinations,
		FallbackDestinationIDs: fallback,
	})
	return routeOutcome{
		decision:     result.Decision,
		ruleID:       result.RuleID,
		destinations: result.Destinations,
		skipped:      result.Skipped,
		hasListRules: result.HasListRules,
	}, nil
}

// freezeJobPayload intersects the message's allowed values with the target's
// disclosure level, drops suppressed subjects and returns what is stored with
// the job. The body excerpt is marked allowed for full targets and loaded
// lazily at delivery time so the sync transaction never fetches message bodies.
// freezeAuthFailurePayload freezes a system alert payload. Only the mailbox
// label is eligible, and only when the destination disclosure level permits it.
func freezeAuthFailurePayload(eventID string, mailbox *domain.Mailbox, target RoutingTarget, fields map[string]string, now time.Time) ([]string, string, []byte, error) {
	level := canonicalPrivacy(target.PrivacyMax)
	permitted := permittedFields(level)
	allowed := make([]string, 0, 1)
	payload := frozenPayload{
		EventID:     eventID,
		Type:        EventTypeMailboxAuthFailed,
		MailboxID:   mailbox.ID,
		ReceivedAt:  now,
		TitleFormat: target.TitleFormat,
	}
	if permitted["mailbox_label"] {
		if label := fields["mailbox_label"]; label != "" {
			label = truncateRunes(sanitizeText(label), 256)
			if label != "" {
				allowed = append(allowed, "mailbox_label")
				payload.MailboxLabel = label
			}
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, "", nil, err
	}
	return allowed, level, raw, nil
}

func freezeJobPayload(eventID, typ string, mailbox *domain.Mailbox, msg *domain.MessageMeta, target RoutingTarget, fields map[string]string, now time.Time) ([]string, string, []byte, error) {
	suppressed := textsafe.LooksLikeVerificationSubject(msg.Subject)
	level := canonicalPrivacy(target.PrivacyMax)
	permitted := permittedFields(level)
	allowed := make([]string, 0, 3)
	payload := frozenPayload{
		EventID:     eventID,
		Type:        typ,
		MailboxID:   mailbox.ID,
		MessageID:   msg.ID,
		ReceivedAt:  msg.ReceivedAt,
		TitleFormat: target.TitleFormat,
	}
	for _, f := range fieldOrder {
		if !permitted[f] {
			continue
		}
		if f == string(domain.FieldBodyExcerpt) {
			if !suppressed {
				allowed = append(allowed, f)
			}
			continue
		}
		v := fields[f]
		if f == string(domain.FieldSubject) && suppressed {
			continue
		}
		if v == "" {
			continue
		}
		allowed = append(allowed, f)
		switch f {
		case "mailbox_label":
			payload.MailboxLabel = v
		case "from":
			payload.From = v
		case "to":
			payload.To = v
		case "subject":
			payload.Subject = v
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, "", nil, err
	}
	return allowed, level, raw, nil
}

func decodeFrozenPayload(raw []byte, job *domain.NotificationJob) frozenPayload {
	var p frozenPayload
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &p)
	}
	if p.EventID == "" {
		p.EventID = job.EventID
	}
	if p.Type == "" {
		p.Type = "new_mail"
	}
	if p.MailboxID == "" {
		p.MailboxID = job.MailboxID
	}
	if p.MessageID == "" {
		p.MessageID = job.MessageID
	}
	if p.ReceivedAt.IsZero() {
		p.ReceivedAt = job.CreatedAt
	}
	return p
}

// effectiveDeliveryFields recomputes the allowed optional fields at delivery
// time: the frozen job list is intersected with current disclosure limits and
// with the destination maximum. A more permissive edit can never add a field.
func effectiveDeliveryFields(jobAllowed []string, level string, p *frozenPayload) (map[string]string, []string) {
	permitted := permittedFields(level)
	inJob := make(map[string]bool, len(jobAllowed))
	for _, f := range jobAllowed {
		inJob[f] = true
	}
	fields := map[string]string{}
	allowed := make([]string, 0, len(fieldOrder))
	for _, f := range fieldOrder {
		if !inJob[f] || !permitted[f] {
			continue
		}
		var v string
		switch f {
		case "mailbox_label":
			v = p.MailboxLabel
		case "from":
			v = p.From
		case "to":
			v = p.To
		case "subject":
			v = p.Subject
			if textsafe.LooksLikeVerificationSubject(v) {
				continue
			}
		case "body_excerpt":
			continue
		}
		if v == "" {
			continue
		}
		fields[f] = v
		allowed = append(allowed, f)
	}
	return fields, allowed
}

func renderTitle(level, format string, fields map[string]string) string {
	if strings.TrimSpace(format) == "" {
		if canonicalPrivacy(level) == PrivacyFull {
			if v := fields["subject"]; v != "" {
				return truncateRunes(sanitizeText(v), 200)
			}
		}
		if v := fields["mailbox_label"]; v != "" {
			return truncateRunes(sanitizeText(v), 200)
		}
		return "New mail"
	}
	// Replace placeholders in one pass so literal text inserted from message
	// fields is never re-scanned as another placeholder.
	out := titlePlaceholderRe.ReplaceAllStringFunc(format, func(m string) string {
		name := m[1 : len(m)-1]
		if v, ok := fields[name]; ok {
			return v
		}
		return ""
	})
	out = sanitizeText(out)
	if out == "" {
		return "New mail"
	}
	return truncateRunes(out, 200)
}

func renderAuthFailureTitle(format string, fields map[string]string) string {
	if strings.TrimSpace(format) != "" {
		out := titlePlaceholderRe.ReplaceAllStringFunc(format, func(m string) string {
			name := m[1 : len(m)-1]
			if v, ok := fields[name]; ok {
				return v
			}
			return ""
		})
		out = sanitizeText(out)
		if out != "" {
			return truncateRunes(out, 200)
		}
	}
	if label := fields["mailbox_label"]; label != "" {
		return truncateRunes("Reauthorization required: "+sanitizeText(label), 200)
	}
	return "Mailbox reauthorization required"
}

func authFailureBody(fields map[string]string) string {
	if label := strings.TrimSpace(fields["mailbox_label"]); label != "" {
		return "Mailbox: " + sanitizeText(label) + "\nAuthorization expired. Reauthorize in Settings."
	}
	return "Authorization expired. Reauthorize in Settings."
}

func renderEventTitle(typ, level, format string, fields map[string]string) string {
	if typ == EventTypeMailboxAuthFailed {
		return renderAuthFailureTitle(format, fields)
	}
	return renderTitle(level, format, fields)
}

func buildEventNtfyBody(typ, level string, fields map[string]string) string {
	if typ == EventTypeMailboxAuthFailed {
		return authFailureBody(fields)
	}
	return buildNtfyBody(level, fields)
}

func buildEventWebPushBody(typ, level string, fields map[string]string) string {
	if typ == EventTypeMailboxAuthFailed {
		return authFailureBody(fields)
	}
	return buildWebPushBody(level, fields)
}

func buildFullBody(fields map[string]string) string {
	lines := make([]string, 0, 4)
	if v := fields["from"]; v != "" {
		lines = append(lines, "From: "+v)
	}
	if v := fields["to"]; v != "" {
		lines = append(lines, "To: "+v)
	}
	if v := fields["body_excerpt"]; v != "" {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, v)
	}
	return strings.Join(lines, "\n")
}

func buildNtfyBody(level string, fields map[string]string) string {
	if canonicalPrivacy(level) == PrivacyFull {
		if body := buildFullBody(fields); body != "" {
			return body
		}
		return "New mail"
	}
	lines := []string{"New mail"}
	if v := fields["from"]; v != "" {
		lines = append(lines, "From: "+v)
	}
	if v := fields["subject"]; v != "" {
		lines = append(lines, "Subject: "+v)
	}
	return strings.Join(lines, "\n")
}

func receivedAtString(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func buildWebhookJSON(eventID, typ string, receivedAt time.Time, deepURL string, fields map[string]string) ([]byte, error) {
	body := webhookPayload{
		Version:    "1",
		EventID:    eventID,
		Type:       typ,
		ReceivedAt: receivedAtString(receivedAt),
		URL:        deepURL,
	}
	for _, f := range fieldOrder {
		v := fields[f]
		if v == "" {
			continue
		}
		switch f {
		case "mailbox_label":
			body.MailboxLabel = v
		case "from":
			body.From = v
		case "to":
			body.To = v
		case "subject":
			body.Subject = v
		case "body_excerpt":
			body.BodyExcerpt = v
		}
	}
	return json.Marshal(body)
}

func previewWebhookMap(eventID, typ string, receivedAt time.Time, fields map[string]string) map[string]any {
	m := map[string]any{
		"version":     "1",
		"event_id":    eventID,
		"type":        typ,
		"received_at": receivedAtString(receivedAt),
	}
	for _, f := range fieldOrder {
		if v := fields[f]; v != "" {
			m[f] = v
		}
	}
	return m
}
