package reader

import (
	"context"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"mail/internal/domain"
	"mail/internal/mimeparse"
)

type remoteGrant struct {
	typ   string // "origin", "sender", "sender_domain"
	value string // normalized origin, email or domain
}

// Published maps are immutable. A nil image set grants the entire target.
type remoteGrants map[remoteGrant]map[int]bool

func (grants remoteGrants) allows(typ, value string, id int) bool {
	images, ok := grants[remoteGrant{typ, value}]
	return ok && (images == nil || images[id])
}

// RemoteGrantFailure describes one origin that a batch grant did not apply.
type RemoteGrantFailure struct {
	Origin string `json:"origin"`
	Reason string `json:"reason"`
}

func grantKey(sessionID, messageID string) string {
	return sessionID + "\x00" + messageID
}

func mergeGrantImages(a, b map[int]bool) map[int]bool {
	if a == nil || b == nil {
		return nil
	}
	out := make(map[int]bool, len(a)+len(b))
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

func (s *Service) snapshotGrants(sessionID, messageID string) remoteGrants {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.grants[grantKey(sessionID, messageID)]
}

func (s *Service) addGrants(sessionID, messageID string, additions remoteGrants) {
	key := grantKey(sessionID, messageID)
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.grants[key]
	next := make(remoteGrants, len(current)+len(additions))
	for target, images := range current {
		next[target] = images
	}
	for target, images := range additions {
		if old, ok := current[target]; ok {
			images = mergeGrantImages(old, images)
		}
		next[target] = images
	}
	s.grants[key] = next
}

func normalizedSenderEmail(p *mimeparse.Parsed) string {
	if p == nil || p.From == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(p.From.Email))
}

// exceptionReader is the bulk read settings.Service exposes for persisted
// privacy exceptions. Alternate Settings implementations fall back to
// per-key ResolveException lookups.
type exceptionReader interface {
	Exceptions(ctx context.Context, mailboxID string) (domain.PrivacyExceptions, error)
}

// exceptionSnapshot holds one request's privacy exception decisions. It is
// built from one read of the global and mailbox privacy exceptions and serves
// every key from an in-memory map, so a request never re-reads the same rule
// per image, origin or validation step.
type exceptionSnapshot struct {
	settings  Settings
	mailboxID string
	decisions map[remoteGrant]string
	loaded    bool
	fallback  map[remoteGrant]string
}

func normalizeExceptionDecision(raw string) string {
	d := strings.ToLower(strings.TrimSpace(raw))
	if d != "allow" && d != "block" {
		return ""
	}
	return d
}

// normalizeExceptionLookup mirrors the settings rules for accepting a query
// key before consulting the snapshot map.
func normalizeExceptionLookup(typ, value string) (remoteGrant, bool) {
	typ = strings.ToLower(strings.TrimSpace(typ))
	switch typ {
	case "sender":
		if value == "" || value != strings.TrimSpace(value) || strings.Count(value, "@") != 1 ||
			strings.ContainsAny(value, "<>,;\"()[]\\") ||
			strings.IndexFunc(value, unicode.IsSpace) >= 0 {
			return remoteGrant{}, false
		}
		norm, err := domain.NormalizeEmail(value)
		if err != nil || strings.Count(norm, "@") != 1 || strings.ContainsAny(norm, "<> \t\r\n") {
			return remoteGrant{}, false
		}
		return remoteGrant{typ: typ, value: norm}, true
	case "sender_domain":
		if value == "" || value != strings.TrimSpace(value) || strings.ContainsAny(value, "/@:\\") {
			return remoteGrant{}, false
		}
		norm, err := domain.NormalizeDomain(value)
		if err != nil || domain.IsPublicSuffix(norm) {
			return remoteGrant{}, false
		}
		return remoteGrant{typ: typ, value: norm}, true
	case "resource_origin":
		norm, ok := normalizeOriginTarget(value)
		if !ok {
			return remoteGrant{}, false
		}
		return remoteGrant{typ: typ, value: norm}, true
	default:
		return remoteGrant{}, false
	}
}

