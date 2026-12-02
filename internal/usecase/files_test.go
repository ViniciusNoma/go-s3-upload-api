package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/metadata/memmeta"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// --- test doubles --------------------------------------------------------

const testID = "0123456789abcdef0123456789abcdef"

type fixedID string

func (f fixedID) NewID() string { return string(f) }

// seqIDs hands out increasing 32-hex-character IDs.
type seqIDs struct{ n atomic.Int64 }

func (s *seqIDs) NewID() string { return fmt.Sprintf("%032x", s.n.Add(1)) }

// clock moves one second per reading, so every record gets its own time.
type clock struct{ now time.Time }

func newClock() *clock { return &clock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time { c.now = c.now.Add(time.Second); return c.now }

var errBoom = errors.New("boom")

// failingPut simulates the storage being down on writes.
type failingPut struct{ usecase.FileStorage }

func (failingPut) Put(context.Context, string, io.Reader, int64, string) error { return errBoom }

// failingDelete simulates the storage failing to remove an object.
type failingDelete struct{ usecase.FileStorage }

func (failingDelete) Delete(context.Context, string) error { return errBoom }

// failingCreate simulates the database being down on inserts.
type failingCreate struct{ usecase.FileRepository }

func (failingCreate) Create(context.Context, domain.FileRecord) (domain.FileRecord, error) {
	return domain.FileRecord{}, errBoom
}

// --- helpers --------------------------------------------------------------

var pngHeader = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

type filesEnv struct {
	svc   *usecase.Files
	store *memory.Storage
	repo  *memmeta.Repository
}

func newFilesEnv(t *testing.T, ids usecase.IDGenerator) filesEnv {
	t.Helper()
	store := memory.New()
	repo := memmeta.New(newClock().Now)
	return filesEnv{
		svc:   usecase.NewFiles(store, repo, ids, filesOptions()),
		store: store,
		repo:  repo,
	}
}

func filesOptions() usecase.Options {
	return usecase.Options{
		Policy: domain.UploadPolicy{
			MaxBytes:            1 << 20,
			AllowedContentTypes: []string{"image/png", "text/plain"},
		},
		PresignTTL: 15 * time.Minute,
	}
}

func upload(content []byte, name string) usecase.UploadInput {
	return usecase.UploadInput{Size: int64(len(content)), Body: bytes.NewReader(content), Name: name}
}

func mustGet(t *testing.T, repo usecase.FileRepository, id string) domain.FileRecord {
	t.Helper()
	rec, err := repo.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("repo.Get(%s): %v", id, err)
	}
	return rec
}

// --- Upload -------------------------------------------------------------------

func TestUpload_StoresObjectAndReadyRecord(t *testing.T) {
	env := newFilesEnv(t, fixedID(testID))
	ctx := context.Background()

	rec, err := env.svc.Upload(ctx, upload(pngHeader, "C:\\photos\\Holiday \"best\".png"))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}

	want := domain.FileRecord{
		ID: testID, Key: testID + ".png", OriginalName: "Holiday best.png",
		ContentType: "image/png", Size: int64(len(pngHeader)), Status: domain.StatusReady,
	}
	if rec.ID != want.ID || rec.Key != want.Key || rec.OriginalName != want.OriginalName ||
		rec.ContentType != want.ContentType || rec.Size != want.Size || rec.Status != want.Status {
		t.Fatalf("record = %+v, want %+v", rec, want)
	}
	if stored := mustGet(t, env.repo, testID); stored.Status != domain.StatusReady {
		t.Errorf("stored status = %s, want ready", stored.Status)
	}

	body, meta, err := env.store.Get(ctx, rec.Key)
	if err != nil {
		t.Fatalf("object was not stored: %v", err)
	}
	defer body.Close()
	got, _ := io.ReadAll(body)
	if !bytes.Equal(got, pngHeader) || meta.ContentType != "image/png" {
		t.Errorf("stored object differs: %q (%s)", got, meta.ContentType)
	}
}

