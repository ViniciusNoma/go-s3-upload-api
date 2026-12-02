package usecase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

// MultipartOptions configures multipart uploads. Policy.MaxBytes is the limit
// for the assembled file, usually much higher than the simple upload limit.
type MultipartOptions struct {
	Policy     domain.UploadPolicy
	PresignTTL time.Duration
	Log        *slog.Logger // best-effort cleanups that fail are logged here; nil = discard
}

// Multipart groups the multipart upload use cases. Clients send the bytes
// straight to the storage through presigned URLs; the API only coordinates
// and validates the result, so large files never go through it.
//
// Clients only know the public file ID. The object key and the storage's
// upload ID live in the file record (status uploading while parts arrive).
type Multipart struct {
	files FileStorage
	parts MultipartStorage
	repo  FileRepository
	ids   IDGenerator
	opts  MultipartOptions
	log   *slog.Logger
}

func NewMultipart(files FileStorage, parts MultipartStorage, repo FileRepository, ids IDGenerator, opts MultipartOptions) *Multipart {
	return &Multipart{files: files, parts: parts, repo: repo, ids: ids, opts: opts, log: loggerOrDiscard(opts.Log)}
}

// StartInput opens a multipart upload. Size is optional (0 = unknown); when
// given, oversized files are rejected up front and a part plan is returned.
// Name is the client's file name, stored for display only.
type StartInput struct {
	ContentType string
	Size        int64
	Name        string
}

