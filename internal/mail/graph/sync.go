package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"mail/internal/domain"
)

type scanCursor struct {
	ScanStart string `json:"scanStart"`
}

func parseScanCursor(raw json.RawMessage) (time.Time, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return time.Time{}, false
	}
	var c scanCursor
	if err := json.Unmarshal(trimmed, &c); err != nil {
		return time.Time{}, false
	}
	s := strings.TrimSpace(c.ScanStart)
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.IsZero() {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func marshalScanCursor(t time.Time) json.RawMessage {
	raw, _ := json.Marshal(scanCursor{ScanStart: t.UTC().Format(time.RFC3339Nano)})
	return raw
}

func clampLimit(v, def, max int) int {
	if v <= 0 {
		v = def
	}
	if v > max {
		v = max
	}
	if v < 1 {
		v = 1
	}
	return v
}

// CaptureBoundary records the scan start watermark before a baseline listing.
func (p *Provider) CaptureBoundary(ctx context.Context, folderID string) (json.RawMessage, error) {
	return marshalScanCursor(p.now()), nil
}

// SyncPage implements Graph baseline listing and the received-time window
// scan with overlap. Graph has no delivery events, so every message in the
// window is emitted as an arrival candidate for the engine's ledger heuristic.
func (p *Provider) SyncPage(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	var (
		res domain.SyncPageResult
		err error
	)
	if req.Scope == domain.SyncScopeHeaders {
		res, err = p.syncHeaderDelta(ctx, req)
	} else if req.Baseline {
		res, err = p.syncBaseline(ctx, req)
	} else {
		res, err = p.syncIncremental(ctx, req)
	}
	if err == nil && len(res.Events) > 0 {
		p.invalidateFolderCache()
	}
	return res, err
}

func (p *Provider) targetFolderForSync(ctx context.Context, folderID string) (string, error) {
	folderID = strings.TrimSpace(folderID)
	if folderID != "" {
		return folderID, nil
	}
	return p.resolveInbox(ctx)
}

func (p *Provider) graphMessagesURL(folderID, pageToken string, query url.Values) (string, error) {
	if strings.TrimSpace(pageToken) != "" {
		return p.validateLink(pageToken)
	}
	path := "/me/mailFolders/" + url.PathEscape(folderID) + "/messages"
	return p.endpoint(path, query), nil
}

func (p *Provider) syncBaseline(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	folderID, err := p.targetFolderForSync(ctx, req.FolderID)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	boundary := bytes.TrimSpace(req.State)
	if len(boundary) == 0 || string(boundary) == "null" {
		boundary = marshalScanCursor(p.now())
	} else {
		boundary = append(json.RawMessage(nil), boundary...)
	}
	q := url.Values{}
	q.Set("$orderby", "receivedDateTime desc")
	q.Set("$top", "50")
	q.Set("$select", messageSelect)
	fullURL, err := p.graphMessagesURL(folderID, req.PageToken, q)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	var resp graphListResponse
	if err := p.getJSONURL(ctx, fullURL, &resp); err != nil {
		return domain.SyncPageResult{}, err
	}
	seen := make(map[string]bool, len(resp.Value))
	events := make([]domain.SyncEvent, 0, len(resp.Value))
	for i := range resp.Value {
		m := &resp.Value[i]
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		meta, ok := p.toMessageMeta(m, folderID)
		if !ok {
			continue
		}
		events = append(events, domain.SyncEvent{Kind: domain.SyncEventBaseline, Message: meta})
	}
	next := strings.TrimSpace(resp.NextLink)
	res := domain.SyncPageResult{
		Events:        events,
		NextPageToken: next,
		Done:          next == "",
	}
	if res.Done {
		res.CompletedCursor = boundary
	}
	return res, nil
}

func (p *Provider) syncIncremental(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	scanStart, ok := parseScanCursor(req.State)
	if !ok {
		return domain.SyncPageResult{NeedRebuild: true, RebuildReason: "invalid_cursor"}, nil
	}
	folderID, err := p.targetFolderForSync(ctx, req.FolderID)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	overlap := req.Overlap
	if overlap < 0 {
		overlap = 0
	}
	windowStart := scanStart.Add(-overlap)
	q := url.Values{}
	q.Set("$filter", "receivedDateTime ge "+windowStart.UTC().Format(time.RFC3339Nano))
	q.Set("$orderby", "receivedDateTime desc")
	q.Set("$top", "50")
	q.Set("$select", messageSelect)
	fullURL, err := p.graphMessagesURL(folderID, req.PageToken, q)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	var resp graphListResponse
	if err := p.getJSONURL(ctx, fullURL, &resp); err != nil {
		return domain.SyncPageResult{}, err
	}
	seen := make(map[string]bool, len(resp.Value))
	events := make([]domain.SyncEvent, 0, len(resp.Value))
	for i := range resp.Value {
		m := &resp.Value[i]
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		meta, ok := p.toMessageMeta(m, folderID)
		if !ok {
			continue
		}
		if meta.ReceivedAt.Before(windowStart) {
			continue
		}
		events = append(events, domain.SyncEvent{
			Kind:    domain.SyncEventArrival,
			Message: meta,
			Reason:  "received_window",
		})
	}
	next := strings.TrimSpace(resp.NextLink)
	res := domain.SyncPageResult{
		Events:        events,
		NextPageToken: next,
		Done:          next == "",
	}
	if res.Done {
		cursorTime := req.Now
		if cursorTime.IsZero() {
			cursorTime = p.now()
		}
		res.CompletedCursor = marshalScanCursor(cursorTime)
	}
	return res, nil
}

// ListFolderPage lists messages in one folder newest-first using immutable IDs.
// It only issues GET requests and never changes read state.
func (p *Provider) ListFolderPage(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
	return p.listFolderPage(ctx, folderID, pageToken, limit, time.Time{})
}

// ListArchivePage lists one folder for the history download and applies a
// server-side receivedDateTime bound when since is non-zero.
func (p *Provider) ListArchivePage(ctx context.Context, folderID, pageToken string, limit int, since time.Time) (domain.MessagePage, error) {
	return p.listFolderPage(ctx, folderID, pageToken, limit, since)
}

func (p *Provider) listFolderPage(ctx context.Context, folderID, pageToken string, limit int, since time.Time) (domain.MessagePage, error) {
	resolved, err := p.targetFolderForSync(ctx, folderID)
	if err != nil {
		return domain.MessagePage{}, err
	}
	limit = clampLimit(limit, 25, 100)
	q := url.Values{}
	q.Set("$orderby", "receivedDateTime desc")
	q.Set("$top", strconv.Itoa(limit))
	q.Set("$select", messageSelect)
	if !since.IsZero() {
		q.Set("$filter", "receivedDateTime ge "+since.UTC().Format(time.RFC3339))
	}
	fullURL, err := p.graphMessagesURL(resolved, pageToken, q)
	if err != nil {
		return domain.MessagePage{}, err
	}
	var resp graphListResponse
	if err := p.getJSONURL(ctx, fullURL, &resp); err != nil {
		return domain.MessagePage{}, err
	}
	seen := make(map[string]bool, len(resp.Value))
	messages := make([]domain.MessageMeta, 0, len(resp.Value))
	for i := range resp.Value {
		m := &resp.Value[i]
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		meta, ok := p.toMessageMeta(m, resolved)
		if !ok {
			continue
		}
		messages = append(messages, *meta)
	}
	return domain.MessagePage{
		Messages:      messages,
		NextPageToken: strings.TrimSpace(resp.NextLink),
		CountsKnown:   false,
	}, nil
}

// ListOlder lists messages at or before q.Before newest-first using a
// receivedDateTime filter and follows Graph next links until the requested
// limit is satisfied or the folder has no older matches.
func (p *Provider) ListOlder(ctx context.Context, q domain.ListOlderQuery) (domain.OlderPage, error) {
	resolved, err := p.targetFolderForSync(ctx, q.FolderID)
	if err != nil {
		return domain.OlderPage{}, err
	}
	limit := clampLimit(q.Limit, 25, 100)
	clauses := make([]string, 0, 3)
	if !q.Before.IsZero() {
		clauses = append(clauses, "receivedDateTime le "+q.Before.UTC().Format(time.RFC3339Nano))
	}
	if q.UnreadOnly {
		clauses = append(clauses, "isRead eq false")
	}
	if q.FlaggedOnly {
		clauses = append(clauses, "flag/flagStatus eq 'flagged'")
	}
	query := url.Values{}
	query.Set("$orderby", "receivedDateTime desc")
	query.Set("$select", messageSelect)
	query.Set("$top", strconv.Itoa(limit+1))
	if len(clauses) > 0 {
		query.Set("$filter", strings.Join(clauses, " and "))
	}
	messages := make([]domain.MessageMeta, 0, limit)
	seen := make(map[string]bool)
	hasMore := false
	nextLink := ""
	for pages := 0; pages < 20 && !hasMore; pages++ {
		fullURL, err := p.graphMessagesURL(resolved, nextLink, query)
		if err != nil {
			return domain.OlderPage{}, err
		}
		var resp graphListResponse
		if err := p.getJSONURL(ctx, fullURL, &resp); err != nil {
			return domain.OlderPage{}, err
		}
		for i := range resp.Value {
			m := &resp.Value[i]
			id := strings.TrimSpace(m.ID)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			meta, ok := p.toMessageMeta(m, resolved)
			if !ok {
				continue
			}
			if !q.Before.IsZero() && meta.ReceivedAt.After(q.Before) {
				continue
			}
			if q.UnreadOnly && !meta.Unread {
				continue
			}
			if q.FlaggedOnly && !meta.Flagged {
				continue
			}
			if len(messages) >= limit {
				hasMore = true
				break
			}
			messages = append(messages, *meta)
		}
		if hasMore {
			break
		}
		nextLink = strings.TrimSpace(resp.NextLink)
		if nextLink == "" {
			break
		}
	}
	if nextLink != "" {
		// The bounded page walk stopped while Graph still offers a next link.
		hasMore = true
	}
	sort.SliceStable(messages, func(i, j int) bool {
		if messages[i].ReceivedAt.Equal(messages[j].ReceivedAt) {
			return messages[i].ProviderID > messages[j].ProviderID
		}
		return messages[i].ReceivedAt.After(messages[j].ReceivedAt)
	})
	return domain.OlderPage{Messages: messages, HasMore: hasMore}, nil
}