func TestUpload_DetectsTypeFromContentNotFromName(t *testing.T) {
	env := newFilesEnv(t, fixedID(testID))

	// HTML disguised as PNG must be rejected.
	_, err := env.svc.Upload(context.Background(), upload([]byte("<html><script>alert(1)</script></html>"), "cat.png"))
	if !errors.Is(err, domain.ErrContentTypeNotAllowed) {
		t.Fatalf("err = %v, want ErrContentTypeNotAllowed", err)
	}
}

func TestUpload_RejectsInvalidFilesWithoutWritingAnything(t *testing.T) {
	tests := []struct {
		name    string
		input   usecase.UploadInput
		wantErr error
	}{
		{"empty", upload(nil, "a.txt"), domain.ErrEmptyFile},
		{"too large", upload(bytes.Repeat([]byte("a"), 1<<20+1), "a.txt"), domain.ErrFileTooLarge},
		{"type not allowed", upload([]byte("%PDF-1.4\n"), "a.pdf"), domain.ErrContentTypeNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newFilesEnv(t, fixedID(testID))
			_, err := env.svc.Upload(context.Background(), tt.input)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if _, err := env.repo.Get(context.Background(), testID); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("no record should exist, Get err = %v", err)
			}
			if _, err := env.store.Stat(context.Background(), testID+".txt"); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("no object should exist, Stat err = %v", err)
			}
		})
	}
}

func TestUpload_StorageFailureMarksTheRecordFailed(t *testing.T) {
	repo := memmeta.New(newClock().Now)
	svc := usecase.NewFiles(failingPut{memory.New()}, repo, fixedID(testID), filesOptions())

	_, err := svc.Upload(context.Background(), upload([]byte("hello"), "a.txt"))
	if !errors.Is(err, errBoom) {
		t.Fatalf("err = %v, want errBoom", err)
	}
	if rec := mustGet(t, repo, testID); rec.Status != domain.StatusFailed {
		t.Fatalf("status = %s, want failed", rec.Status)
	}
}

func TestUpload_DatabaseFailureStoresNoObject(t *testing.T) {
	// The row comes first: without it, the object would be an orphan.
	store := memory.New()
	svc := usecase.NewFiles(store, failingCreate{memmeta.New(newClock().Now)}, fixedID(testID), filesOptions())

	if _, err := svc.Upload(context.Background(), upload([]byte("hello"), "a.txt")); !errors.Is(err, errBoom) {
		t.Fatalf("err = %v, want errBoom", err)
	}
	if _, err := store.Stat(context.Background(), testID+".txt"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("no object should exist, Stat err = %v", err)
	}
}

// --- Download / Delete / URL --------------------------------------------------

func TestOperationsWithID_RejectInvalidID(t *testing.T) {
	env := newFilesEnv(t, fixedID(testID))
	ctx := context.Background()
	bad := "../etc/passwd"

	if _, _, err := env.svc.Download(ctx, bad); !errors.Is(err, domain.ErrInvalidID) {
		t.Errorf("Download: err = %v, want ErrInvalidID", err)
	}
	if err := env.svc.Delete(ctx, bad); !errors.Is(err, domain.ErrInvalidID) {
		t.Errorf("Delete: err = %v, want ErrInvalidID", err)
	}
	if _, err := env.svc.DownloadURL(ctx, bad); !errors.Is(err, domain.ErrInvalidID) {
		t.Errorf("DownloadURL: err = %v, want ErrInvalidID", err)
	}
}

