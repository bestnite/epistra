package gmail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mail/internal/domain"
)

type historyCursor struct {
	HistoryID string `json:"historyId"`
}

type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		*f = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	if len(trimmed) > 0 && (trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9')) {
		*f = flexString(string(trimmed))
		return nil
	}
	return errors.New("invalid string value")
}

func parseHistoryCursor(raw json.RawMessage) (historyCursor, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return historyCursor{}, false
	}
	var c struct {
		HistoryID flexString `json:"historyId"`
	}
	if err := json.Unmarshal(trimmed, &c); err != nil {
		return historyCursor{}, false
	}
	id := strings.TrimSpace(string(c.HistoryID))
	if id == "" || strings.ContainsAny(id, " \t\r\n") {
		return historyCursor{}, false
	}
	return historyCursor{HistoryID: id}, true
}

func marshalHistoryCursor(id string) json.RawMessage {
	raw, _ := json.Marshal(historyCursor{HistoryID: id})
	return raw
}

func maxHistoryID(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	ai, aerr := strconv.ParseUint(a, 10, 64)
	bi, berr := strconv.ParseUint(b, 10, 64)
	if aerr == nil && berr == nil {
		if ai >= bi {
			return a
		}
		return b
	}
	if a >= b {
		return a
	}
	return b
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

func folderOrInbox(folderID string) string {
	folderID = strings.TrimSpace(folderID)
	if folderID == "" {
		return "INBOX"
	}
	return folderID
}

// CaptureBoundary records the mailbox profile history ID before a baseline
// listing so later history replay covers changes during the snapshot.
func (p *Provider) CaptureBoundary(ctx context.Context, folderID string) (json.RawMessage, error) {
	var profile profileResponse
	if err := p.doGETJSON(ctx, "/users/me/profile", nil, &profile); err != nil {
		return nil, err
	}
	if strings.TrimSpace(profile.HistoryID) == "" {
		return nil, domain.Errorf(domain.ErrUnavailable, "gmail profile omitted historyId")
	}
	return marshalHistoryCursor(profile.HistoryID), nil
}

// SyncPage implements the baseline snapshot and Gmail history replay streams.
func (p *Provider) SyncPage(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	if req.Scope == domain.SyncScopeHeaders {
		if req.Baseline {
			return p.syncHeaderBaseline(ctx, req)
		}
		return p.syncHeaderIncremental(ctx, req)
	}
	folderID := folderOrInbox(req.FolderID)
	if req.Baseline {
		return p.syncBaseline(ctx, req, folderID)
	}
	return p.syncIncremental(ctx, req)
}

func (p *Provider) syncBaseline(ctx context.Context, req domain.SyncPageRequest, folderID string) (domain.SyncPageResult, error) {
	boundary, ok := parseHistoryCursor(req.State)
	if !ok {
		raw, err := p.CaptureBoundary(ctx, folderID)
		if err != nil {
			return domain.SyncPageResult{}, err
		}
		boundary, ok = parseHistoryCursor(raw)
		if !ok {
			return domain.SyncPageResult{}, domain.Errorf(domain.ErrUnavailable, "gmail boundary is invalid")
		}
	}
	// A baseline page resolves metadata for every listed message inside the
	// scheduler's per-page timeout. Cap the page so bounded concurrent
	// metadata fetches stay comfortably within that budget.
	limit := clampLimit(req.Limit, 50, 50)
	q := url.Values{}
	q.Set("labelIds", folderID)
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

type historyMessage struct {
	ID       flexString `json:"id"`
	ThreadID string     `json:"threadId"`
	LabelIDs []string   `json:"labelIds"`
}

type historyLabelChange struct {
	Message  historyMessage `json:"message"`
	LabelIDs []string       `json:"labelIds"`
}

type historyEntry struct {
	ID            flexString `json:"id"`
	Messages      []historyMessage
	MessagesAdded []struct {
		Message historyMessage `json:"message"`
	} `json:"messagesAdded"`
	MessagesDeleted []struct {
		Message historyMessage `json:"message"`
	} `json:"messagesDeleted"`
	LabelsAdded   []historyLabelChange `json:"labelsAdded"`
	LabelsRemoved []historyLabelChange `json:"labelsRemoved"`
}

type historyResponse struct {
	History       []historyEntry `json:"history"`
	NextPageToken string         `json:"nextPageToken"`
	HistoryID     flexString     `json:"historyId"`
}

type historyTracker struct {
	order       []string
	seen        map[string]bool
	arrival     map[string]string
	verifyInbox map[string]bool
	remove      map[string]string
	update      map[string]string
}

func newHistoryTracker() *historyTracker {
	return &historyTracker{
		seen:        make(map[string]bool),
		arrival:     make(map[string]string),
		verifyInbox: make(map[string]bool),
		remove:      make(map[string]string),
		update:      make(map[string]string),
	}
}

func (t *historyTracker) touch(id string) {
	if id == "" || t.seen[id] || len(t.order) >= maxHistoryTrackedIDs {
		return
	}
	t.seen[id] = true
	t.order = append(t.order, id)
}

func (t *historyTracker) addArrival(id, reason string, verify bool) {
	if id == "" {
		return
	}
	t.touch(id)
	if _, ok := t.arrival[id]; !ok {
		t.arrival[id] = reason
	}
	if verify {
		t.verifyInbox[id] = true
	}
}

func (t *historyTracker) addRemove(id, reason string) {
	if id == "" {
		return
	}
	t.touch(id)
	if _, ok := t.remove[id]; !ok {
		t.remove[id] = reason
	}
}

func (t *historyTracker) addUpdate(id, reason string) {
	if id == "" {
		return
	}
	t.touch(id)
	if _, ok := t.update[id]; !ok {
		t.update[id] = reason
	}
}

func messageID(m historyMessage) string { return strings.TrimSpace(string(m.ID)) }

func isHistoryExpired(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusGone {
		return true
	}
	msg := strings.ToLower(apiErr.Message)
	return strings.Contains(msg, "history") && (strings.Contains(msg, "too old") || strings.Contains(msg, "expired"))
}

func (p *Provider) syncIncremental(ctx context.Context, req domain.SyncPageRequest) (domain.SyncPageResult, error) {
	cursor, ok := parseHistoryCursor(req.State)
	if !ok {
		return domain.SyncPageResult{NeedRebuild: true, RebuildReason: "invalid_cursor"}, nil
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
			return domain.SyncPageResult{NeedRebuild: true, RebuildReason: "history_expired"}, nil
		}
		return domain.SyncPageResult{}, err
	}

	tracker := newHistoryTracker()
	pageMax := ""
	for _, entry := range resp.History {
		if id := strings.TrimSpace(string(entry.ID)); id != "" {
			pageMax = maxHistoryID(pageMax, id)
		}
		for _, added := range entry.MessagesAdded {
			mid := messageID(added.Message)
			labels := added.Message.LabelIDs
			switch {
			case hasLabel(labels, "INBOX"):
				tracker.addArrival(mid, "message_added", false)
			case len(labels) == 0:
				tracker.addArrival(mid, "message_added", true)
			default:
				tracker.addUpdate(mid, "message_added")
			}
		}
		for _, added := range entry.LabelsAdded {
			mid := messageID(added.Message)
			labels := added.LabelIDs
			if len(labels) == 0 {
				labels = added.Message.LabelIDs
			}
			if hasLabel(labels, "INBOX") {
				tracker.addArrival(mid, "label_added", false)
			} else {
				tracker.addUpdate(mid, "label_changed")
			}
		}
		for _, deleted := range entry.MessagesDeleted {
			tracker.addRemove(messageID(deleted.Message), "message_deleted")
		}
		for _, removed := range entry.LabelsRemoved {
			mid := messageID(removed.Message)
			labels := removed.LabelIDs
			if len(labels) == 0 {
				labels = removed.Message.LabelIDs
			}
			if hasLabel(labels, "INBOX") {
				tracker.addRemove(mid, "label_removed")
			} else {
				tracker.addUpdate(mid, "label_changed")
			}
		}
		for _, changed := range entry.Messages {
			tracker.addUpdate(messageID(changed), "message_changed")
		}
	}

	metaIDs := make([]string, 0, len(tracker.order))
	for _, id := range tracker.order {
		if _, removed := tracker.remove[id]; removed {
			continue
		}
		if _, ok := tracker.arrival[id]; ok {
			metaIDs = append(metaIDs, id)
			continue
		}
		if _, ok := tracker.update[id]; ok {
			metaIDs = append(metaIDs, id)
		}
	}
	metas, err := p.fetchSyncMetadata(ctx, metaIDs)
	if err != nil {
		return domain.SyncPageResult{}, err
	}
	events := make([]domain.SyncEvent, 0, len(tracker.order))
	for _, id := range tracker.order {
		if reason, ok := tracker.remove[id]; ok {
			events = append(events, domain.SyncEvent{
				Kind:       domain.SyncEventRemove,
				ProviderID: id,
				FolderIDs:  []string{"INBOX"},
				Reason:     reason,
			})
			continue
		}
		if reason, ok := tracker.arrival[id]; ok {
			meta := metas[id]
			if meta == nil {
				continue
			}
			if tracker.verifyInbox[id] && !hasLabel(meta.FolderIDs, "INBOX") {
				events = append(events, domain.SyncEvent{
					Kind:    domain.SyncEventUpdate,
					Message: meta,
					Reason:  "label_changed",
				})
				continue
			}
			events = append(events, domain.SyncEvent{
				Kind:    domain.SyncEventArrival,
				Message: meta,
				Reason:  reason,
			})
			continue
		}
		if reason, ok := tracker.update[id]; ok {
			meta := metas[id]
			if meta == nil {
				continue
			}
			events = append(events, domain.SyncEvent{
				Kind:    domain.SyncEventUpdate,
				Message: meta,
				Reason:  reason,
			})
		}
	}
	res := domain.SyncPageResult{
		Events:        events,
		NextPageToken: resp.NextPageToken,
		Done:          resp.NextPageToken == "",
	}
	if res.Done {
		completed := maxHistoryID(cursor.HistoryID, pageMax)
		// A trailing page may carry no records; prefer the provider's current
		// historyId over regressing to the original start cursor.
		if pageMax == "" && req.PageToken != "" {
			if current := strings.TrimSpace(string(resp.HistoryID)); current != "" {
				completed = maxHistoryID(completed, current)
			}
		}
		res.CompletedCursor = marshalHistoryCursor(completed)
	}
	return res, nil
}

func runBoundedWorkers(n, workers int, ctx context.Context, fn func(i int)) {
	if n <= 0 || workers <= 0 {
		return
	}
	if workers > n {
		workers = n
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				fn(i)
			}
		}()
	}
