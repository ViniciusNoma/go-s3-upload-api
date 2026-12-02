// Package pgmeta implements usecase.FileRepository on Postgres (pgx, no ORM).
// Call Migrate before using the repository.
package pgmeta

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// uniqueViolation is the Postgres error code for a UNIQUE or PRIMARY KEY clash.
const uniqueViolation = "23505"

const columns = `id, object_key, original_name, content_type, size, status,
	COALESCE(upload_id, ''), created_at, updated_at, deleted_at, purged_at`

type Repository struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

var _ usecase.FileRepository = (*Repository)(nil)

// New returns a repository that stamps records with now. Timestamps come from
// the application, not from the database, so the in-memory fake and tests can
// control them; Postgres keeps microsecond precision.
func New(pool *pgxpool.Pool, now func() time.Time) *Repository {
	return &Repository{pool: pool, now: now}
}

func (r *Repository) timestamp() time.Time {
	return r.now().UTC().Truncate(time.Microsecond)
}

func (r *Repository) Create(ctx context.Context, rec domain.FileRecord) (domain.FileRecord, error) {
	row := r.pool.QueryRow(ctx, `
		INSERT INTO files (id, object_key, original_name, content_type, size, status,
		                   upload_id, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), $8, $8)
		RETURNING `+columns,
		rec.ID, rec.Key, rec.OriginalName, rec.ContentType, rec.Size,
		domain.StatusPending, rec.UploadID, r.timestamp())

	created, err := scanRecord(row)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == uniqueViolation {
		return domain.FileRecord{}, domain.ErrFileExists
	}
	if err != nil {
		return domain.FileRecord{}, fmt.Errorf("insert file %s: %w", rec.ID, err)
	}
	return created, nil
}

