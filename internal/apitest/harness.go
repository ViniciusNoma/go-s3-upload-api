// Package apitest runs the real API over HTTP for client tests: in-memory
// storage plus a fake storage endpoint that receives the PUTs sent to
// presigned part URLs and can inject failures per part.
package apitest

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/httpapi"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/idgen"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/metadata/memmeta"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// harness runs the real API (in-memory storage) plus a fake storage endpoint
// that receives the PUTs sent to presigned part URLs, so tests exercise the
// whole client flow over HTTP and can inject failures per part.
type Harness struct {
	srv   *httptest.Server // use URL()
	store *memory.Storage

	mu       sync.Mutex
	attempts map[int32]int                              // PUT attempts per part
	inject   func(part int32, attempt int) (status int) // 0 = accept the part
	presigns int                                        // presigned URLs handed out
}

type Options struct {
	MultipartMaxBytes int64
	RateLimit         httpapi.RateLimit
}

// presignStore makes part URLs point at the harness's fake storage endpoint.
type presignStore struct {
	*memory.Storage
	h *Harness
}

func (p presignStore) PresignUploadPart(_ context.Context, key, uploadID string, part int32, _ time.Duration) (string, error) {
	p.h.mu.Lock()
	p.h.presigns++
	p.h.mu.Unlock()
	q := url.Values{"key": {key}, "uploadId": {uploadID}, "part": {strconv.Itoa(int(part))}}
	return p.h.srv.URL + "/_storage/put?" + q.Encode(), nil
}

func New(t testing.TB, o Options) *Harness {
	t.Helper()
	if o.MultipartMaxBytes == 0 {
		o.MultipartMaxBytes = 1 << 30
	}
	h := &Harness{store: memory.New(), attempts: map[int32]int{}}
	store := presignStore{Storage: h.store, h: h}
	policy := domain.UploadPolicy{MaxBytes: o.MultipartMaxBytes, AllowedContentTypes: []string{"application/pdf", "text/plain"}}

	repo := memmeta.New(time.Now)
	files := usecase.NewFiles(store, repo, idgen.Random{}, usecase.Options{
		Policy: domain.UploadPolicy{MaxBytes: 1 << 20, AllowedContentTypes: policy.AllowedContentTypes}, PresignTTL: time.Minute,
	})
	uploads := usecase.NewMultipart(store, store, repo, idgen.Random{}, usecase.MultipartOptions{Policy: policy, PresignTTL: time.Minute})
	api := httpapi.NewRouter(files, uploads, slog.New(slog.NewTextHandler(io.Discard, nil)), 1<<20, o.RateLimit)

	mux := http.NewServeMux()
	mux.Handle("/", api)
	mux.HandleFunc("PUT /_storage/put", h.put)
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

// URL is the base URL of the API under test.
func (h *Harness) URL() string { return h.srv.URL }

func (h *Harness) put(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	n, _ := strconv.Atoi(q.Get("part"))
	part := int32(n)

	h.mu.Lock()
	h.attempts[part]++
	attempt := h.attempts[part]
	inject := h.inject
	h.mu.Unlock()

	if inject != nil {
		if status := inject(part, attempt); status != 0 {
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(status)
			return
		}
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := h.store.UploadPart(q.Get("key"), q.Get("uploadId"), part, data); err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Harness) AttemptsFor(part int32) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.attempts[part]
}

func (h *Harness) TotalAttempts() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	total := 0
	for _, n := range h.attempts {
		total += n
	}
	return total
}

func (h *Harness) ResetAttempts() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.attempts = map[int32]int{}
	h.inject = nil
}

func (h *Harness) SetInject(f func(part int32, attempt int) int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.inject = f
}

func (h *Harness) PresignCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.presigns
}

// Download fetches the assembled file through the API.
func (h *Harness) Download(t testing.TB, id string) []byte {
	t.Helper()
	resp, err := http.Get(h.srv.URL + "/files/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Download %s: status %d", id, resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	return b
}

// PDFFile builds a file of the given size that sniffs as application/pdf,
// with varying bytes so misplaced parts would be caught.
func PDFFile(size int) []byte {
	b := make([]byte, size)
	copy(b, "%PDF-1.4\n")
	for i := 9; i < size; i++ {
		b[i] = byte(i % 251)
	}
	return b
}
