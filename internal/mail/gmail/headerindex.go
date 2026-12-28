package gmail

import (
	"context"
	"net/url"
	"strconv"
	"strings"

	"mail/internal/domain"
)

// syncHeaderBaseline enumerates the whole mailbox once with no label filter.
// Each message carries its complete label membership and raw headers, so
// every folder's metadata is populated without repeating metadata GETs per
// label.
func (p *Provider) syncHeaderBaseline(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	boundary, ok := parseHistoryCursor(req.State)
	if !ok {
		raw, err := p.CaptureBoundary(ctx, "")
		if err != nil {
			return domain.SyncPageResult{}, err
		}
		boundary, ok = parseHistoryCursor(raw)
		if !ok {
			return domain.SyncPageResult{}, domain.Errorf(domain.ErrUnavailable, "gmail boundary is invalid")
		}
	}
	limit := clampLimit(req.Limit, 50, 100)
	q := url.Values{}
	q.Set("maxResults", strconv.Itoa(limit))
	if req.PageToken != "" {
		q.Set("pageToken", req.PageToken)
	}
	var list messagesListResponse
	if err := p.doGETJSON(ctx, "/users/me/messages", q, &list); err != nil {
		return domain.SyncPageResult{}, err
	}
	ids := make([]string, 0, len(list.Messages))
	for _, ref := range list.Messages {
		if id := strings.TrimSpace(ref.ID); id != "" {
			ids = append(ids, id)
			if len(ids) >= limit {
				break
			}
		}
	}
	metas, err := p.fetchSyncMetadata(ctx, ids)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	events := make([]domain.SyncEvent, 0, len(ids))
	for _, id := range ids {
		if meta := metas[id]; meta != nil {
			events = append(events, domain.SyncEvent{Kind: domain.SyncEventBaseline, Message: meta})
		}
	}
	res := domain.SyncPageResult{
		Events:        events,
		NextPageToken: list.NextPageToken,
		Done:          list.NextPageToken == "",
	}
	if res.Done {
		res.CompletedCursor = marshalHistoryCursor(boundary.HistoryID)
	}
	return res, nil
}

// syncHeaderIncremental replays Gmail history across all labels. Unlike the
// Inbox stream it reports every label membership change, so the local folder
// index stays aligned with moves, label edits and permanent deletions.
func (p *Provider) syncHeaderIncremental(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	cursor, ok := parseHistoryCursor(req.State)
	if !ok {
		return domain.SyncPageResult{NeedRebuild: true, RebuildReason: "invalid_cursor", Done: true}, nil
	}
	q := url.Values{}
	q.Set("startHistoryId", cursor.HistoryID)
	q.Set("maxResults", "100")
	for _, typ := range []string{"messageAdded", "messageDeleted", "labelAdded", "labelRemoved"} {
		q.Add("historyTypes", typ)
	}
	if req.PageToken != "" {
		q.Set("pageToken", req.PageToken)
	}
	var resp historyResponse
	if err := p.doGETJSON(ctx, "/users/me/history", q, &resp); err != nil {
		if isHistoryExpired(err) {
			return domain.SyncPageResult{NeedRebuild: true, RebuildReason: "history_expired", Done: true}, nil
		}
		return domain.SyncPageResult{}, err
	}
	pageMax := ""
	order := make([]string, 0)
	seen := map[string]bool{}
	changed := map[string]string{}
	deleted := map[string]bool{}
	touch := func(id, reason string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if !seen[id] && len(order) < maxHistoryTrackedIDs {
			seen[id] = true
			order = append(order, id)
		}
		if reason != "message_deleted" {
			if _, exists := changed[id]; !exists {
				changed[id] = reason
			}
		}
	}
	for _, entry := range resp.History {
		if id := strings.TrimSpace(string(entry.ID)); id != "" {
			pageMax = maxHistoryID(pageMax, id)
		}
		for _, added := range entry.MessagesAdded {
			touch(messageID(added.Message), "message_added")
		}
		for _, added := range entry.LabelsAdded {
			touch(messageID(added.Message), "label_added")
		}
		for _, removed := range entry.LabelsRemoved {
			touch(messageID(removed.Message), "label_removed")
		}
		for _, changedMsg := range entry.Messages {
			touch(messageID(changedMsg), "message_changed")
		}
		for _, deletedMsg := range entry.MessagesDeleted {
			id := messageID(deletedMsg.Message)
			if id == "" {
				continue
			}
			deleted[id] = true
			delete(changed, id)
			touch(id, "message_deleted")
		}
	}
	metaIDs := make([]string, 0, len(changed))
	for _, id := range order {
		if deleted[id] {
			continue
		}
		if _, ok := changed[id]; ok {
			metaIDs = append(metaIDs, id)
		}
	}
	metas, err := p.fetchSyncMetadata(ctx, metaIDs)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	events := make([]domain.SyncEvent, 0, len(order))
	for _, id := range order {
		if deleted[id] {
			events = append(events, domain.SyncEvent{
				Kind:       domain.SyncEventRemove,
				ProviderID: id,
				Reason:     "message_deleted",
			})
			continue
		}
		reason, ok := changed[id]
		if !ok {
			continue
		}
		meta := metas[id]
		if meta == nil {
			// Deleted between the history page and the metadata request.
			events = append(events, domain.SyncEvent{
				Kind:       domain.SyncEventRemove,
				ProviderID: id,
				Reason:     "vanished",
			})
			continue
		}
		events = append(events, domain.SyncEvent{
			Kind:    domain.SyncEventUpdate,
			Message: meta,
			Reason:  reason,
		})
	}
	res := domain.SyncPageResult{
		Events:        events,
		NextPageToken: resp.NextPageToken,
		Done:          resp.NextPageToken == "",
	}
	if res.Done {
		completed := maxHistoryID(cursor.HistoryID, pageMax)
		if pageMax == "" && req.PageToken != "" {
			if current := strings.TrimSpace(string(resp.HistoryID)); current != "" {
				completed = maxHistoryID(completed, current)
			}
		}
		res.CompletedCursor = marshalHistoryCursor(completed)
	}
	return res, nil
}