func (r *Repository) Get(ctx context.Context, id string) (domain.FileRecord, error) {
	rec, err := scanRecord(r.pool.QueryRow(ctx, `SELECT `+columns+` FROM files WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.FileRecord{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.FileRecord{}, fmt.Errorf("get file %s: %w", id, err)
	}
	return rec, nil
}

// Transition is a compare-and-set in one statement: the WHERE on the current
// status makes concurrent moves from the same status update at most one row,
// without holding a lock across requests.
func (r *Repository) Transition(ctx context.Context, c usecase.StatusChange) (domain.FileRecord, error) {
	if err := domain.ValidateTransition(c.From, c.To); err != nil {
		return domain.FileRecord{}, err
	}
	row := r.pool.QueryRow(ctx, `
		UPDATE files SET
			status     = $3,
			upload_id  = COALESCE(NULLIF($4, ''), upload_id),
			size       = CASE WHEN $5::bigint > 0 THEN $5 ELSE size END,
			updated_at = $6,
			deleted_at = CASE WHEN $3 = $7 THEN $6 ELSE deleted_at END,
			claimed_until = NULL
		WHERE id = $1 AND status = $2
		RETURNING `+columns,
		c.ID, c.From, c.To, c.UploadID, c.Size, r.timestamp(), domain.StatusDeleted)

	rec, err := scanRecord(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.FileRecord{}, r.whyNotUpdated(ctx, c.ID)
	}
	if err != nil {
		return domain.FileRecord{}, fmt.Errorf("move file %s %s->%s: %w", c.ID, c.From, c.To, err)
	}
	return rec, nil
}

// whyNotUpdated tells a missing record from one in another status.
func (r *Repository) whyNotUpdated(ctx context.Context, id string) error {
	var exists bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM files WHERE id = $1)`, id).Scan(&exists); err != nil {
		return fmt.Errorf("check file %s: %w", id, err)
	}
	if !exists {
		return domain.ErrNotFound
	}
	return domain.ErrStatusConflict
}

// List reads one extra row to know whether another page exists. The row
// comparison (created_at, id) < (cursor) walks files_status_created_at_id_idx,
// so every page costs the same however deep the client goes.
func (r *Repository) List(ctx context.Context, opts usecase.RecordListOptions) (usecase.RecordPage, error) {
	query := `SELECT ` + columns + ` FROM files WHERE status = $1`
	args := []any{opts.Status}
	if opts.After != nil {
		query += ` AND (created_at, id) < ($2, $3)`
		args = append(args, opts.After.CreatedAt, opts.After.ID)
	}
	query += fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT $%d`, len(args)+1)
	args = append(args, opts.Limit+1)

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return usecase.RecordPage{}, fmt.Errorf("list files: %w", err)
	}
	records, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.FileRecord, error) {
		return scanRecord(row)
	})
	if err != nil {
		return usecase.RecordPage{}, fmt.Errorf("list files: %w", err)
	}

	page := usecase.RecordPage{Records: records}
	if page.Records == nil {
		page.Records = []domain.FileRecord{}
	}
	if len(page.Records) > opts.Limit {
		page.Records, page.More = page.Records[:opts.Limit], true
	}
	return page, nil
}

// ClaimStale picks the rows with FOR UPDATE SKIP LOCKED and stamps a lease
// on them in the same statement. SKIP LOCKED makes concurrent claimers take
// disjoint rows instead of waiting on each other; the lease (claimed_until)
// keeps them reserved after the transaction ends, while the reconciler talks
// to the storage without holding any database lock.
func (r *Repository) ClaimStale(ctx context.Context, opts usecase.ClaimOptions) ([]domain.FileRecord, error) {
	now := r.timestamp()
	rows, err := r.pool.Query(ctx, `
		WITH picked AS (
			SELECT id AS picked_id FROM files
			WHERE (status IN ('pending', 'uploading')
			       OR (status IN ('failed', 'deleted') AND purged_at IS NULL))
			  AND updated_at <= $1
			  AND (claimed_until IS NULL OR claimed_until <= $2)
			ORDER BY updated_at, id
			LIMIT $3
			FOR UPDATE SKIP LOCKED
		)
		UPDATE files SET claimed_until = $4
		FROM picked WHERE files.id = picked.picked_id
		RETURNING `+columns,
		now.Add(-opts.StaleAfter), now, opts.Limit, now.Add(opts.Lease))
	if err != nil {
		return nil, fmt.Errorf("claim stale files: %w", err)
	}
	recs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.FileRecord, error) {
		return scanRecord(row)
	})
	if err != nil {
		return nil, fmt.Errorf("claim stale files: %w", err)
	}
	// RETURNING has no guaranteed order.
	slices.SortFunc(recs, func(a, b domain.FileRecord) int {
		return cmp.Or(a.UpdatedAt.Compare(b.UpdatedAt), cmp.Compare(a.ID, b.ID))
	})
	return recs, nil
}

func (r *Repository) MarkPurged(ctx context.Context, id string) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE files SET purged_at = COALESCE(purged_at, $2), claimed_until = NULL
		WHERE id = $1 AND status IN ('failed', 'deleted')`, id, r.timestamp())
	if err != nil {
		return fmt.Errorf("mark file %s purged: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return r.whyNotUpdated(ctx, id)
	}
	return nil
}

func scanRecord(row pgx.Row) (domain.FileRecord, error) {
	var rec domain.FileRecord
	var deletedAt, purgedAt *time.Time
	err := row.Scan(&rec.ID, &rec.Key, &rec.OriginalName, &rec.ContentType, &rec.Size,
		&rec.Status, &rec.UploadID, &rec.CreatedAt, &rec.UpdatedAt, &deletedAt, &purgedAt)
	if err != nil {
		return domain.FileRecord{}, err
	}
	rec.CreatedAt, rec.UpdatedAt = rec.CreatedAt.UTC(), rec.UpdatedAt.UTC()
	if deletedAt != nil {
		rec.DeletedAt = deletedAt.UTC()
	}
	if purgedAt != nil {
		rec.PurgedAt = purgedAt.UTC()
	}
	return rec, nil
}
