package api

import (
	"context"
	"encoding/base64"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"mail/internal/app"
	"mail/internal/domain"
	"mail/internal/reader"
)

type messageCursor struct {
	BeforeTime time.Time `json:"beforeTime"`
	BeforeID   string    `json:"beforeId"`
}

type messagePageResponse struct {
	Messages       []messageRow           `json:"messages"`
	Threads        []messageThreadRow     `json:"threads,omitempty"`
	NextCursor     *messageCursor         `json:"nextCursor,omitempty"`
	Source         string                 `json:"source"`
	Exhausted      bool                   `json:"exhausted,omitempty"`
	ProviderErrors []messageProviderError `json:"providerErrors,omitempty"`
}

type messageThreadRow struct {
	Key            string       `json:"key"`
	MailboxID      string       `json:"mailboxId"`
	ThreadKey      string       `json:"threadKey"`
	LatestID       string       `json:"latestId"`
	MessageCount   int          `json:"messageCount"`
	UnreadCount    int          `json:"unreadCount"`
	FlaggedCount   int          `json:"flaggedCount"`
	HasAttachments bool         `json:"hasAttachments"`
	Messages       []messageRow `json:"messages"`
}

type messageProviderError struct {
	MailboxID    string `json:"mailboxId"`
	MailboxName  string `json:"mailboxName,omitempty"`
	MailboxEmail string `json:"mailboxEmail,omitempty"`
	Error        string `json:"error"`
}

type messagesListInput struct {
	Session    string `cookie:"mail_session"`
	MailboxID  string `query:"mailboxId"`
	FolderID   string `query:"folderId"`
	FolderRole string `query:"folderRole"`
	Filter     string `query:"filter"`
	Q          string `query:"q"`
	BeforeTime string `query:"beforeTime"`
	BeforeID   string `query:"beforeId"`
	Limit      int    `query:"limit"`
	Fallback   bool   `query:"fallback"`
	Threaded   bool   `query:"threaded"`
}

type messagesListOutput struct {
	Body messagePageResponse
}

func (s *Server) handleMessagesList(ctx context.Context, in *messagesListInput) (*messagesListOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	return s.listMessages(ctx, core, in)
}

