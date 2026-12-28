package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mail/internal/domain"
	"mail/internal/reader"
)

type mcpNoInput struct{}

type mcpMailStatusOutput struct {
	Version         string               `json:"version,omitempty"`
	Ready           bool                 `json:"ready"`
	WorkersPaused   bool                 `json:"workersPaused"`
	Database        statusDatabase       `json:"database"`
	Cache           domain.CacheStats    `json:"cache"`
	Notifications   statusNotifications  `json:"notifications"`
	PendingListener *pendingListenerView `json:"pendingListener,omitempty"`
	Mailboxes       []mailboxView        `json:"mailboxes"`
}

func (s *Server) registerMCPReadTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_mail_status",
		Description: "Return service readiness, worker state, cache/notification counts, and every mailbox with its folders, sync state, progress, and errors. Call this first to discover mailboxId and folderId values.",
		Annotations: mcpReadAnnotations("Get mail status"),
	}, s.handleMCPMailStatus)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_messages",
		Description: "List cached message metadata by mailbox, folder, folder role, unread/flagged filter and optional text query. Supports cursor pagination, threaded mode, and optional provider fallback to fetch older pages. Does not mark messages read.",
		Annotations: mcpReadAnnotations("List messages"),
	}, s.handleMCPListMessages)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "search_messages",
		Description: "Search mail. source=cache searches cached metadata locally with structured conditions; source=provider searches selected mailboxes at their providers and reports per-mailbox failures and unsupported filters. Local search cannot apply body conditions.",
		Annotations: mcpReadAnnotations("Search messages"),
	}, s.handleMCPSearchMessages)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_message",
		Description: "Open one message through the sanitized reader. Returns headers, sanitized HTML, simplified HTML, plain text, links and attachment metadata. It never marks the message read and never enables remote content or one-time grants.",
		Annotations: mcpReadAnnotations("Read message"),
	}, s.handleMCPGetMessage)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_thread",
		Description: "Summarize a cached conversation: locate it by any cached messageId, or by mailboxId plus threadKey, and return every cached member in order with optional sanitized bodies.",
		Annotations: mcpReadAnnotations("Read conversation"),
	}, s.handleMCPGetThread)
}

func (s *Server) registerMCPTriageTools(srv *mcp.Server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "update_messages",
		Description: "Apply one mail operation to a batch of message ids: read, unread, flag, unflag, archive, trash, junk, not_junk, move, add_label or remove_label. Provider and cache failures are reported per message.",
		Annotations: mcpWriteAnnotations("Update messages", true, false, true),
	}, s.handleMCPUpdateMessages)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "refresh_mailbox",
		Description: "Trigger one coalesced inbox refresh for a mailbox and return whether it started, coalesced, or was skipped. Follow with get_mail_status to observe progress.",
		Annotations: mcpWriteAnnotations("Refresh mailbox", false, true, true),
	}, s.handleMCPRefreshMailbox)
}

func (s *Server) handleMCPMailStatus(ctx context.Context, _ *mcp.CallToolRequest, _ mcpNoInput) (*mcp.CallToolResult, mcpMailStatusOutput, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeRead)
	if err != nil {
		return nil, mcpMailStatusOutput{}, mcpToolError(err)
	}
	status, err := s.buildStatus(ctx, core)
	if err != nil {
		return nil, mcpMailStatusOutput{}, mcpToolError(err)
	}
	mailboxes, err := core.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return nil, mcpMailStatusOutput{}, mcpToolError(MapError(err))
	}
	views, err := buildMailboxViews(ctx, core, mailboxes)
	if err != nil {
		return nil, mcpMailStatusOutput{}, mcpToolError(MapError(err))
	}
	if views == nil {
		views = []mailboxView{}
	}
	return nil, mcpMailStatusOutput{
		Version:         status.Version,
		Ready:           status.Ready,
		WorkersPaused:   status.WorkersPaused,
		Database:        status.Database,
		Cache:           status.Cache,
		Notifications:   status.Notifications,
		PendingListener: status.PendingListener,
		Mailboxes:       views,
	}, nil
}

