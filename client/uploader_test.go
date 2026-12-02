package client_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ViniciusNoma/go-s3-upload-api/client"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/httpapi"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/ratelimit/memlimit"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/apitest"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/ratelimit"
)

const mib = 1 << 20

// 12 MiB + 123 bytes: three parts of 5 MiB, 5 MiB and ~2 MiB.
var twelveMiB = apitest.PDFFile(12*mib + 123)

func newUploader(h *apitest.Harness) *client.Uploader {
	return &client.Uploader{
		Client:      &client.Client{BaseURL: h.URL()},
		Parallel:    3,
		MaxAttempts: 5,
		BaseBackoff: time.Millisecond,
	}
}

func TestUpload_SplitsSendsInParallelAndAssembles(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	u := newUploader(h)

	var started []client.State
	var last client.Progress
	u.OnStart = func(s client.State) { started = append(started, s) }
	u.OnProgress = func(p client.Progress) { last = p }

	res, err := u.Upload(context.Background(), bytes.NewReader(twelveMiB), int64(len(twelveMiB)), "big.pdf")
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}

	if len(started) != 1 || started[0].PartCount != 3 || started[0].PartSize != 5*mib {
		t.Fatalf("OnStart = %+v, want one call with 3 parts of 5 MiB", started)
	}
	if res.PartsUploaded != 3 || res.Resumed || res.File.ContentType != "application/pdf" || res.File.Size != int64(len(twelveMiB)) {
		t.Fatalf("result = %+v", res)
	}
	if last.BytesDone != int64(len(twelveMiB)) || last.PartsDone != 3 || last.PartsTotal != 3 {
		t.Fatalf("final progress = %+v", last)
	}
	if got := h.Download(t, res.File.ID); !bytes.Equal(got, twelveMiB) {
		t.Fatalf("downloaded file differs from the original (%d vs %d bytes)", len(got), len(twelveMiB))
	}
}

func TestUpload_RetriesAFailedPartOnly(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	h.SetInject(func(part int32, attempt int) int {
		if part == 2 && attempt <= 2 {
			return http.StatusInternalServerError
		}
		return 0
	})

	res, err := newUploader(h).Upload(context.Background(), bytes.NewReader(twelveMiB), int64(len(twelveMiB)), "big.pdf")
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if h.AttemptsFor(2) != 3 || h.AttemptsFor(1) != 1 || h.AttemptsFor(3) != 1 {
		t.Fatalf("attempts = 1:%d 2:%d 3:%d, want 1, 3, 1", h.AttemptsFor(1), h.AttemptsFor(2), h.AttemptsFor(3))
	}
	if !bytes.Equal(h.Download(t, res.File.ID), twelveMiB) {
		t.Fatal("assembled file differs after a retried part")
	}
}

func TestUpload_RequestsAFreshURLWhenOneExpires(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	h.SetInject(func(part int32, attempt int) int {
		if part == 1 && attempt == 1 {
			return http.StatusForbidden // what S3 answers for an expired signature
		}
		return 0
	})

	if _, err := newUploader(h).Upload(context.Background(), bytes.NewReader(twelveMiB), int64(len(twelveMiB)), "big.pdf"); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if h.PresignCount() != 4 {
		t.Fatalf("%d URLs presigned, want 3 + 1 refreshed", h.PresignCount())
	}
}

func TestUpload_GivesUpAfterMaxAttemptsAndKeepsTheUpload(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	h.SetInject(func(part int32, _ int) int {
		if part == 2 {
			return http.StatusInternalServerError
		}
		return 0
	})
	u := newUploader(h)
	u.MaxAttempts = 3
	var state client.State
	u.OnStart = func(s client.State) { state = s }

	_, err := u.Upload(context.Background(), bytes.NewReader(twelveMiB), int64(len(twelveMiB)), "big.pdf")
	if err == nil {
		t.Fatal("expected an error")
	}
	if h.AttemptsFor(2) != 3 {
		t.Fatalf("part 2 attempted %d times, want 3", h.AttemptsFor(2))
	}
	// The upload stays open so it can be resumed.
	if _, err := u.Client.ListParts(context.Background(), state.ID); err != nil {
		t.Fatalf("upload should still exist for resuming: %v", err)
	}
}