// listMessages is the shared message listing implementation used by the HTTP
// handler and the MCP tool layer.
func (s *Server) listMessages(ctx context.Context, core *app.Core, in *messagesListInput) (*messagesListOutput, error) {
	mailboxID := strings.TrimSpace(in.MailboxID)
	folderID := strings.TrimSpace(in.FolderID)
	beforeID := strings.TrimSpace(in.BeforeID)
	search := strings.TrimSpace(in.Q)
	var fields []domain.FieldError
	if len(mailboxID) > mailMaxFieldLen || mailHasControl(mailboxID) {
		fields = append(fields, domain.FieldError{Field: "mailboxId", Message: "mailboxId is invalid"})
	}
	if len(folderID) > mailMaxFieldLen || mailHasControl(folderID) {
		fields = append(fields, domain.FieldError{Field: "folderId", Message: "folderId is invalid"})
	}
	if folderID != "" && mailboxID == "" {
		fields = append(fields, domain.FieldError{Field: "folderId", Message: "folderId requires mailboxId"})
	}
	if len(beforeID) > mailMaxFieldLen || mailHasControl(beforeID) {
		fields = append(fields, domain.FieldError{Field: "beforeId", Message: "beforeId is invalid"})
	}
	if len(search) > mailMaxQueryLen || mailHasControl(search) {
		fields = append(fields, domain.FieldError{Field: "q", Message: "q is invalid"})
	}
	unreadOnly, flaggedOnly := false, false
	switch strings.ToLower(strings.TrimSpace(in.Filter)) {
	case "", "all":
	case "unread":
		unreadOnly = true
	case "flagged":
		flaggedOnly = true
	default:
		fields = append(fields, domain.FieldError{Field: "filter", Message: "filter must be all, unread or flagged"})
	}
	role := strings.ToLower(strings.TrimSpace(in.FolderRole))
	if role != "" && role != "all" && !mailValidFolderRole(role) {
		fields = append(fields, domain.FieldError{Field: "folderRole", Message: "folderRole is invalid"})
	}
	var beforeTime time.Time
	if raw := strings.TrimSpace(in.BeforeTime); raw != "" {
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			fields = append(fields, domain.FieldError{Field: "beforeTime", Message: "beforeTime must be RFC3339"})
		} else {
			beforeTime = t.UTC()
		}
	}
	if len(fields) > 0 {
		return nil, ValidationError(fields)
	}
	if mailboxID != "" {
		if _, err := loadMailbox(ctx, core, mailboxID); err != nil {
			return nil, err
		}
	}
	roleFilter := domain.FolderRole("")
	if folderID == "" {
		if role == "" {
			roleFilter = domain.FolderInbox
		} else if role != "all" {
			roleFilter = domain.FolderRole(role)
		}
	}
	limit := parseMessagePageLimit(ctx, core, mailboxID, in.Limit)
	reqLimit := limit
	if limit < mailMaxPageLimit {
		reqLimit = limit + 1
	}
	query := domain.MessageQuery{
		MailboxID:   mailboxID,
		FolderID:    folderID,
		FolderRole:  roleFilter,
		UnreadOnly:  unreadOnly,
		FlaggedOnly: flaggedOnly,
		Search:      search,
		BeforeTime:  beforeTime,
		BeforeID:    beforeID,
		Limit:       reqLimit,
	}
	mailboxList, err := core.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	mailboxes := make(map[string]domain.Mailbox, len(mailboxList))
	for _, mb := range mailboxList {
		mailboxes[mb.ID] = mb
	}
	source := "cache"
	exhausted := false
	var providerErrors []messageProviderError
	out := &messagesListOutput{Body: messagePageResponse{Source: "cache"}}
	if in.Threaded {
		threads, err := core.Store.Messages().ListThreads(ctx, query)
		if err != nil {
			return nil, MapError(err)
		}
		threads, hasMore := trimThreadPage(threads, limit)
		if in.Fallback {
			fallbackScope := search == "" && (folderID != "" || roleFilter == domain.FolderInbox)
			switch {
			case !fallbackScope:
				exhausted = !hasMore
			case !hasMore && s.headerScopeComplete(ctx, core, mailboxList, mailboxID, folderID, roleFilter):
				exhausted = true
			case !hasMore:
				boundary := time.Time{}
				if len(threads) > 0 {
					boundary = threads[len(threads)-1].LatestAt
				} else if !beforeTime.IsZero() {
					boundary = beforeTime
				}
				fetch, ferr := s.fetchOlderMessages(ctx, core, mailboxList, mailboxID, folderID, roleFilter, unreadOnly, flaggedOnly, boundary, limit)
				if ferr != nil {
					return nil, MapError(ferr)
				}
				if fetch.queried {
					source = "provider"
					threads, err = core.Store.Messages().ListThreads(ctx, query)
					if err != nil {
						return nil, MapError(err)
					}
					threads, hasMore = trimThreadPage(threads, limit)
				}
				exhausted = fetch.exhausted && !hasMore
				providerErrors = fetch.errors
			}
		} else if !hasMore {
			exhausted = search == "" && (folderID != "" || roleFilter == domain.FolderInbox) &&
				s.headerScopeComplete(ctx, core, mailboxList, mailboxID, folderID, roleFilter)
		}
		out.Body.Threads = make([]messageThreadRow, 0, len(threads))
		for _, thread := range threads {
			mb := mailboxes[thread.MailboxID]
			row := messageThreadRow{
				Key:          threadResponseKey(thread.MailboxID, thread.ThreadKey),
				MailboxID:    thread.MailboxID,
				ThreadKey:    thread.ThreadKey,
				LatestID:     thread.LatestID,
				MessageCount: len(thread.Messages),
				Messages:     make([]messageRow, 0, len(thread.Messages)),
			}
			for _, m := range thread.Messages {
				if m.Unread {
					row.UnreadCount++
				}
				if m.Flagged {
					row.FlaggedCount++
				}
				if m.HasAttachments {
					row.HasAttachments = true
				}
				row.Messages = append(row.Messages, makeMessageRow(m, mb.Name, mb.Email))
			}
			out.Body.Threads = append(out.Body.Threads, row)
		}
		out.Body.Source = source
		out.Body.Exhausted = exhausted
		out.Body.ProviderErrors = providerErrors
		// Keep the boundary cursor even when the cache has no more threads:
		// the client uses it to request older provider pages through fallback.
		if len(threads) > 0 {
			last := threads[len(threads)-1]
			out.Body.NextCursor = &messageCursor{BeforeTime: last.LatestAt.UTC(), BeforeID: last.LatestID}
		}
		return out, nil
	}
	rows, err := core.Store.Messages().ListMessages(ctx, query)
	if err != nil {
		return nil, MapError(err)
	}
	rows, hasMore := trimMessagePage(rows, limit)
	if in.Fallback {
		fallbackScope := search == "" && (folderID != "" || roleFilter == domain.FolderInbox)
		switch {
		case !fallbackScope:
			// Local-only scopes (search or all-role views) cannot be extended
			// from a provider; report end-of-list once the cache is exhausted.
			exhausted = !hasMore
		case !hasMore && s.headerScopeComplete(ctx, core, mailboxList, mailboxID, folderID, roleFilter):
			exhausted = true
		case !hasMore:
			boundary := time.Time{}
			if len(rows) > 0 {
				boundary = rows[len(rows)-1].ReceivedAt
			} else if !beforeTime.IsZero() {
				boundary = beforeTime
			}
			fetch, ferr := s.fetchOlderMessages(ctx, core, mailboxList, mailboxID, folderID, roleFilter, unreadOnly, flaggedOnly, boundary, limit)
			if ferr != nil {
				return nil, MapError(ferr)
			}
			if fetch.queried {
				source = "provider"
				rows, err = core.Store.Messages().ListMessages(ctx, query)
				if err != nil {
					return nil, MapError(err)
				}
				rows, hasMore = trimMessagePage(rows, limit)
			}
			exhausted = fetch.exhausted && !hasMore
			providerErrors = fetch.errors
		}
	} else if !hasMore {
		exhausted = search == "" && (folderID != "" || roleFilter == domain.FolderInbox) &&
			s.headerScopeComplete(ctx, core, mailboxList, mailboxID, folderID, roleFilter)
	}
	outRows := make([]messageRow, 0, len(rows))
	for _, m := range rows {
		mb := mailboxes[m.MailboxID]
		outRows = append(outRows, makeMessageRow(m, mb.Name, mb.Email))
	}
	out.Body.Messages = outRows
	out.Body.Source = source
	out.Body.Exhausted = exhausted
	out.Body.ProviderErrors = providerErrors
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		out.Body.NextCursor = &messageCursor{BeforeTime: last.ReceivedAt.UTC(), BeforeID: last.ID}
	}
	return out, nil
}