func exceptionSnapshotDecisions(doc domain.PrivacyExceptions, mailboxID string) map[remoteGrant]string {
	out := make(map[remoteGrant]string, len(doc.Global)+len(doc.ByMailbox[mailboxID]))
	// Mailbox-scoped rules replace a global decision for the same key; within
	// a mailbox list later entries win, matching ResolveException.
	if mailboxID != "" {
		for _, ex := range doc.ByMailbox[mailboxID] {
			out[remoteGrant{typ: ex.Type, value: ex.Value}] = normalizeExceptionDecision(ex.Decision)
		}
	}
	// The global fallback only applies when no mailbox rule matched, and the
	// first matching global rule wins.
	for _, ex := range doc.Global {
		key := remoteGrant{typ: ex.Type, value: ex.Value}
		if _, exists := out[key]; exists {
			continue
		}
		out[key] = normalizeExceptionDecision(ex.Decision)
	}
	return out
}

func (s *Service) newExceptionSnapshot(ctx context.Context, mailboxID string) *exceptionSnapshot {
	snap := &exceptionSnapshot{mailboxID: mailboxID}
	if s == nil || s.cfg.Settings == nil {
		return snap
	}
	snap.settings = s.cfg.Settings
	if bulk, ok := s.cfg.Settings.(exceptionReader); ok {
		if doc, err := bulk.Exceptions(ctx, mailboxID); err == nil {
			snap.decisions = exceptionSnapshotDecisions(doc, mailboxID)
			snap.loaded = true
		}
	}
	return snap
}

func (e *exceptionSnapshot) resolve(ctx context.Context, typ, value string) string {
	if e == nil || value == "" {
		return ""
	}
	key, ok := normalizeExceptionLookup(typ, value)
	if !ok {
		return ""
	}
	if e.loaded {
		return e.decisions[key]
	}
	if e.settings == nil {
		return ""
	}
	if d, ok := e.fallback[key]; ok {
		return d
	}
	raw, _, found := e.settings.ResolveException(ctx, e.mailboxID, key.typ, key.value)
	d := ""
	if found {
		d = normalizeExceptionDecision(raw)
	}
	if e.fallback == nil {
		e.fallback = map[remoteGrant]string{}
	}
	e.fallback[key] = d
	return d
}

// senderExceptionDecision resolves the exact sender first, then the sender's
// domain. Display names and Reply-To are never consulted.
func (s *Service) senderExceptionDecision(ctx context.Context, lm *loadedMessage, ex *exceptionSnapshot) string {
	email := normalizedSenderEmail(lm.parsed)
	if email == "" {
		return ""
	}
	if ex == nil {
		ex = s.newExceptionSnapshot(ctx, lm.mailboxID)
	}
	if d := ex.resolve(ctx, "sender", email); d != "" {
		return d
	}
	if dom := domain.DomainOfEmail(email); dom != "" {
		if d := ex.resolve(ctx, "sender_domain", dom); d != "" {
			return d
		}
	}
	return ""
}

// evaluateRemote applies the remote-content policy to the extracted images.
// It returns the viewer.remote DTO and the disabled reason (junk/phishing).
//
// Precedence: display nothing is eligible in Junk/phishing; an explicit block
// on either the resource origin or the sender (sender before sender domain)
// always wins, even with a one-time grant; otherwise a one-time grant, an
// origin allow, the effective default allow, or a sender allow with aligned
// DKIM evidence permits the image. Auth evidence is computed lazily only when
// a sender allow actually needs it.
func (s *Service) evaluateRemote(ctx context.Context, lm *loadedMessage, images []rawRemoteImage, sessionID, defaultPolicy string) (RemoteView, string) {
	return s.evaluateRemoteWith(ctx, lm, images, sessionID, defaultPolicy, s.newExceptionSnapshot(ctx, lm.mailboxID))
}

