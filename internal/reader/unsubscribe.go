package reader

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"mail/internal/domain"
	"mail/internal/settings"
)

const (
	maxMailtoSubject = 900
	maxMailtoBody    = 8000
)

// parseListUnsubscribe parses an RFC 2369 List-Unsubscribe value: one or more
// comma-separated URIs, each enclosed in angle brackets, with no whitespace or
// control characters inside. It returns the URIs in advertised order.
func parseListUnsubscribe(value string) ([]string, error) {
	v := strings.TrimSpace(value)
	if v == "" {
		return nil, errors.New("empty header")
	}
	var out []string
	i := 0
	for {
		for i < len(v) && (v[i] == ' ' || v[i] == '\t') {
			i++
		}
		if i >= len(v) {
			return nil, errors.New("missing entry")
		}
		if v[i] != '<' {
			return nil, errors.New("entry must be bracketed")
		}
		rest := v[i+1:]
		j := strings.IndexByte(rest, '>')
		if j < 0 {
			return nil, errors.New("unterminated entry")
		}
		raw := rest[:j]
		if raw == "" || len(raw) > 65536 {
			return nil, errors.New("invalid uri")
		}
		if strings.IndexFunc(raw, func(r rune) bool {
			return r < 0x20 || r == 0x7f || unicode.IsSpace(r) || r == '<' || r == '>'
		}) >= 0 {
			return nil, errors.New("invalid uri")
		}
		out = append(out, raw)
		if len(out) > 20 {
			return nil, errors.New("too many entries")
		}
		i = i + 1 + j + 1
		for i < len(v) && (v[i] == ' ' || v[i] == '\t') {
			i++
		}
		if i >= len(v) {
			break
		}
		if v[i] != ',' {
			return nil, errors.New("expected comma")
		}
		i++
	}
	if len(out) == 0 {
		return nil, errors.New("no entries")
	}
	return out, nil
}

func uriScheme(raw string) string {
	i := strings.IndexByte(raw, ':')
	if i <= 0 {
		return ""
	}
	s := strings.ToLower(raw[:i])
	for _, r := range s {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '+' && r != '-' && r != '.' {
			return ""
		}
	}
	return s
}

// validateManualHTTPS validates an advertised HTTPS unsubscribe URI for the
// "open page" flow. The server never fetches it; ordinary HTTPS ports, no
// userinfo and no control characters are allowed.
func validateManualHTTPS(raw string) (host, clean string, ok bool) {
	if raw == "" || !strings.HasPrefix(strings.ToLower(raw), "https://") {
		return "", "", false
	}
	info, ok := parseURLInfo(raw, false)
	if !ok || info.Scheme != "https" || info.UserInfo || info.Host == "" {
		return "", "", false
	}
	return info.Host, info.Clean, true
}

type mailtoCommand struct {
	Recipient string
	Subject   string
	Body      string
}

func containsHeaderInjection(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}

