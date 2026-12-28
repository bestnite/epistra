package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
	"mail/internal/outbound"
)

type testFolderView struct {
	ProviderID string `json:"providerId"`
	Name       string `json:"name"`
	Role       string `json:"role,omitempty"`
}

type imapTestView struct {
	OK      bool             `json:"ok"`
	Error   string           `json:"error,omitempty"`
	Folders []testFolderView `json:"folders,omitempty"`
}

type smtpTestView struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

type mailboxTestBody struct {
	IMAP    imapTestView     `json:"imap"`
	SMTP    smtpTestView     `json:"smtp"`
	Folders []testFolderView `json:"folders,omitempty"`
}

func testFoldersFromProbe(folders []probeFolder) []testFolderView {
	if len(folders) == 0 {
		return nil
	}
	out := make([]testFolderView, 0, len(folders))
	for _, f := range folders {
		out = append(out, testFolderView{ProviderID: f.ProviderID, Name: f.Name, Role: string(f.Role)})
	}
	return out
}

func (s *Server) runMailboxProbes(ctx context.Context, in *normalizedMailboxInput) probeResults {
	var policy *outbound.Policy
	if s != nil && s.RT != nil {
		policy = s.RT.Policy()
	}
	return runMailboxProbes(ctx, policy, in)
}

func probeResultsToTestBody(res probeResults) mailboxTestBody {
	body := mailboxTestBody{}
	body.IMAP.OK = res.IMAP.OK
	body.IMAP.Error = res.IMAP.Error
	body.SMTP.OK = res.SMTP.OK
	body.SMTP.Error = res.SMTP.Error
	folders := testFoldersFromProbe(res.IMAP.Folders)
	body.IMAP.Folders = folders
	if res.IMAP.OK && len(folders) > 0 {
		body.Folders = folders
	}
	return body
}

type mailboxTestInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    mailboxInputBody
}

type mailboxTestOutput struct {
	Body mailboxTestBody
}

func (s *Server) handleMailboxTest(ctx context.Context, in *mailboxTestInput) (*mailboxTestOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	form, fields := normalizeMailboxInput(&in.Body, false)
	if len(fields) > 0 {
		return nil, ValidationError(fields)
	}
	out := &mailboxTestOutput{}
	out.Body = probeResultsToTestBody(s.runMailboxProbes(ctx, form))
	return out, nil
}

type mailboxCreateInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    mailboxInputBody
}

type mailboxCreateOutput struct {
	Body mailboxView
}

func probeFoldersToDomain(mailboxID string, folders []probeFolder, now time.Time) []domain.Folder {
	raw := make([]domain.Folder, 0, len(folders))
	for i, f := range folders {
		if strings.TrimSpace(f.ProviderID) == "" {
			continue
		}
		name := strings.TrimSpace(f.Name)
		if name == "" {
			name = f.ProviderID
		}
		raw = append(raw, domain.Folder{
			MailboxID:   mailboxID,
			ProviderID:  f.ProviderID,
			Name:        name,
			Role:        f.Role,
			UnreadCount: f.UnreadCount,
			TotalCount:  f.TotalCount,
			CountsKnown: f.CountsKnown,
			SortOrder:   i,
			UpdatedAt:   now,
		})
	}
	return prepareFoldersForStore(mailboxID, raw, now)
}

func (s *Server) handleMailboxCreate(ctx context.Context, in *mailboxCreateInput) (*mailboxCreateOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	form, fields := normalizeMailboxInput(&in.Body, true)
	if len(fields) > 0 {
		return nil, ValidationError(fields)
	}
	probes := s.runMailboxProbes(ctx, form)
	var testFields []domain.FieldError
	if !probes.IMAP.OK {
		msg := probes.IMAP.Error
		if msg == "" {
			msg = "incoming connection test failed"
		}
		testFields = append(testFields, domain.FieldError{Field: "imap", Message: "incoming test failed: " + msg})
	}
	if !probes.SMTP.OK {
		msg := probes.SMTP.Error
		if msg == "" {
			msg = "outgoing connection test failed"
		}
		testFields = append(testFields, domain.FieldError{Field: "smtp", Message: "outgoing test failed: " + msg})
	}
	if len(testFields) > 0 {
		return nil, ValidationError(testFields)
	}

	view, err := s.createMailboxFromProbes(ctx, core, form, probes)
	if err != nil {
		return nil, err
	}
	out := &mailboxCreateOutput{}
	out.Body = *view
	return out, nil
}

// createMailboxFromProbes persists a mailbox after a successful probe, builds
// its view and schedules the immediate first Inbox sync once the transaction
// has committed.
func (s *Server) createMailboxFromProbes(ctx context.Context, core *app.Core, form *normalizedMailboxInput, probes probeResults) (*mailboxView, error) {
	mb, err := createIMAPMailboxFromProbes(ctx, core, form, probes)
	if err != nil {
		return nil, err
	}
	view, err := buildMailboxView(ctx, core, mb)
	if err != nil {
		return nil, MapError(err)
	}
	s.triggerInboxForMailbox(core, mb.ID)
	return view, nil
}

