package storage

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// S3Config locates a bucket on an S3-compatible service.
type S3Config struct {
	// Endpoint is the service's base URL, such as https://s3.example.com.
	Endpoint  string
	Region    string
	Bucket    string
	AccessKey string
	SecretKey string
	// PathStyle puts the bucket in the URL path rather than the host name.
	// Most services other than AWS need it.
	PathStyle bool
}

const (
	// maxCopySize is the largest object a single CopyObject call can copy.
	maxCopySize = 5 << 30
	// copyPartSize is the part size Copy uses above maxCopySize.
	copyPartSize = 512 << 20
)

// S3 is a Storage backed by a bucket on an S3-compatible service.
type S3 struct {
	client  *s3.Client
	presign *s3.PresignClient
	bucket  string
}

// NewS3 returns a store for the bucket cfg names. It makes no request.
func NewS3(cfg S3Config) (*S3, error) {
	if cfg.Endpoint == "" || cfg.Region == "" || cfg.Bucket == "" {
		return nil, errors.New("s3: endpoint, region and bucket are required")
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("s3: access key and secret key are required")
	}
	client := s3.New(s3.Options{
		BaseEndpoint: aws.String(cfg.Endpoint),
		Region:       cfg.Region,
		UsePathStyle: cfg.PathStyle,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		// Since 2025 the SDK adds CRC checksums to every upload by default,
		// which many S3-compatible services reject. Send them only where
		// the API requires one.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
	return &S3{client: client, presign: s3.NewPresignClient(client), bucket: cfg.Bucket}, nil
}

// apiCode returns the S3 error code in err, or "" if it has none.
func apiCode(err error) string {
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		return apiErr.ErrorCode()
	}
	return ""
}

// mapErr turns the service's "no such key" and "no such upload" errors into
// ErrNotFound. A missing bucket stays a plain error: it is a configuration
// problem, not a missing object.
func mapErr(op, key string, err error) error {
	if err == nil {
		return nil
	}
	switch apiCode(err) {
	case "NoSuchKey", "NotFound", "NoSuchUpload":
		return fmt.Errorf("%s %s: %w", op, key, ErrNotFound)
	case "":
		// HEAD responses have no body, so some services' 404s carry no
		// code.
		if respErr, ok := errors.AsType[*smithyhttp.ResponseError](err); ok && respErr.HTTPStatusCode() == http.StatusNotFound {
			return fmt.Errorf("%s %s: %w", op, key, ErrNotFound)
		}
	}
	return fmt.Errorf("%s %s: %w", op, key, err)
}

// Get implements Storage.
func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, Info, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return nil, Info{}, mapErr("get", key, err)
	}
	return out.Body, Info{
		Key:          key,
		Size:         aws.ToInt64(out.ContentLength),
		ContentType:  aws.ToString(out.ContentType),
		LastModified: aws.ToTime(out.LastModified),
	}, nil
}

// Head implements Storage.
func (s *S3) Head(ctx context.Context, key string) (Info, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return Info{}, mapErr("head", key, err)
	}
	return Info{
		Key:          key,
		Size:         aws.ToInt64(out.ContentLength),
		ContentType:  aws.ToString(out.ContentType),
		LastModified: aws.ToTime(out.LastModified),
	}, nil
}

// Put implements Storage.
func (s *S3) Put(ctx context.Context, key string, data []byte, contentType string) error {
	_, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        &s.bucket,
		Key:           &key,
		Body:          bytes.NewReader(data),
		ContentLength: aws.Int64(int64(len(data))),
		ContentType:   nonEmpty(contentType),
	})
	return mapErr("put", key, err)
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Delete implements Storage.
func (s *S3) Delete(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	if err = mapErr("delete", key, err); errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// List implements Storage.
func (s *S3) List(ctx context.Context, prefix, startAfter string) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		in := &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: nonEmpty(prefix), StartAfter: nonEmpty(startAfter)}
		pages := s3.NewListObjectsV2Paginator(s.client, in)
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				yield(Info{}, mapErr("list", prefix, err))
				return
			}
			for _, o := range page.Contents {
				info := Info{
					Key:          aws.ToString(o.Key),
					Size:         aws.ToInt64(o.Size),
					LastModified: aws.ToTime(o.LastModified),
				}
				if !yield(info, nil) {
					return
				}
			}
		}
	}
}

// copySource is the x-amz-copy-source value for key: the bucket and the
// URL-escaped key.
func (s *S3) copySource(key string) *string {
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return aws.String(s.bucket + "/" + strings.Join(segs, "/"))
}

// Copy implements Storage. Objects above 5 GiB, the CopyObject limit, are
// copied part by part with CopyMultipart.
func (s *S3) Copy(ctx context.Context, src, dst string) error {
	info, err := s.Head(ctx, src)
	if err != nil {
		return err
	}
	if info.Size > maxCopySize {
		return s.CopyMultipart(ctx, src, dst, copyPartSize)
	}
	_, err = s.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:     &s.bucket,
		Key:        &dst,
		CopySource: s.copySource(src),
	})
	return mapErr("copy", src, err)
}

