package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

// newListService uploads n files with IDs ...01, ...02 (one second apart).
func newListService(t *testing.T, n int) (*usecase.Files, []string) {
	t.Helper()
	env := newFilesEnv(t, &seqIDs{})
	ids := make([]string, n)
	for i := range n {
		rec, err := env.svc.Upload(context.Background(), upload([]byte("hello"), "a.txt"))
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = rec.ID
	}
	return env.svc, ids
}

func TestList_WalksAllPagesNewestFirst(t *testing.T) {
	svc, ids := newListService(t, 5)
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
			got = append(got, f.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}

	want := []string{ids[4], ids[3], ids[2], ids[1], ids[0]}
	if fmt.Sprint(got) != fmt.Sprint(want) || pages != 3 {
		t.Fatalf("walked %d pages: %v, want %v", pages, got, want)
	}
}

func TestList_HidesFilesThatAreNotReady(t *testing.T) {
	svc, ids := newListService(t, 3)
	ctx := context.Background()
	if err := svc.Delete(ctx, ids[1]); err != nil {
		t.Fatal(err)
	}

	page, err := svc.List(ctx, usecase.ListInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Files) != 2 || page.Files[0].ID != ids[2] || page.Files[1].ID != ids[0] {
		t.Fatalf("files = %+v, want %s and %s", page.Files, ids[2], ids[0])
	}
}

func TestList_NextCursorIsOpaqueAndPointsAtTheLastFile(t *testing.T) {
	svc, ids := newListService(t, 3)

	page, err := svc.List(context.Background(), usecase.ListInput{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	last := page.Files[1]
	c, err := domain.DecodeCursor(page.NextCursor)
	if err != nil || c == nil || c.ID != ids[1] || c.ID != last.ID || !c.CreatedAt.Equal(last.CreatedAt) {
		t.Fatalf("cursor %q decodes to %+v, %v; want the last file of the page", page.NextCursor, c, err)
	}
}

func TestList_DefaultPageSize(t *testing.T) {
	svc, _ := newListService(t, domain.DefaultPageSize+1)

	page, err := svc.List(context.Background(), usecase.ListInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Files) != domain.DefaultPageSize || page.NextCursor == "" {
		t.Fatalf("got %d files (next=%q), want %d and a next cursor", len(page.Files), page.NextCursor, domain.DefaultPageSize)
	}
}

func TestList_RejectsInvalidInput(t *testing.T) {
	svc, _ := newListService(t, 1)
	ctx := context.Background()

	if _, err := svc.List(ctx, usecase.ListInput{Limit: domain.MaxPageSize + 1}); !errors.Is(err, domain.ErrInvalidPageSize) {
		t.Errorf("oversized limit: err = %v", err)
	}
	if _, err := svc.List(ctx, usecase.ListInput{Cursor: "%%%"}); !errors.Is(err, domain.ErrInvalidCursor) {
		t.Errorf("garbage cursor: err = %v", err)
	}
}