type StartedUpload struct {
	ID            string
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

// Start opens a multipart upload: a pending record, then the storage upload,
// then the record moves to uploading with the storage's upload ID. The
// content type must be declared now because S3 fixes it when the upload is
// created; Complete later checks that the bytes actually match it.
func (m *Multipart) Start(ctx context.Context, in StartInput) (StartedUpload, error) {
	if !m.opts.Policy.AllowsContentType(in.ContentType) {
		return StartedUpload{}, domain.ErrContentTypeNotAllowed
	}
	// Checked before writing anything: nothing is left behind.
	plan, err := domain.PlanParts(in.Size, m.opts.Policy.MaxBytes)
	if err != nil {
		return StartedUpload{}, err
	}
	contentType := domain.NormalizeContentType(in.ContentType)
	id := m.ids.NewID()

	rec, err := m.repo.Create(ctx, domain.FileRecord{
		ID:           id,
		Key:          domain.NewKey(id, contentType),
		OriginalName: domain.SanitizeName(in.Name),
		ContentType:  contentType,
		Size:         in.Size, // declared; replaced by the real size on Complete
	})
	if err != nil {
		return StartedUpload{}, fmt.Errorf("save file record: %w", err)
	}

	uploadID, err := m.parts.CreateMultipart(ctx, rec.Key, contentType)
	if err != nil {
		markFailed(ctx, m.repo, m.log, id, domain.StatusPending)
		return StartedUpload{}, fmt.Errorf("start multipart upload: %w", err)
	}
	if _, err := m.repo.Transition(ctx, StatusChange{
		ID: id, From: domain.StatusPending, To: domain.StatusUploading, UploadID: uploadID,
	}); err != nil {
		m.abortQuietly(ctx, rec.Key, uploadID)
		markFailed(ctx, m.repo, m.log, id, domain.StatusPending)
		return StartedUpload{}, fmt.Errorf("record multipart upload: %w", err)
	}

	return StartedUpload{
		ID:            id,
		MinPartSize:   domain.MinPartSize,
		MaxPartNumber: domain.MaxPartNumber,
		MaxSize:       m.opts.Policy.MaxBytes,
		PartSize:      plan.PartSize,
		PartCount:     plan.PartCount,
	}, nil
}

// PartURLs presigns one upload URL per requested part number.
func (m *Multipart) PartURLs(ctx context.Context, id string, numbers []int32) (PartURLs, error) {
	if err := domain.ValidateID(id); err != nil {
		return PartURLs{}, err
	}
	if err := domain.ValidatePartNumbers(numbers); err != nil {
		return PartURLs{}, err
	}
	rec, err := m.openUpload(ctx, id)
	if err != nil {
		return PartURLs{}, err
	}
	// Presigning is a local signature and does not check the upload exists;
	// listing parts does, so clients get a 404 now instead of failed PUTs later.
	if _, err := m.parts.ListParts(ctx, rec.Key, rec.UploadID); err != nil {
		return PartURLs{}, err
	}

	urls := make([]PartURL, len(numbers))
	for i, n := range numbers {
		url, err := m.parts.PresignUploadPart(ctx, rec.Key, rec.UploadID, n, m.opts.PresignTTL)
		if err != nil {
			return PartURLs{}, fmt.Errorf("presign part %d: %w", n, err)
		}
		urls[i] = PartURL{PartNumber: n, URL: url}
	}
	return PartURLs{Parts: urls, ExpiresIn: m.opts.PresignTTL}, nil
}

// ListParts returns the parts already received, so clients can resume.
func (m *Multipart) ListParts(ctx context.Context, id string) ([]domain.Part, error) {
	if err := domain.ValidateID(id); err != nil {
		return nil, err
	}
	rec, err := m.openUpload(ctx, id)
	if err != nil {
		return nil, err
	}
	return m.parts.ListParts(ctx, rec.Key, rec.UploadID)
}

// Complete assembles the file after checking that:
//   - the parts are exactly 1..totalParts (a count alone misses gaps);
//   - every part but the last meets the minimum size;
//   - the total size is within the limit (otherwise the upload is aborted);
//   - the assembled bytes match the declared content type (otherwise the
//     object is deleted).
//
// It is idempotent: a retry after a lost response returns the ready file,
// and a retry after a crash between assembling and recording finishes the
// record from the assembled object.
func (m *Multipart) Complete(ctx context.Context, id string, totalParts int) (domain.FileRecord, error) {
	if err := domain.ValidateID(id); err != nil {
		return domain.FileRecord{}, err
	}
	if totalParts < 1 || totalParts > domain.MaxPartNumber {
		return domain.FileRecord{}, fmt.Errorf("%w: total parts must be between 1 and %d", domain.ErrInvalidPartNumber, domain.MaxPartNumber)
	}

	rec, err := m.record(ctx, id)
	if err != nil {
		return domain.FileRecord{}, err
	}
	switch rec.Status {
	case domain.StatusReady:
		return rec, nil // retry after a lost response
	case domain.StatusUploading:
	default:
		return domain.FileRecord{}, domain.ErrUploadNotFound
	}

	parts, err := m.parts.ListParts(ctx, rec.Key, rec.UploadID)
	if errors.Is(err, domain.ErrUploadNotFound) {
		return m.finish(ctx, rec) // assembled by an earlier Complete that did not record it
	}
	if err != nil {
		return domain.FileRecord{}, err
	}

	size, err := domain.ValidateCompleteParts(parts, totalParts)
	if err != nil {
		return domain.FileRecord{}, err
	}
	if size > m.opts.Policy.MaxBytes {
		if err := m.parts.AbortMultipart(ctx, rec.Key, rec.UploadID); err != nil {
			return domain.FileRecord{}, fmt.Errorf("abort oversized upload: %w", err)
		}
		markFailed(ctx, m.repo, m.log, id, domain.StatusUploading)
		return domain.FileRecord{}, domain.ErrFileTooLarge
	}

	err = m.parts.CompleteMultipart(ctx, rec.Key, rec.UploadID, parts)
	if err != nil && !errors.Is(err, domain.ErrUploadNotFound) {
		return domain.FileRecord{}, err
	}
	return m.finish(ctx, rec)
}

// Abort cancels the upload and discards its parts. The record is marked
// failed first, so a Complete racing with it cannot turn it ready; if
// discarding the parts then fails, the record stays unpurged and the
// reconciler (or the bucket lifecycle rule) removes them.
func (m *Multipart) Abort(ctx context.Context, id string) error {
	if err := domain.ValidateID(id); err != nil {
		return err
	}
	rec, err := m.openUpload(ctx, id)
	if err != nil {
		return err
	}
	_, err = m.repo.Transition(ctx, StatusChange{ID: id, From: domain.StatusUploading, To: domain.StatusFailed})
	if errors.Is(err, domain.ErrStatusConflict) {
		return domain.ErrUploadNotFound // completed or aborted concurrently
	}
	if err != nil {
		return fmt.Errorf("mark upload failed: %w", err)
	}
	if m.abortQuietly(ctx, rec.Key, rec.UploadID) {
		markPurged(context.WithoutCancel(ctx), m.repo, m.log, id)
	}
	return nil
}

// finish checks the assembled object and records the outcome:
//   - no object: the upload is gone (aborted or expired), so the file failed;
//   - wrong content: the object is deleted and the file failed;
//   - otherwise the file is ready, with the real size.
func (m *Multipart) finish(ctx context.Context, rec domain.FileRecord) (domain.FileRecord, error) {
	file, err := m.verifyContent(ctx, rec.Key)
	if errors.Is(err, domain.ErrNotFound) {
		markFailed(ctx, m.repo, m.log, rec.ID, domain.StatusUploading)
		return domain.FileRecord{}, domain.ErrUploadNotFound
	}
	if errors.Is(err, domain.ErrContentTypeMismatch) {
		markFailed(ctx, m.repo, m.log, rec.ID, domain.StatusUploading)
		return domain.FileRecord{}, err
	}
	if err != nil {
		return domain.FileRecord{}, err
	}

	ready, err := m.repo.Transition(ctx, StatusChange{
		ID: rec.ID, From: domain.StatusUploading, To: domain.StatusReady, Size: file.Size,
	})
	if errors.Is(err, domain.ErrStatusConflict) {
		return m.afterConflict(ctx, rec)
	}
	if err != nil {
		return domain.FileRecord{}, fmt.Errorf("mark file ready: %w", err)
	}
	return ready, nil
}

// afterConflict handles a record moved by someone else while completing:
// a concurrent Complete made it ready (fine), or an Abort made it failed
// (the object just assembled must not stay behind).
func (m *Multipart) afterConflict(ctx context.Context, rec domain.FileRecord) (domain.FileRecord, error) {
	cur, err := m.repo.Get(ctx, rec.ID)
	if err != nil {
		return domain.FileRecord{}, err
	}
	if cur.Status == domain.StatusReady {
		return cur, nil
	}
	if err := m.files.Delete(context.WithoutCancel(ctx), rec.Key); err != nil {
		m.log.WarnContext(ctx, "object of an aborted upload not removed", "id", rec.ID, "key", rec.Key, "err", err)
	}
	return domain.FileRecord{}, domain.ErrUploadNotFound
}

// verifyContent checks the assembled object and deletes it when the bytes
// do not match the content type declared on Start.
func (m *Multipart) verifyContent(ctx context.Context, key string) (domain.File, error) {
	file, err := checkContent(ctx, m.files, key)
	if errors.Is(err, domain.ErrContentTypeMismatch) {
		if derr := m.files.Delete(ctx, key); derr != nil {
			return domain.File{}, fmt.Errorf("delete mismatched file: %w", derr)
		}
	}
	return file, err
}

// checkContent sniffs the head of a stored object and reports
// domain.ErrContentTypeMismatch when it does not match the content type the
// object was stored with (the one declared when the upload started).
func checkContent(ctx context.Context, files FileStorage, key string) (domain.File, error) {
	body, file, err := files.Get(ctx, key)
	if err != nil {
		return domain.File{}, err
	}
	head := make([]byte, sniffLen)
	n, err := io.ReadFull(body, head)
	body.Close()
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return domain.File{}, fmt.Errorf("read stored file: %w", err)
	}

	detected := domain.NormalizeContentType(http.DetectContentType(head[:n]))
	if detected != domain.NormalizeContentType(file.ContentType) {
		return file, fmt.Errorf("%w: declared %s, detected %s", domain.ErrContentTypeMismatch, file.ContentType, detected)
	}
	return file, nil
}

