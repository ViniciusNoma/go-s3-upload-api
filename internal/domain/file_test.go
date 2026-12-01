package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

func TestUploadPolicy_Validate(t *testing.T) {
	policy := domain.UploadPolicy{
		MaxBytes:            10 << 20,
		AllowedContentTypes: []string{"image/png", "application/pdf"},
	}

	tests := []struct {
		name        string
		size        int64
		contentType string
		wantErr     error
	}{
		{"valid file", 5 << 20, "image/png", nil},
		{"exactly at the limit", 10 << 20, "application/pdf", nil},
		{"over the limit", 10<<20 + 1, "image/png", domain.ErrFileTooLarge},
		{"empty file", 0, "image/png", domain.ErrEmptyFile},
		{"content type not allowed", 1024, "text/html", domain.ErrContentTypeNotAllowed},
		{"content type parameters are ignored", 1024, "image/png; charset=binary", nil},
		{"content type is case-insensitive", 1024, "IMAGE/PNG", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := policy.Validate(tt.size, tt.contentType)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Validate(%d, %q) = %v, want %v", tt.size, tt.contentType, err, tt.wantErr)
			}
		})
	}
}

func TestNewKey(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		want        string
	}{
		{"png", "image/png", "abc123.png"},
		{"jpeg uses the canonical .jpg", "image/jpeg", "abc123.jpg"},
		{"gif", "image/gif", "abc123.gif"},
		{"webp", "image/webp", "abc123.webp"},
		{"pdf", "application/pdf", "abc123.pdf"},
		{"plain text", "text/plain", "abc123.txt"},
		{"content type is normalized first", "TEXT/PLAIN; charset=utf-8", "abc123.txt"},
		{"unknown type gets no extension", "application/zip", "abc123"},
		{"empty type gets no extension", "", "abc123"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := domain.NewKey("abc123", tt.contentType)
			if got != tt.want {
				t.Fatalf("NewKey(abc123, %q) = %q, want %q", tt.contentType, got, tt.want)
			}
			if err := domain.ValidateKey(got); err != nil {
				t.Fatalf("NewKey produced an invalid key %q: %v", got, err)
			}
		})
	}
}

func TestValidateKey(t *testing.T) {
	tests := []struct {
		key     string
		wantErr error
	}{
		{"abc123.png", nil},
		{"a-b_c.d", nil},
		{"", domain.ErrInvalidKey},
		{"..", domain.ErrInvalidKey},
		{"../secret", domain.ErrInvalidKey},
		{"dir/file.png", domain.ErrInvalidKey},
		{"file name.png", domain.ErrInvalidKey},
		{strings.Repeat("a", 257), domain.ErrInvalidKey},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			if err := domain.ValidateKey(tt.key); !errors.Is(err, tt.wantErr) {
				t.Fatalf("ValidateKey(%q) = %v, want %v", tt.key, err, tt.wantErr)
			}
		})
	}
}
