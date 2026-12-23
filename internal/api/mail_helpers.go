package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"mail/internal/app"
	"mail/internal/domain"
	"mail/internal/mail/factory"
	"mail/internal/settings"
)

const (
	mailMaxNameLen         = 200
	mailMaxFieldLen        = 512
	mailMaxQueryLen        = 512
	mailMaxSecretLen       = 4096
	mailMaxPageLimit       = 500
	mailMaxOlderFetchLimit = 100
	mailMaxScanPages       = 5
	mailMaxScanRows        = 2500
	mailDefaultPageLimit   = 50
	mailMaxProviderLimit   = 50
	mailMaxMailboxes       = 20
	mailMaxMutateIDs       = 200
	mailMaxFolderMapLen    = 512
	mailMaxPageTokenLen    = 8192
	mailMaxRawBytes        = int64(40 << 20)
	mailProbeTimeout       = 20 * time.Second
)

// mailHasControl reports whether s is invalid UTF-8 or contains control
// characters. Callers never echo the rejected value.
func mailHasControl(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func mailValidText(s string, max int, allowEmpty bool) (string, bool) {
	if !utf8.ValidString(s) {
		return "", false
	}
	if strings.ContainsRune(s, 0) {
		return "", false
	}
	if !allowEmpty && strings.TrimSpace(s) == "" {
		return "", false
	}
	if utf8.RuneCountInString(s) > max {
		return "", false
	}
	if mailHasControl(s) {
		return "", false
	}
	return s, true
}

func mailValidIdentityText(s string, max int, allowEmpty bool) (string, bool) {
	v, ok := mailValidText(s, max, allowEmpty)
	if !ok {
		return "", false
	}
	if !allowEmpty && strings.TrimSpace(v) == "" {
		return "", false
	}
	return strings.TrimSpace(v), true
}

func mailCheckHost(host string) bool {
	if host == "" || len(host) > 253 || !utf8.ValidString(host) {
		return false
	}
	if strings.ContainsAny(host, "/@?#") {
		return false
	}
	for _, r := range host {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func mailCheckPassword(pw string) bool {
	if pw == "" || len(pw) > mailMaxSecretLen || !utf8.ValidString(pw) {
		return false
	}
	return !strings.ContainsRune(pw, 0)
}

func stripHostBrackets(host string) string {
	host = strings.TrimSpace(host)
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		return host[1 : len(host)-1]
	}
	return host
}

func mailValidFolderRole(raw string) bool {
	switch domain.FolderRole(raw) {
	case domain.FolderInbox, domain.FolderSent, domain.FolderDrafts,
		domain.FolderTrash, domain.FolderJunk, domain.FolderArchive, domain.FolderOther:
		return true
	}
	return false
}

func mailNormalizeFolderRole(raw string) domain.FolderRole {
	role := domain.FolderRole(strings.ToLower(strings.TrimSpace(raw)))
	if mailValidFolderRole(string(role)) {
		return role
	}
	return domain.FolderOther
}

func mailMappableRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "inbox", "sent", "drafts", "trash", "junk", "archive":
		return true
	}
	return false
}

