package httpapi_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/httpapi"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/metadata/memmeta"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/ratelimit/memlimit"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/memory"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/ratelimit"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

type failingLimiter struct{}

func (failingLimiter) Allow(context.Context, string, ratelimit.Policy) (ratelimit.Decision, error) {
	return ratelimit.Decision{}, errors.New("redis: connection refused")
}

func newLimitedServer(t *testing.T, l ratelimit.Limiter, policies map[httpapi.Route]ratelimit.Policy, logs io.Writer) http.Handler {
	t.Helper()
	store := memory.New()
	repo := memmeta.New(time.Now)
	ids := &seqIDs{}
	files := usecase.NewFiles(store, repo, ids, usecase.Options{
		Policy:     domain.UploadPolicy{MaxBytes: maxBytes, AllowedContentTypes: []string{"text/plain"}},
		PresignTTL: 10 * time.Minute,
	})
	uploads := usecase.NewMultipart(store, store, repo, ids, usecase.MultipartOptions{
		Policy:     domain.UploadPolicy{MaxBytes: multipartMaxBytes, AllowedContentTypes: []string{"text/plain"}},
		PresignTTL: 10 * time.Minute,
	})
	if logs == nil {
		logs = io.Discard
	}
	return httpapi.NewRouter(files, uploads, slog.New(slog.NewTextHandler(logs, nil)), maxBytes,
		httpapi.RateLimit{Limiter: l, Policies: policies})
}

func uploadFrom(t *testing.T, ip string) *http.Request {
	req := uploadReq(t, "file", "a.txt", []byte("hello"))
	req.RemoteAddr = ip + ":40000"
	return req
}

func perMinute(n int) ratelimit.Policy { return ratelimit.Policy{Limit: n, Window: time.Minute} }

func TestRateLimit_DeniesWith429AndHeaders(t *testing.T) {
	h := newLimitedServer(t, memlimit.New(time.Now), map[httpapi.Route]ratelimit.Policy{httpapi.RouteUpload: perMinute(2)}, nil)

	for i, wantRemaining := range []string{"1", "0"} {
		rec := do(t, h, uploadFrom(t, "203.0.113.7"))
		if rec.Code != http.StatusCreated {
			t.Fatalf("request %d: status = %d; body=%s", i+1, rec.Code, rec.Body)
		}
		if rec.Header().Get("RateLimit-Limit") != "2" || rec.Header().Get("RateLimit-Remaining") != wantRemaining {
			t.Errorf("request %d: RateLimit-Limit=%q Remaining=%q", i+1, rec.Header().Get("RateLimit-Limit"), rec.Header().Get("RateLimit-Remaining"))
		}
		if reset, err := strconv.Atoi(rec.Header().Get("RateLimit-Reset")); err != nil || reset < 1 || reset > 60 {
			t.Errorf("request %d: RateLimit-Reset = %q", i+1, rec.Header().Get("RateLimit-Reset"))
		}
	}

	rec := do(t, h, uploadFrom(t, "203.0.113.7"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("3rd request: status = %d, want 429", rec.Code)
	}
	if retry, err := strconv.Atoi(rec.Header().Get("Retry-After")); err != nil || retry < 1 {
		t.Errorf("Retry-After = %q, want a positive number of seconds", rec.Header().Get("Retry-After"))
	}
	if rec.Header().Get("RateLimit-Remaining") != "0" {
		t.Errorf("RateLimit-Remaining = %q", rec.Header().Get("RateLimit-Remaining"))
	}
	if body := decode[map[string]string](t, rec); body["error"] != "rate limit exceeded" {
		t.Errorf("error = %q", body["error"])
	}
}

func TestRateLimit_ClientsAreCountedSeparately(t *testing.T) {
	h := newLimitedServer(t, memlimit.New(time.Now), map[httpapi.Route]ratelimit.Policy{httpapi.RouteUpload: perMinute(1)}, nil)

	do(t, h, uploadFrom(t, "203.0.113.7"))
	if rec := do(t, h, uploadFrom(t, "198.51.100.9")); rec.Code != http.StatusCreated {
		t.Fatalf("another client: status = %d, want 201", rec.Code)
	}
	if rec := do(t, h, uploadFrom(t, "203.0.113.7")); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("same client again: status = %d, want 429", rec.Code)
	}
}

func TestRateLimit_IgnoresForwardedForHeader(t *testing.T) {
	h := newLimitedServer(t, memlimit.New(time.Now), map[httpapi.Route]ratelimit.Policy{httpapi.RouteUpload: perMinute(1)}, nil)

	do(t, h, uploadFrom(t, "203.0.113.7"))
	req := uploadFrom(t, "203.0.113.7")
	req.Header.Set("X-Forwarded-For", "10.9.8.7") // spoofed: must not reset the quota
	if rec := do(t, h, req); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed X-Forwarded-For: status = %d, want 429", rec.Code)
	}
}

func TestRateLimit_AppliesToEveryLimitedRoute(t *testing.T) {
	routes := map[httpapi.Route]func(t *testing.T) *http.Request{
		httpapi.RouteUpload: func(t *testing.T) *http.Request { return uploadReq(t, "file", "a.txt", []byte("hello")) },
		httpapi.RouteStartMultipart: func(t *testing.T) *http.Request {
			return jsonReq(t, http.MethodPost, "/uploads", map[string]string{"contentType": "text/plain"})
		},
		httpapi.RoutePartURLs: func(t *testing.T) *http.Request {
			return jsonReq(t, http.MethodPost, "/uploads/"+unknownID+"/parts/urls", map[string]any{"partNumbers": []int{1}})
		},
		httpapi.RouteDownloadURL: func(t *testing.T) *http.Request {
			return httptest.NewRequest(http.MethodGet, "/files/"+unknownID+"/url", nil)
		},
	}
	for route, req := range routes {
		t.Run(string(route), func(t *testing.T) {
			h := newLimitedServer(t, memlimit.New(time.Now), map[httpapi.Route]ratelimit.Policy{route: perMinute(1)}, nil)
			do(t, h, req(t)) // counted whatever the outcome
			if rec := do(t, h, req(t)); rec.Code != http.StatusTooManyRequests {
				t.Fatalf("second request: status = %d, want 429", rec.Code)
			}
		})
	}
}

func TestRateLimit_RoutesWithoutPolicyAreNotLimited(t *testing.T) {
	h := newLimitedServer(t, memlimit.New(time.Now), map[httpapi.Route]ratelimit.Policy{httpapi.RouteUpload: perMinute(1)}, nil)

	for range 5 {
		rec := do(t, h, httptest.NewRequest(http.MethodGet, "/files", nil))
		if rec.Code != http.StatusOK || rec.Header().Get("RateLimit-Limit") != "" {
			t.Fatalf("GET /files: status = %d, RateLimit-Limit = %q", rec.Code, rec.Header().Get("RateLimit-Limit"))
		}
	}
}

func TestRateLimit_FailsOpenWhenTheLimiterErrors(t *testing.T) {
	var logs bytes.Buffer
	h := newLimitedServer(t, failingLimiter{}, map[httpapi.Route]ratelimit.Policy{httpapi.RouteUpload: perMinute(1)}, &logs)

	for range 3 {
		if rec := do(t, h, uploadFrom(t, "203.0.113.7")); rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201 (fail-open)", rec.Code)
		}
	}
	if !strings.Contains(logs.String(), "rate limiter unavailable") {
		t.Errorf("expected a log entry about the limiter failure, got: %s", logs.String())
	}
}
