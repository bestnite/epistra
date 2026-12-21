package api

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"mail/internal/app"
	"mail/internal/domain"
)

type statusDatabase struct {
	Engine  string `json:"engine"`
	Healthy bool   `json:"healthy"`
	Message string `json:"message,omitempty"`
}

type statusMailbox struct {
	ID            string                      `json:"id"`
	Name          string                      `json:"name"`
	Provider      string                      `json:"provider"`
	Email         string                      `json:"email"`
	State         string                      `json:"state"`
	LastSuccessAt *time.Time                  `json:"lastSuccessAt,omitempty"`
	LastAttemptAt *time.Time                  `json:"lastAttemptAt,omitempty"`
	NextRunAt     *time.Time                  `json:"nextRunAt,omitempty"`
	LastError     string                      `json:"lastError,omitempty"`
	PossibleGap   bool                        `json:"possibleGap,omitempty"`
	GapNote       string                      `json:"gapNote,omitempty"`
	InitialSync   bool                        `json:"initialSync"`
	Running       bool                        `json:"running"`
	Progress      *domain.SyncProgress        `json:"progress,omitempty"`
	Archive       *domain.ArchiveProgress     `json:"archive,omitempty"`
	HeaderIndex   *domain.HeaderIndexProgress `json:"headerIndex,omitempty"`
	Realtime      *statusRealtime             `json:"realtime,omitempty"`
}

type statusRealtime struct {
	State     string `json:"state,omitempty"`
	LastError string `json:"lastError,omitempty"`
}

