package graph

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"mail/internal/domain"
)

type headerDeltaCursor struct {
	DeltaLink string `json:"deltaLink"`
}

type graphDeltaResponse struct {
	Value     []graphMessage `json:"value"`
	NextLink  string         `json:"@odata.nextLink"`
	DeltaLink string         `json:"@odata.deltaLink"`
}

func parseHeaderDeltaCursor(raw json.RawMessage) headerDeltaCursor {
	var cursor headerDeltaCursor
	if len(raw) == 0 || string(raw) == "null" {
		return cursor
	}
	if err := json.Unmarshal(raw, &cursor); err != nil {
		return headerDeltaCursor{}
	}
	cursor.DeltaLink = strings.TrimSpace(cursor.DeltaLink)
	return cursor
}

// syncHeaderDelta maintains one folder's complete message list using Graph's
// per-folder delta stream. The initial request without a delta link enumerates
// every message; later requests replay additions, updates, moves and removals
// from the persisted delta link.
func (p *Provider) syncHeaderDelta(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	folderID, err := p.targetFolderForSync(ctx, req.FolderID)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	var nextURL string
	if strings.TrimSpace(req.PageToken) != "" {
		nextURL, err = p.validateLink(req.PageToken)
		if err != nil {
			return domain.SyncPageResult{}, err
		}
	} else if cursor := parseHeaderDeltaCursor(req.State); cursor.DeltaLink != "" {
		nextURL, err = p.validateLink(cursor.DeltaLink)
		if err != nil {
			return domain.SyncPageResult{NeedRebuild: true, RebuildReason: "invalid_delta_link", Done: true}, nil
		}
	} else {
		q := url.Values{}
		q.Set("$select", messageSelect)
		q.Set("$top", "50")
		nextURL = p.endpoint("/me/mailFolders/"+url.PathEscape(folderID)+"/messages/delta", q)
	}
	var resp graphDeltaResponse
	if err := p.getJSONURL(ctx, nextURL, &resp); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusGone || apiErr.StatusCode == http.StatusNotFound || strings.Contains(strings.ToLower(apiErr.Message), "resync")) {
			return domain.SyncPageResult{NeedRebuild: true, RebuildReason: "delta_expired", Done: true}, nil
		}
		return domain.SyncPageResult{}, err
	}
	seen := make(map[string]bool, len(resp.Value))
	events := make([]domain.SyncEvent, 0, len(resp.Value))
	for i := range resp.Value {
		m := &resp.Value[i]
		id := strings.TrimSpace(m.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if m.Removed != nil {
			events = append(events, domain.SyncEvent{
				Kind:       domain.SyncEventRemove,
				ProviderID: id,
				FolderIDs:  []string{folderID},
				Reason:     "delta_removed",
			})
			continue
		}
		meta, ok := p.toMessageMeta(m, folderID)
		partial := strings.TrimSpace(m.ReceivedDateTime) == "" ||
			(m.From == nil && strings.TrimSpace(m.Subject) == "" &&
				strings.TrimSpace(m.ConversationID) == "" && len(m.InternetMessageHeaders) == 0)
		if !ok || partial {
			// A delta update can carry only the changed properties. Fetch the
			// selected message instead of upserting incomplete metadata.
			q := url.Values{}
			q.Set("$select", messageSelect)
			var fetched graphMessage
			if err := p.getJSON(ctx, graphMessagePath(id, ""), q, &fetched); err != nil {
				return domain.SyncPageResult{}, err
			}
			meta, ok = p.toMessageMeta(&fetched, folderID)
		}
		if !ok {
			continue
		}
		events = append(events, domain.SyncEvent{
			Kind:    domain.SyncEventUpdate,
			Message: meta,
			Reason:  "delta",
		})
	}
	next := strings.TrimSpace(resp.NextLink)
	res := domain.SyncPageResult{
		Events:        events,
		NextPageToken: next,
		Done:          next == "",
	}
	if res.Done {
		deltaLink := strings.TrimSpace(resp.DeltaLink)
		if deltaLink == "" {
			return domain.SyncPageResult{}, domain.Errorf(domain.ErrUnavailable, "graph delta response omitted deltaLink")
		}
		if _, err := p.validateLink(deltaLink); err != nil {
			return domain.SyncPageResult{}, err
		}
		raw, merr := json.Marshal(headerDeltaCursor{DeltaLink: deltaLink})
		if merr != nil {
			return domain.SyncPageResult{}, merr
		}
		res.CompletedCursor = raw
	}
	return res, nil
}
