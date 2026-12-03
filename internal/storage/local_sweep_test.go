package storage

import (
	"context"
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
	for _, p := range []string{freshTmp, realObject, userFile, noSuffix, otherTmp, inside} {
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
		t.Skip("symlinks unavailable: " + err.Error())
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