// apiStatusSyncStateView is the sanitized checkpoint view exposed by the API. Provider
// cursors and raw provider identifiers are intentionally omitted.
type apiStatusSyncStateView struct {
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

type statusNotifications struct {
	PendingJobs int64 `json:"pendingJobs"`
	FailedJobs  int64 `json:"failedJobs"`
}

type statusResponse struct {
	Version         string                   `json:"version"`
	StartedAt       *time.Time               `json:"startedAt,omitempty"`
	SetupComplete   bool                     `json:"setupComplete"`
	Ready           bool                     `json:"ready"`
	InitError       string                   `json:"initError,omitempty"`
	Database        statusDatabase           `json:"database"`
	WorkersPaused   bool                     `json:"workersPaused"`
	Mailboxes       []statusMailbox          `json:"mailboxes"`
	SyncStates      []apiStatusSyncStateView `json:"syncStates"`
	Cache           domain.CacheStats        `json:"cache"`
	Notifications   statusNotifications      `json:"notifications"`
	PendingListener *pendingListenerView     `json:"pendingListener,omitempty"`
}

func apiTimePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

type statusOutput struct {
	Body *statusResponse
}

func (s *Server) handleStatus(ctx context.Context, in *struct {
	Session string `cookie:"mail_session"`
}) (*statusOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	resp, err := s.buildStatus(ctx, core)
	if err != nil {
		return nil, err
	}
	return &statusOutput{Body: resp}, nil
}

// buildStatus is the shared status snapshot used by the HTTP status endpoint
// and the MCP get_mail_status tool.
func (s *Server) buildStatus(ctx context.Context, core *app.Core) (*statusResponse, error) {
	resp := &statusResponse{
		Version:       s.versionString(),
		SetupComplete: s.RT.Initialized(),
		Ready:         s.RT.Ready(),
		InitError:     s.RT.InitError(),
		WorkersPaused: s.RT.Paused(),
		Mailboxes:     []statusMailbox{},
		SyncStates:    []apiStatusSyncStateView{},
	}
	if started := s.RT.StartedAt(); !started.IsZero() {
		resp.StartedAt = apiTimePtr(started)
	} else if !s.StartedAt.IsZero() {
		resp.StartedAt = apiTimePtr(s.StartedAt)
	}
	resp.Database = statusDatabase{
		Engine:  core.Store.Engine(),
		Healthy: s.RT.Ready(),
	}
	if !resp.Database.Healthy {
		resp.Database.Message = resp.InitError
	}

	mailboxes, err := core.Store.Mailboxes().ListMailboxes(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	sort.SliceStable(mailboxes, func(i, j int) bool {
		if mailboxes[i].SortOrder != mailboxes[j].SortOrder {
			return mailboxes[i].SortOrder < mailboxes[j].SortOrder
		}
		return mailboxes[i].ID < mailboxes[j].ID
	})
	schedStatuses, err := core.Sync.Status(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	schedByMailbox := make(map[string]int, len(schedStatuses))
	for i := range schedStatuses {
		schedByMailbox[schedStatuses[i].MailboxID] = i
	}
	for i := range mailboxes {
		mb := mailboxes[i]
		states, err := core.Store.SyncStates().ListSyncStates(ctx, mb.ID)
		if err != nil {
			return nil, MapError(err)
		}
		sort.SliceStable(states, func(a, b int) bool {
			if states[a].Scope != states[b].Scope {
				return states[a].Scope < states[b].Scope
			}
			return states[a].FolderID < states[b].FolderID
		})
		for j := range states {
			st := states[j]
			resp.SyncStates = append(resp.SyncStates, apiStatusSyncStateView{
				MailboxID:     st.MailboxID,
				Scope:         st.Scope,
				FolderID:      st.FolderID,
				BaselineDone:  st.BaselineDone,
				LastSuccessAt: apiTimePtr(st.LastSuccessAt),
				LastAttemptAt: apiTimePtr(st.LastAttemptAt),
				LastError:     st.LastError,
				FailureCount:  st.FailureCount,
				NextRunAt:     apiTimePtr(st.NextRunAt),
				PossibleGap:   st.PossibleGap,
				GapNote:       st.GapNote,
				UpdatedAt:     apiTimePtr(st.UpdatedAt),
			})
		}
		view := statusMailbox{
			ID:        mb.ID,
			Name:      mb.Name,
			Provider:  string(mb.Provider),
			Email:     mb.Email,
			State:     string(mb.State),
			LastError: mb.LastError,
		}
		var inboxState *apiStatusSyncStateView
		for j := range resp.SyncStates {
			st := &resp.SyncStates[j]
			if st.MailboxID == mb.ID && st.Scope == "inbox" {
				inboxState = st
				break
			}
		}
		if idx, ok := schedByMailbox[mb.ID]; ok {
			ms := schedStatuses[idx]
			view.LastSuccessAt = apiTimePtr(ms.LastSuccessAt)
			view.LastAttemptAt = apiTimePtr(ms.LastAttemptAt)
			view.NextRunAt = apiTimePtr(ms.NextRunAt)
			if ms.LastError != "" {
				view.LastError = ms.LastError
			}
			view.PossibleGap = ms.PossibleGap
			view.GapNote = ms.GapNote
			view.Running = ms.Running
			view.Progress = ms.Progress
		}
		if inboxState != nil {
			if view.LastSuccessAt == nil {
				view.LastSuccessAt = inboxState.LastSuccessAt
			}
			if view.LastAttemptAt == nil {
				view.LastAttemptAt = inboxState.LastAttemptAt
			}
			if view.NextRunAt == nil {
				view.NextRunAt = inboxState.NextRunAt
			}
			if view.LastError == "" {
				view.LastError = inboxState.LastError
			}
			if !view.PossibleGap {
				view.PossibleGap = inboxState.PossibleGap
			}
			if view.GapNote == "" {
				view.GapNote = inboxState.GapNote
			}
		}
		view.InitialSync = inboxState == nil || !inboxState.BaselineDone
		if core.Offline != nil {
			if archive, aerr := core.Offline.Progress(ctx, mb.ID); aerr == nil {
				view.Archive = archive
			}
		}
		if core.HeaderIndex != nil {
			if progress, herr := core.HeaderIndex.Progress(ctx, mb.ID); herr == nil {
				view.HeaderIndex = progress
			}
		}
		if core.Realtime != nil {
			state, lastErr := core.Realtime.Status(mb.ID)
			if state != "" {
				view.Realtime = &statusRealtime{State: state, LastError: lastErr}
			}
		}
		resp.Mailboxes = append(resp.Mailboxes, view)
	}

	stats, err := core.Store.Stats().CacheStats(ctx)
	if err != nil {
		return nil, MapError(err)
	}
	if core.Reader != nil {
		bodyStats, berr := core.Reader.ContentCacheStats(ctx)
		if berr != nil {
			return nil, MapError(berr)
		}
		stats.MessageBodies = bodyStats.Messages
		stats.MessageBodyBytes = bodyStats.Bytes
		if imageStats, ierr := core.Reader.ImageCacheStats(ctx); ierr == nil {
			stats.MessageImages = imageStats.Messages
			stats.MessageImageBytes = imageStats.Bytes
		}
	}
	resp.Cache = stats
	resp.Notifications = statusNotifications{
		PendingJobs: stats.PendingJobs,
		FailedJobs:  stats.FailedJobs,
	}
	if profile, err := s.loadProfile(); err == nil {
		resp.PendingListener = s.pendingListenerForProfile(profile)
	}
	return resp, nil
}

type maintenanceInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	Body    *struct {
		MailboxID string `json:"mailboxId,omitempty"`
	}
}

func (in *maintenanceInput) mailboxID() string {
	if in == nil || in.Body == nil {
		return ""
	}
	return strings.TrimSpace(in.Body.MailboxID)
}

type workersPausedOutput struct {
	Body struct {
		WorkersPaused bool `json:"workersPaused"`
	}
}

func (s *Server) handlePauseWorkers(ctx context.Context, in *maintenanceInput) (*workersPausedOutput, error) {
	if _, _, err := s.authWeb(ctx, in.Session, in.CSRF, true); err != nil {
		return nil, err
	}
	s.RT.SetPaused(true)
	out := &workersPausedOutput{}
	out.Body.WorkersPaused = true
	return out, nil
}

func (s *Server) handleResumeWorkers(ctx context.Context, in *maintenanceInput) (*workersPausedOutput, error) {
	if _, _, err := s.authWeb(ctx, in.Session, in.CSRF, true); err != nil {
		return nil, err
	}
	s.RT.SetPaused(false)
	out := &workersPausedOutput{}
	out.Body.WorkersPaused = false
	return out, nil
}

type clearCacheOutput struct {
	Body struct {
		Cleared int64 `json:"cleared"`
	}
}

func (s *Server) handleClearCache(ctx context.Context, in *maintenanceInput) (*clearCacheOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	mailboxID := in.mailboxID()
	var targets []string
	if mailboxID != "" {
		targets = []string{mailboxID}
	} else {
		mailboxes, err := core.Store.Mailboxes().ListMailboxes(ctx)
		if err != nil {
			return nil, MapError(err)
		}
		for _, mb := range mailboxes {
			targets = append(targets, mb.ID)
		}
	}
	var cleared int64
	for _, id := range targets {
		count, err := core.Store.Messages().CountMessages(ctx, id)
		if err != nil {
			return nil, MapError(err)
		}
		if err := core.Sync.ClearCache(ctx, id); err != nil {
			return nil, MapError(err)
		}
		if core.HeaderIndex != nil {
			core.HeaderIndex.OnCacheCleared(ctx, id)
		}
		cleared += count
	}
	out := &clearCacheOutput{}
	out.Body.Cleared = cleared
	return out, nil
}

type rebuildCacheOutput struct {
	Body struct {
		Rebuilding bool     `json:"rebuilding"`
		Started    int      `json:"started,omitempty"`
		Coalesced  []string `json:"coalesced,omitempty"`
	}
}

func (s *Server) handleRebuildCache(ctx context.Context, in *maintenanceInput) (*rebuildCacheOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	mailboxID := in.mailboxID()
	var targets []string
	if mailboxID != "" {
		targets = []string{mailboxID}
	} else {
		mailboxes, err := core.Store.Mailboxes().ListMailboxes(ctx)
		if err != nil {
			return nil, MapError(err)
		}
		for _, mb := range mailboxes {
			targets = append(targets, mb.ID)
		}
	}
	started := 0
	coalesced := make([]string, 0)
	for _, id := range targets {
		res, err := core.Sync.StartRebuild(ctx, id)
		if err != nil {
			return nil, MapError(err)
		}
		if res.Started {
			started++
			if core.HeaderIndex != nil {
				core.HeaderIndex.OnCacheCleared(ctx, id)
			}
		} else if res.Coalesced {
			coalesced = append(coalesced, id)
		}
	}
	out := &rebuildCacheOutput{}
	out.Body.Rebuilding = true
	out.Body.Started = started
	if len(coalesced) > 0 {
		out.Body.Coalesced = coalesced
	}
	return out, nil
}

type clearBodyCacheOutput struct {
	Body struct {
		Cleared int64 `json:"cleared"`
	}
}

func (s *Server) handleClearBodyCache(ctx context.Context, in *maintenanceInput) (*clearBodyCacheOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if core.Reader == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "reader is unavailable")
	}
	mailboxID := in.mailboxID()
	if mailboxID != "" {
		if _, missErr := loadMailbox(ctx, core, mailboxID); missErr != nil {
			return nil, missErr
		}
	}
	cleared, err := core.Reader.ClearContentCache(ctx, mailboxID)
	if err != nil {
		return nil, MapError(err)
	}
	out := &clearBodyCacheOutput{}
	out.Body.Cleared = cleared
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "status-get",
			Method:      http.MethodGet,
			Path:        "/api/status",
			Summary:     "Get runtime, database, mailbox, cache and notification status",
			Tags:        []string{"status"},
			Errors:      []int{401, 503},
		}, s.handleStatus)

		huma.Register(api, huma.Operation{
			OperationID: "maintenance-pause-workers",
			Method:      http.MethodPost,
			Path:        "/api/maintenance/pause-workers",
			Summary:     "Pause background sync, retention and notification workers",
			Tags:        []string{"maintenance"},
			Errors:      []int{401, 403, 503},
		}, s.handlePauseWorkers)

		huma.Register(api, huma.Operation{
			OperationID: "maintenance-resume-workers",
			Method:      http.MethodPost,
			Path:        "/api/maintenance/resume-workers",
			Summary:     "Resume background workers",
			Tags:        []string{"maintenance"},
			Errors:      []int{401, 403, 503},
		}, s.handleResumeWorkers)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "maintenance-clear-cache",
			Method:      http.MethodPost,
			Path:        "/api/maintenance/clear-cache",
			Summary:     "Clear cached metadata for one or all mailboxes",
			Tags:        []string{"maintenance"},
			Errors:      []int{400, 401, 403, 404, 409, 503},
		}), s.handleClearCache)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "maintenance-rebuild-cache",
			Method:      http.MethodPost,
			Path:        "/api/maintenance/rebuild-cache",
			Summary:     "Rebuild cached metadata with a fresh silent baseline",
			Tags:        []string{"maintenance"},
			Errors:      []int{400, 401, 403, 404, 409, 503},
		}), s.handleRebuildCache)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "maintenance-clear-body-cache",
			Method:      http.MethodPost,
			Path:        "/api/maintenance/clear-body-cache",
			Summary:     "Clear durable cached message bodies for one or all mailboxes",
			Tags:        []string{"maintenance"},
			Errors:      []int{400, 401, 403, 404, 409, 503},
		}), s.handleClearBodyCache)
	})
}
