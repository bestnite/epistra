package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	_ "golang.org/x/image/webp"

	"mail/internal/domain"
	"mail/internal/files"
	"mail/internal/settings"
)

// UploadInput is one private file creation request. MailboxID is a mailbox id
// or "global" (global is only valid for inline signature assets).
type UploadInput struct {
	Reader              io.Reader
	Filename            string
	DeclaredContentType string
	MailboxID           string
	DraftID             string
	Inline              bool
	// UploadID optionally reserves the stored upload identifier. MCP upload
	// tickets use it so the caller learns the final id before the one-shot
	// upload URL is redeemed. Empty lets the service generate an id.
	UploadID string
}

// UploadContent is a streamed authenticated preview/read handle.
type UploadContent struct {
	Upload domain.Upload
	Reader io.ReadSeekCloser
}

// UploadInfo returns stored upload metadata.
func (s *Service) UploadInfo(ctx context.Context, id string) (*domain.Upload, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("upload: %w", domain.ErrNotFound)
	}
	u, err := s.store.Uploads().GetUpload(ctx, strings.TrimSpace(id))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Errorf("upload: %w", domain.ErrNotFound)
		}
		return nil, err
	}
	return u, nil
}

// isSafeInlineType reports whether contentType is one of the validated raster
// image types allowed inline.
func isSafeInlineType(ct string) bool {
	switch strings.ToLower(strings.TrimSpace(ct)) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

// validateInlineRaster checks that data is a fully recognizable raster header
// of an allowed format within pixel limits and returns its real media type.
func validateInlineRaster(data []byte) (string, error) {
	if len(data) == 0 {
		return "", errors.New("empty image")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", errors.New("not a recognized raster image")
	}
	var ct string
	switch strings.ToLower(format) {
	case "png":
		ct = "image/png"
	case "jpeg":
		ct = "image/jpeg"
	case "gif":
		ct = "image/gif"
	case "webp":
		ct = "image/webp"
	default:
		return "", errors.New("unsupported inline image format")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return "", errors.New("invalid image dimensions")
	}
	if cfg.Width > MaxInlineWidth || cfg.Height > MaxInlineHeight {
		return "", fmt.Errorf("image dimensions exceed %dx%d", MaxInlineWidth, MaxInlineHeight)
	}
	if int64(cfg.Width)*int64(cfg.Height) > MaxInlinePixels {
		return "", errors.New("image pixel count exceeds limit")
	}
	return ct, nil
}

// sanitizeFilename reduces a client-supplied name to a safe single path
// component for display and Content-Disposition.
func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		if r == '"' || r == '\'' || r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '<' || r == '>' || r == '|' {
			return '_'
		}
		return r
	}, name)
	name = strings.Trim(name, " .")
	// Strip bidi / zero-width controls that could disguise an extension.
	name = strings.Map(func(r rune) rune {
		if r == '\u202a' || r == '\u202b' || r == '\u202c' || r == '\u202d' || r == '\u202e' ||
			r == '\u2066' || r == '\u2067' || r == '\u2068' || r == '\u2069' || r == '\u200b' || r == '\u200e' || r == '\u200f' {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		return "attachment"
	}
	if len(name) > 255 {
		ext := path.Ext(name)
		if len(ext) > 32 {
			ext = ""
		}
		base := name[:255-len(ext)]
		for !utf8.ValidString(base) && len(base) > 0 {
			base = base[:len(base)-1]
		}
		name = base + ext
	}
	if name == "" {
		return "attachment"
	}
	return name
}

func cleanInlineFilename(name string) string {
	n := sanitizeFilename(name)
	if n == "attachment" {
		return "image"
	}
	return n
}

// UploadFile validates and stores one private file, creating an Upload row.
func (s *Service) UploadFile(ctx context.Context, in UploadInput) (*domain.Upload, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	if err := s.requireFiles(); err != nil {
		return nil, err
	}
	if in.Reader == nil {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "file", Message: "file content is required"}}}
	}
	mailboxID := strings.TrimSpace(in.MailboxID)
	if mailboxID == "" {
		return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailboxId is required"}}}
	}
	draftID := strings.TrimSpace(in.DraftID)

	var mb *domain.Mailbox
	if mailboxID == GlobalMailbox {
		if !in.Inline {
			return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "global uploads must be inline images"}}}
		}
		if draftID != "" {
			return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "draftId", Message: "global signature assets cannot belong to a draft"}}}
		}
	} else {
		var err error
		mb, err = s.store.Mailboxes().GetMailbox(ctx, mailboxID)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "mailboxId", Message: "mailbox does not exist"}}}
			}
			return nil, err
		}
		if draftID != "" {
			d, derr := s.store.Drafts().GetDraft(ctx, draftID)
			if derr != nil {
				if errors.Is(derr, domain.ErrNotFound) {
					return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "draftId", Message: "draft does not exist"}}}
				}
				return nil, derr
			}
			if d.MailboxID != mailboxID {
				return nil, &domain.ValidationError{Fields: []domain.FieldError{{Field: "draftId", Message: "draft belongs to another mailbox"}}}
			}
		}
	}
	_ = mb

	if s.uploadSem != nil {
		select {
		case s.uploadSem <- struct{}{}:
			defer func() { <-s.uploadSem }()
		default:
			return nil, fmt.Errorf("upload: %w", domain.ErrRateLimited)
		}
	}

	limitMB, err := s.uploadBudgetMB(ctx, mailboxID)
	if err != nil {
		return nil, err
	}
	maxBytes := int64(limitMB) * 1024 * 1024

	data, err := readAllLimited(in.Reader, maxBytes)
	if err != nil {
		if errors.Is(err, errContentTooLarge) {
			return nil, &TooLargeError{LimitBytes: maxBytes, LimitMB: limitMB, Detail: "upload exceeds upload budget"}
		}
		return nil, xerr("read upload", err)
	}

	var contentType string
	filename := sanitizeFilename(in.Filename)
	if in.Inline {
		ct, verr := validateInlineRaster(data)
		if verr != nil {
			fields := []domain.FieldError{}
			if strings.Contains(strings.ToLower(in.DeclaredContentType), "svg") {
				fields = append(fields, domain.FieldError{Field: "file", Message: "SVG images are not allowed inline"})
			} else {
				fields = append(fields, domain.FieldError{Field: "file", Message: "inline uploads must be valid PNG, JPEG, GIF or WebP raster images"})
			}
			return nil, &domain.ValidationError{Fields: fields}
		}
		contentType = ct
		filename = cleanInlineFilename(filename)
	} else {
		contentType = detectAttachmentContentType(in.DeclaredContentType, data)
	}

	u, err := s.storeUploadBytesWithID(ctx, mailboxID, draftID, filename, contentType, data, in.Inline, s.currentTime(), in.UploadID)
	if err != nil {
		return nil, err
	}
	return u, nil
}