func (s *Service) evaluateRemoteWith(ctx context.Context, lm *loadedMessage, images []rawRemoteImage, sessionID, defaultPolicy string, ex *exceptionSnapshot) (RemoteView, string) {
	rv, disabled := s.evaluateRemotePolicy(ctx, lm, images, sessionID, defaultPolicy, ex)
	for i, img := range rv.Images {
		rv.Images[i].Cached = !img.Blocked && s.hasCachedImage(lm, img.ID)
	}
	return rv, disabled
}

func (s *Service) evaluateRemotePolicy(ctx context.Context, lm *loadedMessage, images []rawRemoteImage, sessionID, defaultPolicy string, ex *exceptionSnapshot) (RemoteView, string) {
	if ex == nil {
		ex = s.newExceptionSnapshot(ctx, lm.mailboxID)
	}
	rv := RemoteView{
		DefaultPolicy: defaultPolicy,
		Sites:         []RemoteSite{},
		Images:        []RemoteImage{},
	}
	disabled := ""
	if lm.phishing {
		disabled = "phishing"
	} else if lm.junk {
		disabled = "junk"
	}

	senderEmail := normalizedSenderEmail(lm.parsed)
	senderDomain := domain.DomainOfEmail(senderEmail)
	senderDecision := s.senderExceptionDecision(ctx, lm, ex)
	grants := s.snapshotGrants(sessionID, lm.messageID)

	originDecisions := map[string]string{}
	originDecision := func(origin string) string {
		if origin == "" {
			return ""
		}
		if d, ok := originDecisions[origin]; ok {
			return d
		}
		d := ex.resolve(ctx, "resource_origin", origin)
		originDecisions[origin] = d
		return d
	}

	authComputed, authOK := false, false
	getAuth := func() bool {
		if !authComputed {
			authComputed = true
			authOK = s.senderAuthEvidence(ctx, lm)
		}
		return authOK
	}

	type siteAgg struct {
		origin   string
		host     string
		count    int
		eligible bool
		allowed  int
		blocked  int
		reasons  []string
		granted  bool
	}
	var order []string
	aggs := map[string]*siteAgg{}
	addReason := func(list []string, r string) []string {
		for _, x := range list {
			if x == r {
				return list
			}
		}
		return append(list, r)
	}

	for _, img := range images {
		od := originDecision(img.Origin)
		var reasons []string
		allowed := false

		// Hard disqualifiers first; a one-time grant never overrides these.
		hardBlocked := false
		if disabled != "" {
			reasons = append(reasons, disabled)
			hardBlocked = true
		}
		if img.Quoted {
			reasons = append(reasons, "quoted")
			hardBlocked = true
		}
		if img.UserInfo {
			reasons = append(reasons, "userinfo")
			hardBlocked = true
		}
		if !img.HTTPS {
			reasons = append(reasons, "not_https")
			hardBlocked = true
		}
		if od == "block" {
			reasons = append(reasons, "origin_block")
			hardBlocked = true
		}
		if senderDecision == "block" {
			reasons = append(reasons, "sender_block")
			hardBlocked = true
		}

		granted := false
		if !hardBlocked {
			granted = grants.allows("origin", img.Origin, img.ID) ||
				grants.allows("sender", senderEmail, img.ID) || grants.allows("sender_domain", senderDomain, img.ID)
			switch {
			case granted:
				allowed = true
				reasons = addReason(reasons, "one_time_grant")
			case od == "allow":
				allowed = true
				reasons = addReason(reasons, "origin_allow")
			case defaultPolicy == "allow":
				allowed = true
				reasons = addReason(reasons, "default_allow")
			case senderDecision == "allow":
				if getAuth() {
					allowed = true
					reasons = addReason(reasons, "sender_allow")
				} else {
					reasons = append(reasons, "sender_allow_unverified")
				}
			default:
				reasons = append(reasons, "default_block")
			}
		}

		url := ""
		if allowed {
			url = img.URL
		}
		rv.Images = append(rv.Images, RemoteImage{
			ID:      img.ID,
			Origin:  img.Origin,
			URL:     url,
			Blocked: !allowed,
			Reason:  strings.Join(reasons, ","),
			Alt:     img.Alt,
		})
		if !allowed {
			rv.Blocked = true
		}

		agg := aggs[img.Origin]
		if agg == nil {
			agg = &siteAgg{origin: img.Origin, host: img.Host}
			aggs[img.Origin] = agg
			order = append(order, img.Origin)
		}
		agg.count++
		if allowed {
			agg.allowed++
		} else {
			agg.blocked++
		}
		structural := disabled == "" && img.HTTPS && !img.UserInfo && !img.Quoted && img.Host != "" && od != "block" && senderDecision != "block"
		if structural {
			agg.eligible = true
			if granted {
				agg.granted = true
			}
		}
		for _, r := range reasons {
			agg.reasons = addReason(agg.reasons, r)
		}
	}

	for _, origin := range order {
		agg := aggs[origin]
		decision := "allow"
		if agg.blocked > 0 {
			decision = "block"
		}
		reasons := agg.reasons
		if reasons == nil {
			reasons = []string{}
		}
		rv.Sites = append(rv.Sites, RemoteSite{
			Origin:         agg.origin,
			Host:           agg.host,
			Count:          agg.count,
			Eligible:       agg.eligible,
			Decision:       decision,
			Reasons:        reasons,
			OneTimeGranted: agg.granted,
		})
	}
	return rv, disabled
}

