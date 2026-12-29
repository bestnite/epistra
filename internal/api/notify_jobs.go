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
	"mail/internal/notifications"
	"mail/internal/textsafe"
)

const (
	notifyJobsDefaultLimit = 50
	notifyJobsMaxLimit     = 200
	notifyJobPayloadMaxLen = 2048
)

func notifyClampLimit(raw int) int {
	if raw <= 0 {
		return notifyJobsDefaultLimit
	}
	if raw > notifyJobsMaxLimit {
		return notifyJobsMaxLimit
	}
	return raw
}

func notifyParseStatuses(raw string) ([]string, *domain.FieldError) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	allowed := map[string]bool{
		"pending": true, "sending": true, "sent": true, "failed": true, "canceled": true,
	}
	out := make([]string, 0, 4)
	seen := make(map[string]bool, 4)
	for _, part := range strings.Split(raw, ",") {
		status := strings.ToLower(strings.TrimSpace(part))
		if status == "" {
			continue
		}
		if !allowed[status] {
			return nil, &domain.FieldError{Field: "status", Message: "status must be pending, sending, sent, failed or canceled"}
		}
		if !seen[status] {
			seen[status] = true
			out = append(out, status)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func notifyLookupNames(ctx context.Context, core *app.Core) (destNames map[string]string, mailboxNames map[string]string) {
	destNames = map[string]string{}
	mailboxNames = map[string]string{}
	if core == nil || core.Store == nil {
		return destNames, mailboxNames
	}
	if destinations, err := core.Store.Destinations().ListDestinations(ctx); err == nil {
		for i := range destinations {
			destNames[destinations[i].ID] = destinations[i].Name
		}
	}
	if mailboxes, err := core.Store.Mailboxes().ListMailboxes(ctx); err == nil {
		for i := range mailboxes {
			name := mailboxes[i].Name
			if strings.TrimSpace(name) == "" {
				name = mailboxes[i].DisplayName
			}
			mailboxNames[mailboxes[i].ID] = name
		}
	}
	return destNames, mailboxNames
}

type notifyJobView struct {
	ID              string     `json:"id"`
	EventID         string     `json:"eventId,omitempty"`
	DestinationID   string     `json:"destinationId"`
	DestinationName string     `json:"destinationName,omitempty"`
	MailboxID       string     `json:"mailboxId,omitempty"`
	MailboxName     string     `json:"mailboxName,omitempty"`
	MessageID       string     `json:"messageId,omitempty"`
	Status          string     `json:"status"`
	Attempts        int        `json:"attempts"`
	MaxAttempts     int        `json:"maxAttempts"`
	NextAttemptAt   *time.Time `json:"nextAttemptAt,omitempty"`
	AllowedFields   []string   `json:"allowedFields,omitempty"`
	PrivacyLevel    string     `json:"privacyLevel,omitempty"`
	LastError       string     `json:"lastError,omitempty"`
	LastHTTPStatus  int        `json:"lastHttpStatus,omitempty"`
	Payload         any        `json:"payload,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
	FinishedAt      *time.Time `json:"finishedAt,omitempty"`
}

var notifyJobPayloadKeys = map[string]bool{
	"event_id": true, "type": true, "mailbox_id": true, "message_id": true,
	"received_at": true, "mailbox_label": true, "from": true, "subject": true,
	"title_format": true,
}

var notifyJobPayloadOptionalFields = map[string]bool{
	"mailbox_label": true, "from": true, "subject": true,
}

// notifySanitizeJobPayload returns only the frozen, privacy-filtered fields
// that remain allowed for the job. Unknown keys and disallowed optional fields
// are dropped.
func notifySanitizeJobPayload(j *domain.NotificationJob) any {
	if j == nil || len(j.Payload) == 0 {
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(j.Payload, &raw); err != nil {
		return nil
	}
	allowedFields := make(map[string]bool, len(j.AllowedFields))
	for _, f := range j.AllowedFields {
		allowedFields[f] = true
	}
	out := make(map[string]any, len(raw))
	for key, value := range raw {
		if !notifyJobPayloadKeys[key] {
			continue
		}
		if notifyJobPayloadOptionalFields[key] && !allowedFields[key] {
			continue
		}
		var s string
		if err := json.Unmarshal(value, &s); err != nil {
			continue
		}
		s = notifyTruncateRunes(notifySanitizeText(s), notifyJobPayloadMaxLen)
		if s == "" {
			continue
		}
		if key == "subject" && notifyCanonicalPrivacy(j.PrivacyLevel) != notifications.PrivacyFull &&
			textsafe.LooksLikeVerificationSubject(s) {
			continue
		}
		out[key] = s
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func notifyJobViewFrom(j *domain.NotificationJob, destNames, mailboxNames map[string]string) notifyJobView {
	if j == nil {
		return notifyJobView{}
	}
	v := notifyJobView{
		ID:              j.ID,
		EventID:         j.EventID,
		DestinationID:   j.DestinationID,
		DestinationName: destNames[j.DestinationID],
		MailboxID:       j.MailboxID,
		MailboxName:     mailboxNames[j.MailboxID],
		MessageID:       j.MessageID,
		Status:          j.Status,
		Attempts:        j.Attempts,
		MaxAttempts:     j.MaxAttempts,
		AllowedFields:   append([]string(nil), j.AllowedFields...),
		PrivacyLevel:    j.PrivacyLevel,
		LastError:       notifySanitizeErrorCode(j.LastError),
		LastHTTPStatus:  j.LastHTTPStatus,
		Payload:         notifySanitizeJobPayload(j),
		CreatedAt:       j.CreatedAt.UTC(),
		UpdatedAt:       j.UpdatedAt.UTC(),
	}
	if !j.NextAttemptAt.IsZero() {
		t := j.NextAttemptAt.UTC()
		v.NextAttemptAt = &t
	}
	if !j.FinishedAt.IsZero() {
		t := j.FinishedAt.UTC()
		v.FinishedAt = &t
	}
	return v
}

type notifyJobsListInput struct {
	Session       string `cookie:"mail_session"`
	MailboxID     string `query:"mailboxId"`
	DestinationID string `query:"destinationId"`
	Status        string `query:"status"`
	Limit         int    `query:"limit"`
}

type notifyJobsListOutput struct {
	Body struct {
		Jobs []notifyJobView `json:"jobs"`
	}
}

func (s *Server) handleNotifyJobsList(ctx context.Context, in *notifyJobsListInput) (*notifyJobsListOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	statuses, ferr := notifyParseStatuses(in.Status)
	if ferr != nil {
		return nil, ValidationError(notifyDedupeFields([]domain.FieldError{*ferr}))
	}
	jobs, err := core.Store.Jobs().ListJobs(ctx, domain.JobQuery{
		MailboxID:     strings.TrimSpace(in.MailboxID),
		DestinationID: strings.TrimSpace(in.DestinationID),
		Statuses:      statuses,
		Limit:         notifyClampLimit(in.Limit),
	})
	if err != nil {
		return nil, MapError(err)
	}
	destNames, mailboxNames := notifyLookupNames(ctx, core)
	out := &notifyJobsListOutput{}
	out.Body.Jobs = make([]notifyJobView, 0, len(jobs))
	for i := range jobs {
		out.Body.Jobs = append(out.Body.Jobs, notifyJobViewFrom(&jobs[i], destNames, mailboxNames))
	}
	return out, nil
}

type notifyJobGetInput struct {
	Session string `cookie:"mail_session"`
	ID      string `path:"id"`
}

type notifyJobOutput struct {
	Body struct {
		Job notifyJobView `json:"job"`
	}
}

func (s *Server) handleNotifyJobGet(ctx context.Context, in *notifyJobGetInput) (*notifyJobOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	job, err := core.Store.Jobs().GetJob(ctx, in.ID)
	if err != nil {
		return nil, MapError(err)
	}
	destNames, mailboxNames := notifyLookupNames(ctx, core)
	out := &notifyJobOutput{}
	out.Body.Job = notifyJobViewFrom(job, destNames, mailboxNames)
	return out, nil
}

type notifyJobReplayInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
	Body    struct {
		Confirm *bool `json:"confirm,omitempty"`
	}
}

type notifyJobReplayOutput struct {
	Body struct {
		OK  bool          `json:"ok"`
		Job notifyJobView `json:"job"`
	}
}

func (s *Server) handleNotifyJobReplay(ctx context.Context, in *notifyJobReplayInput) (*notifyJobReplayOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if core.Notify == nil {
		return nil, APIError(http.StatusServiceUnavailable, "unavailable", "notifications are unavailable")
	}
	if in.Body.Confirm == nil || !*in.Body.Confirm {
		return nil, APIError(http.StatusConflict, "confirmation_required", "replay requires explicit confirmation")
	}
	job, err := core.Notify.ReplayJob(ctx, in.ID, true)
	if err != nil {
		if errors.Is(err, notifications.ErrConfirmationRequired) {
			return nil, APIError(http.StatusConflict, "confirmation_required", "replay requires explicit confirmation")
		}
		if job != nil && errors.Is(err, domain.ErrConflict) {
			destNames, mailboxNames := notifyLookupNames(ctx, core)
			reason := notifySanitizeErrorCode(job.LastError)
			detail := "job could not be replayed"
			if reason != "" && reason != "delivery_failed" {
				detail = "job was canceled during replay: " + reason
			}
			return nil, APIErrorExtra(http.StatusConflict, "replay_conflict", detail, map[string]any{
				"job":    notifyJobViewFrom(job, destNames, mailboxNames),
				"reason": reason,
			})
		}
		return nil, MapError(err)
	}
	if job == nil {
		return nil, MapError(domain.ErrNotFound)
	}
	destNames, mailboxNames := notifyLookupNames(ctx, core)
	out := &notifyJobReplayOutput{}
	out.Body.OK = true
	out.Body.Job = notifyJobViewFrom(job, destNames, mailboxNames)
	return out, nil
}

type notifyJobCancelInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
}

func (s *Server) handleNotifyJobCancel(ctx context.Context, in *notifyJobCancelInput) (*notifyOKOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	job, err := core.Store.Jobs().GetJob(ctx, in.ID)
	if err != nil {
		return nil, MapError(err)
	}
	switch job.Status {
	case "canceled":
	case "pending":
		now := time.Now().UTC()
		job.Status = "canceled"
		job.LastError = "canceled_by_owner"
		job.NextAttemptAt = time.Time{}
		job.FinishedAt = now
		job.UpdatedAt = now
		if err := core.Store.Jobs().UpdateJob(ctx, job); err != nil {
			return nil, MapError(err)
		}
	default:
		return nil, APIError(http.StatusConflict, "job_not_cancelable", "only pending jobs can be canceled")
	}
	out := &notifyOKOutput{}
	out.Body.OK = true
	return out, nil
}

type notifyEventsInput struct {
	Session   string `cookie:"mail_session"`
	MailboxID string `query:"mailboxId"`
	Limit     int    `query:"limit"`
}

type notifyArrivalView struct {
	ID                 string    `json:"id"`
	MailboxID          string    `json:"mailboxId"`
	MessageID          string    `json:"messageId"`
	ProviderID         string    `json:"providerId,omitempty"`
	Kind               string    `json:"kind"`
	Decision           string    `json:"decision"`
	RuleID             string    `json:"ruleId,omitempty"`
	DestinationIDs     []string  `json:"destinationIds,omitempty"`
	NotificationJobIDs []string  `json:"notificationJobIds,omitempty"`
	ReceivedAt         time.Time `json:"receivedAt"`
	RecordedAt         time.Time `json:"recordedAt"`
}

type notifyEventsOutput struct {
	Body struct {
		Events []notifyArrivalView `json:"events"`
	}
}

func (s *Server) handleNotifyEvents(ctx context.Context, in *notifyEventsInput) (*notifyEventsOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, "", false)
	if err != nil {
		return nil, err
	}
	records, err := core.Store.Arrivals().ListArrivals(ctx, strings.TrimSpace(in.MailboxID), notifyClampLimit(in.Limit))
	if err != nil {
		return nil, MapError(err)
	}
	out := &notifyEventsOutput{}
	out.Body.Events = make([]notifyArrivalView, 0, len(records))
	for i := range records {
		rec := &records[i]
		out.Body.Events = append(out.Body.Events, notifyArrivalView{
			ID:                 rec.ID,
			MailboxID:          rec.MailboxID,
			MessageID:          rec.MessageID,
			ProviderID:         rec.ProviderID,
			Kind:               rec.Kind,
			Decision:           rec.Decision,
			RuleID:             rec.RuleID,
			DestinationIDs:     append([]string(nil), rec.DestinationIDs...),
			NotificationJobIDs: append([]string(nil), rec.NotificationJobIDs...),
			ReceivedAt:         rec.ReceivedAt.UTC(),
			RecordedAt:         rec.RecordedAt.UTC(),
		})
	}
	return out, nil
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "notifications-jobs-list",
			Method:      http.MethodGet,
			Path:        "/api/notifications/jobs",
			Summary:     "List delivery jobs with sanitized errors and redacted payloads",
			Tags:        []string{"notifications"},
			Errors:      []int{401, 409, 422, 503},
		}, s.handleNotifyJobsList)

		huma.Register(api, huma.Operation{
			OperationID: "notifications-jobs-get",
			Method:      http.MethodGet,
			Path:        "/api/notifications/jobs/{id}",
			Summary:     "Read one delivery job",
			Tags:        []string{"notifications"},
			Errors:      []int{401, 404, 409, 503},
		}, s.handleNotifyJobGet)

		huma.Register(api, WithJSONBodyLimit(huma.Operation{
			OperationID: "notifications-jobs-replay",
			Method:      http.MethodPost,
			Path:        "/api/notifications/jobs/{id}/replay",
			Summary:     "Replay a terminal failed job to the same destination after confirmation",
			Tags:        []string{"notifications"},
			Errors:      []int{400, 401, 403, 404, 409, 422, 503},
		}), s.handleNotifyJobReplay)

		huma.Register(api, huma.Operation{
			OperationID: "notifications-jobs-cancel",
			Method:      http.MethodPost,
			Path:        "/api/notifications/jobs/{id}/cancel",
			Summary:     "Cancel a pending delivery job",
			Tags:        []string{"notifications"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleNotifyJobCancel)

		huma.Register(api, huma.Operation{
			OperationID: "notifications-events-list",
			Method:      http.MethodGet,
			Path:        "/api/notifications/events",
			Summary:     "List the durable arrival ledger",
			Tags:        []string{"notifications"},
			Errors:      []int{401, 409, 503},
		}, s.handleNotifyEvents)
	})
}
