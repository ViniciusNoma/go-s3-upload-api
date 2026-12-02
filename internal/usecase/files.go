package usecase

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

// sniffLen is how many bytes http.DetectContentType inspects (WHATWG algorithm).
const sniffLen = 512

type Options struct {
	Policy     domain.UploadPolicy
	PresignTTL time.Duration
}

// Files groups the file use cases.
type Files struct {
	storage FileStorage
	ids     IDGenerator
	opts    Options
}

func NewFiles(storage FileStorage, ids IDGenerator, opts Options) *Files {
	return &Files{storage: storage, ids: ids, opts: opts}
}

type UploadInput struct {
	Size int64
	// Body must be seekable: we read the head to detect the content type and
	// rewind it. The S3 SDK also relies on Seek for retries.
	Body io.ReadSeeker
}

type DownloadURL struct {
	URL       string
	ExpiresIn time.Duration
}

func (f *Files) Upload(ctx context.Context, in UploadInput) (domain.File, error) {
	// Cheap checks before reading a single byte.
	if in.Size <= 0 {
		return domain.File{}, domain.ErrEmptyFile
	}
	if in.Size > f.opts.Policy.MaxBytes {
		return domain.File{}, domain.ErrFileTooLarge
	}

	contentType, err := detectContentType(in.Body)
	if err != nil {
		return domain.File{}, err
	}
	if err := f.opts.Policy.Validate(in.Size, contentType); err != nil {
		return domain.File{}, err
	}

	file := domain.File{
		Key:          domain.NewKey(f.ids.NewID(), contentType),
		Size:         in.Size,
		ContentType:  contentType,
		LastModified: time.Now().UTC(),
	}
	if err := f.storage.Put(ctx, file.Key, in.Body, in.Size, contentType); err != nil {
		return domain.File{}, fmt.Errorf("store file: %w", err)
	}
	return file, nil
}

func (f *Files) Download(ctx context.Context, key string) (io.ReadCloser, domain.File, error) {
	if err := domain.ValidateKey(key); err != nil {
		return nil, domain.File{}, err
	}
	return f.storage.Get(ctx, key)
}

// ListInput asks for one page of files. An empty Cursor means the first page;
// Limit 0 means domain.DefaultPageSize.
type ListInput struct {
	Cursor string
	Limit  int
}

// FilesPage is one page of files. NextCursor is empty on the last page.
type FilesPage struct {
	Files      []domain.File
	NextCursor string
}

// List returns one page of files using cursor pagination: each page starts
// right after the last key of the previous one, so pages never skip or repeat
// items when files are added or removed between requests, and every page
// costs the same no matter how deep the client goes.
func (f *Files) List(ctx context.Context, in ListInput) (FilesPage, error) {
	limit, err := domain.PageSize(in.Limit)
	if err != nil {
		return FilesPage{}, err
	}
	after, err := domain.DecodeCursor(in.Cursor)
	if err != nil {
		return FilesPage{}, err
	}

	page, err := f.storage.List(ctx, ListOptions{After: after, Limit: limit})
	if err != nil {
		return FilesPage{}, err
	}
	out := FilesPage{Files: page.Files}
	if page.More && len(page.Files) > 0 {
		out.NextCursor = domain.EncodeCursor(page.Files[len(page.Files)-1].Key)
	}
	return out, nil
}

func (f *Files) Delete(ctx context.Context, key string) error {
	if err := domain.ValidateKey(key); err != nil {
		return err
	}
	// Storage deletes are idempotent; "deleting a missing file is a 404" is an application rule.
	if _, err := f.storage.Stat(ctx, key); err != nil {
		return err
	}
	return f.storage.Delete(ctx, key)
}

func (f *Files) DownloadURL(ctx context.Context, key string) (DownloadURL, error) {
	if err := domain.ValidateKey(key); err != nil {
		return DownloadURL{}, err
	}
	if _, err := f.storage.Stat(ctx, key); err != nil {
		return DownloadURL{}, err
	}
	url, err := f.storage.PresignGet(ctx, key, f.opts.PresignTTL)
	if err != nil {
		return DownloadURL{}, fmt.Errorf("presign: %w", err)
	}
	return DownloadURL{URL: url, ExpiresIn: f.opts.PresignTTL}, nil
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
