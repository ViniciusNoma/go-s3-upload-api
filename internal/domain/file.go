// Package domain holds the entities and pure business rules (no I/O).
package domain

import (
	"errors"
	"path"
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
	if !slices.Contains(p.AllowedContentTypes, NormalizeContentType(contentType)) {
		return ErrContentTypeNotAllowed
	}
	return nil
}

// NormalizeContentType strips parameters and lowercases the media type:
// "IMAGE/PNG; charset=binary" -> "image/png".
func NormalizeContentType(ct string) string {
	ct, _, _ = strings.Cut(ct, ";")
	return strings.ToLower(strings.TrimSpace(ct))
}

const (
	maxKeyLen = 256
	maxExtLen = 10
)

var (
	validKey   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	nonAlnumRe = regexp.MustCompile(`[^a-z0-9]`)
)

// NewKey builds the object key from a server-generated ID and the extension
// of the original file name. The client-supplied name never becomes the key,
// which prevents path traversal and collisions.
func NewKey(id, originalName string) string {
	ext := strings.ToLower(path.Ext(path.Base(originalName)))
	ext = nonAlnumRe.ReplaceAllString(ext, "")
	if ext == "" || len(ext) > maxExtLen {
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
