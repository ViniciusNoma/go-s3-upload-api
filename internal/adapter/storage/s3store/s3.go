// Package s3store implements usecase.FileStorage with the AWS SDK v2.
// It works with real AWS and with compatible servers (RustFS, MinIO, LocalStack).
package s3store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
	"github.com/ViniciusNoma/go-s3-upload-api/internal/usecase"
)

type Options struct {
	Region         string
	Bucket         string
	Endpoint       string // empty = AWS; e.g. http://rustfs:9000
	PublicEndpoint string // host used in presigned URLs; empty = Endpoint
	AccessKey      string // empty = default AWS chain (env, ~/.aws, IAM role)
	SecretKey      string
	UsePathStyle   bool // local servers need http://host/bucket/key
}

type Storage struct {
	client    *s3.Client
	presigner *s3.PresignClient
	bucket    string
}

func New(ctx context.Context, o Options) (*Storage, error) {
	loadOpts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(o.Region)}
	if o.AccessKey != "" {
		loadOpts = append(loadOpts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(o.AccessKey, o.SecretKey, "")))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}

	newClient := func(endpoint string) *s3.Client {
		return s3.NewFromConfig(cfg, func(opts *s3.Options) {
			if endpoint != "" {
				opts.BaseEndpoint = aws.String(endpoint)
			}
			opts.UsePathStyle = o.UsePathStyle
		})
	}

	// The URL signature includes the host. Inside Docker the API talks to
	// "http://rustfs:9000", but the browser needs "http://localhost:9000",
	// so the presigner gets its own client pointing at the public endpoint.
	public := o.PublicEndpoint
	if public == "" {
		public = o.Endpoint
	}

	return &Storage{
		client:    newClient(o.Endpoint),
		presigner: s3.NewPresignClient(newClient(public)),
		bucket:    o.Bucket,
	}, nil
}

// EnsureBucket creates the bucket if it does not exist yet.
func (s *Storage) EnsureBucket(ctx context.Context) error {
	if _, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(s.bucket)}); err == nil {
		return nil
	}
	_, err := s.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(s.bucket)})
	var owned *types.BucketAlreadyOwnedByYou
	if err != nil && !errors.As(err, &owned) {
		return fmt.Errorf("create bucket %q: %w", s.bucket, err)
	}
	return nil
}

func (s *Storage) Put(ctx context.Context, key string, body io.Reader, size int64, contentType string) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		Body:          body,
		ContentLength: aws.Int64(size),
		ContentType:   aws.String(contentType),
	})
	if err != nil {
		return fmt.Errorf("put object %q: %w", key, err)
	}
	return nil
}

func (s *Storage) Get(ctx context.Context, key string) (io.ReadCloser, domain.File, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, domain.File{}, mapErr(err)
	}
	return out.Body, domain.File{
		Key:          key,
		Size:         aws.ToInt64(out.ContentLength),
		ContentType:  aws.ToString(out.ContentType),
		LastModified: aws.ToTime(out.LastModified),
	}, nil
}

func (s *Storage) Stat(ctx context.Context, key string) (domain.File, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return domain.File{}, mapErr(err)
	}
	return domain.File{
		Key:          key,
		Size:         aws.ToInt64(out.ContentLength),
		ContentType:  aws.ToString(out.ContentType),
		LastModified: aws.ToTime(out.LastModified),
	}, nil
}

// List returns one page of objects in lexicographic order (guaranteed by
// ListObjectsV2). StartAfter makes every page cost the same, wherever it is:
// S3 starts right after that key instead of skipping from the beginning.
func (s *Storage) List(ctx context.Context, opts usecase.ListOptions) (usecase.ListPage, error) {
	in := &s3.ListObjectsV2Input{
		Bucket:  aws.String(s.bucket),
		Prefix:  aws.String(opts.Prefix),
		MaxKeys: aws.Int32(int32(opts.Limit)),
	}
	if opts.After != "" {
		in.StartAfter = aws.String(opts.After)
	}
	out, err := s.client.ListObjectsV2(ctx, in)
	if err != nil {
		return usecase.ListPage{}, fmt.Errorf("list objects: %w", err)
	}
	files := make([]domain.File, 0, len(out.Contents))
	for _, o := range out.Contents {
		files = append(files, domain.File{
			Key:          aws.ToString(o.Key),
			Size:         aws.ToInt64(o.Size),
			LastModified: aws.ToTime(o.LastModified),
		})
	}
	return usecase.ListPage{Files: files, More: aws.ToBool(out.IsTruncated)}, nil
}

func (s *Storage) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return fmt.Errorf("delete object %q: %w", key, err)
	}
	return nil
}

func (s *Storage) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := s.presigner.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("presign %q: %w", key, err)
	}
	return req.URL, nil
}

// mapErr translates SDK errors into domain errors.
func mapErr(err error) error {
	var (
		noSuchKey    *types.NoSuchKey
		notFound     *types.NotFound
		noSuchUpload *types.NoSuchUpload
		apiErr       smithy.APIError
	)
	switch {
	case errors.As(err, &noSuchKey), errors.As(err, &notFound):
		return domain.ErrNotFound
	case errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NoSuchKey" || apiErr.ErrorCode() == "NotFound"):
		return domain.ErrNotFound
	case errors.As(err, &noSuchUpload), errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchUpload":
		return domain.ErrUploadNotFound
	case errors.As(err, &apiErr) && apiErr.ErrorCode() == "EntityTooSmall":
		return fmt.Errorf("%w: %s", domain.ErrPartTooSmall, apiErr.ErrorMessage())
	}
	return err
}
