// Package probe checks that a bucket supports everything rade needs, so
// a service's gaps show up before the first push rather than during it.
//
// It writes only under rade-probe/<random>/ and deletes what it wrote.
package probe

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/enzzc/rade/internal/storage"
)

// Status is the outcome of one check.
type Status int

const (
	// OK means the service behaves as rade needs.
	OK Status = iota
	// Warn means rade works, with a caveat the detail explains.
	Warn
	// Fail means rade cannot work on this service as it stands.
	Fail
	// Skip means the store cannot run the check (it has no such feature).
	Skip
)

func (s Status) String() string {
	return [...]string{"ok", "WARN", "FAIL", "skip"}[s]
}

// Result is the outcome of one check.
type Result struct {
	Check  string
	Status Status
	Detail string
}

// The optional abilities the probe checks when the store has them.
type (
	multipartCopier interface {
		CopyMultipart(ctx context.Context, src, dst string, partSize int64) error
	}
	lifecycler interface {
		Lifecycle(ctx context.Context) ([]storage.LifecycleRule, error)
	}
)

// Prober runs the checks.
type Prober struct {
	// HTTPClient fetches presigned URLs. It defaults to a client with a
	// 30-second timeout.
	HTTPClient *http.Client
	// Settle bounds how long the probe waits for a write to show up in
	// listings. It defaults to 10 seconds.
	Settle time.Duration
}

type run struct {
	p       *Prober
	s       storage.Storage
	prefix  string
	results []Result
}

func (r *run) add(check string, status Status, format string, args ...any) {
	r.results = append(r.results, Result{Check: check, Status: status, Detail: fmt.Sprintf(format, args...)})
}

// Run checks s and returns one result per check, in order.
func (p *Prober) Run(ctx context.Context, s storage.Storage) []Result {
	r := &run{p: p, s: s, prefix: "rade-probe/" + rand.Text() + "/"}
	defer r.cleanup()

	// Nothing else can work if a plain write and read back does not.
	if !r.writeRead(ctx) {
		return r.results
	}
	r.missing(ctx)
	r.overwrite(ctx)
	r.list(ctx)
	r.delete(ctx)
	r.multipart(ctx)
	r.abort(ctx)
	r.copy(ctx)
	r.copyMultipart(ctx)
	r.presign(ctx)
	r.lifecycle(ctx)
	return r.results
}

func (r *run) cleanup() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for info, err := range r.s.List(ctx, r.prefix, "") {
		if err != nil {
			return
		}
		_ = r.s.Delete(ctx, info.Key)
	}
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

const manifestType = "application/vnd.oci.image.manifest.v1+json"

// readBack reads key and reports how it differs from want and wantType,
// or "" if it does not.
func (r *run) readBack(ctx context.Context, key string, want []byte, wantType string) (string, error) {
	got, info, err := storage.ReadAll(ctx, r.s, key)
	if err != nil {
		return "", err
	}
	switch {
	case !bytes.Equal(got, want):
		return fmt.Sprintf("read %d bytes (sha256 %x), wrote %d (sha256 %x)", len(got), sha256.Sum256(got), len(want), sha256.Sum256(want)), nil
	case info.ContentType != wantType:
		return fmt.Sprintf("content type %q, wrote %q", info.ContentType, wantType), nil
	}
	return "", nil
}

func (r *run) writeRead(ctx context.Context) bool {
	const check = "write and read"
	key := r.prefix + "manifest"
	data := randomBytes(2000)
	if err := r.s.Put(ctx, key, data, manifestType); err != nil {
		r.add(check, Fail, "%v", err)
		return false
	}
	diff, err := r.readBack(ctx, key, data, manifestType)
	switch {
	case err != nil:
		r.add(check, Fail, "%v", err)
		return false
	case diff != "":
		r.add(check, Fail, "%s", diff)
		return false
	}
	info, err := r.s.Head(ctx, key)
	switch {
	case err != nil:
		r.add(check, Fail, "head: %v", err)
	case info.Size != int64(len(data)) || info.ContentType != manifestType:
		r.add(check, Fail, "head says %d bytes of %q, wrote %d of %q", info.Size, info.ContentType, len(data), manifestType)
	default:
		r.add(check, OK, "")
	}
	return true
}

func (r *run) missing(ctx context.Context) {
	const check = "missing objects"
	key := r.prefix + "never-written"
	if _, err := r.s.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		r.add(check, Fail, "head of a missing object: %v, want a 404", err)
		return
	}
	if _, _, err := r.s.Get(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		r.add(check, Fail, "get of a missing object: %v, want NoSuchKey", err)
		return
	}
	r.add(check, OK, "")
}

