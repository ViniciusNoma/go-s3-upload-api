// Composition root: the only place that knows every layer and wires them together.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/httpapi"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/idgen"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/s3store"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/config"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// --- driven (outbound) adapters ---
	store, err := newStorage(ctx, cfg, logger)
	if err != nil {
		return err
	}

	// --- use cases ---
	files := usecase.NewFiles(store, idgen.Random{}, usecase.Options{
		Policy: domain.UploadPolicy{
			MaxBytes:            cfg.MaxUploadBytes,
			AllowedContentTypes: cfg.AllowedContentTypes,
		},
		PresignTTL: cfg.PresignTTL,
	})
	uploads := usecase.NewMultipart(store, store, idgen.Random{}, usecase.MultipartOptions{
		Policy: domain.UploadPolicy{
			MaxBytes:            cfg.MultipartMaxBytes,
			AllowedContentTypes: cfg.AllowedContentTypes,
		},
		PresignTTL: cfg.PresignTTL,
	})

	// --- driving (inbound) adapter ---
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           httpapi.NewRouter(files, uploads, logger, cfg.MaxUploadBytes),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       time.Minute,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("server listening", "addr", srv.Addr, "storage", cfg.StorageDriver)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	// Graceful shutdown: stop accepting connections and wait for in-flight requests.
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// storage is what every driver must offer: simple and multipart uploads.
type storage interface {
	usecase.FileStorage
	usecase.MultipartStorage
}

// newStorage picks the storage implementation from STORAGE_DRIVER.
// Adding a provider means a new adapter (verified by internal/storagetest)
// plus one case here; the core and the HTTP layer stay untouched.
func newStorage(ctx context.Context, cfg config.Config, logger *slog.Logger) (storage, error) {
	switch cfg.StorageDriver {
	case config.DriverMemory:
		logger.Warn("using in-memory storage: files are lost on restart and presigned URLs are not downloadable")
		return memory.New(), nil

	case config.DriverS3:
		store, err := s3store.New(ctx, s3store.Options{
			Region:         cfg.S3Region,
			Bucket:         cfg.S3Bucket,
			Endpoint:       cfg.S3Endpoint,
			PublicEndpoint: cfg.S3PublicEndpoint,
			AccessKey:      cfg.S3AccessKey,
			SecretKey:      cfg.S3SecretKey,
			UsePathStyle:   cfg.S3UsePathStyle,
		})
		if err != nil {
			return nil, err
		}
		if err := ensureBucketWithRetry(ctx, store, logger); err != nil {
			return nil, err
		}
		// Not fatal: some S3-compatible servers lack lifecycle support, and
		// uploads still work; abandoned parts just are not cleaned up.
		if err := store.ConfigureAbortIncompleteUploads(ctx, cfg.MultipartAbortAfterDays); err != nil {
			logger.Warn("could not configure cleanup of abandoned multipart uploads", "err", err)
		}
		return store, nil

	default:
		return nil, fmt.Errorf("unknown storage driver %q", cfg.StorageDriver)
	}
}

// Under compose the storage may take a few seconds to accept requests.
func ensureBucketWithRetry(ctx context.Context, store *s3store.Storage, logger *slog.Logger) error {
	var err error
	for attempt := 1; attempt <= 10; attempt++ {
		if err = store.EnsureBucket(ctx); err == nil {
			return nil
		}
		logger.Warn("storage not ready, retrying", "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return err
}
