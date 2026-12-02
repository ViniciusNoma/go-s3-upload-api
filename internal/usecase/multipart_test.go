package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

const mib = 1 << 20

// pdfPart returns a part of the given size that sniffs as application/pdf.
func pdfPart(size int) []byte {
	return append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("a"), size-9)...)
}

func newMultipart(t *testing.T, maxBytes int64) (*usecase.Multipart, *memory.Storage) {
	t.Helper()
	store := memory.New()
	svc := usecase.NewMultipart(store, store, fixedID("abc123"), usecase.MultipartOptions{
		Policy: domain.UploadPolicy{
			MaxBytes:            maxBytes,
			AllowedContentTypes: []string{"application/pdf", "image/png", "text/plain"},
		},
		PresignTTL: 10 * time.Minute,
	})
	return svc, store
}

func start(t *testing.T, svc *usecase.Multipart, contentType string) usecase.StartedUpload {
	t.Helper()
	up, err := svc.Start(context.Background(), usecase.StartInput{ContentType: contentType})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return up
}

func putPart(t *testing.T, store *memory.Storage, up usecase.StartedUpload, n int32, data []byte) {
	t.Helper()
	if err := store.UploadPart(up.Key, up.UploadID, n, data); err != nil {
		t.Fatalf("UploadPart %d: %v", n, err)
	}
}

// --- Start ---------------------------------------------------------------------

func TestMultipartStart(t *testing.T) {
	svc, _ := newMultipart(t, 100*mib)

	up := start(t, svc, "Application/PDF")

	if up.Key != "abc123.pdf" {
		t.Errorf("key = %q, want extension from the declared type", up.Key)
	}
	if up.UploadID == "" || up.MinPartSize != domain.MinPartSize || up.MaxPartNumber != domain.MaxPartNumber || up.MaxSize != 100*mib {
		t.Errorf("started upload = %+v", up)
	}
}

func TestMultipartStart_RejectsDisallowedType(t *testing.T) {
	svc, _ := newMultipart(t, 100*mib)
	if _, err := svc.Start(context.Background(), usecase.StartInput{ContentType: "text/html"}); !errors.Is(err, domain.ErrContentTypeNotAllowed) {
		t.Fatalf("err = %v, want ErrContentTypeNotAllowed", err)
	}
}

// --- PartURLs ------------------------------------------------------------------

func TestMultipartPartURLs(t *testing.T) {
	svc, _ := newMultipart(t, 100*mib)
	up := start(t, svc, "application/pdf")

	urls, err := svc.PartURLs(context.Background(), up.Key, up.UploadID, []int32{2, 1})
	if err != nil {
		t.Fatalf("PartURLs: %v", err)
	}
	if len(urls.Parts) != 2 || urls.Parts[0].PartNumber != 2 || urls.Parts[1].PartNumber != 1 {
		t.Fatalf("parts = %+v, want the requested order", urls.Parts)
	}
	if urls.Parts[0].URL == "" || urls.ExpiresIn != 10*time.Minute {
		t.Errorf("urls = %+v", urls)
	}
}