func threadResponseKey(mailboxID, threadKey string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(mailboxID + "\x00" + threadKey))
}

func trimThreadPage(threads []domain.MessageThread, limit int) ([]domain.MessageThread, bool) {
	if len(threads) > limit {
		return threads[:limit], true
	}
	if limit >= mailMaxPageLimit && len(threads) == limit {
		return threads, true
	}
	return threads, false
}

func trimMessagePage(rows []domain.MessageMeta, limit int) ([]domain.MessageMeta, bool) {
	if len(rows) > limit {
		return rows[:limit], true
	}
	if limit >= mailMaxPageLimit && len(rows) == limit {
		return rows, true
	}
	return rows, false
}

type messageOlderTarget struct {
	mailbox          domain.Mailbox
	providerFolderID string
}

type messageOlderFetch struct {
	queried   bool
	exhausted bool
	errors    []messageProviderError
}

type messageOlderResult struct {
	target messageOlderTarget
	page   domain.OlderPage
	err    error
}

// olderTargets resolves the provider folders that back the current list
// scope: one explicit folder, one mailbox Inbox, or every mailbox Inbox for
// the Unified Inbox.
func (s *Server) olderTargets(ctx context.Context, core *app.Core, mailboxList []domain.Mailbox, mailboxID, folderID string, roleFilter domain.FolderRole) ([]messageOlderTarget, error) {
	if folderID != "" {
		for i := range mailboxList {
			if mailboxList[i].ID != mailboxID {
				continue
			}
			folders, err := core.Store.Folders().ListFolders(ctx, mailboxID)
			if err != nil {
				return nil, err
			}
			return []messageOlderTarget{{
				mailbox:          mailboxList[i],
				providerFolderID: resolveProviderFolderID(folders, folderID),
			}}, nil
		}
		return nil, nil
	}
	if roleFilter != domain.FolderInbox {
		return nil, nil
	}
	targets := make([]messageOlderTarget, 0, len(mailboxList))
	for i := range mailboxList {
		mb := mailboxList[i]
		if mailboxID != "" && mb.ID != mailboxID {
			continue
		}
		folders, err := core.Store.Folders().ListFolders(ctx, mb.ID)
		if err != nil {
			return nil, err
		}
		providerFolderID := ""
		for _, f := range folders {
			if f.Role == domain.FolderInbox && strings.TrimSpace(f.ProviderID) != "" {
				providerFolderID = strings.TrimSpace(f.ProviderID)
				break
			}
		}
		if providerFolderID == "" {
			for _, f := range folders {
				if strings.EqualFold(strings.TrimSpace(f.ProviderID), "INBOX") {
					providerFolderID = strings.TrimSpace(f.ProviderID)
					break
				}
			}
		}
		targets = append(targets, messageOlderTarget{mailbox: mb, providerFolderID: providerFolderID})
	}
	return targets, nil
}

// headerScopeComplete reports whether every provider folder backing the list
// scope has a completed durable header index. Complete scopes can be served
// entirely from local metadata and never need an on-demand provider listing.
func (s *Server) headerScopeComplete(ctx context.Context, core *app.Core, mailboxList []domain.Mailbox, mailboxID, folderID string, roleFilter domain.FolderRole) bool {
	if core.HeaderIndex == nil {
		return false
	}
	targets, err := s.olderTargets(ctx, core, mailboxList, mailboxID, folderID, roleFilter)
	if err != nil || len(targets) == 0 {
		return false
	}
	for i := range targets {
		if !core.HeaderIndex.FolderComplete(ctx, targets[i].mailbox.ID, targets[i].providerFolderID) {
			return false
		}
	}
	return true
}

