package reader

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"mail/internal/domain"
	"mail/internal/mimeparse"
	"mail/internal/settings"
	"mail/internal/textsafe"
)

// Service implements the reader operations. All state other than persisted
// attempts, receipts and drafts is in memory (one-time grants and unsubscribe
// confirmation actions) and disappears on restart.
// New is an alias for NewService.
func New(cfg Config) *Service { return NewService(cfg) }

type Service struct {
	cfg             Config
	now             func() time.Time
	actionTTL       time.Duration
	maxRawBytes     int64
	dispatchTimeout time.Duration
	inlineLimits    sanitizeLimits

	mu               sync.Mutex
	actions          map[string]*confirmAction
	consumed         map[string]*consumedAction
	grants           map[string][]remoteGrant
	keyGates         map[string]chan struct{}
	actionSeq        uint64
	rejectedUntilSeq map[string]uint64
}

// NewService constructs a reader Service. Nil optional dependencies surface as
// domain.ErrUnavailable only when a method needs them.
func NewService(cfg Config) *Service {
	s := &Service{
		cfg:              cfg,
		now:              time.Now,
		actionTTL:        5 * time.Minute,
		maxRawBytes:      25 << 20,
		dispatchTimeout:  20 * time.Second,
		actions:          map[string]*confirmAction{},
		consumed:         map[string]*consumedAction{},
		grants:           map[string][]remoteGrant{},
		keyGates:         map[string]chan struct{}{},
		rejectedUntilSeq: map[string]uint64{},
	}
	if cfg.Now != nil {
		s.now = cfg.Now
	}
	if cfg.ActionTTL > 0 {
		s.actionTTL = cfg.ActionTTL
	}
	if cfg.MaxRawBytes > 0 {
		s.maxRawBytes = cfg.MaxRawBytes
	}
	if cfg.DispatchTimeout > 0 {
		s.dispatchTimeout = cfg.DispatchTimeout
	}
	inlineBytes := cfg.MaxInlineImageBytes
	if inlineBytes <= 0 {
		inlineBytes = 2 << 20
	}
	inlinePixels := cfg.MaxInlineImagePixels
	if inlinePixels <= 0 {
		inlinePixels = 16 << 20
	}
	s.inlineLimits = sanitizeLimits{
		MaxInlineImageBytes:  inlineBytes,
		MaxInlineImagePixels: inlinePixels,
		MaxInlineTotalBytes:  8 << 20,
		MaxRemoteImages:      1024,
		MaxLinks:             2048,
	}
	if s.cfg.DKIMVerify == nil {
		s.cfg.DKIMVerify = DefaultDKIMVerify
	}
	if s.cfg.URLValidator == nil {
		s.cfg.URLValidator = ValidatePublicHTTPSURL
	}
	return s
}

// confirmAction is a short-lived, single-use in-memory one-click unsubscribe
// confirmation bound to the session, mailbox, message version and verified
// destination. The URL never persists or appears in logs/DTOs.
type confirmAction struct {
	ID                  string
	Seq                 uint64
	SessionID           string
	MailboxID           string
	MessageID           string
	Method              string
	VerifiedURL         string
	TargetHost          string
	ListID              string
	RawHash             string
	SettingsFingerprint string
	CreatedAt           time.Time
	ExpiresAt           time.Time
}

// loadedMessage is the per-call fetched and parsed message plus derived
// metadata and provider capabilities. Nothing here is persisted.
type loadedMessage struct {
	messageID    string
	mailboxID    string
	providerID   string
	mailbox      *domain.Mailbox
	meta         domain.MessageMeta
	cached       bool
	raw          []byte
	parsed       *mimeparse.Parsed
	capabilities domain.CapabilitySet
	capsOK       bool
	junk         bool
	phishing     bool
}

func unavailable(msg string) error {
	return domain.Errorf(domain.ErrUnavailable, "%s", msg)
}