feed:
	for i := 0; i < n; i++ {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
}

// fetchSyncMetadata resolves sync-page message metadata with the same bounded
// concurrency as folder listing pages. It deduplicates IDs while preserving the
// caller's ordering through a map, and skips a message deleted between the
// listing/history request and its metadata GET instead of failing the page.
func (p *Provider) fetchSyncMetadata(ctx context.Context, ids []string) (map[string]*domain.MessageMeta, error) {
	unique := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
		if len(unique) >= maxSyncMetadataIDs {
			break
		}
	}
	metas := make(map[string]*domain.MessageMeta, len(unique))
	if len(unique) == 0 {
		return metas, nil
	}
	results := make([]*domain.MessageMeta, len(unique))
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var failOnce sync.Once
	var firstErr error
	fail := func(err error) {
		failOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}
	runBoundedWorkers(len(unique), metadataFetchConcurrency, cctx, func(i int) {
		id := unique[i]
		raw, err := p.fetchMetadata(cctx, id)
		if err != nil {
			if !errors.Is(err, domain.ErrNotFound) {
				fail(err)
			}
			return
		}
		meta, ok := p.toMessageMeta(raw)
		if ok {
			results[i] = meta
		}
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if firstErr != nil {
		return nil, firstErr
	}
	for i, id := range unique {
		if results[i] != nil {
			metas[id] = results[i]
		}
	}
	return metas, nil
}

// ListFolderPage lists messages in one label newest-first. It only issues GET
// requests and never changes read state.
func (p *Provider) ListFolderPage(ctx context.Context, folderID, pageToken string, limit int) (domain.MessagePage, error) {
	return p.listFolderPage(ctx, folderID, pageToken, limit, false, time.Time{})
}

// ListArchivePage lists one label for the full-history archive. Archive
// enumeration visits overlapping Gmail labels with one provider instance, so
// metadata fetched for an earlier label is reused instead of requested again.
// Each returned message still carries its complete label membership. A
// non-zero since adds a Gmail search date bound with one day of slack so
// server time zones cannot exclude eligible messages; callers still filter on
// the exact received timestamp.
func (p *Provider) ListArchivePage(ctx context.Context, folderID, pageToken string, limit int, since time.Time) (domain.MessagePage, error) {
	return p.listFolderPage(ctx, folderID, pageToken, limit, true, since)
}

func (p *Provider) listFolderPage(ctx context.Context, folderID, pageToken string, limit int, cached bool, since time.Time) (domain.MessagePage, error) {
	folderID = folderOrInbox(folderID)
	limit = clampLimit(limit, 25, 100)
	q := url.Values{}
	q.Set("labelIds", folderID)
	q.Set("maxResults", strconv.Itoa(limit))
	if !since.IsZero() {
		q.Set("q", "after:"+since.UTC().Add(-24*time.Hour).Format("2006/01/02"))
	}
	if pageToken != "" {
		q.Set("pageToken", pageToken)
	}
	var list messagesListResponse
	if err := p.doGETJSON(ctx, "/users/me/messages", q, &list); err != nil {
		return domain.MessagePage{}, err
	}
	ids := make([]string, 0, len(list.Messages))
	for _, ref := range list.Messages {
		if strings.TrimSpace(ref.ID) == "" {
			continue
		}
		ids = append(ids, ref.ID)
		if len(ids) >= limit {
			break
		}
	}
	msgs, err := p.fetchPageMetadata(ctx, ids, cached)
	if err != nil {
		return domain.MessagePage{}, err
	}
	return domain.MessagePage{
		Messages:      msgs,
		NextPageToken: list.NextPageToken,
		CountsKnown:   false,
	}, nil
}

// metadataFetchConcurrency keeps sustained metadata GETs below Gmail's
// per-user quota (messages.get costs 5 units of 250 per second) while still
// parallelizing a page.
const metadataFetchConcurrency = 4

const (
	maxSyncMetadataIDs     = 500
	maxHistoryTrackedIDs   = 500
	maxArchiveCacheEntries = 512
	maxArchiveCacheBytes   = 16 << 20
)

type metadataResult struct {
	meta *domain.MessageMeta
	err  error
}

// fetchPageMetadata resolves message metadata with bounded concurrency so a
// large page does not serialize one HTTP round trip per message.
func (p *Provider) fetchPageMetadata(ctx context.Context, ids []string, cached bool) ([]domain.MessageMeta, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > maxSyncMetadataIDs {
		ids = ids[:maxSyncMetadataIDs]
	}
	results := make([]metadataResult, len(ids))
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var failOnce sync.Once
	var firstErr error
	fail := func(err error) {
		failOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}
	runBoundedWorkers(len(ids), metadataFetchConcurrency, cctx, func(i int) {
		meta, err := p.fetchOneMeta(cctx, ids[i], cached)
		results[i] = metadataResult{meta: meta, err: err}
		if err != nil {
			fail(err)
		}
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if firstErr != nil {
		return nil, firstErr
	}
	msgs := make([]domain.MessageMeta, 0, len(ids))
	for _, res := range results {
		if res.err != nil {
			return nil, res.err
		}
		if res.meta != nil {
			msgs = append(msgs, *res.meta)
		}
	}
	return msgs, nil
}

func (p *Provider) fetchOneMeta(ctx context.Context, id string, cached bool) (*domain.MessageMeta, error) {
	if cached {
		p.archiveMu.Lock()
		if meta, ok := p.archiveCache[id]; ok {
			p.archiveMu.Unlock()
			return meta, nil
		}
		p.archiveMu.Unlock()
	}
	raw, err := p.fetchMetadata(ctx, id)
	if err != nil {
		return nil, err
	}
	meta, _ := p.toMessageMeta(raw)
	if cached {
		p.archiveMu.Lock()
		p.cacheArchiveMetaLocked(id, meta)
		p.archiveMu.Unlock()
	}
	return meta, nil
}

func archiveMetaBytes(meta *domain.MessageMeta) int64 {
	if meta == nil {
		return 0
	}
	n := int64(len(meta.ID) + len(meta.ProviderID) + len(meta.ThreadID) + len(meta.ThreadKey) +
		len(meta.Subject) + len(meta.FromName) + len(meta.FromAddress) + len(meta.ReplyTo) +
		len(meta.ListID) + len(meta.Snippet) + len(meta.RawHeaders) + 256)
	for _, a := range meta.To {
		n += int64(len(a.Name) + len(a.Email))
	}
	for _, a := range meta.Cc {
		n += int64(len(a.Name) + len(a.Email))
	}
	return n
}

func (p *Provider) cacheArchiveMetaLocked(id string, meta *domain.MessageMeta) {
	if meta == nil {
		return
	}
	if p.archiveCache == nil {
		p.archiveCache = make(map[string]*domain.MessageMeta)
	}
	size := archiveMetaBytes(meta)
	if size > maxArchiveCacheBytes {
		return
	}
	for len(p.archiveOrder) >= maxArchiveCacheEntries || p.archiveBytes+size > maxArchiveCacheBytes {
		if len(p.archiveOrder) == 0 {
			return
		}
		oldest := p.archiveOrder[0]
		p.archiveOrder = p.archiveOrder[1:]
		if old, ok := p.archiveCache[oldest]; ok {
			delete(p.archiveCache, oldest)
			p.archiveBytes -= archiveMetaBytes(old)
		}
	}
	p.archiveCache[id] = meta
	p.archiveOrder = append(p.archiveOrder, id)
	p.archiveBytes += size
}

func isDeadlineOrTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || isTimeoutError(err)
}

// hasRequestBudget reports whether one Gmail request can start without the
// quota wait or context deadline forcing it to time out.
func (p *Provider) hasRequestBudget(ctx context.Context, path string, query url.Values) bool {
	if ctx == nil {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}
	if p.quota == nil {
		return true
	}
	wait := p.quota.waitTime(gmailRequestCost(http.MethodGet, path, query))
	return wait == 0 || wait < remaining
}

// fetchOlderMetadataBatch resolves at most one metadata batch for ListOlder.
// Results are indexed in request order. A batch failure is returned separately
// so completed metadata can still be delivered when only the context deadline
// or quota budget ran out.
func (p *Provider) fetchOlderMetadataBatch(ctx context.Context, ids []string) ([]metadataResult, error) {
	results := make([]metadataResult, len(ids))
	if len(ids) == 0 {
		return results, nil
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var failOnce sync.Once
	var firstErr error
	fail := func(err error) {
		failOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}
	sem := make(chan struct{}, metadataFetchConcurrency)
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-cctx.Done():
				return
			}
			defer func() { <-sem }()
			path := "/users/me/messages/" + url.PathEscape(id)
			if !p.hasRequestBudget(ctx, path, metadataQuery()) {
				results[i] = metadataResult{err: context.DeadlineExceeded}
				return
			}
			meta, err := p.fetchOneMeta(cctx, id, false)
			results[i] = metadataResult{meta: meta, err: err}
			if err != nil && ctx.Err() == nil && !isDeadlineOrTimeout(err) {
				fail(err)
			}
		}(i, id)
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return results, err
	}
	return results, firstErr
}