// overwrite checks that a rewritten object reads back new at once, as a
// retagged image must.
func (r *run) overwrite(ctx context.Context) {
	const check = "read after overwrite"
	key := r.prefix + "tag"
	const rounds = 5
	stale := 0
	for i := range rounds {
		want := fmt.Appendf(nil, "sha256:%064d", i)
		if err := r.s.Put(ctx, key, want, "text/plain"); err != nil {
			r.add(check, Fail, "%v", err)
			return
		}
		diff, err := r.readBack(ctx, key, want, "text/plain")
		if err != nil {
			r.add(check, Fail, "%v", err)
			return
		}
		if diff != "" {
			stale++
		}
	}
	if stale > 0 {
		r.add(check, Warn, "%d of %d reads right after an overwrite returned the old value: a pull just after re-pushing a tag can get the previous image", stale, rounds)
		return
	}
	r.add(check, OK, "")
}

// list checks that listings are complete, ordered and honour startAfter,
// and how long new objects take to show up in them.
func (r *run) list(ctx context.Context) {
	const check = "list"
	p := r.prefix + "list/"
	keys := []string{p + "a", p + "b", p + "c"}
	for _, k := range keys {
		if err := r.s.Put(ctx, k, []byte(k), ""); err != nil {
			r.add(check, Fail, "%v", err)
			return
		}
	}
	collect := func(after string) ([]string, error) {
		var got []string
		for info, err := range r.s.List(ctx, p, after) {
			if err != nil {
				return nil, err
			}
			got = append(got, info.Key)
		}
		return got, nil
	}

	start := time.Now()
	settle := cmp.Or(r.p.Settle, 10*time.Second)
	var got []string
	for {
		var err error
		if got, err = collect(""); err != nil {
			r.add(check, Fail, "%v", err)
			return
		}
		if len(got) >= len(keys) || time.Since(start) > settle {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	lag := time.Since(start)
	if !slices.Equal(got, keys) {
		r.add(check, Fail, "listed %q after %s, want %q", got, lag.Round(time.Millisecond), keys)
		return
	}
	after, err := collect(keys[0])
	if err != nil {
		r.add(check, Fail, "start-after: %v", err)
		return
	}
	if !slices.Equal(after, keys[1:]) {
		r.add(check, Fail, "listing after %q gave %q, want %q", keys[0], after, keys[1:])
		return
	}
	if lag > time.Second {
		r.add(check, Warn, "new objects took %s to appear in listings: tag lists lag behind pushes", lag.Round(100*time.Millisecond))
		return
	}
	r.add(check, OK, "")
}

func (r *run) delete(ctx context.Context) {
	const check = "delete"
	key := r.prefix + "doomed"
	if err := r.s.Put(ctx, key, []byte("x"), ""); err != nil {
		r.add(check, Fail, "%v", err)
		return
	}
	if err := r.s.Delete(ctx, key); err != nil {
		r.add(check, Fail, "%v", err)
		return
	}
	if _, err := r.s.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		r.add(check, Warn, "object still there right after delete (%v)", err)
		return
	}
	if err := r.s.Delete(ctx, key); err != nil {
		r.add(check, Fail, "deleting a missing object: %v", err)
		return
	}
	r.add(check, OK, "")
}

// multipart uploads a blob in two parts, the way a layer push does.
func (r *run) multipart(ctx context.Context) {
	const check = "multipart upload"
	const layerType = "application/vnd.oci.image.layer.v1.tar+gzip"
	key := r.prefix + "layer"
	id, err := r.s.CreateMultipart(ctx, key, layerType)
	if err != nil {
		r.add(check, Fail, "%v", err)
		return
	}
	data := randomBytes(storage.MinPartSize + 1000)
	var parts []storage.Part
	for i, chunk := range [][]byte{data[:storage.MinPartSize], data[storage.MinPartSize:]} {
		part, err := r.s.UploadPart(ctx, key, id, int32(i+1), chunk)
		if err != nil {
			_ = r.s.AbortMultipart(ctx, key, id)
			r.add(check, Fail, "%v", err)
			return
		}
		parts = append(parts, part)
	}
	if err := r.s.CompleteMultipart(ctx, key, id, parts); err != nil {
		_ = r.s.AbortMultipart(ctx, key, id)
		r.add(check, Fail, "%v", err)
		return
	}
	diff, err := r.readBack(ctx, key, data, layerType)
	switch {
	case err != nil:
		r.add(check, Fail, "%v", err)
	case diff != "":
		r.add(check, Fail, "%s", diff)
	default:
		r.add(check, OK, "")
	}
}

func (r *run) abort(ctx context.Context) {
	const check = "abort upload"
	key := r.prefix + "aborted"
	id, err := r.s.CreateMultipart(ctx, key, "")
	if err != nil {
		r.add(check, Fail, "%v", err)
		return
	}
	part, err := r.s.UploadPart(ctx, key, id, 1, randomBytes(1000))
	if err != nil {
		r.add(check, Fail, "%v", err)
		return
	}
	if err := r.s.AbortMultipart(ctx, key, id); err != nil {
		r.add(check, Fail, "%v", err)
		return
	}
	if err := r.s.CompleteMultipart(ctx, key, id, []storage.Part{part}); err == nil {
		r.add(check, Warn, "an aborted upload could still be completed")
		return
	}
	r.add(check, OK, "")
}

// copy checks the server-side copy that moves a finished upload to its
// digest's key.
func (r *run) copy(ctx context.Context) {
	const check = "copy"
	src, dst := r.prefix+"copy-src", r.prefix+"copy-dst"
	data := randomBytes(3000)
	if err := r.s.Put(ctx, src, data, manifestType); err != nil {
		r.add(check, Fail, "%v", err)
		return
	}
	if err := r.s.Copy(ctx, src, dst); err != nil {
		r.add(check, Fail, "%v", err)
		return
	}
	diff, err := r.readBack(ctx, dst, data, manifestType)
	switch {
	case err != nil:
		r.add(check, Fail, "%v", err)
	case diff != "":
		r.add(check, Fail, "%s", diff)
	default:
		r.add(check, OK, "")
	}
}

// copyMultipart checks UploadPartCopy, which copies blobs above 5 GiB.
func (r *run) copyMultipart(ctx context.Context) {
	const check = "multipart copy"
	c, ok := r.s.(multipartCopier)
	if !ok {
		r.add(check, Skip, "store has no multipart copy")
		return
	}
	src, dst := r.prefix+"bigcopy-src", r.prefix+"bigcopy-dst"
	data := randomBytes(2*storage.MinPartSize + 1000)
	if err := r.s.Put(ctx, src, data, "application/octet-stream"); err != nil {
		r.add(check, Fail, "%v", err)
		return
	}
	if err := c.CopyMultipart(ctx, src, dst, storage.MinPartSize); err != nil {
		r.add(check, Warn, "%v: blobs above 5 GiB cannot be pushed", err)
		return
	}
	diff, err := r.readBack(ctx, dst, data, "application/octet-stream")
	switch {
	case err != nil:
		r.add(check, Fail, "%v", err)
	case diff != "":
		r.add(check, Fail, "%s", diff)
	default:
		r.add(check, OK, "")
	}
}

// presign checks that a presigned URL serves the object to a client with
// no credentials, as a redirected pull fetches layers.
func (r *run) presign(ctx context.Context) {
	const check = "presigned GET"
	p, ok := r.s.(storage.Presigner)
	if !ok {
		r.add(check, Skip, "store cannot presign")
		return
	}
	key := r.prefix + "presigned"
	data := randomBytes(1000)
	if err := r.s.Put(ctx, key, data, ""); err != nil {
		r.add(check, Fail, "%v", err)
		return
	}
	u, err := p.PresignGet(ctx, key, 5*time.Minute)
	if err != nil {
		r.add(check, Warn, "%v: layers will be proxied through rade", err)
		return
	}
	client := r.p.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		r.add(check, Fail, "%v", err)
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		r.add(check, Warn, "%v: layers will be proxied through rade", err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	switch {
	case err != nil:
		r.add(check, Warn, "%v: layers will be proxied through rade", err)
	case resp.StatusCode != http.StatusOK:
		r.add(check, Warn, "presigned URL answered %s: layers will be proxied through rade", resp.Status)
	case !bytes.Equal(got, data):
		r.add(check, Fail, "presigned URL served %d bytes that differ from the %d written", len(got), len(data))
	default:
		r.add(check, OK, "")
	}
}

func (r *run) lifecycle(ctx context.Context) {
	const check = "lifecycle rule"
	l, ok := r.s.(lifecycler)
	if !ok {
		r.add(check, Skip, "store has no lifecycle rules")
		return
	}
	rules, err := l.Lifecycle(ctx)
	if err != nil {
		r.add(check, Warn, "%v: rade's garbage collection will clear abandoned uploads instead", err)
		return
	}
	if !slices.Contains(rules, storage.UploadsRule) {
		r.add(check, Warn, "no %q rule to expire abandoned uploads: run rade lifecycle -apply", storage.UploadsRule.ID)
		return
	}
	r.add(check, OK, "")
}