// parseMailtoCommand strictly parses a mailto: list command. Exactly one
// recipient is allowed, and the only accepted query headers are subject and
// body (each at most once). Any other header, duplicate, ambiguous recipient
// or control character is rejected.
func parseMailtoCommand(raw string) (mailtoCommand, error) {
	s := strings.TrimSpace(raw)
	if len(s) < 8 || !strings.EqualFold(s[:7], "mailto:") {
		return mailtoCommand{}, errors.New("not a mailto uri")
	}
	rest := s[7:]
	if rest == "" {
		return mailtoCommand{}, errors.New("missing recipient")
	}
	addrPart := rest
	query := ""
	if i := strings.IndexByte(rest, '?'); i >= 0 {
		addrPart = rest[:i]
		query = rest[i+1:]
	}
	if addrPart == "" || strings.ContainsAny(addrPart, ",;") {
		return mailtoCommand{}, errors.New("ambiguous recipient")
	}
	decodedAddr, err := urlPathUnescape(addrPart)
	if err != nil {
		return mailtoCommand{}, errors.New("invalid recipient encoding")
	}
	if decodedAddr == "" || strings.ContainsAny(decodedAddr, ",;<>\"()[]\\") ||
		strings.IndexFunc(decodedAddr, unicode.IsSpace) >= 0 || strings.Count(decodedAddr, "@") != 1 {
		return mailtoCommand{}, errors.New("invalid recipient")
	}
	recipient, err := domain.NormalizeEmail(decodedAddr)
	if err != nil {
		return mailtoCommand{}, errors.New("invalid recipient")
	}
	cmd := mailtoCommand{Recipient: recipient}
	if query == "" {
		return cmd, nil
	}
	seen := map[string]bool{}
	for _, pair := range strings.Split(query, "&") {
		if pair == "" {
			return mailtoCommand{}, errors.New("empty query field")
		}
		k, v, _ := strings.Cut(pair, "=")
		decK, err := urlPathUnescape(k)
		if err != nil {
			return mailtoCommand{}, errors.New("invalid query encoding")
		}
		lk := strings.ToLower(decK)
		if lk != "subject" && lk != "body" {
			return mailtoCommand{}, errors.New("header not allowed")
		}
		if seen[lk] {
			return mailtoCommand{}, errors.New("duplicate header")
		}
		seen[lk] = true
		decV, err := urlPathUnescape(v)
		if err != nil {
			return mailtoCommand{}, errors.New("invalid value encoding")
		}
		if containsHeaderInjection(decV) {
			return mailtoCommand{}, errors.New("header injection")
		}
		switch lk {
		case "subject":
			if len(decV) > maxMailtoSubject {
				return mailtoCommand{}, errors.New("subject too large")
			}
			cmd.Subject = decV
		case "body":
			if len(decV) > maxMailtoBody {
				return mailtoCommand{}, errors.New("body too large")
			}
			cmd.Body = decV
		}
	}
	return cmd, nil
}

// buildUnsubscribeShortcut derives the options shown in Detail from top-level
// headers only. It never verifies DKIM, submits anything or performs network
// access beyond reading attempt history.
func (s *Service) buildUnsubscribeShortcut(ctx context.Context, lm *loadedMessage, san *sanitizedMessage, showUnsub, oneClickSetting bool) (UnsubscribeShortcut, error) {
	out := UnsubscribeShortcut{
		ListID:  lm.parsed.ListID,
		Options: []UnsubscribeOption{},
	}
	if !showUnsub {
		return out, nil
	}
	out.Attempts = s.latestAttempts(ctx, lm.mailboxID, lm.messageID)
	if lm.phishing {
		out.BlockedReason = "phishing"
		return out, nil
	}
	if lm.junk {
		out.BlockedReason = "junk"
		return out, nil
	}

	luVals := lm.parsed.RawHeaderValues("List-Unsubscribe")
	lupVals := lm.parsed.RawHeaderValues("List-Unsubscribe-Post")

	if len(luVals) == 0 {
		if len(lupVals) > 0 {
			out.BlockedReason = "invalid_headers"
			return out, nil
		}
		if len(san.BodyHintLinkIDs) > 0 {
			out.BodyHintLinkIDs = san.BodyHintLinkIDs
			out.Visible = true
		}
		return out, nil
	}
	if len(luVals) > 1 || len(lupVals) > 1 {
		out.BlockedReason = "conflicting_headers"
		return out, nil
	}
	entries, err := parseListUnsubscribe(luVals[0])
	if err != nil {
		out.BlockedReason = "malformed_headers"
		return out, nil
	}

	// Manual options preserve the advertised order.
	for i, raw := range entries {
		switch uriScheme(raw) {
		case "https":
			if host, _, ok := validateManualHTTPS(raw); ok {
				out.Options = append(out.Options, UnsubscribeOption{
					Method:   "https",
					Label:    "Open unsubscribe page",
					Host:     host,
					URIIndex: i,
					Eligible: true,
				})
			}
		case "mailto":
			if cmd, merr := parseMailtoCommand(raw); merr == nil {
				out.Options = append(out.Options, UnsubscribeOption{
					Method:   "mailto",
					Label:    "Prepare unsubscribe email",
					Host:     domain.DomainOfEmail(cmd.Recipient),
					Address:  cmd.Recipient,
					URIIndex: i,
					Eligible: true,
				})
			}
		}
	}

	oneClickReason := ""
	if len(lupVals) == 0 {
		oneClickReason = "missing_post"
	} else if lupVals[0] != "List-Unsubscribe=One-Click" {
		oneClickReason = "invalid_post"
	}
	eligibleStructure := false
	if oneClickReason == "" {
		if len(entries) != 1 {
			oneClickReason = "multiple_uris"
		} else if uriScheme(entries[0]) != "https" {
			oneClickReason = "not_https"
		} else if _, _, ok := validateManualHTTPS(entries[0]); !ok {
			oneClickReason = "url_not_eligible"
		} else if _, verr := ValidatePublicHTTPSURL(entries[0]); verr != nil {
			oneClickReason = "url_not_eligible"
		} else {
			eligibleStructure = true
		}
	}

	if eligibleStructure {
		switch {
		case !lm.capsOK || !lm.capabilities.OneClickUnsubscribe:
			out.OneClickReason = oneClickUnavailableReason(lm)
		case !oneClickSetting:
			out.OneClickReason = "one_click_setting_disabled"
		default:
			host, _ := ValidatePublicHTTPSURL(entries[0])
			opts := make([]UnsubscribeOption, 0, len(out.Options)+1)
			opts = append(opts, UnsubscribeOption{
				Method:   "one_click",
				Label:    "Unsubscribe",
				Host:     host,
				URIIndex: 0,
				Eligible: true,
			})
			opts = append(opts, out.Options...)
			out.Options = opts
			out.Warning = "Only the address that received this message is affected; forwarded mail and aliases may not represent your subscription."
		}
	} else {
		out.OneClickReason = oneClickReason
	}

	if len(out.Options) == 0 && len(san.BodyHintLinkIDs) > 0 {
		out.BodyHintLinkIDs = san.BodyHintLinkIDs
	}
	out.Visible = len(out.Options) > 0 || len(out.BodyHintLinkIDs) > 0
	return out, nil
}

