package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/httpapi"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// Handler tests are "sociable": they use the real use case backed by the
// in-memory storage, so the whole HTTP contract is exercised without Docker.

type fixedID string

func (f fixedID) NewID() string { return string(f) }

type brokenStorage struct{ *memory.Storage }

func (brokenStorage) List(context.Context, usecase.ListOptions) (usecase.ListPage, error) {
	return usecase.ListPage{}, errors.New("s3 is down")
}

const maxBytes = 1024

// backend is a storage supporting simple and multipart uploads.
type backend interface {
	usecase.FileStorage
	usecase.MultipartStorage
}

// multipartMaxBytes is the assembled-file limit used by the multipart tests.
const multipartMaxBytes = 6 << 20

func newServer(t *testing.T, store backend) http.Handler {
	t.Helper()
	files := usecase.NewFiles(store, fixedID("abc123"), usecase.Options{
		Policy:     domain.UploadPolicy{MaxBytes: maxBytes, AllowedContentTypes: []string{"text/plain"}},
		PresignTTL: 10 * time.Minute,
	})
	uploads := usecase.NewMultipart(store, store, fixedID("abc123"), usecase.MultipartOptions{
		Policy: domain.UploadPolicy{
			MaxBytes:            multipartMaxBytes,
			AllowedContentTypes: []string{"application/pdf", "image/png", "text/plain"},
		},
		PresignTTL: 10 * time.Minute,
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return httpapi.NewRouter(files, uploads, logger, maxBytes, httpapi.RateLimit{})
}

func multipartBody(t *testing.T, field, filename string, content []byte) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	part.Write(content)
	w.Close()
	return &buf, w.FormDataContentType()
}

// do sends the request and validates the response against the OpenAPI spec.
func do(t *testing.T, h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := doRaw(t, h, req)
	assertMatchesSpec(t, req, rec)
	return rec
}

// doRaw sends the request without contract validation (undocumented routes).
func doRaw(t *testing.T, h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func uploadReq(t *testing.T, field, filename string, content []byte) *http.Request {
	body, ct := multipartBody(t, field, filename, content)
	req := httptest.NewRequest(http.MethodPost, "/files", body)
	req.Header.Set("Content-Type", ct)
	return req
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.NewDecoder(rec.Body).Decode(&v); err != nil {
		t.Fatalf("response is not valid JSON: %v", err)
	}
	return v
}

// --- POST /files ---------------------------------------------------------------

func TestUpload_Created(t *testing.T) {
	h := newServer(t, memory.New())

	rec := do(t, h, uploadReq(t, "file", "notes.txt", []byte("hello")))

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body=%s", rec.Code, rec.Body)
	}
	if loc := rec.Header().Get("Location"); loc != "/files/abc123.txt" {
		t.Errorf("Location = %q", loc)
	}
	got := decode[domain.File](t, rec)
	if got.Key != "abc123.txt" || got.Size != 5 || got.ContentType != "text/plain" {
		t.Errorf("body = %+v", got)
	}
}

func TestUpload_KeyExtensionComesFromContentNotFromFileName(t *testing.T) {
	tests := []struct {
		filename string
		wantKey  string
	}{
		{"photo.png", "abc123.txt"},        // lying extension
		{"README", "abc123.txt"},           // no extension
		{"../../etc/passwd", "abc123.txt"}, // path traversal attempt
	}
	for _, tt := range tests {
		t.Run(tt.filename, func(t *testing.T) {
			rec := do(t, newServer(t, memory.New()), uploadReq(t, "file", tt.filename, []byte("plain text")))

			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d, want 201; body=%s", rec.Code, rec.Body)
			}
			if got := decode[domain.File](t, rec); got.Key != tt.wantKey || got.ContentType != "text/plain" {
				t.Errorf("key = %q (%s), want %q (text/plain)", got.Key, got.ContentType, tt.wantKey)
			}
		})
	}
}

func TestUpload_Errors(t *testing.T) {
	tests := []struct {
		name       string
		req        func(t *testing.T) *http.Request
		wantStatus int
	}{
		{"missing file field", func(t *testing.T) *http.Request {
			return uploadReq(t, "other", "a.txt", []byte("hi"))
		}, http.StatusBadRequest},
		{"not multipart", func(t *testing.T) *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/files", bytes.NewBufferString("{}"))
			r.Header.Set("Content-Type", "application/json")
			return r
		}, http.StatusBadRequest},
		{"empty file", func(t *testing.T) *http.Request {
			return uploadReq(t, "file", "a.txt", nil)
		}, http.StatusBadRequest},
		{"content type not allowed", func(t *testing.T) *http.Request {
			return uploadReq(t, "file", "a.png", []byte("\x89PNG\r\n\x1a\n"))
		}, http.StatusUnsupportedMediaType},
		{"over the size limit", func(t *testing.T) *http.Request {
			return uploadReq(t, "file", "a.txt", bytes.Repeat([]byte("a"), maxBytes+1))
		}, http.StatusRequestEntityTooLarge},
		{"huge request is cut off before being fully read", func(t *testing.T) *http.Request {
			return uploadReq(t, "file", "a.txt", bytes.Repeat([]byte("a"), 10<<20))
		}, http.StatusRequestEntityTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := do(t, newServer(t, memory.New()), tt.req(t))
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tt.wantStatus, rec.Body)
			}
			if body := decode[map[string]string](t, rec); body["error"] == "" {
				t.Errorf("expected an error field in the body, got %v", body)
			}
		})
	}
}

