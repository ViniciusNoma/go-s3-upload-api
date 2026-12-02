// Package memlimit is an in-process ratelimit.Limiter. Counters live in this
// process only, so with several API instances each one counts separately:
// use it for tests, local runs and single-instance deployments.
package memlimit

import (
	"context"
	"sync"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/ratelimit"
)

// sweepEvery bounds memory: every N calls, counters older than two of their
// own windows (which no longer affect any decision) are dropped.
const sweepEvery = 1024

type entry struct {
	window     time.Duration
	idx        int64 // fixed window number: now / window
	prev, curr int
}

type Limiter struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]*entry
	calls   int
}

// New returns a limiter reading time from now (time.Now in production).
func New(now func() time.Time) *Limiter {
	return &Limiter{now: now, entries: map[string]*entry{}}
}

func (l *Limiter) Allow(_ context.Context, key string, p ratelimit.Policy) (ratelimit.Decision, error) {
	if err := p.Validate(); err != nil {
		return ratelimit.Decision{}, err
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now().UnixNano()
	win := int64(p.Window)
	idx := now / win
	elapsed := time.Duration(now - idx*win)

	e, ok := l.entries[key]
	switch {
	case !ok || e.window != p.Window:
		e = &entry{window: p.Window, idx: idx}
		l.entries[key] = e
	case idx == e.idx+1: // moved into the next window
		e.prev, e.curr, e.idx = e.curr, 0, idx
	case idx > e.idx+1: // idle for more than a window
		e.prev, e.curr, e.idx = 0, 0, idx
	}

	d := ratelimit.Evaluate(p, e.prev, e.curr, elapsed)
	if d.Allowed {
		e.curr++
	}

	if l.calls++; l.calls%sweepEvery == 0 {
		l.sweep(now)
	}
	return d, nil
}

func (l *Limiter) sweep(now int64) {
	for k, e := range l.entries {
		if now/int64(e.window) > e.idx+1 {
			delete(l.entries, k)
		}
	}
}
