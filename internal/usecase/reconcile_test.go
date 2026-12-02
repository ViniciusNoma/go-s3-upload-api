package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/metadata/memmeta"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// manualClock is shared by the repository and the reconciler.
type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

const (
	staleAfter   = 15 * time.Minute
	abandonAfter = 24 * time.Hour
)

type reconcileEnv struct {
	clock *manualClock
	store *memory.Storage
	repo  *memmeta.Repository
	rec   *usecase.Reconciler
	seq   int
}

func newReconcileEnv(t *testing.T) *reconcileEnv {
	t.Helper()
	clock := &manualClock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	store := memory.New()
	return newReconcileEnvWith(t, clock, store, store)
}

func newReconcileEnvWith(t *testing.T, clock *manualClock, store *memory.Storage, storage interface {
	usecase.FileStorage
	usecase.MultipartStorage
}) *reconcileEnv {
	t.Helper()
	repo := memmeta.New(clock.Now)
	return &reconcileEnv{
		clock: clock,
		store: store,
		repo:  repo,
		rec: usecase.NewReconciler(storage, storage, repo, usecase.ReconcileOptions{
			StaleAfter:   staleAfter,
			AbandonAfter: abandonAfter,
			Lease:        5 * time.Minute,
			BatchSize:    100,
			Now:          clock.Now,
		}),
	}
}

// row creates a record (key <id>.pdf) and moves it through the statuses.
// For uploading it opens a real multipart upload in the storage.
func (e *reconcileEnv) row(t *testing.T, path ...domain.Status) domain.FileRecord {
	t.Helper()
	ctx := context.Background()
	e.seq++
	id := fmt.Sprintf("%032x", e.seq)
	rec, err := e.repo.Create(ctx, domain.FileRecord{ID: id, Key: id + ".pdf", ContentType: "application/pdf", OriginalName: "a.pdf"})
	if err != nil {
		t.Fatal(err)
	}
	from := domain.StatusPending
	for _, to := range path {
		c := usecase.StatusChange{ID: id, From: from, To: to}
		if to == domain.StatusUploading {
			if c.UploadID, err = e.store.CreateMultipart(ctx, rec.Key, "application/pdf"); err != nil {
				t.Fatal(err)
			}
		}
		if rec, err = e.repo.Transition(ctx, c); err != nil {
			t.Fatal(err)
		}
		from = to
	}
	return rec
}

func (e *reconcileEnv) putObject(t *testing.T, key string, data []byte) {
	t.Helper()
	if err := e.store.Put(context.Background(), key, bytes.NewReader(data), int64(len(data)), "application/pdf"); err != nil {
		t.Fatal(err)
	}
}

