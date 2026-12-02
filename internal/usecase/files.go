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

// sniffLen is how many bytes http.DetectContentType inspects (WHATWG algorithm).
const sniffLen = 512

type Options struct {
	Policy     domain.UploadPolicy
	PresignTTL time.Duration
	Log        *slog.Logger // best-effort cleanups that fail are logged here; nil = discard
}

// Files groups the file use cases. Every file has a metadata record (the
// source of truth for what exists) and an object in the storage (the bytes).
// They are written in that order, record first, so the storage never holds
// an object the database does not know about.
type Files struct {
	storage FileStorage
	repo    FileRepository
	ids     IDGenerator
	opts    Options
	log     *slog.Logger
}

func NewFiles(storage FileStorage, repo FileRepository, ids IDGenerator, opts Options) *Files {
	return &Files{storage: storage, repo: repo, ids: ids, opts: opts, log: loggerOrDiscard(opts.Log)}
}

type UploadInput struct {
	Size int64
	// Body must be seekable: we read the head to detect the content type and
	// rewind it. The S3 SDK also relies on Seek for retries.
	Body io.ReadSeeker
	// Name is the file name sent by the client. It is sanitized and stored
	// for display only; it never reaches the object key.
	Name string
}

type DownloadURL struct {
	URL       string
	ExpiresIn time.Duration
}

// Upload is a dual write: a pending record, then the object, then the record
// moves to ready. A failure in between leaves a record that is not ready
// (hidden from clients), never an object without a record:
//   - the object write fails: the record is marked failed;
//   - the final move fails: the record stays pending, and the reconciler
//     finds the object and finishes it.
func (f *Files) Upload(ctx context.Context, in UploadInput) (domain.FileRecord, error) {
	// Cheap checks before reading a single byte.
	if in.Size <= 0 {
		return domain.FileRecord{}, domain.ErrEmptyFile
	}
	if in.Size > f.opts.Policy.MaxBytes {
		return domain.FileRecord{}, domain.ErrFileTooLarge
	}

	contentType, err := detectContentType(in.Body)
	if err != nil {
		return domain.FileRecord{}, err
	}
	if err := f.opts.Policy.Validate(in.Size, contentType); err != nil {
		return domain.FileRecord{}, err
	}

	id := f.ids.NewID()
	rec, err := f.repo.Create(ctx, domain.FileRecord{
		ID:           id,
		Key:          domain.NewKey(id, contentType),
		OriginalName: domain.SanitizeName(in.Name),
		ContentType:  contentType,
		Size:         in.Size,
	})
	if err != nil {
		return domain.FileRecord{}, fmt.Errorf("save file record: %w", err)
	}

	if err := f.storage.Put(ctx, rec.Key, in.Body, in.Size, contentType); err != nil {
		markFailed(ctx, f.repo, f.log, rec.ID, domain.StatusPending)
		return domain.FileRecord{}, fmt.Errorf("store file: %w", err)
	}

	ready, err := f.repo.Transition(ctx, StatusChange{ID: rec.ID, From: domain.StatusPending, To: domain.StatusReady})
	if err != nil {
		return domain.FileRecord{}, fmt.Errorf("mark file ready: %w", err)
	}
	return ready, nil
}

// Download streams a ready file. The record carries the metadata (name,
// type, size); the storage only serves the bytes.
func (f *Files) Download(ctx context.Context, id string) (io.ReadCloser, domain.FileRecord, error) {
	rec, err := f.readyRecord(ctx, id)
	if err != nil {
		return nil, domain.FileRecord{}, err
	}
	body, _, err := f.storage.Get(ctx, rec.Key)
	if err != nil {
		return nil, domain.FileRecord{}, err
	}
	return body, rec, nil
}

// ListInput asks for one page of files. An empty Cursor means the first page;
// Limit 0 means domain.DefaultPageSize.
type ListInput struct {
	Cursor string
	Limit  int
}

// FilesPage is one page of files. NextCursor is empty on the last page.
type FilesPage struct {
	Files      []domain.FileRecord
	NextCursor string
}