// fetchOlderMessages pulls one older page per target directly from providers
// and merges the results into the local cache. Errors are reported per
// mailbox so a partially successful page is still returned.
func (s *Server) fetchOlderMessages(ctx context.Context, core *app.Core, mailboxList []domain.Mailbox, mailboxID, folderID string, roleFilter domain.FolderRole, unreadOnly, flaggedOnly bool, before time.Time, limit int) (messageOlderFetch, error) {
	targets, err := s.olderTargets(ctx, core, mailboxList, mailboxID, folderID, roleFilter)
	if err != nil {
		return messageOlderFetch{}, err
	}
	if len(targets) == 0 {
		return messageOlderFetch{exhausted: true}, nil
	}
	if core.HeaderIndex != nil {
		pending := make([]messageOlderTarget, 0, len(targets))
		for i := range targets {
			if core.HeaderIndex.FolderComplete(ctx, targets[i].mailbox.ID, targets[i].providerFolderID) {
				continue
			}
			pending = append(pending, targets[i])
		}
		targets = pending
	}
	if len(targets) == 0 {
		return messageOlderFetch{queried: false, exhausted: true}, nil
	}
	// Pull one extra row so the boundary row repeated from the previous page
	// cannot stall progress and flag exhaustion when an older row exists.
	fetchLimit := limit + 1
	if fetchLimit > mailMaxOlderFetchLimit {
		fetchLimit = mailMaxOlderFetchLimit
	}
	results := make([]messageOlderResult, len(targets))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i := range targets {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx] = s.fetchOlderFromTarget(ctx, core, targets[idx], domain.ListOlderQuery{
				FolderID:    targets[idx].providerFolderID,
				Before:      before,
				UnreadOnly:  unreadOnly,
				FlaggedOnly: flaggedOnly,
				Limit:       fetchLimit,
			})
		}(i)
	}
	wg.Wait()
	fetch := messageOlderFetch{queried: true, exhausted: true, errors: []messageProviderError{}}
	for i := range results {
		res := results[i]
		if res.err != nil {
			fetch.exhausted = false
			fetch.errors = append(fetch.errors, messageProviderError{
				MailboxID:    res.target.mailbox.ID,
				MailboxName:  res.target.mailbox.Name,
				MailboxEmail: res.target.mailbox.Email,
				Error:        providerErrorCategory(res.err),
			})
			continue
		}
		if res.page.HasMore {
			fetch.exhausted = false
		}
		if len(res.page.Messages) == 0 {
			continue
		}
		if err := s.upsertOlderMessages(ctx, core, res.target, res.page.Messages); err != nil {
			return messageOlderFetch{}, err
		}
	}
	if len(fetch.errors) == 0 {
		fetch.errors = nil
	}
	return fetch, nil
}

func (s *Server) fetchOlderFromTarget(ctx context.Context, core *app.Core, target messageOlderTarget, q domain.ListOlderQuery) messageOlderResult {
	res := messageOlderResult{target: target}
	if target.mailbox.State == domain.MailboxNeedsReauth {
		res.err = domain.Errorf(domain.ErrUnauthorized, "mailbox requires reauthorization")
		return res
	}
	if core.Factory == nil {
		res.err = domain.Errorf(domain.ErrUnavailable, "provider is unavailable")
		return res
	}
	opCtx, cancel := providerOpContext(ctx, core, target.mailbox.ID)
	defer cancel()
	prov, err := core.Factory.ForMailbox(opCtx, &target.mailbox)
	if err != nil {
		res.err = err
		return res
	}
	defer prov.Close()
	res.page, res.err = prov.ListOlder(opCtx, q)
	return res
}

func (s *Server) upsertOlderMessages(ctx context.Context, core *app.Core, target messageOlderTarget, messages []domain.MessageMeta) error {
	now := time.Now().UTC()
	return core.Store.InTx(ctx, func(st domain.Store) error {
		for i := range messages {
			m := messages[i]
			providerID := strings.TrimSpace(m.ProviderID)
			if providerID == "" {
				continue
			}
			m.MailboxID = target.mailbox.ID
			m.ID = domain.MessageID(target.mailbox.ID, providerID)
			m.CachedAt = now
			folders := append([]string(nil), m.FolderIDs...)
			if strings.TrimSpace(target.providerFolderID) != "" {
				folders = append(folders, target.providerFolderID)
			}
			existing, err := st.Messages().GetMessageByProviderID(ctx, target.mailbox.ID, providerID)
			if err != nil && !errors.Is(err, domain.ErrNotFound) {
				return err
			}
			if existing != nil {
				folders = append(append([]string(nil), existing.FolderIDs...), folders...)
			}
			m.FolderIDs = dedupeOlderFolders(folders)
			if err := st.Messages().UpsertMessage(ctx, &m); err != nil {
				return err
			}
		}
		return nil
	})
}