// assemble completes the multipart upload in the storage only, like a crash
// right after the storage assembled the object.
func (e *reconcileEnv) assemble(t *testing.T, rec domain.FileRecord, data []byte) {
	t.Helper()
	ctx := context.Background()
	if err := e.store.UploadPart(rec.Key, rec.UploadID, 1, data); err != nil {
		t.Fatal(err)
	}
	parts, err := e.store.ListParts(ctx, rec.Key, rec.UploadID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.CompleteMultipart(ctx, rec.Key, rec.UploadID, parts); err != nil {
		t.Fatal(err)
	}
}

func (e *reconcileEnv) run(t *testing.T) usecase.ReconcileReport {
	t.Helper()
	report, err := e.rec.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	return report
}

func (e *reconcileEnv) get(t *testing.T, id string) domain.FileRecord {
	t.Helper()
	return mustGet(t, e.repo, id)
}

func (e *reconcileEnv) objectExists(t *testing.T, key string) bool {
	t.Helper()
	_, err := e.store.Stat(context.Background(), key)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

func TestReconcile_LeavesFreshRowsAlone(t *testing.T) {
	e := newReconcileEnv(t)
	pending := e.row(t)
	e.putObject(t, pending.Key, pdfPart(100))
	e.clock.Advance(staleAfter - time.Second)

	if r := e.run(t); r.Claimed != 0 {
		t.Fatalf("report = %+v, want nothing claimed", r)
	}
	if s := e.get(t, pending.ID).Status; s != domain.StatusPending {
		t.Fatalf("status = %s, want pending (an upload may still be in flight)", s)
	}
}

func TestReconcile_PendingWithObjectBecomesReady(t *testing.T) {
	// Crash between storing the object and marking the row ready.
	e := newReconcileEnv(t)
	rec := e.row(t)
	e.putObject(t, rec.Key, pdfPart(2048))
	e.clock.Advance(staleAfter)

	r := e.run(t)
	got := e.get(t, rec.ID)
	if got.Status != domain.StatusReady || got.Size != 2048 || r.Ready != 1 {
		t.Fatalf("record = %+v, report = %+v; want ready with size 2048", got, r)
	}
}

func TestReconcile_PendingWithoutObjectFailsAndIsPurged(t *testing.T) {
	e := newReconcileEnv(t)
	rec := e.row(t)
	e.clock.Advance(staleAfter)

	r := e.run(t)
	got := e.get(t, rec.ID)
	if got.Status != domain.StatusFailed || got.PurgedAt.IsZero() || r.Failed != 1 || r.Purged != 1 {
		t.Fatalf("record = %+v, report = %+v; want failed and purged", got, r)
	}
}

func TestReconcile_UploadingAssembledButNotRecordedBecomesReady(t *testing.T) {
	e := newReconcileEnv(t)
	rec := e.row(t, domain.StatusUploading)
	e.assemble(t, rec, pdfPart(4096))
	e.clock.Advance(staleAfter)

	e.run(t)
	got := e.get(t, rec.ID)
	if got.Status != domain.StatusReady || got.Size != 4096 {
		t.Fatalf("record = %+v, want ready with the assembled size", got)
	}
}

func TestReconcile_UploadingAssembledWithWrongContentFails(t *testing.T) {
	e := newReconcileEnv(t)
	rec := e.row(t, domain.StatusUploading) // declared PDF
	e.assemble(t, rec, []byte("plain text, not a PDF"))
	e.clock.Advance(staleAfter)

	e.run(t)
	got := e.get(t, rec.ID)
	if got.Status != domain.StatusFailed || got.PurgedAt.IsZero() {
		t.Fatalf("record = %+v, want failed and purged", got)
	}
	if e.objectExists(t, rec.Key) {
		t.Fatal("mismatched object must be deleted")
	}
}

func TestReconcile_ActiveUploadIsLeftAloneUntilAbandoned(t *testing.T) {
	e := newReconcileEnv(t)
	rec := e.row(t, domain.StatusUploading)
	if err := e.store.UploadPart(rec.Key, rec.UploadID, 1, pdfPart(domain.MinPartSize)); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(staleAfter)

	if r := e.run(t); r.Skipped != 1 {
		t.Fatalf("report = %+v, want the open upload skipped", r)
	}
	if s := e.get(t, rec.ID).Status; s != domain.StatusUploading {
		t.Fatalf("status = %s, want uploading (parts may still be arriving)", s)
	}

	e.clock.Advance(abandonAfter)
	r := e.run(t)
	got := e.get(t, rec.ID)
	if got.Status != domain.StatusFailed || got.PurgedAt.IsZero() || r.Failed != 1 {
		t.Fatalf("record = %+v, report = %+v; want an abandoned upload failed and purged", got, r)
	}
	if _, err := e.store.ListParts(context.Background(), rec.Key, rec.UploadID); !errors.Is(err, domain.ErrUploadNotFound) {
		t.Fatalf("abandoned upload should be aborted, ListParts err = %v", err)
	}
}

func TestReconcile_UploadingWhoseUploadIsGoneFails(t *testing.T) {
	// e.g. the bucket lifecycle rule aborted it.
	e := newReconcileEnv(t)
	rec := e.row(t, domain.StatusUploading)
	if err := e.store.AbortMultipart(context.Background(), rec.Key, rec.UploadID); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(staleAfter)

	e.run(t)
	if got := e.get(t, rec.ID); got.Status != domain.StatusFailed || got.PurgedAt.IsZero() {
		t.Fatalf("record = %+v, want failed and purged", got)
	}
}

func TestReconcile_DeletedRowGetsItsObjectRemoved(t *testing.T) {
	e := newReconcileEnv(t)
	rec := e.row(t, domain.StatusReady, domain.StatusDeleted)
	e.putObject(t, rec.Key, pdfPart(100)) // the delete could not remove it
	e.clock.Advance(staleAfter)

	r := e.run(t)
	if e.objectExists(t, rec.Key) {
		t.Fatal("object of a deleted file should be removed")
	}
	if got := e.get(t, rec.ID); got.PurgedAt.IsZero() || got.Status != domain.StatusDeleted || r.Purged != 1 {
		t.Fatalf("record = %+v, report = %+v; want deleted and purged", got, r)
	}
}

func TestReconcile_FailedRowGetsItsLeftoversRemoved(t *testing.T) {
	// e.g. an abort whose storage call failed, or an object assembled while
	// the upload was being aborted.
	e := newReconcileEnv(t)
	rec := e.row(t, domain.StatusUploading, domain.StatusFailed)
	e.putObject(t, rec.Key, pdfPart(100))
	e.clock.Advance(staleAfter)

	e.run(t)
	if e.objectExists(t, rec.Key) {
		t.Fatal("object of a failed file should be removed")
	}
	if _, err := e.store.ListParts(context.Background(), rec.Key, rec.UploadID); !errors.Is(err, domain.ErrUploadNotFound) {
		t.Fatalf("upload of a failed file should be aborted, ListParts err = %v", err)
	}
	if got := e.get(t, rec.ID); got.PurgedAt.IsZero() {
		t.Fatalf("record = %+v, want purged", got)
	}
}

func TestReconcile_PurgedAndReadyRowsAreNeverTouched(t *testing.T) {
	e := newReconcileEnv(t)
	ready := e.row(t, domain.StatusReady)
	e.putObject(t, ready.Key, pdfPart(100))
	e.clock.Advance(staleAfter)
	e.run(t)

	if !e.objectExists(t, ready.Key) || e.get(t, ready.ID).Status != domain.StatusReady {
		t.Fatal("a ready file must be left alone")
	}
	if r := e.run(t); r.Claimed != 0 {
		t.Fatalf("second run claimed %+v, want nothing left to do", r)
	}
}

// flakyStorage fails Stat for one key, like a transient S3 error.
type flakyStorage struct {
	*memory.Storage
	failKey string
}

func (f flakyStorage) Stat(ctx context.Context, key string) (domain.File, error) {
	if key == f.failKey {
		return domain.File{}, errBoom
	}
	return f.Storage.Stat(ctx, key)
}

func TestReconcile_OneFailingRowDoesNotStopTheBatch(t *testing.T) {
	clock := &manualClock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	store := memory.New()
	first := fmt.Sprintf("%032x", 1)
	e := newReconcileEnvWith(t, clock, store, flakyStorage{Storage: store, failKey: first + ".pdf"})
	broken := e.row(t)
	ok := e.row(t)
	e.putObject(t, ok.Key, pdfPart(100))
	clock.Advance(staleAfter)

	r := e.run(t)
	if r.Errors != 1 || r.Ready != 1 {
		t.Fatalf("report = %+v, want 1 error and 1 ready", r)
	}
	if s := e.get(t, broken.ID).Status; s != domain.StatusPending {
		t.Fatalf("broken row status = %s, want pending (retried after the lease)", s)
	}
}

func TestReconcile_DrainsMoreThanOneBatch(t *testing.T) {
	clock := &manualClock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	store := memory.New()
	e := newReconcileEnvWith(t, clock, store, store)
	e.rec = usecase.NewReconciler(store, store, e.repo, usecase.ReconcileOptions{
		StaleAfter: staleAfter, AbandonAfter: abandonAfter, Lease: time.Minute, BatchSize: 2, Now: clock.Now,
	})
	for range 5 {
		e.row(t)
	}
	clock.Advance(staleAfter)

	r, err := e.rec.Drain(context.Background())
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if r.Claimed != 5 || r.Failed != 5 {
		t.Fatalf("report = %+v, want all 5 rows handled", r)
	}
}

func TestReconcile_RunStopsWithTheContext(t *testing.T) {
	e := newReconcileEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		e.rec.Run(ctx, time.Millisecond)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after the context was canceled")
	}
}