// List returns one page of ready files, newest first, using keyset
// pagination: each page starts right after the (CreatedAt, ID) of the last
// file of the previous one, so pages never skip or repeat files when others
// are added or removed between requests, and every page costs the same.
func (f *Files) List(ctx context.Context, in ListInput) (FilesPage, error) {
	limit, err := domain.PageSize(in.Limit)
	if err != nil {
		return FilesPage{}, err
	}
	after, err := domain.DecodeCursor(in.Cursor)
	if err != nil {
		return FilesPage{}, err
	}

	page, err := f.repo.List(ctx, RecordListOptions{Status: domain.StatusReady, After: after, Limit: limit})
	if err != nil {
		return FilesPage{}, err
	}
	out := FilesPage{Files: page.Records}
	if page.More && len(page.Records) > 0 {
		last := page.Records[len(page.Records)-1]
		out.NextCursor = domain.EncodeCursor(domain.Cursor{CreatedAt: last.CreatedAt, ID: last.ID})
	}
	return out, nil
}

// Delete is a soft delete: the record moves to deleted (and disappears for
// clients at once), then the object is removed and the record marked
// purged. If removing the object fails, the delete still succeeds: the
// record stays unpurged and the reconciler retries the removal.
func (f *Files) Delete(ctx context.Context, id string) error {
	rec, err := f.readyRecord(ctx, id)
	if err != nil {
		return err
	}
	_, err = f.repo.Transition(ctx, StatusChange{ID: id, From: domain.StatusReady, To: domain.StatusDeleted})
	if errors.Is(err, domain.ErrStatusConflict) {
		return domain.ErrNotFound // deleted by a concurrent request
	}
	if err != nil {
		return fmt.Errorf("mark file deleted: %w", err)
	}
	cleanup := context.WithoutCancel(ctx)
	if err := f.storage.Delete(cleanup, rec.Key); err != nil {
		f.log.WarnContext(ctx, "object of a deleted file not removed; the reconciler retries",
			"id", id, "key", rec.Key, "err", err)
		return nil
	}
	markPurged(cleanup, f.repo, f.log, id)
	return nil
}

func (f *Files) DownloadURL(ctx context.Context, id string) (DownloadURL, error) {
	rec, err := f.readyRecord(ctx, id)
	if err != nil {
		return DownloadURL{}, err
	}
	url, err := f.storage.PresignGet(ctx, rec.Key, f.opts.PresignTTL)
	if err != nil {
		return DownloadURL{}, fmt.Errorf("presign: %w", err)
	}
	return DownloadURL{URL: url, ExpiresIn: f.opts.PresignTTL}, nil
}

// readyRecord returns the record of a file clients can see. Files in any
// other status (being uploaded, failed, deleted) do not exist for them.
func (f *Files) readyRecord(ctx context.Context, id string) (domain.FileRecord, error) {
	if err := domain.ValidateID(id); err != nil {
		return domain.FileRecord{}, err
	}
	rec, err := f.repo.Get(ctx, id)
	if err != nil {
		return domain.FileRecord{}, err
	}
	if rec.Status != domain.StatusReady {
		return domain.FileRecord{}, domain.ErrNotFound
	}
	return rec, nil
}

// markFailed records that a write did not happen. It runs even if the
// request was canceled (the client hung up), and a failure is only logged:
// the record then stays pending/uploading and the reconciler resolves it.
func markFailed(ctx context.Context, repo FileRepository, log *slog.Logger, id string, from domain.Status) {
	_, err := repo.Transition(context.WithoutCancel(ctx), StatusChange{ID: id, From: from, To: domain.StatusFailed})
	if err != nil {
		log.WarnContext(ctx, "could not mark file failed; the reconciler resolves it", "id", id, "from", from, "err", err)
	}
}

// markPurged records a storage cleanup that already happened. A failure only
// means the reconciler repeats the (idempotent) cleanup later.
func markPurged(ctx context.Context, repo FileRepository, log *slog.Logger, id string) {
	if err := repo.MarkPurged(ctx, id); err != nil {
		log.WarnContext(ctx, "could not mark file purged; the reconciler retries", "id", id, "err", err)
	}
}

func loggerOrDiscard(l *slog.Logger) *slog.Logger {
	if l == nil {
		return slog.New(slog.DiscardHandler)
	}
	return l
}

func detectContentType(r io.ReadSeeker) (string, error) {
	head := make([]byte, sniffLen)
	n, err := io.ReadFull(r, head)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return "", fmt.Errorf("read file header: %w", err)
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("rewind file: %w", err)
	}
	return domain.NormalizeContentType(http.DetectContentType(head[:n])), nil
}
