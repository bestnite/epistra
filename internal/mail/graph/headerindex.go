package graph

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"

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

const deltaBackfillConcurrency = 4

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
	type deltaSlot struct {
		remove     bool
		providerID string
		id         string
		meta       *domain.MessageMeta
	}
	seen := make(map[string]bool, len(resp.Value))
	slots := make([]deltaSlot, 0, len(resp.Value))
	pending := make([]int, 0)
	for i := range resp.Value {
		m := &resp.Value[i]
		id := strings.TrimSpace(m.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if m.Removed != nil {
			slots = append(slots, deltaSlot{remove: true, providerID: id})
			continue
		}
		meta, ok := p.toMessageMeta(m, folderID)
		partial := strings.TrimSpace(m.ReceivedDateTime) == "" ||
			(m.From == nil && strings.TrimSpace(m.Subject) == "" &&
				strings.TrimSpace(m.ConversationID) == "" && len(m.InternetMessageHeaders) == 0)
		if !ok || partial {
			// A delta update can carry only the changed properties. Fetch the
			// selected message instead of upserting incomplete metadata.
			pending = append(pending, len(slots))
			slots = append(slots, deltaSlot{id: id})
			continue
		}
		slots = append(slots, deltaSlot{id: id, meta: meta})
	}
	if len(pending) > 0 {
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		sem := make(chan struct{}, deltaBackfillConcurrency)
		var wg sync.WaitGroup
		var failOnce sync.Once
		var firstErr error
		fail := func(err error) {
			failOnce.Do(func() {
				firstErr = err
				cancel()
			})
		}
		for _, idx := range pending {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-cctx.Done():
					return
				}
				defer func() { <-sem }()
				q := url.Values{}
				q.Set("$select", messageSelect)
				var fetched graphMessage
				if err := p.getJSON(cctx, graphMessagePath(slots[idx].id, ""), q, &fetched); err != nil {
					fail(err)
					return
				}
				meta, ok := p.toMessageMeta(&fetched, folderID)
				if !ok {
					return
				}
				slots[idx].meta = meta
			}(idx)
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return domain.SyncPageResult{}, err
		}
		if firstErr != nil {
			return domain.SyncPageResult{}, firstErr
		}
	}
	events := make([]domain.SyncEvent, 0, len(slots))
	for _, slot := range slots {
		if slot.remove {
			events = append(events, domain.SyncEvent{
				Kind:       domain.SyncEventRemove,
				ProviderID: slot.providerID,
				FolderIDs:  []string{folderID},
				Reason:     "delta_removed",
			})
			continue
		}
		if slot.meta == nil {
			continue
		}
		events = append(events, domain.SyncEvent{
			Kind:    domain.SyncEventUpdate,
			Message: slot.meta,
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
