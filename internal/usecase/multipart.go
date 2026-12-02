package usecase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

// MultipartOptions configures multipart uploads. Policy.MaxBytes is the limit
// for the assembled file, usually much higher than the simple upload limit.
type MultipartOptions struct {
	Policy     domain.UploadPolicy
	PresignTTL time.Duration
}

// Multipart groups the multipart upload use cases. Clients send the bytes
// straight to the storage through presigned URLs; the API only coordinates
// and validates the result, so large files never go through it.
type Multipart struct {
	files FileStorage
	parts MultipartStorage
	ids   IDGenerator
	opts  MultipartOptions
}

func NewMultipart(files FileStorage, parts MultipartStorage, ids IDGenerator, opts MultipartOptions) *Multipart {
	return &Multipart{files: files, parts: parts, ids: ids, opts: opts}
}

// StartInput opens a multipart upload. Size is optional (0 = unknown); when
// given, oversized files are rejected up front and a part plan is returned.
type StartInput struct {
	ContentType string
	Size        int64
}

type StartedUpload struct {
	Key           string
	UploadID      string
	MinPartSize   int64
	MaxPartNumber int
	MaxSize       int64
	PartSize      int64 // recommended part size
	PartCount     int   // parts at PartSize; 0 when the size is unknown
}

type PartURL struct {
	PartNumber int32
	URL        string
}

type PartURLs struct {
	Parts     []PartURL
	ExpiresIn time.Duration
}

// Start opens a multipart upload. The content type must be declared now
// because S3 fixes it when the upload is created; Complete later checks
// that the bytes actually match it.
func (m *Multipart) Start(ctx context.Context, in StartInput) (StartedUpload, error) {
	if !m.opts.Policy.AllowsContentType(in.ContentType) {
		return StartedUpload{}, domain.ErrContentTypeNotAllowed
	}
	// Checked before opening anything: no multipart upload is left behind.
	plan, err := domain.PlanParts(in.Size, m.opts.Policy.MaxBytes)
	if err != nil {
		return StartedUpload{}, err
	}
	contentType := domain.NormalizeContentType(in.ContentType)
	key := domain.NewKey(m.ids.NewID(), contentType)

	uploadID, err := m.parts.CreateMultipart(ctx, key, contentType)
	if err != nil {
		return StartedUpload{}, fmt.Errorf("start multipart upload: %w", err)
	}
	return StartedUpload{
		Key:           key,
		UploadID:      uploadID,
		MinPartSize:   domain.MinPartSize,
		MaxPartNumber: domain.MaxPartNumber,
		MaxSize:       m.opts.Policy.MaxBytes,
		PartSize:      plan.PartSize,
		PartCount:     plan.PartCount,
	}, nil
}

// PartURLs presigns one upload URL per requested part number.
func (m *Multipart) PartURLs(ctx context.Context, key, uploadID string, numbers []int32) (PartURLs, error) {
	if err := validateUploadRef(key, uploadID); err != nil {
		return PartURLs{}, err
	}
	if err := domain.ValidatePartNumbers(numbers); err != nil {
		return PartURLs{}, err
	}
	// Presigning is a local signature and does not check the upload exists;
	// listing parts does, so clients get a 404 now instead of failed PUTs later.
	if _, err := m.parts.ListParts(ctx, key, uploadID); err != nil {
		return PartURLs{}, err
	}

	urls := make([]PartURL, len(numbers))
	for i, n := range numbers {
		url, err := m.parts.PresignUploadPart(ctx, key, uploadID, n, m.opts.PresignTTL)
		if err != nil {
			return PartURLs{}, fmt.Errorf("presign part %d: %w", n, err)
		}
		urls[i] = PartURL{PartNumber: n, URL: url}
	}
	return PartURLs{Parts: urls, ExpiresIn: m.opts.PresignTTL}, nil
}

// ListParts returns the parts already received, so clients can resume.
func (m *Multipart) ListParts(ctx context.Context, key, uploadID string) ([]domain.Part, error) {
	if err := validateUploadRef(key, uploadID); err != nil {
		return nil, err
	}
	return m.parts.ListParts(ctx, key, uploadID)
}

// Complete assembles the file after checking that:
//   - the parts are exactly 1..totalParts (a count alone misses gaps);
//   - every part but the last meets the minimum size;
//   - the total size is within the limit (otherwise the upload is aborted);
//   - the assembled bytes match the declared content type (otherwise the
//     object is deleted).
//
// It is idempotent: retrying after a lost response returns the stored file.
func (m *Multipart) Complete(ctx context.Context, key, uploadID string, totalParts int) (domain.File, error) {
	if err := validateUploadRef(key, uploadID); err != nil {
		return domain.File{}, err
	}
	if totalParts < 1 || totalParts > domain.MaxPartNumber {
		return domain.File{}, fmt.Errorf("%w: total parts must be between 1 and %d", domain.ErrInvalidPartNumber, domain.MaxPartNumber)
	}

	parts, err := m.parts.ListParts(ctx, key, uploadID)
	if errors.Is(err, domain.ErrUploadNotFound) {
		return m.alreadyCompleted(ctx, key)
	}
	if err != nil {
		return domain.File{}, err
	}

	size, err := domain.ValidateCompleteParts(parts, totalParts)
	if err != nil {
		return domain.File{}, err
	}
	if size > m.opts.Policy.MaxBytes {
		if err := m.parts.AbortMultipart(ctx, key, uploadID); err != nil {
			return domain.File{}, fmt.Errorf("abort oversized upload: %w", err)
		}
		return domain.File{}, domain.ErrFileTooLarge
	}

	if err := m.parts.CompleteMultipart(ctx, key, uploadID, parts); err != nil {
		if errors.Is(err, domain.ErrUploadNotFound) {
			return m.alreadyCompleted(ctx, key)
		}
		return domain.File{}, err
	}

	return m.verifyContent(ctx, key)
}

// Abort cancels the upload and discards its parts.
func (m *Multipart) Abort(ctx context.Context, key, uploadID string) error {
	if err := validateUploadRef(key, uploadID); err != nil {
		return err
	}
	return m.parts.AbortMultipart(ctx, key, uploadID)
}

// alreadyCompleted handles a missing upload: if the object exists, a previous
// Complete succeeded and this is a retry.
func (m *Multipart) alreadyCompleted(ctx context.Context, key string) (domain.File, error) {
	file, err := m.files.Stat(ctx, key)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.File{}, domain.ErrUploadNotFound
	}
	return file, err
}

// verifyContent sniffs the head of the assembled object and deletes it when
// the bytes do not match the content type declared on Start.
func (m *Multipart) verifyContent(ctx context.Context, key string) (domain.File, error) {
	body, file, err := m.files.Get(ctx, key)
	if err != nil {
		return domain.File{}, fmt.Errorf("read assembled file: %w", err)
	}
	head := make([]byte, sniffLen)
	n, err := io.ReadFull(body, head)
	body.Close()
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return domain.File{}, fmt.Errorf("read assembled file: %w", err)
	}

	detected := domain.NormalizeContentType(http.DetectContentType(head[:n]))
	if detected != domain.NormalizeContentType(file.ContentType) {
		if err := m.files.Delete(ctx, key); err != nil {
			return domain.File{}, fmt.Errorf("delete mismatched file: %w", err)
		}
		return domain.File{}, fmt.Errorf("%w: declared %s, detected %s", domain.ErrContentTypeMismatch, file.ContentType, detected)
	}
	return file, nil
}

func validateUploadRef(key, uploadID string) error {
	if err := domain.ValidateKey(key); err != nil {
		return err
	}
	return domain.ValidateUploadID(uploadID)
}
