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