// normalizeFolderMapping validates a role -> provider folder id mapping.
func normalizeFolderMapping(raw map[string]string) (map[string]string, []domain.FieldError) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	var fields []domain.FieldError
	for k, v := range raw {
		role := strings.ToLower(strings.TrimSpace(k))
		if !mailMappableRole(role) {
			fields = append(fields, domain.FieldError{Field: "folderMapping", Message: "folderMapping contains an unsupported folder role"})
			continue
		}
		if _, dup := out[role]; dup {
			fields = append(fields, domain.FieldError{Field: "folderMapping", Message: "folderMapping contains a duplicate folder role"})
			continue
		}
		val := strings.TrimSpace(v)
		if val == "" {
			fields = append(fields, domain.FieldError{Field: "folderMapping", Message: "folderMapping values must not be empty"})
			continue
		}
		if len(val) > mailMaxFolderMapLen || mailHasControl(val) {
			fields = append(fields, domain.FieldError{Field: "folderMapping", Message: "folderMapping value is invalid"})
			continue
		}
		out[role] = val
	}
	if len(fields) > 0 {
		return nil, fields
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// resolveFolderMappingValues replaces local folder IDs with their provider
// IDs when a mapping value matches a stored folder row.
func resolveFolderMappingValues(mapping map[string]string, folders []domain.Folder) map[string]string {
	if len(mapping) == 0 {
		return nil
	}
	out := make(map[string]string, len(mapping))
	for role, value := range mapping {
		mapped := value
		for _, f := range folders {
			if f.ID == value && strings.TrimSpace(f.ProviderID) != "" {
				mapped = f.ProviderID
				break
			}
		}
		out[role] = mapped
	}
	return out
}

func stableFolderID(mailboxID, providerID string) string {
	sum := sha256.Sum256([]byte(mailboxID + "\x00" + providerID))
	return "fld_" + base64.RawURLEncoding.EncodeToString(sum[:12])
}

// prepareFoldersForStore assigns stable local IDs and canonical fields to
// provider-reported folders.
func prepareFoldersForStore(mailboxID string, folders []domain.Folder, now time.Time) []domain.Folder {
	out := make([]domain.Folder, 0, len(folders))
	seen := make(map[string]bool, len(folders))
	for _, f := range folders {
		pid := strings.TrimSpace(f.ProviderID)
		if pid == "" || seen[pid] {
			continue
		}
		seen[pid] = true
		f.MailboxID = mailboxID
		f.ProviderID = pid
		f.ID = stableFolderID(mailboxID, pid)
		if strings.TrimSpace(f.Name) == "" {
			f.Name = pid
		}
		if !mailValidFolderRole(string(f.Role)) {
			f.Role = domain.FolderOther
		}
		if f.UpdatedAt.IsZero() {
			f.UpdatedAt = now
		}
		out = append(out, f)
	}
	return out
}

func resolveProviderFolderID(folders []domain.Folder, folderID string) string {
	id := strings.TrimSpace(folderID)
	if id == "" {
		return ""
	}
	for _, f := range folders {
		if f.ID == id {
			if strings.TrimSpace(f.ProviderID) != "" {
				return strings.TrimSpace(f.ProviderID)
			}
			return id
		}
	}
	return id
}

func normalizeFetchedMessageMeta(mailboxID string, m domain.MessageMeta) domain.MessageMeta {
	if m.MailboxID == "" {
		m.MailboxID = mailboxID
	}
	if strings.TrimSpace(m.ID) == "" && strings.TrimSpace(m.ProviderID) != "" {
		m.ID = domain.MessageID(mailboxID, m.ProviderID)
	}
	if len(m.FolderIDs) == 0 {
		m.FolderIDs = []string{}
	}
	return m
}

// messageRow is the list/search row DTO. Fields mirror domain.MessageMeta plus
// the receiving mailbox presentation.
type messageRow struct {
	ID             string           `json:"id"`
	MailboxID      string           `json:"mailboxId"`
	ProviderID     string           `json:"providerId"`
	ThreadID       string           `json:"threadId,omitempty"`
	ThreadKey      string           `json:"threadKey,omitempty"`
	FolderIDs      []string         `json:"folderIds"`
	Subject        string           `json:"subject"`
	FromName       string           `json:"fromName,omitempty"`
	FromAddress    string           `json:"fromAddress"`
	ReplyTo        string           `json:"replyTo,omitempty"`
	To             []domain.Address `json:"to,omitempty"`
	Cc             []domain.Address `json:"cc,omitempty"`
	ListID         string           `json:"listId,omitempty"`
	Snippet        string           `json:"snippet,omitempty"`
	ReceivedAt     time.Time        `json:"receivedAt"`
	DateHeader     *time.Time       `json:"dateHeader,omitempty"`
	Unread         bool             `json:"unread"`
	Flagged        bool             `json:"flagged"`
	Junk           bool             `json:"junk,omitempty"`
	Phishing       bool             `json:"phishing,omitempty"`
	HasAttachments bool             `json:"hasAttachments,omitempty"`
	Size           int64            `json:"size,omitempty"`
	CachedAt       *time.Time       `json:"cachedAt,omitempty"`
	MailboxName    string           `json:"mailboxName"`
	MailboxEmail   string           `json:"mailboxEmail"`
}

func makeMessageRow(m domain.MessageMeta, mailboxName, mailboxEmail string) messageRow {
	if m.MailboxID != "" {
		if strings.TrimSpace(m.ID) == "" && strings.TrimSpace(m.ProviderID) != "" {
			m.ID = domain.MessageID(m.MailboxID, m.ProviderID)
		}
	}
	folders := m.FolderIDs
	if folders == nil {
		folders = []string{}
	}
	return messageRow{
		ID:             m.ID,
		MailboxID:      m.MailboxID,
		ProviderID:     m.ProviderID,
		ThreadID:       m.ThreadID,
		ThreadKey:      m.ThreadKey,
		FolderIDs:      folders,
		Subject:        m.Subject,
		FromName:       m.FromName,
		FromAddress:    m.FromAddress,
		ReplyTo:        m.ReplyTo,
		To:             m.To,
		Cc:             m.Cc,
		ListID:         m.ListID,
		Snippet:        m.Snippet,
		ReceivedAt:     m.ReceivedAt.UTC(),
		DateHeader:     timePtr(m.DateHeader),
		Unread:         m.Unread,
		Flagged:        m.Flagged,
		Junk:           m.Junk,
		Phishing:       m.Phishing,
		HasAttachments: m.HasAttachments,
		Size:           m.Size,
		CachedAt:       timePtr(m.CachedAt),
		MailboxName:    mailboxName,
		MailboxEmail:   mailboxEmail,
	}
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func mailboxesByID(ctx context.Context, core *app.Core) (map[string]domain.Mailbox, error) {
	list, err := core.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]domain.Mailbox, len(list))
	for _, mb := range list {
		out[mb.ID] = mb
	}
	return out, nil
}

