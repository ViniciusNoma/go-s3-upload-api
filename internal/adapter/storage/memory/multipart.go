package memory

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

type upload struct {
	key         string
	contentType string
	parts       map[int32][]byte
}

func etag(data []byte) string {
	sum := md5.Sum(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// find returns the upload only when the ID belongs to that key, like S3.
// Callers must hold the lock.
func (s *Storage) find(key, uploadID string) (*upload, error) {
	u, ok := s.uploads[uploadID]
	if !ok || u.key != key {
		return nil, domain.ErrUploadNotFound
	}
	return u, nil
}

func (s *Storage) CreateMultipart(_ context.Context, key, contentType string) (string, error) {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	uploadID := hex.EncodeToString(id)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploads[uploadID] = &upload{key: key, contentType: contentType, parts: map[int32][]byte{}}
	return uploadID, nil
}

// UploadPart stores a part directly. It stands in for the client's PUT to a
// presigned URL, which has no in-memory equivalent.
func (s *Storage) UploadPart(key, uploadID string, partNumber int32, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, err := s.find(key, uploadID)
	if err != nil {
		return err
	}
	u.parts[partNumber] = bytes.Clone(data)
	return nil
}

func (s *Storage) PresignUploadPart(_ context.Context, key, uploadID string, partNumber int32, ttl time.Duration) (string, error) {
	return fmt.Sprintf("memory://%s?uploadId=%s&partNumber=%d&expires=%d",
		key, uploadID, partNumber, int(ttl.Seconds())), nil
}

func (s *Storage) ListParts(_ context.Context, key, uploadID string) ([]domain.Part, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	u, err := s.find(key, uploadID)
	if err != nil {
		return nil, err
	}
	parts := make([]domain.Part, 0, len(u.parts))
	for n, data := range u.parts {
		parts = append(parts, domain.Part{Number: n, Size: int64(len(data)), ETag: etag(data)})
	}
	slices.SortFunc(parts, func(a, b domain.Part) int { return int(a.Number - b.Number) })
	return parts, nil
}

// CompleteMultipart mirrors S3: listed parts must exist with matching ETags,
// be in ascending order, and every part but the last must meet MinPartSize.
func (s *Storage) CompleteMultipart(_ context.Context, key, uploadID string, parts []domain.Part) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, err := s.find(key, uploadID)
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	for i, p := range parts {
		data, ok := u.parts[p.Number]
		if !ok || etag(data) != p.ETag {
			return fmt.Errorf("invalid part %d", p.Number)
		}
		if i > 0 && p.Number <= parts[i-1].Number {
			return fmt.Errorf("parts out of order at %d", p.Number)
		}
		if i < len(parts)-1 && len(data) < domain.MinPartSize {
			return domain.ErrPartTooSmall
		}
		buf.Write(data)
	}

	s.objects[key] = object{data: buf.Bytes(), meta: domain.File{
		Key: key, Size: int64(buf.Len()), ContentType: u.contentType, LastModified: time.Now().UTC(),
	}}
	delete(s.uploads, uploadID)
	return nil
}

func (s *Storage) AbortMultipart(_ context.Context, key, uploadID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.find(key, uploadID); err != nil {
		return err
	}
	delete(s.uploads, uploadID)
	return nil
}
