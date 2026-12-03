package mediagc

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/storage"
)

func TestSweepPutTempsDelegatesToLocalBackend(t *testing.T) {
	root := t.TempDir()
	blobs, err := storage.NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(root, ".vidra-put-0123456789abcdef.tmp")
	if err := os.WriteFile(stale, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-PutTempMaxAge - time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	n, err := NewService(&fakeRepo{}, blobs).SweepPutTemps(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v, want 1,nil", n, err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale temp still present: %v", err)
	}
}

// A backend with no temp files (an object store) is not an error: there is
// nothing to sweep.
func TestSweepPutTempsUnsupportedBackendIsNoop(t *testing.T) {
	n, err := NewService(&fakeRepo{}, noTempBackend{}).SweepPutTemps(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("n=%d err=%v, want 0,nil", n, err)
	}
}

type noTempBackend struct{ storage.Backend }