type syncStateView struct {
	MailboxID     string     `json:"mailboxId"`
	Scope         string     `json:"scope"`
	FolderID      string     `json:"folderId,omitempty"`
	BaselineDone  bool       `json:"baselineDone"`
	LastSuccessAt *time.Time `json:"lastSuccessAt,omitempty"`
	LastAttemptAt *time.Time `json:"lastAttemptAt,omitempty"`
	LastError     string     `json:"lastError,omitempty"`
	FailureCount  int        `json:"failureCount"`
	NextRunAt     *time.Time `json:"nextRunAt,omitempty"`
	PossibleGap   bool       `json:"possibleGap,omitempty"`
	GapNote       string     `json:"gapNote,omitempty"`
	UpdatedAt     *time.Time `json:"updatedAt,omitempty"`
}

func buildSyncStateViews(states []domain.SyncState) []syncStateView {
	out := make([]syncStateView, 0, len(states))
	for _, st := range states {
		out = append(out, syncStateView{
			MailboxID:     st.MailboxID,
			Scope:         st.Scope,
			FolderID:      st.FolderID,
			BaselineDone:  st.BaselineDone,
			LastSuccessAt: timePtr(st.LastSuccessAt),
			LastAttemptAt: timePtr(st.LastAttemptAt),
			LastError:     sanitizeDetail(st.LastError),
			FailureCount:  st.FailureCount,
			NextRunAt:     timePtr(st.NextRunAt),
			PossibleGap:   st.PossibleGap,
			GapNote:       sanitizeDetail(st.GapNote),
			UpdatedAt:     timePtr(st.UpdatedAt),
		})
	}
	return out
}

type mailboxView struct {
	ID                string                `json:"id"`
	Name              string                `json:"name"`
	Provider          domain.ProviderKind   `json:"provider"`
	Email             string                `json:"email"`
	ProviderAccountID string                `json:"providerAccountId,omitempty"`
	DisplayName       string                `json:"displayName"`
	SortOrder         int                   `json:"sortOrder"`
	Config            domain.ProviderConfig `json:"config"`
	State             domain.MailboxState   `json:"state"`
	StatusMessage     string                `json:"statusMessage,omitempty"`
	LastError         string                `json:"lastError,omitempty"`
	CreatedAt         time.Time             `json:"createdAt"`
	UpdatedAt         time.Time             `json:"updatedAt"`
	HasCredential     bool                  `json:"hasCredential"`
	LastSuccessAt     *time.Time            `json:"lastSuccessAt,omitempty"`
	LastAttemptAt     *time.Time            `json:"lastAttemptAt,omitempty"`
	NextRunAt         *time.Time            `json:"nextRunAt,omitempty"`
	PossibleGap       bool                  `json:"possibleGap"`
	GapNote           string                `json:"gapNote,omitempty"`
	InitialSync       bool                  `json:"initialSync,omitempty"`
	Folders           []domain.Folder       `json:"folders"`
	Sync              []syncStateView       `json:"sync"`
	Progress          *domain.SyncProgress  `json:"progress,omitempty"`
	Running           bool                  `json:"running"`
}

func buildMailboxView(ctx context.Context, core *app.Core, mb *domain.Mailbox) (*mailboxView, error) {
	if mb == nil {
		return nil, domain.Errorf(domain.ErrNotFound, "mailbox not found")
	}
	hasCred := false
	if cred, err := core.Store.Mailboxes().GetCredential(ctx, mb.ID); err == nil {
		hasCred = cred != nil
	} else if !errors.Is(err, domain.ErrNotFound) {
		return nil, err
	}
	states, err := core.Store.SyncStates().ListSyncStates(ctx, mb.ID)
	if err != nil {
		return nil, err
	}
	folders, err := core.Store.Folders().ListFolders(ctx, mb.ID)
	if err != nil {
		return nil, err
	}
	if folders == nil {
		folders = []domain.Folder{}
	}
	return newMailboxView(core, mb, hasCred, states, folders), nil
}

