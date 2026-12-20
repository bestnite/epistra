package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mail/internal/compose"
	"mail/internal/crypto"
	"mail/internal/domain"
)

const (
	mcpUploadTicketPathPrefix = "/api/uploads/ticket/"
	mcpMaxUploadTickets       = 1024
)

type uploadTicket struct {
	tokenHash   string
	mailboxID   string
	draftID     string
	filename    string
	contentType string
	inline      bool
	uploadID    string
	createdAt   time.Time
	expiresAt   time.Time
	used        bool
}

// uploadTicketStore is a bounded in-memory capability store. Only hashes of
// the single-use URL tokens are retained; tickets expire after a short TTL and
// are never persisted across restarts.
type uploadTicketStore struct {
	mu      sync.Mutex
	tickets map[string]*uploadTicket
}

func (s *uploadTicketStore) pruneLocked(now time.Time) {
	for hash, ticket := range s.tickets {
		if now.After(ticket.expiresAt) {
			delete(s.tickets, hash)
		}
	}
}

func (s *uploadTicketStore) issue(ticket *uploadTicket) {
	if ticket == nil || ticket.tokenHash == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	if s.tickets == nil {
		s.tickets = make(map[string]*uploadTicket)
	}
	s.pruneLocked(now)
	for len(s.tickets) >= mcpMaxUploadTickets {
		var oldestHash string
		var oldestExpiry time.Time
		first := true
		for hash, item := range s.tickets {
			if first || item.expiresAt.Before(oldestExpiry) {
				oldestHash, oldestExpiry, first = hash, item.expiresAt, false
			}
		}
		if oldestHash == "" {
			break
		}
		delete(s.tickets, oldestHash)
	}
	copyTicket := *ticket
	s.tickets[ticket.tokenHash] = &copyTicket
}

// take atomically consumes a valid ticket. Status is one of "ok", "used",
// "expired" or "not_found".
func (s *uploadTicketStore) take(hash string, now time.Time) (*uploadTicket, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tickets == nil {
		return nil, "not_found"
	}
	ticket, ok := s.tickets[hash]
	if !ok {
		return nil, "not_found"
	}
	if now.After(ticket.expiresAt) {
		delete(s.tickets, hash)
		return nil, "expired"
	}
	if ticket.used {
		return nil, "used"
	}
	ticket.used = true
	copyTicket := *ticket
	return &copyTicket, "ok"
}

type mcpRequestUploadURLInput struct {
	MailboxID   string `json:"mailboxId" jsonschema:"mailbox that will own the stored upload"`
	DraftID     string `json:"draftId" jsonschema:"existing editable draft that the upload belongs to"`
	Filename    string `json:"filename" jsonschema:"original filename; sanitized by the upload service"`
	Inline      bool   `json:"inline,omitempty" jsonschema:"true for an inline PNG/JPEG/GIF/WebP image, false for a regular attachment"`
	ContentType string `json:"contentType,omitempty" jsonschema:"optional declared media type for a regular attachment"`
}

type mcpRequestUploadURLOutput struct {
	UploadID  string    `json:"uploadId"`
	URL       string    `json:"url"`
	Method    string    `json:"method"`
	ExpiresAt time.Time `json:"expiresAt"`
	MaxBytes  int64     `json:"maxBytes"`
	LimitMB   int       `json:"limitMB,omitempty"`
	Inline    bool      `json:"inline"`
}