func oneClickUnavailableReason(lm *loadedMessage) string {
	if lm != nil && lm.capabilities.OneClickReason != "" {
		return lm.capabilities.OneClickReason
	}
	return "capability_unavailable"
}

func hostOnly(raw string) string {
	v := strings.TrimSpace(raw)
	if i := strings.Index(v, "://"); i >= 0 {
		v = v[i+3:]
	}
	if i := strings.IndexAny(v, "/?# "); i >= 0 {
		v = v[:i]
	}
	if i := strings.LastIndexByte(v, '@'); i >= 0 {
		v = v[i+1:]
	}
	if !strings.HasPrefix(v, "[") && strings.Count(v, ":") == 1 {
		if i := strings.IndexByte(v, ':'); i >= 0 {
			v = v[:i]
		}
	}
	return strings.ToLower(v)
}

func safeDetail(detail string) string {
	if len(detail) > 48 {
		return ""
	}
	for _, r := range detail {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return ""
	}
	return detail
}

func redactedAttempt(a domain.UnsubscribeAttempt) domain.UnsubscribeAttempt {
	a.TargetHost = hostOnly(a.TargetHost)
	// Detail is a stable machine code, never a URL or response body.
	a.Detail = safeDetail(a.Detail)
	return a
}

func (s *Service) latestAttempts(ctx context.Context, mailboxID, messageID string) []domain.UnsubscribeAttempt {
	if s.cfg.Store == nil || s.cfg.Store.Unsubscribes() == nil {
		return nil
	}
	list, err := s.cfg.Store.Unsubscribes().ListUnsubscribeAttempts(ctx, mailboxID, messageID, 100)
	if err != nil || len(list) == 0 {
		return nil
	}
	latest := map[string]domain.UnsubscribeAttempt{}
	for _, a := range list {
		a = redactedAttempt(a)
		key := a.Method + "\x00" + a.TargetHost
		prev, ok := latest[key]
		if !ok || a.UpdatedAt.After(prev.UpdatedAt) || (a.UpdatedAt.Equal(prev.UpdatedAt) && a.CreatedAt.After(prev.CreatedAt)) {
			latest[key] = a
		}
	}
	out := make([]domain.UnsubscribeAttempt, 0, len(latest))
	for _, a := range latest {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		if out[i].Method != out[j].Method {
			return out[i].Method < out[j].Method
		}
		return out[i].TargetHost < out[j].TargetHost
	})
	if len(out) > 20 {
		out = out[:20]
	}
	return out
}

