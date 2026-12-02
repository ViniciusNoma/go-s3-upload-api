// Package usecase holds the application use cases.
//
// Ports (interfaces) live here, in the package that consumes them: use cases
// declare what they need and adapters (S3, in-memory...) conform to it.
package usecase

import (
	"context"
	"io"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

// FileStorage is the outbound port for object storage.
// Implementations must return domain.ErrNotFound when the key does not exist
// (in Get and Stat). Delete is idempotent.
type FileStorage interface {
	Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error
	Get(ctx context.Context, key string) (io.ReadCloser, domain.File, error)
	Stat(ctx context.Context, key string) (domain.File, error)
	List(ctx context.Context, opts ListOptions) (ListPage, error)
	Delete(ctx context.Context, key string) error
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// IDGenerator generates unique file identifiers.
type IDGenerator interface {
	NewID() string
}

// MultipartStorage is the outbound port for S3-style multipart uploads, where
// clients send parts straight to the storage through presigned URLs.
// Implementations must return domain.ErrUploadNotFound for an unknown
// key/uploadID pair and domain.ErrPartTooSmall when completing with a part
// other than the last below domain.MinPartSize. ListParts returns every part
// (pagination is the adapter's job), sorted by part number.
type MultipartStorage interface {
	CreateMultipart(ctx context.Context, key, contentType string) (uploadID string, err error)
	PresignUploadPart(ctx context.Context, key, uploadID string, partNumber int32, ttl time.Duration) (string, error)
	ListParts(ctx context.Context, key, uploadID string) ([]domain.Part, error)
	CompleteMultipart(ctx context.Context, key, uploadID string, parts []domain.Part) error
	AbortMultipart(ctx context.Context, key, uploadID string) error
}

// ListOptions selects one page of objects, in lexicographic key order.
type ListOptions struct {
	Prefix string // only keys starting with this prefix
	After  string // only keys strictly after this one ("" = from the start)
	Limit  int    // page size, 1..domain.MaxPageSize
}

// ListPage is one page of a listing. More reports whether keys exist after
// the last one returned, so callers know whether to ask for another page.
type ListPage struct {
	Files []domain.File // never nil
	More  bool
}

// FileRepository is the outbound port for file metadata (one record per
// file, see domain.FileRecord). Timestamps come from the repository clock.
//
//   - Create stores a new record in domain.StatusPending, whatever Status the
//     input carries, and returns it with CreatedAt and UpdatedAt set. It
//     returns domain.ErrFileExists when the ID or the key is taken.
//   - Get returns domain.ErrNotFound for an unknown ID. Deleted records are
//     returned too: whether they are visible is an application rule.
//   - Transition is a compare-and-set: it changes the status only if the
//     record is still in From, so two concurrent requests cannot both move
//     it. It returns domain.ErrInvalidTransition (checked before any I/O),
//     domain.ErrNotFound or domain.ErrStatusConflict.
//   - List returns records in one status, newest first (ties broken by ID,
//     descending), using keyset pagination.
type FileRepository interface {
	Create(ctx context.Context, rec domain.FileRecord) (domain.FileRecord, error)
	Get(ctx context.Context, id string) (domain.FileRecord, error)
	Transition(ctx context.Context, change StatusChange) (domain.FileRecord, error)
	List(ctx context.Context, opts RecordListOptions) (RecordPage, error)
}

// StatusChange moves a record from one status to another. UploadID and Size
// are written only when set (non-empty, positive); DeletedAt is set on the
// move to domain.StatusDeleted.
type StatusChange struct {
	ID       string
	From, To domain.Status
	UploadID string
	Size     int64
}

// RecordCursor points at the last record of a page: the next page starts
// right after it in (CreatedAt, ID) descending order.
type RecordCursor struct {
	CreatedAt time.Time
	ID        string
}

// RecordListOptions selects one page of records. After nil means the first page.
type RecordListOptions struct {
	Status domain.Status
	After  *RecordCursor
	Limit  int // 1..domain.MaxPageSize
}

// RecordPage is one page of records. More reports whether records exist
// after the last one returned.
type RecordPage struct {
	Records []domain.FileRecord // never nil
	More    bool
}
