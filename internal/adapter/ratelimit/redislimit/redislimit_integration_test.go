//go:build integration

package redislimit_test

import (
	"context"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/ratelimit/redislimit"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/ratelimit"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/ratelimit/ratelimittest"
)

// startRedis starts a throwaway Redis for the whole test.
func startRedis(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	c, err := testcontainers.Run(ctx, "redis:8-alpine",
		testcontainers.WithExposedPorts("6379/tcp"),
		testcontainers.WithWaitStrategy(wait.ForLog("Ready to accept connections").WithStartupTimeout(60*time.Second)),
	)
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatalf("start redis: %v", err)
	}
	endpoint, err := c.PortEndpoint(ctx, "6379/tcp", "redis")
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	return endpoint
}

func TestRedisLimiter_Contract(t *testing.T) {
	url := startRedis(t)

	ratelimittest.Run(t, func(t *testing.T) (ratelimit.Limiter, func(time.Duration)) {
		l, err := redislimit.New(redislimit.Options{URL: url, Prefix: "test:"})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = l.Close() })
		if err := l.Ping(context.Background()); err != nil {
			t.Fatalf("Ping: %v", err)
		}
		// Redis keeps its own clock (TIME), so moving time forward means waiting.
		return l, func(d time.Duration) { time.Sleep(d + 25*time.Millisecond) }
	})
}
