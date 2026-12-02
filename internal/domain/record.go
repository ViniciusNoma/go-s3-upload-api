package domain

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Status is where a file is in its lifecycle. The metadata row is written
// before the object, so every object in the storage has a row, and a row
// that never reaches StatusReady shows a write that did not finish.
//
//	pending ──▶ uploading ──▶ ready ──▶ deleted
//	   │  │          │
//	   │  └──────────┼──▶ ready (simple upload, no multipart step)
//	   └─────────────┴──▶ failed
type Status string

const (
	StatusPending   Status = "pending"   // row written, object not stored yet
	StatusUploading Status = "uploading" // multipart upload open, parts arriving
	StatusReady     Status = "ready"     // object stored and verified
	StatusFailed    Status = "failed"    // object never stored (or discarded)
	StatusDeleted   Status = "deleted"   // soft deleted; the object is removed
)

var (
	ErrInvalidStatus     = errors.New("invalid file status")
	ErrInvalidTransition = errors.New("invalid file status transition")
	// ErrStatusConflict means the file is no longer in the expected status:
	// another request moved it first.
	ErrStatusConflict = errors.New("file status changed concurrently")
	// ErrFileExists means a file with the same ID or key already exists.
	ErrFileExists = errors.New("file already exists")
)

// transitions lists, for each status, the statuses it can move to.
var transitions = map[Status][]Status{
	StatusPending:   {StatusUploading, StatusReady, StatusFailed},
	StatusUploading: {StatusReady, StatusFailed},
	StatusReady:     {StatusDeleted},
	StatusFailed:    nil,
	StatusDeleted:   nil,
}

// Statuses returns every status, in lifecycle order.
func Statuses() []Status {
	return []Status{StatusPending, StatusUploading, StatusReady, StatusFailed, StatusDeleted}
}

func (s Status) Valid() bool {
	_, ok := transitions[s]
	return ok
}

// Final reports whether no transition leaves this status.
func (s Status) Final() bool {
	return s.Valid() && len(transitions[s]) == 0
}

// ValidateTransition checks that a file can move from one status to another.
func ValidateTransition(from, to Status) error {
	if !from.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidStatus, from)
	}
	if !to.Valid() {
		return fmt.Errorf("%w: %q", ErrInvalidStatus, to)
	}
	if !slices.Contains(transitions[from], to) {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, from, to)
	}
	return nil
}

// FileRecord is the metadata of a file, kept apart from the object itself.
// ID is the public identifier; Key is where the object lives in the storage.
type FileRecord struct {
	ID           string
	Key          string
	OriginalName string // as sent by the client; never used to build the key
	ContentType  string
	Size         int64 // 0 while unknown (multipart without a declared size)
	Status       Status
	UploadID     string // multipart upload ID; empty for simple uploads
	CreatedAt    time.Time
	UpdatedAt    time.Time
	DeletedAt    time.Time // zero unless Status is StatusDeleted
	// PurgedAt is when the storage was cleaned for a failed or deleted file
	// (object removed, multipart upload aborted); zero while that is pending.
	PurgedAt time.Time
}

// ErrInvalidID means a public file ID is malformed.
var ErrInvalidID = errors.New("invalid file id")

// validID matches the IDs idgen produces: 128 random bits as lowercase hex.
var validID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ValidateID checks a public file ID before it reaches any query.
func ValidateID(id string) error {
	if !validID.MatchString(id) {
		return ErrInvalidID
	}
	return nil
}

// MaxNameBytes caps the stored original name (the usual file system limit).
const MaxNameBytes = 255

// SanitizeName turns the file name a client sent into something safe to store
// and echo back (JSON, Content-Disposition): the base name only, valid UTF-8,
// no control characters or double quotes, at most MaxNameBytes. It is only
// ever displayed; object keys are built from the server ID, never from it.
// Names that end up empty or are "." / ".." become "".
func SanitizeName(name string) string {
	name = strings.ToValidUTF8(name, "\uFFFD")
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '"' {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	for len(name) > MaxNameBytes {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	name = strings.TrimSpace(name)
	if name == "." || name == ".." {
		return ""
	}
	return name
}