var errContentTooLarge = errors.New("content too large")

func readAllLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, errContentTooLarge
	}
	var buf bytes.Buffer
	n, err := io.Copy(&buf, io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if n > maxBytes {
		return nil, errContentTooLarge
	}
	return buf.Bytes(), nil
}

func detectAttachmentContentType(declared string, data []byte) string {
	if declared != "" {
		if mt, _, err := mime.ParseMediaType(declared); err == nil && mt != "" && strings.Contains(mt, "/") {
			return strings.ToLower(mt)
		}
	}
	if len(data) == 0 {
		return "application/octet-stream"
	}
	ct := http.DetectContentType(data)
	if mt, _, err := mime.ParseMediaType(ct); err == nil && mt != "" {
		return strings.ToLower(mt)
	}
	return "application/octet-stream"
}

// storeUploadBytes writes bytes to private storage and records the Upload row,
// removing the file if the row cannot be committed. It is shared by uploads,
// quoted embedded images, forwarded attachments and signature snapshots.
func (s *Service) storeUploadBytes(ctx context.Context, mailboxID, draftID, filename, contentType string, data []byte, inline bool, now time.Time) (*domain.Upload, error) {
	return s.storeUploadBytesWithID(ctx, mailboxID, draftID, filename, contentType, data, inline, now, "")
}

