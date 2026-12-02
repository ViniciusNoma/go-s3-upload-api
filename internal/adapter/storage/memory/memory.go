// Package memory implements usecase.FileStorage in memory.
// It is used as a fake in tests and is verified by the same contract suite as S3.
package memory

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

type object struct {
	data []byte
	meta domain.File
}

type Storage struct {
	mu      sync.RWMutex
	objects map[string]object
	uploads map[string]*upload // by upload ID
}

func New() *Storage {
	return &Storage{objects: map[string]object{}, uploads: map[string]*upload{}}
}

func (s *Storage) Put(_ context.Context, key string, body io.Reader, size int64, contentType string) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("size mismatch: declared %d, got %d", size, len(data))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = object{data: data, meta: domain.File{
		Key: key, Size: size, ContentType: contentType, LastModified: time.Now().UTC(),
	}}
	return nil
}

func (s *Storage) Get(ctx context.Context, key string) (io.ReadCloser, domain.File, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	o, ok := s.objects[key]
	if !ok {
		return nil, domain.File{}, domain.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(o.data)), o.meta, nil
}

func (s *Storage) Stat(_ context.Context, key string) (domain.File, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	o, ok := s.objects[key]
	if !ok {
		return domain.File{}, domain.ErrNotFound
	}
	return o.meta, nil
}

func (s *Storage) List(_ context.Context, opts usecase.ListOptions) (usecase.ListPage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	matching := []domain.File{}
	for k, o := range s.objects {
		if strings.HasPrefix(k, opts.Prefix) && k > opts.After {
			matching = append(matching, o.meta)
		}
	}
	slices.SortFunc(matching, func(a, b domain.File) int { return strings.Compare(a.Key, b.Key) })
	if len(matching) > opts.Limit {
		return usecase.ListPage{Files: matching[:opts.Limit], More: true}, nil
	}
	return usecase.ListPage{Files: matching}, nil
}

func (s *Storage) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

func (s *Storage) PresignGet(_ context.Context, key string, ttl time.Duration) (string, error) {
	return fmt.Sprintf("memory://%s?expires=%d", key, int(ttl.Seconds())), nil
}
