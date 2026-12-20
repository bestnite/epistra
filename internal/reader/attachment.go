package reader

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"mail/internal/domain"
	"mail/internal/mimeparse"
)

// mergeOmittedAttachments appends provider attachment metadata that has no
// MIME part in raw. Public PartIDs stay short and URL-safe; the provider ref
// remains private to the cache and is only used for on-demand retrieval.
func mergeOmittedAttachments(parsed []Attachment, omitted []domain.AttachmentInfo) ([]Attachment, []persistedAttachment, map[string]string) {
	out := append([]Attachment{}, parsed...)
	extra := make([]persistedAttachment, 0, len(omitted))
	refs := make(map[string]string, len(omitted))
	for i, att := range omitted {
		partID := fmt.Sprintf("c%d", i+1)
		out = append(out, Attachment{
			PartID: partID, Filename: att.Filename, ContentType: att.ContentType,
			Size: att.Size, Inline: att.Inline,
		})
		extra = append(extra, persistedAttachment{
			PartID: partID, Ref: att.Ref, Filename: att.Filename,
			ContentType: att.ContentType, Size: att.Size, Inline: att.Inline,
		})
		if att.Ref != "" {
			refs[partID] = att.Ref
		}
	}
	return out, extra, refs
}

// Attachment returns one attachment's bytes, media type and filename. Full
// raw cache entries extract the MIME part locally; body-only entries call the
// provider's per-part fetch with the private reference captured at prefetch.
func (s *Service) Attachment(ctx context.Context, messageID, partID string) ([]byte, string, string, error) {
	lm, err := s.loadMessage(ctx, messageID)
	if err != nil {
		return nil, "", "", err
	}
	var found *Attachment
	for i := range lm.attachments {
		if lm.attachments[i].PartID == partID {
			found = &lm.attachments[i]
			break
		}
	}
	if found == nil {
		return nil, "", "", domain.Errorf(domain.ErrNotFound, "attachment not found")
	}
	if ref := lm.attachmentRefs[partID]; ref != "" {
		prov, perr := s.cfg.Providers.ForMailbox(ctx, lm.mailbox)
		if perr != nil || prov == nil {
			return nil, "", "", unavailable("mail provider unavailable")
		}
		data, contentType, ferr := prov.FetchAttachment(ctx, lm.providerID, ref)
		_ = prov.Close()
		if ferr != nil {
			if errors.Is(ferr, domain.ErrNotFound) {
				return nil, "", "", domain.Errorf(domain.ErrNotFound, "attachment not found")
			}
			if errors.Is(ferr, domain.ErrTooLarge) {
				return nil, "", "", domain.Errorf(domain.ErrTooLarge, "attachment is too large")
			}
			if errors.Is(ferr, domain.ErrUnsupported) {
				return nil, "", "", unavailable("attachment fetch is unsupported")
			}
			return nil, "", "", unavailable("attachment fetch failed")
		}
		if int64(len(data)) > s.maxRawBytes {
			return nil, "", "", domain.Errorf(domain.ErrTooLarge, "attachment is too large")
		}
		if strings.TrimSpace(contentType) == "" {
			contentType = found.ContentType
		}
		filename := found.Filename
		if filename == "" {
			filename = "attachment"
		}
		return data, contentType, filename, nil
	}
	opts := mimeparse.DefaultOptions()
	opts.MaxRawBytes = s.maxRawBytes
	data, contentType, filename, _, err := mimeparse.PartBytesWithOptions(lm.raw, partID, opts)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, "", "", domain.Errorf(domain.ErrNotFound, "attachment not found")
		}
		if errors.Is(err, domain.ErrTooLarge) {
			return nil, "", "", domain.Errorf(domain.ErrTooLarge, "attachment is too large")
		}
		return nil, "", "", domain.Errorf(domain.ErrInvalid, "attachment is invalid")
	}
	return data, contentType, filename, nil
}
