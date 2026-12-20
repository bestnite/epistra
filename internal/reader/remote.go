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
	typ    string       // "origin", "sender", "sender_domain"
	value  string       // normalized origin, email or domain
	images map[int]bool // nil means every image in the message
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

func (s *Service) snapshotGrants(sessionID, messageID string) []remoteGrant {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.grants[grantKey(sessionID, messageID)]
	if len(list) == 0 {
		return nil
	}
	out := make([]remoteGrant, len(list))
	for i, g := range list {
		out[i] = remoteGrant{typ: g.typ, value: g.value, images: g.images}
	}
	return out
}

func grantMatchesImage(g remoteGrant, img rawRemoteImage, senderEmail, senderDomain string) bool {
	switch g.typ {
	case "origin":
		if g.value != img.Origin {
			return false
		}
	case "sender":
		if senderEmail == "" || g.value != senderEmail {
			return false
		}
	case "sender_domain":
		if senderDomain == "" || g.value != senderDomain {
			return false
		}
	default:
		return false
	}
	if g.images != nil && !g.images[img.ID] {
		return false
	}
	return true
}

func normalizedSenderEmail(p *mimeparse.Parsed) string {
	if p == nil || p.From == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(p.From.Email))
}

func (s *Service) resolveExceptionDecision(ctx context.Context, mailboxID, typ, value string) string {
	if s.cfg.Settings == nil || value == "" {
		return ""
	}
	d, _, ok := s.cfg.Settings.ResolveException(ctx, mailboxID, typ, value)
	if !ok {
		return ""
	}
	d = strings.ToLower(strings.TrimSpace(d))
	if d != "allow" && d != "block" {
		return ""
	}
	return d
}

// senderExceptionDecision resolves the exact sender first, then the sender's
// domain. Display names and Reply-To are never consulted.
func (s *Service) senderExceptionDecision(ctx context.Context, lm *loadedMessage) string {
	email := normalizedSenderEmail(lm.parsed)
	if email == "" {
		return ""
	}
	if d := s.resolveExceptionDecision(ctx, lm.mailboxID, "sender", email); d != "" {
		return d
	}
	if dom := domain.DomainOfEmail(email); dom != "" {
		if d := s.resolveExceptionDecision(ctx, lm.mailboxID, "sender_domain", dom); d != "" {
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
	senderDecision := s.senderExceptionDecision(ctx, lm)
	grants := s.snapshotGrants(sessionID, lm.messageID)

	originDecisions := map[string]string{}
	originDecision := func(origin string) string {
		if origin == "" {
			return ""
		}
		if d, ok := originDecisions[origin]; ok {
			return d
		}
		d := s.resolveExceptionDecision(ctx, lm.mailboxID, "resource_origin", origin)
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
			for _, g := range grants {
				if grantMatchesImage(g, img, senderEmail, senderDomain) {
					granted = true
					break
				}
			}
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
			Cached:  allowed && s.hasCachedImage(lm, img.ID),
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
	san := sanitizeHTML(lm.parsed, lm.raw, s.inlineLimits)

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
		if s.resolveExceptionDecision(ctx, lm.mailboxID, "resource_origin", n) == "block" ||
			s.senderExceptionDecision(ctx, lm) == "block" {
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
		if s.senderExceptionDecision(ctx, lm) == "block" {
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
		if s.senderExceptionDecision(ctx, lm) == "block" {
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

	key := grantKey(sessionID, messageID)
	s.mu.Lock()
	list := s.grants[key]
	merged := false
	for i := range list {
		if list[i].typ == typ && list[i].value == norm {
			list[i].images = mergeGrantImages(list[i].images, idSet)
			merged = true
			break
		}
	}
	if !merged {
		list = append(list, remoteGrant{typ: typ, value: norm, images: idSet})
	}
	s.grants[key] = list
	s.mu.Unlock()

	return s.buildDetail(ctx, sessionID, lm, "")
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
