// Package domain holds the entities and pure business rules (no I/O).
package domain

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	ErrEmptyFile             = errors.New("file is empty")
	ErrFileTooLarge          = errors.New("file too large")
	ErrContentTypeNotAllowed = errors.New("content type not allowed")
	ErrInvalidKey            = errors.New("invalid file key")
	ErrNotFound              = errors.New("file not found")
)

// File represents a stored file.
type File struct {
	Key          string    `json:"key"`
	Size         int64     `json:"size"`
	ContentType  string    `json:"contentType,omitempty"`
	LastModified time.Time `json:"lastModified"`
}

// UploadPolicy defines what is allowed to be uploaded.
type UploadPolicy struct {
	MaxBytes            int64
	AllowedContentTypes []string
}

func (p UploadPolicy) Validate(size int64, contentType string) error {
	if size <= 0 {
		return ErrEmptyFile
	}
	if size > p.MaxBytes {
		return ErrFileTooLarge
	}
	if !p.AllowsContentType(contentType) {
		return ErrContentTypeNotAllowed
	}
	return nil
}

// AllowsContentType reports whether the (normalized) content type is allowed.
func (p UploadPolicy) AllowsContentType(contentType string) bool {
	return slices.Contains(p.AllowedContentTypes, NormalizeContentType(contentType))
}

// NormalizeContentType strips parameters and lowercases the media type:
// "IMAGE/PNG; charset=binary" -> "image/png".
func NormalizeContentType(ct string) string {
	ct, _, _ = strings.Cut(ct, ";")
	return strings.ToLower(strings.TrimSpace(ct))
}

const maxKeyLen = 256

var validKey = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// extensions maps detected content types to their canonical file extension.
// An explicit table is used instead of mime.ExtensionsByType, whose results
// depend on the host's mime database (e.g. image/jpeg may yield ".jfif").
var extensions = map[string]string{
	"image/png":       "png",
	"image/jpeg":      "jpg",
	"image/gif":       "gif",
	"image/webp":      "webp",
	"application/pdf": "pdf",
	"text/plain":      "txt",
}

// NewKey builds the object key from a server-generated ID and the extension
// of the detected content type. Nothing the client sends (file name or
// declared type) reaches the key, so the extension always matches the
// content, and path traversal or collisions are impossible.
// Types without a known extension produce a bare ID.
func NewKey(id, contentType string) string {
	ext, ok := extensions[NormalizeContentType(contentType)]
	if !ok {
		return id
	}
	return id + "." + ext
}

func ValidateKey(key string) error {
	if key == "" || len(key) > maxKeyLen || !validKey.MatchString(key) || strings.Contains(key, "..") {
		return ErrInvalidKey
	}
	return nil
}
