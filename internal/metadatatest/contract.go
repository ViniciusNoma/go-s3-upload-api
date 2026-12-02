// Package metadatatest holds the contract suite every usecase.FileRepository
// must pass. The in-memory and the Postgres repositories run exactly the same
// tests, so the fake used in unit tests behaves like the real database.
package metadatatest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// Clock is a manual clock handed to the repository under test, so timestamps
// and their order are deterministic.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

func NewClock() *Clock {
	return &Clock{now: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
}

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// Factory returns an empty, isolated repository that reads time from clock.
type Factory func(t *testing.T, clock *Clock) usecase.FileRepository

var idSeq atomic.Int64

// newRecord builds a record with a fresh 32-hex-character ID, like idgen.
func newRecord() domain.FileRecord {
	id := fmt.Sprintf("%032x", idSeq.Add(1))
	return domain.FileRecord{
		ID:           id,
		Key:          id + ".png",
		OriginalName: "Holiday photo.png",
		ContentType:  "image/png",
		Size:         1024,
	}
}

func Run(t *testing.T, newRepo Factory) {
	ctx := context.Background()

	create := func(t *testing.T, r usecase.FileRepository, rec domain.FileRecord) domain.FileRecord {
		t.Helper()
		got, err := r.Create(ctx, rec)
		if err != nil {
			t.Fatalf("Create(%s): %v", rec.ID, err)
		}
		return got
	}
	transition := func(t *testing.T, r usecase.FileRepository, c usecase.StatusChange) domain.FileRecord {
		t.Helper()
		got, err := r.Transition(ctx, c)
		if err != nil {
			t.Fatalf("Transition(%s %s->%s): %v", c.ID, c.From, c.To, err)
		}
		return got
	}
	get := func(t *testing.T, r usecase.FileRepository, id string) domain.FileRecord {
		t.Helper()
		got, err := r.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		return got
	}

	t.Run("Create stores a pending record and Get returns it", func(t *testing.T) {
		clock := NewClock()
		r := newRepo(t, clock)
		in := newRecord()
		in.Status = domain.StatusReady // ignored: every record starts pending

		created := create(t, r, in)
		want := in
		want.Status = domain.StatusPending
		want.CreatedAt = clock.Now()
		want.UpdatedAt = clock.Now()
		assertRecord(t, "Create", created, want)
		assertRecord(t, "Get", get(t, r, in.ID), want)
	})

	t.Run("Create keeps an unknown size and an empty name", func(t *testing.T) {
		r := newRepo(t, NewClock())
		in := newRecord()
		in.Size, in.OriginalName = 0, ""

		got := create(t, r, in)
		if got.Size != 0 || got.OriginalName != "" {
			t.Fatalf("got size %d, name %q; want 0 and empty", got.Size, got.OriginalName)
		}
	})

	t.Run("Create rejects a taken ID or key", func(t *testing.T) {
		r := newRepo(t, NewClock())
		first := create(t, r, newRecord())

		sameID := newRecord()
		sameID.ID = first.ID
		if _, err := r.Create(ctx, sameID); !errors.Is(err, domain.ErrFileExists) {
			t.Errorf("same ID: err = %v, want ErrFileExists", err)
		}
		sameKey := newRecord()
		sameKey.Key = first.Key
		if _, err := r.Create(ctx, sameKey); !errors.Is(err, domain.ErrFileExists) {
			t.Errorf("same key: err = %v, want ErrFileExists", err)
		}
	})

	t.Run("Get returns ErrNotFound for an unknown ID", func(t *testing.T) {
		r := newRepo(t, NewClock())
		if _, err := r.Get(ctx, newRecord().ID); !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})

	t.Run("multipart lifecycle: pending, uploading, ready, deleted", func(t *testing.T) {
		clock := NewClock()
		r := newRepo(t, clock)
		in := newRecord()
		in.Size = 0 // unknown until the parts are assembled
		created := create(t, r, in)

		clock.Advance(time.Second)
		uploading := transition(t, r, usecase.StatusChange{
			ID: in.ID, From: domain.StatusPending, To: domain.StatusUploading, UploadID: "upload-1",
		})
		want := created
		want.Status, want.UploadID, want.UpdatedAt = domain.StatusUploading, "upload-1", clock.Now()
		assertRecord(t, "to uploading", uploading, want)

		clock.Advance(time.Second)
		ready := transition(t, r, usecase.StatusChange{
			ID: in.ID, From: domain.StatusUploading, To: domain.StatusReady, Size: 42 << 20,
		})
		want.Status, want.Size, want.UpdatedAt = domain.StatusReady, 42<<20, clock.Now()
		assertRecord(t, "to ready (keeps the upload ID)", ready, want)

		clock.Advance(time.Second)
		deleted := transition(t, r, usecase.StatusChange{
			ID: in.ID, From: domain.StatusReady, To: domain.StatusDeleted,
		})
		want.Status, want.UpdatedAt, want.DeletedAt = domain.StatusDeleted, clock.Now(), clock.Now()
		assertRecord(t, "to deleted", deleted, want)
		assertRecord(t, "Get after delete", get(t, r, in.ID), want)
	})

	t.Run("Transition from a status the record is not in is a conflict", func(t *testing.T) {
		r := newRepo(t, NewClock())
		rec := create(t, r, newRecord())

		_, err := r.Transition(ctx, usecase.StatusChange{
			ID: rec.ID, From: domain.StatusUploading, To: domain.StatusReady, Size: 1,
		})
		if !errors.Is(err, domain.ErrStatusConflict) {
			t.Fatalf("err = %v, want ErrStatusConflict", err)
		}
		assertRecord(t, "record after the conflict", get(t, r, rec.ID), rec)
	})

	t.Run("Transition rejects a move the lifecycle does not allow", func(t *testing.T) {
		r := newRepo(t, NewClock())
		rec := create(t, r, newRecord())

		_, err := r.Transition(ctx, usecase.StatusChange{
			ID: rec.ID, From: domain.StatusPending, To: domain.StatusDeleted,
		})
		if !errors.Is(err, domain.ErrInvalidTransition) {
			t.Fatalf("err = %v, want ErrInvalidTransition", err)
		}
		assertRecord(t, "record after the rejected move", get(t, r, rec.ID), rec)
	})

	t.Run("Transition returns ErrNotFound for an unknown ID", func(t *testing.T) {
		r := newRepo(t, NewClock())
		_, err := r.Transition(ctx, usecase.StatusChange{
			ID: newRecord().ID, From: domain.StatusPending, To: domain.StatusReady,
		})
		if !errors.Is(err, domain.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
	})

	t.Run("concurrent transitions from the same status: exactly one wins", func(t *testing.T) {
		r := newRepo(t, NewClock())
		rec := create(t, r, newRecord())

		const n = 20
		var won, conflicts atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := r.Transition(ctx, usecase.StatusChange{
					ID: rec.ID, From: domain.StatusPending, To: domain.StatusUploading,
					UploadID: fmt.Sprintf("upload-%d", i),
				})
				switch {
				case err == nil:
					won.Add(1)
				case errors.Is(err, domain.ErrStatusConflict):
					conflicts.Add(1)
				default:
					t.Errorf("Transition: %v", err)
				}
			}()
		}
		close(start)
		wg.Wait()
		if won.Load() != 1 || conflicts.Load() != n-1 {
			t.Fatalf("%d won, %d conflicts; want 1 and %d", won.Load(), conflicts.Load(), n-1)
		}
	})

	t.Run("List returns one status, newest first, across pages", func(t *testing.T) {
		clock := NewClock()
		r := newRepo(t, clock)

		var ready []domain.FileRecord // in creation order
		for i := range 5 {
			clock.Advance(time.Second)
			rec := create(t, r, newRecord())
			rec = transition(t, r, usecase.StatusChange{ID: rec.ID, From: domain.StatusPending, To: domain.StatusReady})
			ready = append(ready, rec)
			if i%2 == 0 { // records in other statuses must not show up
				create(t, r, newRecord())
			}
		}

		var got []domain.FileRecord
		var after *domain.Cursor
		for page := 1; ; page++ {
			p, err := r.List(ctx, usecase.RecordListOptions{Status: domain.StatusReady, After: after, Limit: 2})
			if err != nil {
				t.Fatalf("List page %d: %v", page, err)
			}
			got = append(got, p.Records...)
			if !p.More {
				break
			}
			if page > 5 {
				t.Fatal("too many pages")
			}
			last := p.Records[len(p.Records)-1]
			after = &domain.Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
		}

		if len(got) != len(ready) {
			t.Fatalf("listed %d records, want %d", len(got), len(ready))
		}
		for i, rec := range got {
			assertRecord(t, fmt.Sprintf("record %d", i), rec, ready[len(ready)-1-i])
		}
	})

	t.Run("List breaks CreatedAt ties by ID, without skipping or repeating", func(t *testing.T) {
		r := newRepo(t, NewClock()) // the clock never moves: every record ties
		ids := make([]string, 4)
		for i := range ids {
			rec := create(t, r, newRecord())
			ids[i] = rec.ID
		}

		var got []string
		var after *domain.Cursor
		for {
			p, err := r.List(ctx, usecase.RecordListOptions{Status: domain.StatusPending, After: after, Limit: 3})
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			for _, rec := range p.Records {
				got = append(got, rec.ID)
			}
			if !p.More {
				break
			}
			last := p.Records[len(p.Records)-1]
			after = &domain.Cursor{CreatedAt: last.CreatedAt, ID: last.ID}
		}

		want := []string{ids[3], ids[2], ids[1], ids[0]} // IDs grow, so descending
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("IDs = %v, want %v", got, want)
		}
	})

	t.Run("List on an empty status returns an empty, non-nil page", func(t *testing.T) {
		r := newRepo(t, NewClock())
		create(t, r, newRecord())

		p, err := r.List(ctx, usecase.RecordListOptions{Status: domain.StatusReady, Limit: 10})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if p.Records == nil || len(p.Records) != 0 || p.More {
			t.Fatalf("page = %+v, want empty, non-nil, More false", p)
		}
	})

	t.Run("List with exactly Limit records reports no more pages", func(t *testing.T) {
		r := newRepo(t, NewClock())
		create(t, r, newRecord())
		create(t, r, newRecord())

		p, err := r.List(ctx, usecase.RecordListOptions{Status: domain.StatusPending, Limit: 2})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(p.Records) != 2 || p.More {
			t.Fatalf("got %d records, More %v; want 2 and false", len(p.Records), p.More)
		}
	})

	runClaim(t, newRepo)
}

// assertRecord compares records field by field. Times are compared with
// Equal, so the location (UTC vs local) does not matter, only the instant.
func assertRecord(t *testing.T, what string, got, want domain.FileRecord) {
	t.Helper()
	same := got.ID == want.ID && got.Key == want.Key &&
		got.OriginalName == want.OriginalName && got.ContentType == want.ContentType &&
		got.Size == want.Size && got.Status == want.Status && got.UploadID == want.UploadID &&
		got.CreatedAt.Equal(want.CreatedAt) && got.UpdatedAt.Equal(want.UpdatedAt) &&
		got.DeletedAt.Equal(want.DeletedAt) && got.PurgedAt.Equal(want.PurgedAt)
	if !same {
		t.Fatalf("%s:\n got  %+v\n want %+v", what, got, want)
	}
}
