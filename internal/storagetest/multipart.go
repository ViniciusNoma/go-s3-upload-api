package storagetest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// MultipartBackend is a storage that supports both simple and multipart uploads.
type MultipartBackend interface {
	usecase.FileStorage
	usecase.MultipartStorage
}

// PartUploader sends one part the way a client would for that backend
// (an HTTP PUT to a presigned URL for S3, a direct call for the in-memory fake).
type PartUploader func(t *testing.T, s MultipartBackend, key, uploadID string, partNumber int32, data []byte)

// RunMultipart is the contract suite for usecase.MultipartStorage.
func RunMultipart(t *testing.T, newStorage func(t *testing.T) MultipartBackend, uploadPart PartUploader) {
	ctx := context.Background()

	create := func(t *testing.T, s MultipartBackend, key, contentType string) string {
		t.Helper()
		id, err := s.CreateMultipart(ctx, key, contentType)
		if err != nil || id == "" {
			t.Fatalf("CreateMultipart = %q, %v", id, err)
		}
		return id
	}

	// A first part of exactly MinPartSize, starting with a PDF signature.
	firstPart := append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("a"), domain.MinPartSize-9)...)

	t.Run("parts are listed sorted and assembled in order on complete", func(t *testing.T) {
		s := newStorage(t)
		id := create(t, s, "big.pdf", "application/pdf")

		uploadPart(t, s, "big.pdf", id, 2, []byte("tail")) // out of order on purpose
		uploadPart(t, s, "big.pdf", id, 1, firstPart)

		parts, err := s.ListParts(ctx, "big.pdf", id)
		if err != nil {
			t.Fatalf("ListParts: %v", err)
		}
		if len(parts) != 2 || parts[0].Number != 1 || parts[1].Number != 2 {
			t.Fatalf("parts = %+v, want parts 1 and 2 sorted", parts)
		}
		if parts[0].Size != int64(len(firstPart)) || parts[1].Size != 4 {
			t.Errorf("sizes = %d, %d", parts[0].Size, parts[1].Size)
		}
		if parts[0].ETag == "" || parts[1].ETag == "" {
			t.Errorf("parts must carry an ETag: %+v", parts)
		}

		if err := s.CompleteMultipart(ctx, "big.pdf", id, parts); err != nil {
			t.Fatalf("CompleteMultipart: %v", err)
		}

		body, meta, err := s.Get(ctx, "big.pdf")
		if err != nil {
			t.Fatalf("Get after complete: %v", err)
		}
		defer body.Close()
		got, _ := io.ReadAll(body)
		if want := append(bytes.Clone(firstPart), "tail"...); !bytes.Equal(got, want) {
			t.Errorf("assembled object has %d bytes, want %d in part order", len(got), len(want))
		}
		if meta.ContentType != "application/pdf" {
			t.Errorf("content type = %q, want the one declared on create", meta.ContentType)
		}
	})

	t.Run("re-uploading a part replaces it", func(t *testing.T) {
		s := newStorage(t)
		id := create(t, s, "a.txt", "text/plain")

		uploadPart(t, s, "a.txt", id, 1, []byte("x"))
		uploadPart(t, s, "a.txt", id, 1, []byte("yz"))

		parts, err := s.ListParts(ctx, "a.txt", id)
		if err != nil || len(parts) != 1 || parts[0].Size != 2 {
			t.Fatalf("ListParts = %+v, %v", parts, err)
		}
	})

	t.Run("complete rejects a non-last part below the minimum size", func(t *testing.T) {
		s := newStorage(t)
		id := create(t, s, "small.txt", "text/plain")
		uploadPart(t, s, "small.txt", id, 1, []byte("too small"))
		uploadPart(t, s, "small.txt", id, 2, []byte("last"))

		parts, _ := s.ListParts(ctx, "small.txt", id)
		if err := s.CompleteMultipart(ctx, "small.txt", id, parts); !errors.Is(err, domain.ErrPartTooSmall) {
			t.Fatalf("err = %v, want ErrPartTooSmall", err)
		}
	})

	t.Run("unknown upload returns ErrUploadNotFound", func(t *testing.T) {
		s := newStorage(t)
		missing := "does-not-exist"

		if _, err := s.ListParts(ctx, "a.txt", missing); !errors.Is(err, domain.ErrUploadNotFound) {
			t.Errorf("ListParts err = %v", err)
		}
		if err := s.CompleteMultipart(ctx, "a.txt", missing, []domain.Part{{Number: 1, ETag: `"x"`}}); !errors.Is(err, domain.ErrUploadNotFound) {
			t.Errorf("CompleteMultipart err = %v", err)
		}
		if err := s.AbortMultipart(ctx, "a.txt", missing); !errors.Is(err, domain.ErrUploadNotFound) {
			t.Errorf("AbortMultipart err = %v", err)
		}
	})

	t.Run("an upload ID only works with its own key", func(t *testing.T) {
		s := newStorage(t)
		id := create(t, s, "mine.txt", "text/plain")

		if _, err := s.ListParts(ctx, "other.txt", id); !errors.Is(err, domain.ErrUploadNotFound) {
			t.Fatalf("ListParts with another key: err = %v, want ErrUploadNotFound", err)
		}
	})

	t.Run("abort discards the upload and its parts", func(t *testing.T) {
		s := newStorage(t)
		id := create(t, s, "gone.txt", "text/plain")
		uploadPart(t, s, "gone.txt", id, 1, []byte("data"))

		if err := s.AbortMultipart(ctx, "gone.txt", id); err != nil {
			t.Fatalf("AbortMultipart: %v", err)
		}
		if _, err := s.ListParts(ctx, "gone.txt", id); !errors.Is(err, domain.ErrUploadNotFound) {
			t.Errorf("ListParts after abort: err = %v", err)
		}
		if _, err := s.Stat(ctx, "gone.txt"); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("an aborted upload must not create an object, Stat err = %v", err)
		}
	})

	t.Run("PresignUploadPart returns a URL", func(t *testing.T) {
		s := newStorage(t)
		id := create(t, s, "a.txt", "text/plain")

		url, err := s.PresignUploadPart(ctx, "a.txt", id, 1, time.Minute)
		if err != nil || url == "" {
			t.Fatalf("PresignUploadPart = %q, %v", url, err)
		}
	})
}
