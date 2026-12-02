package ratelimit_test

import (
	"errors"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/ratelimit"
)

func TestPolicy_Validate(t *testing.T) {
	tests := []struct {
		name    string
		p       ratelimit.Policy
		wantErr bool
	}{
		{"valid", ratelimit.Policy{Limit: 10, Window: time.Minute}, false},
		{"zero limit", ratelimit.Policy{Limit: 0, Window: time.Minute}, true},
		{"negative limit", ratelimit.Policy{Limit: -1, Window: time.Minute}, true},
		{"window below 1ms", ratelimit.Policy{Limit: 1, Window: time.Microsecond}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.p.Validate()
			if (err != nil) != tt.wantErr || (err != nil && !errors.Is(err, ratelimit.ErrInvalidPolicy)) {
				t.Fatalf("Validate(%+v) = %v, wantErr %v", tt.p, err, tt.wantErr)
			}
		})
	}
}

// The sliding window counter estimates the requests in the last Window as
//
//	estimate = prev * (Window - elapsed) / Window + curr
//
// where prev/curr are the counts of the previous/current fixed windows and
// elapsed is how far we are into the current one. Cases below are worked out
// by hand with Window = 60s.
func TestEvaluate(t *testing.T) {
	const w = 60 * time.Second
	p := ratelimit.Policy{Limit: 3, Window: w}

	tests := []struct {
		name          string
		prev, curr    int
		elapsed       time.Duration
		wantAllowed   bool
		wantRemaining int
		wantRetry     time.Duration
	}{
		{"empty window", 0, 0, 0, true, 2, 0},
		{"last slot of the window", 0, 2, 10 * time.Second, true, 0, 0},
		// curr already at the limit: wait for the window to end (50s), then until
		// 3 * (60-t)/60 + 1 <= 3, i.e. t >= 20s into the next window.
		{"current window full", 0, 3, 10 * time.Second, false, 0, 70 * time.Second},
		// estimate = 4*0.5 + 1 = 3, one more would be 4: wait until
		// 4*(30-t)/60 + 1 + 1 <= 3, i.e. t >= 15s.
		{"previous window still weighs", 4, 1, 30 * time.Second, false, 0, 15 * time.Second},
		// 45s in, the previous window weighs 4*0.25 = 1: 1 + 1 + 1 = 3 fits.
		{"previous window weighs less later", 4, 1, 45 * time.Second, true, 0, 0},
		// The boundary burst a fixed window allows: a full previous window right
		// at the start of the new one still counts almost entirely.
		{"no burst at the window boundary", 3, 0, 0, false, 0, 20 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := ratelimit.Evaluate(p, tt.prev, tt.curr, tt.elapsed)
			if d.Allowed != tt.wantAllowed || d.Remaining != tt.wantRemaining || d.RetryAfter != tt.wantRetry {
				t.Fatalf("Evaluate(prev=%d, curr=%d, elapsed=%s) = %+v; want allowed=%v remaining=%d retry=%s",
					tt.prev, tt.curr, tt.elapsed, d, tt.wantAllowed, tt.wantRemaining, tt.wantRetry)
			}
			if d.Limit != p.Limit {
				t.Errorf("Limit = %d, want %d", d.Limit, p.Limit)
			}
		})
	}
}

func TestEvaluate_ResetIsTimeToWindowEndWhenAllowed(t *testing.T) {
	d := ratelimit.Evaluate(ratelimit.Policy{Limit: 5, Window: time.Minute}, 0, 1, 20*time.Second)
	if !d.Allowed || d.Reset != 40*time.Second {
		t.Fatalf("Reset = %s (allowed=%v), want 40s", d.Reset, d.Allowed)
	}
}

func TestEvaluate_ResetEqualsRetryAfterWhenDenied(t *testing.T) {
	d := ratelimit.Evaluate(ratelimit.Policy{Limit: 1, Window: time.Minute}, 0, 1, 0)
	if d.Allowed || d.Reset != d.RetryAfter || d.RetryAfter <= 0 {
		t.Fatalf("decision = %+v", d)
	}
}
