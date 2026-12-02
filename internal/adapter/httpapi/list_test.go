package httpapi_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/metadata/memmeta"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
)

type listBody struct {
	Files      []fileBody `json:"files"`
	NextCursor *string    `json:"nextCursor"`
}

// seqIDs hands out ...01, ...02 so several uploads get distinct IDs.
type seqIDs struct{ n int }

func (s *seqIDs) NewID() string { s.n++; return fmt.Sprintf("%032x", s.n) }

func listNames(files []fileBody) string {
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Name
	}
	return strings.Join(names, ",")
}

func TestList_NewestFirstWithCursor(t *testing.T) {
	// One second between uploads, so the order does not depend on timing.
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { now = now.Add(time.Second); return now }
	h := newServerWithIDs(t, memory.New(), memmeta.New(clock), &seqIDs{})
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		if rec := do(t, h, uploadReq(t, "file", name, []byte("x"))); rec.Code != http.StatusCreated {
			t.Fatalf("upload %s: status = %d", name, rec.Code)
		}
	}

	rec := do(t, h, httptest.NewRequest(http.MethodGet, "/files?limit=2", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("page 1: status = %d; body=%s", rec.Code, rec.Body)
	}
	first := decode[listBody](t, rec)
	if listNames(first.Files) != "c.txt,b.txt" || first.NextCursor == nil || *first.NextCursor == "" {
		t.Fatalf("page 1 = %s, next = %v", listNames(first.Files), first.NextCursor)
	}

	rec = do(t, h, httptest.NewRequest(http.MethodGet, "/files?limit=2&cursor="+*first.NextCursor, nil))
	second := decode[listBody](t, rec)
	if listNames(second.Files) != "a.txt" || second.NextCursor != nil {
		t.Fatalf("page 2 = %s, next = %v; want a.txt and a null cursor", listNames(second.Files), second.NextCursor)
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
			rec := do(t, newServer(t), httptest.NewRequest(http.MethodGet, url, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body)
			}
			if body := decode[map[string]string](t, rec); body["error"] == "" {
				t.Errorf("expected an error message, got %v", body)
			}
		})
	}
}
