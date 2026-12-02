package domain_test

import (
	"encoding/base64"
	"errors"
	"testing"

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
	key := "3ec50658d24d9953662f78b15af7482c.pdf"

	cursor := domain.EncodeCursor(key)
	if cursor == key {
		t.Fatal("cursor must be opaque, not the raw key")
	}
	got, err := domain.DecodeCursor(cursor)
	if err != nil || got != key {
		t.Fatalf("DecodeCursor(EncodeCursor(%q)) = %q, %v", key, got, err)
	}
}

func TestCursor_IsURLSafe(t *testing.T) {
	cursor := domain.EncodeCursor("a.b-c_d")
	for _, r := range cursor {
		if r == '+' || r == '/' || r == '=' {
			t.Fatalf("cursor %q has a character that needs URL escaping", cursor)
		}
	}
}

func TestDecodeCursor_Empty(t *testing.T) {
	got, err := domain.DecodeCursor("")
	if err != nil || got != "" {
		t.Fatalf("empty cursor means first page: got %q, %v", got, err)
	}
}

func TestDecodeCursor_Invalid(t *testing.T) {
	enc := base64.RawURLEncoding.EncodeToString
	tests := map[string]string{
		"not base64":                 "%%%",
		"decodes to an invalid key":  enc([]byte("../secret")),
		"decodes to a key with path": enc([]byte("dir/file.png")),
	}
	for name, cursor := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := domain.DecodeCursor(cursor); !errors.Is(err, domain.ErrInvalidCursor) {
				t.Fatalf("DecodeCursor(%q) err = %v, want ErrInvalidCursor", cursor, err)
			}
		})
	}
}
