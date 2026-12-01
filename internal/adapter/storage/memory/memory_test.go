package memory_test

import (
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/storagetest"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

func TestMemoryStorage_Contract(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) usecase.FileStorage { return memory.New() })
}

func TestMemoryStorage_MultipartContract(t *testing.T) {
	storagetest.RunMultipart(t,
		func(t *testing.T) storagetest.MultipartBackend { return memory.New() },
		func(t *testing.T, s storagetest.MultipartBackend, key, uploadID string, n int32, data []byte) {
			t.Helper()
			if err := s.(*memory.Storage).UploadPart(key, uploadID, n, data); err != nil {
				t.Fatalf("UploadPart: %v", err)
			}
		})
}
