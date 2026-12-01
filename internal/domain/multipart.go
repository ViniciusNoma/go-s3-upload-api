package domain

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// S3 multipart limits (the same for AWS and S3-compatible servers).
const (
	// MinPartSize is the minimum size of every part except the last one.
	MinPartSize = 5 << 20
	// MaxPartNumber is the highest part number S3 accepts.
	MaxPartNumber = 10000
	// MaxPartURLsPerRequest caps how many presigned part URLs one request can ask for.
	MaxPartURLsPerRequest = 1000
)

var (
	ErrInvalidPartNumber = errors.New("invalid part number")
	ErrInvalidUploadID   = errors.New("invalid upload id")
	ErrUploadNotFound    = errors.New("multipart upload not found")
	// ErrMissingParts means the uploaded parts are not exactly 1..totalParts.
	ErrMissingParts = errors.New("uploaded parts do not match the declared total")
	// ErrPartTooSmall means a part other than the last is below MinPartSize.
	ErrPartTooSmall = errors.New("part too small: every part but the last must be at least 5 MiB")
	// ErrContentTypeMismatch means the assembled file does not match the declared type.
	ErrContentTypeMismatch = errors.New("file content does not match the declared content type")
)

// Part is an uploaded part of a multipart upload.
type Part struct {
	Number int32  `json:"partNumber"`
	Size   int64  `json:"size"`
	ETag   string `json:"etag"`
}

// ValidatePartNumbers checks part numbers requested for presigned URLs:
// integers in 1..MaxPartNumber, no duplicates, at most MaxPartURLsPerRequest.
func ValidatePartNumbers(numbers []int32) error {
	if len(numbers) == 0 || len(numbers) > MaxPartURLsPerRequest {
		return fmt.Errorf("%w: between 1 and %d part numbers per request", ErrInvalidPartNumber, MaxPartURLsPerRequest)
	}
	seen := make(map[int32]bool, len(numbers))
	for _, n := range numbers {
		if n < 1 || n > MaxPartNumber {
			return fmt.Errorf("%w: %d is outside 1..%d", ErrInvalidPartNumber, n, MaxPartNumber)
		}
		if seen[n] {
			return fmt.Errorf("%w: %d is duplicated", ErrInvalidPartNumber, n)
		}
		seen[n] = true
	}
	return nil
}

// ValidateCompleteParts checks that the uploaded parts are exactly 1..totalParts
// and that every part but the last meets MinPartSize. It returns the total size.
//
// Checking only the count is not enough: S3 accepts non-contiguous part numbers,
// so parts 1, 2 and 4 with totalParts 3 would silently assemble a file missing
// the bytes of part 3.
func ValidateCompleteParts(parts []Part, totalParts int) (int64, error) {
	if totalParts < 1 || totalParts > MaxPartNumber {
		return 0, fmt.Errorf("%w: total parts must be between 1 and %d", ErrInvalidPartNumber, MaxPartNumber)
	}
	if len(parts) != totalParts {
		return 0, fmt.Errorf("%w: %d uploaded, %d declared", ErrMissingParts, len(parts), totalParts)
	}

	sorted := slices.Clone(parts)
	slices.SortFunc(sorted, func(a, b Part) int { return int(a.Number - b.Number) })

	var total int64
	for i, p := range sorted {
		if want := int32(i + 1); p.Number != want {
			return 0, fmt.Errorf("%w: part %d is missing", ErrMissingParts, want)
		}
		if i < len(sorted)-1 && p.Size < MinPartSize {
			return 0, fmt.Errorf("%w (part %d has %d bytes)", ErrPartTooSmall, p.Number, p.Size)
		}
		total += p.Size
	}
	return total, nil
}

const maxUploadIDLen = 1024

// Printable ASCII without spaces. Length is checked separately: RE2 caps
// repetition counts at 1000.
var validUploadID = regexp.MustCompile(`^[\x21-\x7E]+$`)

// ValidateUploadID accepts the opaque ID returned by the storage: 1 to 1024
// printable ASCII characters without spaces.
func ValidateUploadID(id string) error {
	if len(id) > maxUploadIDLen || !validUploadID.MatchString(id) {
		return ErrInvalidUploadID
	}
	return nil
}
