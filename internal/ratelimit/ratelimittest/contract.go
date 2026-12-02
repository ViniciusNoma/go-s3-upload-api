// Package ratelimittest holds the contract suite every ratelimit.Limiter must
// pass. The in-memory and the Redis limiters run exactly the same tests.
package ratelimittest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/ratelimit"
)

// Factory returns a fresh limiter and a function that moves its clock forward
// (a fake clock for the in-memory limiter, a real sleep for Redis).
type Factory func(t *testing.T) (limiter ratelimit.Limiter, advance func(time.Duration))

var keySeq atomic.Int64

// newKey keeps subtests isolated even when they share one Redis.
func newKey(name string) string {
	return fmt.Sprintf("contract:%s:%d:%d", name, time.Now().UnixNano(), keySeq.Add(1))
}

func Run(t *testing.T, newLimiter Factory) {
	ctx := context.Background()
	hour := ratelimit.Policy{Limit: 3, Window: time.Hour}

	allow := func(t *testing.T, l ratelimit.Limiter, key string, p ratelimit.Policy) ratelimit.Decision {
		t.Helper()
		d, err := l.Allow(ctx, key, p)
		if err != nil {
			t.Fatalf("Allow(%q): %v", key, err)
		}
		return d
	}

	t.Run("allows up to the limit, counting down, then denies", func(t *testing.T) {
		l, _ := newLimiter(t)
		key := newKey("limit")
		for want := 2; want >= 0; want-- {
			d := allow(t, l, key, hour)
			if !d.Allowed || d.Remaining != want || d.Limit != 3 {
				t.Fatalf("request %d: %+v, want allowed with %d remaining", 3-want, d, want)
			}
		}
		d := allow(t, l, key, hour)
		if d.Allowed || d.Remaining != 0 || d.RetryAfter <= 0 {
			t.Fatalf("4th request: %+v, want denied with a positive RetryAfter", d)
		}
	})

	t.Run("keys are counted independently", func(t *testing.T) {
		l, _ := newLimiter(t)
		a, b := newKey("a"), newKey("b")
		for range 3 {
			allow(t, l, a, hour)
		}
		if d := allow(t, l, b, hour); !d.Allowed || d.Remaining != 2 {
			t.Fatalf("other key: %+v, want a full quota", d)
		}
	})

	t.Run("a request fits again after RetryAfter", func(t *testing.T) {
		l, advance := newLimiter(t)
		key := newKey("retry")
		p := ratelimit.Policy{Limit: 1, Window: 400 * time.Millisecond}

		allow(t, l, key, p)
		denied := allow(t, l, key, p)
		if denied.Allowed {
			t.Fatal("second request should be denied")
		}
		advance(denied.RetryAfter)
		if d := allow(t, l, key, p); !d.Allowed {
			t.Fatalf("after RetryAfter (%s): %+v, want allowed", denied.RetryAfter, d)
		}
	})

	t.Run("quota is fully restored after two windows", func(t *testing.T) {
		l, advance := newLimiter(t)
		key := newKey("restore")
		p := ratelimit.Policy{Limit: 2, Window: 300 * time.Millisecond}

		allow(t, l, key, p)
		allow(t, l, key, p)
		advance(2 * p.Window)
		if d := allow(t, l, key, p); !d.Allowed || d.Remaining != 1 {
			t.Fatalf("after two windows: %+v, want allowed with 1 remaining", d)
		}
	})

	t.Run("concurrent requests never exceed the limit (atomicity)", func(t *testing.T) {
		l, _ := newLimiter(t)
		key := newKey("concurrent")
		p := ratelimit.Policy{Limit: 10, Window: time.Hour}

		var allowed atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 50 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				d, err := l.Allow(ctx, key, p)
				if err != nil {
					t.Errorf("Allow: %v", err)
					return
				}
				if d.Allowed {
					allowed.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if got := allowed.Load(); got != int64(p.Limit) {
			t.Fatalf("%d of 50 concurrent requests allowed, want exactly %d", got, p.Limit)
		}
	})

	t.Run("rejects an invalid policy", func(t *testing.T) {
		l, _ := newLimiter(t)
		_, err := l.Allow(ctx, newKey("invalid"), ratelimit.Policy{Limit: 0, Window: time.Minute})
		if !errors.Is(err, ratelimit.ErrInvalidPolicy) {
			t.Fatalf("err = %v, want ErrInvalidPolicy", err)
		}
	})
}
