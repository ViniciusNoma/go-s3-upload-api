// Package redislimit is a ratelimit.Limiter backed by Redis (or any
// protocol-compatible server, such as Valkey). Counters are shared by every
// API instance, and each decision is one atomic Lua script.
package redislimit

import (
	"context"
	_ "embed"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/ratelimit"
)

//go:embed sliding_window.lua
var slidingWindowLua string

var slidingWindow = redis.NewScript(slidingWindowLua)

const defaultTimeout = 100 * time.Millisecond

type Options struct {
	URL     string        // e.g. redis://redis:6379
	Prefix  string        // namespace for the keys, e.g. "ratelimit:"
	Timeout time.Duration // per call; 0 = 100ms. Keeps requests fast when Redis is down.
}

type Limiter struct {
	client  *redis.Client
	prefix  string
	timeout time.Duration
}

func New(o Options) (*Limiter, error) {
	opts, err := redis.ParseURL(o.URL)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	// Fail fast: no retries and short dial/read timeouts. A slow limiter would
	// slow every request; the HTTP layer fails open on errors instead.
	opts.MaxRetries = -1
	opts.DialTimeout = timeout
	opts.ReadTimeout = timeout
	opts.WriteTimeout = timeout
	return &Limiter{client: redis.NewClient(opts), prefix: o.Prefix, timeout: timeout}, nil
}

func (l *Limiter) Ping(ctx context.Context) error { return l.client.Ping(ctx).Err() }

func (l *Limiter) Close() error { return l.client.Close() }

func (l *Limiter) Allow(ctx context.Context, key string, p ratelimit.Policy) (ratelimit.Decision, error) {
	if err := p.Validate(); err != nil {
		return ratelimit.Decision{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()

	windowMs := p.Window.Milliseconds()
	// The window is part of the key: changing a policy starts fresh counters
	// instead of mixing window sizes.
	redisKey := l.prefix + key + ":" + strconv.FormatInt(windowMs, 10)

	res, err := slidingWindow.Run(ctx, l.client, []string{redisKey}, p.Limit, windowMs).Int64Slice()
	if err != nil {
		return ratelimit.Decision{}, fmt.Errorf("rate limit script: %w", err)
	}
	if len(res) != 4 {
		return ratelimit.Decision{}, fmt.Errorf("rate limit script: unexpected reply %v", res)
	}
	return ratelimit.Decision{
		Allowed:    res[0] == 1,
		Limit:      p.Limit,
		Remaining:  int(res[1]),
		RetryAfter: time.Duration(res[2]) * time.Millisecond,
		Reset:      time.Duration(res[3]) * time.Millisecond,
	}, nil
}
