package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

type listBody struct {
	Files      []domain.File `json:"files"`
	NextCursor *string       `json:"nextCursor"`
}

func storeWith(t *testing.T, keys ...string) *memory.Storage {
	t.Helper()
	s := memory.New()
	for _, k := range keys {
		if err := s.Put(context.Background(), k, strings.NewReader("x"), 1, "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func listKeys(files []domain.File) string {
	ks := make([]string, len(files))
	for i, f := range files {
		ks[i] = f.Key
	}
	return strings.Join(ks, ",")
}

func TestList_PaginatesWithCursor(t *testing.T) {
	h := newServer(t, storeWith(t, "a.txt", "b.txt", "c.txt"))

	rec := do(t, h, httptest.NewRequest(http.MethodGet, "/files?limit=2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("page 1: status = %d; body=%s", rec.Code, rec.Body)
	}
	first := decode[listBody](t, rec)
	if listKeys(first.Files) != "a.txt,b.txt" || first.NextCursor == nil || *first.NextCursor == "" {
		t.Fatalf("page 1 = %s, next = %v", listKeys(first.Files), first.NextCursor)
	}

	rec = do(t, h, httptest.NewRequest(http.MethodGet, "/files?limit=2&cursor="+*first.NextCursor, nil))
	second := decode[listBody](t, rec)
	if listKeys(second.Files) != "c.txt" || second.NextCursor != nil {
		t.Fatalf("page 2 = %s, next = %v; want c.txt and a null cursor", listKeys(second.Files), second.NextCursor)
	}
}

func TestList_InvalidPaginationParams(t *testing.T) {
	tests := map[string]string{
		"limit not a number": "/files?limit=ten",
		"limit zero":         "/files?limit=0",
		"limit negative":     "/files?limit=-1",
		"limit above max":    "/files?limit=1001",
		"garbage cursor":     "/files?cursor=%25%25%25",
	}
	for name, url := range tests {
		t.Run(name, func(t *testing.T) {
			rec := do(t, newServer(t, memory.New()), httptest.NewRequest(http.MethodGet, url, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body)
			}
			if body := decode[map[string]string](t, rec); body["error"] == "" {
				t.Errorf("expected an error message, got %v", body)
			}
		})
	}
}