func (s *Server) handleMCPRequestUploadURL(ctx context.Context, _ *mcp.CallToolRequest, in mcpRequestUploadURLInput) (*mcp.CallToolResult, mcpRequestUploadURLOutput, error) {
	core, _, err := s.mcpRequestCore(ctx, mcpScopeCompose)
	if err != nil {
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(err)
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(err)
	}
	mailboxID := strings.TrimSpace(in.MailboxID)
	draftID := strings.TrimSpace(in.DraftID)
	filename := strings.TrimSpace(in.Filename)
	contentType := strings.TrimSpace(in.ContentType)
	var fields []domain.FieldError
	if mailboxID == "" || len(mailboxID) > mailMaxFieldLen || mailHasControl(mailboxID) {
		fields = append(fields, domain.FieldError{Field: "mailboxId", Message: "mailboxId is invalid"})
	}
	if draftID == "" || len(draftID) > mailMaxFieldLen || mailHasControl(draftID) {
		fields = append(fields, domain.FieldError{Field: "draftId", Message: "draftId is invalid"})
	}
	if filename == "" || len(filename) > 512 || mailHasControl(filename) {
		fields = append(fields, domain.FieldError{Field: "filename", Message: "filename is invalid"})
	}
	if len(contentType) > 255 || mailHasControl(contentType) {
		fields = append(fields, domain.FieldError{Field: "contentType", Message: "contentType is invalid"})
	}
	if len(fields) > 0 {
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(ValidationError(fields))
	}
	if _, err := loadMailbox(ctx, core, mailboxID); err != nil {
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(err)
	}
	draft, _, err := core.Compose.GetDraft(ctx, draftID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, mcpRequestUploadURLOutput{}, mcpToolError(FieldError("draftId", "draft does not exist"))
		}
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(MapError(err))
	}
	if draft == nil {
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(FieldError("draftId", "draft does not exist"))
	}
	if draft.MailboxID != mailboxID {
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(FieldError("draftId", "draft belongs to another mailbox"))
	}
	if draft.Status != compose.StatusDraft {
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(FieldError("draftId", "draft is not editable"))
	}
	maxBytes, limitMB, err := core.Compose.UploadBudget(ctx, mailboxID)
	if err != nil {
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(FieldError("mailboxId", "upload budget is unavailable"))
	}
	if maxBytes <= 0 {
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(APIError(http.StatusServiceUnavailable, "unavailable", "upload budget is unavailable"))
	}
	profile, err := s.loadProfile()
	if err != nil {
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(err)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(profile.PublicBaseURL), "/")
	if baseURL == "" {
		return nil, mcpRequestUploadURLOutput{}, mcpToolError(APIError(http.StatusServiceUnavailable, "unavailable", "public base URL is unavailable"))
	}
	now := time.Now().UTC()
	rawToken := domain.RandomToken(32)
	uploadID := domain.NewID("upl")
	expiresAt := now.Add(mcpUploadTicketTTL)
	s.uploadTickets.issue(&uploadTicket{
		tokenHash:   crypto.HashToken(rawToken),
		mailboxID:   mailboxID,
		draftID:     draftID,
		filename:    filename,
		contentType: contentType,
		inline:      in.Inline,
		uploadID:    uploadID,
		createdAt:   now,
		expiresAt:   expiresAt,
	})
	return nil, mcpRequestUploadURLOutput{
		UploadID:  uploadID,
		URL:       baseURL + mcpUploadTicketPathPrefix + rawToken,
		Method:    http.MethodPut,
		ExpiresAt: expiresAt,
		MaxBytes:  maxBytes,
		LimitMB:   limitMB,
		Inline:    in.Inline,
	}, nil
}

func (s *Server) handleMCPUploadTicket(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	w.Header().Set("Cache-Control", "no-store")
	token := strings.TrimSpace(chi.URLParam(r, "token"))
	if len(token) < 16 || len(token) > 256 || mailHasControl(token) {
		WriteAPIError(w, APIError(http.StatusNotFound, "not_found", "upload ticket not found or expired"))
		return
	}
	core, err := s.coreOr503()
	if err != nil {
		WriteAPIError(w, err)
		return
	}
	if err := wrRequireCompose(core); err != nil {
		WriteAPIError(w, err)
		return
	}
	ticket, status := s.uploadTickets.take(crypto.HashToken(token), time.Now().UTC())
	switch status {
	case "ok":
	case "used":
		WriteAPIError(w, APIError(http.StatusGone, "upload_ticket_used", "upload ticket has already been used"))
		return
	default:
		WriteAPIError(w, APIError(http.StatusNotFound, "not_found", "upload ticket not found or expired"))
		return
	}
	declaredType := ticket.contentType
	if declaredType == "" {
		declaredType = r.Header.Get("Content-Type")
	}
	upload, err := core.Compose.UploadFile(ctx, compose.UploadInput{
		Reader:              r.Body,
		Filename:            ticket.filename,
		DeclaredContentType: declaredType,
		MailboxID:           ticket.mailboxID,
		DraftID:             ticket.draftID,
		Inline:              ticket.inline,
		UploadID:            ticket.uploadID,
	})
	if err != nil {
		WriteAPIError(w, MapError(err))
		return
	}
	if upload == nil {
		WriteAPIError(w, APIError(http.StatusInternalServerError, "internal_error", "internal server error"))
		return
	}
	WriteJSON(w, http.StatusCreated, &wrUploadResponse{Upload: upload})
}

func init() {
	registerRawMount(func(r chi.Router, s *Server) {
		r.Put(mcpUploadTicketPathPrefix+"{token}", s.handleMCPUploadTicket)
	})
}