type mcpListMessagesInput struct {
	MailboxID  string `json:"mailboxId,omitempty" jsonschema:"optional mailbox id; omit to list across all mailboxes"`
	FolderID   string `json:"folderId,omitempty" jsonschema:"optional provider folder id; requires mailboxId"`
	FolderRole string `json:"folderRole,omitempty" jsonschema:"folder role filter such as inbox, sent, drafts, trash, junk, archive, all or other"`
	Filter     string `json:"filter,omitempty" jsonschema:"all (default), unread or flagged"`
	Q          string `json:"q,omitempty" jsonschema:"case-insensitive text filter over cached metadata"`
	BeforeTime string `json:"beforeTime,omitempty" jsonschema:"RFC3339 cursor timestamp from a previous nextCursor"`
	BeforeID   string `json:"beforeId,omitempty" jsonschema:"cursor message id from a previous nextCursor"`
	Limit      int    `json:"limit,omitempty" jsonschema:"page size; defaults to the configured page size and caps at 500"`
	Fallback   bool   `json:"fallback,omitempty" jsonschema:"fetch one older page from providers when the cache is exhausted for an inbox or folder scope"`
	Threaded   bool   `json:"threaded,omitempty" jsonschema:"group results as conversations"`
}

func (s *Server) handleMCPListMessages(ctx context.Context, _ *mcp.CallToolRequest, in mcpListMessagesInput) (*mcp.CallToolResult, messagePageResponse, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeRead)
	if err != nil {
		return nil, messagePageResponse{}, mcpToolError(err)
	}
	out, err := s.listMessages(ctx, core, &messagesListInput{
		MailboxID:  in.MailboxID,
		FolderID:   in.FolderID,
		FolderRole: in.FolderRole,
		Filter:     in.Filter,
		Q:          in.Q,
		BeforeTime: in.BeforeTime,
		BeforeID:   in.BeforeID,
		Limit:      in.Limit,
		Fallback:   in.Fallback,
		Threaded:   in.Threaded,
	})
	if err != nil {
		return nil, messagePageResponse{}, mcpToolError(err)
	}
	return nil, out.Body, nil
}

type mcpSearchMessagesInput struct {
	Source     string                   `json:"source,omitempty" jsonschema:"cache (default) searches cached metadata locally; provider searches selected mailboxes at their providers"`
	Q          string                   `json:"q,omitempty" jsonschema:"text search; cached metadata local search, or provider text query"`
	MailboxID  string                   `json:"mailboxId,omitempty" jsonschema:"mailbox scope; for provider source a single mailbox id is accepted as shorthand for mailboxIds"`
	MailboxIDs []string                 `json:"mailboxIds,omitempty" jsonschema:"provider source only: mailboxes to search (at most 20)"`
	PageTokens map[string]string        `json:"pageTokens,omitempty" jsonschema:"provider source only: optional per-mailbox next page tokens from a previous provider result"`
	FolderID   string                   `json:"folderId,omitempty" jsonschema:"cached source only: provider folder id; requires mailboxId"`
	FolderRole string                   `json:"folderRole,omitempty" jsonschema:"cached source only: folder role filter"`
	From       string                   `json:"from,omitempty" jsonschema:"from address/name filter"`
	To         string                   `json:"to,omitempty" jsonschema:"to address filter"`
	Cc         string                   `json:"cc,omitempty" jsonschema:"cc address filter"`
	Subject    string                   `json:"subject,omitempty" jsonschema:"subject filter"`
	Attachment bool                     `json:"attachment,omitempty" jsonschema:"only messages with attachments"`
	Match      string                   `json:"match,omitempty" jsonschema:"all (default) or any for structured conditions"`
	Since      string                   `json:"since,omitempty" jsonschema:"date or RFC3339 lower bound"`
	Before     string                   `json:"before,omitempty" jsonschema:"date or RFC3339 upper bound"`
	Unread     bool                     `json:"unread,omitempty" jsonschema:"only unread messages"`
	Flagged    bool                     `json:"flagged,omitempty" jsonschema:"only flagged messages"`
	Conditions []domain.SearchCondition `json:"conditions,omitempty" jsonschema:"advanced search conditions using field, op and value"`
	SearchBody bool                     `json:"searchBody,omitempty" jsonschema:"provider source only: search message bodies when q is set"`
	Limit      int                      `json:"limit,omitempty" jsonschema:"maximum results; local defaults to 50 (max 200), provider defaults to 25 (max 50)"`
	Cursor     string                   `json:"cursor,omitempty" jsonschema:"cached source only: opaque nextCursor from a previous local search"`
	BeforeTime string                   `json:"beforeTime,omitempty" jsonschema:"cached source only: alternative cursor timestamp"`
	BeforeID   string                   `json:"beforeId,omitempty" jsonschema:"cached source only: alternative cursor message id"`
}

