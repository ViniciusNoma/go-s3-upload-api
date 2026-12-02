// Package config loads the application configuration from environment variables.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Storage drivers selectable via STORAGE_DRIVER.
const (
	DriverS3     = "s3"     // AWS S3 or any S3-compatible server
	DriverMemory = "memory" // in-process storage: no Docker needed, data is lost on restart
)

// Metadata drivers selectable via METADATA_DRIVER.
const (
	MetadataPostgres = "postgres"
	MetadataMemory   = "memory" // in-process: no Docker needed, metadata is lost on restart
)

type Config struct {
	Port          string
	StorageDriver string

	MetadataDriver string // postgres | memory; defaults to memory only with memory storage
	DatabaseURL    string // required when MetadataDriver is postgres

	ReconcileInterval   time.Duration // how often the reconciler runs; 0 = off
	ReconcileStaleAfter time.Duration // rows untouched this long are reconciled

	S3Region         string
	S3Bucket         string
	S3Endpoint       string // empty = real AWS; set = RustFS/MinIO/LocalStack
	S3PublicEndpoint string // endpoint used in presigned URLs (reachable by clients)
	S3AccessKey      string
	S3SecretKey      string
	S3UsePathStyle   bool

	MaxUploadBytes      int64
	AllowedContentTypes []string
	PresignTTL          time.Duration

	MultipartMaxBytes       int64 // limit for files assembled from parts
	MultipartAbortAfterDays int32 // lifecycle: discard unfinished uploads after N days

	RateLimitDriver string        // off | memory | redis
	RedisURL        string        // required when RateLimitDriver is redis
	RateLimitWindow time.Duration // window shared by every route policy
	RateLimits      RateLimits    // requests per window, per route
}

// Rate limit drivers selectable via RATE_LIMIT_DRIVER.
const (
	RateLimitOff    = "off"
	RateLimitMemory = "memory" // per instance; fine for one instance and local runs
	RateLimitRedis  = "redis"  // shared by every instance
)

// RateLimits holds the requests allowed per window on each limited route.
type RateLimits struct {
	Upload         int // POST /files
	StartMultipart int // POST /uploads
	PartURLs       int // POST /uploads/{key}/parts/urls
	DownloadURL    int // GET /files/{key}/url
}

func Load() (Config, error) {
	cfg := Config{
		Port:             getEnv("PORT", "8080"),
		StorageDriver:    strings.ToLower(strings.TrimSpace(getEnv("STORAGE_DRIVER", DriverS3))),
		S3Region:         getEnv("S3_REGION", "us-east-1"),
		S3Bucket:         os.Getenv("S3_BUCKET"),
		S3Endpoint:       os.Getenv("S3_ENDPOINT"),
		S3PublicEndpoint: os.Getenv("S3_PUBLIC_ENDPOINT"),
		S3AccessKey:      os.Getenv("S3_ACCESS_KEY"),
		S3SecretKey:      os.Getenv("S3_SECRET_KEY"),
		AllowedContentTypes: splitCSV(getEnv("ALLOWED_CONTENT_TYPES",
			"image/png,image/jpeg,image/gif,image/webp,application/pdf,text/plain")),
	}

	var err error
	if cfg.S3UsePathStyle, err = strconv.ParseBool(getEnv("S3_USE_PATH_STYLE", "false")); err != nil {
		return cfg, fmt.Errorf("invalid S3_USE_PATH_STYLE: %w", err)
	}

	maxMB, err := strconv.ParseInt(getEnv("MAX_UPLOAD_MB", "10"), 10, 64)
	if err != nil || maxMB <= 0 {
		return cfg, fmt.Errorf("invalid MAX_UPLOAD_MB: must be a positive integer")
	}
	cfg.MaxUploadBytes = maxMB << 20

	multipartMB, err := strconv.ParseInt(getEnv("MULTIPART_MAX_MB", "5120"), 10, 64)
	if err != nil || multipartMB <= 0 {
		return cfg, fmt.Errorf("invalid MULTIPART_MAX_MB: must be a positive integer")
	}
	cfg.MultipartMaxBytes = multipartMB << 20

	abortDays, err := strconv.ParseInt(getEnv("MULTIPART_ABORT_AFTER_DAYS", "1"), 10, 32)
	if err != nil || abortDays <= 0 {
		return cfg, fmt.Errorf("invalid MULTIPART_ABORT_AFTER_DAYS: must be a positive integer")
	}
	cfg.MultipartAbortAfterDays = int32(abortDays)

	if cfg.PresignTTL, err = time.ParseDuration(getEnv("PRESIGN_TTL", "15m")); err != nil || cfg.PresignTTL <= 0 {
		return cfg, fmt.Errorf("invalid PRESIGN_TTL (e.g. 15m, 1h)")
	}

	if err := loadRateLimit(&cfg); err != nil {
		return cfg, err
	}
	if err := loadMetadata(&cfg); err != nil {
		return cfg, err
	}
	if cfg.ReconcileInterval, err = time.ParseDuration(getEnv("RECONCILE_INTERVAL", "1m")); err != nil || cfg.ReconcileInterval < 0 {
		return cfg, fmt.Errorf("invalid RECONCILE_INTERVAL (e.g. 1m, 30s; 0 turns the reconciler off)")
	}
	if cfg.ReconcileStaleAfter, err = time.ParseDuration(getEnv("RECONCILE_STALE_AFTER", "15m")); err != nil || cfg.ReconcileStaleAfter <= 0 {
		return cfg, fmt.Errorf("invalid RECONCILE_STALE_AFTER (e.g. 15m)")
	}

	switch cfg.StorageDriver {
	case DriverS3:
		if cfg.S3Bucket == "" {
			return cfg, fmt.Errorf("S3_BUCKET is required when STORAGE_DRIVER=s3")
		}
	case DriverMemory:
	default:
		return cfg, fmt.Errorf("invalid STORAGE_DRIVER %q (use %q or %q)", cfg.StorageDriver, DriverS3, DriverMemory)
	}
	if cfg.S3PublicEndpoint == "" {
		cfg.S3PublicEndpoint = cfg.S3Endpoint
	}
	return cfg, nil
}

