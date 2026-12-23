package reader

import (
	"container/list"
	"sync"
	"time"

	"mail/internal/domain"
	"mail/internal/mimeparse"
)

const (
	contentCacheTTL        = 10 * time.Minute
	contentCacheMaxEntries = 24
	contentCacheMaxBytes   = 64 << 20
)

// messageContent is the provider-derived, immutable part of a loaded message.
// The MIME bytes and sanitized views never change for one opaque message ID;
// flags, settings and one-time remote grants are evaluated on every request.
type messageContent struct {
	mailboxID    string
	providerID   string
	raw          []byte
	parsed       *mimeparse.Parsed
	capabilities domain.CapabilitySet
	capsOK       bool
	san          *sanitizedMessage
	plainText    string
	attachments  []Attachment
	partial      bool
	// extraAttachments are omitted provider attachments represented in the
	// display list but absent from raw. attachmentRefs maps their public
	// PartID to the provider-opaque retrieval identifier.
	extraAttachments []persistedAttachment
	attachmentRefs   map[string]string
	size             int64
	// forwardSafe is derived once from the immutable content for forwarding.
	forwardSafe bool
	// senderAuth caches positive aligned-DKIM evidence for this content only.
	senderAuth senderAuthCache
}

const senderAuthCacheTTL = time.Minute

type senderAuthOutcome uint8

const (
	senderAuthUnknown senderAuthOutcome = iota
	senderAuthRejected
	senderAuthVerified
)

type senderAuthFlight struct {
	done    chan struct{}
	outcome senderAuthOutcome
}

// senderAuthCache is per messageContent. Mutexes and in-flight state never
// leave the content, so two message versions can never share evidence.
type senderAuthCache struct {
	mu        sync.Mutex
	verified  bool
	expiresAt time.Time
	flight    *senderAuthFlight
}

func contentMemorySize(c *messageContent) int64 {
	if c == nil {
		return 0
	}
	size := int64(len(c.raw) + len(c.plainText) + 4096)
	if c.parsed != nil {
		size += int64(len(c.parsed.HTML) + len(c.parsed.Text) + len(c.parsed.Subject))
	}
	if c.san != nil {
		size += int64(len(c.san.HTML) + len(c.san.SimplifiedHTML) + len(c.san.PlainFromHTML))
	}
	for _, att := range c.extraAttachments {
		size += int64(len(att.Ref) + len(att.Filename) + len(att.ContentType) + 128)
	}
	return size
}

type cachedContent struct {
	key       string
	content   *messageContent
	size      int64
	expiresAt time.Time
}

// contentCache is a small LRU for recently opened message contents. Entries
// are only kept in process memory and expire after contentCacheTTL; the cache
// never writes message bodies to disk or to the browser.
type contentCache struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	order   *list.List
	bytes   int64
	loading map[string]chan struct{}
}

func newContentCache() *contentCache {
	return &contentCache{
		entries: map[string]*list.Element{},
		order:   list.New(),
		loading: map[string]chan struct{}{},
	}
}

func (c *contentCache) get(key string, now time.Time) (*messageContent, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	item := el.Value.(*cachedContent)
	if !now.Before(item.expiresAt) {
		c.removeElement(el)
		return nil, false
	}
	c.order.MoveToFront(el)
	return item.content, true
}

func (c *contentCache) put(key string, content *messageContent, now time.Time) {
	if content == nil || content.size <= 0 || content.size > contentCacheMaxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		c.removeElement(el)
	}
	for c.order.Len() >= contentCacheMaxEntries || c.bytes+content.size > contentCacheMaxBytes {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.removeElement(back)
	}
	el := c.order.PushFront(&cachedContent{
		key:       key,
		content:   content,
		size:      content.size,
		expiresAt: now.Add(contentCacheTTL),
	})
	c.entries[key] = el
	c.bytes += content.size
}

func (c *contentCache) removeElement(el *list.Element) {
	item := el.Value.(*cachedContent)
	delete(c.entries, item.key)
	c.order.Remove(el)
	c.bytes -= item.size
}

func (c *contentCache) removeMailbox(mailboxID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, el := range c.entries {
		item := el.Value.(*cachedContent)
		if item.content.mailboxID == mailboxID {
			c.removeElement(el)
		}
	}
}

func (c *contentCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = map[string]*list.Element{}
	c.order.Init()
	c.bytes = 0
}

// beginLoad coalesces concurrent fetches for the same message. The leader
// fetches and stores the content; waiters wake when endLoad runs.
func (c *contentCache) beginLoad(key string) (<-chan struct{}, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch, ok := c.loading[key]; ok {
		return ch, false
	}
	ch := make(chan struct{})
	c.loading[key] = ch
	return ch, true
}

func (c *contentCache) endLoad(key string) {
	c.mu.Lock()
	ch := c.loading[key]
	delete(c.loading, key)
	c.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}
