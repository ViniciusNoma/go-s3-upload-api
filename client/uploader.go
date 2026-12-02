package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

var (
	ErrEmptyFile     = errors.New("file is empty")
	ErrStateMismatch = errors.New("saved upload state does not match this file")
)

// State identifies an upload in progress. Persist it (see OnStart) to resume
// after a crash or Ctrl+C.
type State struct {
	Key         string `json:"key"`
	UploadID    string `json:"uploadId"`
	Size        int64  `json:"size"`
	PartSize    int64  `json:"partSize"`
	PartCount   int    `json:"partCount"`
	ContentType string `json:"contentType"`
}

type Progress struct {
	BytesDone, BytesTotal int64
	PartsDone, PartsTotal int
}

type Result struct {
	File          File
	Resumed       bool
	PartsUploaded int // parts sent by this run (resumes skip the ones already stored)
}

// Uploader splits a file into parts and PUTs them straight to the storage
// through presigned URLs, several at a time:
//
//   - parts are read from the file by offset (io.SectionReader), so memory
//     use does not grow with the file size;
//   - a failed part is retried alone, with exponential backoff and jitter;
//   - a 403 (presigned URL expired) gets a fresh URL instead of a retry;
//   - URLs are requested in batches as the upload advances, so the last ones
//     do not expire before they are used;
//   - an interrupted upload resumes by asking the API which parts it has.
type Uploader struct {
	Client      *Client
	Storage     *http.Client  // client for the part PUTs; nil = http.DefaultClient
	Parallel    int           // parts in flight; 0 = 4
	MaxAttempts int           // per part; 0 = 5
	BaseBackoff time.Duration // first retry delay; 0 = 200ms
	URLBatch    int           // presigned URLs per request; 0 = 100

	OnStart    func(State)    // called once the upload exists: persist it to resume later
	OnProgress func(Progress) // called after each finished part (serialized)
}

// Upload sends a new file of the given size read from r.
func (u *Uploader) Upload(ctx context.Context, r io.ReaderAt, size int64) (Result, error) {
	if size <= 0 {
		return Result{}, ErrEmptyFile
	}
	contentType, err := detectContentType(r, size)
	if err != nil {
		return Result{}, err
	}
	started, err := u.Client.StartUpload(ctx, contentType, size)
	if err != nil {
		return Result{}, err
	}
	st := State{
		Key: started.Key, UploadID: started.UploadID, Size: size,
		PartSize: started.PartSize, PartCount: started.PartCount, ContentType: contentType,
	}
	if st.PartCount == 0 {
		st.PartCount = int(ceilDiv(size, st.PartSize))
	}
	if u.OnStart != nil {
		u.OnStart(st)
	}
	return u.run(ctx, r, st, nil, false)
}

// Resume continues an upload described by st, sending only the parts the
// storage does not have yet.
func (u *Uploader) Resume(ctx context.Context, r io.ReaderAt, size int64, st State) (Result, error) {
	if st.Size != size || st.PartSize <= 0 || st.PartCount != int(ceilDiv(size, st.PartSize)) {
		return Result{}, ErrStateMismatch
	}
	stored, err := u.Client.ListParts(ctx, st.Key, st.UploadID)
	if err != nil {
		return Result{}, err
	}
	done := map[int32]bool{}
	for _, p := range stored {
		if p.PartNumber >= 1 && int(p.PartNumber) <= st.PartCount && p.Size == partLen(st, p.PartNumber) {
			done[p.PartNumber] = true
		}
	}
	return u.run(ctx, r, st, done, true)
}

type job struct {
	part int32
	url  string
}