// UnsubscribeAttempts returns the redacted attempt history for one message.
// If mailboxID is empty it is derived from messageID.
func (s *Service) UnsubscribeAttempts(ctx context.Context, mailboxID, messageID string) ([]domain.UnsubscribeAttempt, error) {
	if mailboxID == "" {
		mb, _, err := domain.ParseMessageID(messageID)
		if err != nil {
			return nil, domain.Errorf(domain.ErrInvalid, "invalid message id")
		}
		mailboxID = mb
	}
	if s.cfg.Store == nil || s.cfg.Store.Unsubscribes() == nil {
		return nil, unavailable("attempt store unavailable")
	}
	list, err := s.cfg.Store.Unsubscribes().ListUnsubscribeAttempts(ctx, mailboxID, messageID, 100)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return []domain.UnsubscribeAttempt{}, nil
		}
		return nil, unavailable("attempt lookup failed")
	}
	out := make([]domain.UnsubscribeAttempt, 0, len(list))
	for _, a := range list {
		out = append(out, redactedAttempt(a))
	}
	return out, nil
}

// PrepareUnsubscribe prepares one unsubscribe method:
//   - "one_click": validates headers, capability, setting and DKIM coverage and
//     returns a short-lived single-use confirmation bound to the session,
//     mailbox, message version and verified destination.
//   - "https": returns the advertised HTTPS URL and host for the client to
//     open externally. The server never fetches it.
//   - "mailto": validates the single-recipient plain command and creates a
//     plain unsigned draft via DraftCreator.
func (s *Service) PrepareUnsubscribe(ctx context.Context, sessionID, messageID, method string, uriIndex int) (*PrepareResult, error) {
	if sessionID == "" {
		return nil, invalid("session_required", "session is required")
	}
	if s.cfg.Settings == nil {
		return nil, unavailable("settings unavailable")
	}
	method = strings.ToLower(strings.TrimSpace(method))
	var lm *loadedMessage
	var err error
	if method == "one_click" {
		lm, err = s.loadOriginalFresh(ctx, messageID)
	} else {
		lm, err = s.loadMessageFresh(ctx, messageID)
	}
	if err != nil {
		return nil, err
	}
	showUnsub, err := s.cfg.Settings.Bool(ctx, lm.mailboxID, settings.KeyShowUnsubscribe)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	if !showUnsub {
		return nil, unsupported("unsubscribe_hidden", "unsubscribe shortcut is hidden")
	}
	if lm.phishing {
		return nil, unsupported("phishing", "external actions are disabled for phishing messages")
	}
	if lm.junk {
		return nil, unsupported("junk", "external actions are disabled for junk messages")
	}
	switch method {
	case "one_click":
		return s.prepareOneClick(ctx, sessionID, lm)
	case "https":
		return s.prepareHTTPS(lm, uriIndex)
	case "mailto":
		return s.prepareMailto(ctx, lm, uriIndex)
	default:
		return nil, invalid("invalid_method", "unknown unsubscribe method")
	}
}