// loadMessage resolves the opaque message id, loads metadata if cached (never
// writing on miss), fetches the raw original from the provider and parses it
// offline. It never marks the message read or creates an arrival.
func (s *Service) loadMessage(ctx context.Context, messageID string) (*loadedMessage, error) {
	if s.cfg.Store == nil || s.cfg.Providers == nil {
		return nil, unavailable("reader dependencies unavailable")
	}
	mailboxID, providerID, err := domain.ParseMessageID(messageID)
	if err != nil {
		return nil, domain.Errorf(domain.ErrInvalid, "invalid message id")
	}
	if s.cfg.Store.Mailboxes() == nil || s.cfg.Store.Messages() == nil {
		return nil, unavailable("reader store unavailable")
	}
	mb, err := s.cfg.Store.Mailboxes().GetMailbox(ctx, mailboxID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) || mb == nil {
			return nil, domain.Errorf(domain.ErrNotFound, "mailbox not found")
		}
		return nil, unavailable("mailbox lookup failed")
	}

	lm := &loadedMessage{messageID: messageID, mailboxID: mailboxID, providerID: providerID, mailbox: mb}
	if metaPtr, gerr := s.cfg.Store.Messages().GetMessage(ctx, messageID); gerr != nil {
		if !errors.Is(gerr, domain.ErrNotFound) {
			return nil, unavailable("message metadata lookup failed")
		}
	} else if metaPtr != nil {
		if metaPtr.MailboxID != mailboxID {
			return nil, domain.Errorf(domain.ErrNotFound, "message not found")
		}
		lm.meta = *metaPtr
		lm.cached = true
		if lm.meta.ProviderID != "" {
			lm.providerID = lm.meta.ProviderID
		}
	}

	prov, err := s.cfg.Providers.ForMailbox(ctx, mb)
	if err != nil || prov == nil {
		return nil, unavailable("mail provider unavailable")
	}
	raw, ferr := prov.FetchRaw(ctx, lm.providerID)
	caps, cerr := prov.Capabilities(ctx)
	_ = prov.Close()
	if ferr != nil {
		if errors.Is(ferr, domain.ErrNotFound) {
			return nil, domain.Errorf(domain.ErrNotFound, "message not found")
		}
		return nil, unavailable("message fetch failed")
	}
	if int64(len(raw)) > s.maxRawBytes {
		return nil, domain.Errorf(domain.ErrTooLarge, "message exceeds size limit")
	}
	lm.capabilities = caps
	lm.capsOK = cerr == nil
	if cerr != nil {
		lm.capabilities = domain.CapabilitySet{}
		if lm.capabilities.OneClickReason == "" {
			lm.capabilities.OneClickReason = "capability_unavailable"
		}
	}
	lm.raw = raw

	var fallback time.Time
	if lm.cached {
		fallback = lm.meta.ReceivedAt
	}
	opts := mimeparse.DefaultOptions()
	opts.MaxRawBytes = s.maxRawBytes
	parsed, perr := mimeparse.ParseWithOptions(raw, fallback, opts)
	if perr != nil {
		if errors.Is(perr, domain.ErrTooLarge) {
			return nil, domain.Errorf(domain.ErrTooLarge, "message exceeds parse limits")
		}
		if errors.Is(perr, domain.ErrInvalid) {
			return nil, domain.Errorf(domain.ErrInvalid, "message cannot be parsed")
		}
		return nil, unavailable("message parse failed")
	}
	lm.parsed = parsed

	if !lm.cached {
		// Derived metadata for search-opened old results is never cached and
		// never creates an arrival. Flags are unknown and stay false.
		lm.meta = domain.MessageMeta{
			ID:         messageID,
			MailboxID:  mailboxID,
			ProviderID: lm.providerID,
			Subject:    parsed.Subject,
			ReplyTo:    parsed.ReplyTo,
			To:         parsed.To,
			Cc:         parsed.Cc,
			ListID:     parsed.ListID,
			DateHeader: parsed.Date,
			ReceivedAt: parsed.ReceivedAt,
			Size:       int64(len(raw)),
		}
		if parsed.From != nil {
			lm.meta.FromName = parsed.From.Name
			lm.meta.FromAddress = parsed.From.Email
		}
	}

	lm.phishing = lm.meta.Phishing
	lm.junk = lm.meta.Junk
	if !lm.junk && len(lm.meta.FolderIDs) > 0 && s.cfg.Store.Folders() != nil {
		if folders, ferr := s.cfg.Store.Folders().ListFolders(ctx, mailboxID); ferr == nil {
			for _, f := range folders {
				if f.Role != domain.FolderJunk || f.ProviderID == "" {
					continue
				}
				for _, id := range lm.meta.FolderIDs {
					if id == f.ProviderID || (f.ID != "" && id == f.ID) {
						lm.junk = true
						break
					}
				}
			}
		}
	}
	return lm, nil
}