func normalizeOriginTarget(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || s != raw {
		return "", false
	}
	if strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", false
	}
	if !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" || u.User != nil {
		return "", false
	}
	if u.Path != "" && u.Path != "/" {
		return "", false
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return "", false
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	host := u.Hostname()
	if host == "" {
		return "", false
	}
	port := u.Port()
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", false
		}
		if p == 443 {
			port = ""
		} else {
			port = strconv.Itoa(p)
		}
	}
	var formatted string
	if strings.Contains(host, ":") {
		ip, err := netip.ParseAddr(host)
		if err != nil || ip.Zone() != "" {
			return "", false
		}
		formatted = "[" + strings.ToLower(ip.String()) + "]"
	} else {
		norm, err := domain.NormalizeDomain(host)
		if err != nil {
			return "", false
		}
		formatted = norm
	}
	if port == "" {
		return "https://" + formatted, true
	}
	return "https://" + formatted + ":" + port, true
}

// GrantRemote records a one-time in-memory remote-content grant for the active
// session and message and returns the refreshed Detail. It never grants on
// passive display, never applies in Junk/phishing, never overrides an explicit
// block, and requires aligned DKIM evidence for sender/sender_domain targets.
func (s *Service) GrantRemote(ctx context.Context, sessionID, messageID string, target RemoteGrantTarget, imageIDs []int) (*Detail, error) {
	if sessionID == "" {
		return nil, invalid("session_required", "session is required")
	}
	if s.cfg.Settings == nil {
		return nil, unavailable("settings unavailable")
	}
	lm, err := s.loadMessage(ctx, messageID)
	if err != nil {
		return nil, err
	}
	if lm.phishing {
		return nil, unsupported("phishing", "remote content cannot be granted for phishing messages")
	}
	if lm.junk {
		return nil, unsupported("junk", "remote content cannot be granted for junk messages")
	}
	typ := strings.ToLower(strings.TrimSpace(target.Type))
	value := target.resolvedValue()
	if value == "" {
		return nil, invalid("target_required", "grant target is required")
	}
	san := lm.san
	if san == nil {
		san = sanitizeHTML(lm.parsed, lm.raw, s.inlineLimits)
		lm.san = san
	}
	ex := s.newExceptionSnapshot(ctx, lm.mailboxID)

	var norm string
	switch typ {
	case "origin":
		n, ok := normalizeOriginTarget(value)
		if !ok {
			return nil, invalid("invalid_target", "invalid origin target")
		}
		relevant := false
		for _, img := range san.Images {
			if img.Origin == n && !img.Quoted && !img.UserInfo {
				relevant = true
				break
			}
		}
		if !relevant {
			return nil, invalid("target_not_relevant", "origin is not used by this message")
		}
		if ex.resolve(ctx, "resource_origin", n) == "block" ||
			s.senderExceptionDecision(ctx, lm, ex) == "block" {
			return nil, unsupported("blocked_by_exception", "a block exception applies to this site")
		}
		norm = n
	case "sender":
		ne, ok := normalizeBareEmail(value)
		if !ok {
			return nil, invalid("invalid_target", "invalid sender target")
		}
		if normalizedSenderEmail(lm.parsed) == "" || ne != normalizedSenderEmail(lm.parsed) {
			return nil, invalid("target_not_relevant", "sender does not match this message")
		}
		if s.senderExceptionDecision(ctx, lm, ex) == "block" {
			return nil, unsupported("blocked_by_exception", "a block exception applies to this sender")
		}
		if !s.senderAuthEvidence(ctx, lm) {
			return nil, unsupported("auth_evidence_missing", "aligned DKIM evidence is required")
		}
		norm = ne
	case "sender_domain":
		if strings.ContainsAny(value, "/@:\\") || strings.TrimSpace(value) != value || value == "" {
			return nil, invalid("invalid_target", "invalid sender domain target")
		}
		nd, derr := domain.NormalizeDomain(value)
		if derr != nil || domain.IsPublicSuffix(nd) {
			return nil, invalid("invalid_target", "invalid sender domain target")
		}
		sd := domain.DomainOfEmail(normalizedSenderEmail(lm.parsed))
		if sd == "" || nd != sd {
			return nil, invalid("target_not_relevant", "sender domain does not match this message")
		}
		if s.senderExceptionDecision(ctx, lm, ex) == "block" {
			return nil, unsupported("blocked_by_exception", "a block exception applies to this sender domain")
		}
		if !s.senderAuthEvidence(ctx, lm) {
			return nil, unsupported("auth_evidence_missing", "aligned DKIM evidence is required")
		}
		norm = nd
	default:
		return nil, invalid("invalid_target_type", "unsupported grant target type")
	}

	var idSet map[int]bool
	if len(imageIDs) > 0 {
		idSet = make(map[int]bool, len(imageIDs))
		valid := make(map[int]bool, len(san.Images))
		for _, img := range san.Images {
			valid[img.ID] = true
		}
		for _, id := range imageIDs {
			if !valid[id] {
				return nil, invalid("invalid_image_id", "unknown remote image id")
			}
			idSet[id] = true
		}
	}

	s.addGrants(sessionID, messageID, remoteGrants{{typ, norm}: idSet})

	return s.buildDetailWith(ctx, sessionID, lm, "", ex)
}