func (u *Uploader) run(parent context.Context, r io.ReaderAt, st State, done map[int32]bool, resumed bool) (Result, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	var bytesDone atomic.Int64
	var partsDone, sent atomic.Int64
	pending := make([]int32, 0, st.PartCount)
	for n := int32(1); int(n) <= st.PartCount; n++ {
		if done[n] {
			bytesDone.Add(partLen(st, n))
			partsDone.Add(1)
		} else {
			pending = append(pending, n)
		}
	}

	var progressMu sync.Mutex
	report := func() {
		if u.OnProgress == nil {
			return
		}
		progressMu.Lock()
		defer progressMu.Unlock()
		u.OnProgress(Progress{BytesDone: bytesDone.Load(), BytesTotal: st.Size, PartsDone: int(partsDone.Load()), PartsTotal: st.PartCount})
	}

	var firstErr error
	var once sync.Once
	fail := func(err error) { once.Do(func() { firstErr = err; cancel() }) }

	jobs := make(chan job)
	var wg sync.WaitGroup
	for range orDefault(u.Parallel, 4) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if ctx.Err() != nil {
					continue // drain after a failure or cancel
				}
				if err := u.sendPart(ctx, r, st, j); err != nil {
					fail(err)
					continue
				}
				bytesDone.Add(partLen(st, j.part))
				partsDone.Add(1)
				sent.Add(1)
				report()
			}
		}()
	}

	// Producer: presigned URLs are requested one batch at a time, right before
	// the parts are needed.
	batch := orDefault(u.URLBatch, 100)
produce:
	for i := 0; i < len(pending); i += batch {
		nums := pending[i:min(i+batch, len(pending))]
		urls, err := u.Client.PartURLs(ctx, st.Key, st.UploadID, nums)
		if err != nil {
			fail(err)
			break
		}
		for _, pu := range urls {
			select {
			case jobs <- job{part: pu.PartNumber, url: pu.URL}:
			case <-ctx.Done():
				break produce
			}
		}
	}
	close(jobs)
	wg.Wait()

	if err := parent.Err(); err != nil {
		return Result{}, err
	}
	if firstErr != nil {
		return Result{}, firstErr
	}

	file, err := u.Client.Complete(parent, st.Key, st.UploadID, st.PartCount)
	if err != nil {
		return Result{}, err
	}
	return Result{File: file, Resumed: resumed, PartsUploaded: int(sent.Load())}, nil
}

// sendPart PUTs one part, retrying transient failures with backoff and
// replacing an expired URL (403) with a fresh one.
func (u *Uploader) sendPart(ctx context.Context, r io.ReaderAt, st State, j job) error {
	offset := int64(j.part-1) * st.PartSize
	length := partLen(st, j.part)
	url := j.url
	maxAttempts := orDefault(u.MaxAttempts, 5)

	for attempt := 1; ; attempt++ {
		status, err := u.put(ctx, url, io.NewSectionReader(r, offset, length), length)
		if err == nil && status >= 200 && status < 300 {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt >= maxAttempts {
			return fmt.Errorf("part %d: giving up after %d attempts (last: status %d, err %v)", j.part, attempt, status, err)
		}
		switch {
		case status == http.StatusForbidden:
			fresh, err := u.Client.PartURLs(ctx, st.Key, st.UploadID, []int32{j.part})
			if err != nil {
				return fmt.Errorf("part %d: refresh url: %w", j.part, err)
			}
			url = fresh[0].URL
		case err == nil && status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests:
			return fmt.Errorf("part %d: storage refused it with status %d", j.part, status)
		default: // network error, 5xx, 408, 429: back off and retry
			if err := sleep(ctx, u.backoff(attempt)); err != nil {
				return err
			}
		}
	}
}

func (u *Uploader) put(ctx context.Context, url string, body io.Reader, length int64) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, body)
	if err != nil {
		return 0, err
	}
	req.ContentLength = length
	client := u.Storage
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, nil
}

// backoff doubles per attempt (base, 2x, 4x...), capped at 10s, plus jitter so
// parallel retries do not hit the storage in lockstep.
func (u *Uploader) backoff(attempt int) time.Duration {
	base := u.BaseBackoff
	if base <= 0 {
		base = 200 * time.Millisecond
	}
	d := min(base<<(attempt-1), 10*time.Second)
	return d + time.Duration(rand.Int64N(int64(base)))
}

func detectContentType(r io.ReaderAt, size int64) (string, error) {
	head := make([]byte, min(size, 512))
	if _, err := r.ReadAt(head, 0); err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read file header: %w", err)
	}
	mediaType, _, err := mime.ParseMediaType(http.DetectContentType(head))
	if err != nil {
		return "application/octet-stream", nil
	}
	return mediaType, nil
}

func partLen(st State, part int32) int64 {
	offset := int64(part-1) * st.PartSize
	return min(st.PartSize, st.Size-offset)
}

func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }

func orDefault(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}