func dedupeOlderFolders(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

type messageDetailInput struct {
	Session string `cookie:"mail_session"`
	ID      string `path:"id"`
	Mode    string `query:"mode"`
}

// messageDetailBody adds Web-only reader preferences and temporary-grant
// metadata without changing the shared reader.Detail used by MCP.
type messageDetailBody struct {
	reader.Detail
	ReaderSettings *readerSettings `json:"readerSettings,omitempty"`
	TemporaryGrant bool            `json:"temporaryGrant,omitempty"`
}

type messageDetailOutput struct {
	Body messageDetailBody
}

func (s *Server) handleMessageDetail(ctx context.Context, in *messageDetailInput) (*messageDetailOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	detail, err := s.messageDetail(ctx, core, sess.ID, in.ID, in.Mode)
	if err != nil {
		return nil, err
	}
	activeGrant := core.Reader != nil && core.Reader.HasTemporaryGrant(sess.ID, in.ID)
	return &messageDetailOutput{Body: messageDetailBody{
		Detail:         *detail,
		ReaderSettings: loadReaderSettings(ctx, core, detail.Message.MailboxID),
		TemporaryGrant: hasTemporaryGrant(detail, activeGrant),
	}}, nil
}

// messageDetail is the shared sanitized viewer read used by the HTTP handler
// and MCP. Callers pass a stable, namespace-separated session id; MCP passes
// a token-scoped id with no persisted one-time remote-content grants.
func (s *Server) messageDetail(ctx context.Context, core *app.Core, sessionID, id, rawMode string) (*reader.Detail, error) {
	if core == nil || core.Reader == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "reader is unavailable")
	}
	mode := strings.ToLower(strings.TrimSpace(rawMode))
	switch mode {
	case "", "html", "simplified", "text":
	default:
		return nil, FieldError("mode", "mode must be html, simplified or text")
	}
	mailboxID, _, err := domain.ParseMessageID(id)
	if err != nil {
		return nil, APIError(http.StatusNotFound, "not_found", "message not found")
	}
	mb, err := loadMailbox(ctx, core, mailboxID)
	if err != nil {
		return nil, err
	}
	if mb.State == domain.MailboxNeedsReauth {
		return nil, APIError(http.StatusConflict, "reauthorization_required", "mailbox requires reauthorization")
	}
	detail, err := core.Reader.Detail(ctx, sessionID, id, mode)
	if err != nil {
		return nil, MapError(err)
	}
	if detail == nil {
		return nil, APIError(http.StatusNotFound, "not_found", "message not found")
	}
	return detail, nil
}

type mutationResult struct {
	ID          string `json:"id"`
	OK          bool   `json:"ok"`
	Error       string `json:"error,omitempty"`
	Unsupported bool   `json:"unsupported,omitempty"`
}

type messagesMutateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    messagesMutateBody
}

// messagesMutateBody is shared by the HTTP mutation endpoint and the MCP
// update_messages tool.
type messagesMutateBody struct {
	IDs      []string `json:"ids,omitempty" jsonschema:"message ids to mutate"`
	ID       string   `json:"id,omitempty" jsonschema:"a single message id to mutate"`
	Op       string   `json:"op,omitempty" jsonschema:"operation: read, unread, flag, unflag, archive, trash, junk, not_junk, move, add_label or remove_label"`
	FolderID string   `json:"folderId,omitempty" jsonschema:"folder id required for move, add_label and remove_label"`
}

type messagesMutateResponse struct {
	Results []mutationResult `json:"results"`
}

type messagesMutateOutput struct {
	Body messagesMutateResponse
}

func validMutationOp(op string) bool {
	switch op {
	case "read", "unread", "flag", "unflag", "archive", "trash", "junk", "not_junk", "move", "add_label", "remove_label":
		return true
	}
	return false
}

func mutationNeedsFolder(op string) bool {
	return op == "move" || op == "add_label" || op == "remove_label"
}

func mutationSupported(caps domain.CapabilitySet, op string) bool {
	switch op {
	case "read", "unread", "flag", "unflag":
		return caps.Flags
	case "archive":
		return caps.Archive
	case "trash":
		return caps.Trash
	case "junk", "not_junk":
		return caps.Junk
	case "move":
		return caps.Move
	case "add_label", "remove_label":
		return caps.Labels
	}
	return false
}

func (s *Server) handleMessagesMutate(ctx context.Context, in *messagesMutateInput) (*messagesMutateOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	return s.mutateMessages(ctx, core, in.Body)
}

