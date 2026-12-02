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

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/httpapi"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/idgen"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/metadata/memmeta"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/metadata/pgmeta"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/ratelimit/memlimit"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/ratelimit/redislimit"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/s3store"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/config"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/ratelimit"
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
	repo, closeRepo, err := newMetadata(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closeRepo()
	limiter, closeLimiter, err := newLimiter(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closeLimiter()

	// --- use cases ---
	files := usecase.NewFiles(store, repo, idgen.Random{}, usecase.Options{
		Policy: domain.UploadPolicy{
			MaxBytes:            cfg.MaxUploadBytes,
			AllowedContentTypes: cfg.AllowedContentTypes,
		},
		PresignTTL: cfg.PresignTTL,
		Log:        logger,
	})
	uploads := usecase.NewMultipart(store, store, repo, idgen.Random{}, usecase.MultipartOptions{
		Policy: domain.UploadPolicy{
			MaxBytes:            cfg.MultipartMaxBytes,
			AllowedContentTypes: cfg.AllowedContentTypes,
		},
		PresignTTL: cfg.PresignTTL,
		Log:        logger,
	})

	// --- background work ---
	if cfg.ReconcileInterval > 0 {
		reconciler := usecase.NewReconciler(store, store, repo, usecase.ReconcileOptions{
			StaleAfter: cfg.ReconcileStaleAfter,
			// Same horizon as the bucket lifecycle rule for unfinished uploads.
			AbandonAfter: time.Duration(cfg.MultipartAbortAfterDays) * 24 * time.Hour,
			Log:          logger,
		})
		go reconciler.Run(ctx, cfg.ReconcileInterval) // stops with ctx on shutdown
	} else {
		logger.Warn("reconciler is off: interrupted writes are not repaired")
	}

	// --- driving (inbound) adapter ---
	srv := &http.Server{
		Addr: ":" + cfg.Port,
		Handler: httpapi.NewRouter(files, uploads, logger, cfg.MaxUploadBytes,
			httpapi.RateLimit{Limiter: limiter, Policies: rateLimitPolicies(cfg)}),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       time.Minute,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("server listening", "addr", srv.Addr, "storage", cfg.StorageDriver, "metadata", cfg.MetadataDriver, "rate_limit", cfg.RateLimitDriver)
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
		if err := retry(ctx, logger, "storage", store.EnsureBucket); err != nil {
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

// newMetadata picks where file records live from METADATA_DRIVER. For
// Postgres it connects, waits for the database and applies the embedded
// migrations (safe with several instances starting at once).
func newMetadata(ctx context.Context, cfg config.Config, logger *slog.Logger) (usecase.FileRepository, func(), error) {
	noop := func() {}
	switch cfg.MetadataDriver {
	case config.MetadataMemory:
		logger.Warn("using in-memory metadata: file records are lost on restart")
		return memmeta.New(time.Now), noop, nil

	case config.MetadataPostgres:
		pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
		if err != nil {
			return nil, noop, fmt.Errorf("postgres config: %w", err)
		}
		if err := retry(ctx, logger, "postgres", pool.Ping); err != nil {
			pool.Close()
			return nil, noop, fmt.Errorf("connect to postgres: %w", err)
		}
		if err := pgmeta.Migrate(ctx, pool); err != nil {
			pool.Close()
			return nil, noop, fmt.Errorf("migrate: %w", err)
		}
		return pgmeta.New(pool, time.Now), pool.Close, nil

	default:
		return nil, noop, fmt.Errorf("unknown metadata driver %q", cfg.MetadataDriver)
	}
}

// retry gives a dependency a few seconds to come up: under compose the
// storage and the database may not accept requests right away.
func retry(ctx context.Context, logger *slog.Logger, what string, fn func(context.Context) error) error {
	var err error
	for attempt := 1; attempt <= 10; attempt++ {
		if err = fn(ctx); err == nil {
			return nil
		}
		logger.Warn(what+" not ready, retrying", "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return err
}

// newLimiter picks the rate limiter from RATE_LIMIT_DRIVER. It returns a nil
// limiter when rate limiting is off, and a close function to call on exit.
func newLimiter(ctx context.Context, cfg config.Config, logger *slog.Logger) (ratelimit.Limiter, func(), error) {
	noop := func() {}
	switch cfg.RateLimitDriver {
	case config.RateLimitOff:
		logger.Warn("rate limiting is off")
		return nil, noop, nil

	case config.RateLimitMemory:
		return memlimit.New(time.Now), noop, nil

	case config.RateLimitRedis:
		l, err := redislimit.New(redislimit.Options{URL: cfg.RedisURL, Prefix: "ratelimit:"})
		if err != nil {
			return nil, noop, err
		}
		// Not fatal: the middleware fails open, so the API serves requests
		// while Redis is unavailable and limits again once it is back.
		if err := l.Ping(ctx); err != nil {
			logger.Warn("redis unreachable at startup; rate limiting fails open until it is back", "err", err)
		}
		return l, func() { _ = l.Close() }, nil

	default:
		return nil, noop, fmt.Errorf("unknown rate limit driver %q", cfg.RateLimitDriver)
	}
}

// rateLimitPolicies maps the configured limits to the limited routes.
func rateLimitPolicies(cfg config.Config) map[httpapi.Route]ratelimit.Policy {
	p := func(n int) ratelimit.Policy { return ratelimit.Policy{Limit: n, Window: cfg.RateLimitWindow} }
	return map[httpapi.Route]ratelimit.Policy{
		httpapi.RouteUpload:         p(cfg.RateLimits.Upload),
		httpapi.RouteStartMultipart: p(cfg.RateLimits.StartMultipart),
		httpapi.RoutePartURLs:       p(cfg.RateLimits.PartURLs),
		httpapi.RouteDownloadURL:    p(cfg.RateLimits.DownloadURL),
	}
}
