package reader

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"mail/internal/domain"
)

const (
	contentFileMagic  = "MAILREADERCACHE1\n"
	contentFilePrefix = "rc_"
)

// ContentFileStore is the private file-store surface used for the durable
// reader body cache. *files.Store satisfies it.
type ContentFileStore interface {
	Save(ctx context.Context, key string, r io.Reader, maxBytes int64) (int64, string, error)
	Open(key string) (io.ReadSeekCloser, error)
	Delete(key string) error
	Exists(key string) bool
	Size(key string) (int64, error)
	Root() string
}

// ContentCacheStats reports the durable body cache's current footprint.
type ContentCacheStats struct {
	Messages int64 `json:"messages"`
	Bytes    int64 `json:"bytes"`
}

type contentFileHeader struct {
	Capabilities domain.CapabilitySet  `json:"capabilities"`
	CapsOK       bool                  `json:"capsOk"`
	RawSHA256    string                `json:"rawSha256"`
	RawSize      int64                 `json:"rawSize"`
	SavedAt      int64                 `json:"savedAt"`
	Partial      bool                  `json:"partial,omitempty"`
	ForwardSafe  bool                  `json:"forwardSafe,omitempty"`
	Attachments  []persistedAttachment `json:"attachments,omitempty"`
}

type persistedContent struct {
	raw          []byte
	capabilities domain.CapabilitySet
	capsOK       bool
	partial      bool
	forwardSafe  bool
	attachments  []persistedAttachment
}