// mutateMessages is the shared batch mutation implementation used by the HTTP
// handler and MCP. Provider failures are isolated per message.
func (s *Server) mutateMessages(ctx context.Context, core *app.Core, body messagesMutateBody) (*messagesMutateOutput, error) {
	op := strings.ToLower(strings.TrimSpace(body.Op))
	folderID := strings.TrimSpace(body.FolderID)
	var fields []domain.FieldError
	if !validMutationOp(op) {
		fields = append(fields, domain.FieldError{Field: "op", Message: "op is not supported"})
	}
	if mutationNeedsFolder(op) {
		if folderID == "" {
			fields = append(fields, domain.FieldError{Field: "folderId", Message: "folderId is required for this operation"})
		} else if len(folderID) > mailMaxFieldLen || mailHasControl(folderID) {
			fields = append(fields, domain.FieldError{Field: "folderId", Message: "folderId is invalid"})
		}
	}
	rawIDs := append([]string(nil), body.IDs...)
	if single := strings.TrimSpace(body.ID); single != "" {
		found := false
		for _, id := range rawIDs {
			if strings.TrimSpace(id) == single {
				found = true
				break
			}
		}
		if !found {
			rawIDs = append(rawIDs, single)
		}
	}
	ids := make([]string, 0, len(rawIDs))
	seen := make(map[string]bool, len(rawIDs))
	for _, id := range rawIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			fields = append(fields, domain.FieldError{Field: "ids", Message: "message ids must not be empty"})
			continue
		}
		if len(id) > 1024 || mailHasControl(id) {
			fields = append(fields, domain.FieldError{Field: "ids", Message: "message id is invalid"})
			continue
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		fields = append(fields, domain.FieldError{Field: "ids", Message: "at least one message id is required"})
	}
	if len(ids) > mailMaxMutateIDs {
		fields = append(fields, domain.FieldError{Field: "ids", Message: "at most 200 message ids are allowed"})
	}
	if len(fields) > 0 {
		return nil, ValidationError(fields)
	}

	results := make([]mutationResult, len(ids))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(idx int, messageID string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[idx] = s.mutateOneMessage(ctx, core, messageID, op, folderID)
		}(i, id)
	}
	wg.Wait()
	out := &messagesMutateOutput{}
	out.Body.Results = results
	return out, nil
}

func (s *Server) mutateOneMessage(ctx context.Context, core *app.Core, id, op, folderID string) mutationResult {
	res := mutationResult{ID: id}
	mailboxID, providerID, err := domain.ParseMessageID(id)
	if err != nil {
		res.Error = "invalid_message_id"
		return res
	}
	mb, err := core.Store.Mailboxes().GetMailbox(ctx, mailboxID)
	if err != nil || mb == nil {
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			res.Error = providerErrorCategory(err)
		} else {
			res.Error = "mailbox_not_found"
		}
		return res
	}
	if mb.State == domain.MailboxNeedsReauth {
		res.Error = "reauthorization_required"
		return res
	}
	if core.Factory == nil {
		res.Error = "unavailable"
		return res
	}
	providerFolderID := ""
	if mutationNeedsFolder(op) {
		folders, ferr := core.Store.Folders().ListFolders(ctx, mb.ID)
		if ferr != nil {
			res.Error = providerErrorCategory(ferr)
			return res
		}
		providerFolderID = resolveProviderFolderID(folders, folderID)
		if providerFolderID == "" {
			res.Error = "invalid_folder"
			return res
		}
	}
	opCtx, cancel := providerOpContext(ctx, core, mb.ID)
	defer cancel()
	prov, err := core.Factory.ForMailbox(opCtx, mb)
	if err != nil {
		res.Error = providerErrorCategory(err)
		return res
	}
	defer prov.Close()
	caps, err := prov.Capabilities(opCtx)
	if err != nil {
		res.Error = providerErrorCategory(err)
		if res.Error == "provider_error" {
			res.Error = "capabilities_unavailable"
		}
		return res
	}
	if !mutationSupported(caps, op) {
		res.Error = "unsupported"
		res.Unsupported = true
		return res
	}
	mutation := domain.Mutation{Op: op}
	if mutationNeedsFolder(op) {
		mutation.FolderID = providerFolderID
	}
	if err := prov.Mutate(opCtx, providerID, mutation); err != nil {
		res.Error = providerErrorCategory(err)
		res.Unsupported = errors.Is(err, domain.ErrUnsupported)
		return res
	}
	// Best-effort cache maintenance after the provider accepted the change.
	switch op {
	case "read", "unread", "flag", "unflag":
		meta, gerr := core.Store.Messages().GetMessage(ctx, id)
		if gerr == nil && meta != nil && meta.MailboxID == mb.ID {
			unread, flagged := meta.Unread, meta.Flagged
			switch op {
			case "read":
				unread = false
			case "unread":
				unread = true
			case "flag":
				flagged = true
			case "unflag":
				flagged = false
			}
			_ = core.Store.Messages().UpdateFlags(ctx, id, unread, flagged)
		}
	case "archive", "trash", "junk", "not_junk", "move", "remove_label":
		_ = core.Store.Messages().DeleteMessage(ctx, id)
	case "add_label":
		// Retain the row; membership will refresh on the next sync.
	}
	res.OK = true
	return res
}

