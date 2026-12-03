package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSweepPutTemps(t *testing.T) {
	b := newLocal(t)
	ctx := context.Background()
	now := time.Now()
	old := now.Add(-48 * time.Hour)

	write := func(rel string, mtime time.Time) string {
		t.Helper()
		p := filepath.Join(b.root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}

	staleTmp := write("thumbnails/.vidra-put-0123456789abcdef.tmp", old)
	staleNested := write("videos/a/b/.vidra-put-fedcba9876543210.tmp", old)
	upperHex := write("videos/a/.vidra-put-0123456789ABCDEF.tmp", old)
	freshTmp := write("thumbnails/.vidra-put-aaaaaaaaaaaaaaaa.tmp", now.Add(-time.Minute))
	// Look-alikes that are NOT a Put temp file, however old, must survive.
	realObject := write("videos/a/original.mp4", old)
	userFile := write("videos/a/.vidra-put-notes.tmp", old)        // wrong random part
	noSuffix := write("videos/a/.vidra-put-0123456789abcdef", old) // no .tmp
	otherTmp := write("videos/a/upload.tmp", old)
	// A DIRECTORY named like a temp file is never removed, nor is its content.
	dirLike := filepath.Join(b.root, "videos", ".vidra-put-0123456789abcdef.tmp")
	if err := os.MkdirAll(dirLike, 0o750); err != nil {
		t.Fatal(err)
	}
	inside := write("videos/.vidra-put-0123456789abcdef.tmp/keep.bin", old)
	if err := os.Chtimes(dirLike, old, old); err != nil {
		t.Fatal(err)
	}

	n, err := b.SweepPutTemps(ctx, 24*time.Hour)
	if err != nil {
		t.Fatalf("SweepPutTemps: %v", err)
	}
	if n != 2 {
		t.Errorf("removed = %d, want 2", n)
	}
	for _, p := range []string{staleTmp, staleNested} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("stale temp %s still present (err=%v)", p, err)
		}
	}
	for _, p := range []string{freshTmp, upperHex, realObject, userFile, noSuffix, otherTmp, inside} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s must survive: %v", p, err)
		}
	}
}

func TestSweepPutTempsSkipsSymlinks(t *testing.T) {
	b := newLocal(t)
	target := filepath.Join(t.TempDir(), "outside.bin")
	if err := os.WriteFile(target, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(b.root, ".vidra-put-0123456789abcdef.tmp")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	n, err := b.SweepPutTemps(context.Background(), time.Nanosecond)
	if err != nil || n != 0 {
		t.Fatalf("n=%d err=%v, want 0,nil", n, err)
	}
	if _, err := os.Lstat(link); err != nil {
		t.Errorf("symlink must be left alone: %v", err)
	}
}

func TestSweepPutTempsRefusesNonPositiveAge(t *testing.T) {
	b := newLocal(t)
	p := filepath.Join(b.root, ".vidra-put-0123456789abcdef.tmp")
	if err := os.WriteFile(p, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SweepPutTemps(context.Background(), 0); err == nil {
		t.Fatal("a zero age would delete in-flight writes; want an error")
	}
	if _, err := os.Stat(p); err != nil {
		t.Errorf("file removed: %v", err)
	}
}

// A symlinked root (STORAGE_LOCAL_ROOT on a mounted volume) must still be swept.
func TestSweepPutTempsSymlinkedRoot(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "root-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	b, err := NewLocal(link)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(real, "thumbnails", ".vidra-put-0123456789abcdef.tmp")
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	n, err := b.SweepPutTemps(context.Background(), 24*time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v, want 1,nil", n, err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Errorf("temp behind a symlinked root not removed: %v", err)
	}
}

func TestSweepPutTempsCancelled(t *testing.T) {
	b := newLocal(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.SweepPutTemps(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// One unreadable directory is skipped and reported; the rest is still swept and
// the count of what WAS removed survives the error.
func TestSweepPutTempsUnreadableDirKeepsGoing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Fatal("test needs a non-root user: root ignores directory modes")
	}
	b := newLocal(t)
	old := time.Now().Add(-48 * time.Hour)
	mk := func(rel string) string {
		p := filepath.Join(b.root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		return p
	}
	locked := mk("a-locked/.vidra-put-0123456789abcdef.tmp")
	good := mk("z-good/.vidra-put-fedcba9876543210.tmp")
	lockedDir := filepath.Dir(locked)
	if err := os.Chmod(lockedDir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o750) })

	n, err := b.SweepPutTemps(context.Background(), 24*time.Hour)
	if err == nil {
		t.Error("want an error naming the unreadable directory")
	}
	if n != 1 {
		t.Errorf("removed = %d, want 1 despite the error", n)
	}
	if _, serr := os.Stat(good); !os.IsNotExist(serr) {
		t.Errorf("the readable directory was not swept: %v", serr)
	}
}