func createIMAPMailboxFromProbes(ctx context.Context, core *app.Core, form *normalizedMailboxInput, probes probeResults) (*domain.Mailbox, error) {
	if core == nil || form == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "service is unavailable")
	}
	if core.Cipher == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "credential encryption is unavailable")
	}
	now := time.Now().UTC()
	mailboxID := domain.NewID("mb")
	mailboxes, err := core.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	nextSort := 0
	for i := range mailboxes {
		if mailboxes[i].SortOrder >= nextSort {
			nextSort = mailboxes[i].SortOrder + 1
		}
	}
	mb := &domain.Mailbox{
		ID:          mailboxID,
		Name:        form.Name,
		Provider:    domain.ProviderIMAP,
		Email:       form.Email,
		DisplayName: form.DisplayName,
		SortOrder:   nextSort,
		Config:      form.providerConfig(),
		State:       domain.MailboxActive,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	secretJSON, err := json.Marshal(form.secrets())
	if err != nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "credential could not be prepared")
	}
	ciphertext, err := core.Cipher.Seal(secretJSON, "mailbox-credential:"+mailboxID)
	if err != nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "credential could not be protected")
	}
	cred := &domain.MailboxCredential{
		MailboxID:  mailboxID,
		Kind:       "imap_smtp",
		Ciphertext: ciphertext,
		UpdatedAt:  now,
	}
	folders := probeFoldersToDomain(mailboxID, probes.IMAP.Folders, now)
	if err := core.Store.InTx(ctx, func(st domain.Store) error {
		if err := st.Mailboxes().CreateMailbox(ctx, mb); err != nil {
			return err
		}
		if err := st.Mailboxes().PutCredential(ctx, cred); err != nil {
			return err
		}
		if len(folders) > 0 {
			if err := st.Folders().ReplaceFolders(ctx, mailboxID, folders); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, MapError(err)
	}
	if core.Factory != nil {
		invalidateFactoryToken(core.Factory, mailboxID)
	}
	return mb, nil
}

type mailboxListInput struct {
	Session string `cookie:"mail_session"`
}

type mailboxListOutput struct {
	Body []mailboxView
}

func (s *Server) handleMailboxList(ctx context.Context, in *mailboxListInput) (*mailboxListOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	mailboxes, err := core.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	views, err := buildMailboxViews(ctx, core, mailboxes)
	if err != nil {
		return nil, MapError(err)
	}
	out := &mailboxListOutput{}
	out.Body = views
	return out, nil
}

type mailboxGetInput struct {
	Session string `cookie:"mail_session"`
	ID      string `path:"id"`
}

type mailboxGetOutput struct {
	Body mailboxView
}

func (s *Server) handleMailboxGet(ctx context.Context, in *mailboxGetInput) (*mailboxGetOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	mb, err := loadMailbox(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	view, err := buildMailboxView(ctx, core, mb)
	if err != nil {
		return nil, MapError(err)
	}
	out := &mailboxGetOutput{}
	out.Body = *view
	return out, nil
}

func loadMailbox(ctx context.Context, core *app.Core, id string) (*domain.Mailbox, error) {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 512 || mailHasControl(id) {
		return nil, APIError(http.StatusNotFound, "not_found", "mailbox not found")
	}
	mb, err := core.Store.Mailboxes().GetMailbox(ctx, id)
	if err != nil || mb == nil {
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return nil, MapError(err)
		}
		return nil, APIError(http.StatusNotFound, "not_found", "mailbox not found")
	}
	return mb, nil
}

type mailboxPatchInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    struct {
		Name          *string            `json:"name,omitempty"`
		DisplayName   *string            `json:"displayName,omitempty"`
		SortOrder     *int               `json:"sortOrder,omitempty"`
		SentPolicy    *string            `json:"sentPolicy,omitempty"`
		SentFolderID  *string            `json:"sentFolderId,omitempty"`
		FolderMapping *map[string]string `json:"folderMapping,omitempty"`
	}
}

type mailboxMutationOutput struct {
	Body mailboxView
}