type mcpSearchMessagesOutput struct {
	Source     string                `json:"source"`
	Messages   []messageRow          `json:"messages,omitempty"`
	Total      *int                  `json:"total,omitempty"`
	NextCursor *messageCursor        `json:"nextCursor,omitempty"`
	Results    []providerSearchGroup `json:"results,omitempty"`
}

func (s *Server) handleMCPSearchMessages(ctx context.Context, _ *mcp.CallToolRequest, in mcpSearchMessagesInput) (*mcp.CallToolResult, mcpSearchMessagesOutput, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeRead)
	if err != nil {
		return nil, mcpSearchMessagesOutput{}, mcpToolError(err)
	}
	source := strings.ToLower(strings.TrimSpace(in.Source))
	if source == "" {
		source = "cache"
	}
	matchValue := strings.ToLower(strings.TrimSpace(in.Match))
	if matchValue == "" {
		matchValue = "all"
	}
	if matchValue != "all" && matchValue != "any" {
		return nil, mcpSearchMessagesOutput{}, mcpToolError(FieldError("match", "match must be all or any"))
	}
	switch source {
	case "cache":
		if in.SearchBody {
			return nil, mcpSearchMessagesOutput{}, mcpToolError(FieldError("searchBody", "body search is not available in cached local search"))
		}
		conditionText := ""
		if len(in.Conditions) > 0 {
			raw, merr := json.Marshal(in.Conditions)
			if merr != nil {
				return nil, mcpSearchMessagesOutput{}, mcpToolError(FieldError("conditions", "conditions are invalid"))
			}
			conditionText = string(raw)
		}
		out, err := s.searchLocalCore(ctx, core, &searchLocalInput{
			Q:          in.Q,
			MailboxID:  in.MailboxID,
			FolderID:   in.FolderID,
			FolderRole: in.FolderRole,
			From:       in.From,
			To:         in.To,
			Cc:         in.Cc,
			Subject:    in.Subject,
			Attachment: in.Attachment,
			Match:      matchValue,
			Since:      in.Since,
			Before:     in.Before,
			Unread:     in.Unread,
			Flagged:    in.Flagged,
			Conditions: conditionText,
			Limit:      in.Limit,
			Cursor:     in.Cursor,
			BeforeTime: in.BeforeTime,
			BeforeID:   in.BeforeID,
		})
		if err != nil {
			return nil, mcpSearchMessagesOutput{}, mcpToolError(err)
		}
		return nil, mcpSearchMessagesOutput{
			Source:     "cache",
			Messages:   out.Body.Messages,
			Total:      out.Body.Total,
			NextCursor: out.Body.NextCursor,
		}, nil
	case "provider":
		if strings.TrimSpace(in.FolderID) != "" || strings.TrimSpace(in.FolderRole) != "" ||
			strings.TrimSpace(in.Cursor) != "" || strings.TrimSpace(in.BeforeTime) != "" ||
			strings.TrimSpace(in.BeforeID) != "" {
			return nil, mcpSearchMessagesOutput{}, mcpToolError(FieldError("source", "folder, cursor and beforeTime/beforeId filters are only supported by cache search"))
		}
		mailboxIDs := make([]string, 0, len(in.MailboxIDs)+1)
		seen := map[string]bool{}
		if id := strings.TrimSpace(in.MailboxID); id != "" {
			seen[id] = true
			mailboxIDs = append(mailboxIDs, id)
		}
		for _, raw := range in.MailboxIDs {
			id := strings.TrimSpace(raw)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			mailboxIDs = append(mailboxIDs, id)
		}
		if len(mailboxIDs) == 0 {
			return nil, mcpSearchMessagesOutput{}, mcpToolError(FieldError("mailboxIds", "at least one mailbox is required for provider search"))
		}
		pageTokens := map[string]string{}
		for id, token := range in.PageTokens {
			id = strings.TrimSpace(id)
			if id == "" {
				return nil, mcpSearchMessagesOutput{}, mcpToolError(FieldError("pageTokens", "pageTokens contains an invalid mailbox id"))
			}
			if !seen[id] {
				return nil, mcpSearchMessagesOutput{}, mcpToolError(FieldError("pageTokens", "pageTokens contains a mailbox that is not selected"))
			}
			pageTokens[id] = strings.TrimSpace(token)
		}
		mailboxes := make([]providerSearchMailbox, 0, len(mailboxIDs))
		for _, id := range mailboxIDs {
			mailboxes = append(mailboxes, providerSearchMailbox{MailboxID: id, PageToken: pageTokens[id]})
		}
		out, err := s.searchProvidersCore(ctx, core, &searchProvidersInput{Body: providerSearchBody{
			Query: providerSearchQuery{
				From:          in.From,
				To:            in.To,
				Cc:            in.Cc,
				Subject:       in.Subject,
				Text:          in.Q,
				Body:          in.SearchBody,
				HasAttachment: in.Attachment,
				MatchAny:      matchValue == "any",
				Since:         in.Since,
				Before:        in.Before,
				UnreadOnly:    in.Unread,
				FlaggedOnly:   in.Flagged,
				Conditions:    in.Conditions,
			},
			Mailboxes: mailboxes,
			Limit:     in.Limit,
		}})
		if err != nil {
			return nil, mcpSearchMessagesOutput{}, mcpToolError(err)
		}
		return nil, mcpSearchMessagesOutput{Source: "provider", Results: out.Body.Results}, nil
	default:
		return nil, mcpSearchMessagesOutput{}, mcpToolError(FieldError("source", "source must be cache or provider"))
	}
}

