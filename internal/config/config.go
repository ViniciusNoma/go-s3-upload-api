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

type Config struct {
	Port          string
	StorageDriver string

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

	if cfg.PresignTTL, err = time.ParseDuration(getEnv("PRESIGN_TTL", "15m")); err != nil || cfg.PresignTTL <= 0 {
		return cfg, fmt.Errorf("invalid PRESIGN_TTL (e.g. 15m, 1h)")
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
