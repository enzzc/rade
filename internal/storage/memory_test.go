package storage_test

import (
	"testing"

	"github.com/enzzc/rade/internal/storage"
	"github.com/enzzc/rade/internal/storage/storagetest"
)

func TestMemory(t *testing.T) {
	storagetest.Run(t, storage.NewMemory())
}

func TestMemoryPartTooSmall(t *testing.T) {
	m := storage.NewMemory()
	ctx := t.Context()
	id, err := m.CreateMultipart(ctx, "k", "")
	if err != nil {
		t.Fatal(err)
	}
	p1, _ := m.UploadPart(ctx, "k", id, 1, storagetest.Blob(10))
	p2, _ := m.UploadPart(ctx, "k", id, 2, storagetest.Blob(10))
	if err := m.CompleteMultipart(ctx, "k", id, []storage.Part{p1, p2}); err == nil {
		t.Fatal("completed with a first part below the minimum size")
	}
	if m.Uploads() != 1 {
		t.Errorf("Uploads = %d after a failed complete, want 1", m.Uploads())
	}
}
