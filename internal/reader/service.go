package reader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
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
	contentCache    *contentCache
	contentFiles    *contentFileCache
	imageFiles      ContentFileStore
	imageClient     *http.Client
	imageMaxBytes   int64

	imageStatsMu sync.Mutex
	imageStatsAt time.Time
	imageStats   ContentCacheStats
	imageStatsOK bool

	mu               sync.Mutex
	actions          map[string]*confirmAction
	consumed         map[string]*consumedAction
	grants           map[string]remoteGrants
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
		grants:           map[string]remoteGrants{},
		keyGates:         map[string]chan struct{}{},
		rejectedUntilSeq: map[string]uint64{},
		contentCache:     newContentCache(),
		imageMaxBytes:    5 << 20,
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
	if cfg.CacheFiles != nil {
		s.contentFiles = newContentFileCache(cfg.CacheFiles)
	}
	s.imageFiles = cfg.ImageFiles
	s.imageClient = cfg.ImageClient
	if cfg.ImageMaxBytes > 0 {
		s.imageMaxBytes = cfg.ImageMaxBytes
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
	messageID      string
	mailboxID      string
	providerID     string
	mailbox        *domain.Mailbox
	meta           domain.MessageMeta
	cached         bool
	raw            []byte
	parsed         *mimeparse.Parsed
	capabilities   domain.CapabilitySet
	capsOK         bool
	junk           bool
	phishing       bool
	san            *sanitizedMessage
	plainText      string
	attachments    []Attachment
	partial        bool
	attachmentRefs map[string]string
	prefetching    bool
	senderAuth     *senderAuthCache
}

func unavailable(msg string) error {
	return domain.Errorf(domain.ErrUnavailable, "%s", msg)
}

type loadMode uint8

const (
	cachedDisplay loadMode = iota
	freshDisplay
	freshOriginal
)

// loadMessage resolves the opaque message id and loads its display content.
// It never marks the message read or creates an arrival.
func (s *Service) loadMessage(ctx context.Context, messageID string) (*loadedMessage, error) {
	return s.loadMessageWithOptions(ctx, messageID, cachedDisplay)
}

// loadMessageFresh is used before irreversible or externally visible actions
// so the provider bytes and capabilities are re-read instead of served from
// the short-lived display cache.
func (s *Service) loadMessageFresh(ctx context.Context, messageID string) (*loadedMessage, error) {
	return s.loadMessageWithOptions(ctx, messageID, freshDisplay)
}

// loadOriginalFresh binds verification and comparison to the same original
// bytes. Never replace the display cache with a potentially large original.
func (s *Service) loadOriginalFresh(ctx context.Context, messageID string) (*loadedMessage, error) {
	return s.loadMessageWithOptions(ctx, messageID, freshOriginal)
}