// verifyOneClickEligibility performs the full local evidence checks for an
// RFC 8058 request using the original raw bytes: exactly one List-Unsubscribe
// with one HTTPS URI, exactly one exact List-Unsubscribe-Post, URL validator
// acceptance, and exactly one valid aligned DKIM signature covering both
// headers.
func (s *Service) verifyOneClickEligibility(ctx context.Context, lm *loadedMessage) (verifiedURL, host, listID string, err error) {
	if lm.phishing {
		return "", "", "", unsupported("phishing", "external actions are disabled for phishing messages")
	}
	if lm.junk {
		return "", "", "", unsupported("junk", "external actions are disabled for junk messages")
	}
	if !lm.capsOK || !lm.capabilities.OneClickUnsubscribe {
		return "", "", "", unsupported(oneClickUnavailableReason(lm), "adapter cannot supply trustworthy one-click evidence")
	}
	lu := lm.parsed.RawHeaderValues("List-Unsubscribe")
	lup := lm.parsed.RawHeaderValues("List-Unsubscribe-Post")
	if len(lu) == 0 {
		return "", "", "", unsupported("one_click_ineligible", "List-Unsubscribe header is missing")
	}
	if len(lu) > 1 || len(lup) > 1 {
		return "", "", "", unsupported("conflicting_headers", "conflicting list headers")
	}
	if len(lup) != 1 {
		return "", "", "", unsupported("missing_post", "List-Unsubscribe-Post header is missing")
	}
	if lup[0] != "List-Unsubscribe=One-Click" {
		return "", "", "", unsupported("invalid_post", "List-Unsubscribe-Post value is not exact")
	}
	entries, perr := parseListUnsubscribe(lu[0])
	if perr != nil {
		return "", "", "", unsupported("malformed_headers", "List-Unsubscribe header is malformed")
	}
	if len(entries) != 1 {
		return "", "", "", unsupported("multiple_uris", "List-Unsubscribe must contain exactly one URI")
	}
	raw := entries[0]
	if uriScheme(raw) != "https" {
		return "", "", "", unsupported("not_https", "one-click URI must use https")
	}
	info, ok := parseURLInfo(raw, false)
	if !ok || info.Scheme != "https" || info.UserInfo || info.Host == "" || (info.Port != "" && info.Port != "443") {
		return "", "", "", unsupported("url_ineligible", "URL must be public HTTPS on port 443 without credentials")
	}
	validator := s.cfg.URLValidator
	if validator == nil {
		validator = ValidatePublicHTTPSURL
	}
	vhost, verr := validator(raw)
	if verr != nil || strings.TrimSpace(vhost) == "" {
		return "", "", "", unsupported("url_ineligible", "URL failed destination validation")
	}
	if dkerr := s.verifyOneClickDKIM(ctx, lm); dkerr != nil {
		return "", "", "", dkerr
	}
	return raw, info.Host, lm.parsed.ListID, nil
}

func (s *Service) prepareOneClick(ctx context.Context, sessionID string, lm *loadedMessage) (*PrepareResult, error) {
	oneClickSetting, err := s.cfg.Settings.Bool(ctx, lm.mailboxID, settings.KeyOneClickEnabled)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	if !oneClickSetting {
		return nil, unsupported("one_click_setting_disabled", "one-click unsubscribe is disabled in settings")
	}
	verifiedURL, host, listID, err := s.verifyOneClickEligibility(ctx, lm)
	if err != nil {
		return nil, err
	}
	fp, err := s.settingsFingerprint(ctx, lm.mailboxID)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	now := s.now()
	expires := now.Add(s.actionTTL)
	a := &confirmAction{
		ID:                  "ua_" + domain.RandomToken(24),
		SessionID:           sessionID,
		MailboxID:           lm.mailboxID,
		MessageID:           lm.messageID,
		Method:              "one_click",
		VerifiedURL:         verifiedURL,
		TargetHost:          host,
		ListID:              listID,
		RawHash:             sha256Hex(lm.raw),
		SettingsFingerprint: fp,
		CreatedAt:           now,
		ExpiresAt:           expires,
	}
	s.mu.Lock()
	s.cleanupExpiredActionsLocked(now)
	s.actionSeq++
	a.Seq = s.actionSeq
	s.actions[a.ID] = a
	s.mu.Unlock()

	exp := expires
	return &PrepareResult{
		Kind:       "confirmation",
		ActionID:   a.ID,
		Method:     "one_click",
		TargetHost: host,
		ListID:     listID,
		Warning:    "Only the address that received this message is affected; forwarded mail and aliases may not represent your subscription.",
		ExpiresAt:  &exp,
	}, nil
}