func TestOperationsWithID_OnlyReadyFilesExist(t *testing.T) {
	ctx := context.Background()
	notReady := map[string]func(t *testing.T, repo *memmeta.Repository){
		"unknown": func(*testing.T, *memmeta.Repository) {},
		"pending": func(t *testing.T, repo *memmeta.Repository) {
			if _, err := repo.Create(ctx, domain.FileRecord{ID: testID, Key: testID + ".txt", ContentType: "text/plain"}); err != nil {
				t.Fatal(err)
			}
		},
		"failed": func(t *testing.T, repo *memmeta.Repository) {
			if _, err := repo.Create(ctx, domain.FileRecord{ID: testID, Key: testID + ".txt", ContentType: "text/plain"}); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.Transition(ctx, usecase.StatusChange{ID: testID, From: domain.StatusPending, To: domain.StatusFailed}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range notReady {
		t.Run(name, func(t *testing.T) {
			env := newFilesEnv(t, fixedID(testID))
			setup(t, env.repo)

			if _, _, err := env.svc.Download(ctx, testID); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("Download: err = %v, want ErrNotFound", err)
			}
			if err := env.svc.Delete(ctx, testID); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("Delete: err = %v, want ErrNotFound", err)
			}
			if _, err := env.svc.DownloadURL(ctx, testID); !errors.Is(err, domain.ErrNotFound) {
				t.Errorf("DownloadURL: err = %v, want ErrNotFound", err)
			}
		})
	}
}

func TestDelete_IsSoftAndRemovesTheObject(t *testing.T) {
	env := newFilesEnv(t, fixedID(testID))
	ctx := context.Background()
	rec, err := env.svc.Upload(ctx, upload([]byte("hello"), "a.txt"))
	if err != nil {
		t.Fatal(err)
	}

	if err := env.svc.Delete(ctx, rec.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	stored := mustGet(t, env.repo, rec.ID)
	if stored.Status != domain.StatusDeleted || stored.DeletedAt.IsZero() || stored.PurgedAt.IsZero() {
		t.Errorf("record = %+v, want deleted, with DeletedAt and PurgedAt", stored)
	}
	if _, err := env.store.Stat(ctx, rec.Key); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("object should be removed, Stat err = %v", err)
	}
	if err := env.svc.Delete(ctx, rec.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("second Delete: err = %v, want ErrNotFound", err)
	}
}

func TestDelete_StorageFailureStillHidesTheFile(t *testing.T) {
	// The row is the source of truth: once it says deleted, the file is gone
	// for clients. A leftover object is cleaned up later by the reconciler.
	store := memory.New()
	repo := memmeta.New(newClock().Now)
	ctx := context.Background()
	rec, err := usecase.NewFiles(store, repo, fixedID(testID), filesOptions()).Upload(ctx, upload([]byte("hello"), "a.txt"))
	if err != nil {
		t.Fatal(err)
	}

	svc := usecase.NewFiles(failingDelete{store}, repo, fixedID(testID), filesOptions())
	if err := svc.Delete(ctx, rec.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := svc.Download(ctx, rec.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Download after Delete: err = %v, want ErrNotFound", err)
	}
	if got := mustGet(t, repo, rec.ID); !got.PurgedAt.IsZero() {
		t.Fatalf("record = %+v, want PurgedAt zero so the reconciler retries the removal", got)
	}
}

// --- full lifecycle ----------------------------------------------------------

func TestFullLifecycle(t *testing.T) {
	env := newFilesEnv(t, fixedID(testID))
	ctx := context.Background()

	file, err := env.svc.Upload(ctx, upload([]byte("hello world"), "notes.txt"))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}

	page, err := env.svc.List(ctx, usecase.ListInput{})
	if err != nil || len(page.Files) != 1 || page.Files[0].ID != file.ID || page.NextCursor != "" {
		t.Fatalf("List = %+v, %v; want [%s] and no next cursor", page, err, file.ID)
	}

	body, rec, err := env.svc.Download(ctx, file.ID)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	got, _ := io.ReadAll(body)
	body.Close()
	if string(got) != "hello world" || !strings.HasPrefix(rec.ContentType, "text/plain") || rec.OriginalName != "notes.txt" {
		t.Fatalf("Download = %q (%+v)", got, rec)
	}

	url, err := env.svc.DownloadURL(ctx, file.ID)
	if err != nil || url.URL == "" || url.ExpiresIn != 15*time.Minute {
		t.Fatalf("DownloadURL = %+v, %v", url, err)
	}

	if err := env.svc.Delete(ctx, file.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := env.svc.Download(ctx, file.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("after Delete, Download err = %v, want ErrNotFound", err)
	}
}
