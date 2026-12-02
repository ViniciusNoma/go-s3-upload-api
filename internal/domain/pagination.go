package domain

import (
	"encoding/base64"
	"errors"
	"fmt"
)

const (
	// DefaultPageSize is used when the client does not ask for a size.
	DefaultPageSize = 50
	// MaxPageSize matches the most objects S3 returns in one listing call.
	MaxPageSize = 1000
)

var (
	ErrInvalidPageSize = fmt.Errorf("invalid page size: must be between 1 and %d", MaxPageSize)
	ErrInvalidCursor   = errors.New("invalid cursor")
)

// PageSize resolves the requested page size: 0 means "not provided" and
// becomes DefaultPageSize; anything outside 1..MaxPageSize is rejected.
func PageSize(n int) (int, error) {
	switch {
	case n == 0:
		return DefaultPageSize, nil
	case n < 0 || n > MaxPageSize:
		return 0, ErrInvalidPageSize
	default:
		return n, nil
	}
}

// EncodeCursor turns the last key of a page into an opaque, URL-safe cursor.
// Clients must treat it as opaque, which leaves the encoding free to change.
func EncodeCursor(lastKey string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(lastKey))
}

// DecodeCursor returns the key to list after. An empty cursor means the
// first page. A cursor that does not decode to a valid key is rejected, so
// clients cannot use it to reach arbitrary storage paths.
func DecodeCursor(cursor string) (string, error) {
	if cursor == "" {
		return "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", ErrInvalidCursor
	}
	key := string(raw)
	if ValidateKey(key) != nil {
		return "", ErrInvalidCursor
	}
	return key, nil
}
