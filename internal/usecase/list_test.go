package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// seqID generates id01, id02... so several uploads get distinct, ordered keys.
type seqID struct{ n int }

func (s *seqID) NewID() string { s.n++; return fmt.Sprintf("id%02d", s.n) }

func newListService(t *testing.T, files int) *usecase.Files {
	t.Helper()
	svc := usecase.NewFiles(memory.New(), &seqID{}, usecase.Options{
		Policy: domain.UploadPolicy{MaxBytes: 1 << 20, AllowedContentTypes: []string{"text/plain"}},
	})
	for range files {
		if _, err := svc.Upload(context.Background(), upload([]byte("hello"))); err != nil {
			t.Fatal(err)
		}
	}
	return svc
}

func TestList_WalksAllPagesWithCursors(t *testing.T) {
	svc := newListService(t, 5)
	ctx := context.Background()

	var got []string
	cursor, pages := "", 0
	for {
		page, err := svc.List(ctx, usecase.ListInput{Cursor: cursor, Limit: 2})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		pages++
		for _, f := range page.Files {
			got = append(got, f.Key)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}

	if fmt.Sprint(got) != "[id01.txt id02.txt id03.txt id04.txt id05.txt]" || pages != 3 {
		t.Fatalf("walked %d pages: %v", pages, got)
	}
}

func TestList_NextCursorIsOpaqueAndPointsAfterTheLastKey(t *testing.T) {
	svc := newListService(t, 3)

	page, err := svc.List(context.Background(), usecase.ListInput{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if page.NextCursor == "" || page.NextCursor == "id02.txt" {
		t.Fatalf("next cursor = %q, want an opaque value", page.NextCursor)
	}
	if key, _ := domain.DecodeCursor(page.NextCursor); key != "id02.txt" {
		t.Fatalf("cursor decodes to %q, want the last key of the page", key)
	}
}

func TestList_DefaultPageSize(t *testing.T) {
	svc := newListService(t, domain.DefaultPageSize+1)

	page, err := svc.List(context.Background(), usecase.ListInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Files) != domain.DefaultPageSize || page.NextCursor == "" {
		t.Fatalf("got %d files (next=%q), want %d and a next cursor", len(page.Files), page.NextCursor, domain.DefaultPageSize)
	}
}

func TestList_RejectsInvalidInput(t *testing.T) {
	svc := newListService(t, 1)
	ctx := context.Background()

	if _, err := svc.List(ctx, usecase.ListInput{Limit: domain.MaxPageSize + 1}); !errors.Is(err, domain.ErrInvalidPageSize) {
		t.Errorf("oversized limit: err = %v", err)
	}
	if _, err := svc.List(ctx, usecase.ListInput{Cursor: "%%%"}); !errors.Is(err, domain.ErrInvalidCursor) {
		t.Errorf("garbage cursor: err = %v", err)
	}
}
