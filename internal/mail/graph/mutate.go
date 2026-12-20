package graph

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"mail/internal/domain"
)

func graphMessagePath(id, suffix string) string {
	return "/me/messages/" + url.PathEscape(id) + suffix
}

type patchRequest struct {
	IsRead *bool       `json:"isRead,omitempty"`
	Flag   *flagUpdate `json:"flag,omitempty"`
}

type flagUpdate struct {
	FlagStatus string `json:"flagStatus"`
}

type moveRequest struct {
	DestinationID string `json:"destinationId"`
}

func boolPtr(v bool) *bool { return &v }

// Mutate applies read/flag changes with PATCH and folder moves with Graph's
// move action. Graph has no label operations; they return ErrUnsupported and
// permanent deletion is never performed.
func (p *Provider) Mutate(ctx context.Context, providerID string, m domain.Mutation) error {
	id := strings.TrimSpace(providerID)
	if id == "" {
		return fmt.Errorf("%w: graph message id is required", domain.ErrInvalid)
	}
	switch m.Op {
	case "read":
		return p.sendJSON(ctx, http.MethodPatch, graphMessagePath(id, ""), patchRequest{IsRead: boolPtr(true)}, nil)
	case "unread":
		return p.sendJSON(ctx, http.MethodPatch, graphMessagePath(id, ""), patchRequest{IsRead: boolPtr(false)}, nil)
	case "flag":
		return p.sendJSON(ctx, http.MethodPatch, graphMessagePath(id, ""), patchRequest{Flag: &flagUpdate{FlagStatus: "flagged"}}, nil)
	case "unflag":
		return p.sendJSON(ctx, http.MethodPatch, graphMessagePath(id, ""), patchRequest{Flag: &flagUpdate{FlagStatus: "notFlagged"}}, nil)
	case "archive":
		return p.sendJSON(ctx, http.MethodPost, graphMessagePath(id, "/move"), moveRequest{DestinationID: "archive"}, nil)
	case "trash":
		return p.sendJSON(ctx, http.MethodPost, graphMessagePath(id, "/move"), moveRequest{DestinationID: "deleteditems"}, nil)
	case "junk":
		return p.sendJSON(ctx, http.MethodPost, graphMessagePath(id, "/move"), moveRequest{DestinationID: "junkemail"}, nil)
	case "not_junk":
		return p.sendJSON(ctx, http.MethodPost, graphMessagePath(id, "/move"), moveRequest{DestinationID: "inbox"}, nil)
	case "move":
		if strings.TrimSpace(m.FolderID) == "" {
			return fmt.Errorf("%w: move requires a destination folder", domain.ErrInvalid)
		}
		dest, err := p.resolveFolderID(ctx, m.FolderID)
		if err != nil {
			return err
		}
		return p.sendJSON(ctx, http.MethodPost, graphMessagePath(id, "/move"), moveRequest{DestinationID: dest}, nil)
	case "add_label", "remove_label":
		return fmt.Errorf("%w: Microsoft Graph does not support labels", domain.ErrUnsupported)
	default:
		return fmt.Errorf("%w: unsupported graph mutation", domain.ErrInvalid)
	}
}

// FetchRaw downloads the original MIME content from /messages/{id}/$value. It
// never marks a message read.
func (p *Provider) FetchRaw(ctx context.Context, providerID string) ([]byte, error) {
	id := strings.TrimSpace(providerID)
	if id == "" {
		return nil, fmt.Errorf("%w: graph message id is required", domain.ErrInvalid)
	}
	_, _, body, err := p.doURLWithAccept(ctx, http.MethodGet, p.endpoint(graphMessagePath(id, "/$value"), nil),
		nil, "", "*/*", maxRawResponse)
	if err != nil {
		return nil, err
	}
	return body, nil
}

// FetchAttachment is unsupported at the API level; readers extract MIME parts
// from FetchRaw bytes with the shared parser.
func (p *Provider) FetchAttachment(ctx context.Context, providerID, partID string) ([]byte, string, error) {
	return nil, "", fmt.Errorf("%w: graph attachments are extracted from the raw message", domain.ErrUnsupported)
}
