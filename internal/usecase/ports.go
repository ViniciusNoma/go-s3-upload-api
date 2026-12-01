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
	List(ctx context.Context, prefix string) ([]domain.File, error)
	Delete(ctx context.Context, key string) error
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// IDGenerator generates unique file identifiers.
type IDGenerator interface {
	NewID() string
}