// newMailboxView assembles one mailbox view from already loaded relationships.
func newMailboxView(core *app.Core, mb *domain.Mailbox, hasCred bool, states []domain.SyncState, folders []domain.Folder) *mailboxView {
	view := &mailboxView{
		ID:                mb.ID,
		Name:              mb.Name,
		Provider:          mb.Provider,
		Email:             mb.Email,
		ProviderAccountID: mb.ProviderAccountID,
		DisplayName:       mb.DisplayName,
		SortOrder:         mb.SortOrder,
		Config:            mb.Config,
		State:             mb.State,
		StatusMessage:     sanitizeDetail(mb.StatusMessage),
		LastError:         sanitizeDetail(mb.LastError),
		CreatedAt:         mb.CreatedAt,
		UpdatedAt:         mb.UpdatedAt,
		HasCredential:     hasCred,
		Folders:           folders,
		Sync:              buildSyncStateViews(states),
	}
	var inbox *domain.SyncState
	possibleGap := false
	gapNote := ""
	for i := range states {
		st := &states[i]
		if st.PossibleGap && !possibleGap {
			possibleGap = true
			gapNote = sanitizeDetail(st.GapNote)
		}
		if st.Scope == "inbox" && inbox == nil {
			inbox = st
		}
	}
	if inbox != nil {
		view.LastSuccessAt = timePtr(inbox.LastSuccessAt)
		view.LastAttemptAt = timePtr(inbox.LastAttemptAt)
		view.NextRunAt = timePtr(inbox.NextRunAt)
		if inbox.PossibleGap {
			possibleGap = true
			if note := sanitizeDetail(inbox.GapNote); note != "" {
				gapNote = note
			}
		}
	}
	view.PossibleGap = possibleGap
	view.GapNote = gapNote
	view.InitialSync = inbox == nil || !inbox.BaselineDone
	if core.Sync != nil {
		view.Progress = core.Sync.Progress(mb.ID)
		view.Running = core.Sync.Running(mb.ID)
	}
	return view
}

// buildMailboxViews assembles views for a mailbox list. Stores that support
// bulk reads load credentials, folders and sync states in a bounded number of
// queries; other stores fall back to per-mailbox reads.
func buildMailboxViews(ctx context.Context, core *app.Core, mailboxes []domain.Mailbox) ([]mailboxView, error) {
	if len(mailboxes) == 0 {
		return []mailboxView{}, nil
	}
	batch, ok := core.Store.(domain.MailboxBatchReader)
	if !ok {
		out := make([]mailboxView, 0, len(mailboxes))
		for i := range mailboxes {
			view, err := buildMailboxView(ctx, core, &mailboxes[i])
			if err != nil {
				return nil, err
			}
			out = append(out, *view)
		}
		return out, nil
	}
	ids := make([]string, 0, len(mailboxes))
	for i := range mailboxes {
		ids = append(ids, mailboxes[i].ID)
	}
	credentials, err := batch.CredentialMailboxIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	foldersByMailbox, err := batch.ListFoldersByMailbox(ctx, ids)
	if err != nil {
		return nil, err
	}
	allStates, err := core.Store.SyncStates().ListSyncStates(ctx, "")
	if err != nil {
		return nil, err
	}
	statesByMailbox := make(map[string][]domain.SyncState, len(mailboxes))
	for _, st := range allStates {
		statesByMailbox[st.MailboxID] = append(statesByMailbox[st.MailboxID], st)
	}
	out := make([]mailboxView, 0, len(mailboxes))
	for i := range mailboxes {
		mb := &mailboxes[i]
		folders := foldersByMailbox[mb.ID]
		if folders == nil {
			folders = []domain.Folder{}
		}
		out = append(out, *newMailboxView(core, mb, credentials[mb.ID], statesByMailbox[mb.ID], folders))
	}
	return out, nil
}

func providerOpContext(ctx context.Context, core *app.Core, mailboxID string) (context.Context, context.CancelFunc) {
	timeout := 20
	if core != nil && core.Settings != nil {
		if v, err := core.Settings.Int(ctx, mailboxID, settings.KeyRequestTimeout); err == nil && v > 0 {
			timeout = v
		}
	}
	if timeout < 1 {
		timeout = 1
	}
	if timeout > 120 {
		timeout = 120
	}
	return context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
}

