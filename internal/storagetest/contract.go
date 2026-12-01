// Package storagetest holds the contract suite for usecase.FileStorage.
//
// Every implementation (in-memory, S3...) runs exactly the same tests. This
// guarantees the fake used in unit tests behaves like the real storage,
// i.e. that "the mocks don't lie".
package storagetest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// Factory returns an empty, isolated storage for each subtest.
type Factory func(t *testing.T) usecase.FileStorage

func Run(t *testing.T, newStorage Factory) {
	ctx := context.Background()

	put := func(t *testing.T, s usecase.FileStorage, key, content, ct string) {
		t.Helper()
		if err := s.Put(ctx, key, strings.NewReader(content), int64(len(content)), ct); err != nil {
			t.Fatalf("Put(%q): %v", key, err)
		}
	}

	t.Run("Put then Get returns the same content and metadata", func(t *testing.T) {
		s := newStorage(t)
		put(t, s, "a.txt", "hello", "text/plain")

		body, meta, err := s.Get(ctx, "a.txt")
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		defer body.Close()
		got, _ := io.ReadAll(body)
		if !bytes.Equal(got, []byte("hello")) {
			t.Errorf("content = %q", got)
		}
		if meta.Key != "a.txt" || meta.Size != 5 || meta.ContentType != "text/plain" {
			t.Errorf("meta = %+v", meta)
		}
		if meta.LastModified.IsZero() {
			t.Errorf("LastModified is zero")
		}
	})

	t.Run("Put overwrites an existing key", func(t *testing.T) {
		s := newStorage(t)
		put(t, s, "a.txt", "v1", "text/plain")
		put(t, s, "a.txt", "version2", "text/plain")

		meta, err := s.Stat(ctx, "a.txt")
		if err != nil || meta.Size != 8 {
			t.Fatalf("Stat = %+v, %v", meta, err)
		}
	})

	t.Run("Get and Stat on a missing key return ErrNotFound", func(t *testing.T) {
		s := newStorage(t)
		if _, _, err := s.Get(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("Get err = %v", err)
		}
		if _, err := s.Stat(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("Stat err = %v", err)
		}
	})

	t.Run("Stat returns metadata without downloading the content", func(t *testing.T) {
		s := newStorage(t)
		put(t, s, "doc.pdf", "%PDF-1.4", "application/pdf")

		meta, err := s.Stat(ctx, "doc.pdf")
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if meta.Key != "doc.pdf" || meta.Size != 8 || meta.ContentType != "application/pdf" {
			t.Errorf("meta = %+v", meta)
		}
	})

	t.Run("List returns an empty (non-nil) slice when there are no objects", func(t *testing.T) {
		s := newStorage(t)
		files, err := s.List(ctx, "")
		if err != nil || files == nil || len(files) != 0 {
			t.Fatalf("List = %#v, %v", files, err)
		}
	})

	t.Run("List returns objects sorted by key and filters by prefix", func(t *testing.T) {
		s := newStorage(t)
		put(t, s, "b.txt", "bb", "text/plain")
		put(t, s, "a.txt", "a", "text/plain")
		put(t, s, "other.txt", "o", "text/plain")

		all, err := s.List(ctx, "")
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if keys(all) != "a.txt,b.txt,other.txt" {
			t.Errorf("List = %s", keys(all))
		}
		if all[1].Size != 2 {
			t.Errorf("size of b.txt = %d", all[1].Size)
		}

		filtered, _ := s.List(ctx, "o")
		if keys(filtered) != "other.txt" {
			t.Errorf("List(prefix=o) = %s", keys(filtered))
		}
	})

	t.Run("Delete removes the object and is idempotent", func(t *testing.T) {
		s := newStorage(t)
		put(t, s, "a.txt", "x", "text/plain")

		if err := s.Delete(ctx, "a.txt"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if _, err := s.Stat(ctx, "a.txt"); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("after Delete, Stat err = %v", err)
		}
		if err := s.Delete(ctx, "a.txt"); err != nil {
			t.Errorf("second Delete should be a no-op, err = %v", err)
		}
	})

	t.Run("PresignGet returns a URL", func(t *testing.T) {
		s := newStorage(t)
		put(t, s, "a.txt", "x", "text/plain")

		url, err := s.PresignGet(ctx, "a.txt", time.Minute)
		if err != nil || url == "" {
			t.Fatalf("PresignGet = %q, %v", url, err)
		}
	})
}

func keys(files []domain.File) string {
	ks := make([]string, len(files))
	for i, f := range files {
		ks[i] = f.Key
	}
	return strings.Join(ks, ",")
}
