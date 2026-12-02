package metadatatest

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// runClaim covers what the reconciler needs: claiming rows left behind
// (stale pending/uploading rows, failed/deleted rows whose storage was not
// cleaned yet) and recording that their storage was cleaned.
func runClaim(t *testing.T, newRepo Factory) {
	ctx := context.Background()
	const stale = time.Hour
	opts := usecase.ClaimOptions{StaleAfter: stale, Lease: 5 * time.Minute, Limit: 100}

	// in creates a record and moves it through the given statuses.
	in := func(t *testing.T, r usecase.FileRepository, path ...domain.Status) domain.FileRecord {
		t.Helper()
		rec, err := r.Create(ctx, newRecord())
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		from := domain.StatusPending
		for _, to := range path {
			c := usecase.StatusChange{ID: rec.ID, From: from, To: to}
			if to == domain.StatusUploading {
				c.UploadID = "upload-" + rec.ID
			}
			if rec, err = r.Transition(ctx, c); err != nil {
				t.Fatalf("Transition %s->%s: %v", from, to, err)
			}
			from = to
		}
		return rec
	}
	claim := func(t *testing.T, r usecase.FileRepository, o usecase.ClaimOptions) map[string]domain.FileRecord {
		t.Helper()
		recs, err := r.ClaimStale(ctx, o)
		if err != nil {
			t.Fatalf("ClaimStale: %v", err)
		}
		out := make(map[string]domain.FileRecord, len(recs))
		for _, rec := range recs {
			if _, dup := out[rec.ID]; dup {
				t.Fatalf("ClaimStale returned %s twice", rec.ID)
			}
			out[rec.ID] = rec
		}
		return out
	}

	t.Run("ClaimStale returns rows left behind and nothing else", func(t *testing.T) {
		clock := NewClock()
		r := newRepo(t, clock)

		pending := in(t, r)
		uploading := in(t, r, domain.StatusUploading)
		failed := in(t, r, domain.StatusFailed)
		deleted := in(t, r, domain.StatusReady, domain.StatusDeleted)
		ready := in(t, r, domain.StatusReady)
		purged := in(t, r, domain.StatusFailed)
		if err := r.MarkPurged(ctx, purged.ID); err != nil {
			t.Fatalf("MarkPurged: %v", err)
		}

		if got := claim(t, r, opts); len(got) != 0 {
			t.Fatalf("fresh rows were claimed: %v", got)
		}

		clock.Advance(stale)
		fresh := in(t, r) // created now: not stale yet
		got := claim(t, r, opts)

		for _, want := range []domain.FileRecord{pending, uploading, failed, deleted} {
			if _, ok := got[want.ID]; !ok {
				t.Errorf("%s row %s was not claimed", want.Status, want.ID)
			}
		}
		for _, skip := range []domain.FileRecord{ready, purged, fresh} {
			if _, ok := got[skip.ID]; ok {
				t.Errorf("row %s (%s) should not be claimed", skip.ID, skip.Status)
			}
		}
		if len(got) != 4 {
			t.Errorf("claimed %d rows, want 4", len(got))
		}
		if rec := got[uploading.ID]; rec.UploadID != uploading.UploadID || rec.Key != uploading.Key {
			t.Errorf("claimed row lacks what the reconciler needs: %+v", rec)
		}
	})

	t.Run("a claimed row is reserved until its lease expires", func(t *testing.T) {
		clock := NewClock()
		r := newRepo(t, clock)
		rec := in(t, r)
		clock.Advance(stale)

		if got := claim(t, r, opts); len(got) != 1 {
			t.Fatalf("first claim got %d rows, want 1", len(got))
		}
		clock.Advance(opts.Lease - time.Second)
		if got := claim(t, r, opts); len(got) != 0 {
			t.Fatalf("claimed again during the lease: %v", got)
		}
		clock.Advance(time.Second)
		if got := claim(t, r, opts); len(got) != 1 || got[rec.ID].ID == "" {
			t.Fatalf("not claimable once the lease expired: %v", got)
		}
	})

	t.Run("moving a claimed row releases it and resets its age", func(t *testing.T) {
		clock := NewClock()
		r := newRepo(t, clock)
		rec := in(t, r)
		clock.Advance(stale)
		claim(t, r, opts)

		if _, err := r.Transition(ctx, usecase.StatusChange{ID: rec.ID, From: domain.StatusPending, To: domain.StatusFailed}); err != nil {
			t.Fatalf("Transition: %v", err)
		}
		if got := claim(t, r, opts); len(got) != 0 {
			t.Fatalf("a row moved just now was claimed: %v", got)
		}
		clock.Advance(stale)
		if got := claim(t, r, opts); len(got) != 1 {
			t.Fatalf("the failed row should be claimable once stale, got %v", got)
		}
	})

	t.Run("ClaimStale takes the oldest rows first, up to Limit", func(t *testing.T) {
		clock := NewClock()
		r := newRepo(t, clock)
		var ids []string
		for range 5 {
			ids = append(ids, in(t, r).ID)
			clock.Advance(time.Minute)
		}
		clock.Advance(stale)

		recs, err := r.ClaimStale(ctx, usecase.ClaimOptions{StaleAfter: stale, Lease: time.Minute, Limit: 2})
		if err != nil {
			t.Fatalf("ClaimStale: %v", err)
		}
		if len(recs) != 2 || recs[0].ID != ids[0] || recs[1].ID != ids[1] {
			t.Fatalf("claimed %v, want the 2 oldest (%s, %s)", recs, ids[0], ids[1])
		}
	})

	t.Run("concurrent claimers never get the same row", func(t *testing.T) {
		clock := NewClock()
		r := newRepo(t, clock)
		const rows = 30
		for range rows {
			in(t, r)
		}
		clock.Advance(stale)

		var mu sync.Mutex
		seen := map[string]int{}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 6 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for { // claim batches until nothing is left
					recs, err := r.ClaimStale(ctx, usecase.ClaimOptions{StaleAfter: stale, Lease: time.Hour, Limit: 4})
					if err != nil {
						t.Errorf("ClaimStale: %v", err)
						return
					}
					if len(recs) == 0 {
						return
					}
					mu.Lock()
					for _, rec := range recs {
						seen[rec.ID]++
					}
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()

		if len(seen) != rows {
			t.Errorf("claimed %d distinct rows, want %d", len(seen), rows)
		}
		for id, n := range seen {
			if n != 1 {
				t.Errorf("row %s claimed %d times", id, n)
			}
		}
	})

	t.Run("MarkPurged records the cleanup of failed and deleted rows", func(t *testing.T) {
		clock := NewClock()
		r := newRepo(t, clock)
		deleted := in(t, r, domain.StatusReady, domain.StatusDeleted)
		clock.Advance(time.Minute)

		if err := r.MarkPurged(ctx, deleted.ID); err != nil {
			t.Fatalf("MarkPurged: %v", err)
		}
		purgedAt := clock.Now()
		clock.Advance(time.Minute)
		if err := r.MarkPurged(ctx, deleted.ID); err != nil { // idempotent, keeps the first time
			t.Fatalf("MarkPurged again: %v", err)
		}
		got, err := r.Get(ctx, deleted.ID)
		if err != nil {
			t.Fatal(err)
		}
		want := deleted
		want.PurgedAt = purgedAt
		assertRecord(t, "purged record", got, want)
	})

	t.Run("MarkPurged refuses rows that are not failed or deleted", func(t *testing.T) {
		r := newRepo(t, NewClock())
		for _, rec := range []domain.FileRecord{in(t, r), in(t, r, domain.StatusUploading), in(t, r, domain.StatusReady)} {
			if err := r.MarkPurged(ctx, rec.ID); !errors.Is(err, domain.ErrStatusConflict) {
				t.Errorf("%s: err = %v, want ErrStatusConflict", rec.Status, err)
			}
		}
		if err := r.MarkPurged(ctx, newRecord().ID); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("unknown ID: err = %v, want ErrNotFound", err)
		}
	})
}
