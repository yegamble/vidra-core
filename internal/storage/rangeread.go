package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/minio/minio-go/v7"
)

// RangeReader reads exactly one closed byte range of an object, so the store
// sends no more than the caller asked for. Open's reader cannot promise that on
// S3: its first request has no Range header and a seek sends an open-ended
// `bytes=N-`, so the bucket streams the rest of the object, egress a caller
// counting only what it read never sees.
type RangeReader interface {
	// OpenRange returns length bytes of key starting at start, and the object's
	// total size. A range past the end of the object is an error.
	OpenRange(ctx context.Context, key string, start, length int64) (body io.ReadCloser, total int64, err error)
}

var (
	_ RangeReader = (*S3)(nil)
	_ RangeReader = (*Local)(nil)

	errBadRange = errors.New("storage: range outside the object")
)

// OpenRange sends one GET with `Range: bytes=start-(start+length-1)` and takes
// the total from the Content-Range of the 206. A store that ignores the range
// (200, no Content-Range) or answers another range is refused, never read. A
// zero-length range is a HEAD.
func (s *S3) OpenRange(ctx context.Context, key string, start, length int64) (io.ReadCloser, int64, error) {
	if err := validateKey(key); err != nil {
		return nil, 0, err
	}
	if start < 0 || length < 0 {
		return nil, 0, errBadRange
	}
	client := s.readClient
	if client == nil {
		client = s.client
	}
	if length == 0 {
		info, err := client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
		if err != nil {
			return nil, 0, classifyS3("open", fmt.Errorf("storage: s3: stat %q: %w", key, err))
		}
		if start > info.Size {
			return nil, 0, errBadRange
		}
		return io.NopCloser(strings.NewReader("")), info.Size, nil
	}
	opts := minio.GetObjectOptions{}
	end := start + length - 1
	if err := opts.SetRange(start, end); err != nil {
		return nil, 0, err
	}
	body, _, hdr, err := minio.Core{Client: client}.GetObject(ctx, s.bucket, key, opts)
	if err != nil {
		if isS3NotFound(err) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, classifyS3("open", fmt.Errorf("storage: s3: range %q: %w", key, err))
	}
	gs, ge, total, ok := parseContentRange(hdr.Get("Content-Range"))
	if !ok || gs != start || ge != end || total <= end {
		_ = body.Close()
		return nil, 0, fmt.Errorf("storage: s3: range %q: store answered %q for bytes=%d-%d", key, hdr.Get("Content-Range"), start, end)
	}
	return body, total, nil
}

// parseContentRange reads `bytes first-last/total`.
func parseContentRange(v string) (first, last, total int64, ok bool) {
	rest, found := strings.CutPrefix(v, "bytes ")
	span, size, found2 := strings.Cut(rest, "/")
	a, b, found3 := strings.Cut(span, "-")
	if !found || !found2 || !found3 {
		return 0, 0, 0, false
	}
	var e1, e2, e3 error
	first, e1 = strconv.ParseInt(a, 10, 64)
	last, e2 = strconv.ParseInt(b, 10, 64)
	total, e3 = strconv.ParseInt(size, 10, 64)
	return first, last, total, e1 == nil && e2 == nil && e3 == nil && first >= 0 && first <= last
}

// OpenRange reads a section of the file; it never reads past start+length.
func (l *Local) OpenRange(_ context.Context, key string, start, length int64) (io.ReadCloser, int64, error) {
	full, err := l.resolve(key)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(full)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, classifyLocal("open", err)
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || start < 0 || length < 0 || start+length > info.Size() {
		_ = f.Close()
		if err == nil {
			err = errBadRange
		}
		return nil, 0, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(f, start, length), f}, info.Size(), nil
}
