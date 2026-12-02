package domain_test

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

func TestPageSize(t *testing.T) {
	tests := []struct {
		name    string
		in      int
		want    int
		wantErr error
	}{
		{"zero means not provided: default", 0, domain.DefaultPageSize, nil},
		{"small page", 1, 1, nil},
		{"regular page", 50, 50, nil},
		{"exactly the maximum", domain.MaxPageSize, domain.MaxPageSize, nil},
		{"above the maximum", domain.MaxPageSize + 1, 0, domain.ErrInvalidPageSize},
		{"negative", -1, 0, domain.ErrInvalidPageSize},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := domain.PageSize(tt.in)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("PageSize(%d) err = %v, want %v", tt.in, err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Errorf("PageSize(%d) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestCursor_RoundTrip(t *testing.T) {
	want := domain.Cursor{
		CreatedAt: time.Date(2026, 12, 2, 20, 4, 7, 123456000, time.UTC),
		ID:        "3ec50658d24d9953662f78b15af7482c",
	}
	cursor := domain.EncodeCursor(want)
	if strings.Contains(cursor, want.ID) {
		t.Fatal("cursor must be opaque, not the raw ID")
	}
	got, err := domain.DecodeCursor(cursor)
	if err != nil || got == nil || !got.CreatedAt.Equal(want.CreatedAt) || got.ID != want.ID {
		t.Fatalf("DecodeCursor(EncodeCursor(%+v)) = %+v, %v", want, got, err)
	}
}

func TestCursor_IsURLSafe(t *testing.T) {
	cursor := domain.EncodeCursor(domain.Cursor{CreatedAt: time.Now(), ID: strings.Repeat("f", 32)})
	for _, r := range cursor {
		if r == '+' || r == '/' || r == '=' {
			t.Fatalf("cursor %q has a character that needs URL escaping", cursor)
		}
	}
}

func TestDecodeCursor_Empty(t *testing.T) {
	got, err := domain.DecodeCursor("")
	if err != nil || got != nil {
		t.Fatalf("empty cursor means first page: got %+v, %v", got, err)
	}
}

func TestDecodeCursor_Invalid(t *testing.T) {
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	id := strings.Repeat("a", 32)
	tests := map[string]string{
		"not base64":           "%%%",
		"no separator":         enc("1764705847000000" + id),
		"time is not a number": enc("yesterday:" + id),
		"negative time":        enc("-1:" + id),
		"invalid ID":           enc("1764705847000000:../secret"),
		"uppercase ID":         enc("1764705847000000:" + strings.ToUpper(id)),
	}
	for name, cursor := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := domain.DecodeCursor(cursor); !errors.Is(err, domain.ErrInvalidCursor) {
				t.Fatalf("DecodeCursor(%q) err = %v, want ErrInvalidCursor", cursor, err)
			}
		})
	}
}
