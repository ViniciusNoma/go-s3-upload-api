package redislimit_test

import (
	"context"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/ratelimit/redislimit"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/ratelimit"
)

func TestNew_RejectsInvalidURL(t *testing.T) {
	if _, err := redislimit.New(redislimit.Options{URL: "not a url"}); err == nil {
		t.Fatal("expected an error for an invalid URL")
	}
}

// The HTTP layer fails open when the limiter errors, so the limiter must fail
// fast instead of hanging requests while Redis is down.
func TestAllow_FailsFastWhenRedisIsUnreachable(t *testing.T) {
	l, err := redislimit.New(redislimit.Options{URL: "redis://127.0.0.1:1", Timeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	start := time.Now()
	_, err = l.Allow(context.Background(), "k", ratelimit.Policy{Limit: 1, Window: time.Minute})
	if err == nil {
		t.Fatal("expected an error with Redis unreachable")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("took %s, want to fail within the timeout", elapsed)
	}
}

func TestAllow_ValidatesPolicyBeforeCallingRedis(t *testing.T) {
	l, err := redislimit.New(redislimit.Options{URL: "redis://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := l.Allow(context.Background(), "k", ratelimit.Policy{}); err == nil {
		t.Fatal("expected ErrInvalidPolicy")
	}
}