// CopyMultipart copies src to dst server-side with UploadPartCopy, in
// parts of partSize bytes. Copy uses it for objects too big for
// CopyObject; it is exported so the probe can exercise it on small ones.
func (s *S3) CopyMultipart(ctx context.Context, src, dst string, partSize int64) error {
	if partSize < MinPartSize {
		return fmt.Errorf("copy %s: part size %d below the %d minimum", src, partSize, MinPartSize)
	}
	info, err := s.Head(ctx, src)
	if err != nil {
		return err
	}
	if info.Size == 0 {
		// A byte range cannot name zero bytes; CopyObject handles these.
		return fmt.Errorf("copy %s: empty object", src)
	}
	if (info.Size+partSize-1)/partSize > MaxParts {
		return fmt.Errorf("copy %s: %d bytes need more than %d parts of %d bytes", src, info.Size, MaxParts, partSize)
	}
	id, err := s.CreateMultipart(ctx, dst, info.ContentType)
	if err != nil {
		return err
	}
	var parts []Part
	for off, n := int64(0), int32(1); off < info.Size; off, n = off+partSize, n+1 {
		end := min(off+partSize, info.Size) - 1
		out, err := s.client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
			Bucket:          &s.bucket,
			Key:             &dst,
			UploadId:        &id,
			PartNumber:      aws.Int32(n),
			CopySource:      s.copySource(src),
			CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", off, end)),
		})
		if err != nil {
			_ = s.AbortMultipart(context.WithoutCancel(ctx), dst, id)
			return mapErr("copy part", src, err)
		}
		parts = append(parts, Part{Number: n, ETag: aws.ToString(out.CopyPartResult.ETag)})
	}
	if err := s.CompleteMultipart(ctx, dst, id, parts); err != nil {
		_ = s.AbortMultipart(context.WithoutCancel(ctx), dst, id)
		return err
	}
	return nil
}

// CreateMultipart implements Storage.
func (s *S3) CreateMultipart(ctx context.Context, key, contentType string) (string, error) {
	out, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket:      &s.bucket,
		Key:         &key,
		ContentType: nonEmpty(contentType),
	})
	if err != nil {
		return "", mapErr("create upload", key, err)
	}
	return aws.ToString(out.UploadId), nil
}

// UploadPart implements Storage.
func (s *S3) UploadPart(ctx context.Context, key, uploadID string, number int32, data []byte) (Part, error) {
	out, err := s.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        &s.bucket,
		Key:           &key,
		UploadId:      &uploadID,
		PartNumber:    aws.Int32(number),
		Body:          bytes.NewReader(data),
		ContentLength: aws.Int64(int64(len(data))),
	})
	if err != nil {
		return Part{}, mapErr("upload part", key, err)
	}
	return Part{Number: number, ETag: aws.ToString(out.ETag)}, nil
}

// CompleteMultipart implements Storage.
func (s *S3) CompleteMultipart(ctx context.Context, key, uploadID string, parts []Part) error {
	completed := make([]types.CompletedPart, len(parts))
	for i, p := range parts {
		completed[i] = types.CompletedPart{PartNumber: aws.Int32(p.Number), ETag: aws.String(p.ETag)}
	}
	_, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          &s.bucket,
		Key:             &key,
		UploadId:        &uploadID,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed},
	})
	return mapErr("complete upload", key, err)
}

// AbortMultipart implements Storage.
func (s *S3) AbortMultipart(ctx context.Context, key, uploadID string) error {
	_, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   &s.bucket,
		Key:      &key,
		UploadId: &uploadID,
	})
	return mapErr("abort upload", key, err)
}

// PresignGet implements Presigner.
func (s *S3) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("presign %s: %w", key, err)
	}
	return req.URL, nil
}

// LifecycleRule is the part of a bucket lifecycle rule rade reads and
// writes. Zero days means the rule has no such action.
type LifecycleRule struct {
	ID      string
	Prefix  string
	Enabled bool
	// ExpireDays deletes objects this many days after they were written.
	ExpireDays int32
	// AbortDays aborts multipart uploads this many days after they began.
	AbortDays int32
}

// UploadsRule is the lifecycle rule rade wants: anything under uploads/,
// the staging area for blob uploads, expires after a day, and so do
// multipart uploads left unfinished there.
var UploadsRule = LifecycleRule{ID: "rade-uploads", Prefix: "uploads/", Enabled: true, ExpireDays: 1, AbortDays: 1}

