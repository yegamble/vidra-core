package storage

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeRangeStore answers a GET like S3 does for a ranged read of body, and
// records every Range header it was sent. ignoreRange makes it answer the whole
// object with a 200, as a store that does not honour ranges would.
func fakeRangeStore(t *testing.T, body string, ignoreRange bool) (*S3, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var ranges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		w.Header().Set("ETag", `"e"`)
		w.Header().Set("Last-Modified", "Mon, 01 Jan 2024 00:00:00 GMT")
		var first, last int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &first, &last); err != nil || ignoreRange {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = io.WriteString(w, body)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, len(body)))
		w.Header().Set("Content-Length", strconv.Itoa(last-first+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = io.WriteString(w, body[first:last+1])
	}))
	t.Cleanup(srv.Close)
	s, err := NewS3(S3Config{Endpoint: strings.TrimPrefix(srv.URL, "http://"), Bucket: "media",
		AccessKey: "k", SecretKey: "s", Region: "us-east-1", ForcePathStyle: true})
	if err != nil {
		t.Fatal(err)
	}
	return s, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), ranges...) }
}

// Every read sends one closed range, at offset 0 as well as later, so the
// store never streams past what the caller counts.
func TestS3OpenRangeSendsAClosedRange(t *testing.T) {
	body := strings.Repeat("0123456789", 1000)
	s, sent := fakeRangeStore(t, body, false)
	for _, c := range []struct{ start, length int64 }{{0, 100}, {4096, 1000}} {
		rc, total, err := s.OpenRange(context.Background(), "a/b.m4s", c.start, c.length)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if total != int64(len(body)) || string(got) != body[c.start:c.start+c.length] {
			t.Fatalf("range %d+%d: total=%d, %d bytes", c.start, c.length, total, len(got))
		}
	}
	want := []string{"bytes=0-99", "bytes=4096-5095"}
	if got := sent(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("Range headers sent = %q, want %q", got, want)
	}
}

func TestS3OpenRangeRefusesAnIgnoredRange(t *testing.T) {
	s, _ := fakeRangeStore(t, strings.Repeat("x", 5000), true)
	if rc, _, err := s.OpenRange(context.Background(), "a/b.m4s", 10, 10); err == nil {
		_ = rc.Close()
		t.Fatal("a whole-object 200 was accepted for a ranged read")
	}
}

func TestLocalOpenRangeReadsASection(t *testing.T) {
	l, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Put(context.Background(), "a/b", strings.NewReader("0123456789")); err != nil {
		t.Fatal(err)
	}
	rc, total, err := l.OpenRange(context.Background(), "a/b", 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if total != 10 || string(got) != "3456" {
		t.Fatalf("total=%d got=%q", total, got)
	}
	if _, _, err := l.OpenRange(context.Background(), "a/b", 8, 4); err == nil {
		t.Fatal("a range past the end was accepted")
	}
}
