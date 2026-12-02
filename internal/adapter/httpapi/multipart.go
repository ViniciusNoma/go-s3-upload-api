package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// UploadService is what the multipart handlers need from the use cases.
type UploadService interface {
	Start(ctx context.Context, in usecase.StartInput) (usecase.StartedUpload, error)
	PartURLs(ctx context.Context, id string, numbers []int32) (usecase.PartURLs, error)
	ListParts(ctx context.Context, id string) ([]domain.Part, error)
	Complete(ctx context.Context, id string, totalParts int) (domain.FileRecord, error)
	Abort(ctx context.Context, id string) error
}

// maxJSONBody caps JSON request bodies (1000 part numbers fit easily).
const maxJSONBody = 64 << 10

var errBadJSON = errors.New("invalid JSON body")

// decodeJSON reads a small, strict JSON body: unknown fields are rejected so
// typos (e.g. "partNumber" instead of "partNumbers") fail loudly.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w: %v", errBadJSON, err)
	}
	return nil
}

func (h *handler) startUpload(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ContentType string `json:"contentType"`
		Size        int64  `json:"size"` // optional
		Name        string `json:"name"` // optional, display only
	}
	if err := decodeJSON(w, r, &in); err != nil {
		h.writeError(w, r, err)
		return
	}
	up, err := h.uploads.Start(r.Context(), usecase.StartInput{ContentType: in.ContentType, Size: in.Size, Name: in.Name})
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":            up.ID,
		"minPartSize":   up.MinPartSize,
		"maxPartNumber": up.MaxPartNumber,
		"maxSize":       up.MaxSize,
		"partSize":      up.PartSize,
		"partCount":     up.PartCount,
	})
}

func (h *handler) partURLs(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PartNumbers []int32 `json:"partNumbers"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		h.writeError(w, r, err)
		return
	}
	urls, err := h.uploads.PartURLs(r.Context(), r.PathValue("id"), in.PartNumbers)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	parts := make([]map[string]any, len(urls.Parts))
	for i, p := range urls.Parts {
		parts[i] = map[string]any{"partNumber": p.PartNumber, "url": p.URL}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"parts":     parts,
		"expiresIn": int(urls.ExpiresIn / time.Second),
	})
}

func (h *handler) listParts(w http.ResponseWriter, r *http.Request) {
	parts, err := h.uploads.ListParts(r.Context(), r.PathValue("id"))
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]domain.Part{"parts": parts})
}

func (h *handler) completeUpload(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TotalParts int `json:"totalParts"`
	}
	if err := decodeJSON(w, r, &in); err != nil {
		h.writeError(w, r, err)
		return
	}
	rec, err := h.uploads.Complete(r.Context(), r.PathValue("id"), in.TotalParts)
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	w.Header().Set("Location", "/files/"+rec.ID)
	writeJSON(w, http.StatusCreated, viewOf(rec))
}

func (h *handler) abortUpload(w http.ResponseWriter, r *http.Request) {
	if err := h.uploads.Abort(r.Context(), r.PathValue("id")); err != nil {
		h.writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
