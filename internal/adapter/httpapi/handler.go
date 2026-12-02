// Package httpapi is the inbound HTTP adapter: it turns requests into use case
// calls and domain errors into status codes.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/api"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// FileService is what the handler needs from the use cases.
type FileService interface {
	Upload(ctx context.Context, in usecase.UploadInput) (domain.FileRecord, error)
	Download(ctx context.Context, id string) (io.ReadCloser, domain.FileRecord, error)
	List(ctx context.Context, in usecase.ListInput) (usecase.FilesPage, error)
	Delete(ctx context.Context, id string) error
	DownloadURL(ctx context.Context, id string) (usecase.DownloadURL, error)
}

// fileView is the JSON shape of a file. The storage key and upload ID stay
// internal: clients only ever see the public ID.
type fileView struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Size        int64     `json:"size"`
	ContentType string    `json:"contentType"`
	CreatedAt   time.Time `json:"createdAt"`
}

func viewOf(rec domain.FileRecord) fileView {
	return fileView{
		ID: rec.ID, Name: rec.OriginalName, Size: rec.Size,
		ContentType: rec.ContentType, CreatedAt: rec.CreatedAt,
	}
}

func viewsOf(recs []domain.FileRecord) []fileView {
	out := make([]fileView, len(recs))
	for i, r := range recs {
		out[i] = viewOf(r)
	}
	return out
}

const (
	// Headroom for multipart headers on top of the file itself.
	multipartOverhead = 1 << 20
	// Multipart parts above this size spill to a temp file instead of memory.
	multipartMemory = 8 << 20
)

type handler struct {
	svc      FileService
	uploads  UploadService
	log      *slog.Logger
	maxBytes int64
	rl       RateLimit
}

func NewRouter(svc FileService, uploads UploadService, log *slog.Logger, maxUploadBytes int64, rl RateLimit) http.Handler {
	h := &handler{svc: svc, uploads: uploads, log: log, maxBytes: maxUploadBytes, rl: rl}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.health)
	mux.HandleFunc("GET /openapi.yaml", serveStatic("application/yaml", api.Spec))
	mux.HandleFunc("GET /docs", serveStatic("text/html; charset=utf-8", api.DocsPage))
	mux.Handle("POST /files", h.limited(RouteUpload, h.upload))
	mux.HandleFunc("GET /files", h.list)
	mux.HandleFunc("GET /files/{id}", h.download)
	mux.Handle("GET /files/{id}/url", h.limited(RouteDownloadURL, h.downloadURL))
	mux.HandleFunc("DELETE /files/{id}", h.delete)

	// Multipart uploads: clients send parts straight to the storage.
	mux.Handle("POST /uploads", h.limited(RouteStartMultipart, h.startUpload))
	mux.Handle("POST /uploads/{id}/parts/urls", h.limited(RoutePartURLs, h.partURLs))
	mux.HandleFunc("GET /uploads/{id}/parts", h.listParts)
	mux.HandleFunc("POST /uploads/{id}/complete", h.completeUpload)
	mux.HandleFunc("DELETE /uploads/{id}", h.abortUpload)

	return recoverer(log, requestLogger(log, mux))
}

func (h *handler) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *handler) upload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, h.maxBytes+multipartOverhead)
	if err := r.ParseMultipartForm(multipartMemory); err != nil {
		h.writeError(w, r, err)
		return
	}
	defer r.MultipartForm.RemoveAll()

	// The client file name is kept for display only (sanitized by the use
	// case); the key extension comes from the detected content type.
	file, header, err := r.FormFile("file")
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	defer file.Close()

	created, err := h.svc.Upload(r.Context(), usecase.UploadInput{
		Size: header.Size,
		Body: file,
		Name: header.Filename,
	})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/files/"+created.ID)
	writeJSON(w, http.StatusCreated, viewOf(created))
}

func (h *handler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	in := usecase.ListInput{Cursor: q.Get("cursor")}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			h.writeError(w, r, domain.ErrInvalidPageSize)
			return
		}
		in.Limit = n
	}

	page, err := h.svc.List(r.Context(), in)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	var next *string // null on the last page
	if page.NextCursor != "" {
		next = &page.NextCursor
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": viewsOf(page.Files), "nextCursor": next})
}

func (h *handler) download(w http.ResponseWriter, r *http.Request) {
	body, rec, err := h.svc.Download(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	defer body.Close()

	w.Header().Set("Content-Type", rec.ContentType)
	w.Header().Set("Content-Length", strconv.FormatInt(rec.Size, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Last-Modified", rec.UpdatedAt.UTC().Format(http.TimeFormat))
	if rec.OriginalName != "" {
		// FormatMediaType quotes the name and switches to RFC 2231
		// (filename*=utf-8''...) for non-ASCII names.
		if cd := mime.FormatMediaType("inline", map[string]string{"filename": rec.OriginalName}); cd != "" {
			w.Header().Set("Content-Disposition", cd)
		}
	}
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, body); err != nil {
		h.log.WarnContext(r.Context(), "download interrupted", "id", rec.ID, "err", err)
	}
}

func (h *handler) downloadURL(w http.ResponseWriter, r *http.Request) {
	url, err := h.svc.DownloadURL(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"url":       url.URL,
		"expiresIn": int(url.ExpiresIn / time.Second),
	})
}

func (h *handler) delete(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Delete(r.Context(), r.PathValue("id")); err != nil {
		h.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- errors and responses -------------------------------------------------------

func (h *handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	status, msg := statusFor(err)
	if status == http.StatusInternalServerError {
		h.log.ErrorContext(r.Context(), "request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	}
	writeJSON(w, status, map[string]string{"error": msg})
}

func statusFor(err error) (int, string) {
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig), errors.Is(err, domain.ErrFileTooLarge):
		return http.StatusRequestEntityTooLarge, domain.ErrFileTooLarge.Error()
	case errors.Is(err, domain.ErrContentTypeNotAllowed), errors.Is(err, domain.ErrContentTypeMismatch):
		return http.StatusUnsupportedMediaType, err.Error()
	case errors.Is(err, domain.ErrEmptyFile), errors.Is(err, domain.ErrInvalidID),
		errors.Is(err, domain.ErrInvalidUploadID), errors.Is(err, domain.ErrInvalidPartNumber),
		errors.Is(err, errBadJSON), errors.Is(err, domain.ErrInvalidPageSize),
		errors.Is(err, domain.ErrInvalidCursor), errors.Is(err, domain.ErrInvalidSize):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, http.ErrMissingFile):
		return http.StatusBadRequest, `multipart field "file" is required`
	case errors.Is(err, http.ErrNotMultipart):
		return http.StatusBadRequest, "request must be multipart/form-data"
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrUploadNotFound):
		return http.StatusNotFound, err.Error()
	case errors.Is(err, domain.ErrMissingParts), errors.Is(err, domain.ErrPartTooSmall):
		return http.StatusConflict, err.Error()
	default:
		return http.StatusInternalServerError, "internal server error"
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func serveStatic(contentType string, body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	}
}
