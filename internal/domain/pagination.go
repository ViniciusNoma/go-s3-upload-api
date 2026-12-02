package domain

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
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

// Cursor points at the last file of a page. Files are listed newest first,
// ties broken by ID, so the next page starts right after (CreatedAt, ID).
type Cursor struct {
	CreatedAt time.Time
	ID        string
}

// EncodeCursor turns a cursor into an opaque, URL-safe string. Clients must
// treat it as opaque, which leaves the encoding free to change.
func EncodeCursor(c Cursor) string {
	raw := strconv.FormatInt(c.CreatedAt.UnixMicro(), 10) + ":" + c.ID
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeCursor returns where the next page starts; nil for an empty cursor
// (the first page). Anything that does not decode to a valid time and ID is
// rejected, so a crafted cursor cannot reach the query as arbitrary input.
func DecodeCursor(cursor string) (*Cursor, error) {
	if cursor == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, ErrInvalidCursor
	}
	micros, id, ok := strings.Cut(string(raw), ":")
	if !ok || ValidateID(id) != nil {
		return nil, ErrInvalidCursor
	}
	us, err := strconv.ParseInt(micros, 10, 64)
	if err != nil || us < 0 {
		return nil, ErrInvalidCursor
	}
	return &Cursor{CreatedAt: time.UnixMicro(us).UTC(), ID: id}, nil
}