func (s *Service) storeUploadBytesWithID(ctx context.Context, mailboxID, draftID, filename, contentType string, data []byte, inline bool, now time.Time, preferredID string) (*domain.Upload, error) {
	if err := s.requireStore(); err != nil {
		return nil, err
	}
	if err := s.requireFiles(); err != nil {
		return nil, err
	}
	filename = sanitizeFilename(filename)
	if inline {
		contentType = strings.ToLower(strings.TrimSpace(contentType))
		filename = cleanInlineFilename(filename)
	}
	unitID := strings.TrimSpace(preferredID)
	if unitID == "" {
		unitID = domain.NewID("upl")
	}
	key := domain.NewID("f")
	size, sum, err := s.files.Save(ctx, key, bytes.NewReader(data), int64(len(data))+1)
	if err != nil {
		return nil, xerr("store upload bytes", err)
	}
	u := &domain.Upload{
		ID:          unitID,
		MailboxID:   mailboxID,
		DraftID:     draftID,
		Filename:    filename,
		ContentType: contentType,
		Size:        size,
		Inline:      inline,
		SHA256:      sum,
		StorageKey:  key,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := s.store.Uploads().CreateUpload(ctx, u); err != nil {
		_ = s.files.Delete(key)
		return nil, err
	}
	return u, nil
}

// GetUploadContent opens an inline raster upload for authenticated preview.
// Non-inline or non-raster uploads are reported as not found.
func (s *Service) GetUploadContent(ctx context.Context, id string) (*UploadContent, error) {
	u, err := s.UploadInfo(ctx, id)
	if err != nil {
		return nil, err
	}
	if !u.Inline || !isSafeInlineType(u.ContentType) {
		return nil, fmt.Errorf("upload content: %w", domain.ErrNotFound)
	}
	if err := s.requireFiles(); err != nil {
		return nil, err
	}
	rc, err := s.files.Open(u.StorageKey)
	if err != nil {
		if errors.Is(err, files.ErrInvalidKey) {
			return nil, &UploadRefError{Reason: ErrUploadFailed, UploadIDs: []string{u.ID}, Field: "id", Detail: "invalid storage record"}
		}
		return nil, &UploadRefError{Reason: ErrUploadMissing, UploadIDs: []string{u.ID}, Field: "id"}
	}
	return &UploadContent{Upload: *u, Reader: rc}, nil
}

// DeleteUpload removes an upload only when no saved draft, signature setting or
// unresolved attempt references it. Otherwise it returns *UploadInUseError.
func (s *Service) DeleteUpload(ctx context.Context, id string) error {
	if err := s.requireStore(); err != nil {
		return err
	}
	u, err := s.UploadInfo(ctx, id)
	if err != nil {
		return err
	}
	ref, err := s.referencedUploads(ctx)
	if err != nil {
		return err
	}
	if reason, ok := ref[u.ID]; ok {
		return &UploadInUseError{UploadID: u.ID, Reason: reason}
	}
	if err := s.requireFiles(); err != nil {
		return err
	}
	if err := s.files.Delete(u.StorageKey); err != nil && !errors.Is(err, files.ErrInvalidKey) {
		return xerr("delete upload file", err)
	}
	if err := s.store.Uploads().DeleteUpload(ctx, u.ID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("upload: %w", domain.ErrNotFound)
		}
		return err
	}
	return nil
}

// CleanupOrphans removes unreferenced uploads older than grace. Uploads still
// referenced by a saved draft, a global/mailbox signature setting or a
// pending/unknown/partial attempt are never removed. Uploads bound to an
// editable draft through their draft id are also retained. It returns the
// number removed.
func (s *Service) CleanupOrphans(ctx context.Context, grace time.Duration) (int, error) {
	if err := s.requireStore(); err != nil {
		return 0, err
	}
	if err := s.requireFiles(); err != nil {
		return 0, err
	}
	if grace < 0 {
		grace = 0
	}
	refs, err := s.referencedUploads(ctx)
	if err != nil {
		return 0, err
	}
	uploads, err := s.store.Uploads().ListAllUploads(ctx)
	if err != nil {
		return 0, err
	}
	now := s.currentTime()
	cutoff := now.Add(-grace)
	removed := 0
	for i := range uploads {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		u := uploads[i]
		if _, keep := refs[u.ID]; keep {
			continue
		}
		if u.DraftID != "" {
			d, derr := s.store.Drafts().GetDraft(ctx, u.DraftID)
			if derr == nil && d != nil && d.Status == StatusDraft {
				continue
			}
			if derr != nil && !errors.Is(derr, domain.ErrNotFound) {
				return removed, derr
			}
		}
		if !u.CreatedAt.IsZero() && !u.CreatedAt.Before(cutoff) {
			continue
		}
		if u.CreatedAt.IsZero() && grace > 0 {
			// Unknown age is treated as recent to stay conservative.
			continue
		}
		if err := s.files.Delete(u.StorageKey); err != nil && !errors.Is(err, files.ErrInvalidKey) {
			return removed, xerr("delete orphan file", err)
		}
		if err := s.store.Uploads().DeleteUpload(ctx, u.ID); err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				continue
			}
			return removed, err
		}
		removed++
	}
	return removed, nil
}