func gmailOlderNeedsMetadata(q domain.ListOlderQuery) bool {
	return !q.Before.IsZero() || q.UnreadOnly || q.FlaggedOnly
}

func gmailOlderMetaMatches(q domain.ListOlderQuery, meta domain.MessageMeta) bool {
	if !q.Before.IsZero() && meta.ReceivedAt.After(q.Before) {
		return false
	}
	if q.UnreadOnly && !meta.Unread {
		return false
	}
	if q.FlaggedOnly && !meta.Flagged {
		return false
	}
	return true
}

// gmailOlderProbeBudget bounds one ListOlder hasMore probe independently from
// the main listing's context budget. A probe can never issue more than five
// list requests or six metadata requests, and its query-cost units stay under
// the cap so confirming HasMore cannot drain the mailbox quota.
const (
	gmailOlderProbeMaxListRequests     = 5
	gmailOlderProbeMaxMetadataRequests = 6
	gmailOlderProbeMaxQuotaUnits       = 150
	gmailOlderListQueryCost            = 5
	gmailOlderMetadataQueryCost        = 20
	// gmailOlderProbeTimeout keeps a hasMore probe from consuming the main
	// request's entire operation deadline. A probe that runs out of time
	// returns HasMore=true conservatively.
	gmailOlderProbeTimeout = 3 * time.Second
)