func (s *Service) prepareHTTPS(lm *loadedMessage, uriIndex int) (*PrepareResult, error) {
	lu := lm.parsed.RawHeaderValues("List-Unsubscribe")
	lup := lm.parsed.RawHeaderValues("List-Unsubscribe-Post")
	if len(lu) == 0 {
		return nil, unsupported("no_unsubscribe_header", "no List-Unsubscribe header")
	}
	if len(lu) > 1 || len(lup) > 1 {
		return nil, unsupported("conflicting_headers", "conflicting list headers")
	}
	entries, err := parseListUnsubscribe(lu[0])
	if err != nil {
		return nil, unsupported("malformed_headers", "List-Unsubscribe header is malformed")
	}
	if uriIndex < 0 || uriIndex >= len(entries) {
		return nil, invalid("invalid_uri_index", "uriIndex is out of range")
	}
	if uriScheme(entries[uriIndex]) != "https" {
		return nil, invalid("invalid_uri_index", "selected URI is not an HTTPS unsubscribe link")
	}
	host, clean, ok := validateManualHTTPS(entries[uriIndex])
	if !ok {
		return nil, unsupported("url_ineligible", "unsubscribe URL is not a valid HTTPS URL")
	}
	return &PrepareResult{
		Kind:    "open",
		Method:  "https",
		URL:     clean,
		Host:    host,
		Warning: "Open the unsubscribe page in your browser; this app does not fetch or submit it.",
	}, nil
}

func (s *Service) prepareMailto(ctx context.Context, lm *loadedMessage, uriIndex int) (*PrepareResult, error) {
	lu := lm.parsed.RawHeaderValues("List-Unsubscribe")
	lup := lm.parsed.RawHeaderValues("List-Unsubscribe-Post")
	if len(lu) == 0 {
		return nil, unsupported("no_unsubscribe_header", "no List-Unsubscribe header")
	}
	if len(lu) > 1 || len(lup) > 1 {
		return nil, unsupported("conflicting_headers", "conflicting list headers")
	}
	entries, err := parseListUnsubscribe(lu[0])
	if err != nil {
		return nil, unsupported("malformed_headers", "List-Unsubscribe header is malformed")
	}
	if uriIndex < 0 || uriIndex >= len(entries) {
		return nil, invalid("invalid_uri_index", "uriIndex is out of range")
	}
	if uriScheme(entries[uriIndex]) != "mailto" {
		return nil, invalid("invalid_uri_index", "selected URI is not a mailto command")
	}
	cmd, merr := parseMailtoCommand(entries[uriIndex])
	if merr != nil {
		return nil, invalid("invalid_mailto", "mailto command is not acceptable")
	}
	if s.cfg.DraftCreator == nil {
		return nil, unavailable("draft creator unavailable")
	}
	draftID, derr := s.cfg.DraftCreator.CreateUnsubscribeDraft(ctx, lm.mailboxID, cmd.Recipient, cmd.Subject, cmd.Body)
	if derr != nil {
		if errors.Is(derr, domain.ErrInvalid) {
			return nil, invalid("invalid_draft", "unsubscribe draft was rejected")
		}
		return nil, unavailable("unsubscribe draft creation failed")
	}
	if draftID == "" {
		return nil, unavailable("unsubscribe draft creation failed")
	}
	return &PrepareResult{
		Kind:      "draft",
		Method:    "mailto",
		DraftID:   draftID,
		Recipient: cmd.Recipient,
		Host:      domain.DomainOfEmail(cmd.Recipient),
	}, nil
}

// consumedAction makes repeated ConfirmUnsubscribe calls with the same
// actionId idempotent while still guaranteeing the action dispatches at most
// once. The in-flight caller's result is shared with concurrent repeats.
type consumedAction struct {
	sessionID string
	expiresAt time.Time
	done      chan struct{}
	result    *ConfirmResult
	err       error
}

func (s *Service) cleanupExpiredActionsLocked(now time.Time) {
	for id, a := range s.actions {
		if now.After(a.ExpiresAt) {
			delete(s.actions, id)
		}
	}
	for id, c := range s.consumed {
		select {
		case <-c.done:
			if now.After(c.expiresAt) {
				delete(s.consumed, id)
			}
		default:
		}
	}
}