// persistedAttachment is the provider metadata retained for an attachment
// whose bytes were not fetched with the body.
type persistedAttachment struct {
	PartID      string `json:"partId"`
	Ref         string `json:"ref"`
	Filename    string `json:"filename,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	Size        int64  `json:"size,omitempty"`
	Inline      bool   `json:"inline,omitempty"`
}

// contentFileCache persists immutable provider-derived message bytes in the
// private data directory. Entries never expire or get evicted automatically;
// only an explicit clear or mailbox removal deletes them.
type contentFileCache struct {
	store ContentFileStore

	mu          sync.Mutex
	statsLoaded bool
	count       int64
	bytes       int64
}

func newContentFileCache(store ContentFileStore) *contentFileCache {
	return &contentFileCache{store: store}
}

func mailboxCachePrefix(mailboxID string) string {
	sum := sha256.Sum256([]byte(mailboxID))
	return contentFilePrefix + hex.EncodeToString(sum[:8]) + "_"
}

func contentFileKey(mailboxID, messageID, providerID string) string {
	sum := sha256.Sum256([]byte(messageID + "\x00" + providerID))
	return mailboxCachePrefix(mailboxID) + hex.EncodeToString(sum[:])
}

func (c *contentFileCache) persist(ctx context.Context, mailboxID, messageID, providerID string, content *messageContent, now time.Time) error {
	if c == nil || c.store == nil || content == nil || !content.capsOK {
		return nil
	}
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write(content.raw); err != nil {
		_ = zw.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	header, err := json.Marshal(contentFileHeader{
		Capabilities: content.capabilities,
		CapsOK:       content.capsOK,
		RawSHA256:    sha256Hex(content.raw),
		RawSize:      int64(len(content.raw)),
		SavedAt:      now.UnixMilli(),
		Partial:      content.partial,
		ForwardSafe:  content.forwardSafe,
		Attachments:  content.extraAttachments,
	})
	if err != nil {
		return err
	}
	var payload bytes.Buffer
	payload.Grow(len(contentFileMagic) + len(header) + 1 + compressed.Len())
	payload.WriteString(contentFileMagic)
	payload.Write(header)
	payload.WriteByte('\n')
	payload.Write(compressed.Bytes())

	key := contentFileKey(mailboxID, messageID, providerID)
	c.mu.Lock()
	defer c.mu.Unlock()
	oldSize := int64(0)
	if c.store.Exists(key) {
		if sz, serr := c.store.Size(key); serr == nil {
			oldSize = sz
		}
	}
	size, _, err := c.store.Save(ctx, key, bytes.NewReader(payload.Bytes()), contentCacheMaxBytes)
	if err != nil {
		return err
	}
	if c.statsLoaded {
		if oldSize == 0 {
			c.count++
		}
		c.bytes += size - oldSize
	}
	return nil
}

// load returns nil, nil when the entry is absent or unusable. Corrupt entries
// are removed so the next call falls back to the provider.
func (c *contentFileCache) load(ctx context.Context, key string, maxRawBytes int64) (*persistedContent, error) {
	if c == nil || c.store == nil {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := c.store.Open(key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, nil
	}
	defer f.Close()
	br := bufio.NewReader(f)
	magic, err := br.ReadString('\n')
	if err != nil || magic != contentFileMagic {
		c.drop(key)
		return nil, nil
	}
	headerLine, err := br.ReadBytes('\n')
	if err != nil {
		c.drop(key)
		return nil, nil
	}
	var header contentFileHeader
	if err := json.Unmarshal(headerLine[:len(headerLine)-1], &header); err != nil {
		c.drop(key)
		return nil, nil
	}
	zr, err := gzip.NewReader(br)
	if err != nil {
		c.drop(key)
		return nil, nil
	}
	raw, rerr := io.ReadAll(io.LimitReader(zr, maxRawBytes+1))
	cerr := zr.Close()
	if rerr != nil || cerr != nil || int64(len(raw)) > maxRawBytes {
		c.drop(key)
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if header.RawSize != int64(len(raw)) || header.RawSHA256 != sha256Hex(raw) || !header.CapsOK {
		c.drop(key)
		return nil, nil
	}
	return &persistedContent{
		raw:          raw,
		capabilities: header.Capabilities,
		capsOK:       header.CapsOK,
		partial:      header.Partial,
		forwardSafe:  header.ForwardSafe && len(header.Attachments) == 0,
		attachments:  header.Attachments,
	}, nil
}

func (c *contentFileCache) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeLocked(key)
}

func (c *contentFileCache) removeLocked(key string) {
	oldSize := int64(0)
	if c.store.Exists(key) {
		if sz, err := c.store.Size(key); err == nil {
			oldSize = sz
		}
	}
	if err := c.store.Delete(key); err != nil {
		return
	}
	if c.statsLoaded {
		if oldSize > 0 {
			c.count--
			c.bytes -= oldSize
			if c.count < 0 {
				c.count = 0
			}
			if c.bytes < 0 {
				c.bytes = 0
			}
		}
	}
}

func (c *contentFileCache) stats(ctx context.Context) (ContentCacheStats, error) {
	if c == nil || c.store == nil {
		return ContentCacheStats{}, nil
	}
	if err := ctx.Err(); err != nil {
		return ContentCacheStats{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.statsLoaded {
		if err := c.scanLocked(); err != nil {
			return ContentCacheStats{}, err
		}
	}
	return ContentCacheStats{Messages: c.count, Bytes: c.bytes}, nil
}

func (c *contentFileCache) scanLocked() error {
	entries, err := os.ReadDir(c.store.Root())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			c.statsLoaded = true
			c.count = 0
			c.bytes = 0
			return nil
		}
		return err
	}
	var count, total int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), contentFilePrefix) {
			continue
		}
		info, ierr := entry.Info()
		if ierr != nil || !info.Mode().IsRegular() {
			continue
		}
		count++
		total += info.Size()
	}
	c.statsLoaded = true
	c.count = count
	c.bytes = total
	return nil
}

func (c *contentFileCache) clear(ctx context.Context, mailboxID string) (int64, error) {
	if c == nil || c.store == nil {
		return 0, nil
	}
	entries, err := os.ReadDir(c.store.Root())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	prefix := contentFilePrefix
	if mailboxID != "" {
		prefix = mailboxCachePrefix(mailboxID)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var removed int64
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, prefix) {
			continue
		}
		if err := c.store.Delete(name); err != nil {
			return removed, err
		}
		removed++
	}
	c.statsLoaded = false
	return removed, nil
}
