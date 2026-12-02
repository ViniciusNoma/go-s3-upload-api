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
