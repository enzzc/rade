// Package storagetest checks that a storage.Storage behaves the way the
// registry relies on. Each implementation's tests run it.
package storagetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"testing"

	"github.com/enzzc/rade/internal/storage"
)

// Run runs the contract tests against s. They write only under a random
// prefix and delete what they wrote, so s can be a shared bucket.
func Run(t *testing.T, s storage.Storage) {
	prefix := "storagetest/" + rand.Text() + "/"
	t.Cleanup(func() {
		ctx := context.Background()
		for info, err := range s.List(ctx, prefix, "") {
			if err != nil {
				t.Logf("cleanup: %v", err)
				return
			}
			_ = s.Delete(ctx, info.Key)
		}
	})

	t.Run("PutGetHead", func(t *testing.T) { testPutGetHead(t, s, prefix) })
	t.Run("Missing", func(t *testing.T) { testMissing(t, s, prefix) })
	t.Run("Overwrite", func(t *testing.T) { testOverwrite(t, s, prefix) })
	t.Run("List", func(t *testing.T) { testList(t, s, prefix) })
	t.Run("Copy", func(t *testing.T) { testCopy(t, s, prefix) })
	t.Run("Multipart", func(t *testing.T) { testMultipart(t, s, prefix) })
	t.Run("Abort", func(t *testing.T) { testAbort(t, s, prefix) })
}

const manifestType = "application/vnd.oci.image.manifest.v1+json"

// Blob returns n random bytes.
func Blob(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func mustPut(t *testing.T, s storage.Storage, key string, data []byte, contentType string) {
	t.Helper()
	if err := s.Put(t.Context(), key, data, contentType); err != nil {
		t.Fatalf("Put(%s): %v", key, err)
	}
}

// CheckObject fails t unless key holds want with the given content type.
func CheckObject(t *testing.T, s storage.Storage, key string, want []byte, contentType string) {
	t.Helper()
	got, info, err := storage.ReadAll(t.Context(), s, key)
	if err != nil {
		t.Fatalf("Get(%s): %v", key, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Get(%s): %d bytes differ from the %d written", key, len(got), len(want))
	}
	if info.Size != int64(len(want)) || info.ContentType != contentType {
		t.Fatalf("Get(%s) info = size %d, type %q; want %d, %q", key, info.Size, info.ContentType, len(want), contentType)
	}
}

func testPutGetHead(t *testing.T, s storage.Storage, prefix string) {
	key := prefix + "put/manifest"
	data := Blob(1000)
	mustPut(t, s, key, data, manifestType)
	CheckObject(t, s, key, data, manifestType)

	info, err := s.Head(t.Context(), key)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if info.Size != 1000 || info.ContentType != manifestType || info.LastModified.IsZero() {
		t.Errorf("Head = %+v", info)
	}

	empty := prefix + "put/empty"
	mustPut(t, s, empty, nil, "")
	if info, err := s.Head(t.Context(), empty); err != nil || info.Size != 0 {
		t.Errorf("Head(empty) = %+v, %v", info, err)
	}
}

func testMissing(t *testing.T, s storage.Storage, prefix string) {
	key := prefix + "missing/nothing"
	if _, _, err := s.Get(t.Context(), key); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Get missing: %v, want ErrNotFound", err)
	}
	if _, err := s.Head(t.Context(), key); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Head missing: %v, want ErrNotFound", err)
	}
	if err := s.Delete(t.Context(), key); err != nil {
		t.Errorf("Delete missing: %v", err)
	}
	if err := s.Copy(t.Context(), key, prefix+"missing/copy"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Copy missing: %v, want ErrNotFound", err)
	}

	mustPut(t, s, key, []byte("x"), "")
	if err := s.Delete(t.Context(), key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Head(t.Context(), key); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Head after Delete: %v, want ErrNotFound", err)
	}
}

func testOverwrite(t *testing.T, s storage.Storage, prefix string) {
	key := prefix + "overwrite/tag"
	mustPut(t, s, key, []byte("sha256:1111"), "text/plain")
	mustPut(t, s, key, []byte("sha256:2222"), "text/plain")
	CheckObject(t, s, key, []byte("sha256:2222"), "text/plain")
}

