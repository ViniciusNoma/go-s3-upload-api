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
		name         string
		id           string
		originalName string
		want         string
	}{
		{"keeps the extension", "abc123", "photo.png", "abc123.png"},
		{"lowercases the extension", "abc123", "PHOTO.JPG", "abc123.jpg"},
		{"no extension", "abc123", "README", "abc123"},
		{"ignores directories in the name", "abc123", "../../etc/passwd", "abc123"},
		{"strips odd characters from the extension", "abc123", "x.p$n%g", "abc123.png"},
		{"drops overly long extensions", "abc123", "a." + strings.Repeat("x", 20), "abc123"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := domain.NewKey(tt.id, tt.originalName)
			if got != tt.want {
				t.Fatalf("NewKey(%q, %q) = %q, want %q", tt.id, tt.originalName, got, tt.want)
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