// GrantRemoteOrigins records one-time grants for every unique origin in
// origins in a single pass and builds the refreshed Detail once. Malformed
// origins, missing session/message prerequisites and Junk/phishing messages
// reject the whole request before any grant is recorded. An origin that is
// not used by an unquoted image or is explicitly blocked is reported in the
// returned failures and never granted, while the remaining origins still
// apply. When no origin can be granted, the first failure is returned as an
// error and no grant is recorded.
func (s *Service) GrantRemoteOrigins(ctx context.Context, sessionID, messageID string, origins []string) (*Detail, []RemoteGrantFailure, error) {
	if sessionID == "" {
		return nil, nil, invalid("session_required", "session is required")
	}
	if s.cfg.Settings == nil {
		return nil, nil, unavailable("settings unavailable")
	}
	if len(origins) == 0 {
		return nil, nil, invalid("origins_required", "at least one origin is required")
	}
	maxOrigins := s.inlineLimits.MaxRemoteImages
	if maxOrigins <= 0 {
		maxOrigins = 1024
	}
	if len(origins) > maxOrigins {
		return nil, nil, invalid("too_many_origins", "too many origins")
	}
	lm, err := s.loadMessage(ctx, messageID)
	if err != nil {
		return nil, nil, err
	}
	if lm.phishing {
		return nil, nil, unsupported("phishing", "remote content cannot be granted for phishing messages")
	}
	if lm.junk {
		return nil, nil, unsupported("junk", "remote content cannot be granted for junk messages")
	}

	// Normalize and dedupe first so malformed input never records partial
	// grants and duplicate origins are not scanned or resolved twice.
	normalized := make([]string, 0, len(origins))
	seen := make(map[string]bool, len(origins))
	for _, raw := range origins {
		n, ok := normalizeOriginTarget(raw)
		if !ok {
			return nil, nil, invalid("invalid_target", "invalid origin target")
		}
		if seen[n] {
			continue
		}
		seen[n] = true
		normalized = append(normalized, n)
	}

	san := lm.san
	if san == nil {
		san = sanitizeHTML(lm.parsed, lm.raw, s.inlineLimits)
		lm.san = san
	}
	ex := s.newExceptionSnapshot(ctx, lm.mailboxID)
	// One pass over the sanitized images answers relevance for every origin.
	relevant := make(map[string]bool)
	for _, img := range san.Images {
		if img.Quoted || img.UserInfo || img.Origin == "" {
			continue
		}
		relevant[img.Origin] = true
	}

	accepted := make(remoteGrants, len(normalized))
	failed := make([]RemoteGrantFailure, 0)
	var firstErr error
	senderChecked, senderBlocked := false, false
	for _, n := range normalized {
		if !relevant[n] {
			failed = append(failed, RemoteGrantFailure{Origin: n, Reason: "target_not_relevant"})
			if firstErr == nil {
				firstErr = invalid("target_not_relevant", "origin is not used by this message")
			}
			continue
		}
		if !senderChecked {
			senderChecked = true
			senderBlocked = s.senderExceptionDecision(ctx, lm, ex) == "block"
		}
		if ex.resolve(ctx, "resource_origin", n) == "block" || senderBlocked {
			failed = append(failed, RemoteGrantFailure{Origin: n, Reason: "blocked_by_exception"})
			if firstErr == nil {
				firstErr = unsupported("blocked_by_exception", "a block exception applies to this site")
			}
			continue
		}
		accepted[remoteGrant{"origin", n}] = nil
	}
	if len(accepted) == 0 {
		return nil, failed, firstErr
	}

	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	s.addGrants(sessionID, messageID, accepted)

	detail, err := s.buildDetailWith(ctx, sessionID, lm, "", ex)
	if err != nil {
		return nil, nil, err
	}
	return detail, failed, nil
}

