package api

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"

	"mail/internal/app"
	"mail/internal/compose"
	"mail/internal/domain"
	"mail/internal/settings"
)

const (
	wrDefaultUploadBudgetMB = 25
	wrMultipartOverhead     = 1 << 20  // form fields and multipart framing beyond the file itself
	wrMultipartMemory       = 32 << 20 // multipart form memory cap before spilling to temp files
)

// --- DELETE /api/uploads/{id} ---

type wrUploadDeleteInput struct {
	Session string `cookie:"mail_session"`
	CSRF    string `header:"X-CSRF-Token"`
	ID      string `path:"id"`
}

func (s *Server) handleUploadDelete(ctx context.Context, in *wrUploadDeleteInput) (*wrOKOutput, error) {
	_, core, err := s.authWeb(ctx, in.Session, in.CSRF, true)
	if err != nil {
		return nil, err
	}
	if err := wrRequireCompose(core); err != nil {
		return nil, err
	}
	if err := core.Compose.DeleteUpload(ctx, in.ID); err != nil {
		return nil, MapError(err)
	}
	return wrNewOKOutput(), nil
}

// --- POST /api/uploads (raw multipart) ---

type wrUploadResponse struct {
	Upload *domain.Upload `json:"upload"`
}

func (s *Server) handleUploadCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cookieValue := ""
	if c, err := r.Cookie(SessionCookieName); err == nil && c != nil {
		cookieValue = c.Value
	}
	_, core, err := s.authWeb(ctx, cookieValue, r.Header.Get(CSRFTokenHeader), true)
	if err != nil {
		WriteAPIError(w, err)
		return
	}
	if err := wrRequireCompose(core); err != nil {
		WriteAPIError(w, err)
		return
	}

	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mt, "multipart/form-data") || params["boundary"] == "" {
		WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_input", "multipart/form-data is required"))
		return
	}

	budgetMB, budgetBytes, err := wrUploadBudget(ctx, core)
	if err != nil {
		WriteAPIError(w, MapError(err))
		return
	}
	tooLarge := &compose.TooLargeError{
		LimitBytes: budgetBytes,
		LimitMB:    budgetMB,
		Detail:     "upload exceeds upload budget",
	}
	maxBody := budgetBytes + wrMultipartOverhead
	if r.ContentLength > maxBody {
		WriteAPIError(w, MapError(tooLarge))
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	defer r.Body.Close()
	if err := r.ParseMultipartForm(wrMultipartMemory); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) || strings.Contains(strings.ToLower(err.Error()), "request body too large") {
			WriteAPIError(w, MapError(tooLarge))
			return
		}
		WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_input", "invalid multipart form"))
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	var fields []domain.FieldError
	mailboxID, _ := wrFormValue(r.MultipartForm.Value, "mailboxId")
	mailboxID = strings.TrimSpace(mailboxID)
	if mailboxID == "" {
		fields = append(fields, domain.FieldError{Field: "mailboxId", Message: "mailboxId is required"})
	}
	draftID, _ := wrFormValue(r.MultipartForm.Value, "draftId")
	draftID = strings.TrimSpace(draftID)

	inline := false
	if raw, ok := wrFormValue(r.MultipartForm.Value, "inline"); ok && strings.TrimSpace(raw) != "" {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "true":
			inline = true
		case "false":
			inline = false
		default:
			fields = append(fields, domain.FieldError{Field: "inline", Message: `must be "true" or "false"`})
		}
	}

	file, header, ferr := r.FormFile("file")
	if ferr != nil {
		if errors.Is(ferr, http.ErrMissingFile) {
			fields = append(fields, domain.FieldError{Field: "file", Message: "file is required"})
		} else {
			WriteAPIError(w, APIError(http.StatusBadRequest, "invalid_input", "invalid multipart form"))
			return
		}
	} else if file != nil {
		defer file.Close()
	}
	if len(fields) > 0 {
		WriteAPIError(w, ValidationError(fields))
		return
	}
	if file == nil || header == nil {
		WriteAPIError(w, FieldError("file", "file is required"))
		return
	}

	upload, err := core.Compose.UploadFile(ctx, compose.UploadInput{
		Reader:              file,
		Filename:            header.Filename,
		DeclaredContentType: header.Header.Get("Content-Type"),
		MailboxID:           mailboxID,
		DraftID:             draftID,
		Inline:              inline,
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

func wrFormValue(values map[string][]string, key string) (string, bool) {
	if values == nil {
		return "", false
	}
	list, ok := values[key]
	if !ok || len(list) == 0 {
		return "", ok
	}
	return list[0], true
}

func wrUploadBudget(ctx context.Context, core *app.Core) (int, int64, error) {
	mb := wrDefaultUploadBudgetMB
	if core != nil && core.Settings != nil {
		v, err := core.Settings.Int(ctx, "", settings.KeyUploadBudgetMB)
		if err != nil {
			if !errors.Is(err, domain.ErrNotFound) {
				return 0, 0, err
			}
		} else if v > 0 {
			mb = v
		}
	}
	return mb, int64(mb) << 20, nil
}

// --- GET /api/uploads/{id}/content (raw binary) ---

func (s *Server) handleUploadContent(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cookieValue := ""
	if c, err := r.Cookie(SessionCookieName); err == nil && c != nil {
		cookieValue = c.Value
	}
	_, core, err := s.authWeb(ctx, cookieValue, "", false)
	if err != nil {
		WriteAPIError(w, err)
		return
	}
	if err := wrRequireCompose(core); err != nil {
		WriteAPIError(w, err)
		return
	}
	id := chi.URLParam(r, "id")
	content, err := core.Compose.GetUploadContent(ctx, id)
	if err != nil {
		WriteAPIError(w, MapError(err))
		return
	}
	if content == nil || content.Reader == nil {
		WriteAPIError(w, APIError(http.StatusNotFound, "not_found", "not found"))
		return
	}
	defer content.Reader.Close()

	upload := content.Upload
	if !upload.Inline || !wrIsInlinePreviewType(upload.ContentType) {
		WriteAPIError(w, APIError(http.StatusNotFound, "not_found", "not found"))
		return
	}
	if upload.Size < 0 {
		WriteAPIError(w, APIError(http.StatusNotFound, "not_found", "not found"))
		return
	}

	disp := mime.FormatMediaType("inline", map[string]string{"filename": upload.Filename})
	if disp == "" {
		disp = "inline"
	}
	h := w.Header()
	h.Set("Content-Type", upload.ContentType)
	h.Set("Content-Length", strconv.FormatInt(upload.Size, 10))
	h.Set("Content-Disposition", disp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.CopyN(w, content.Reader, upload.Size)
}

func wrIsInlinePreviewType(contentType string) bool {
	switch strings.ToLower(strings.TrimSpace(contentType)) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

func init() {
	registerMount(func(api huma.API, s *Server) {
		huma.Register(api, huma.Operation{
			OperationID: "uploads-delete",
			Method:      http.MethodDelete,
			Path:        "/api/uploads/{id}",
			Summary:     "Delete an unreferenced upload",
			Tags:        []string{"uploads"},
			Errors:      []int{401, 403, 404, 409, 503},
		}, s.handleUploadDelete)
	})
	registerRawMount(func(r chi.Router, s *Server) {
		r.Post("/api/uploads", s.handleUploadCreate)
		r.Get("/api/uploads/{id}/content", s.handleUploadContent)
	})
}
