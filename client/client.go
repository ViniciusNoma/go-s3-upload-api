// Package client talks to the go-s3-upload-api HTTP API. Client wraps the
// multipart endpoints; Uploader uses it to split a file into parts and send
// them straight to the storage through presigned URLs.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// APIError is a non-2xx answer from the API.
type APIError struct {
	StatusCode int
	Message    string
	RetryAfter time.Duration // set on 429
}

func (e *APIError) Error() string {
	return fmt.Sprintf("api: %d %s: %s", e.StatusCode, http.StatusText(e.StatusCode), e.Message)
}

// Client calls the API. When it answers 429, Client waits Retry-After and
// tries again, up to MaxRateLimitWaits times.
type Client struct {
	BaseURL           string
	HTTP              *http.Client // nil = http.DefaultClient
	MaxRateLimitWaits int          // 0 = 5
}

type Started struct {
	ID          string `json:"id"`
	MinPartSize int64  `json:"minPartSize"`
	MaxSize     int64  `json:"maxSize"`
	PartSize    int64  `json:"partSize"`
	PartCount   int    `json:"partCount"`
}

type PartURL struct {
	PartNumber int32  `json:"partNumber"`
	URL        string `json:"url"`
}

type Part struct {
	PartNumber int32  `json:"partNumber"`
	Size       int64  `json:"size"`
	ETag       string `json:"etag"`
}

type File struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Size        int64     `json:"size"`
	ContentType string    `json:"contentType"`
	CreatedAt   time.Time `json:"createdAt"`
}

// StartUpload opens a multipart upload. name is the original file name,
// kept by the API for display only; it may be empty.
func (c *Client) StartUpload(ctx context.Context, contentType string, size int64, name string) (Started, error) {
	var out Started
	err := c.call(ctx, http.MethodPost, "/uploads",
		map[string]any{"contentType": contentType, "size": size, "name": name}, &out)
	return out, err
}

func (c *Client) PartURLs(ctx context.Context, id string, numbers []int32) ([]PartURL, error) {
	var out struct {
		Parts []PartURL `json:"parts"`
	}
	err := c.call(ctx, http.MethodPost, "/uploads/"+url.PathEscape(id)+"/parts/urls",
		map[string]any{"partNumbers": numbers}, &out)
	return out.Parts, err
}

func (c *Client) ListParts(ctx context.Context, id string) ([]Part, error) {
	var out struct {
		Parts []Part `json:"parts"`
	}
	err := c.call(ctx, http.MethodGet, "/uploads/"+url.PathEscape(id)+"/parts", nil, &out)
	return out.Parts, err
}

func (c *Client) Complete(ctx context.Context, id string, totalParts int) (File, error) {
	var out File
	err := c.call(ctx, http.MethodPost, "/uploads/"+url.PathEscape(id)+"/complete",
		map[string]any{"totalParts": totalParts}, &out)
	return out, err
}

func (c *Client) Abort(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, "/uploads/"+url.PathEscape(id), nil, nil)
}

func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	waits := c.MaxRateLimitWaits
	if waits <= 0 {
		waits = 5
	}
	for attempt := 0; ; attempt++ {
		err := c.once(ctx, method, path, body, out)
		apiErr, ok := err.(*APIError)
		if !ok || apiErr.StatusCode != http.StatusTooManyRequests || attempt >= waits {
			return err
		}
		if err := sleep(ctx, apiErr.RetryAfter); err != nil {
			return err
		}
	}
}

func (c *Client) once(ctx context.Context, method, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = json.Unmarshal(raw, &e)
		apiErr := &APIError{StatusCode: resp.StatusCode, Message: e.Error}
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			apiErr.RetryAfter = time.Duration(secs) * time.Second
		}
		return apiErr
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// sleep waits d or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