func TestResume_SendsOnlyTheMissingParts(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	h.SetInject(func(part int32, _ int) int {
		if part == 3 {
			return http.StatusInternalServerError
		}
		return 0
	})
	u := newUploader(h)
	u.Parallel = 1 // parts 1 and 2 finish before part 3 fails
	u.MaxAttempts = 2
	var state client.State
	u.OnStart = func(s client.State) { state = s }

	if _, err := u.Upload(context.Background(), bytes.NewReader(twelveMiB), int64(len(twelveMiB)), "big.pdf"); err == nil {
		t.Fatal("first run should fail on part 3")
	}

	h.ResetAttempts() // the network is back
	res, err := u.Resume(context.Background(), bytes.NewReader(twelveMiB), int64(len(twelveMiB)), state)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if h.AttemptsFor(1) != 0 || h.AttemptsFor(2) != 0 || h.AttemptsFor(3) != 1 {
		t.Fatalf("resume attempts = 1:%d 2:%d 3:%d, want only part 3", h.AttemptsFor(1), h.AttemptsFor(2), h.AttemptsFor(3))
	}
	if !res.Resumed || res.PartsUploaded != 1 {
		t.Fatalf("result = %+v", res)
	}
	if !bytes.Equal(h.Download(t, res.File.ID), twelveMiB) {
		t.Fatal("resumed file differs from the original")
	}
}

func TestResume_RejectsAStateForAnotherFile(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	state := client.State{ID: "0123456789abcdef0123456789abcdef", Size: 999, PartSize: 5 * mib, PartCount: 1}
	_, err := newUploader(h).Resume(context.Background(), bytes.NewReader(twelveMiB), int64(len(twelveMiB)), state)
	if !errors.Is(err, client.ErrStateMismatch) {
		t.Fatalf("err = %v, want ErrStateMismatch", err)
	}
}

func TestUpload_StopsWhenTheContextIsCanceled(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	u := newUploader(h)
	u.Parallel = 1
	u.OnProgress = func(p client.Progress) {
		if p.PartsDone == 1 {
			cancel() // e.g. Ctrl+C after the first part
		}
	}

	_, err := u.Upload(ctx, bytes.NewReader(twelveMiB), int64(len(twelveMiB)), "big.pdf")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if h.TotalAttempts() >= 3 {
		t.Fatalf("%d parts sent after cancel, want it to stop early", h.TotalAttempts())
	}
}

func TestUpload_TooLargeFailsBeforeSendingAnyByte(t *testing.T) {
	h := apitest.New(t, apitest.Options{MultipartMaxBytes: 6 * mib})

	_, err := newUploader(h).Upload(context.Background(), bytes.NewReader(twelveMiB), int64(len(twelveMiB)), "big.pdf")
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("err = %v, want an APIError 413", err)
	}
	if h.TotalAttempts() != 0 {
		t.Fatalf("%d parts sent, want none", h.TotalAttempts())
	}
}

func TestUpload_WaitsOutTheRateLimit(t *testing.T) {
	h := apitest.New(t, apitest.Options{RateLimit: httpapi.RateLimit{
		Limiter:  memlimit.New(time.Now),
		Policies: map[httpapi.Route]ratelimit.Policy{httpapi.RoutePartURLs: perSecond(1)},
	}})
	u := newUploader(h)
	u.URLBatch = 1 // one URL request per part: the 2nd and 3rd hit 429

	start := time.Now()
	res, err := u.Upload(context.Background(), bytes.NewReader(twelveMiB), int64(len(twelveMiB)), "big.pdf")
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if time.Since(start) < time.Second {
		t.Fatalf("finished in %s; it should have waited Retry-After", time.Since(start))
	}
	if !bytes.Equal(h.Download(t, res.File.ID), twelveMiB) {
		t.Fatal("file differs")
	}
}

func TestUpload_EmptyFileIsRejectedLocally(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	_, err := newUploader(h).Upload(context.Background(), bytes.NewReader(nil), 0, "big.pdf")
	if !errors.Is(err, client.ErrEmptyFile) {
		t.Fatalf("err = %v, want ErrEmptyFile", err)
	}
	if h.PresignCount() != 0 {
		t.Fatal("nothing should reach the API")
	}
}

func TestUpload_ProgressIsSafeUnderParallelism(t *testing.T) {
	h := apitest.New(t, apitest.Options{})
	u := newUploader(h)
	u.Parallel = 8
	var calls atomic.Int64
	u.OnProgress = func(client.Progress) { calls.Add(1) }

	if _, err := u.Upload(context.Background(), bytes.NewReader(twelveMiB), int64(len(twelveMiB)), "big.pdf"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() < 3 {
		t.Fatalf("progress reported %d times, want at least once per part", calls.Load())
	}
}

func perSecond(n int) ratelimit.Policy { return ratelimit.Policy{Limit: n, Window: time.Second} }
