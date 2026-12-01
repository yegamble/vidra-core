package httpapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/storage"
)

// seekableFakeBackend is a storage.Backend whose Open returns an io.ReadSeeker
// but which — like the S3 backend — does NOT implement storage.PathProvider.
// It stands in for a remote object store in handler tests.
type seekableFakeBackend struct {
	objects map[string][]byte
}

type nopSeekCloser struct{ *bytes.Reader }

func (nopSeekCloser) Close() error { return nil }

func (b *seekableFakeBackend) Put(_ context.Context, key string, r io.Reader) (int64, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	b.objects[key] = data
	return int64(len(data)), nil
}

func (b *seekableFakeBackend) Open(_ context.Context, key string) (io.ReadCloser, error) {
	data, ok := b.objects[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return nopSeekCloser{bytes.NewReader(data)}, nil
}

func (b *seekableFakeBackend) Delete(_ context.Context, key string) error {
	delete(b.objects, key)
	return nil
}

func (b *seekableFakeBackend) Exists(_ context.Context, key string) (bool, error) {
	_, ok := b.objects[key]
	return ok, nil
}

// TestStreamOriginalRangeViaSeekableBackend proves serveStoredObject honours
// HTTP Range requests through a backend WITHOUT a filesystem path, as long as
// Open returns a seekable reader — the contract the S3 backend provides. This
// is the unit-level counterpart of the MinIO-backed
// storage.TestS3ServeContentRange integration test.
func TestStreamOriginalRangeViaSeekableBackend(t *testing.T) {
	srv, blobs, _, _ := videoServerEnv(t, testConfig())
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)

	// Mirror the stored original ("tiny") into a seekable, path-less backend and
	// swap it in as the server's media store.
	key := "web-videos/" + id + ".mp4"
	rc, err := blobs.Open(context.Background(), key)
	if err != nil {
		t.Fatalf("open uploaded original: %v", err)
	}
	fake := &seekableFakeBackend{objects: map[string][]byte{}}
	if _, err := fake.Put(context.Background(), key, rc); err != nil {
		t.Fatalf("mirror original: %v", err)
	}
	_ = rc.Close()
	if _, ok := interface{}(fake).(storage.PathProvider); ok {
		t.Fatal("test backend must not implement PathProvider (that is the point)")
	}
	srv.media = fake

	// Full fetch still works (200, whole body).
	rec := streamOriginal(srv, id, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("stream = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "tiny" {
		t.Errorf("body = %q, want %q", rec.Body.String(), "tiny")
	}
	if ct := rec.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("Content-Type = %q, want video/mp4", ct)
	}

	// Range fetch gets a real 206 slice — not a degraded full-body 200.
	rec = streamOriginal(srv, id, "", "bytes=0-1")
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("range stream = %d, want 206; body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "ti" {
		t.Errorf("range body = %q, want %q", rec.Body.String(), "ti")
	}
	if cr := rec.Header().Get("Content-Range"); cr != "bytes 0-1/4" {
		t.Errorf("Content-Range = %q, want bytes 0-1/4", cr)
	}
}

// TestStreamOriginalMissingObjectViaSeekableBackend keeps the 404 contract for
// path-less backends: a recorded file whose object vanished is a clean 404.
func TestStreamOriginalMissingObjectViaSeekableBackend(t *testing.T) {
	srv, _, _, _ := videoServerEnv(t, testConfig())
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)

	srv.media = &seekableFakeBackend{objects: map[string][]byte{}} // empty store

	rec := streamOriginal(srv, id, "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("stream with missing object = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
}

// validatedFakeBackend is seekableFakeBackend whose reader also carries the
// store's validators, as the S3 backend's does.
type validatedFakeBackend struct {
	*seekableFakeBackend
	etag    string
	modTime time.Time
}

type validatedSeekCloser struct {
	nopSeekCloser
	etag    string
	modTime time.Time
}

func (v validatedSeekCloser) ETag() string       { return v.etag }
func (v validatedSeekCloser) ModTime() time.Time { return v.modTime }

func (b *validatedFakeBackend) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	rc, err := b.seekableFakeBackend.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	return validatedSeekCloser{nopSeekCloser: rc.(nopSeekCloser), etag: b.etag, modTime: b.modTime}, nil
}

// TestStoredObjectRevalidatesAgainstARemoteStore. A remote-store object used to
// be served with no ETag and no Last-Modified, so a conditional request could
// only ever be answered with the whole body again. Every cache policy this api
// emits ends in must-revalidate: without a validator, "revalidate" meant
// "download it again" — for each browser, and for a CDN edge on every object
// each time its window lapsed.
func TestStoredObjectRevalidatesAgainstARemoteStore(t *testing.T) {
	srv, blobs, _, _ := videoServerEnv(t, testConfig())
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)

	key := "web-videos/" + id + ".mp4"
	rc, err := blobs.Open(context.Background(), key)
	if err != nil {
		t.Fatalf("open uploaded original: %v", err)
	}
	inner := &seekableFakeBackend{objects: map[string][]byte{}}
	if _, err := inner.Put(context.Background(), key, rc); err != nil {
		t.Fatalf("mirror original: %v", err)
	}
	_ = rc.Close()
	modified := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	srv.media = &validatedFakeBackend{seekableFakeBackend: inner, etag: "abc123-2", modTime: modified}

	get := func(header, value string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/videos/"+id+"/original", nil)
		if header != "" {
			req.Header.Set(header, value)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	rec := get("", "")
	if rec.Code != http.StatusOK || rec.Body.String() != "tiny" {
		t.Fatalf("first fetch = %d %q, want 200 tiny", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("ETag"); got != `"abc123-2"` {
		t.Errorf("ETag = %q, want the store's, quoted", got)
	}
	if got := rec.Header().Get("Last-Modified"); got != modified.Format(http.TimeFormat) {
		t.Errorf("Last-Modified = %q, want %q", got, modified.Format(http.TimeFormat))
	}
	cache := rec.Header().Get("Cache-Control")
	if cache == "" {
		t.Fatal("the 200 carried no Cache-Control, so the 304 comparison below would prove nothing")
	}

	for _, cond := range [][2]string{
		{"If-None-Match", `"abc123-2"`},
		{"If-Modified-Since", modified.Format(http.TimeFormat)},
	} {
		rec := get(cond[0], cond[1])
		if rec.Code != http.StatusNotModified {
			t.Errorf("%s: status = %d, want 304", cond[0], rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("%s: a 304 carried %d body bytes", cond[0], rec.Body.Len())
		}
		// The 304 is what a cache extends its entry from, so it must restate
		// the policy rather than leave the cache to guess.
		if got := rec.Header().Get("Cache-Control"); got != cache {
			t.Errorf("%s: Cache-Control on the 304 = %q, want %q", cond[0], got, cache)
		}
	}

	// A replaced object has a new ETag: the old validator must get the new bytes.
	if rec := get("If-None-Match", `"stale"`); rec.Code != http.StatusOK || rec.Body.String() != "tiny" {
		t.Errorf("stale validator = %d %q, want 200 with the body", rec.Code, rec.Body.String())
	}
}
