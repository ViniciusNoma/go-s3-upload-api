package httpapi

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/ratelimit"
)

// Route names the endpoints that can carry a rate limit policy.
type Route string

const (
	RouteUpload         Route = "upload"          // POST /files
	RouteStartMultipart Route = "start-multipart" // POST /uploads
	RoutePartURLs       Route = "part-urls"       // POST /uploads/{key}/parts/urls
	RouteDownloadURL    Route = "download-url"    // GET /files/{key}/url
)

// RateLimit configures the middleware. A nil Limiter disables it; routes
// without a policy are never limited.
type RateLimit struct {
	Limiter  ratelimit.Limiter
	Policies map[Route]ratelimit.Policy
}

// limited protects the expensive routes (they create uploads or presigned
// URLs) per client IP, answering 429 with Retry-After and RateLimit-* headers.
//
// It fails open: if the limiter errors (e.g. Redis is down), the request goes
// through and the error is logged. For this API, staying available matters
// more than enforcing the limit for a few seconds.
func (h *handler) limited(route Route, next http.HandlerFunc) http.Handler {
	policy, ok := h.rl.Policies[route]
	if h.rl.Limiter == nil || !ok {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := string(route) + ":" + clientIP(r)
		d, err := h.rl.Limiter.Allow(r.Context(), key, policy)
		if err != nil {
			h.log.WarnContext(r.Context(), "rate limiter unavailable, allowing request (fail-open)",
				"route", string(route), "err", err)
			next(w, r)
			return
		}

		w.Header().Set("RateLimit-Limit", strconv.Itoa(d.Limit))
		w.Header().Set("RateLimit-Remaining", strconv.Itoa(d.Remaining))
		w.Header().Set("RateLimit-Reset", strconv.Itoa(seconds(d.Reset)))
		if !d.Allowed {
			w.Header().Set("Retry-After", strconv.Itoa(seconds(d.RetryAfter)))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
			return
		}
		next(w, r)
	})
}

// clientIP uses the connection's address. X-Forwarded-For is ignored on
// purpose: without a trusted proxy in front, any client could set it and get
// a fresh quota on every request.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// seconds rounds up to whole seconds (HTTP headers use seconds), at least 1.
func seconds(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}