func testList(t *testing.T, s storage.Storage, prefix string) {
	p := prefix + "list/"
	keys := []string{p + "a", p + "b/1", p + "b/2", p + "c"}
	for _, k := range slices.Backward(keys) {
		mustPut(t, s, k, []byte(k), "")
	}
	mustPut(t, s, prefix+"listx", nil, "") // shares the prefix minus the slash

	list := func(prefix, after string) []string {
		var got []string
		for info, err := range s.List(t.Context(), prefix, after) {
			if err != nil {
				t.Fatalf("List(%q, %q): %v", prefix, after, err)
			}
			got = append(got, info.Key)
		}
		return got
	}
	if got := list(p, ""); !slices.Equal(got, keys) {
		t.Errorf("List = %q, want %q", got, keys)
	}
	if got := list(p+"b/", ""); !slices.Equal(got, keys[1:3]) {
		t.Errorf("List(b/) = %q, want %q", got, keys[1:3])
	}
	if got := list(p, p+"b/1"); !slices.Equal(got, keys[2:]) {
		t.Errorf("List after b/1 = %q, want %q", got, keys[2:])
	}
	if got := list(p+"zzz", ""); len(got) != 0 {
		t.Errorf("List(zzz) = %q, want none", got)
	}

	for info, err := range s.List(t.Context(), p, "") {
		if err != nil {
			t.Fatal(err)
		}
		if info.Key == p+"a" && (info.Size != int64(len(p+"a")) || info.LastModified.IsZero()) {
			t.Errorf("listed %+v", info)
		}
		break
	}
}

func testCopy(t *testing.T, s storage.Storage, prefix string) {
	src, dst := prefix+"copy/src", prefix+"copy/dst"
	data := Blob(3000)
	mustPut(t, s, src, data, manifestType)
	if err := s.Copy(t.Context(), src, dst); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	CheckObject(t, s, dst, data, manifestType)
	CheckObject(t, s, src, data, manifestType)
}

func testMultipart(t *testing.T, s storage.Storage, prefix string) {
	ctx := t.Context()
	key := prefix + "multipart/blob"
	const layer = "application/vnd.oci.image.layer.v1.tar+gzip"
	id, err := s.CreateMultipart(ctx, key, layer)
	if err != nil {
		t.Fatalf("CreateMultipart: %v", err)
	}
	p1, p2 := Blob(storage.MinPartSize), Blob(1234)
	part1, err := s.UploadPart(ctx, key, id, 1, p1)
	if err != nil {
		t.Fatalf("UploadPart 1: %v", err)
	}
	part2, err := s.UploadPart(ctx, key, id, 2, p2)
	if err != nil {
		t.Fatalf("UploadPart 2: %v", err)
	}
	if part1.ETag == "" || part2.ETag == "" {
		t.Fatalf("parts without ETag: %+v %+v", part1, part2)
	}
	if err := s.CompleteMultipart(ctx, key, id, []storage.Part{part1, part2}); err != nil {
		t.Fatalf("CompleteMultipart: %v", err)
	}
	CheckObject(t, s, key, append(p1, p2...), layer)
}

func testAbort(t *testing.T, s storage.Storage, prefix string) {
	ctx := t.Context()
	key := prefix + "abort/blob"
	id, err := s.CreateMultipart(ctx, key, "")
	if err != nil {
		t.Fatalf("CreateMultipart: %v", err)
	}
	part, err := s.UploadPart(ctx, key, id, 1, Blob(100))
	if err != nil {
		t.Fatalf("UploadPart: %v", err)
	}
	if err := s.AbortMultipart(ctx, key, id); err != nil {
		t.Fatalf("AbortMultipart: %v", err)
	}
	if err := s.CompleteMultipart(ctx, key, id, []storage.Part{part}); err == nil {
		t.Error("CompleteMultipart after abort succeeded")
	}
	if _, err := s.Head(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Head after abort: %v, want ErrNotFound", err)
	}
}
