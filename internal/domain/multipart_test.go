package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

func TestValidatePartNumbers(t *testing.T) {
	tests := []struct {
		name    string
		numbers []int32
		wantErr error
	}{
		{"single part", []int32{1}, nil},
		{"several parts in any order", []int32{3, 1, 2}, nil},
		{"highest allowed part", []int32{domain.MaxPartNumber}, nil},
		{"empty list", nil, domain.ErrInvalidPartNumber},
		{"zero", []int32{0}, domain.ErrInvalidPartNumber},
		{"negative", []int32{-1}, domain.ErrInvalidPartNumber},
		{"above the S3 limit", []int32{domain.MaxPartNumber + 1}, domain.ErrInvalidPartNumber},
		{"duplicated", []int32{1, 2, 1}, domain.ErrInvalidPartNumber},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := domain.ValidatePartNumbers(tt.numbers); !errors.Is(err, tt.wantErr) {
				t.Fatalf("ValidatePartNumbers(%v) = %v, want %v", tt.numbers, err, tt.wantErr)
			}
		})
	}
}

func TestValidatePartNumbers_RejectsTooManyPerRequest(t *testing.T) {
	numbers := make([]int32, domain.MaxPartURLsPerRequest+1)
	for i := range numbers {
		numbers[i] = int32(i + 1)
	}
	if err := domain.ValidatePartNumbers(numbers); !errors.Is(err, domain.ErrInvalidPartNumber) {
		t.Fatalf("err = %v, want ErrInvalidPartNumber", err)
	}
}

func part(n int32, size int64) domain.Part {
	return domain.Part{Number: n, Size: size, ETag: "etag"}
}

const mb = 1 << 20

func TestValidateCompleteParts(t *testing.T) {
	big := int64(domain.MinPartSize)

	tests := []struct {
		name     string
		parts    []domain.Part
		total    int
		wantSize int64
		wantErr  error
	}{
		{"single small part (last part has no minimum)", []domain.Part{part(1, 10)}, 1, 10, nil},
		{"contiguous parts, last one small", []domain.Part{part(1, big), part(2, big), part(3, 1*mb)}, 3, 2*big + mb, nil},
		{"parts listed out of order", []domain.Part{part(2, 1*mb), part(1, big)}, 2, big + mb, nil},
		{"count matches but there is a gap (1, 2, 4 for total 3)",
			[]domain.Part{part(1, big), part(2, big), part(4, mb)}, 3, 0, domain.ErrMissingParts},
		{"fewer parts than declared", []domain.Part{part(1, big)}, 2, 0, domain.ErrMissingParts},
		{"more parts than declared", []domain.Part{part(1, big), part(2, mb)}, 1, 0, domain.ErrMissingParts},
		{"no parts uploaded", nil, 1, 0, domain.ErrMissingParts},
		{"non-last part below 5 MiB", []domain.Part{part(1, big-1), part(2, mb)}, 2, 0, domain.ErrPartTooSmall},
		{"total parts below 1", []domain.Part{part(1, 10)}, 0, 0, domain.ErrInvalidPartNumber},
		{"total parts above the S3 limit", []domain.Part{part(1, 10)}, domain.MaxPartNumber + 1, 0, domain.ErrInvalidPartNumber},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			size, err := domain.ValidateCompleteParts(tt.parts, tt.total)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if err == nil && size != tt.wantSize {
				t.Errorf("size = %d, want %d", size, tt.wantSize)
			}
		})
	}
}

func TestValidateCompleteParts_DoesNotReorderCallerSlice(t *testing.T) {
	parts := []domain.Part{part(2, mb), part(1, domain.MinPartSize)}
	if _, err := domain.ValidateCompleteParts(parts, 2); err != nil {
		t.Fatal(err)
	}
	if parts[0].Number != 2 {
		t.Errorf("caller slice was reordered")
	}
}

func TestValidateUploadID(t *testing.T) {
	tests := []struct {
		id      string
		wantErr error
	}{
		{"2~abcDEF123.-_xyz", nil},
		{"", domain.ErrInvalidUploadID},
		{"has space", domain.ErrInvalidUploadID},
		{"line\nbreak", domain.ErrInvalidUploadID},
		{strings.Repeat("a", 1025), domain.ErrInvalidUploadID},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			if err := domain.ValidateUploadID(tt.id); !errors.Is(err, tt.wantErr) {
				t.Fatalf("ValidateUploadID(%q) = %v, want %v", tt.id, err, tt.wantErr)
			}
		})
	}
}

func TestUploadPolicy_AllowsContentType(t *testing.T) {
	p := domain.UploadPolicy{AllowedContentTypes: []string{"application/pdf"}}
	if !p.AllowsContentType("Application/PDF; x=y") {
		t.Error("normalized allowed type was rejected")
	}
	if p.AllowsContentType("text/html") {
		t.Error("disallowed type was accepted")
	}
}