// --- GET /files ----------------------------------------------------------------

func TestList(t *testing.T) {
	h := newServer(t, memory.New())
	do(t, h, uploadReq(t, "file", "notes.txt", []byte("hello")))

	rec := do(t, h, httptest.NewRequest(http.MethodGet, "/files", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	got := decode[struct{ Files []domain.File }](t, rec)
	if len(got.Files) != 1 || got.Files[0].Key != "abc123.txt" {
		t.Errorf("files = %+v", got.Files)
	}
}

func TestList_EmptyIsArrayNotNull(t *testing.T) {
	rec := do(t, newServer(t, memory.New()), httptest.NewRequest(http.MethodGet, "/files", nil))
	if body := rec.Body.String(); body != "{\"files\":[],\"nextCursor\":null}\n" {
		t.Errorf("body = %q", body)
	}
}

func TestInternalErrorDoesNotLeakDetails(t *testing.T) {
	h := newServer(t, brokenStorage{memory.New()})

	rec := do(t, h, httptest.NewRequest(http.MethodGet, "/files", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if body := decode[map[string]string](t, rec); body["error"] != "internal server error" {
		t.Errorf("error = %q, internal details must not leak", body["error"])
	}
}

// --- GET /files/{key} ------------------------------------------------------------

func TestDownload(t *testing.T) {
	h := newServer(t, memory.New())
	do(t, h, uploadReq(t, "file", "notes.txt", []byte("hello")))

	rec := do(t, h, httptest.NewRequest(http.MethodGet, "/files/abc123.txt", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Body.String() != "hello" {
		t.Errorf("body = %q", rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain" {
		t.Errorf("Content-Type = %q", ct)
	}
	if rec.Header().Get("Content-Length") != "5" {
		t.Errorf("Content-Length = %q", rec.Header().Get("Content-Length"))
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing X-Content-Type-Options: nosniff")
	}
}

func TestKeyRoutes_StatusCodes(t *testing.T) {
	tests := []struct {
		method, path string
		wantStatus   int
	}{
		{http.MethodGet, "/files/nope.txt", http.StatusNotFound},
		{http.MethodGet, "/files/nope.txt/url", http.StatusNotFound},
		{http.MethodDelete, "/files/nope.txt", http.StatusNotFound},
		{http.MethodGet, "/files/bad%20key", http.StatusBadRequest},
		{http.MethodDelete, "/files/a..b", http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			rec := do(t, newServer(t, memory.New()), httptest.NewRequest(tt.method, tt.path, nil))
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
		})
	}
}

// --- GET /files/{key}/url ----------------------------------------------------------

func TestDownloadURL(t *testing.T) {
	h := newServer(t, memory.New())
	do(t, h, uploadReq(t, "file", "notes.txt", []byte("hello")))

	rec := do(t, h, httptest.NewRequest(http.MethodGet, "/files/abc123.txt/url", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	got := decode[struct {
		URL       string `json:"url"`
		ExpiresIn int    `json:"expiresIn"`
	}](t, rec)
	if got.URL == "" || got.ExpiresIn != 600 {
		t.Errorf("body = %+v", got)
	}
}

// --- DELETE /files/{key} -------------------------------------------------------------

func TestDelete(t *testing.T) {
	h := newServer(t, memory.New())
	do(t, h, uploadReq(t, "file", "notes.txt", []byte("hello")))

	rec := do(t, h, httptest.NewRequest(http.MethodDelete, "/files/abc123.txt", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}

	rec = do(t, h, httptest.NewRequest(http.MethodGet, "/files/abc123.txt", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("after delete: status = %d, want 404", rec.Code)
	}
}

// --- health ------------------------------------------------------------------------

func TestHealth(t *testing.T) {
	rec := do(t, newServer(t, memory.New()), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestMethodNotAllowed(t *testing.T) {
	rec := doRaw(t, newServer(t, memory.New()), httptest.NewRequest(http.MethodPut, "/files", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}