type mcpGetMessageInput struct {
	ID   string `json:"id" jsonschema:"opaque message id from a list or search result"`
	Mode string `json:"mode,omitempty" jsonschema:"viewer mode: html, simplified or text (default)"`
}

func (s *Server) handleMCPGetMessage(ctx context.Context, _ *mcp.CallToolRequest, in mcpGetMessageInput) (*mcp.CallToolResult, reader.Detail, error) {
	core, sessionID, err := s.mcpRequestCore(ctx, mcpScopeRead)
	if err != nil {
		return nil, reader.Detail{}, mcpToolError(err)
	}
	detail, err := s.messageDetail(ctx, core, sessionID, in.ID, in.Mode)
	if err != nil {
		return nil, reader.Detail{}, mcpToolError(err)
	}
	return nil, *detail, nil
}

type mcpGetThreadInput struct {
	MessageID     string `json:"messageId,omitempty" jsonschema:"any cached message id in the conversation; mailboxId is derived from it"`
	MailboxID     string `json:"mailboxId,omitempty" jsonschema:"mailbox id; required when locating by threadKey"`
	ThreadKey     string `json:"threadKey,omitempty" jsonschema:"conversation thread key; requires mailboxId"`
	Mode          string `json:"mode,omitempty" jsonschema:"body viewer mode for included bodies: html, simplified or text (default)"`
	IncludeBodies *bool  `json:"includeBodies,omitempty" jsonschema:"include sanitized bodies for each member (default true)"`
}

type mcpThreadItem struct {
	Message messageRow     `json:"message"`
	Detail  *reader.Detail `json:"detail,omitempty"`
	Error   string         `json:"error,omitempty"`
}

const mcpGetThreadMaxMembers = 100

type mcpGetThreadOutput struct {
	MailboxID    string          `json:"mailboxId"`
	ThreadKey    string          `json:"threadKey"`
	MessageCount int             `json:"messageCount"`
	Truncated    bool            `json:"truncated,omitempty"`
	Items        []mcpThreadItem `json:"items"`
}