// referencedUploads scans saved drafts, signature settings and attempts that
// still need action, returning upload id -> reason ("draft", "signature",
// "attempt").
func (s *Service) referencedUploads(ctx context.Context) (map[string]string, error) {
	refs := make(map[string]string)
	mailboxes, err := s.store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return nil, err
	}
	for _, mb := range mailboxes {
		drafts, err := s.allDraftsForMailbox(ctx, mb.ID)
		if err != nil {
			return nil, err
		}
		for i := range drafts {
			d := &drafts[i]
			if d.Status != StatusDraft {
				continue
			}
			addRefs(refs, d.InlineUploadIDs, "draft")
			addRefs(refs, d.AttachmentIDs, "draft")
			for _, id := range htmlUploadIDs(d.BodyHTML) {
				if _, ok := refs[id]; !ok {
					refs[id] = "draft"
				}
			}
		}
	}

	// Signature settings: global effective plus every mailbox effective value
	// (mailbox overrides replace global in Effective; global is scanned too).
	sigScopes := []string{""}
	for _, mb := range mailboxes {
		sigScopes = append(sigScopes, mb.ID)
	}
	for _, scope := range sigScopes {
		cfg, err := s.signatureFor(ctx, scope)
		if err != nil {
			return nil, err
		}
		if cfg == nil {
			continue
		}
		addRefs(refs, cfg.InlineUploadIDs, "signature")
		for _, id := range htmlUploadIDs(cfg.HTML) {
			if _, ok := refs[id]; !ok {
				refs[id] = "signature"
			}
		}
	}

	// Unresolved attempts: pending, unknown and partial. A partial attempt can
	// still be retried for its failed recipients.
	attempts, err := s.store.Attempts().ListAttempts(ctx, domain.AttemptQuery{
		Statuses: []string{AttemptPending, AttemptUnknown, AttemptPartial},
		Limit:    100000,
	})
	if err != nil {
		return nil, err
	}
	// Also ask per mailbox when a store treats an empty mailbox filter strictly.
	for _, mb := range mailboxes {
		more, err := s.store.Attempts().ListAttempts(ctx, domain.AttemptQuery{
			MailboxID: mb.ID,
			Statuses:  []string{AttemptPending, AttemptUnknown, AttemptPartial},
			Limit:     100000,
		})
		if err != nil {
			return nil, err
		}
		attempts = append(attempts, more...)
	}
	for i := range attempts {
		a := &attempts[i]
		if a.Status != AttemptPending && a.Status != AttemptUnknown && a.Status != AttemptPartial {
			continue
		}
		addRefs(refs, a.FrozenUploadIDs, "attempt")
	}
	return refs, nil
}

func addRefs(refs map[string]string, ids []string, reason string) {
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, exists := refs[id]; !exists {
			refs[id] = reason
		}
	}
}

// signatureConfig mirrors the compose.signature JSON setting.
type signatureConfig struct {
	HTML            string   `json:"html"`
	Text            string   `json:"text"`
	InlineUploadIDs []string `json:"inlineUploadIds"`
}

// signatureFor loads the effective compose.signature setting for mailboxID
// ("" means global). It returns (nil, nil) when no signature is configured.
func (s *Service) signatureFor(ctx context.Context, mailboxID string) (*signatureConfig, error) {
	raw, err := s.settingEffective(ctx, mailboxID, settings.KeySignature)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var cfg signatureConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("invalid signature setting: %w", domain.ErrInvalid)
	}
	return &cfg, nil
}