func normalizeBareEmail(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" || v != raw {
		return "", false
	}
	if strings.ContainsAny(v, "<>,;\"()[]\\") || strings.IndexFunc(v, unicode.IsSpace) >= 0 {
		return "", false
	}
	if strings.Count(v, "@") != 1 {
		return "", false
	}
	norm, err := domain.NormalizeEmail(v)
	if err != nil {
		return "", false
	}
	return norm, true
}

// RevokeRemote removes all one-time remote grants for this session and
// message. It is called when the reader leaves the message.
func (s *Service) RevokeRemote(ctx context.Context, sessionID, messageID string) error {
	if _, _, err := domain.ParseMessageID(messageID); err != nil {
		return domain.Errorf(domain.ErrInvalid, "invalid message id")
	}
	s.mu.Lock()
	delete(s.grants, grantKey(sessionID, messageID))
	s.mu.Unlock()
	return nil
}

// ClearSession drops every in-memory one-time grant and prepared unsubscribe
// action bound to sessionID. Logout and session revocation call it.
func (s *Service) ClearSession(sessionID string) {
	prefix := sessionID + "\x00"
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.grants {
		if strings.HasPrefix(k, prefix) {
			delete(s.grants, k)
		}
	}
	for id, a := range s.actions {
		if a.SessionID == sessionID {
			delete(s.actions, id)
		}
	}
	for id, c := range s.consumed {
		if c.sessionID == sessionID {
			select {
			case <-c.done:
				delete(s.consumed, id)
			default:
			}
		}
	}
}
