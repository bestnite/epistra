package gmail

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"

	"mail/internal/domain"
)

func gmailMessagePath(id, suffix string) string {
	return "/users/me/messages/" + url.PathEscape(id) + suffix
}

type modifyRequest struct {
	AddLabelIDs    []string `json:"addLabelIds,omitempty"`
	RemoveLabelIDs []string `json:"removeLabelIds,omitempty"`
}

// Mutate applies a single message operation through Gmail label changes or the
// dedicated trash endpoint. Permanent deletion is never attempted.
func (p *Provider) Mutate(ctx context.Context, providerID string, m domain.Mutation) error {
	id := strings.TrimSpace(providerID)
	if id == "" {
		return fmt.Errorf("%w: gmail message id is required", domain.ErrInvalid)
	}
	folderID := strings.TrimSpace(m.FolderID)
	switch m.Op {
	case "trash":
		return p.doPOSTJSON(ctx, gmailMessagePath(id, "/trash"), nil, nil, nil)
	case "read":
		return p.doPOSTJSON(ctx, gmailMessagePath(id, "/modify"), nil, modifyRequest{RemoveLabelIDs: []string{"UNREAD"}}, nil)
	case "unread":
		return p.doPOSTJSON(ctx, gmailMessagePath(id, "/modify"), nil, modifyRequest{AddLabelIDs: []string{"UNREAD"}}, nil)
	case "flag":
		return p.doPOSTJSON(ctx, gmailMessagePath(id, "/modify"), nil, modifyRequest{AddLabelIDs: []string{"STARRED"}}, nil)
	case "unflag":
		return p.doPOSTJSON(ctx, gmailMessagePath(id, "/modify"), nil, modifyRequest{RemoveLabelIDs: []string{"STARRED"}}, nil)
	case "archive":
		return p.doPOSTJSON(ctx, gmailMessagePath(id, "/modify"), nil, modifyRequest{RemoveLabelIDs: []string{"INBOX"}}, nil)
	case "junk":
		return p.doPOSTJSON(ctx, gmailMessagePath(id, "/modify"), nil, modifyRequest{AddLabelIDs: []string{"SPAM"}, RemoveLabelIDs: []string{"INBOX"}}, nil)
	case "not_junk":
		return p.doPOSTJSON(ctx, gmailMessagePath(id, "/modify"), nil, modifyRequest{AddLabelIDs: []string{"INBOX"}, RemoveLabelIDs: []string{"SPAM"}}, nil)
	case "move":
		if folderID == "" {
			return fmt.Errorf("%w: move requires a destination folder", domain.ErrInvalid)
		}
		req := modifyRequest{AddLabelIDs: []string{folderID}}
		if folderID != "INBOX" {
			req.RemoveLabelIDs = []string{"INBOX"}
		}
		return p.doPOSTJSON(ctx, gmailMessagePath(id, "/modify"), nil, req, nil)
	case "add_label":
		if folderID == "" {
			return fmt.Errorf("%w: add_label requires a label id", domain.ErrInvalid)
		}
		return p.doPOSTJSON(ctx, gmailMessagePath(id, "/modify"), nil, modifyRequest{AddLabelIDs: []string{folderID}}, nil)
	case "remove_label":
		if folderID == "" {
			return fmt.Errorf("%w: remove_label requires a label id", domain.ErrInvalid)
		}
		return p.doPOSTJSON(ctx, gmailMessagePath(id, "/modify"), nil, modifyRequest{RemoveLabelIDs: []string{folderID}}, nil)
	default:
		return fmt.Errorf("%w: unsupported gmail mutation", domain.ErrInvalid)
	}
}

// FetchRaw returns the original RFC 5322 bytes via format=raw. It never marks
// a message read.
func (p *Provider) FetchRaw(ctx context.Context, providerID string) ([]byte, error) {
	id := strings.TrimSpace(providerID)
	if id == "" {
		return nil, fmt.Errorf("%w: gmail message id is required", domain.ErrInvalid)
	}
	q := url.Values{}
	q.Set("format", "raw")
	var m gmailMessage
	if err := p.doGETJSON(ctx, gmailMessagePath(id, ""), q, &m); err != nil {
		return nil, err
	}
	encoded := strings.TrimSpace(m.Raw)
	if encoded == "" {
		return nil, fmt.Errorf("%w: gmail returned no raw message content", domain.ErrUnavailable)
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(encoded)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: gmail returned invalid raw message encoding", domain.ErrUnavailable)
	}
	if len(raw) > maxDecodedRaw {
		return nil, fmt.Errorf("%w: gmail message exceeds the raw download limit", domain.ErrTooLarge)
	}
	return raw, nil
}

// FetchAttachment is unsupported at the API level; readers extract MIME parts
// from FetchRaw bytes with the shared parser.
func (p *Provider) FetchAttachment(ctx context.Context, providerID, partID string) ([]byte, string, error) {
	return nil, "", fmt.Errorf("%w: gmail attachments are extracted from the raw message", domain.ErrUnsupported)
}
