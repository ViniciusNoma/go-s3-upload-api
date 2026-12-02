package domain

import "errors"

var ErrInvalidSize = errors.New("invalid size: must not be negative")

const mib = int64(1 << 20)

// PartPlan tells a client how to split a file: parts of PartSize bytes (the
// last one may be smaller), PartCount of them. PartCount is 0 when the size
// is unknown.
type PartPlan struct {
	PartSize  int64
	PartCount int
}

// PlanParts picks the smallest part size, in whole MiB and at least
// MinPartSize, that fits the file in MaxPartNumber parts. A size of 0 means
// "unknown". Sizes above maxBytes are rejected here, before any byte is sent;
// Complete still checks the real size, since clients can lie.
func PlanParts(size, maxBytes int64) (PartPlan, error) {
	switch {
	case size < 0:
		return PartPlan{}, ErrInvalidSize
	case size > maxBytes:
		return PartPlan{}, ErrFileTooLarge
	case size == 0:
		return PartPlan{PartSize: MinPartSize}, nil
	}

	partSize := ceilDiv(size, MaxPartNumber)
	partSize = ceilDiv(partSize, mib) * mib
	partSize = max(partSize, MinPartSize)
	return PartPlan{PartSize: partSize, PartCount: int(ceilDiv(size, partSize))}, nil
}

func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }
