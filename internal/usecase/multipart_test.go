package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/metadata/memmeta"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

const mib = 1 << 20

// pdfPart returns a part of the given size that sniffs as application/pdf.
func pdfPart(size int) []byte {
	return append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("a"), size-9)...)
}

type multipartEnv struct {
	svc   *usecase.Multipart
	store *memory.Storage
	repo  *memmeta.Repository
}

func multipartOptions(maxBytes int64) usecase.MultipartOptions {
	return usecase.MultipartOptions{
		Policy: domain.UploadPolicy{
			MaxBytes:            maxBytes,
			AllowedContentTypes: []string{"application/pdf", "image/png", "text/plain"},
		},
		PresignTTL: 10 * time.Minute,
	}
}

func newMultipart(t *testing.T, maxBytes int64) multipartEnv {
	t.Helper()
	store := memory.New()
	repo := memmeta.New(newClock().Now)
	return multipartEnv{
		svc:   usecase.NewMultipart(store, store, repo, fixedID(testID), multipartOptions(maxBytes)),
		store: store,
		repo:  repo,
	}
}

func (e multipartEnv) start(t *testing.T, contentType string) usecase.StartedUpload {
	t.Helper()
	up, err := e.svc.Start(context.Background(), usecase.StartInput{ContentType: contentType, Name: "doc.pdf"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return up
}

// putPart plays the client: it PUTs a part straight to the storage, using
// the key and upload ID only the server knows.
func (e multipartEnv) putPart(t *testing.T, id string, n int32, data []byte) {
	t.Helper()
	rec := mustGet(t, e.repo, id)
	if err := e.store.UploadPart(rec.Key, rec.UploadID, n, data); err != nil {
		t.Fatalf("UploadPart %d: %v", n, err)
	}
}

func (e multipartEnv) status(t *testing.T, id string) domain.Status {
	t.Helper()
	return mustGet(t, e.repo, id).Status
}

// --- Start ---------------------------------------------------------------------

func TestMultipartStart_OpensTheUploadAndRecordsIt(t *testing.T) {
	env := newMultipart(t, 100*mib)

	up := env.start(t, "Application/PDF")

	if up.ID != testID || up.MinPartSize != domain.MinPartSize || up.MaxPartNumber != domain.MaxPartNumber || up.MaxSize != 100*mib {
		t.Errorf("started upload = %+v", up)
	}
	rec := mustGet(t, env.repo, up.ID)
	if rec.Status != domain.StatusUploading || rec.UploadID == "" || rec.Key != testID+".pdf" ||
		rec.ContentType != "application/pdf" || rec.OriginalName != "doc.pdf" {
		t.Fatalf("record = %+v", rec)
	}
	if _, err := env.store.ListParts(context.Background(), rec.Key, rec.UploadID); err != nil {
		t.Fatalf("multipart upload should be open in the storage: %v", err)
	}
}

func TestMultipartStart_RejectsDisallowedType(t *testing.T) {
	env := newMultipart(t, 100*mib)
	if _, err := env.svc.Start(context.Background(), usecase.StartInput{ContentType: "text/html"}); !errors.Is(err, domain.ErrContentTypeNotAllowed) {
		t.Fatalf("err = %v, want ErrContentTypeNotAllowed", err)
	}
}

func TestMultipartStart_WithSizeReturnsPartPlan(t *testing.T) {
	env := newMultipart(t, 100*mib)

	up, err := env.svc.Start(context.Background(), usecase.StartInput{ContentType: "application/pdf", Size: 12 * mib})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if up.PartSize != domain.MinPartSize || up.PartCount != 3 {
		t.Fatalf("plan = size %d count %d, want %d and 3", up.PartSize, up.PartCount, domain.MinPartSize)
	}
}

func TestMultipartStart_WithoutSizeStillWorks(t *testing.T) {
	env := newMultipart(t, 100*mib)

	up, err := env.svc.Start(context.Background(), usecase.StartInput{ContentType: "application/pdf"})
	if err != nil || up.PartSize != domain.MinPartSize || up.PartCount != 0 {
		t.Fatalf("Start = %+v, %v; want min part size and unknown count", up, err)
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

func TestMultipartStart_TooLargeIsRejectedBeforeWritingAnything(t *testing.T) {
	store := &countingStorage{Storage: memory.New()}
	repo := memmeta.New(newClock().Now)
	svc := usecase.NewMultipart(store, store, repo, fixedID(testID), multipartOptions(10*mib))

	_, err := svc.Start(context.Background(), usecase.StartInput{ContentType: "application/pdf", Size: 10*mib + 1})
	if !errors.Is(err, domain.ErrFileTooLarge) {
		t.Fatalf("err = %v, want ErrFileTooLarge", err)
	}
	if store.created != 0 {
		t.Fatalf("%d multipart upload(s) opened, want none", store.created)
	}
	if _, err := repo.Get(context.Background(), testID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("no record should exist, Get err = %v", err)
	}
}

func TestMultipartStart_NegativeSizeIsInvalid(t *testing.T) {
	env := newMultipart(t, 100*mib)
	if _, err := env.svc.Start(context.Background(), usecase.StartInput{ContentType: "application/pdf", Size: -1}); !errors.Is(err, domain.ErrInvalidSize) {
		t.Fatalf("err = %v, want ErrInvalidSize", err)
	}
}

// failingCreateMultipart simulates the storage refusing to open an upload.
type failingCreateMultipart struct{ *memory.Storage }

func (failingCreateMultipart) CreateMultipart(context.Context, string, string) (string, error) {
	return "", errBoom
}

func TestMultipartStart_StorageFailureMarksTheRecordFailed(t *testing.T) {
	store := failingCreateMultipart{memory.New()}
	repo := memmeta.New(newClock().Now)
	svc := usecase.NewMultipart(store, store, repo, fixedID(testID), multipartOptions(100*mib))

	if _, err := svc.Start(context.Background(), usecase.StartInput{ContentType: "application/pdf"}); !errors.Is(err, errBoom) {
		t.Fatalf("err = %v, want errBoom", err)
	}
	if rec := mustGet(t, repo, testID); rec.Status != domain.StatusFailed {
		t.Fatalf("status = %s, want failed", rec.Status)
	}
}

// --- PartURLs ------------------------------------------------------------------

func TestMultipartPartURLs(t *testing.T) {
	env := newMultipart(t, 100*mib)
	up := env.start(t, "application/pdf")

	urls, err := env.svc.PartURLs(context.Background(), up.ID, []int32{2, 1})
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
	env := newMultipart(t, 100*mib)
	up := env.start(t, "application/pdf")
	ctx := context.Background()

	tests := []struct {
		name    string
		id      string
		numbers []int32
		wantErr error
	}{
		{"invalid id", "../x", []int32{1}, domain.ErrInvalidID},
		{"part number zero", up.ID, []int32{0}, domain.ErrInvalidPartNumber},
		{"duplicated part", up.ID, []int32{1, 1}, domain.ErrInvalidPartNumber},
		{"unknown upload", "ffffffffffffffffffffffffffffffff", []int32{1}, domain.ErrUploadNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := env.svc.PartURLs(ctx, tt.id, tt.numbers); !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

// --- ListParts -------------------------------------------------------------------

func TestMultipartListParts(t *testing.T) {
	env := newMultipart(t, 100*mib)
	up := env.start(t, "application/pdf")
	env.putPart(t, up.ID, 1, pdfPart(domain.MinPartSize))

	parts, err := env.svc.ListParts(context.Background(), up.ID)
	if err != nil || len(parts) != 1 || parts[0].Number != 1 {
		t.Fatalf("ListParts = %+v, %v", parts, err)
	}
}

// --- Complete --------------------------------------------------------------------

func TestMultipartComplete(t *testing.T) {
	env := newMultipart(t, 100*mib)
	ctx := context.Background()
	up := env.start(t, "application/pdf")
	env.putPart(t, up.ID, 1, pdfPart(domain.MinPartSize))
	env.putPart(t, up.ID, 2, []byte("tail"))

	rec, err := env.svc.Complete(ctx, up.ID, 2)
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if rec.ID != up.ID || rec.Status != domain.StatusReady || rec.Size != domain.MinPartSize+4 ||
		rec.ContentType != "application/pdf" || rec.OriginalName != "doc.pdf" {
		t.Errorf("record = %+v", rec)
	}
	if _, err := env.store.Stat(ctx, rec.Key); err != nil {
		t.Errorf("object was not created: %v", err)
	}
}

func TestMultipartComplete_GapIsRejectedAndUploadIsKept(t *testing.T) {
	env := newMultipart(t, 100*mib)
	ctx := context.Background()
	up := env.start(t, "application/pdf")
	env.putPart(t, up.ID, 1, pdfPart(domain.MinPartSize))
	env.putPart(t, up.ID, 2, pdfPart(domain.MinPartSize))
	env.putPart(t, up.ID, 4, []byte("tail")) // part 3 never sent

	if _, err := env.svc.Complete(ctx, up.ID, 3); !errors.Is(err, domain.ErrMissingParts) {
		t.Fatalf("err = %v, want ErrMissingParts", err)
	}
	// The client can still fix it: the upload must survive.
	if _, err := env.svc.ListParts(ctx, up.ID); err != nil {
		t.Fatalf("upload should still exist: %v", err)
	}
	if s := env.status(t, up.ID); s != domain.StatusUploading {
		t.Fatalf("status = %s, want uploading", s)
	}
}

func TestMultipartComplete_PartTooSmall(t *testing.T) {
	env := newMultipart(t, 100*mib)
	up := env.start(t, "application/pdf")
	env.putPart(t, up.ID, 1, pdfPart(1*mib))
	env.putPart(t, up.ID, 2, []byte("tail"))

	if _, err := env.svc.Complete(context.Background(), up.ID, 2); !errors.Is(err, domain.ErrPartTooSmall) {
		t.Fatalf("err = %v, want ErrPartTooSmall", err)
	}
}

func TestMultipartComplete_TooLargeAbortsTheUpload(t *testing.T) {
	env := newMultipart(t, 6*mib)
	ctx := context.Background()
	up := env.start(t, "application/pdf")
	env.putPart(t, up.ID, 1, pdfPart(domain.MinPartSize))
	env.putPart(t, up.ID, 2, bytes.Repeat([]byte("b"), 2*mib))
	rec := mustGet(t, env.repo, up.ID)

	if _, err := env.svc.Complete(ctx, up.ID, 2); !errors.Is(err, domain.ErrFileTooLarge) {
		t.Fatalf("err = %v, want ErrFileTooLarge", err)
	}
	if _, err := env.store.ListParts(ctx, rec.Key, rec.UploadID); !errors.Is(err, domain.ErrUploadNotFound) {
		t.Errorf("oversized upload should be aborted, ListParts err = %v", err)
	}
	if _, err := env.store.Stat(ctx, rec.Key); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("no object should exist, Stat err = %v", err)
	}
	if s := env.status(t, up.ID); s != domain.StatusFailed {
		t.Errorf("status = %s, want failed", s)
	}
}

func TestMultipartComplete_ContentMismatchDeletesTheObject(t *testing.T) {
	env := newMultipart(t, 100*mib)
	ctx := context.Background()
	up := env.start(t, "image/png")         // declares PNG...
	env.putPart(t, up.ID, 1, pdfPart(1024)) // ...but sends a PDF

	if _, err := env.svc.Complete(ctx, up.ID, 1); !errors.Is(err, domain.ErrContentTypeMismatch) {
		t.Fatalf("err = %v, want ErrContentTypeMismatch", err)
	}
	if _, err := env.store.Stat(ctx, testID+".png"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("mismatched object must be deleted, Stat err = %v", err)
	}
	if s := env.status(t, up.ID); s != domain.StatusFailed {
		t.Errorf("status = %s, want failed", s)
	}
}

func TestMultipartComplete_IsIdempotent(t *testing.T) {
	env := newMultipart(t, 100*mib)
	ctx := context.Background()
	up := env.start(t, "application/pdf")
	env.putPart(t, up.ID, 1, pdfPart(1024))

	first, err := env.svc.Complete(ctx, up.ID, 1)
	if err != nil {
		t.Fatalf("first Complete: %v", err)
	}
	// A retry (e.g. the response was lost) must not fail with "upload not found".
	second, err := env.svc.Complete(ctx, up.ID, 1)
	if err != nil {
		t.Fatalf("second Complete: %v", err)
	}
	if second.ID != first.ID || second.Size != first.Size || second.Status != domain.StatusReady {
		t.Errorf("retry returned %+v, want %+v", second, first)
	}
}

// lostTransition fails the first move to ready, like a crash between the
// storage assembling the object and the database recording it.
type lostTransition struct {
	usecase.FileRepository
	failed bool
}

func (l *lostTransition) Transition(ctx context.Context, c usecase.StatusChange) (domain.FileRecord, error) {
	if c.To == domain.StatusReady && !l.failed {
		l.failed = true
		return domain.FileRecord{}, errBoom
	}
	return l.FileRepository.Transition(ctx, c)
}

func TestMultipartComplete_RetryAfterACrashFinishesTheRecord(t *testing.T) {
	store := memory.New()
	repo := memmeta.New(newClock().Now)
	svc := usecase.NewMultipart(store, store, &lostTransition{FileRepository: repo}, fixedID(testID), multipartOptions(100*mib))
	env := multipartEnv{svc: svc, store: store, repo: repo}
	ctx := context.Background()
	up := env.start(t, "application/pdf")
	env.putPart(t, up.ID, 1, pdfPart(1024))

	if _, err := svc.Complete(ctx, up.ID, 1); !errors.Is(err, errBoom) {
		t.Fatalf("first Complete: err = %v, want errBoom", err)
	}
	// The storage upload is gone (assembled), but the record is still uploading.
	rec, err := svc.Complete(ctx, up.ID, 1)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if rec.Status != domain.StatusReady || rec.Size != 1024 {
		t.Fatalf("record = %+v, want ready with size 1024", rec)
	}
}

func TestMultipartComplete_UnknownUpload(t *testing.T) {
	env := newMultipart(t, 100*mib)
	if _, err := env.svc.Complete(context.Background(), testID, 1); !errors.Is(err, domain.ErrUploadNotFound) {
		t.Fatalf("err = %v, want ErrUploadNotFound", err)
	}
}

// --- Abort -------------------------------------------------------------------------

func TestMultipartAbort(t *testing.T) {
	env := newMultipart(t, 100*mib)
	ctx := context.Background()
	up := env.start(t, "application/pdf")
	env.putPart(t, up.ID, 1, pdfPart(1024))
	rec := mustGet(t, env.repo, up.ID)

	if err := env.svc.Abort(ctx, up.ID); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	if got := mustGet(t, env.repo, up.ID); got.Status != domain.StatusFailed || got.PurgedAt.IsZero() {
		t.Errorf("record = %+v, want failed and purged", got)
	}
	if _, err := env.store.ListParts(ctx, rec.Key, rec.UploadID); !errors.Is(err, domain.ErrUploadNotFound) {
		t.Errorf("parts should be discarded, ListParts err = %v", err)
	}
	if err := env.svc.Abort(ctx, up.ID); !errors.Is(err, domain.ErrUploadNotFound) {
		t.Errorf("second Abort: err = %v, want ErrUploadNotFound", err)
	}
	if _, err := env.svc.Complete(ctx, up.ID, 1); !errors.Is(err, domain.ErrUploadNotFound) {
		t.Errorf("Complete after Abort: err = %v, want ErrUploadNotFound", err)
	}
}

func TestMultipartAbort_CompletedUploadCannotBeAborted(t *testing.T) {
	env := newMultipart(t, 100*mib)
	ctx := context.Background()
	up := env.start(t, "application/pdf")
	env.putPart(t, up.ID, 1, pdfPart(1024))
	if _, err := env.svc.Complete(ctx, up.ID, 1); err != nil {
		t.Fatal(err)
	}

	if err := env.svc.Abort(ctx, up.ID); !errors.Is(err, domain.ErrUploadNotFound) {
		t.Fatalf("err = %v, want ErrUploadNotFound", err)
	}
	if s := env.status(t, up.ID); s != domain.StatusReady {
		t.Fatalf("status = %s, want ready", s)
	}
}

// --- input validation shared by ID-based operations -------------------------------

func TestMultipartOperations_ValidateInput(t *testing.T) {
	env := newMultipart(t, 100*mib)
	ctx := context.Background()

	if _, err := env.svc.ListParts(ctx, "a/b"); !errors.Is(err, domain.ErrInvalidID) {
		t.Errorf("ListParts: %v", err)
	}
	if _, err := env.svc.Complete(ctx, "abc.pdf", 1); !errors.Is(err, domain.ErrInvalidID) {
		t.Errorf("Complete: %v", err)
	}
	if _, err := env.svc.Complete(ctx, testID, 0); !errors.Is(err, domain.ErrInvalidPartNumber) {
		t.Errorf("Complete with total 0: %v", err)
	}
	if err := env.svc.Abort(ctx, ".."); !errors.Is(err, domain.ErrInvalidID) {
		t.Errorf("Abort: %v", err)
	}
}
