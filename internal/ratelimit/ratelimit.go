// Package ratelimit holds the rate limiting policy, the sliding window
// counter math and the Limiter port. It has no I/O: adapters (in-memory,
// Redis) keep the counters and reuse this math.
package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

var ErrInvalidPolicy = errors.New("invalid rate limit policy")

// Policy allows at most Limit requests per Window.
type Policy struct {
	Limit  int
	Window time.Duration
}

func (p Policy) Validate() error {
	if p.Limit < 1 {
		return fmt.Errorf("%w: limit must be at least 1", ErrInvalidPolicy)
	}
	if p.Window < time.Millisecond {
		return fmt.Errorf("%w: window must be at least 1ms", ErrInvalidPolicy)
	}
	return nil
}

// Decision is the outcome of one request against a policy.
type Decision struct {
	Allowed    bool
	Limit      int
	Remaining  int           // requests left in the window after this one
	RetryAfter time.Duration // when denied: how long until one request fits
	Reset      time.Duration // allowed: time until the current window ends; denied: RetryAfter
}

// Limiter is the port the HTTP layer depends on. Allow records the request
// when it is allowed. Implementations must be safe for concurrent use and
// atomic: N concurrent calls on a fresh key allow exactly Limit of them.
type Limiter interface {
	Allow(ctx context.Context, key string, p Policy) (Decision, error)
}

// Evaluate applies the sliding window counter to one request.
//
// Counts are kept per fixed window; the last Window is estimated as
//
//	estimate = prev * (Window - elapsed) / Window + curr
//
// where prev/curr are the previous/current fixed window counts and elapsed is
// how far we are into the current window. Unlike a fixed window it does not
// let a full burst through right after the boundary, and unlike a request log
// it needs two counters per client, not one entry per request.
func Evaluate(p Policy, prev, curr int, elapsed time.Duration) Decision {
	win := float64(p.Window)
	e := float64(elapsed)
	weight := (win - e) / win
	estimate := float64(prev)*weight + float64(curr)
	limit := float64(p.Limit)

	if estimate+1 <= limit {
		return Decision{
			Allowed:   true,
			Limit:     p.Limit,
			Remaining: int(math.Floor(limit - (estimate + 1))),
			Reset:     p.Window - elapsed,
		}
	}

	var wait float64
	if curr+1 <= p.Limit && prev > 0 {
		// Still room in the current window: wait until the previous window's
		// weight drops enough: prev*(win-e-t)/win + curr + 1 <= limit.
		wait = (win - e) - (limit-1-float64(curr))*win/float64(prev)
	} else {
		// Current window is full: wait for it to end, then until its count,
		// now the "previous" one, weighs little enough in the next window.
		wait = (win - e) + win*(1-(limit-1)/float64(curr))
	}
	retry := time.Duration(math.Ceil(wait/float64(time.Millisecond))) * time.Millisecond
	if retry < time.Millisecond {
		retry = time.Millisecond
	}
	return Decision{Allowed: false, Limit: p.Limit, Remaining: 0, RetryAfter: retry, Reset: retry}
}