// Lifecycle returns the bucket's lifecycle rules: none if it has no
// lifecycle configuration.
func (s *S3) Lifecycle(ctx context.Context) ([]LifecycleRule, error) {
	out, err := s.client.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: &s.bucket})
	if err != nil {
		if apiCode(err) == "NoSuchLifecycleConfiguration" {
			return nil, nil
		}
		return nil, fmt.Errorf("get lifecycle: %w", err)
	}
	rules := make([]LifecycleRule, 0, len(out.Rules))
	for _, r := range out.Rules {
		rule := LifecycleRule{ID: aws.ToString(r.ID), Enabled: r.Status == types.ExpirationStatusEnabled}
		if r.Filter != nil && r.Filter.Prefix != nil {
			rule.Prefix = *r.Filter.Prefix
		} else if r.Prefix != nil { //nolint:staticcheck // older services still return the deprecated field
			rule.Prefix = *r.Prefix //nolint:staticcheck
		}
		if r.Expiration != nil {
			rule.ExpireDays = aws.ToInt32(r.Expiration.Days)
		}
		if r.AbortIncompleteMultipartUpload != nil {
			rule.AbortDays = aws.ToInt32(r.AbortIncompleteMultipartUpload.DaysAfterInitiation)
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// SetLifecycleRule adds rule to the bucket's lifecycle configuration,
// replacing a rule with the same ID. S3 only replaces whole
// configurations, so other rules are read and written back; rules with
// filters or actions beyond what LifecycleRule holds would lose them, and
// SetLifecycleRule refuses to touch such a configuration.
func (s *S3) SetLifecycleRule(ctx context.Context, rule LifecycleRule) error {
	out, err := s.client.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: &s.bucket})
	var existing []types.LifecycleRule
	if err != nil {
		if apiCode(err) != "NoSuchLifecycleConfiguration" {
			return fmt.Errorf("get lifecycle: %w", err)
		}
	} else {
		existing = out.Rules
	}
	rules := []types.LifecycleRule{toSDKRule(rule)}
	for _, r := range existing {
		if aws.ToString(r.ID) == rule.ID {
			continue
		}
		if !simpleRule(r) {
			return fmt.Errorf("bucket has lifecycle rule %q that rade cannot rewrite without losing parts of it; add rule %q by hand", aws.ToString(r.ID), rule.ID)
		}
		rules = append(rules, r)
	}
	_, err = s.client.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket:                 &s.bucket,
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: rules},
	}, s3.WithAPIOptions(addContentMD5))
	if err != nil {
		return fmt.Errorf("put lifecycle: %w", err)
	}
	return nil
}

func toSDKRule(rule LifecycleRule) types.LifecycleRule {
	r := types.LifecycleRule{
		ID:     aws.String(rule.ID),
		Status: types.ExpirationStatusDisabled,
		Filter: &types.LifecycleRuleFilter{Prefix: aws.String(rule.Prefix)},
	}
	if rule.Enabled {
		r.Status = types.ExpirationStatusEnabled
	}
	if rule.ExpireDays > 0 {
		r.Expiration = &types.LifecycleExpiration{Days: aws.Int32(rule.ExpireDays)}
	}
	if rule.AbortDays > 0 {
		r.AbortIncompleteMultipartUpload = &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(rule.AbortDays)}
	}
	return r
}

// simpleRule reports whether r holds nothing beyond what LifecycleRule
// keeps, so writing it back unchanged loses nothing.
func simpleRule(r types.LifecycleRule) bool {
	if r.Filter != nil && (r.Filter.And != nil || r.Filter.Tag != nil ||
		r.Filter.ObjectSizeGreaterThan != nil || r.Filter.ObjectSizeLessThan != nil) {
		return false
	}
	if r.Expiration != nil && (r.Expiration.Date != nil || r.Expiration.ExpiredObjectDeleteMarker != nil) {
		return false
	}
	return len(r.Transitions) == 0 && len(r.NoncurrentVersionTransitions) == 0 && r.NoncurrentVersionExpiration == nil
}

// addContentMD5 sets Content-MD5 on a request. S3 requires an integrity
// header on lifecycle writes; the SDK now sends a CRC32 checksum, which
// AWS accepts but some S3-compatible services do not know, so send the
// MD5 they expect as well.
func addContentMD5(stack *middleware.Stack) error {
	return stack.Build.Add(middleware.BuildMiddlewareFunc("radeContentMD5",
		func(ctx context.Context, in middleware.BuildInput, next middleware.BuildHandler) (middleware.BuildOutput, middleware.Metadata, error) {
			req, ok := in.Request.(*smithyhttp.Request)
			if ok && req.GetStream() != nil {
				h := md5.New()
				if _, err := io.Copy(h, req.GetStream()); err != nil {
					return middleware.BuildOutput{}, middleware.Metadata{}, err
				}
				if err := req.RewindStream(); err != nil {
					return middleware.BuildOutput{}, middleware.Metadata{}, err
				}
				req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(h.Sum(nil)))
			}
			return next.HandleBuild(ctx, in)
		}), middleware.After)
}