func TestMultipartPartURLs_Errors(t *testing.T) {
	svc, _ := newMultipart(t, 100*mib)
	up := start(t, svc, "application/pdf")
	ctx := context.Background()

	tests := []struct {
		name    string
		key, id string
		numbers []int32
		wantErr error
	}{
		{"invalid key", "../x", up.UploadID, []int32{1}, domain.ErrInvalidKey},
		{"invalid upload id", up.Key, "has space", []int32{1}, domain.ErrInvalidUploadID},
		{"part number zero", up.Key, up.UploadID, []int32{0}, domain.ErrInvalidPartNumber},
		{"duplicated part", up.Key, up.UploadID, []int32{1, 1}, domain.ErrInvalidPartNumber},
		{"unknown upload", up.Key, "unknown", []int32{1}, domain.ErrUploadNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := svc.PartURLs(ctx, tt.key, tt.id, tt.numbers); !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// --- ListParts -------------------------------------------------------------------

func TestMultipartListParts(t *testing.T) {
	svc, store := newMultipart(t, 100*mib)
	up := start(t, svc, "application/pdf")
	putPart(t, store, up, 1, pdfPart(domain.MinPartSize))

	parts, err := svc.ListParts(context.Background(), up.Key, up.UploadID)
	if err != nil || len(parts) != 1 || parts[0].Number != 1 {
		t.Fatalf("ListParts = %+v, %v", parts, err)
	}
}

// --- Complete --------------------------------------------------------------------

func TestMultipartComplete(t *testing.T) {
	svc, store := newMultipart(t, 100*mib)
	ctx := context.Background()
	up := start(t, svc, "application/pdf")
	putPart(t, store, up, 1, pdfPart(domain.MinPartSize))
	putPart(t, store, up, 2, []byte("tail"))

	file, err := svc.Complete(ctx, up.Key, up.UploadID, 2)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if file.Key != up.Key || file.Size != domain.MinPartSize+4 || file.ContentType != "application/pdf" {
		t.Errorf("file = %+v", file)
	}
	if _, err := store.Stat(ctx, up.Key); err != nil {
		t.Errorf("object was not created: %v", err)
	}
}

func TestMultipartComplete_GapIsRejectedAndUploadIsKept(t *testing.T) {
	svc, store := newMultipart(t, 100*mib)
	ctx := context.Background()
	up := start(t, svc, "application/pdf")
	putPart(t, store, up, 1, pdfPart(domain.MinPartSize))
	putPart(t, store, up, 2, pdfPart(domain.MinPartSize))
	putPart(t, store, up, 4, []byte("tail")) // part 3 never sent

	_, err := svc.Complete(ctx, up.Key, up.UploadID, 3)
	if !errors.Is(err, domain.ErrMissingParts) {
		t.Fatalf("err = %v, want ErrMissingParts", err)
	}
	// The client can still fix it: the upload must survive.
	if _, err := svc.ListParts(ctx, up.Key, up.UploadID); err != nil {
		t.Fatalf("upload should still exist: %v", err)
	}
}

func TestMultipartComplete_PartTooSmall(t *testing.T) {
	svc, store := newMultipart(t, 100*mib)
	up := start(t, svc, "application/pdf")
	putPart(t, store, up, 1, pdfPart(1*mib))
	putPart(t, store, up, 2, []byte("tail"))

	if _, err := svc.Complete(context.Background(), up.Key, up.UploadID, 2); !errors.Is(err, domain.ErrPartTooSmall) {
		t.Fatalf("err = %v, want ErrPartTooSmall", err)
	}
}

func TestMultipartComplete_TooLargeAbortsTheUpload(t *testing.T) {
	svc, store := newMultipart(t, 6*mib)
	ctx := context.Background()
	up := start(t, svc, "application/pdf")
	putPart(t, store, up, 1, pdfPart(domain.MinPartSize))
	putPart(t, store, up, 2, bytes.Repeat([]byte("b"), 2*mib))

	if _, err := svc.Complete(ctx, up.Key, up.UploadID, 2); !errors.Is(err, domain.ErrFileTooLarge) {
		t.Fatalf("err = %v, want ErrFileTooLarge", err)
	}
	if _, err := svc.ListParts(ctx, up.Key, up.UploadID); !errors.Is(err, domain.ErrUploadNotFound) {
		t.Errorf("oversized upload should be aborted, ListParts err = %v", err)
	}
	if _, err := store.Stat(ctx, up.Key); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("no object should exist, Stat err = %v", err)
	}
}

func TestMultipartComplete_ContentMismatchDeletesTheObject(t *testing.T) {
	svc, store := newMultipart(t, 100*mib)
	ctx := context.Background()
	up := start(t, svc, "image/png")        // declares PNG...
	putPart(t, store, up, 1, pdfPart(1024)) // ...but sends a PDF

	if _, err := svc.Complete(ctx, up.Key, up.UploadID, 1); !errors.Is(err, domain.ErrContentTypeMismatch) {
		t.Fatalf("err = %v, want ErrContentTypeMismatch", err)
	}
	if _, err := store.Stat(ctx, up.Key); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("mismatched object must be deleted, Stat err = %v", err)
	}
}

func TestMultipartComplete_IsIdempotent(t *testing.T) {
	svc, store := newMultipart(t, 100*mib)
	ctx := context.Background()
	up := start(t, svc, "application/pdf")
	putPart(t, store, up, 1, pdfPart(1024))

	first, err := svc.Complete(ctx, up.Key, up.UploadID, 1)
	if err != nil {
		t.Fatalf("first Complete: %v", err)
	}
	// A retry (e.g. the response was lost) must not fail with "upload not found".
	second, err := svc.Complete(ctx, up.Key, up.UploadID, 1)
	if err != nil {
		t.Fatalf("second Complete: %v", err)
	}
	if second.Key != first.Key || second.Size != first.Size {
		t.Errorf("retry returned %+v, want %+v", second, first)
	}
}

func TestMultipartComplete_UnknownUpload(t *testing.T) {
	svc, _ := newMultipart(t, 100*mib)
	if _, err := svc.Complete(context.Background(), "abc123.pdf", "unknown", 1); !errors.Is(err, domain.ErrUploadNotFound) {
		t.Fatalf("err = %v, want ErrUploadNotFound", err)
	}
}

// --- Abort -------------------------------------------------------------------------

func TestMultipartAbort(t *testing.T) {
	svc, store := newMultipart(t, 100*mib)
	ctx := context.Background()
	up := start(t, svc, "application/pdf")
	putPart(t, store, up, 1, pdfPart(1024))

	if err := svc.Abort(ctx, up.Key, up.UploadID); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	if err := svc.Abort(ctx, up.Key, up.UploadID); !errors.Is(err, domain.ErrUploadNotFound) {
		t.Errorf("second Abort: err = %v, want ErrUploadNotFound", err)
	}
}

// --- input validation shared by key-based operations ------------------------------

func TestMultipartOperations_ValidateInput(t *testing.T) {
	svc, _ := newMultipart(t, 100*mib)
	ctx := context.Background()

	if _, err := svc.ListParts(ctx, "a/b", "id"); !errors.Is(err, domain.ErrInvalidKey) {
		t.Errorf("ListParts: %v", err)
	}
	if _, err := svc.Complete(ctx, "abc.pdf", "", 1); !errors.Is(err, domain.ErrInvalidUploadID) {
		t.Errorf("Complete: %v", err)
	}
	if _, err := svc.Complete(ctx, "abc.pdf", "id", 0); !errors.Is(err, domain.ErrInvalidPartNumber) {
		t.Errorf("Complete with total 0: %v", err)
	}
	if err := svc.Abort(ctx, "..", "id"); !errors.Is(err, domain.ErrInvalidKey) {
		t.Errorf("Abort: %v", err)
	}
}

// countingStorage records how many multipart uploads were opened.
type countingStorage struct {
	*memory.Storage
	created int
}

func (c *countingStorage) CreateMultipart(ctx context.Context, key, contentType string) (string, error) {
	c.created++
	return c.Storage.CreateMultipart(ctx, key, contentType)
}

func TestMultipartStart_WithSizeReturnsPartPlan(t *testing.T) {
	svc, _ := newMultipart(t, 100*mib)

	up, err := svc.Start(context.Background(), usecase.StartInput{ContentType: "application/pdf", Size: 12 * mib})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if up.PartSize != domain.MinPartSize || up.PartCount != 3 {
		t.Fatalf("plan = size %d count %d, want %d and 3", up.PartSize, up.PartCount, domain.MinPartSize)
	}
}

func TestMultipartStart_WithoutSizeStillWorks(t *testing.T) {
	svc, _ := newMultipart(t, 100*mib)

	up, err := svc.Start(context.Background(), usecase.StartInput{ContentType: "application/pdf"})
	if err != nil || up.PartSize != domain.MinPartSize || up.PartCount != 0 {
		t.Fatalf("Start = %+v, %v; want min part size and unknown count", up, err)
	}
}

func TestMultipartStart_TooLargeIsRejectedBeforeOpeningTheUpload(t *testing.T) {
	store := &countingStorage{Storage: memory.New()}
	svc := usecase.NewMultipart(store, store, fixedID("abc123"), usecase.MultipartOptions{
		Policy: domain.UploadPolicy{MaxBytes: 10 * mib, AllowedContentTypes: []string{"application/pdf"}},
	})

	_, err := svc.Start(context.Background(), usecase.StartInput{ContentType: "application/pdf", Size: 10*mib + 1})
	if !errors.Is(err, domain.ErrFileTooLarge) {
		t.Fatalf("err = %v, want ErrFileTooLarge", err)
	}
	if store.created != 0 {
		t.Fatalf("%d multipart upload(s) opened, want none", store.created)
	}
}

func TestMultipartStart_NegativeSizeIsInvalid(t *testing.T) {
	svc, _ := newMultipart(t, 100*mib)
	if _, err := svc.Start(context.Background(), usecase.StartInput{ContentType: "application/pdf", Size: -1}); !errors.Is(err, domain.ErrInvalidSize) {
		t.Fatalf("err = %v, want ErrInvalidSize", err)
	}
}