type gmailOlderProbeBudget struct {
	listRequests     int
	metadataRequests int
	quotaUnits       int
}

func (b *gmailOlderProbeBudget) reserveList(p *Provider, ctx context.Context, query url.Values) bool {
	if b.listRequests >= gmailOlderProbeMaxListRequests ||
		b.quotaUnits+gmailOlderListQueryCost > gmailOlderProbeMaxQuotaUnits {
		return false
	}
	if !p.hasRequestBudget(ctx, "/users/me/messages", query) {
		return false
	}
	b.listRequests++
	b.quotaUnits += gmailOlderListQueryCost
	return true
}

func (b *gmailOlderProbeBudget) reserveMetadata(p *Provider, ctx context.Context, id string) bool {
	if b.metadataRequests >= gmailOlderProbeMaxMetadataRequests ||
		b.quotaUnits+gmailOlderMetadataQueryCost > gmailOlderProbeMaxQuotaUnits {
		return false
	}
	path := "/users/me/messages/" + url.PathEscape(id)
	if !p.hasRequestBudget(ctx, path, metadataQuery()) {
		return false
	}
	b.metadataRequests++
	b.quotaUnits += gmailOlderMetadataQueryCost
	return true
}

func cloneGmailQuery(base url.Values) url.Values {
	out := url.Values{}
	for k, vals := range base {
		out[k] = append([]string(nil), vals...)
	}
	return out
}