func (s *Server) handleMailboxPatch(ctx context.Context, in *mailboxPatchInput) (*mailboxMutationOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	mb, err := loadMailbox(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	var fields []domain.FieldError
	if in.Body.Name != nil {
		name := strings.TrimSpace(*in.Body.Name)
		if name == "" {
			fields = append(fields, domain.FieldError{Field: "name", Message: "name is required"})
		} else if len(name) > mailMaxNameLen || mailHasControl(name) {
			fields = append(fields, domain.FieldError{Field: "name", Message: "name is invalid"})
		} else {
			mb.Name = name
		}
	}
	if in.Body.DisplayName != nil {
		display := strings.TrimSpace(*in.Body.DisplayName)
		if len(display) > mailMaxNameLen || mailHasControl(display) {
			fields = append(fields, domain.FieldError{Field: "displayName", Message: "displayName is invalid"})
		} else {
			mb.DisplayName = display
		}
	}
	if in.Body.SortOrder != nil {
		sortOrder := *in.Body.SortOrder
		if sortOrder < 0 || sortOrder > 1000000 {
			fields = append(fields, domain.FieldError{Field: "sortOrder", Message: "sortOrder must be between 0 and 1000000"})
		} else {
			mb.SortOrder = sortOrder
		}
	}

	isIMAP := mb.Provider == domain.ProviderIMAP
	if isIMAP {
		if mb.Config.IMAP == nil {
			mb.Config.IMAP = &domain.IMAPConfig{}
		}
		policy := strings.TrimSpace(mb.Config.IMAP.SentPolicy)
		if policy == "" {
			policy = strings.TrimSpace(mb.Config.SentPolicy)
		}
		if policy == "" {
			policy = "server"
		}
		if in.Body.SentPolicy != nil {
			p := strings.TrimSpace(*in.Body.SentPolicy)
			if p != "server" && p != "append" {
				fields = append(fields, domain.FieldError{Field: "sentPolicy", Message: `sentPolicy must be "server" or "append"`})
			} else {
				policy = p
			}
		}
		folderID := strings.TrimSpace(mb.Config.IMAP.SentFolderID)
		if !strings.EqualFold(policy, "append") {
			folderID = ""
		}
		if in.Body.SentFolderID != nil {
			fid := strings.TrimSpace(*in.Body.SentFolderID)
			if len(fid) > mailMaxFieldLen || mailHasControl(fid) {
				fields = append(fields, domain.FieldError{Field: "sentFolderId", Message: "sentFolderId is invalid"})
			} else if fid != "" && !strings.EqualFold(policy, "append") {
				fields = append(fields, domain.FieldError{Field: "sentFolderId", Message: "sentFolderId requires sentPolicy append"})
			} else {
				folderID = fid
			}
		}
		if in.Body.FolderMapping != nil {
			mapping, mapFields := normalizeFolderMapping(*in.Body.FolderMapping)
			if len(mapFields) > 0 {
				fields = append(fields, mapFields...)
			} else if mapping != nil {
				folders, ferr := core.Store.Folders().ListFolders(ctx, mb.ID)
				if ferr != nil {
					return nil, MapError(ferr)
				}
				mb.Config.FolderMapping = resolveFolderMappingValues(mapping, folders)
			} else {
				mb.Config.FolderMapping = nil
			}
		}
		mb.Config.SentPolicy = policy
		if mb.Config.IMAP != nil {
			mb.Config.IMAP.SentPolicy = policy
			mb.Config.IMAP.SentFolderID = folderID
		}
	} else {
		if in.Body.SentPolicy != nil {
			p := strings.TrimSpace(*in.Body.SentPolicy)
			if p != "provider" {
				fields = append(fields, domain.FieldError{Field: "sentPolicy", Message: `sentPolicy must be "provider" for this mailbox`})
			}
		}
		if in.Body.SentFolderID != nil && strings.TrimSpace(*in.Body.SentFolderID) != "" {
			fields = append(fields, domain.FieldError{Field: "sentFolderId", Message: "sentFolderId is not supported for this provider"})
		}
		if in.Body.FolderMapping != nil {
			if _, mapFields := normalizeFolderMapping(*in.Body.FolderMapping); len(mapFields) > 0 {
				fields = append(fields, mapFields...)
			} else if len(*in.Body.FolderMapping) > 0 {
				fields = append(fields, domain.FieldError{Field: "folderMapping", Message: "folderMapping is not supported for this provider"})
			}
		}
		mb.Config.SentPolicy = "provider"
	}
	if len(fields) > 0 {
		return nil, ValidationError(fields)
	}
	mb.UpdatedAt = time.Now().UTC()
	if err := core.Store.Mailboxes().UpdateMailbox(ctx, mb); err != nil {
		return nil, MapError(err)
	}
	view, err := buildMailboxView(ctx, core, mb)
	if err != nil {
		return nil, MapError(err)
	}
	out := &mailboxMutationOutput{}
	out.Body = *view
	return out, nil
}

type mailboxDeleteInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Force   bool   `query:"force"`
	Discard bool   `query:"discard"`
}

type mailboxDeleteOutput struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

func countEditableDrafts(ctx context.Context, core *app.Core, mailboxID string) (int, error) {
	return core.Store.Drafts().CountEditableDrafts(ctx, mailboxID)
}

func listAllDraftIDs(ctx context.Context, drafts domain.DraftRepo, mailboxID string) ([]string, error) {
	var ids []string
	const page = 500
	for offset := 0; ; {
		drafts, err := drafts.ListDrafts(ctx, mailboxID, page, offset)
		if err != nil {
			return nil, err
		}
		for _, d := range drafts {
			if d.MailboxID == mailboxID {
				ids = append(ids, d.ID)
			}
		}
		if len(drafts) < page {
			break
		}
		offset += len(drafts)
		if offset > 100000 {
			break
		}
	}
	return ids, nil
}

// mailboxTokenInvalidator is the minimal factory capability needed after a
// mailbox credential is removed so cached provider access tokens do not
// outlive the deleted credential.
type mailboxTokenInvalidator interface {
	InvalidateToken(mailboxID string)
}