// loadMetadata picks where file records live. The default follows the
// storage: real storage needs metadata that survives restarts, while the
// in-memory storage pairs with in-memory metadata for runs without Docker.
func loadMetadata(cfg *Config) error {
	def := MetadataPostgres
	if cfg.StorageDriver == DriverMemory {
		def = MetadataMemory
	}
	cfg.MetadataDriver = strings.ToLower(strings.TrimSpace(getEnv("METADATA_DRIVER", def)))
	cfg.DatabaseURL = os.Getenv("DATABASE_URL")

	switch cfg.MetadataDriver {
	case MetadataMemory:
	case MetadataPostgres:
		if cfg.DatabaseURL == "" {
			return fmt.Errorf("DATABASE_URL is required when METADATA_DRIVER=postgres")
		}
	default:
		return fmt.Errorf("invalid METADATA_DRIVER %q (use %q or %q)", cfg.MetadataDriver, MetadataPostgres, MetadataMemory)
	}
	return nil
}

func getEnv(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return fallback
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func loadRateLimit(cfg *Config) error {
	cfg.RateLimitDriver = strings.ToLower(strings.TrimSpace(getEnv("RATE_LIMIT_DRIVER", RateLimitMemory)))
	cfg.RedisURL = os.Getenv("REDIS_URL")

	switch cfg.RateLimitDriver {
	case RateLimitOff, RateLimitMemory:
	case RateLimitRedis:
		if cfg.RedisURL == "" {
			return fmt.Errorf("REDIS_URL is required when RATE_LIMIT_DRIVER=redis")
		}
	default:
		return fmt.Errorf("invalid RATE_LIMIT_DRIVER %q (use %q, %q or %q)", cfg.RateLimitDriver, RateLimitOff, RateLimitMemory, RateLimitRedis)
	}

	window, err := time.ParseDuration(getEnv("RATE_LIMIT_WINDOW", "1m"))
	if err != nil || window < time.Millisecond {
		return fmt.Errorf("invalid RATE_LIMIT_WINDOW (e.g. 1m, 10s)")
	}
	cfg.RateLimitWindow = window

	limits := []struct {
		env  string
		def  string
		dest *int
	}{
		{"RATE_LIMIT_UPLOAD", "30", &cfg.RateLimits.Upload},
		{"RATE_LIMIT_START_MULTIPART", "10", &cfg.RateLimits.StartMultipart},
		{"RATE_LIMIT_PART_URLS", "60", &cfg.RateLimits.PartURLs},
		{"RATE_LIMIT_DOWNLOAD_URL", "120", &cfg.RateLimits.DownloadURL},
	}
	for _, l := range limits {
		n, err := strconv.Atoi(getEnv(l.env, l.def))
		if err != nil || n < 1 {
			return fmt.Errorf("invalid %s: must be a positive integer", l.env)
		}
		*l.dest = n
	}
	return nil
}
