package storage

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"iter"
	"slices"
	"strings"
	"sync"
	"time"
)

// Memory is an in-memory Storage for tests. It enforces the S3 rules the
// registry depends on, such as the minimum part size.
type Memory struct {
	// Now stamps LastModified. It defaults to time.Now; tests set it to
	// control object ages.
	Now func() time.Time

	mu      sync.Mutex
	objects map[string]memObject
	uploads map[string]*memUpload
}

type memObject struct {
	data        []byte
	contentType string
	modified    time.Time
}

type memUpload struct {
	key         string
	contentType string
	parts       map[int32][]byte
}

// NewMemory returns an empty store.
func NewMemory() *Memory {
	return &Memory{
		Now:     time.Now,
		objects: map[string]memObject{},
		uploads: map[string]*memUpload{},
	}
}

func (m *Memory) info(key string, o memObject) Info {
	return Info{Key: key, Size: int64(len(o.data)), ContentType: o.contentType, LastModified: o.modified}
}

func notFound(what string) error {
	return fmt.Errorf("%s: %w", what, ErrNotFound)
}

// Get implements Storage.
func (m *Memory) Get(ctx context.Context, key string) (io.ReadCloser, Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return nil, Info{}, notFound(key)
	}
	return io.NopCloser(bytes.NewReader(o.data)), m.info(key, o), nil
}

// Head implements Storage.
func (m *Memory) Head(ctx context.Context, key string) (Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	if !ok {
		return Info{}, notFound(key)
	}
	return m.info(key, o), nil
}

// Put implements Storage.
func (m *Memory) Put(ctx context.Context, key string, data []byte, contentType string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = memObject{data: bytes.Clone(data), contentType: contentType, modified: m.Now()}
	return nil
}

// Delete implements Storage.
func (m *Memory) Delete(ctx context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	return nil
}

// List implements Storage. It lists a snapshot taken when iteration
// starts.
func (m *Memory) List(ctx context.Context, prefix, startAfter string) iter.Seq2[Info, error] {
	return func(yield func(Info, error) bool) {
		m.mu.Lock()
		var infos []Info
		for k, o := range m.objects {
			if strings.HasPrefix(k, prefix) && k > startAfter {
				info := m.info(k, o)
				info.ContentType = ""
				infos = append(infos, info)
			}
		}
		m.mu.Unlock()
		slices.SortFunc(infos, func(a, b Info) int { return cmp.Compare(a.Key, b.Key) })
		for _, info := range infos {
			if err := ctx.Err(); err != nil {
				yield(Info{}, err)
				return
			}
			if !yield(info, nil) {
				return
			}
		}
	}
}

// Copy implements Storage.
func (m *Memory) Copy(ctx context.Context, src, dst string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[src]
	if !ok {
		return notFound(src)
	}
	o.modified = m.Now()
	m.objects[dst] = o
	return nil
}

// CreateMultipart implements Storage.
func (m *Memory) CreateMultipart(ctx context.Context, key, contentType string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := rand.Text()
	m.uploads[id] = &memUpload{key: key, contentType: contentType, parts: map[int32][]byte{}}
	return id, nil
}

func (m *Memory) upload(key, id string) (*memUpload, error) {
	u, ok := m.uploads[id]
	if !ok || u.key != key {
		return nil, notFound("upload " + id)
	}
	return u, nil
}

func etag(data []byte) string {
	sum := md5.Sum(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// UploadPart implements Storage.
func (m *Memory) UploadPart(ctx context.Context, key, uploadID string, number int32, data []byte) (Part, error) {
	if number < 1 || number > MaxParts {
		return Part{}, fmt.Errorf("part number %d out of range", number)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	u, err := m.upload(key, uploadID)
	if err != nil {
		return Part{}, err
	}
	u.parts[number] = bytes.Clone(data)
	return Part{Number: number, ETag: etag(data)}, nil
}

// CompleteMultipart implements Storage.
func (m *Memory) CompleteMultipart(ctx context.Context, key, uploadID string, parts []Part) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, err := m.upload(key, uploadID)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return fmt.Errorf("complete %s: no parts", key)
	}
	var buf bytes.Buffer
	for i, p := range parts {
		if i > 0 && p.Number <= parts[i-1].Number {
			return fmt.Errorf("complete %s: parts not in ascending order", key)
		}
		data, ok := u.parts[p.Number]
		if !ok || etag(data) != p.ETag {
			return fmt.Errorf("complete %s: part %d: %w", key, p.Number, ErrNotFound)
		}
		if i < len(parts)-1 && len(data) < MinPartSize {
			return fmt.Errorf("complete %s: part %d is %d bytes, below the %d minimum", key, p.Number, len(data), MinPartSize)
		}
		buf.Write(data)
	}
	m.objects[key] = memObject{data: buf.Bytes(), contentType: u.contentType, modified: m.Now()}
	delete(m.uploads, uploadID)
	return nil
}

// AbortMultipart implements Storage.
func (m *Memory) AbortMultipart(ctx context.Context, key, uploadID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.upload(key, uploadID); err != nil {
		return err
	}
	delete(m.uploads, uploadID)
	return nil
}

// Uploads reports how many multipart uploads are open, for tests that
// check nothing is left behind.
func (m *Memory) Uploads() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.uploads)
}
