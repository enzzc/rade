package storage_test

import (
	"cmp"
	"io"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/enzzc/rade/internal/storage"
	"github.com/enzzc/rade/internal/storage/storagetest"
)

// newTestS3 returns a store for the S3 service the RADE_TEST_S3_*
// variables name, creating the bucket if needed, or skips the test.
// test/s3/run.sh starts a local service and sets them.
func newTestS3(t *testing.T) *storage.S3 {
	t.Helper()
	endpoint := os.Getenv("RADE_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("RADE_TEST_S3_ENDPOINT not set; see test/s3/run.sh")
	}
	cfg := storage.S3Config{
		Endpoint:  endpoint,
		Region:    cmp.Or(os.Getenv("RADE_TEST_S3_REGION"), "us-east-1"),
		Bucket:    cmp.Or(os.Getenv("RADE_TEST_S3_BUCKET"), "rade-test"),
		AccessKey: os.Getenv("RADE_TEST_S3_ACCESS_KEY"),
		SecretKey: os.Getenv("RADE_TEST_S3_SECRET_KEY"),
		PathStyle: true,
	}
	s, err := storage.NewS3(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateBucket(t.Context()); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	return s
}

func TestS3(t *testing.T) {
	s := newTestS3(t)
	storagetest.Run(t, s)
}

func TestS3CopyMultipart(t *testing.T) {
	s := newTestS3(t)
	ctx := t.Context()
	src, dst := "storagetest/copymultipart-src", "storagetest/copymultipart-dst"
	t.Cleanup(func() {
		_ = s.Delete(ctx, src)
		_ = s.Delete(ctx, dst)
	})
	data := storagetest.Blob(2*storage.MinPartSize + 100)
	if err := s.Put(ctx, src, data, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	if err := s.CopyMultipart(ctx, src, dst, storage.MinPartSize); err != nil {
		t.Fatalf("CopyMultipart: %v", err)
	}
	storagetest.CheckObject(t, s, dst, data, "application/octet-stream")
}

func TestS3Presign(t *testing.T) {
	s := newTestS3(t)
	ctx := t.Context()
	key := "storagetest/presign"
	t.Cleanup(func() { _ = s.Delete(ctx, key) })
	if err := s.Put(ctx, key, []byte("layer bytes"), ""); err != nil {
		t.Fatal(err)
	}
	u, err := s.PresignGet(ctx, key, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "layer bytes" {
		t.Fatalf("GET presigned URL: %s %q", resp.Status, body)
	}
}

func TestS3Lifecycle(t *testing.T) {
	s := newTestS3(t)
	ctx := t.Context()
	if _, err := s.Lifecycle(ctx); err != nil {
		t.Skipf("service does not support lifecycle rules: %v", err)
	}
	if err := s.SetLifecycleRule(ctx, storage.UploadsRule); err != nil {
		t.Fatalf("SetLifecycleRule: %v", err)
	}
	// Setting it twice replaces the rule rather than adding another.
	if err := s.SetLifecycleRule(ctx, storage.UploadsRule); err != nil {
		t.Fatalf("SetLifecycleRule again: %v", err)
	}
	rules, err := s.Lifecycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rules {
		if r.ID == storage.UploadsRule.ID {
			n++
		}
	}
	if n != 1 || !slices.Contains(rules, storage.UploadsRule) {
		t.Errorf("rules = %+v, want %+v once", rules, storage.UploadsRule)
	}
}