func (s *Server) rawAuthWeb(w http.ResponseWriter, r *http.Request) (*domain.Session, *app.Core, bool) {
	token := ""
	if c, err := r.Cookie(SessionCookieName); err == nil && c != nil {
		token = c.Value
	}
	sess, core, err := s.authWeb(r.Context(), token, "", false)
	if err != nil {
		WriteAPIError(w, err)
		return nil, nil, false
	}
	return sess, core, true
}

func (s *Server) lookupMessageProvider(ctx context.Context, core *app.Core, messageID string) (*domain.Mailbox, string, domain.Provider, context.Context, context.CancelFunc, error) {
	mailboxID, providerID, err := domain.ParseMessageID(messageID)
	if err != nil {
		return nil, "", nil, nil, nil, APIError(http.StatusNotFound, "not_found", "message not found")
	}
	mb, err := core.Store.Mailboxes().GetMailbox(ctx, mailboxID)
	if err != nil || mb == nil {
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return nil, "", nil, nil, nil, MapError(err)
		}
		return nil, "", nil, nil, nil, APIError(http.StatusNotFound, "not_found", "message not found")
	}
	if mb.State == domain.MailboxNeedsReauth {
		return nil, "", nil, nil, nil, APIError(http.StatusConflict, "reauthorization_required", "mailbox requires reauthorization")
	}
	if core.Factory == nil {
		return nil, "", nil, nil, nil, APIError(http.StatusServiceUnavailable, "unavailable", "provider is unavailable")
	}
	opCtx, cancel := providerOpContext(ctx, core, mb.ID)
	prov, err := core.Factory.ForMailbox(opCtx, mb)
	if err != nil {
		cancel()
		return nil, "", nil, nil, nil, mapMailProviderError(err)
	}
	return mb, providerID, prov, opCtx, cancel, nil
}

