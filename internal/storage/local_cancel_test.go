package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLocalPutHonoursCancelledContext: a context already done when Put starts
// writes nothing.
func TestLocalPutHonoursCancelledContext(t *testing.T) {
	b := newLocal(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.Put(ctx, "k/obj", bytes.NewReader([]byte("data"))); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put with cancelled ctx: err = %v, want context.Canceled", err)
	}
	if ok, _ := b.Exists(context.Background(), "k/obj"); ok {
		t.Fatal("cancelled Put left an object behind")
	}
}

// cancelAfterFirst yields chunk-sized reads forever and cancels its context
// after the first one, standing in for a client that goes away mid-upload.
type cancelAfterFirst struct {
	cancel context.CancelFunc
	reads  int
}

func (r *cancelAfterFirst) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == 2 {
		r.cancel()
	}
	if r.reads > 1000 {
		return 0, errors.New("copy did not stop after cancellation")
	}
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

// TestLocalPutStopsBetweenChunks: cancellation during the copy stops it and
// leaves no partial object at the final key.
func TestLocalPutStopsBetweenChunks(t *testing.T) {
	b := newLocal(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &cancelAfterFirst{cancel: cancel}
	if _, err := b.Put(ctx, "k/obj", r); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put cancelled mid-copy: err = %v, want context.Canceled", err)
	}
	if r.reads > 3 {
		t.Errorf("copy kept reading after cancellation: %d reads", r.reads)
	}
	if ok, _ := b.Exists(context.Background(), "k/obj"); ok {
		t.Fatal("cancelled Put left a partial object at the final key")
	}
}

// readAll returns the bytes stored at key.
func readObj(t *testing.T, b *Local, key string) []byte {
	t.Helper()
	rc, err := b.Open(context.Background(), key)
	if err != nil {
		t.Fatalf("Open(%q): %v", key, err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read %q: %v", key, err)
	}
	return got
}

// dirNames lists the entry names in the directory holding key.
func dirNames(t *testing.T, b *Local, key string) []string {
	t.Helper()
	p, err := b.Path(key)
	if err != nil {
		t.Fatal(err)
	}
	ents, err := os.ReadDir(filepath.Dir(p))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func assertOnlyObject(t *testing.T, b *Local, key string) {
	t.Helper()
	if names := dirNames(t, b, key); len(names) != 1 || names[0] != filepath.Base(key) {
		t.Fatalf("directory holds %v, want only %q (a temp file was left behind)", names, filepath.Base(key))
	}
}

// A replace that is cancelled mid-copy must leave the previous object intact:
// the same stable key is rewritten for avatars, captions and playlist covers,
// and the database row still points at it.
func TestLocalPutCancelledReplaceKeepsOriginal(t *testing.T) {
	b := newLocal(t)
	if _, err := b.Put(context.Background(), "k/obj", strings.NewReader("original")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := b.Put(ctx, "k/obj", &cancelAfterFirst{cancel: cancel}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := readObj(t, b, "k/obj"); string(got) != "original" {
		t.Fatalf("object after cancelled replace = %q, want the original", got)
	}
	assertOnlyObject(t, b, "k/obj")
}

// A Put whose context is already done must not touch an existing object.
func TestLocalPutCancelledBeforeStartKeepsOriginal(t *testing.T) {
	b := newLocal(t)
	if _, err := b.Put(context.Background(), "k/obj", strings.NewReader("original")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.Put(ctx, "k/obj", strings.NewReader("new")); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if got := readObj(t, b, "k/obj"); string(got) != "original" {
		t.Fatalf("object = %q, want the original", got)
	}
	assertOnlyObject(t, b, "k/obj")
}

// A failing source (not a cancellation) leaves the previous object too.
func TestLocalPutFailedReplaceKeepsOriginal(t *testing.T) {
	b := newLocal(t)
	if _, err := b.Put(context.Background(), "k/obj", strings.NewReader("original")); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("source failed")
	src := io.MultiReader(strings.NewReader("partial"), &errReader{boom})
	if _, err := b.Put(context.Background(), "k/obj", src); err == nil {
		t.Fatal("Put with a failing source succeeded")
	}
	if got := readObj(t, b, "k/obj"); string(got) != "original" {
		t.Fatalf("object = %q, want the original", got)
	}
	assertOnlyObject(t, b, "k/obj")
}

type errReader struct{ err error }

func (e *errReader) Read([]byte) (int, error) { return 0, e.err }

// A successful replace yields the new bytes and no temp leftovers.
func TestLocalPutReplaceSucceeds(t *testing.T) {
	b := newLocal(t)
	for _, v := range []string{"one", "second version"} {
		n, err := b.Put(context.Background(), "k/obj", strings.NewReader(v))
		if err != nil || n != int64(len(v)) {
			t.Fatalf("Put(%q) = %d, %v", v, n, err)
		}
	}
	if got := readObj(t, b, "k/obj"); string(got) != "second version" {
		t.Fatalf("object = %q", got)
	}
	assertOnlyObject(t, b, "k/obj")
	p, _ := b.Path("k/obj")
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm()&^0o640 != 0 || fi.Mode().Perm()&0o600 != 0o600 {
		t.Fatalf("mode = %v, %v; want 0640 modulo umask (as before)", fi.Mode().Perm(), err)
	}
}

// A file-backed source (the packager's shape) still stores correctly.
func TestLocalPutFromFileSource(t *testing.T) {
	b := newLocal(t)
	src := filepath.Join(t.TempDir(), "src.bin")
	want := bytes.Repeat([]byte("abc"), 100000)
	if err := os.WriteFile(src, want, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n, err := b.Put(context.Background(), "k/file", f)
	if err != nil || n != int64(len(want)) {
		t.Fatalf("Put(file) = %d, %v", n, err)
	}
	if got := readObj(t, b, "k/file"); !bytes.Equal(got, want) {
		t.Fatal("stored bytes differ from the file source")
	}
	assertOnlyObject(t, b, "k/file")
}

// The in-flight temp file must never be enumerated as an object: the GC sweep
// would count it as an orphan and a migration would copy it.
func TestLocalListingsSkipPutTemps(t *testing.T) {
	b := newLocal(t)
	ctx := context.Background()
	if _, err := b.Put(ctx, "k/obj", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	p, _ := b.Path("k/obj")
	tmp := filepath.Join(filepath.Dir(p), putTempPrefix+"123"+putTempSuffix)
	if err := os.WriteFile(tmp, []byte("partial"), 0o640); err != nil {
		t.Fatal(err)
	}
	keys, _ := b.ListKeys(ctx, "k/")
	all, _ := b.ListAllKeys(ctx)
	objs, _ := b.ListObjects(ctx, "k/")
	sized, _ := b.ListAllObjects(ctx)
	if len(keys) != 1 || len(all) != 1 || len(objs) != 1 || len(sized) != 1 {
		t.Fatalf("listings surfaced a temp: keys=%v all=%v objs=%v sized=%v", keys, all, objs, sized)
	}
}