func gmailOlderQueryTerms(q domain.ListOlderQuery, beforeCutoff string) string {
	terms := make([]string, 0, 3)
	if beforeCutoff != "" {
		terms = append(terms, "before:"+beforeCutoff)
	}
	if q.UnreadOnly {
		terms = append(terms, "is:unread")
	}
	if q.FlaggedOnly {
		terms = append(terms, "is:starred")
	}
	return strings.Join(terms, " ")
}

// probeOlderCandidate checks one extra candidate without appending it to the
// page. inconclusive reports deadline or quota pressure that prevented a
// definitive answer.
func (p *Provider) probeOlderCandidate(ctx context.Context, q domain.ListOlderQuery, id string) (valid, inconclusive bool, err error) {
	if !gmailOlderNeedsMetadata(q) {
		return true, false, nil
	}
	results, batchErr := p.fetchOlderMetadataBatch(ctx, []string{id})
	classify := func(e error) (bool, bool, error) {
		if isDeadlineOrTimeout(e) {
			return false, true, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				return false, true, nil
			}
			return false, false, ctxErr
		}
		return false, false, e
	}
	if batchErr != nil {
		return classify(batchErr)
	}
	if len(results) == 0 {
		return false, true, nil
	}
	res := results[0]
	if res.err != nil {
		return classify(res.err)
	}
	if res.meta == nil {
		return false, true, nil
	}
	return gmailOlderMetaMatches(q, *res.meta), false, nil
}

