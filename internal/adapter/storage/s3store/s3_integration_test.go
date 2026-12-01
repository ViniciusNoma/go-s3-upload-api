//go:build integration

package s3store_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/adapter/storage/s3store"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/storagetest"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

const (
	image     = "rustfs/rustfs:latest" // S3-compatible drop-in for MinIO
	accessKey = "testaccess"
	secretKey = "testsecret123"
)

// startS3 starts a throwaway S3 container for the whole test.
func startS3(t *testing.T) string {
	t.Helper()
	ctx := context.Background()

	c, err := testcontainers.Run(ctx, image,
		testcontainers.WithExposedPorts("9000/tcp"),
		testcontainers.WithEnv(map[string]string{
			"RUSTFS_ACCESS_KEY": accessKey,
			"RUSTFS_SECRET_KEY": secretKey,
		}),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("9000/tcp").WithStartupTimeout(60*time.Second)),
	)
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatalf("start container: %v", err)
	}

	endpoint, err := c.PortEndpoint(ctx, "9000/tcp", "http")
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	return endpoint
}

var bucketSeq atomic.Int64

// newStore creates a fresh bucket per subtest for full isolation.
func newStore(t *testing.T, endpoint string) *s3store.Storage {
	t.Helper()
	ctx := context.Background()
	s, err := s3store.New(ctx, s3store.Options{
		Region:       "us-east-1",
		Bucket:       fmt.Sprintf("test-%d-%d", time.Now().Unix(), bucketSeq.Add(1)),
		Endpoint:     endpoint,
		AccessKey:    accessKey,
		SecretKey:    secretKey,
		UsePathStyle: true,
	})
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	// The server may need a moment before it accepts requests.
	deadline := time.Now().Add(15 * time.Second)
	for {
		if err = s.EnsureBucket(ctx); err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("ensure bucket: %v", err)
	}
	return s
}

func TestS3Storage_Contract(t *testing.T) {
	endpoint := startS3(t)

	storagetest.Run(t, func(t *testing.T) usecase.FileStorage {
		return newStore(t, endpoint)
	})

	t.Run("presigned URL downloads the file without credentials", func(t *testing.T) {
		s := newStore(t, endpoint)
		ctx := context.Background()
		if err := s.Put(ctx, "hello.txt", strings.NewReader("hi there"), 8, "text/plain"); err != nil {
			t.Fatal(err)
		}

		url, err := s.PresignGet(ctx, "hello.txt", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || string(body) != "hi there" {
			t.Fatalf("GET presigned = %d %q", resp.StatusCode, body)
		}
	})

	t.Run("EnsureBucket is idempotent", func(t *testing.T) {
		s := newStore(t, endpoint)
		if err := s.EnsureBucket(context.Background()); err != nil {
			t.Fatalf("second call: %v", err)
		}
	})
}

// uploadPartViaPresignedURL does exactly what a client does: an HTTP PUT of
// the raw bytes to the presigned URL, with no AWS credentials involved.
func uploadPartViaPresignedURL(t *testing.T, s storagetest.MultipartBackend, key, uploadID string, n int32, data []byte) {
	t.Helper()
	url, err := s.PresignUploadPart(context.Background(), key, uploadID, n, time.Minute)
	if err != nil {
		t.Fatalf("PresignUploadPart: %v", err)
	}
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT part %d: %v", n, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("PUT part %d: status %d: %s", n, resp.StatusCode, body)
	}
}

func TestS3Storage_MultipartContract(t *testing.T) {
	endpoint := startS3(t)

	storagetest.RunMultipart(t,
		func(t *testing.T) storagetest.MultipartBackend { return newStore(t, endpoint) },
		uploadPartViaPresignedURL)
}

func TestS3Storage_ConfigureAbortIncompleteUploads(t *testing.T) {
	endpoint := startS3(t)
	s := newStore(t, endpoint)
	ctx := context.Background()

	if err := s.ConfigureAbortIncompleteUploads(ctx, 2); err != nil {
		t.Fatalf("ConfigureAbortIncompleteUploads: %v", err)
	}
	days, err := s.AbortIncompleteUploadsDays(ctx)
	if err != nil || days != 2 {
		t.Fatalf("AbortIncompleteUploadsDays = %d, %v; want 2", days, err)
	}
}