func invalidateFactoryToken(capability any, mailboxID string) {
	if capability == nil || mailboxID == "" {
		return
	}
	if invalidator, ok := capability.(mailboxTokenInvalidator); ok {
		invalidator.InvalidateToken(mailboxID)
	}
}

func (s *Server) handleMailboxDelete(ctx context.Context, in *mailboxDeleteInput) (*mailboxDeleteOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := s.requireFresh(ctx, core, sess); err != nil {
		return nil, err
	}
	// Deletion runs under the exclusive request gate so no upload, draft save
	// or send can race the row and file cleanup below.
	releaseGate := s.RT.EnterExclusive()
	defer releaseGate()
	if _, err := loadMailbox(ctx, core, in.ID); err != nil {
		return nil, err
	}
	mailboxID := in.ID
	bypassBlockers := in.Force && in.Discard
	if !bypassBlockers {
		unresolved, err := core.Store.Attempts().CountUnresolvedByMailbox(ctx, mailboxID)
		if err != nil {
			return nil, MapError(err)
		}
		draftCount, err := countEditableDrafts(ctx, core, mailboxID)
		if err != nil {
			return nil, MapError(err)
		}
		if unresolved > 0 || draftCount > 0 {
			return nil, APIErrorExtra(http.StatusConflict, "mailbox_busy",
				"mailbox has unresolved sends or local drafts",
				map[string]any{"unresolvedAttempts": unresolved, "draftCount": draftCount})
		}
	}
	if core.Realtime != nil {
		core.Realtime.RemoveMailbox(ctx, mailboxID)
	}

	var storageKeys []string
	if err := core.Store.InTx(ctx, func(st domain.Store) error {
		draftIDs, err := listAllDraftIDs(ctx, st.Drafts(), mailboxID)
		if err != nil {
			return err
		}
		uploads, err := st.Uploads().ListAllUploads(ctx)
		if err != nil {
			return err
		}
		uploadIDs := make([]string, 0)
		for _, u := range uploads {
			if u.MailboxID != mailboxID {
				continue
			}
			uploadIDs = append(uploadIDs, u.ID)
			if key := strings.TrimSpace(u.StorageKey); key != "" {
				storageKeys = append(storageKeys, key)
			}
		}
		for _, id := range uploadIDs {
			if err := st.Uploads().DeleteUpload(ctx, id); err != nil {
				return err
			}
		}
		for _, id := range draftIDs {
			if err := st.Drafts().DeleteDraft(ctx, id); err != nil {
				return err
			}
		}
		if err := st.Attempts().DeleteAttemptsByMailbox(ctx, mailboxID); err != nil {
			return err
		}
		if err := st.Jobs().DeleteJobsByMailbox(ctx, mailboxID); err != nil {
			return err
		}
		if err := st.Links().DeleteLinksByMailbox(ctx, mailboxID); err != nil {
			return err
		}
		if ts, ok := st.(domain.TelegramInteractionStore); ok {
			if err := ts.TelegramActions().DeleteTelegramActionsByMailbox(ctx, mailboxID); err != nil {
				return err
			}
		}
		if err := st.Arrivals().DeleteArrivals(ctx, mailboxID); err != nil {
			return err
		}
		if err := st.SyncStates().DeleteSyncStates(ctx, mailboxID); err != nil {
			return err
		}
		rules, err := st.Rules().ListRules(ctx)
		if err != nil {
			return err
		}
		for _, rule := range rules {
			if rule.MailboxID == mailboxID {
				if err := st.Rules().DeleteRule(ctx, rule.ID); err != nil {
					return err
				}
			}
		}
		if err := st.Settings().DeleteOwner(ctx, mailboxID); err != nil {
			return err
		}
		if err := st.Unsubscribes().DeleteUnsubscribeAttemptsByMailbox(ctx, mailboxID); err != nil {
			return err
		}
		if err := st.Receipts().DeleteReceiptsByMailbox(ctx, mailboxID); err != nil {
			return err
		}
		if qs, ok := st.(domain.MutationQueueStore); ok {
			if err := qs.MutationJobs().DeleteMutationJobsByMailbox(ctx, mailboxID); err != nil {
				return err
			}
		}
		if err := st.Folders().DeleteFolders(ctx, mailboxID); err != nil {
			return err
		}
		if err := st.Messages().DeleteMessagesByMailbox(ctx, mailboxID); err != nil {
			return err
		}
		if err := st.Mailboxes().DeleteCredential(ctx, mailboxID); err != nil {
			return err
		}
		return st.Mailboxes().DeleteMailbox(ctx, mailboxID)
	}); err != nil {
		return nil, MapError(err)
	}
	if core.Factory != nil {
		invalidateFactoryToken(core.Factory, mailboxID)
	}
	// Rows are gone; stop in-memory sync state and remove private files as a
	// best-effort cleanup. A failed file removal leaves an unreferenced file,
	// never a live row pointing at a deleted file.
	if core.Sync != nil {
		_ = core.Sync.OnMailboxRemoved(ctx, mailboxID)
	}
	if core.Offline != nil {
		core.Offline.OnMailboxRemoved(ctx, mailboxID)
	}
	if core.HeaderIndex != nil {
		core.HeaderIndex.OnMailboxRemoved(ctx, mailboxID)
	}
	if core.Mutations != nil {
		_ = core.Mutations.ForgetMailbox(ctx, mailboxID)
	}
	if core.Reader != nil {
		_, _ = core.Reader.ClearContentCache(ctx, mailboxID)
	}
	for _, key := range storageKeys {
		if core.Files != nil {
			_ = core.Files.Delete(key)
		}
	}
	out := &mailboxDeleteOutput{}
	out.Body.OK = true
	return out, nil
}

type mailboxIDInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
}

func (s *Server) handleMailboxPause(ctx context.Context, in *mailboxIDInput) (*mailboxMutationOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	mb, err := loadMailbox(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	if mb.State != domain.MailboxPaused {
		mb.State = domain.MailboxPaused
		mb.UpdatedAt = time.Now().UTC()
		if err := core.Store.Mailboxes().UpdateMailbox(ctx, mb); err != nil {
			return nil, MapError(err)
		}
	}
	view, err := buildMailboxView(ctx, core, mb)
	if err != nil {
		return nil, MapError(err)
	}
	out := &mailboxMutationOutput{}
	out.Body = *view
	return out, nil
}

func (s *Server) handleMailboxResume(ctx context.Context, in *mailboxIDInput) (*mailboxMutationOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	mb, err := loadMailbox(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	if mb.State == domain.MailboxNeedsReauth {
		return nil, APIError(http.StatusConflict, "auth_required", "mailbox requires reauthorization")
	}
	if _, err := core.Store.Mailboxes().GetCredential(ctx, mb.ID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, APIError(http.StatusConflict, "auth_required", "mailbox requires reauthorization")
		}
		return nil, MapError(err)
	}
	changed := false
	if mb.State != domain.MailboxActive {
		mb.State = domain.MailboxActive
		mb.LastError = ""
		mb.StatusMessage = ""
		mb.UpdatedAt = time.Now().UTC()
		if err := core.Store.Mailboxes().UpdateMailbox(ctx, mb); err != nil {
			return nil, MapError(err)
		}
		changed = true
	}
	view, err := buildMailboxView(ctx, core, mb)
	if err != nil {
		return nil, MapError(err)
	}
	if changed {
		s.triggerInboxForMailbox(core, mb.ID)
	}
	out := &mailboxMutationOutput{}
	out.Body = *view
	return out, nil
}

type mailboxReconnectBody struct {
	OK                bool                   `json:"ok"`
	AuthorizeURL      string                 `json:"authorizeUrl,omitempty"`
	ID                string                 `json:"id,omitempty"`
	Name              string                 `json:"name,omitempty"`
	Provider          domain.ProviderKind    `json:"provider,omitempty"`
	Email             string                 `json:"email,omitempty"`
	ProviderAccountID string                 `json:"providerAccountId,omitempty"`
	DisplayName       string                 `json:"displayName,omitempty"`
	SortOrder         int                    `json:"sortOrder,omitempty"`
	Config            *domain.ProviderConfig `json:"config,omitempty"`
	State             domain.MailboxState    `json:"state,omitempty"`
	StatusMessage     string                 `json:"statusMessage,omitempty"`
	LastError         string                 `json:"lastError,omitempty"`
	CreatedAt         time.Time              `json:"createdAt,omitempty"`
	UpdatedAt         time.Time              `json:"updatedAt,omitempty"`
	HasCredential     bool                   `json:"hasCredential,omitempty"`
	LastSuccessAt     *time.Time             `json:"lastSuccessAt,omitempty"`
	LastAttemptAt     *time.Time             `json:"lastAttemptAt,omitempty"`
	NextRunAt         *time.Time             `json:"nextRunAt,omitempty"`
	PossibleGap       bool                   `json:"possibleGap,omitempty"`
	GapNote           string                 `json:"gapNote,omitempty"`
	InitialSync       bool                   `json:"initialSync,omitempty"`
	Folders           []domain.Folder        `json:"folders,omitempty"`
	Sync              []syncStateView        `json:"sync,omitempty"`
	Progress          *domain.SyncProgress   `json:"progress,omitempty"`
	Running           bool                   `json:"running,omitempty"`
}

type mailboxReconnectOutput struct {
	Body mailboxReconnectBody
}

func reconnectBodyFromView(view *mailboxView, authorizeURL string) mailboxReconnectBody {
	body := mailboxReconnectBody{
		OK:            true,
		AuthorizeURL:  authorizeURL,
		HasCredential: view.HasCredential,
		LastSuccessAt: view.LastSuccessAt,
		LastAttemptAt: view.LastAttemptAt,
		NextRunAt:     view.NextRunAt,
		PossibleGap:   view.PossibleGap,
		GapNote:       view.GapNote,
		InitialSync:   view.InitialSync,
		Folders:       view.Folders,
		Sync:          view.Sync,
		Progress:      view.Progress,
		Running:       view.Running,
	}
	body.ID = view.ID
	body.Name = view.Name
	body.Provider = view.Provider
	body.Email = view.Email
	body.ProviderAccountID = view.ProviderAccountID
	body.DisplayName = view.DisplayName
	body.SortOrder = view.SortOrder
	cfg := view.Config
	body.Config = &cfg
	body.State = view.State
	body.StatusMessage = view.StatusMessage
	body.LastError = view.LastError
	body.CreatedAt = view.CreatedAt
	body.UpdatedAt = view.UpdatedAt
	return body
}

func (s *Server) handleMailboxReconnect(ctx context.Context, in *mailboxIDInput) (*mailboxReconnectOutput, error) {
	sess, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	mb, err := loadMailbox(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	authorizeURL := ""
	switch mb.Provider {
	case domain.ProviderGmail, domain.ProviderGraph:
		if core.OAuth == nil {
			return nil, APIError(http.StatusServiceUnavailable, "unavailable", "OAuth is unavailable")
		}
		authorizeURL, err = core.OAuth.AuthorizationURL(ctx, sess.ID, string(mb.Provider), mb.ID)
		if err != nil {
			return nil, MapError(err)
		}
	case domain.ProviderIMAP:
		if _, err := core.Store.Mailboxes().GetCredential(ctx, mb.ID); err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				return nil, APIError(http.StatusConflict, "auth_required", "mailbox requires credentials")
			}
			return nil, MapError(err)
		}
		mb.LastError = ""
		mb.StatusMessage = ""
		if mb.State != domain.MailboxPaused {
			mb.State = domain.MailboxActive
		}
		mb.UpdatedAt = time.Now().UTC()
		if err := core.Store.Mailboxes().UpdateMailbox(ctx, mb); err != nil {
			return nil, MapError(err)
		}
		s.triggerInboxForActiveMailbox(core, mb, mb.ID)
	default:
		return nil, FieldError("provider", "provider is not supported")
	}
	view, err := buildMailboxView(ctx, core, mb)
	if err != nil {
		return nil, MapError(err)
	}
	out := &mailboxReconnectOutput{}
	out.Body = reconnectBodyFromView(view, authorizeURL)
	return out, nil
}

