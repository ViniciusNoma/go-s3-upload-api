package s3store

import (
	"context"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/ViniciusNoma/go-s3-upload-api/internal/domain"
)

func (s *Storage) CreateMultipart(ctx context.Context, key, contentType string) (string, error) {
	out, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
		// The object's Content-Type is fixed here; parts cannot change it later.
		ContentType: aws.String(contentType),
	})
	if err != nil {
		return "", fmt.Errorf("create multipart upload %q: %w", key, err)
	}
	return aws.ToString(out.UploadId), nil
}

func (s *Storage) PresignUploadPart(ctx context.Context, key, uploadID string, partNumber int32, ttl time.Duration) (string, error) {
	req, err := s.presigner.PresignUploadPart(ctx, &s3.UploadPartInput{
		Bucket:     aws.String(s.bucket),
		Key:        aws.String(key),
		UploadId:   aws.String(uploadID),
		PartNumber: aws.Int32(partNumber),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("presign part %d of %q: %w", partNumber, key, err)
	}
	return req.URL, nil
}

// ListParts walks every page (S3 returns at most 1000 parts per call).
func (s *Storage) ListParts(ctx context.Context, key, uploadID string) ([]domain.Part, error) {
	parts := []domain.Part{}
	p := s3.NewListPartsPaginator(s.client, &s3.ListPartsInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, mapErr(err)
		}
		for _, part := range page.Parts {
			parts = append(parts, domain.Part{
				Number: aws.ToInt32(part.PartNumber),
				Size:   aws.ToInt64(part.Size),
				ETag:   aws.ToString(part.ETag),
			})
		}
	}
	return parts, nil
}

func (s *Storage) CompleteMultipart(ctx context.Context, key, uploadID string, parts []domain.Part) error {
	completed := make([]types.CompletedPart, len(parts))
	for i, p := range parts {
		completed[i] = types.CompletedPart{PartNumber: aws.Int32(p.Number), ETag: aws.String(p.ETag)}
	}
	_, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          aws.String(s.bucket),
		Key:             aws.String(key),
		UploadId:        aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed},
	})
	if err != nil {
		return mapErr(err)
	}
	return nil
}

func (s *Storage) AbortMultipart(ctx context.Context, key, uploadID string) error {
	_, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(key),
		UploadId: aws.String(uploadID),
	})
	if err != nil {
		return mapErr(err)
	}
	return nil
}

const abortIncompleteRuleID = "abort-incomplete-multipart-uploads"

// ConfigureAbortIncompleteUploads installs a bucket lifecycle rule that makes
// the storage discard multipart uploads left unfinished for the given days.
// Without it, parts of abandoned uploads are kept (and billed) forever while
// staying invisible in object listings.
//
// Note: it replaces the bucket's lifecycle configuration, which is fine for a
// bucket owned by this service.
func (s *Storage) ConfigureAbortIncompleteUploads(ctx context.Context, days int32) error {
	_, err := s.client.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: aws.String(s.bucket),
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{
			Rules: []types.LifecycleRule{{
				ID:     aws.String(abortIncompleteRuleID),
				Status: types.ExpirationStatusEnabled,
				Filter: &types.LifecycleRuleFilter{Prefix: aws.String("")},
				AbortIncompleteMultipartUpload: &types.AbortIncompleteMultipartUpload{
					DaysAfterInitiation: aws.Int32(days),
				},
			}},
		},
	})
	if err != nil {
		return fmt.Errorf("configure lifecycle on %q: %w", s.bucket, err)
	}
	return nil
}

// AbortIncompleteUploadsDays reads back the rule installed by
// ConfigureAbortIncompleteUploads (0 when absent).
func (s *Storage) AbortIncompleteUploadsDays(ctx context.Context) (int32, error) {
	out, err := s.client.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{
		Bucket: aws.String(s.bucket),
	})
	if err != nil {
		return 0, fmt.Errorf("get lifecycle of %q: %w", s.bucket, err)
	}
	for _, r := range out.Rules {
		if aws.ToString(r.ID) == abortIncompleteRuleID && r.AbortIncompleteMultipartUpload != nil {
			return aws.ToInt32(r.AbortIncompleteMultipartUpload.DaysAfterInitiation), nil
		}
	}
	return 0, nil
}
