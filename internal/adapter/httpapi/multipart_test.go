package httpapi_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

type startedUpload struct {
	Key           string `json:"key"`
	UploadID      string `json:"uploadId"`
	MinPartSize   int64  `json:"minPartSize"`
	MaxPartNumber int    `json:"maxPartNumber"`
	MaxSize       int64  `json:"maxSize"`
	PartSize      int64  `json:"partSize"`
	PartCount     int    `json:"partCount"`
}

func jsonReq(t *testing.T, method, path string, body any) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if s, ok := body.(string); ok {
			buf.WriteString(s)
		} else if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func pdfBytes(size int) []byte {
	return append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("a"), size-9)...)
}

func startUpload(t *testing.T, h http.Handler, contentType string) startedUpload {
	t.Helper()
	rec := do(t, h, jsonReq(t, http.MethodPost, "/uploads", map[string]string{"contentType": contentType}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("start: status = %d; body=%s", rec.Code, rec.Body)
	}
	return decode[startedUpload](t, rec)
}

func complete(t *testing.T, h http.Handler, up startedUpload, total int) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, h, jsonReq(t, http.MethodPost, "/uploads/"+up.Key+"/complete",
		map[string]any{"uploadId": up.UploadID, "totalParts": total}))
}

func TestMultipart_FullFlow(t *testing.T) {
	store := memory.New()
	h := newServer(t, store)

	// 1. Start
	up := startUpload(t, h, "application/pdf")
	if up.Key != "abc123.pdf" || up.UploadID == "" || up.MinPartSize != domain.MinPartSize ||
		up.MaxPartNumber != domain.MaxPartNumber || up.MaxSize != multipartMaxBytes {
		t.Fatalf("started = %+v", up)
	}

	// 2. Presigned URLs
	rec := do(t, h, jsonReq(t, http.MethodPost, "/uploads/"+up.Key+"/parts/urls",
		map[string]any{"uploadId": up.UploadID, "partNumbers": []int{1, 2}}))
	if rec.Code != http.StatusOK {
		t.Fatalf("urls: status = %d; body=%s", rec.Code, rec.Body)
	}
	urls := decode[struct {
		Parts []struct {
			PartNumber int    `json:"partNumber"`
			URL        string `json:"url"`
		} `json:"parts"`
		ExpiresIn int `json:"expiresIn"`
	}](t, rec)
	if len(urls.Parts) != 2 || urls.Parts[0].URL == "" || urls.ExpiresIn != 600 {
		t.Fatalf("urls = %+v", urls)
	}

	// 3. The client PUTs each part to its URL (in memory: a direct call).
	first := pdfBytes(domain.MinPartSize)
	if err := store.UploadPart(up.Key, up.UploadID, 1, first); err != nil {
		t.Fatal(err)
	}
	if err := store.UploadPart(up.Key, up.UploadID, 2, []byte("tail")); err != nil {
		t.Fatal(err)
	}

	// 4. List parts (resume support)
	rec = do(t, h, httptest.NewRequest(http.MethodGet, "/uploads/"+up.Key+"/parts?uploadId="+up.UploadID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("parts: status = %d; body=%s", rec.Code, rec.Body)
	}
	listed := decode[struct{ Parts []domain.Part }](t, rec)
	if len(listed.Parts) != 2 || listed.Parts[0].Number != 1 || listed.Parts[0].Size != domain.MinPartSize {
		t.Fatalf("listed = %+v", listed.Parts)
	}

	// 5. Complete
	rec = complete(t, h, up, 2)
	if rec.Code != http.StatusCreated {
		t.Fatalf("complete: status = %d; body=%s", rec.Code, rec.Body)
	}
	if loc := rec.Header().Get("Location"); loc != "/files/"+up.Key {
		t.Errorf("Location = %q", loc)
	}
	file := decode[domain.File](t, rec)
	if file.Size != domain.MinPartSize+4 || file.ContentType != "application/pdf" {
		t.Errorf("file = %+v", file)
	}

	// 6. The assembled file is a regular file now.
	rec = do(t, h, httptest.NewRequest(http.MethodGet, "/files/"+up.Key, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), append(first, "tail"...)) {
		t.Fatalf("download: status = %d, %d bytes", rec.Code, rec.Body.Len())
	}
}

func TestMultipart_Abort(t *testing.T) {
	h := newServer(t, memory.New())
	up := startUpload(t, h, "text/plain")

	rec := do(t, h, httptest.NewRequest(http.MethodDelete, "/uploads/"+up.Key+"?uploadId="+up.UploadID, nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("abort: status = %d; body=%s", rec.Code, rec.Body)
	}
	rec = do(t, h, httptest.NewRequest(http.MethodDelete, "/uploads/"+up.Key+"?uploadId="+up.UploadID, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second abort: status = %d, want 404", rec.Code)
	}
}

func TestMultipart_ErrorStatuses(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T, h http.Handler, store *memory.Storage) *http.Request
		wantStatus int
	}{
		{"start: malformed JSON", func(t *testing.T, h http.Handler, _ *memory.Storage) *http.Request {
			return jsonReq(t, http.MethodPost, "/uploads", "{not json")
		}, http.StatusBadRequest},
		{"start: unknown field", func(t *testing.T, h http.Handler, _ *memory.Storage) *http.Request {
			return jsonReq(t, http.MethodPost, "/uploads", `{"contentType":"text/plain","sizeInBytes":1}`)
		}, http.StatusBadRequest},
		{"start: disallowed type", func(t *testing.T, h http.Handler, _ *memory.Storage) *http.Request {
			return jsonReq(t, http.MethodPost, "/uploads", map[string]string{"contentType": "text/html"})
		}, http.StatusUnsupportedMediaType},
		{"urls: invalid part number", func(t *testing.T, h http.Handler, _ *memory.Storage) *http.Request {
			up := startUpload(t, h, "text/plain")
			return jsonReq(t, http.MethodPost, "/uploads/"+up.Key+"/parts/urls",
				map[string]any{"uploadId": up.UploadID, "partNumbers": []int{0}})
		}, http.StatusBadRequest},
		{"urls: unknown upload", func(t *testing.T, h http.Handler, _ *memory.Storage) *http.Request {
			return jsonReq(t, http.MethodPost, "/uploads/abc123.txt/parts/urls",
				map[string]any{"uploadId": "unknown", "partNumbers": []int{1}})
		}, http.StatusNotFound},
		{"parts: missing uploadId", func(t *testing.T, h http.Handler, _ *memory.Storage) *http.Request {
			return httptest.NewRequest(http.MethodGet, "/uploads/abc123.txt/parts", nil)
		}, http.StatusBadRequest},
		{"complete: gap in parts", func(t *testing.T, h http.Handler, s *memory.Storage) *http.Request {
			up := startUpload(t, h, "application/pdf")
			s.UploadPart(up.Key, up.UploadID, 1, pdfBytes(domain.MinPartSize))
			s.UploadPart(up.Key, up.UploadID, 3, []byte("tail"))
			return jsonReq(t, http.MethodPost, "/uploads/"+up.Key+"/complete",
				map[string]any{"uploadId": up.UploadID, "totalParts": 2})
		}, http.StatusConflict},
		{"complete: part too small", func(t *testing.T, h http.Handler, s *memory.Storage) *http.Request {
			up := startUpload(t, h, "application/pdf")
			s.UploadPart(up.Key, up.UploadID, 1, pdfBytes(1024))
			s.UploadPart(up.Key, up.UploadID, 2, []byte("tail"))
			return jsonReq(t, http.MethodPost, "/uploads/"+up.Key+"/complete",
				map[string]any{"uploadId": up.UploadID, "totalParts": 2})
		}, http.StatusConflict},
		{"complete: content does not match declared type", func(t *testing.T, h http.Handler, s *memory.Storage) *http.Request {
			up := startUpload(t, h, "image/png")
			s.UploadPart(up.Key, up.UploadID, 1, pdfBytes(1024))
			return jsonReq(t, http.MethodPost, "/uploads/"+up.Key+"/complete",
				map[string]any{"uploadId": up.UploadID, "totalParts": 1})
		}, http.StatusUnsupportedMediaType},
		{"complete: assembled file too large", func(t *testing.T, h http.Handler, s *memory.Storage) *http.Request {
			up := startUpload(t, h, "application/pdf")
			s.UploadPart(up.Key, up.UploadID, 1, pdfBytes(domain.MinPartSize))
			s.UploadPart(up.Key, up.UploadID, 2, bytes.Repeat([]byte("b"), 2<<20))
			return jsonReq(t, http.MethodPost, "/uploads/"+up.Key+"/complete",
				map[string]any{"uploadId": up.UploadID, "totalParts": 2})
		}, http.StatusRequestEntityTooLarge},
		{"complete: unknown upload", func(t *testing.T, h http.Handler, _ *memory.Storage) *http.Request {
			return jsonReq(t, http.MethodPost, "/uploads/abc123.txt/complete",
				map[string]any{"uploadId": "unknown", "totalParts": 1})
		}, http.StatusNotFound},
		{"complete: invalid key", func(t *testing.T, h http.Handler, _ *memory.Storage) *http.Request {
			return jsonReq(t, http.MethodPost, "/uploads/a..b/complete",
				map[string]any{"uploadId": "x", "totalParts": 1})
		}, http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := memory.New()
			h := newServer(t, store)
			rec := do(t, h, tt.setup(t, h, store))
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tt.wantStatus, rec.Body)
			}
			if body := decode[map[string]string](t, rec); strings.TrimSpace(body["error"]) == "" {
				t.Errorf("expected an error message, got %v", body)
			}
		})
	}
}

func TestMultipart_StartWithSizeReturnsPartPlan(t *testing.T) {
	h := newServer(t, memory.New())

	rec := do(t, h, jsonReq(t, http.MethodPost, "/uploads", map[string]any{"contentType": "application/pdf", "size": 5<<20 + 1}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d; body=%s", rec.Code, rec.Body)
	}
	up := decode[startedUpload](t, rec)
	if up.PartSize != domain.MinPartSize || up.PartCount != 2 {
		t.Fatalf("plan = %d bytes x %d, want %d x 2", up.PartSize, up.PartCount, domain.MinPartSize)
	}
}

func TestMultipart_StartRejectsDeclaredSizeErrors(t *testing.T) {
	tests := map[string]struct {
		size int64
		want int
	}{
		"above the multipart limit": {multipartMaxBytes + 1, http.StatusRequestEntityTooLarge},
		"negative":                  {-1, http.StatusBadRequest},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			rec := do(t, newServer(t, memory.New()), jsonReq(t, http.MethodPost, "/uploads",
				map[string]any{"contentType": "application/pdf", "size": tt.size}))
			if rec.Code != tt.want {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tt.want, rec.Body)
			}
		})
	}
}
