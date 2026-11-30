package storage

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// CreateBucket creates the store's bucket unless it exists. Only tests
// need it: in production the bucket is made outside rade.
func (s *S3) CreateBucket(ctx context.Context) error {
	_, err := s.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &s.bucket})
	switch apiCode(err) {
	case "BucketAlreadyOwnedByYou", "BucketAlreadyExists":
		return nil
	}
	return err
}
