package domain_test

import (
	"errors"
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

func TestPlanParts(t *testing.T) {
	const mib = int64(1 << 20)
	const gib = 1024 * mib
	maxBytes := 200 * gib

	tests := []struct {
		name      string
		size      int64
		wantSize  int64
		wantCount int
		wantErr   error
	}{
		{"unknown size: minimum part size, count unknown", 0, domain.MinPartSize, 0, nil},
		{"tiny file: one part", 1, domain.MinPartSize, 1, nil},
		{"12 MiB: three 5 MiB parts (last one smaller)", 12 * mib, domain.MinPartSize, 3, nil},
		{"exactly 10000 minimum parts", 10000 * domain.MinPartSize, domain.MinPartSize, 10000, nil},
		// 100 GiB / 10000 parts = 10.24 MiB, rounded up to whole MiB.
		{"100 GiB: parts grow to stay within 10000", 100 * gib, 11 * mib, 9310, nil},
		{"above the limit is rejected up front", maxBytes + 1, 0, 0, domain.ErrFileTooLarge},
		{"negative size is invalid", -1, 0, 0, domain.ErrInvalidSize},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := domain.PlanParts(tt.size, maxBytes)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("PlanParts(%d) err = %v, want %v", tt.size, err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if plan.PartSize != tt.wantSize || plan.PartCount != tt.wantCount {
				t.Fatalf("PlanParts(%d) = %+v, want size %d count %d", tt.size, plan, tt.wantSize, tt.wantCount)
			}
			if plan.PartCount > domain.MaxPartNumber {
				t.Fatalf("plan exceeds %d parts", domain.MaxPartNumber)
			}
		})
	}
}