// Detail returns the read-only message view. mode selects the initial viewer
// mode ("html", "simplified" or "text"); empty uses reading.mode. Detail never
// marks the message read, never creates an arrival, never caches old search
// results and never submits anything.
func (s *Service) Detail(ctx context.Context, sessionID, messageID, mode string) (*Detail, error) {
	lm, err := s.loadMessage(ctx, messageID)
	if err != nil {
		return nil, err
	}
	return s.buildDetail(ctx, sessionID, lm, mode)
}

func (s *Service) buildDetail(ctx context.Context, sessionID string, lm *loadedMessage, mode string) (*Detail, error) {
	if s.cfg.Settings == nil {
		return nil, unavailable("settings unavailable")
	}
	showUnsub, err := s.cfg.Settings.Bool(ctx, lm.mailboxID, settings.KeyShowUnsubscribe)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	showCode, err := s.cfg.Settings.Bool(ctx, lm.mailboxID, settings.KeyShowCodeCopy)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	codeDetection, err := s.cfg.Settings.Bool(ctx, lm.mailboxID, settings.KeyCodeDetection)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	showSender, err := s.cfg.Settings.Bool(ctx, lm.mailboxID, settings.KeyShowSenderActions)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	oneClickSetting, err := s.cfg.Settings.Bool(ctx, lm.mailboxID, settings.KeyOneClickEnabled)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	remoteDefaultRaw, err := s.cfg.Settings.String(ctx, lm.mailboxID, settings.KeyRemoteDefault)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	remoteDefault := "block"
	if remoteDefaultRaw == "allow" {
		remoteDefault = "allow"
	}
	receiptPolicyRaw, err := s.cfg.Settings.String(ctx, lm.mailboxID, settings.KeyReceiptPolicy)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	receiptPolicy := "never"
	if receiptPolicyRaw == "ask" {
		receiptPolicy = "ask"
	}
	readingModeRaw, err := s.cfg.Settings.String(ctx, lm.mailboxID, settings.KeyReadingMode)
	if err != nil {
		return nil, unavailable("settings read failed")
	}

	san := sanitizeHTML(lm.parsed, lm.raw, s.inlineLimits)

	plainText := lm.parsed.Text
	if strings.TrimSpace(plainText) == "" {
		plainText = san.PlainFromHTML
	}

	remoteView, disabledReason := s.evaluateRemote(ctx, lm, san.Images, sessionID, remoteDefault)

	unsub, err := s.buildUnsubscribeShortcut(ctx, lm, san, showUnsub, oneClickSetting)
	if err != nil {
		return nil, err
	}

	receipt := s.buildReceiptShortcut(ctx, lm, receiptPolicy)

	copyCode := CopyCodeShortcut{}
	if !showCode || !codeDetection {
		copyCode.Reason = "disabled"
	} else {
		visible := san.PlainFromHTML
		if strings.TrimSpace(lm.parsed.HTML) == "" {
			visible = lm.parsed.Text
		}
		if code, source, ok := textsafe.ExtractLikelyCode(lm.parsed.Subject, visible); ok {
			copyCode.Available = true
			copyCode.Code = code
			copyCode.Source = source
		}
	}

	attachments := buildAttachments(lm.parsed)

	caps := lm.capabilities
	if !lm.capsOK {
		caps.OneClickUnsubscribe = false
		if caps.OneClickReason == "" {
			caps.OneClickReason = "capabilities_unavailable"
		}
	}

	fromEmail := normalizedSenderEmail(lm.parsed)
	fromDomain := domain.DomainOfEmail(fromEmail)
	related := RelatedShortcut{
		MailboxID:         lm.mailboxID,
		SenderAddress:     fromEmail,
		SenderDomain:      fromDomain,
		ListID:            lm.parsed.ListID,
		CanSearchLocal:    true,
		CanSearchProvider: caps.Search && fromEmail != "",
	}
	if lm.parsed.ListID != "" {
		related.ScopeHint = "list"
	} else if fromEmail != "" {
		related.ScopeHint = "sender"
	}
	ruleKind := ""
	if lm.parsed.ListID != "" {
		ruleKind = "list"
	} else if fromEmail != "" {
		ruleKind = "sender"
	}
	muteOrRoute := MuteOrRouteShortcut{
		Available:         showSender && ruleKind != "",
		MailboxID:         lm.mailboxID,
		ListID:            lm.parsed.ListID,
		SenderAddress:     fromEmail,
		SenderDomain:      fromDomain,
		RuleKind:          ruleKind,
		Action:            "mute",
		ShowSenderActions: showSender,
	}

	actions := SenderActionsShortcut{
		Visible:        showSender,
		SearchSender:   caps.Search && lm.parsed.From != nil && lm.parsed.From.Email != "",
		MuteSender:     true,
		MuteList:       lm.parsed.ListID != "",
		RouteSender:    true,
		MoveToJunk:     caps.Move && !lm.junk,
		CopySender:     lm.parsed.From != nil && lm.parsed.From.Email != "",
		CopyMessageID:  lm.parsed.MessageID != "",
		InspectHeaders: true,
	}

	headers := lm.parsed.Headers
	if headers == nil {
		headers = []mimeparse.Header{}
	}
	info := MessageInfo{
		MessageMeta:  lm.meta,
		MailboxName:  lm.mailbox.Name,
		MailboxEmail: lm.mailbox.Email,
		Cached:       lm.cached,
	}
	info.Junk = lm.junk
	info.Phishing = lm.phishing
	if len(attachments) > 0 {
		info.HasAttachments = true
	}
	if !lm.cached {
		info.Size = int64(len(lm.raw))
	}

	viewer := Viewer{
		SelectedMode:   resolveMode(mode, readingModeRaw),
		Modes:          []string{"html", "simplified", "text"},
		HTML:           san.HTML,
		SimplifiedHTML: san.SimplifiedHTML,
		PlainText:      plainText,
		Remote:         remoteView,
		Links:          san.Links,
		Attachments:    attachments,
		Headers:        headers,
		Shortcuts: Shortcuts{
			Unsubscribe:   unsub,
			CopyCode:      copyCode,
			Receipt:       receipt,
			SenderActions: actions,
			Related:       related,
			MuteOrRoute:   muteOrRoute,
		},
		Capabilities:                caps,
		RemoteContentDisabledReason: disabledReason,
		CanDownloadEML:              caps.RawDownload,
	}
	return &Detail{Message: info, Viewer: viewer}, nil
}

func resolveMode(requested, setting string) string {
	norm := func(s string) string {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "html", "sanitized":
			return "html"
		case "simplified":
			return "simplified"
		case "text", "plain":
			return "text"
		}
		return ""
	}
	if m := norm(requested); m != "" {
		return m
	}
	if m := norm(setting); m != "" {
		return m
	}
	return "html"
}

func buildAttachments(p *mimeparse.Parsed) []Attachment {
	out := []Attachment{}
	if p == nil {
		return out
	}
	for _, part := range p.Parts {
		if part.PartID == p.HTMLPartID || part.PartID == p.TextPartID {
			continue
		}
		isAttachment := part.Disposition == "attachment" || part.Filename != "" || part.ContentID != "" ||
			(part.Inline && strings.HasPrefix(part.ContentType, "image/"))
		if !isAttachment {
			continue
		}
		inline := part.Disposition != "attachment" && (part.ContentID != "" || part.Inline)
		out = append(out, Attachment{
			PartID:      part.PartID,
			Filename:    part.Filename,
			ContentType: part.ContentType,
			Size:        part.Size,
			Inline:      inline,
		})
	}
	return out
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