// triggerInboxAsyncFn is the seam used after mailbox mutations so tests can
// observe that an immediate Inbox sync was requested without touching the
// network or the background scheduler.
var triggerInboxAsyncFn = triggerInboxAsync

// triggerInboxForMailbox schedules one immediate Inbox check after a mailbox
// mutation unless background maintenance is paused. The request itself never
// waits for the sync to finish; large initial baselines may span many pages.
func (s *Server) triggerInboxForMailbox(core *app.Core, mailboxID string) {
	if s == nil || s.RT == nil || s.RT.Paused() {
		return
	}
	triggerInboxAsyncFn(core, mailboxID)
}

// triggerInboxForActiveMailbox is the OAuth callback/post-mutation variant
// that only triggers for an active mailbox.
func (s *Server) triggerInboxForActiveMailbox(core *app.Core, mb *domain.Mailbox, mailboxID string) {
	if mb == nil || mb.State != domain.MailboxActive {
		return
	}
	s.triggerInboxForMailbox(core, mailboxID)
}

func triggerInboxAsync(core *app.Core, mailboxID string) {
	if core == nil || core.Sync == nil || strings.TrimSpace(mailboxID) == "" {
		return
	}
	go func() {
		// No overall deadline here: the add/OAuth request has already returned
		// and a large initial baseline may take many provider pages. Each
		// upstream call still carries its own provider timeout.
		if _, err := core.Sync.TriggerInbox(context.Background(), mailboxID); err != nil {
			log.Printf("api: immediate inbox sync for mailbox %s failed: %v", mailboxID, err)
		}
	}()
}

func mapMailProviderError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, factory.ErrReauthorizationRequired) {
		return APIError(http.StatusConflict, "reauthorization_required", "mailbox requires reauthorization")
	}
	return MapError(err)
}

// providerErrorCategory returns a safe machine token for per-item errors.
func providerErrorCategory(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, factory.ErrReauthorizationRequired):
		return "reauthorization_required"
	case errors.Is(err, domain.ErrUnauthorized):
		return "reauthorization_required"
	case errors.Is(err, domain.ErrForbidden):
		return "forbidden"
	case errors.Is(err, domain.ErrNotFound):
		return "not_found"
	case errors.Is(err, domain.ErrUnsupported):
		return "unsupported"
	case errors.Is(err, domain.ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, domain.ErrTooLarge):
		return "too_large"
	case errors.Is(err, domain.ErrConflict):
		return "conflict"
	case errors.Is(err, domain.ErrDisabled):
		return "disabled"
	case errors.Is(err, domain.ErrUnavailable):
		return "unavailable"
	case errors.Is(err, domain.ErrInvalid):
		return "invalid_request"
	}
	return "provider_error"
}

// mailErrorDetail maps an error through the sanitized API envelope.
func mailErrorDetail(err error) (code, detail string) {
	mapped := MapError(err)
	var env *ErrorEnvelope
	if errors.As(mapped, &env) {
		code = strings.TrimSpace(env.Code)
		if code == "" {
			code = strings.TrimSpace(env.Title)
		}
		detail = sanitizeDetail(env.Detail)
	}
	if code == "" {
		code = "provider_error"
	}
	if detail == "" {
		detail = "provider request failed"
	}
	return code, detail
}

// parseSearchTime accepts RFC3339 (with optional fractional seconds) or a
// calendar date. Date-only "before" bounds include the whole day.
func parseSearchTime(raw string, endOfDay bool) (time.Time, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false, nil
	}
	if len(s) > 64 || mailHasControl(s) {
		return time.Time{}, false, domain.ErrInvalid
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), true, nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		t = t.UTC()
		if endOfDay {
			return t.Add(24*time.Hour - time.Nanosecond), true, nil
		}
		return t, true, nil
	}
	return time.Time{}, false, domain.ErrInvalid
}

func parseMessagePageLimit(ctx context.Context, core *app.Core, mailboxID string, requested int) int {
	if requested <= 0 {
		requested = mailDefaultPageLimit
		if core != nil && core.Settings != nil {
			if v, err := core.Settings.Int(ctx, mailboxID, settings.KeyPageSize); err == nil && v > 0 {
				requested = v
			}
		}
	}
	if requested < 1 {
		requested = 1
	}
	if requested > mailMaxPageLimit {
		requested = mailMaxPageLimit
	}
	return requested
}
