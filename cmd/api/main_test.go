package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/httpapi"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/ratelimit/memlimit"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/config"
)

var discardLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestNewStorage_Memory(t *testing.T) {
	store, err := newStorage(context.Background(), config.Config{StorageDriver: config.DriverMemory}, discardLogger)
	if err != nil {
		t.Fatalf("newStorage: %v", err)
	}
	if _, ok := store.(*memory.Storage); !ok {
		t.Fatalf("store = %T, want *memory.Storage", store)
	}
}

func TestNewStorage_UnknownDriver(t *testing.T) {
	if _, err := newStorage(context.Background(), config.Config{StorageDriver: "ftp"}, discardLogger); err == nil {
		t.Fatal("expected an error for an unknown driver")
	}
}

func TestNewLimiter(t *testing.T) {
	ctx := context.Background()

	off, closeOff, err := newLimiter(ctx, config.Config{RateLimitDriver: config.RateLimitOff}, discardLogger)
	if err != nil || off != nil {
		t.Fatalf("off: limiter = %v, err = %v; want nil", off, err)
	}
	closeOff()

	mem, closeMem, err := newLimiter(ctx, config.Config{RateLimitDriver: config.RateLimitMemory}, discardLogger)
	if err != nil {
		t.Fatalf("memory: %v", err)
	}
	if _, ok := mem.(*memlimit.Limiter); !ok {
		t.Fatalf("memory: limiter = %T, want *memlimit.Limiter", mem)
	}
	closeMem()

	if _, _, err := newLimiter(ctx, config.Config{RateLimitDriver: "ftp"}, discardLogger); err == nil {
		t.Fatal("unknown driver: expected an error")
	}
}

// Redis being down at startup must not stop the API: the middleware fails open.
func TestNewLimiter_RedisUnreachableStillStarts(t *testing.T) {
	l, closeFn, err := newLimiter(context.Background(),
		config.Config{RateLimitDriver: config.RateLimitRedis, RedisURL: "redis://127.0.0.1:1"}, discardLogger)
	if err != nil || l == nil {
		t.Fatalf("limiter = %v, err = %v; want a limiter despite Redis being down", l, err)
	}
	closeFn()
}

func TestRateLimitPolicies(t *testing.T) {
	cfg := config.Config{
		RateLimitWindow: 10 * time.Second,
		RateLimits:      config.RateLimits{Upload: 1, StartMultipart: 2, PartURLs: 3, DownloadURL: 4},
	}
	got := rateLimitPolicies(cfg)
	want := map[httpapi.Route]int{httpapi.RouteUpload: 1, httpapi.RouteStartMultipart: 2, httpapi.RoutePartURLs: 3, httpapi.RouteDownloadURL: 4}
	if len(got) != len(want) {
		t.Fatalf("policies = %v", got)
	}
	for route, limit := range want {
		if p := got[route]; p.Limit != limit || p.Window != 10*time.Second {
			t.Errorf("%s: %+v, want limit %d per 10s", route, p, limit)
		}
	}
}