func (p *Provider) probeOlderCandidateBudget(ctx context.Context, q domain.ListOlderQuery, id string, budget *gmailOlderProbeBudget) (valid, inconclusive bool, err error) {
	if !gmailOlderNeedsMetadata(q) {
		return true, false, nil
	}
	if !budget.reserveMetadata(p, ctx, id) {
		return false, true, nil
	}
	return p.probeOlderCandidate(ctx, q, id)
}

// probeOlderListPages scans one server-filtered list stream with maxResults=1.
// It stops at the first valid candidate. exhausted is false when the probe
// budget or context stopped the scan before proving the stream empty.
func (p *Provider) probeOlderListPages(ctx context.Context, q domain.ListOlderQuery, probeQuery url.Values, token string, initial bool, seen map[string]bool, budget *gmailOlderProbeBudget) (found bool, exhausted bool, err error) {
	for first := initial; first || token != ""; first = false {
		pageQuery := cloneGmailQuery(probeQuery)
		pageQuery.Set("maxResults", "1")
		if token != "" {
			pageQuery.Set("pageToken", token)
		} else {
			pageQuery.Del("pageToken")
		}
		if !budget.reserveList(p, ctx, pageQuery) {
			return false, false, nil
		}
		var list messagesListResponse
		if err := p.doGETJSON(ctx, "/users/me/messages", pageQuery, &list); err != nil {
			if isDeadlineOrTimeout(err) || (ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
				return false, false, nil
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, false, ctxErr
			}
			return false, false, err
		}
		token = strings.TrimSpace(list.NextPageToken)
		for _, ref := range list.Messages {
			id := strings.TrimSpace(ref.ID)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			valid, inconclusive, err := p.probeOlderCandidateBudget(ctx, q, id, budget)
			if err != nil {
				return false, false, err
			}
			if inconclusive || valid {
				return true, false, nil
			}
		}
	}
	return false, true, nil
}

