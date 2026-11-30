// Package storage is the object store rade keeps all its state in: an S3
// bucket in production, memory in tests.
//
// The interface is the subset of S3 the registry needs. Implementations
// must behave like S3 where it matters: keys sort bytewise in listings,
// every part of a multipart upload but the last is at least MinPartSize,
// and a missing object is reported as ErrNotFound.
package storage

import (
	"context"
	"errors"
	"io"
	"iter"
	"time"
)

// ErrNotFound reports a missing object or multipart upload. Errors from
// implementations wrap it, so test with errors.Is.
var ErrNotFound = errors.New("not found")

const (
	// MinPartSize is the smallest part S3 accepts in a multipart upload,
	// except for the last part.
	MinPartSize = 5 << 20
	// MaxParts is the most parts one multipart upload can have.
	MaxParts = 10000
)

// Info describes a stored object.
type Info struct {
	Key  string
	Size int64
	// ContentType is empty in listings: S3 does not return it there.
	ContentType  string
	LastModified time.Time
}

// Part is an uploaded part of a multipart upload, as CompleteMultipart
// needs it.
type Part struct {
	Number int32
	ETag   string
}

// Storage is a flat key-value object store.
type Storage interface {
	// Get opens an object for reading. The caller closes the reader.
	Get(ctx context.Context, key string) (io.ReadCloser, Info, error)
	Head(ctx context.Context, key string) (Info, error)
	// Put writes a whole object, replacing any previous one.
	Put(ctx context.Context, key string, data []byte, contentType string) error
	// Delete removes an object. A missing object is not an error.
	Delete(ctx context.Context, key string) error
	// List yields the objects whose keys start with prefix and sort after
	// startAfter (all of them if it is empty), in key order. Stop the
	// iteration early by breaking out of the loop.
	List(ctx context.Context, prefix, startAfter string) iter.Seq2[Info, error]
	// Copy duplicates an object server-side, content type included.
	Copy(ctx context.Context, src, dst string) error

	// CreateMultipart starts a multipart upload to key and returns its ID.
	CreateMultipart(ctx context.Context, key, contentType string) (string, error)
	// UploadPart uploads part number (1 to MaxParts).
	UploadPart(ctx context.Context, key, uploadID string, number int32, data []byte) (Part, error)
	// CompleteMultipart assembles the parts, in ascending order, into the
	// object.
	CompleteMultipart(ctx context.Context, key, uploadID string, parts []Part) error
	// AbortMultipart discards an upload and its parts.
	AbortMultipart(ctx context.Context, key, uploadID string) error
}

// Presigner is implemented by stores whose objects can be fetched straight
// from the backend with a time-limited URL.
type Presigner interface {
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// ReadAll reads a whole object. It suits small objects such as manifests
// and tag links.
func ReadAll(ctx context.Context, s Storage, key string) ([]byte, Info, error) {
	r, info, err := s.Get(ctx, key)
	if err != nil {
		return nil, Info{}, err
	}
	defer func() { _ = r.Close() }()
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, Info{}, err
	}
	return data, info, nil
}