type mailboxClearCacheOutput struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

func (s *Server) handleMailboxClearCache(ctx context.Context, in *mailboxIDInput) (*mailboxClearCacheOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if _, err := loadMailbox(ctx, core, in.ID); err != nil {
		return nil, err
	}
	if core.Sync == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "sync is unavailable")
	}
	if err := core.Sync.ClearCache(ctx, in.ID); err != nil {
		return nil, MapError(err)
	}
	if core.HeaderIndex != nil {
		core.HeaderIndex.OnCacheCleared(ctx, in.ID)
	}
	out := &mailboxClearCacheOutput{}
	out.Body.OK = true
	return out, nil
}

type mailboxRefreshResponse struct {
	MailboxID string `json:"mailboxId"`
	Started   bool   `json:"started"`
	Coalesced bool   `json:"coalesced"`
	Skipped   bool   `json:"skipped"`
	Reason    string `json:"reason,omitempty"`
}

type mailboxRefreshOutput struct {
	Body mailboxRefreshResponse
}

func (s *Server) handleMailboxRefresh(ctx context.Context, in *mailboxIDInput) (*mailboxRefreshOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	body, err := s.refreshMailbox(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	return &mailboxRefreshOutput{Body: body}, nil
}

// refreshMailbox is the shared coalesced inbox-trigger used by the HTTP
// handler and the MCP refresh_mailbox tool.
func (s *Server) refreshMailbox(ctx context.Context, core *app.Core, mailboxID string) (mailboxRefreshResponse, error) {
	if _, err := loadMailbox(ctx, core, mailboxID); err != nil {
		return mailboxRefreshResponse{}, err
	}
	if core.Sync == nil {
		return mailboxRefreshResponse{}, APIError(http.StatusServiceUnavailable, "unavailable", "sync is unavailable")
	}
	if s.RT.Paused() {
		return mailboxRefreshResponse{}, APIError(http.StatusConflict, "workers_paused", "background workers are paused")
	}
	res, err := core.Sync.StartInbox(ctx, mailboxID)
	if err != nil {
		return mailboxRefreshResponse{}, MapError(err)
	}
	if res.Skipped && res.Reason == "paused" && s.RT.Paused() {
		return mailboxRefreshResponse{}, APIError(http.StatusConflict, "workers_paused", "background workers are paused")
	}
	return mailboxRefreshResponse{
		MailboxID: res.MailboxID,
		Started:   res.Started,
		Coalesced: res.Coalesced,
		Skipped:   res.Skipped,
		Reason:    res.Reason,
	}, nil
}

type mailboxSyncOutput struct {
	Body struct {
		MailboxID   string               `json:"mailboxId"`
		States      []syncStateView      `json:"states"`
		Paused      bool                 `json:"paused"`
		PossibleGap bool                 `json:"possibleGap"`
		Progress    *domain.SyncProgress `json:"progress,omitempty"`
	}
}

func (s *Server) handleMailboxSync(ctx context.Context, in *mailboxGetInput) (*mailboxSyncOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	mb, err := loadMailbox(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	states, err := core.Store.SyncStates().ListSyncStates(ctx, mb.ID)
	if err != nil {
		return nil, MapError(err)
	}
	views := buildSyncStateViews(states)
	possibleGap := false
	for _, st := range states {
		if st.PossibleGap {
			possibleGap = true
			break
		}
	}
	out := &mailboxSyncOutput{}
	out.Body.MailboxID = mb.ID
	out.Body.States = views
	out.Body.Paused = s.RT.Paused()
	out.Body.PossibleGap = possibleGap
	if core.Sync != nil {
		out.Body.Progress = core.Sync.Progress(mb.ID)
	}
	return out, nil
}

type mailboxFoldersOutput struct {
	Body struct {
		Folders     []domain.Folder `json:"folders"`
		CountsKnown bool            `json:"countsKnown"`
	}
}

func (s *Server) loadMailboxFolders(ctx context.Context, core *app.Core, mb *domain.Mailbox) ([]domain.Folder, error) {
	folders, err := core.Store.Folders().ListFolders(ctx, mb.ID)
	if err != nil {
		return nil, MapError(err)
	}
	if len(folders) > 0 {
		return folders, nil
	}
	if mb.State == domain.MailboxNeedsReauth {
		return nil, APIError(http.StatusConflict, "reauthorization_required", "mailbox requires reauthorization")
	}
	if core.Factory == nil {
		return []domain.Folder{}, nil
	}
	opCtx, cancel := providerOpContext(ctx, core, mb.ID)
	defer cancel()
	prov, err := core.Factory.ForMailbox(opCtx, mb)
	if err != nil {
		return nil, mapMailProviderError(err)
	}
	defer prov.Close()
	remote, err := prov.ListFolders(opCtx)
	if err != nil {
		return nil, mapMailProviderError(err)
	}
	prepared := prepareFoldersForStore(mb.ID, remote, time.Now().UTC())
	if len(prepared) > 0 {
		if err := core.Store.Folders().ReplaceFolders(ctx, mb.ID, prepared); err != nil {
			return nil, MapError(err)
		}
		folders, err = core.Store.Folders().ListFolders(ctx, mb.ID)
		if err != nil {
			return nil, MapError(err)
		}
		return folders, nil
	}
	return []domain.Folder{}, nil
}

func (s *Server) handleMailboxFolders(ctx context.Context, in *mailboxGetInput) (*mailboxFoldersOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	mb, err := loadMailbox(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	folders, err := s.loadMailboxFolders(ctx, core, mb)
	if err != nil {
		return nil, err
	}
	if folders == nil {
		folders = []domain.Folder{}
	}
	countsKnown := len(folders) > 0
	for _, f := range folders {
		if !f.CountsKnown {
			countsKnown = false
			break
		}
	}
	out := &mailboxFoldersOutput{}
	out.Body.Folders = folders
	out.Body.CountsKnown = countsKnown
	return out, nil
}

type mailboxOlderInput struct {
	Session   string `cookie:"mail_session"`
	ID        string `path:"id"`
	FolderID  string `path:"folderId"`
	PageToken string `query:"pageToken"`
	Limit     int    `query:"limit"`
}

type mailboxOlderPage struct {
	Messages      []messageRow `json:"messages"`
	NextPageToken string       `json:"nextPageToken,omitempty"`
	TotalCount    int          `json:"totalCount,omitempty"`
	UnreadCount   int          `json:"unreadCount,omitempty"`
	CountsKnown   bool         `json:"countsKnown"`
	Partial       bool         `json:"partial,omitempty"`
	Warning       string       `json:"warning,omitempty"`
}

type mailboxOlderOutput struct {
	Body mailboxOlderPage
}

func (s *Server) handleMailboxFolderOlder(ctx context.Context, in *mailboxOlderInput) (*mailboxOlderOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	mb, err := loadMailbox(ctx, core, in.ID)
	if err != nil {
		return nil, err
	}
	if mb.State == domain.MailboxNeedsReauth {
		return nil, APIError(http.StatusConflict, "reauthorization_required", "mailbox requires reauthorization")
	}
	folderID := strings.TrimSpace(in.FolderID)
	if folderID == "" || len(folderID) > mailMaxFieldLen || mailHasControl(folderID) {
		return nil, FieldError("folderId", "folderId is invalid")
	}
	pageToken := strings.TrimSpace(in.PageToken)
	if len(pageToken) > mailMaxPageTokenLen || mailHasControl(pageToken) {
		return nil, FieldError("pageToken", "pageToken is invalid")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if core.Factory == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "provider is unavailable")
	}
	folders, err := core.Store.Folders().ListFolders(ctx, mb.ID)
	if err != nil {
		return nil, MapError(err)
	}
	providerFolderID := resolveProviderFolderID(folders, folderID)
	opCtx, cancel := providerOpContext(ctx, core, mb.ID)
	defer cancel()
	prov, err := core.Factory.ForMailbox(opCtx, mb)
	if err != nil {
		return nil, mapMailProviderError(err)
	}
	defer prov.Close()
	page, err := prov.ListFolderPage(opCtx, providerFolderID, pageToken, limit)
	if err != nil {
		return nil, mapMailProviderError(err)
	}
	rows := make([]messageRow, 0, len(page.Messages))
	for _, raw := range page.Messages {
		meta := normalizeFetchedMessageMeta(mb.ID, raw)
		if strings.TrimSpace(meta.ID) == "" {
			continue
		}
		rows = append(rows, makeMessageRow(meta, mb.Name, mb.Email))
	}
	out := &mailboxOlderOutput{}
	out.Body.Messages = rows
	out.Body.NextPageToken = page.NextPageToken
	out.Body.TotalCount = page.TotalCount
	out.Body.UnreadCount = page.UnreadCount
	out.Body.CountsKnown = page.CountsKnown
	out.Body.Partial = page.Partial
	out.Body.Warning = sanitizeDetail(page.Warning)
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "mailboxes-test",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/test",
			Summary:     "Test incoming IMAP and outgoing SMTP without sending mail",
			Tags:        []string{"mailboxes"},
			Errors:      []int{400, 401, 403, 409, 422, 503},
		}), s.handleMailboxTest)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID:   "mailboxes-create",
			Method:        http.MethodPost,
			Path:          "/api/mailboxes",
			Summary:       "Create an IMAP/SMTP mailbox after testing both directions",
			Tags:          []string{"mailboxes"},
			DefaultStatus: http.StatusCreated,
			Errors:        []int{400, 401, 403, 409, 422, 503},
		}), s.handleMailboxCreate)

		huma.Register(api, huma.Operation{
			OperationID: "mailboxes-list",
			Method:      http.MethodGet,
			Path:        "/api/mailboxes",
			Summary:     "List connected mailboxes",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 409, 503},
		}, s.handleMailboxList)

		huma.Register(api, huma.Operation{
			OperationID: "mailboxes-get",
			Method:      http.MethodGet,
			Path:        "/api/mailboxes/{id}",
			Summary:     "Read one connected mailbox",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 404, 503},
		}, s.handleMailboxGet)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "mailboxes-patch",
			Method:      http.MethodPatch,
			Path:        "/api/mailboxes/{id}",
			Summary:     "Update mailbox identity, folder mapping or sent policy",
			Tags:        []string{"mailboxes"},
			Errors:      []int{400, 401, 403, 404, 409, 422, 503},
		}), s.handleMailboxPatch)

		huma.Register(api, huma.Operation{
			OperationID: "mailboxes-delete",
			Method:      http.MethodDelete,
			Path:        "/api/mailboxes/{id}",
			Summary:     "Remove a mailbox and its local data",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleMailboxDelete)

		huma.Register(api, huma.Operation{
			OperationID: "mailboxes-pause",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/pause",
			Summary:     "Pause background checks for a mailbox",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleMailboxPause)

		huma.Register(api, huma.Operation{
			OperationID: "mailboxes-resume",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/resume",
			Summary:     "Resume background checks for a mailbox",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleMailboxResume)

		huma.Register(api, huma.Operation{
			OperationID: "mailboxes-reconnect",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/reconnect",
			Summary:     "Reconnect a mailbox or return an OAuth authorization URL",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 422, 503},
		}, s.handleMailboxReconnect)

		huma.Register(api, huma.Operation{
			OperationID: "mailboxes-clear-cache",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/clear-cache",
			Summary:     "Clear cached metadata and checkpoints for a mailbox",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleMailboxClearCache)

		huma.Register(api, huma.Operation{
			OperationID: "mailboxes-refresh",
			Method:      http.MethodPost,
			Path:        "/api/mailboxes/{id}/refresh",
			Summary:     "Run a coalesced manual Inbox check",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 403, 404, 409, 503, 504},
		}, s.handleMailboxRefresh)

		huma.Register(api, huma.Operation{
			OperationID: "mailboxes-sync",
			Method:      http.MethodGet,
			Path:        "/api/mailboxes/{id}/sync",
			Summary:     "Report sync state for a mailbox",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 404, 503},
		}, s.handleMailboxSync)

		huma.Register(api, huma.Operation{
			OperationID: "mailboxes-folders",
			Method:      http.MethodGet,
			Path:        "/api/mailboxes/{id}/folders",
			Summary:     "List folders for a mailbox",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 404, 409, 503, 504},
		}, s.handleMailboxFolders)

		huma.Register(api, huma.Operation{
			OperationID: "mailboxes-folder-older",
			Method:      http.MethodGet,
			Path:        "/api/mailboxes/{id}/folders/{folderId}/older",
			Summary:     "Fetch an older provider page for one folder",
			Tags:        []string{"mailboxes"},
			Errors:      []int{401, 404, 409, 422, 503, 504},
		}, s.handleMailboxFolderOlder)
	})
}