// probeOlderHasMore looks for one valid candidate beyond a full page. It
// keeps the server-side q filters (before:, is:unread, is:starred), first
// checks a date-windowed query strictly older than the boundary day so
// boundary-day messages that local exact-time filtering would discard are not
// scanned page by page, and then inspects residual candidates through minimal
// maxResults=1 pages and metadata reads. The probe has its own strict
// request/quota budget; exhausting it or the context returns HasMore=true
// conservatively because absence of extra candidates was not proven.
func (p *Provider) probeOlderHasMore(ctx context.Context, q domain.ListOlderQuery, baseQuery url.Values, remainingIDs []string, nextToken string, seen map[string]bool) (bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, gmailOlderProbeTimeout)
	defer cancel()
	budget := &gmailOlderProbeBudget{}
	for _, raw := range remainingIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		valid, inconclusive, err := p.probeOlderCandidateBudget(probeCtx, q, id, budget)
		if err != nil {
			return false, err
		}
		if inconclusive || valid {
			return true, nil
		}
	}
	if nextToken == "" {
		return false, nil
	}
	if !q.Before.IsZero() {
		skipQuery := cloneGmailQuery(baseQuery)
		skipQuery.Del("pageToken")
		if terms := gmailOlderQueryTerms(q, q.Before.UTC().Format("2006/01/02")); terms != "" {
			skipQuery.Set("q", terms)
		} else {
			skipQuery.Del("q")
		}
		found, exhausted, err := p.probeOlderListPages(probeCtx, q, skipQuery, "", true, seen, budget)
		if err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
		if !exhausted {
			return true, nil
		}
	}
	baseProbeQuery := cloneGmailQuery(baseQuery)
	found, exhausted, err := p.probeOlderListPages(probeCtx, q, baseProbeQuery, nextToken, false, seen, budget)
	if err != nil {
		return false, err
	}
	if found || !exhausted {
		return true, nil
	}
	return false, nil
}