func (s *Server) handleMessageEML(w http.ResponseWriter, r *http.Request) {
	_, core, ok := s.rawAuthWeb(w, r)
	if !ok {
		return
	}
	messageID := chi.URLParam(r, "id")
	mb, providerID, prov, opCtx, cancel, err := s.lookupMessageProvider(r.Context(), core, messageID)
	if err != nil {
		WriteAPIError(w, err)
		return
	}
	defer cancel()
	defer prov.Close()
	_ = mb
	caps, err := prov.Capabilities(opCtx)
	if err != nil {
		WriteAPIError(w, mapMailProviderError(err))
		return
	}
	if !caps.RawDownload {
		WriteAPIError(w, APIError(http.StatusUnprocessableEntity, "unsupported", "raw download is not supported"))
		return
	}
	raw, err := prov.FetchRaw(opCtx, providerID)
	if err != nil {
		WriteAPIError(w, mapMailProviderError(err))
		return
	}
	if int64(len(raw)) > mailMaxRawBytes {
		WriteAPIError(w, APIError(http.StatusRequestEntityTooLarge, "too_large", "message is too large"))
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", `attachment; filename="message.eml"`)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func validAttachmentPartID(partID string) bool {
	if partID == "" || len(partID) > 64 {
		return false
	}
	for i := 0; i < len(partID); i++ {
		c := partID[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func attachmentBaseType(raw string) string {
	ct := strings.TrimSpace(raw)
	if ct == "" {
		return ""
	}
	if parsed, _, err := mime.ParseMediaType(ct); err == nil && parsed != "" {
		return strings.ToLower(strings.TrimSpace(parsed))
	}
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

func isSafeRasterType(mediaType string) bool {
	switch mediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

func isActiveContentType(mediaType string) bool {
	if mediaType == "" {
		return true
	}
	if strings.HasPrefix(mediaType, "multipart/") || strings.HasPrefix(mediaType, "message/") {
		return true
	}
	if strings.HasSuffix(mediaType, "+xml") || strings.HasSuffix(mediaType, "+html") {
		return true
	}
	if strings.Contains(mediaType, "javascript") || strings.Contains(mediaType, "ecmascript") {
		return true
	}
	switch mediaType {
	case "text/html", "application/xhtml+xml", "image/svg+xml", "application/xml", "text/xml":
		return true
	}
	return false
}

func attachmentResponseContentType(raw string) (mediaType string, safeRaster bool) {
	base := attachmentBaseType(raw)
	if base == "" {
		return "application/octet-stream", false
	}
	if isSafeRasterType(base) {
		return base, true
	}
	if isActiveContentType(base) {
		return "application/octet-stream", false
	}
	// Only a well-formed type/subtype header is preserved; anything else is
	// served as opaque bytes.
	parts := strings.SplitN(base, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "application/octet-stream", false
	}
	for _, r := range base {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '/' || r == '.' || r == '+' || r == '-' {
			continue
		}
		return "application/octet-stream", false
	}
	return base, false
}

func sanitizeAttachmentFilename(raw string) string {
	name := strings.TrimSpace(raw)
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20 || r == 0x7f:
			continue
		case r == '"' || r == '\\' || r == '/' || r == ';' || r == '%':
			continue
		case r > 0x7e:
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
		if b.Len() >= 120 {
			break
		}
	}
	out := strings.TrimSpace(strings.Trim(b.String(), ". "))
	if out == "" || out == "." || out == ".." {
		return "attachment"
	}
	return out
}

func (s *Server) handleMessageAttachment(w http.ResponseWriter, r *http.Request) {
	_, core, ok := s.rawAuthWeb(w, r)
	if !ok {
		return
	}
	messageID := chi.URLParam(r, "id")
	partID := chi.URLParam(r, "partId")
	if !validAttachmentPartID(partID) {
		WriteAPIError(w, APIError(http.StatusUnprocessableEntity, "invalid_part_id", "invalid attachment identifier"))
		return
	}
	if _, _, err := domain.ParseMessageID(messageID); err != nil {
		WriteAPIError(w, APIError(http.StatusNotFound, "not_found", "message not found"))
		return
	}
	mailboxID, _, _ := domain.ParseMessageID(messageID)
	if mb, merr := loadMailbox(r.Context(), core, mailboxID); merr != nil {
		WriteAPIError(w, merr)
		return
	} else if mb.State == domain.MailboxNeedsReauth {
		WriteAPIError(w, APIError(http.StatusConflict, "reauthorization_required", "mailbox requires reauthorization"))
		return
	}
	if core.Reader == nil {
		WriteAPIError(w, APIError(http.StatusServiceUnavailable, "unavailable", "reader is unavailable"))
		return
	}
	data, contentType, filename, err := core.Reader.Attachment(r.Context(), messageID, partID)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrNotFound):
			WriteAPIError(w, APIError(http.StatusNotFound, "not_found", "attachment not found"))
		case errors.Is(err, domain.ErrTooLarge):
			WriteAPIError(w, APIError(http.StatusRequestEntityTooLarge, "too_large", "attachment is too large"))
		case errors.Is(err, domain.ErrInvalid):
			WriteAPIError(w, APIError(http.StatusUnprocessableEntity, "invalid_attachment", "attachment is invalid"))
		default:
			WriteAPIError(w, MapError(err))
		}
		return
	}
	if int64(len(data)) > mailMaxRawBytes {
		WriteAPIError(w, APIError(http.StatusRequestEntityTooLarge, "too_large", "attachment is too large"))
		return
	}
	mediaType, safeRaster := attachmentResponseContentType(contentType)
	inline := safeRaster && r.URL.Query().Get("inline") == "1"
	disposition := "attachment"
	if inline {
		disposition = "inline"
	}
	safeName := sanitizeAttachmentFilename(filename)
	h := w.Header()
	h.Set("Content-Type", mediaType)
	h.Set("Content-Disposition", disposition+`; filename="`+safeName+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// handleRemoteImage serves a prefetched remote image after re-checking the
// current persistent privacy policy and the authenticated session.
func (s *Server) handleRemoteImage(w http.ResponseWriter, r *http.Request) {
	sess, core, ok := s.rawAuthWeb(w, r)
	if !ok {
		return
	}
	messageID := chi.URLParam(r, "id")
	imageID, err := strconv.Atoi(chi.URLParam(r, "imageId"))
	if err != nil || imageID <= 0 {
		WriteAPIError(w, APIError(http.StatusNotFound, "not_found", "image not found"))
		return
	}
	if core.Reader == nil {
		WriteAPIError(w, APIError(http.StatusServiceUnavailable, "unavailable", "reader is unavailable"))
		return
	}
	data, contentType, err := core.Reader.CachedRemoteImage(r.Context(), sess.ID, messageID, imageID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			WriteAPIError(w, APIError(http.StatusNotFound, "not_found", "image not found"))
			return
		}
		WriteAPIError(w, MapError(err))
		return
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "messages-list",
			Method:      http.MethodGet,
			Path:        "/api/messages",
			Summary:     "List recent cached messages",
			Tags:        []string{"messages"},
			Errors:      []int{401, 404, 409, 422, 503},
		}, s.handleMessagesList)

		huma.Register(api, huma.Operation{
			OperationID: "messages-get",
			Method:      http.MethodGet,
			Path:        "/api/messages/{id}",
			Summary:     "Open one message with sanitized viewer content",
			Tags:        []string{"messages"},
			Errors:      []int{401, 404, 409, 422, 503, 504},
		}, s.handleMessageDetail)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "messages-mutate",
			Method:      http.MethodPost,
			Path:        "/api/messages/mutate",
			Summary:     "Apply message operations with per-message results",
			Tags:        []string{"messages"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleMessagesMutate)
	})
	registerRawMount(func(r chi.Router, s *Server) {
		r.Get("/api/messages/{id}/eml", s.handleMessageEML)
		r.Get("/api/messages/{id}/attachments/{partId}", s.handleMessageAttachment)
		r.Get("/api/messages/{id}/remote-images/{imageId}", s.handleRemoteImage)
	})
}