// record returns the file record, mapping "no such file" to "no such upload".
func (m *Multipart) record(ctx context.Context, id string) (domain.FileRecord, error) {
	rec, err := m.repo.Get(ctx, id)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.FileRecord{}, domain.ErrUploadNotFound
	}
	return rec, err
}

// openUpload returns the record of an upload still receiving parts.
func (m *Multipart) openUpload(ctx context.Context, id string) (domain.FileRecord, error) {
	rec, err := m.record(ctx, id)
	if err != nil {
		return domain.FileRecord{}, err
	}
	if rec.Status != domain.StatusUploading {
		return domain.FileRecord{}, domain.ErrUploadNotFound
	}
	return rec, nil
}

// abortQuietly discards a storage upload on a best-effort basis and reports
// whether it is gone. Whatever is left is removed by the reconciler or the
// bucket lifecycle rule (MULTIPART_ABORT_AFTER_DAYS).
func (m *Multipart) abortQuietly(ctx context.Context, key, uploadID string) bool {
	err := m.parts.AbortMultipart(context.WithoutCancel(ctx), key, uploadID)
	if err != nil && !errors.Is(err, domain.ErrUploadNotFound) {
		m.log.WarnContext(ctx, "multipart upload not aborted; cleaned up later", "key", key, "err", err)
		return false
	}
	return true
}
