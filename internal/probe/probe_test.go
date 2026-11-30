package probe

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/enzzc/rade/internal/storage"
)

func TestMemoryPasses(t *testing.T) {
	m := storage.NewMemory()
	results := (&Prober{}).Run(t.Context(), m)
	want := map[string]Status{
		"write and read":       OK,
		"missing objects":      OK,
		"read after overwrite": OK,
		"list":                 OK,
		"delete":               OK,
		"multipart upload":     OK,
		"abort upload":         OK,
		"copy":                 OK,
		"multipart copy":       Skip,
		"presigned GET":        Skip,
		"lifecycle rule":       Skip,
	}
	if len(results) != len(want) {
		t.Errorf("got %d results, want %d: %+v", len(results), len(want), results)
	}
	for _, r := range results {
		if r.Status != want[r.Check] {
			t.Errorf("%s: %s %s, want %s", r.Check, r.Status, r.Detail, want[r.Check])
		}
	}
	if n := countKeys(t, m); n != 0 {
		t.Errorf("%d objects left behind", n)
	}
	if m.Uploads() != 0 {
		t.Errorf("%d uploads left open", m.Uploads())
	}
}

func countKeys(t *testing.T, s storage.Storage) int {
	n := 0
	for _, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	return n
}

// stale serves the first value ever written to each tag, like a service
// whose overwrites are eventually consistent.
type stale struct {
	*storage.Memory
	first map[string][]byte
}

func (s *stale) Put(ctx context.Context, key string, data []byte, contentType string) error {
	if strings.HasSuffix(key, "/tag") {
		if _, ok := s.first[key]; !ok {
			s.first[key] = data
		}
	}
	return s.Memory.Put(ctx, key, data, contentType)
}

func (s *stale) Get(ctx context.Context, key string) (io.ReadCloser, storage.Info, error) {
	if old, ok := s.first[key]; ok {
		_, info, err := s.Memory.Get(ctx, key)
		return io.NopCloser(strings.NewReader(string(old))), info, err
	}
	return s.Memory.Get(ctx, key)
}

// noNotFound reports missing objects with an error that is not
// ErrNotFound, as a service with unusual error codes might.
type noNotFound struct{ *storage.Memory }

func (s noNotFound) Head(ctx context.Context, key string) (storage.Info, error) {
	info, err := s.Memory.Head(ctx, key)
	if err != nil {
		return info, io.ErrUnexpectedEOF
	}
	return info, nil
}

func TestDetectsProblems(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store storage.Storage
		check string
		want  Status
	}{
		{"stale overwrite", &stale{storage.NewMemory(), map[string][]byte{}}, "read after overwrite", Warn},
		{"odd 404", noNotFound{storage.NewMemory()}, "missing objects", Fail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, r := range (&Prober{}).Run(t.Context(), tc.store) {
				if r.Check == tc.check {
					if r.Status != tc.want {
						t.Errorf("%s: %s %s, want %s", r.Check, r.Status, r.Detail, tc.want)
					}
					return
				}
			}
			t.Errorf("no %q result", tc.check)
		})
	}
}

func TestStopsWhenWritesFail(t *testing.T) {
	results := (&Prober{}).Run(t.Context(), readOnly{storage.NewMemory()})
	if len(results) != 1 || results[0].Status != Fail {
		t.Errorf("results = %+v, want one failure", results)
	}
}

type readOnly struct{ *storage.Memory }

func (readOnly) Put(context.Context, string, []byte, string) error {
	return io.ErrClosedPipe
}