func (s *Service) loadMessageWithOptions(ctx context.Context, messageID string, mode loadMode) (*loadedMessage, error) {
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

	var fallback time.Time
	if lm.cached {
		fallback = lm.meta.ReceivedAt
	}
	content, err := s.loadMessageContent(ctx, lm, fallback, mode)
	if err != nil {
		return nil, err
	}
	lm.raw = content.raw
	lm.parsed = content.parsed
	lm.capabilities = content.capabilities
	lm.capsOK = content.capsOK
	lm.san = content.san
	lm.plainText = content.plainText
	lm.attachments = content.attachments
	lm.partial = content.partial
	lm.attachmentRefs = content.attachmentRefs
	lm.senderAuth = &content.senderAuth

	if !lm.cached {
		// Derived metadata for search-opened old results is never cached and
		// never creates an arrival. Flags are unknown and stay false.
		lm.meta = domain.MessageMeta{
			ID:         messageID,
			MailboxID:  mailboxID,
			ProviderID: lm.providerID,
			Subject:    lm.parsed.Subject,
			ReplyTo:    lm.parsed.ReplyTo,
			To:         lm.parsed.To,
			Cc:         lm.parsed.Cc,
			ListID:     lm.parsed.ListID,
			DateHeader: lm.parsed.Date,
			ReceivedAt: lm.parsed.ReceivedAt,
			Size:       int64(len(lm.raw)),
		}
		if lm.parsed.From != nil {
			lm.meta.FromName = lm.parsed.From.Name
			lm.meta.FromAddress = lm.parsed.From.Email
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

// loadMessageContent returns the expensive provider-derived message content
// from the bounded in-memory cache, or fetches and parses it once. Mutable
// state such as flags, settings and privacy grants is deliberately not cached
// here; callers still rebuild the per-request reader view.
func (s *Service) loadMessageContent(ctx context.Context, lm *loadedMessage, fallback time.Time, mode loadMode) (*messageContent, error) {
	key := lm.messageID + "\x00" + lm.providerID
	for mode == cachedDisplay {
		if content, ok := s.contentCache.get(key, s.now()); ok {
			return content, nil
		}
		wait, leader := s.contentCache.beginLoad(key)
		if !leader {
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, unavailable("message fetch canceled")
			}
		}
		defer s.contentCache.endLoad(key)
		if content, ok := s.contentCache.get(key, s.now()); ok {
			return content, nil
		}
		if s.contentFiles != nil {
			persisted, perr := s.contentFiles.load(ctx, contentFileKey(lm.mailboxID, lm.messageID, lm.providerID), s.maxRawBytes)
			if perr != nil {
				return nil, perr
			}
			if persisted != nil {
				content, berr := s.buildStoredContent(lm.mailboxID, lm.providerID, persisted, fallback)
				if berr == nil {
					s.contentCache.put(key, content, s.now())
					return content, nil
				}
				s.contentFiles.drop(contentFileKey(lm.mailboxID, lm.messageID, lm.providerID))
			}
		}
		break
	}
	content, err := s.fetchMessageContent(ctx, lm.mailbox, lm.providerID, fallback, mode)
	if err != nil || mode == freshOriginal {
		return content, err
	}
	s.contentCache.put(key, content, s.now())
	if s.contentFiles != nil && content.capsOK {
		_ = s.contentFiles.persist(ctx, lm.mailboxID, lm.messageID, lm.providerID, content, s.now())
	}
	return content, nil
}

func (s *Service) fetchMessageContent(ctx context.Context, mb *domain.Mailbox, providerID string, fallback time.Time, mode loadMode) (*messageContent, error) {
	prov, err := s.cfg.Providers.ForMailbox(ctx, mb)
	if err != nil || prov == nil {
		return nil, unavailable("mail provider unavailable")
	}
	defer prov.Close()
	release, err := domain.BeginProviderSession(ctx, prov)
	if err != nil {
		if errors.Is(err, domain.ErrUnauthorized) {
			return nil, domain.Errorf(domain.ErrUnauthorized, "provider authorization failed")
		}
		return nil, unavailable("mail provider unavailable")
	}
	defer release()
	caps, cerr := prov.Capabilities(ctx)
	var bc domain.BodyContent
	var ferr error
	if bf, ok := prov.(domain.BodyFetcher); ok && mode != freshOriginal {
		bc, ferr = bf.FetchBody(ctx, providerID)
		if ferr != nil && errors.Is(ferr, domain.ErrUnsupported) {
			bc = domain.BodyContent{}
			bc.Raw, ferr = prov.FetchRaw(ctx, providerID)
			bc.Complete = true
		}
	} else {
		bc.Raw, ferr = prov.FetchRaw(ctx, providerID)
		bc.Complete = true
	}
	if ferr != nil {
		if errors.Is(ferr, domain.ErrNotFound) {
			return nil, domain.Errorf(domain.ErrNotFound, "message not found")
		}
		if errors.Is(ferr, domain.ErrTooLarge) {
			return nil, domain.Errorf(domain.ErrTooLarge, "message exceeds size limit")
		}
		if errors.Is(ferr, domain.ErrInvalid) {
			return nil, domain.Errorf(domain.ErrInvalid, "message cannot be parsed")
		}
		if errors.Is(ferr, domain.ErrUnauthorized) {
			return nil, domain.Errorf(domain.ErrUnauthorized, "provider authorization failed")
		}
		return nil, unavailable("message fetch failed")
	}
	if int64(len(bc.Raw)) > s.maxRawBytes {
		return nil, domain.Errorf(domain.ErrTooLarge, "message exceeds size limit")
	}
	if bc.Complete {
		s.fillStoredHeaders(ctx, mb.ID, providerID, bc.Raw)
	}
	capsOK := cerr == nil
	if cerr != nil {
		caps = domain.CapabilitySet{}
		if caps.OneClickReason == "" {
			caps.OneClickReason = "capability_unavailable"
		}
	}
	return s.buildBodyContent(mb.ID, providerID, bc, caps, capsOK, fallback)
}

// verificationRaw fetches the complete original message on demand for an
// operation that cryptographically covers attachment bytes (DKIM).
func (s *Service) verificationRaw(ctx context.Context, lm *loadedMessage) ([]byte, error) {
	if lm == nil || s.cfg.Providers == nil {
		return nil, unavailable("mail provider unavailable")
	}
	if !lm.partial {
		return lm.raw, nil
	}
	prov, err := s.cfg.Providers.ForMailbox(ctx, lm.mailbox)
	if err != nil || prov == nil {
		return nil, unavailable("mail provider unavailable")
	}
	raw, ferr := prov.FetchRaw(ctx, lm.providerID)
	_ = prov.Close()
	if ferr != nil {
		return nil, unavailable("message fetch failed")
	}
	if int64(len(raw)) > s.maxRawBytes {
		return nil, domain.Errorf(domain.ErrTooLarge, "message exceeds size limit")
	}
	s.fillStoredHeaders(ctx, lm.mailboxID, lm.providerID, raw)
	return raw, nil
}

// fillStoredHeaders backfills a missing or truncated header block when a
// complete original message was downloaded. Failures are best-effort: the
// header index worker treats them as missing and can refetch later.
func (s *Service) fillStoredHeaders(ctx context.Context, mailboxID, providerID string, raw []byte) {
	updater, ok := s.cfg.Store.(domain.MessageHeaderUpdater)
	if !ok || mailboxID == "" || providerID == "" || len(raw) == 0 {
		return
	}
	end := bytes.Index(raw, []byte("\r\n\r\n"))
	if end < 0 {
		end = bytes.Index(raw, []byte("\n\n"))
	}
	if end < 0 {
		return
	}
	header := raw[:end]
	_ = updater.UpdateMessageHeaders(ctx, domain.MessageID(mailboxID, providerID), header)
}

func (s *Service) buildMessageContent(mailboxID, providerID string, raw []byte, caps domain.CapabilitySet, capsOK bool, fallback time.Time) (*messageContent, error) {
	return s.buildContentRaw(mailboxID, providerID, raw, nil, false, caps, capsOK, fallback)
}

func (s *Service) buildBodyContent(mailboxID, providerID string, bc domain.BodyContent, caps domain.CapabilitySet, capsOK bool, fallback time.Time) (*messageContent, error) {
	if bc.Complete {
		return s.buildContentRaw(mailboxID, providerID, bc.Raw, nil, false, caps, capsOK, fallback)
	}
	content, err := s.buildContentRaw(mailboxID, providerID, bc.Raw, bc.Attachments, true, caps, capsOK, fallback)
	if err == nil {
		content.forwardSafe = bc.ForwardSafe && len(bc.Attachments) == 0
	}
	return content, err
}

func (s *Service) buildStoredContent(mailboxID, providerID string, persisted *persistedContent, fallback time.Time) (*messageContent, error) {
	infos := make([]domain.AttachmentInfo, 0, len(persisted.attachments))
	for _, att := range persisted.attachments {
		infos = append(infos, domain.AttachmentInfo{
			Ref: att.Ref, Filename: att.Filename, ContentType: att.ContentType,
			Size: att.Size, Inline: att.Inline,
		})
	}
	// Persisted PartIDs are preserved by mapping them through a synthetic
	// index. buildContentRaw always assigns c1.. in the same order.
	return s.buildBodyContent(mailboxID, providerID, domain.BodyContent{
		Raw: persisted.raw, Attachments: infos, Complete: !persisted.partial, ForwardSafe: persisted.forwardSafe,
	}, persisted.capabilities, persisted.capsOK, fallback)
}

func (s *Service) buildContentRaw(mailboxID, providerID string, raw []byte, omitted []domain.AttachmentInfo, partial bool, caps domain.CapabilitySet, capsOK bool, fallback time.Time) (*messageContent, error) {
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
	san := sanitizeHTML(parsed, raw, s.inlineLimits)
	plainText := parsed.Text
	if strings.TrimSpace(plainText) == "" {
		plainText = san.PlainFromHTML
	}
	content := &messageContent{
		mailboxID:    mailboxID,
		providerID:   providerID,
		raw:          raw,
		parsed:       parsed,
		capabilities: caps,
		capsOK:       capsOK,
		san:          san,
		plainText:    plainText,
		attachments:  buildAttachments(parsed),
		partial:      partial,
	}
	if partial {
		content.attachments, content.extraAttachments, content.attachmentRefs = mergeOmittedAttachments(content.attachments, omitted)
	}
	// Capability discovery is cheap and can recover independently; do not
	// freeze a transient capability failure for the cache lifetime.
	if capsOK {
		content.size = contentMemorySize(content)
	}
	return content, nil
}

// ContentCacheStats reports the durable reader body cache footprint.
func (s *Service) ContentCacheStats(ctx context.Context) (ContentCacheStats, error) {
	if s == nil || s.contentFiles == nil {
		return ContentCacheStats{}, nil
	}
	return s.contentFiles.stats(ctx)
}

// cachedMIME borrows immutable content. Only copy it once the consumer's
// completeness requirements are met; never contact the provider on a miss.
func (s *Service) cachedMIME(ctx context.Context, messageID string) (*persistedContent, error) {
	if s == nil {
		return nil, nil
	}
	messageID = strings.TrimSpace(messageID)
	mailboxID, providerID, perr := domain.ParseMessageID(messageID)
	if perr != nil {
		return nil, nil
	}
	key := messageID + "\x00" + providerID
	if content, hit := s.contentCache.get(key, s.now()); hit && len(content.raw) > 0 {
		return &persistedContent{
			raw: content.raw, partial: content.partial, forwardSafe: content.forwardSafe,
			capabilities: content.capabilities, capsOK: content.capsOK,
		}, nil
	}
	return s.contentFiles.load(ctx, contentFileKey(mailboxID, messageID, providerID), s.maxRawBytes)
}

// CachedRaw returns display MIME bytes. A partial hit is not an original.
func (s *Service) CachedRaw(ctx context.Context, messageID string) (raw []byte, partial bool, ok bool, err error) {
	c, err := s.cachedMIME(ctx, messageID)
	if err != nil || c == nil || len(c.raw) == 0 {
		return nil, false, false, err
	}
	return bytes.Clone(c.raw), c.partial, true, nil
}

// CachedForward allows a reconstructed body only with positive provider
// evidence. Old partial cache entries lack that evidence and miss safely.
func (s *Service) CachedForward(ctx context.Context, messageID string) (raw []byte, ok bool, err error) {
	c, err := s.cachedMIME(ctx, messageID)
	if err != nil || c == nil || len(c.raw) == 0 || (c.partial && !c.forwardSafe) {
		return nil, false, err
	}
	return bytes.Clone(c.raw), true, nil
}

// CachedEML returns only an exact original from a raw-capable provider.
// The caller must authorize the current mailbox before consulting this cache.
func (s *Service) CachedEML(ctx context.Context, messageID string) (raw []byte, ok bool, err error) {
	c, err := s.cachedMIME(ctx, messageID)
	if err != nil || c == nil || len(c.raw) == 0 || c.partial || !c.capsOK || !c.capabilities.RawDownload {
		return nil, false, err
	}
	return bytes.Clone(c.raw), true, nil
}

// ClearContentCache removes durable reader body cache entries for one mailbox
// (or all mailboxes when mailboxID is empty). Metadata, drafts, uploads and
// the arrival ledger are untouched.
func (s *Service) ClearContentCache(ctx context.Context, mailboxID string) (int64, error) {
	if s == nil {
		return 0, nil
	}
	var removed int64
	var err error
	if s.contentFiles != nil {
		removed, err = s.contentFiles.clear(ctx, mailboxID)
		if err != nil {
			return removed, err
		}
	}
	if imageRemoved, ierr := s.clearImageCache(ctx, mailboxID); ierr == nil {
		removed += imageRemoved
	}
	if mailboxID == "" {
		s.contentCache.clear()
	} else {
		s.contentCache.removeMailbox(mailboxID)
	}
	return removed, nil
}

// Detail returns the read-only message view. mode selects the initial viewer
// mode ("html", "simplified" or "text"); empty uses reading.mode. Detail never
// marks the message read, never creates an arrival, never persists or writes
// old search-result metadata and never submits anything.
func (s *Service) Detail(ctx context.Context, sessionID, messageID, mode string) (*Detail, error) {
	lm, err := s.loadMessage(ctx, messageID)
	if err != nil {
		return nil, err
	}
	return s.buildDetail(ctx, sessionID, lm, mode)
}

// settingsSnapshotter is the bulk read settings.Service exposes. Alternate
// Settings implementations fall back to per-key reads.
type settingsSnapshotter interface {
	Snapshot(ctx context.Context, mailboxID string) (*settings.Snapshot, error)
}

type detailSettings struct {
	showUnsub        bool
	showCode         bool
	codeDetection    bool
	showSender       bool
	oneClick         bool
	remoteDefaultRaw string
	receiptPolicyRaw string
	readingModeRaw   string
}

func decodeDetailSettings(snap *settings.Snapshot) (detailSettings, bool) {
	var ds detailSettings
	readBool := func(key string) (bool, bool) {
		item, ok := snap.Items[key]
		if !ok || len(item.Value) == 0 {
			return false, false
		}
		var v bool
		if err := json.Unmarshal(item.Value, &v); err != nil {
			return false, false
		}
		return v, true
	}
	readString := func(key string) (string, bool) {
		item, ok := snap.Items[key]
		if !ok || len(item.Value) == 0 {
			return "", false
		}
		var v string
		if err := json.Unmarshal(item.Value, &v); err != nil {
			return "", false
		}
		return v, true
	}
	var ok bool
	if ds.showUnsub, ok = readBool(settings.KeyShowUnsubscribe); !ok {
		return detailSettings{}, false
	}
	if ds.showCode, ok = readBool(settings.KeyShowCodeCopy); !ok {
		return detailSettings{}, false
	}
	if ds.codeDetection, ok = readBool(settings.KeyCodeDetection); !ok {
		return detailSettings{}, false
	}
	if ds.showSender, ok = readBool(settings.KeyShowSenderActions); !ok {
		return detailSettings{}, false
	}
	if ds.oneClick, ok = readBool(settings.KeyOneClickEnabled); !ok {
		return detailSettings{}, false
	}
	if ds.remoteDefaultRaw, ok = readString(settings.KeyRemoteDefault); !ok {
		return detailSettings{}, false
	}
	if ds.receiptPolicyRaw, ok = readString(settings.KeyReceiptPolicy); !ok {
		return detailSettings{}, false
	}
	if ds.readingModeRaw, ok = readString(settings.KeyReadingMode); !ok {
		return detailSettings{}, false
	}
	return ds, true
}

func (s *Service) loadDetailSettings(ctx context.Context, mailboxID string) (detailSettings, error) {
	if bulk, ok := s.cfg.Settings.(settingsSnapshotter); ok {
		if snap, err := bulk.Snapshot(ctx, mailboxID); err == nil && snap != nil {
			if ds, ok := decodeDetailSettings(snap); ok {
				return ds, nil
			}
		}
	}
	var ds detailSettings
	var err error
	if ds.showUnsub, err = s.cfg.Settings.Bool(ctx, mailboxID, settings.KeyShowUnsubscribe); err != nil {
		return detailSettings{}, err
	}
	if ds.showCode, err = s.cfg.Settings.Bool(ctx, mailboxID, settings.KeyShowCodeCopy); err != nil {
		return detailSettings{}, err
	}
	if ds.codeDetection, err = s.cfg.Settings.Bool(ctx, mailboxID, settings.KeyCodeDetection); err != nil {
		return detailSettings{}, err
	}
	if ds.showSender, err = s.cfg.Settings.Bool(ctx, mailboxID, settings.KeyShowSenderActions); err != nil {
		return detailSettings{}, err
	}
	if ds.oneClick, err = s.cfg.Settings.Bool(ctx, mailboxID, settings.KeyOneClickEnabled); err != nil {
		return detailSettings{}, err
	}
	if ds.remoteDefaultRaw, err = s.cfg.Settings.String(ctx, mailboxID, settings.KeyRemoteDefault); err != nil {
		return detailSettings{}, err
	}
	if ds.receiptPolicyRaw, err = s.cfg.Settings.String(ctx, mailboxID, settings.KeyReceiptPolicy); err != nil {
		return detailSettings{}, err
	}
	if ds.readingModeRaw, err = s.cfg.Settings.String(ctx, mailboxID, settings.KeyReadingMode); err != nil {
		return detailSettings{}, err
	}
	return ds, nil
}

func (s *Service) buildDetail(ctx context.Context, sessionID string, lm *loadedMessage, mode string) (*Detail, error) {
	return s.buildDetailWith(ctx, sessionID, lm, mode, nil)
}

func (s *Service) buildDetailWith(ctx context.Context, sessionID string, lm *loadedMessage, mode string, ex *exceptionSnapshot) (*Detail, error) {
	if s.cfg.Settings == nil {
		return nil, unavailable("settings unavailable")
	}
	ds, err := s.loadDetailSettings(ctx, lm.mailboxID)
	if err != nil {
		return nil, unavailable("settings read failed")
	}
	showUnsub := ds.showUnsub
	showCode := ds.showCode
	codeDetection := ds.codeDetection
	showSender := ds.showSender
	oneClickSetting := ds.oneClick
	remoteDefault := "block"
	if ds.remoteDefaultRaw == "allow" {
		remoteDefault = "allow"
	}
	receiptPolicy := "never"
	if ds.receiptPolicyRaw == "ask" {
		receiptPolicy = "ask"
	}
	readingModeRaw := ds.readingModeRaw

	san := lm.san
	if san == nil {
		san = sanitizeHTML(lm.parsed, lm.raw, s.inlineLimits)
	}
	plainText := lm.plainText
	if plainText == "" && strings.TrimSpace(lm.parsed.Text) != "" {
		plainText = lm.parsed.Text
	}

	if ex == nil {
		ex = s.newExceptionSnapshot(ctx, lm.mailboxID)
	}
	remoteView, disabledReason := s.evaluateRemoteWith(ctx, lm, san.Images, sessionID, remoteDefault, ex)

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

	attachments := lm.attachments
	if attachments == nil {
		attachments = buildAttachments(lm.parsed)
	}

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
