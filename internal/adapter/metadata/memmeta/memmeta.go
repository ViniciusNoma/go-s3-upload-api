// Package memmeta implements usecase.FileRepository in memory. It is the fake
// used in unit tests and in runs without Docker; data is lost on restart.
package memmeta

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

type Repository struct {
	now func() time.Time

	mu      sync.Mutex
	byID    map[string]domain.FileRecord
	byKey   map[string]string    // key -> ID, to reject a taken key like a UNIQUE index
	claimed map[string]time.Time // ID -> end of its reconciler lease
}

var _ usecase.FileRepository = (*Repository)(nil)

func New(now func() time.Time) *Repository {
	return &Repository{
		now: now, byID: map[string]domain.FileRecord{}, byKey: map[string]string{}, claimed: map[string]time.Time{},
	}
}

// timestamp matches Postgres: microsecond precision, UTC.
func (r *Repository) timestamp() time.Time {
	return r.now().UTC().Truncate(time.Microsecond)
}

func (r *Repository) Create(_ context.Context, rec domain.FileRecord) (domain.FileRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.byID[rec.ID]; ok {
		return domain.FileRecord{}, domain.ErrFileExists
	}
	if _, ok := r.byKey[rec.Key]; ok {
		return domain.FileRecord{}, domain.ErrFileExists
	}
	now := r.timestamp()
	rec.Status = domain.StatusPending
	rec.CreatedAt, rec.UpdatedAt, rec.DeletedAt = now, now, time.Time{}
	r.byID[rec.ID] = rec
	r.byKey[rec.Key] = rec.ID
	return rec, nil
}

func (r *Repository) Get(_ context.Context, id string) (domain.FileRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.byID[id]
	if !ok {
		return domain.FileRecord{}, domain.ErrNotFound
	}
	return rec, nil
}

func (r *Repository) Transition(_ context.Context, c usecase.StatusChange) (domain.FileRecord, error) {
	if err := domain.ValidateTransition(c.From, c.To); err != nil {
		return domain.FileRecord{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.byID[c.ID]
	if !ok {
		return domain.FileRecord{}, domain.ErrNotFound
	}
	if rec.Status != c.From {
		return domain.FileRecord{}, domain.ErrStatusConflict
	}
	now := r.timestamp()
	rec.Status, rec.UpdatedAt = c.To, now
	if c.UploadID != "" {
		rec.UploadID = c.UploadID
	}
	if c.Size > 0 {
		rec.Size = c.Size
	}
	if c.To == domain.StatusDeleted {
		rec.DeletedAt = now
	}
	r.byID[c.ID] = rec
	delete(r.claimed, c.ID)
	return rec, nil
}

func (r *Repository) List(_ context.Context, opts usecase.RecordListOptions) (usecase.RecordPage, error) {
	r.mu.Lock()
	matches := make([]domain.FileRecord, 0, len(r.byID))
	for _, rec := range r.byID {
		if rec.Status == opts.Status && (opts.After == nil || afterCursor(rec, *opts.After)) {
			matches = append(matches, rec)
		}
	}
	r.mu.Unlock()

	slices.SortFunc(matches, func(a, b domain.FileRecord) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	page := usecase.RecordPage{Records: matches}
	if len(matches) > opts.Limit {
		page.Records, page.More = matches[:opts.Limit], true
	}
	return page, nil
}

// afterCursor reports whether rec comes after the cursor in newest-first order,
// i.e. (CreatedAt, ID) < (cursor.CreatedAt, cursor.ID).
func afterCursor(rec domain.FileRecord, c domain.Cursor) bool {
	if !rec.CreatedAt.Equal(c.CreatedAt) {
		return rec.CreatedAt.Before(c.CreatedAt)
	}
	return rec.ID < c.ID
}

func (r *Repository) ClaimStale(_ context.Context, opts usecase.ClaimOptions) ([]domain.FileRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.timestamp()
	staleBefore := now.Add(-opts.StaleAfter)
	var out []domain.FileRecord
	for id, rec := range r.byID {
		if !needsReconcile(rec) || rec.UpdatedAt.After(staleBefore) {
			continue
		}
		if until, ok := r.claimed[id]; ok && until.After(now) {
			continue
		}
		out = append(out, rec)
	}
	slices.SortFunc(out, func(a, b domain.FileRecord) int {
		return cmp.Or(a.UpdatedAt.Compare(b.UpdatedAt), cmp.Compare(a.ID, b.ID))
	})
	if len(out) > opts.Limit {
		out = out[:opts.Limit]
	}
	for _, rec := range out {
		r.claimed[rec.ID] = now.Add(opts.Lease)
	}
	return out, nil
}

// needsReconcile mirrors the files_reconcile_idx predicate in Postgres.
func needsReconcile(rec domain.FileRecord) bool {
	switch rec.Status {
	case domain.StatusPending, domain.StatusUploading:
		return true
	case domain.StatusFailed, domain.StatusDeleted:
		return rec.PurgedAt.IsZero()
	}
	return false
}

func (r *Repository) MarkPurged(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	rec, ok := r.byID[id]
	if !ok {
		return domain.ErrNotFound
	}
	if rec.Status != domain.StatusFailed && rec.Status != domain.StatusDeleted {
		return domain.ErrStatusConflict
	}
	if rec.PurgedAt.IsZero() {
		rec.PurgedAt = r.timestamp()
		r.byID[id] = rec
	}
	delete(r.claimed, id)
	return nil
}