// ConfirmUnsubscribe consumes a prepared one-click action, revalidates every
// binding against fresh original bytes and current settings, records a pending
// attempt before dispatch, coalesces concurrent/double confirmations for the
// same message and target, and dispatches one RFC 8058 POST. A 2xx response is
// recorded as "accepted" (request accepted, not unsubscribed); non-2xx is
// "rejected"; transport failures/timeouts are "unknown" and never retried.
func (s *Service) ConfirmUnsubscribe(ctx context.Context, sessionID, actionID string) (*ConfirmResult, error) {
	if sessionID == "" || actionID == "" {
		return nil, invalid("action_required", "session and action are required")
	}
	now := s.now()
	s.mu.Lock()
	if ca, ok := s.consumed[actionID]; ok {
		if ca.sessionID != sessionID {
			s.mu.Unlock()
			return nil, &ReasonError{Sentinel: domain.ErrForbidden, Reason: "session_mismatch"}
		}
		done := ca.done
		select {
		case <-done:
			// A completed action is single-use: a later call cannot reuse it.
			s.mu.Unlock()
			return nil, invalid("action_used", "confirmation action was already used")
		default:
		}
		s.mu.Unlock()
		// A concurrent call (double click) waits for the in-flight result and
		// returns the same recorded attempt instead of dispatching again.
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if ca.result != nil {
			res := *ca.result
			res.Coalesced = true
			return &res, nil
		}
		if ca.err != nil {
			return nil, ca.err
		}
		return nil, invalid("action_used", "confirmation action was already used")
	}
	a, ok := s.actions[actionID]
	if !ok {
		s.mu.Unlock()
		return nil, invalid("unknown_action", "confirmation action not found")
	}
	if a.SessionID != sessionID {
		s.mu.Unlock()
		return nil, &ReasonError{Sentinel: domain.ErrForbidden, Reason: "session_mismatch"}
	}
	if now.After(a.ExpiresAt) {
		delete(s.actions, actionID)
		s.mu.Unlock()
		return nil, invalid("action_expired", "confirmation action expired")
	}
	s.cleanupExpiredActionsLocked(now)
	delete(s.actions, actionID)
	ca := &consumedAction{sessionID: a.SessionID, expiresAt: a.ExpiresAt, done: make(chan struct{})}
	s.consumed[actionID] = ca
	s.mu.Unlock()

	res, err := s.doConfirm(ctx, a)
	s.mu.Lock()
	ca.result = res
	ca.err = err
	close(ca.done)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (s *Service) rejectedSeq(key string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rejectedUntilSeq[key]
}

func (s *Service) markRejected(key string) {
	s.mu.Lock()
	if s.actionSeq > s.rejectedUntilSeq[key] {
		s.rejectedUntilSeq[key] = s.actionSeq
	}
	s.mu.Unlock()
}

func (s *Service) acquireGate(ctx context.Context, key string) (func(), error) {
	s.mu.Lock()
	ch := s.keyGates[key]
	if ch == nil {
		ch = make(chan struct{}, 1)
		s.keyGates[key] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) doConfirm(ctx context.Context, a *confirmAction) (*ConfirmResult, error) {
	if s.cfg.Settings == nil || s.cfg.Store == nil || s.cfg.Store.Unsubscribes() == nil {
		return nil, unavailable("reader dependencies unavailable")
	}
	if s.cfg.OneClickPoster == nil {
		return nil, unavailable("one-click dispatcher unavailable")
	}
	lm, err := s.loadOriginalFresh(ctx, a.MessageID)
	if err != nil {
		return nil, err
	}
	if sha256Hex(lm.raw) != a.RawHash {
		return nil, &ReasonError{Sentinel: domain.ErrConflict, Reason: "message_changed", Message: "message bytes changed since confirmation was prepared"}
	}
	fp, err := s.settingsFingerprint(ctx, lm.mailboxID)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	if fp != a.SettingsFingerprint {
		return nil, unsupported("settings_changed", "reader settings changed since confirmation was prepared")
	}
	showUnsub, err := s.cfg.Settings.Bool(ctx, lm.mailboxID, settings.KeyShowUnsubscribe)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	oneClick, err := s.cfg.Settings.Bool(ctx, lm.mailboxID, settings.KeyOneClickEnabled)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	if !showUnsub {
		return nil, unsupported("unsubscribe_hidden", "unsubscribe shortcut is hidden")
	}
	if !oneClick {
		return nil, unsupported("one_click_setting_disabled", "one-click unsubscribe is disabled in settings")
	}
	verifiedURL, host, _, verr := s.verifyOneClickEligibility(ctx, lm)
	if verr != nil {
		return nil, verr
	}
	if verifiedURL != a.VerifiedURL || host != a.TargetHost {
		return nil, &ReasonError{Sentinel: domain.ErrConflict, Reason: "action_mismatch", Message: "unsubscribe destination changed"}
	}

	key := a.MailboxID + "\x00" + a.MessageID + "\x00" + a.Method + "\x00" + a.TargetHost
	release, err := s.acquireGate(ctx, key)
	if err != nil {
		return nil, unavailable("confirmation interrupted")
	}
	defer release()

	repo := s.cfg.Store.Unsubscribes()
	latest, lerr := repo.LatestUnsubscribeAttempt(ctx, a.MailboxID, a.MessageID, a.Method, a.TargetHost)
	if lerr != nil && !errors.Is(lerr, domain.ErrNotFound) {
		return nil, unavailable("attempt lookup failed")
	}
	if lerr == nil && latest != nil {
		switch latest.Status {
		case "pending", "accepted", "unknown":
			cp := redactedAttempt(*latest)
			return &ConfirmResult{Attempt: cp, Coalesced: true}, nil
		case "rejected":
			limit := s.rejectedSeq(key)
			if limit > 0 && a.Seq <= limit {
				cp := redactedAttempt(*latest)
				return &ConfirmResult{Attempt: cp, Coalesced: true}, nil
			}
		}
	}

	now := s.now()
	attempt := &domain.UnsubscribeAttempt{
		ID:         domain.NewID("unsub"),
		MailboxID:  a.MailboxID,
		MessageID:  a.MessageID,
		Method:     a.Method,
		TargetHost: a.TargetHost,
		Status:     "pending",
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if cerr := repo.CreateUnsubscribeAttempt(ctx, attempt); cerr != nil {
		return nil, unavailable("attempt record failed")
	}

	dctx := ctx
	cancel := func() {}
	if s.dispatchTimeout > 0 {
		dctx, cancel = context.WithTimeout(ctx, s.dispatchTimeout)
	}
	status, _, perr := s.cfg.OneClickPoster.Post(dctx, a.VerifiedURL)
	timedOut := errors.Is(dctx.Err(), context.DeadlineExceeded)
	cancel()

	outcome := "unknown"
	httpStatus := 0
	detail := ""
	switch {
	case perr != nil:
		outcome = "unknown"
		if timedOut || errors.Is(perr, context.DeadlineExceeded) {
			detail = "timeout"
		} else {
			detail = "transport_error"
		}
	case status >= 200 && status <= 299:
		outcome = "accepted"
		httpStatus = status
	case status <= 0:
		outcome = "unknown"
		detail = "no_status"
	default:
		outcome = "rejected"
		httpStatus = status
		detail = "http_" + strconv.Itoa(status)
	}
	attempt.Status = outcome
	attempt.HTTPStatus = httpStatus
	attempt.Detail = detail
	attempt.UpdatedAt = s.now()

	uctx, ucancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	uerr := repo.UpdateUnsubscribeAttempt(uctx, attempt)
	ucancel()
	if uerr != nil {
		return nil, unavailable("attempt update failed")
	}
	if outcome == "rejected" {
		s.markRejected(key)
	}
	cp := redactedAttempt(*attempt)
	return &ConfirmResult{Attempt: cp, Coalesced: false}, nil
}

// urlPathUnescape decodes RFC 3986 percent escapes without converting '+'.
func urlPathUnescape(s string) (string, error) {
	if !strings.Contains(s, "%") {
		return s, nil
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) {
			return "", errors.New("truncated escape")
		}
		hi := hexVal(s[i+1])
		lo := hexVal(s[i+2])
		if hi < 0 || lo < 0 {
			return "", errors.New("invalid escape")
		}
		b.WriteByte(byte(hi<<4 | lo))
		i += 2
	}
	return b.String(), nil
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	default:
		return -1
	}
}
