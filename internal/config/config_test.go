package config_test

import (
	"slices"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/config"
)

func TestLoad_Defaults(t *testing.T) {
	t.Setenv("S3_BUCKET", "uploads")
	t.Setenv("DATABASE_URL", "postgres://localhost/files")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Port != "8080" || cfg.S3Region != "us-east-1" || cfg.MaxUploadBytes != 10<<20 ||
		cfg.PresignTTL != 15*time.Minute || cfg.S3UsePathStyle {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
	if !slices.Contains(cfg.AllowedContentTypes, "image/png") {
		t.Errorf("AllowedContentTypes = %v", cfg.AllowedContentTypes)
	}
	if cfg.StorageDriver != config.DriverS3 {
		t.Errorf("StorageDriver = %q, want %q", cfg.StorageDriver, config.DriverS3)
	}
}

func TestLoad_MemoryDriverDoesNotRequireS3Settings(t *testing.T) {
	t.Setenv("STORAGE_DRIVER", "memory")
	t.Setenv("S3_BUCKET", "")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.StorageDriver != config.DriverMemory {
		t.Errorf("StorageDriver = %q, want %q", cfg.StorageDriver, config.DriverMemory)
	}
}

func TestLoad_DriverIsCaseInsensitive(t *testing.T) {
	t.Setenv("STORAGE_DRIVER", " Memory ")

	cfg, err := config.Load()
	if err != nil || cfg.StorageDriver != config.DriverMemory {
		t.Fatalf("Load = %q, %v", cfg.StorageDriver, err)
	}
}

func TestLoad_FromEnv(t *testing.T) {
	t.Setenv("S3_BUCKET", "b")
	t.Setenv("DATABASE_URL", "postgres://localhost/files")
	t.Setenv("S3_ENDPOINT", "http://rustfs:9000")
	t.Setenv("S3_USE_PATH_STYLE", "true")
	t.Setenv("MAX_UPLOAD_MB", "5")
	t.Setenv("PRESIGN_TTL", "1h")
	t.Setenv("ALLOWED_CONTENT_TYPES", " image/png , text/plain ,")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MaxUploadBytes != 5<<20 || cfg.PresignTTL != time.Hour || !cfg.S3UsePathStyle {
		t.Errorf("cfg = %+v", cfg)
	}
	if !slices.Equal(cfg.AllowedContentTypes, []string{"image/png", "text/plain"}) {
		t.Errorf("AllowedContentTypes = %q", cfg.AllowedContentTypes)
	}
	if cfg.S3PublicEndpoint != "http://rustfs:9000" {
		t.Errorf("PublicEndpoint should fall back to Endpoint, got %q", cfg.S3PublicEndpoint)
	}
}

func TestLoad_Invalid(t *testing.T) {
	tests := map[string]map[string]string{
		"missing bucket":            {"S3_BUCKET": ""},
		"missing bucket for s3":     {"STORAGE_DRIVER": "s3", "S3_BUCKET": ""},
		"unknown storage driver":    {"STORAGE_DRIVER": "ftp", "S3_BUCKET": "b"},
		"zero MAX_UPLOAD_MB":        {"S3_BUCKET": "b", "MAX_UPLOAD_MB": "0"},
		"non-numeric MAX_UPLOAD_MB": {"S3_BUCKET": "b", "MAX_UPLOAD_MB": "ten"},
		"bad PRESIGN_TTL":           {"S3_BUCKET": "b", "PRESIGN_TTL": "tomorrow"},
		"bad path style":            {"S3_BUCKET": "b", "S3_USE_PATH_STYLE": "maybe"},
	}
	for name, env := range tests {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := config.Load(); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestLoad_MultipartDefaults(t *testing.T) {
	t.Setenv("S3_BUCKET", "b")
	t.Setenv("DATABASE_URL", "postgres://localhost/files")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MultipartMaxBytes != 5<<30 {
		t.Errorf("MultipartMaxBytes = %d, want 5 GiB", cfg.MultipartMaxBytes)
	}
	if cfg.MultipartAbortAfterDays != 1 {
		t.Errorf("MultipartAbortAfterDays = %d, want 1", cfg.MultipartAbortAfterDays)
	}
}

func TestLoad_MultipartFromEnv(t *testing.T) {
	t.Setenv("S3_BUCKET", "b")
	t.Setenv("DATABASE_URL", "postgres://localhost/files")
	t.Setenv("MULTIPART_MAX_MB", "100")
	t.Setenv("MULTIPART_ABORT_AFTER_DAYS", "3")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.MultipartMaxBytes != 100<<20 || cfg.MultipartAbortAfterDays != 3 {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestLoad_MultipartInvalid(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"zero max":       {"MULTIPART_MAX_MB": "0"},
		"text max":       {"MULTIPART_MAX_MB": "big"},
		"zero abort":     {"MULTIPART_ABORT_AFTER_DAYS": "0"},
		"negative abort": {"MULTIPART_ABORT_AFTER_DAYS": "-1"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("S3_BUCKET", "b")
			t.Setenv("DATABASE_URL", "postgres://localhost/files")
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := config.Load(); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestLoad_RateLimitDefaults(t *testing.T) {
	t.Setenv("S3_BUCKET", "b")
	t.Setenv("DATABASE_URL", "postgres://localhost/files")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimitDriver != config.RateLimitMemory || cfg.RateLimitWindow != time.Minute {
		t.Errorf("driver = %q, window = %s", cfg.RateLimitDriver, cfg.RateLimitWindow)
	}
	want := config.RateLimits{Upload: 30, StartMultipart: 10, PartURLs: 60, DownloadURL: 120}
	if cfg.RateLimits != want {
		t.Errorf("limits = %+v, want %+v", cfg.RateLimits, want)
	}
}

func TestLoad_RateLimitFromEnv(t *testing.T) {
	t.Setenv("S3_BUCKET", "b")
	t.Setenv("DATABASE_URL", "postgres://localhost/files")
	t.Setenv("RATE_LIMIT_DRIVER", "redis")
	t.Setenv("REDIS_URL", "redis://redis:6379")
	t.Setenv("RATE_LIMIT_WINDOW", "10s")
	t.Setenv("RATE_LIMIT_UPLOAD", "5")
	t.Setenv("RATE_LIMIT_START_MULTIPART", "6")
	t.Setenv("RATE_LIMIT_PART_URLS", "7")
	t.Setenv("RATE_LIMIT_DOWNLOAD_URL", "8")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.RateLimitDriver != config.RateLimitRedis || cfg.RedisURL != "redis://redis:6379" || cfg.RateLimitWindow != 10*time.Second {
		t.Errorf("cfg = %+v", cfg)
	}
	if want := (config.RateLimits{Upload: 5, StartMultipart: 6, PartURLs: 7, DownloadURL: 8}); cfg.RateLimits != want {
		t.Errorf("limits = %+v", cfg.RateLimits)
	}
}

func TestLoad_RateLimitInvalid(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"unknown driver":         {"RATE_LIMIT_DRIVER": "ftp"},
		"redis without url":      {"RATE_LIMIT_DRIVER": "redis", "REDIS_URL": ""},
		"bad window":             {"RATE_LIMIT_WINDOW": "soon"},
		"zero window":            {"RATE_LIMIT_WINDOW": "0s"},
		"zero limit":             {"RATE_LIMIT_UPLOAD": "0"},
		"non-numeric limit":      {"RATE_LIMIT_PART_URLS": "many"},
		"negative download rate": {"RATE_LIMIT_DOWNLOAD_URL": "-5"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("S3_BUCKET", "b")
			t.Setenv("DATABASE_URL", "postgres://localhost/files")
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := config.Load(); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestLoad_RateLimitOff(t *testing.T) {
	t.Setenv("S3_BUCKET", "b")
	t.Setenv("DATABASE_URL", "postgres://localhost/files")
	t.Setenv("RATE_LIMIT_DRIVER", "off")
	cfg, err := config.Load()
	if err != nil || cfg.RateLimitDriver != config.RateLimitOff {
		t.Fatalf("Load = %q, %v", cfg.RateLimitDriver, err)
	}
}

func TestLoad_MetadataDriverFollowsTheStorageDriver(t *testing.T) {
	tests := map[string]struct {
		env  map[string]string
		want string
	}{
		"s3 storage keeps metadata in postgres": {
			map[string]string{"S3_BUCKET": "b", "DATABASE_URL": "postgres://db/files"}, config.MetadataPostgres,
		},
		"memory storage keeps metadata in memory": {
			map[string]string{"STORAGE_DRIVER": "memory"}, config.MetadataMemory,
		},
		"explicit driver wins": {
			map[string]string{"STORAGE_DRIVER": "memory", "METADATA_DRIVER": " Postgres ", "DATABASE_URL": "postgres://db/files"}, config.MetadataPostgres,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			cfg, err := config.Load()
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.MetadataDriver != tt.want {
				t.Fatalf("MetadataDriver = %q, want %q", cfg.MetadataDriver, tt.want)
			}
		})
	}
}

func TestLoad_DatabaseURL(t *testing.T) {
	t.Setenv("S3_BUCKET", "b")
	t.Setenv("DATABASE_URL", "postgres://api:secret@db:5432/files?sslmode=disable")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DatabaseURL != "postgres://api:secret@db:5432/files?sslmode=disable" {
		t.Fatalf("DatabaseURL = %q", cfg.DatabaseURL)
	}
}

func TestLoad_MetadataInvalid(t *testing.T) {
	tests := map[string]map[string]string{
		"postgres without DATABASE_URL": {"S3_BUCKET": "b", "DATABASE_URL": ""},
		"unknown metadata driver":       {"STORAGE_DRIVER": "memory", "METADATA_DRIVER": "mysql"},
	}
	for name, env := range tests {
		t.Run(name, func(t *testing.T) {
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := config.Load(); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestLoad_ReconcileDefaults(t *testing.T) {
	t.Setenv("STORAGE_DRIVER", "memory")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ReconcileInterval != time.Minute || cfg.ReconcileStaleAfter != 15*time.Minute {
		t.Fatalf("reconcile = every %s, stale after %s; want 1m and 15m", cfg.ReconcileInterval, cfg.ReconcileStaleAfter)
	}
}

func TestLoad_ReconcileFromEnv(t *testing.T) {
	t.Setenv("STORAGE_DRIVER", "memory")
	t.Setenv("RECONCILE_INTERVAL", "0")
	t.Setenv("RECONCILE_STALE_AFTER", "1h")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ReconcileInterval != 0 || cfg.ReconcileStaleAfter != time.Hour {
		t.Fatalf("reconcile = every %s, stale after %s; want off and 1h", cfg.ReconcileInterval, cfg.ReconcileStaleAfter)
	}
}

func TestLoad_ReconcileInvalid(t *testing.T) {
	tests := map[string]map[string]string{
		"interval not a duration": {"RECONCILE_INTERVAL": "often"},
		"negative interval":       {"RECONCILE_INTERVAL": "-1m"},
		"zero stale after":        {"RECONCILE_STALE_AFTER": "0"},
	}
	for name, env := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("STORAGE_DRIVER", "memory")
			for k, v := range env {
				t.Setenv(k, v)
			}
			if _, err := config.Load(); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}
