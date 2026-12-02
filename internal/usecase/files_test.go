package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// --- test doubles --------------------------------------------------------

type fixedID string

func (f fixedID) NewID() string { return string(f) }

// failingStorage simulates an infrastructure failure (S3 down, etc.).
type failingStorage struct{ usecase.FileStorage }

var errBoom = errors.New("boom")

func (failingStorage) Put(context.Context, string, io.Reader, int64, string) error { return errBoom }

// --- helpers --------------------------------------------------------------

var pngHeader = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

func newService(t *testing.T) (*usecase.Files, *memory.Storage) {
	t.Helper()
	store := memory.New()
	svc := usecase.NewFiles(store, fixedID("abc123"), usecase.Options{
		Policy: domain.UploadPolicy{
			MaxBytes:            1 << 20,
			AllowedContentTypes: []string{"image/png", "text/plain"},
		},
		PresignTTL: 15 * time.Minute,
	})
	return svc, store
}

func upload(content []byte) usecase.UploadInput {
	return usecase.UploadInput{Size: int64(len(content)), Body: bytes.NewReader(content)}
}

// --- Upload -------------------------------------------------------------------

func TestUpload_StoresFileWithGeneratedKeyAndDetectedType(t *testing.T) {
	svc, store := newService(t)
	ctx := context.Background()

	file, err := svc.Upload(ctx, upload(pngHeader))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}

	if file.Key != "abc123.png" {
		t.Errorf("key = %q, want abc123.png", file.Key)
	}
	if file.ContentType != "image/png" {
		t.Errorf("contentType = %q, want image/png", file.ContentType)
	}
	if file.Size != int64(len(pngHeader)) {
		t.Errorf("size = %d, want %d", file.Size, len(pngHeader))
	}

	body, stored, err := store.Get(ctx, "abc123.png")
	if err != nil {
		t.Fatalf("file was not stored: %v", err)
	}
	defer body.Close()
	got, _ := io.ReadAll(body)
	if !bytes.Equal(got, pngHeader) {
		t.Errorf("stored content differs from uploaded content")
	}
	if stored.ContentType != "image/png" {
		t.Errorf("stored content type = %q", stored.ContentType)
	}
}

func TestUpload_DetectsTypeFromContentNotFromName(t *testing.T) {
	svc, _ := newService(t)

	// HTML disguised as PNG must be rejected.
	_, err := svc.Upload(context.Background(), upload([]byte("<html><script>alert(1)</script></html>")))
	if !errors.Is(err, domain.ErrContentTypeNotAllowed) {
		t.Fatalf("err = %v, want ErrContentTypeNotAllowed", err)
	}
}

func TestUpload_RejectsInvalidFilesWithoutStoring(t *testing.T) {
	tests := []struct {
		name    string
		input   usecase.UploadInput
		wantErr error
	}{
		{"empty", upload(nil), domain.ErrEmptyFile},
		{"too large", upload(bytes.Repeat([]byte("a"), 1<<20+1)), domain.ErrFileTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, store := newService(t)
			_, err := svc.Upload(context.Background(), tt.input)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			page, _ := store.List(context.Background(), usecase.ListOptions{Limit: 10})
			if len(page.Files) != 0 {
				t.Fatalf("nothing should have been stored, got %d file(s)", len(page.Files))
			}
		})
	}
}

func TestUpload_PropagatesStorageError(t *testing.T) {
	svc := usecase.NewFiles(failingStorage{}, fixedID("x"), usecase.Options{
		Policy: domain.UploadPolicy{MaxBytes: 1 << 20, AllowedContentTypes: []string{"text/plain"}},
	})
	_, err := svc.Upload(context.Background(), upload([]byte("hello")))
	if !errors.Is(err, errBoom) {
		t.Fatalf("err = %v, want errBoom", err)
	}
}

// --- Download / Delete / URL: key validation --------------------------------

func TestOperationsWithKey_RejectInvalidKey(t *testing.T) {
	svc, _ := newService(t)
	ctx := context.Background()
	bad := "../etc/passwd"

	if _, _, err := svc.Download(ctx, bad); !errors.Is(err, domain.ErrInvalidKey) {
		t.Errorf("Download: err = %v, want ErrInvalidKey", err)
	}
	if err := svc.Delete(ctx, bad); !errors.Is(err, domain.ErrInvalidKey) {
		t.Errorf("Delete: err = %v, want ErrInvalidKey", err)
	}
	if _, err := svc.DownloadURL(ctx, bad); !errors.Is(err, domain.ErrInvalidKey) {
		t.Errorf("DownloadURL: err = %v, want ErrInvalidKey", err)
	}
}

func TestOperationsWithKey_NotFound(t *testing.T) {
	svc, _ := newService(t)
	ctx := context.Background()

	if _, _, err := svc.Download(ctx, "nope.png"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Download: err = %v, want ErrNotFound", err)
	}
	if err := svc.Delete(ctx, "nope.png"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Delete: err = %v, want ErrNotFound", err)
	}
	if _, err := svc.DownloadURL(ctx, "nope.png"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("DownloadURL: err = %v, want ErrNotFound", err)
	}
}

// --- full lifecycle ----------------------------------------------------------

func TestFullLifecycle(t *testing.T) {
	svc, _ := newService(t)
	ctx := context.Background()

	file, err := svc.Upload(ctx, upload([]byte("hello world")))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}

	page, err := svc.List(ctx, usecase.ListInput{})
	if err != nil || len(page.Files) != 1 || page.Files[0].Key != file.Key || page.NextCursor != "" {
		t.Fatalf("List = %+v, %v; want [%s] and no next cursor", page, err, file.Key)
	}

	body, meta, err := svc.Download(ctx, file.Key)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	got, _ := io.ReadAll(body)
	body.Close()
	if string(got) != "hello world" || !strings.HasPrefix(meta.ContentType, "text/plain") {
		t.Fatalf("Download = %q (%s)", got, meta.ContentType)
	}

	url, err := svc.DownloadURL(ctx, file.Key)
	if err != nil || url.URL == "" || url.ExpiresIn != 15*time.Minute {
		t.Fatalf("DownloadURL = %+v, %v", url, err)
	}

	if err := svc.Delete(ctx, file.Key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := svc.Download(ctx, file.Key); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("after Delete, Download err = %v, want ErrNotFound", err)
	}
}