// ListOlder lists messages at or before q.Before newest-first. Gmail's
// before: operator is exclusive and day-granular, so the query includes the
// boundary day and exact timestamps and flags are filtered locally.
func (p *Provider) ListOlder(ctx context.Context, q domain.ListOlderQuery) (domain.OlderPage, error) {
	folderID := folderOrInbox(q.FolderID)
	limit := clampLimit(q.Limit, 25, 100)
	cutoff := ""
	if !q.Before.IsZero() {
		cutoff = q.Before.UTC().AddDate(0, 0, 1).Format("2006/01/02")
	}
	query := url.Values{}
	query.Set("labelIds", folderID)
	if terms := gmailOlderQueryTerms(q, cutoff); terms != "" {
		query.Set("q", terms)
	}
	messages := make([]domain.MessageMeta, 0, limit)
	seen := make(map[string]bool)
	pageToken := ""
	hasMore := false
	stopPartial := false
	for pages := 0; pages < 20 && !hasMore && !stopPartial; pages++ {
		remaining := limit - len(messages)
		if remaining <= 0 {
			break
		}
		query.Set("maxResults", strconv.Itoa(remaining))
		if pageToken != "" {
			query.Set("pageToken", pageToken)
		} else {
			query.Del("pageToken")
		}
		if !p.hasRequestBudget(ctx, "/users/me/messages", query) {
			hasMore = true
			break
		}
		var list messagesListResponse
		if err := p.doGETJSON(ctx, "/users/me/messages", query, &list); err != nil {
			if isDeadlineOrTimeout(err) || (ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) {
				hasMore = true
				break
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return domain.OlderPage{}, ctxErr
			}
			return domain.OlderPage{}, err
		}
		ids := make([]string, 0, len(list.Messages))
		for _, ref := range list.Messages {
			id := strings.TrimSpace(ref.ID)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		nextToken := strings.TrimSpace(list.NextPageToken)
		pos := 0
		for pos < len(ids) && len(messages) < limit {
			remaining = limit - len(messages)
			n := len(ids) - pos
			if n > remaining {
				n = remaining
			}
			if n > metadataFetchConcurrency {
				n = metadataFetchConcurrency
			}
			results, err := p.fetchOlderMetadataBatch(ctx, ids[pos:pos+n])
			timedOut := isDeadlineOrTimeout(err) ||
				(ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded))
			if err != nil && !timedOut && ctx.Err() == nil {
				return domain.OlderPage{}, err
			}
			var hardErr error
			for _, res := range results {
				if res.err == nil {
					continue
				}
				if isDeadlineOrTimeout(res.err) {
					timedOut = true
					continue
				}
				if hardErr == nil {
					hardErr = res.err
				}
			}
			if hardErr != nil && ctx.Err() == nil {
				return domain.OlderPage{}, hardErr
			}
			if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(ctxErr, context.DeadlineExceeded) {
				return domain.OlderPage{}, ctxErr
			}
			for i := range results {
				res := results[i]
				if res.err != nil || res.meta == nil {
					continue
				}
				meta := *res.meta
				if !gmailOlderMetaMatches(q, meta) {
					continue
				}
				if len(messages) >= limit {
					break
				}
				messages = append(messages, meta)
			}
			pos += n
			if timedOut {
				hasMore = true
				stopPartial = true
				break
			}
		}
		if hasMore || stopPartial {
			pageToken = ""
			break
		}
		if len(messages) >= limit {
			if pos < len(ids) || nextToken != "" {
				more, err := p.probeOlderHasMore(ctx, q, query, ids[pos:], nextToken, seen)
				if err != nil {
					return domain.OlderPage{}, err
				}
				hasMore = more
			}
			pageToken = ""
			break
		}
		pageToken = nextToken
		if pageToken == "" {
			break
		}
	}
	if pageToken != "" {
		// The bounded page walk stopped while the provider still reports more
		// results; never claim the boundary is exhausted.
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
