package memmeta_test

import (
	"testing"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/metadata/memmeta"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/metadatatest"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

func TestRepository_Contract(t *testing.T) {
	metadatatest.Run(t, func(t *testing.T, clock *metadatatest.Clock) usecase.FileRepository {
		return memmeta.New(clock.Now)
	})
}
