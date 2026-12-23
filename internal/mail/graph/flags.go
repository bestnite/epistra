package graph

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"mail/internal/domain"
)

var _ domain.MessageFlagFetcher = (*Provider)(nil)

// FetchMessageFlagState reads the current read and flag state of one message.
// A message that no longer exists reports found=false without an error.
func (p *Provider) FetchMessageFlagState(ctx context.Context, providerID string) (domain.MessageFlagState, bool, error) {
	id := strings.TrimSpace(providerID)
	if id == "" {
		return domain.MessageFlagState{}, false, fmt.Errorf("%w: graph message id is required", domain.ErrInvalid)
	}
	q := url.Values{}
	q.Set("$select", "id,isRead,flag,parentFolderId")
	var m graphMessage
	if err := p.getJSON(ctx, graphMessagePath(id, ""), q, &m); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.MessageFlagState{}, false, nil
		}
		return domain.MessageFlagState{}, false, err
	}
	stateID := id
	if responseID := strings.TrimSpace(m.ID); responseID != "" {
		stateID = responseID
	}
	return domain.MessageFlagState{
		ProviderID: stateID,
		FolderID:   strings.TrimSpace(m.ParentFolderID),
		Unread:     !m.IsRead,
		Flagged:    m.Flag != nil && strings.EqualFold(strings.TrimSpace(m.Flag.FlagStatus), "flagged"),
	}, true, nil
}