func (s *Server) handleMCPGetThread(ctx context.Context, _ *mcp.CallToolRequest, in mcpGetThreadInput) (*mcp.CallToolResult, mcpGetThreadOutput, error) {
	core, sessionID, err := s.mcpRequestCore(ctx, mcpScopeRead)
	if err != nil {
		return nil, mcpGetThreadOutput{}, mcpToolError(err)
	}
	mailboxID := strings.TrimSpace(in.MailboxID)
	threadKey := strings.TrimSpace(in.ThreadKey)
	messageID := strings.TrimSpace(in.MessageID)
	if messageID != "" {
		parsedMailbox, _, perr := domain.ParseMessageID(messageID)
		if perr != nil {
			return nil, mcpGetThreadOutput{}, mcpToolError(FieldError("messageId", "messageId is invalid"))
		}
		if mailboxID != "" && mailboxID != parsedMailbox {
			return nil, mcpGetThreadOutput{}, mcpToolError(FieldError("mailboxId", "mailboxId does not match messageId"))
		}
		mailboxID = parsedMailbox
		meta, gerr := core.Store.Messages().GetMessage(ctx, messageID)
		if gerr != nil || meta == nil {
			return nil, mcpGetThreadOutput{}, mcpToolError(APIError(http.StatusNotFound, "not_found", "message is not in the local cache"))
		}
		if strings.TrimSpace(meta.ThreadKey) != "" {
			threadKey = strings.TrimSpace(meta.ThreadKey)
		} else {
			threadKey = "m:" + meta.ID
		}
	}
	if mailboxID == "" || threadKey == "" {
		return nil, mcpGetThreadOutput{}, mcpToolError(ValidationError([]domain.FieldError{
			{Field: "messageId", Message: "messageId or both mailboxId and threadKey are required"},
		}))
	}
	if len(mailboxID) > mailMaxFieldLen || mailHasControl(mailboxID) || len(threadKey) > 1024 || mailHasControl(threadKey) {
		return nil, mcpGetThreadOutput{}, mcpToolError(FieldError("threadKey", "conversation locator is invalid"))
	}
	mb, err := loadMailbox(ctx, core, mailboxID)
	if err != nil {
		return nil, mcpGetThreadOutput{}, mcpToolError(err)
	}
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	switch mode {
	case "", "text", "html", "simplified":
	default:
		return nil, mcpGetThreadOutput{}, mcpToolError(FieldError("mode", "mode must be html, simplified or text"))
	}
	if mode == "" {
		mode = "text"
	}
	includeBodies := true
	if in.IncludeBodies != nil {
		includeBodies = *in.IncludeBodies
	}
	threads, err := core.Store.Messages().ListThreads(ctx, domain.MessageQuery{
		MailboxID: mailboxID,
		ThreadKey: threadKey,
		Limit:     500,
	})
	if err != nil {
		return nil, mcpGetThreadOutput{}, mcpToolError(MapError(err))
	}
	if len(threads) == 0 {
		return nil, mcpGetThreadOutput{}, mcpToolError(APIError(http.StatusNotFound, "not_found", "conversation not found in the local cache"))
	}
	thread := threads[0]
	members := thread.Messages
	truncated := false
	if len(members) > mcpGetThreadMaxMembers {
		members = members[:mcpGetThreadMaxMembers]
		truncated = true
	}
	out := mcpGetThreadOutput{
		MailboxID:    mailboxID,
		ThreadKey:    threadKey,
		MessageCount: len(thread.Messages),
		Truncated:    truncated,
		Items:        make([]mcpThreadItem, 0, len(members)),
	}
	for _, meta := range members {
		item := mcpThreadItem{Message: makeMessageRow(meta, mb.Name, mb.Email)}
		if includeBodies {
			detail, derr := s.messageDetail(ctx, core, sessionID, meta.ID, mode)
			if derr != nil {
				item.Error = mcpErrorSummary(derr)
			} else if detail != nil {
				item.Detail = detail
			}
		}
		out.Items = append(out.Items, item)
	}
	return nil, out, nil
}

func (s *Server) handleMCPUpdateMessages(ctx context.Context, _ *mcp.CallToolRequest, in messagesMutateBody) (*mcp.CallToolResult, messagesMutateResponse, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeTriage)
	if err != nil {
		return nil, messagesMutateResponse{}, mcpToolError(err)
	}
	out, err := s.mutateMessages(ctx, core, in)
	if err != nil {
		return nil, messagesMutateResponse{}, mcpToolError(err)
	}
	return nil, out.Body, nil
}

type mcpRefreshMailboxInput struct {
	MailboxID string `json:"mailboxId" jsonschema:"mailbox id to refresh"`
}

func (s *Server) handleMCPRefreshMailbox(ctx context.Context, _ *mcp.CallToolRequest, in mcpRefreshMailboxInput) (*mcp.CallToolResult, mailboxRefreshResponse, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeTriage)
	if err != nil {
		return nil, mailboxRefreshResponse{}, mcpToolError(err)
	}
	out, err := s.refreshMailbox(ctx, core, in.MailboxID)
	if err != nil {
		return nil, mailboxRefreshResponse{}, mcpToolError(err)
	}
	return nil, out, nil
}

// mcpErrorSummary extracts a safe human-readable message for per-item errors.
func mcpErrorSummary(err error) string {
	if err == nil {
		return ""
	}
	mapped := MapError(err)
	var env *ErrorEnvelope
	if errors.As(mapped, &env) {
		if strings.TrimSpace(env.Detail) != "" {
			return sanitizeDetail(env.Detail)
		}
		if strings.TrimSpace(env.Title) != "" {
			return sanitizeDetail(env.Title)
		}
	}
	return "unavailable"
}