// resolveUpload verifies that uploadID exists, belongs to mailboxID (own
// mailbox or a global inline asset), and has an intact stored file. requireInline
// additionally requires the upload to be an inline raster image.
func (s *Service) resolveUpload(ctx context.Context, mailboxID, uploadID string, requireInline bool, field string) (*domain.Upload, error) {
	u, err := s.store.Uploads().GetUpload(ctx, uploadID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, &UploadRefError{Reason: ErrUploadPending, UploadIDs: []string{uploadID}, Field: field, Detail: "upload has not been stored"}
		}
		return nil, err
	}
	if u.MailboxID != mailboxID {
		if !(u.MailboxID == GlobalMailbox && u.Inline) {
			return nil, &UploadRefError{Reason: ErrUploadNotOwned, UploadIDs: []string{uploadID}, Field: field, Detail: "upload belongs to another mailbox"}
		}
	}
	if requireInline {
		if !u.Inline {
			return nil, &UploadRefError{Reason: ErrUploadFailed, UploadIDs: []string{uploadID}, Field: field, Detail: "upload is not an inline image"}
		}
		if !isSafeInlineType(u.ContentType) {
			return nil, &UploadRefError{Reason: ErrUploadFailed, UploadIDs: []string{uploadID}, Field: field, Detail: "upload is not a validated raster image"}
		}
	}
	if err := s.requireFiles(); err != nil {
		return nil, err
	}
	rc, err := s.files.Open(u.StorageKey)
	if err != nil {
		if errors.Is(err, files.ErrInvalidKey) {
			return nil, &UploadRefError{Reason: ErrUploadFailed, UploadIDs: []string{uploadID}, Field: field, Detail: "invalid storage record"}
		}
		return nil, &UploadRefError{Reason: ErrUploadMissing, UploadIDs: []string{uploadID}, Field: field, Detail: "stored file is missing"}
	}
	_ = rc.Close()
	sz, serr := s.files.Size(u.StorageKey)
	if serr != nil {
		return nil, &UploadRefError{Reason: ErrUploadFailed, UploadIDs: []string{uploadID}, Field: field, Detail: "stored file is unreadable"}
	}
	if sz != u.Size {
		return nil, &UploadRefError{Reason: ErrUploadFailed, UploadIDs: []string{uploadID}, Field: field, Detail: "stored file size mismatch"}
	}
	return u, nil
}

// readUploadBytes reads a stored upload's bytes, enforcing its recorded size.
func (s *Service) readUploadBytes(u *domain.Upload) ([]byte, error) {
	if s.files == nil {
		return nil, fmt.Errorf("compose file storage unavailable: %w", domain.ErrUnavailable)
	}
	rc, err := s.files.Open(u.StorageKey)
	if err != nil {
		if errors.Is(err, files.ErrInvalidKey) {
			return nil, &UploadRefError{Reason: ErrUploadFailed, UploadIDs: []string{u.ID}, Detail: "invalid storage record"}
		}
		return nil, &UploadRefError{Reason: ErrUploadMissing, UploadIDs: []string{u.ID}, Detail: "stored file is missing"}
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, u.Size+1))
	if err != nil {
		return nil, xerr("read upload", err)
	}
	if int64(len(data)) != u.Size {
		return nil, &UploadRefError{Reason: ErrUploadFailed, UploadIDs: []string{u.ID}, Detail: "stored file size mismatch"}
	}
	return data, nil
}

// xerr wraps an internal error without exposing sensitive details in its
// message text while preserving errors.Is/As chains.
func xerr(op string, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%s: %w", op, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s: %w", op, context.DeadlineExceeded)
	case errors.Is(err, domain.ErrNotFound):
		return fmt.Errorf("%s: %w", op, domain.ErrNotFound)
	case errors.Is(err, domain.ErrConflict):
		return fmt.Errorf("%s: %w", op, domain.ErrConflict)
	case errors.Is(err, domain.ErrInvalid):
		return fmt.Errorf("%s: %w", op, domain.ErrInvalid)
	case errors.Is(err, domain.ErrTooLarge):
		return fmt.Errorf("%s: %w", op, domain.ErrTooLarge)
	case errors.Is(err, domain.ErrUnavailable):
		return fmt.Errorf("%s: %w", op, domain.ErrUnavailable)
	case errors.Is(err, files.ErrTooLarge):
		return fmt.Errorf("%s: %w", op, domain.ErrTooLarge)
	case errors.Is(err, files.ErrInvalidKey):
		return fmt.Errorf("%s: %w", op, domain.ErrInvalid)
	}
	return fmt.Errorf("%s failed: %w", op, err)
}
