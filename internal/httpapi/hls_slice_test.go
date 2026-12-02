package httpapi

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/vidra/vidra-core/internal/delivery"
)

// An imported rendition is ONE fragmented MP4 that its playlist addresses by
// byte range. Asked for with ?br=, a range of it must answer as a complete
// object of exactly those bytes — that is what lets a cache hold a 5 MB
// segment instead of being handed a multi-gigabyte file to range into.
func TestHLSServesAByteSliceOfAnImportedRenditionAsAWholeObject(t *testing.T) {
	srv, blobs, tcRepo, _ := videoServerEnv(t, testConfig())
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"PeerTube HLS","privacy":"public"}`)
	seedReadyPeerTubeHLS(t, tcRepo, blobs, id)
	base := "/api/v1/videos/" + id + "/hls/peertube/v1-720-fragmented.mp4" // stored bytes: "fake-fmp4"

	rec := getHLS(srv, base+"?br=5_4", "")
	if rec.Code != http.StatusOK || rec.Body.String() != "fmp4" {
		t.Fatalf("slice = %d body=%q, want 200/fmp4", rec.Code, rec.Body.String())
	}
	if cl := rec.Header().Get("Content-Length"); cl != "4" {
		t.Errorf("slice Content-Length = %q, want 4", cl)
	}
	if cr := rec.Header().Get("Content-Range"); cr != "" {
		t.Errorf("slice Content-Range = %q, want none: it is a whole object", cr)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("slice Content-Type = %q, want video/mp4", ct)
	}

	// A Range request addresses the slice, not the file behind it.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, base+"?br=5_4", nil)
	req.Header.Set("Range", "bytes=1-2")
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusPartialContent || rr.Body.String() != "mp" {
		t.Fatalf("range within slice = %d body=%q, want 206/mp", rr.Code, rr.Body.String())
	}
	if cr := rr.Header().Get("Content-Range"); cr != "bytes 1-2/4" {
		t.Errorf("Content-Range = %q, want bytes 1-2/4", cr)
	}

	// Anything that is not a slice of the stored object is a miss, never a
	// truncated 200 a cache would keep.
	for _, bad := range []string{"5_5", "9_1", "0_0", "-1_2", "x", "1_2_3", "0_134217729"} {
		rec := getHLS(srv, base+"?br="+bad, "")
		if rec.Code != http.StatusNotFound {
			t.Errorf("br=%s = %d, want 404", bad, rec.Code)
		}
	}
}

func TestParseHLSByteSlice(t *testing.T) {
	if s, ok := parseHLSByteSlice("855_10145127"); !ok || s.offset != 855 || s.length != 10145127 {
		t.Fatalf("parse = %+v %v", s, ok)
	}
	for _, bad := range []string{"", "_", "1_", "_1", "1_0", "+1_2", "1_+2", " 1_2", "99999999999999999999_1", "9223372036854775807_2"} {
		if _, ok := parseHLSByteSlice(bad); ok {
			t.Errorf("parseHLSByteSlice(%q) accepted", bad)
		}
	}
}

// A presigned URL addresses the whole object, so a slice is never answered
// with one: the viewer would be handed gigabytes in place of a segment.
func TestHLSByteSliceIsNeverPresigned(t *testing.T) {
	p := &deliveryFakePresigner{}
	srv, blobs, tcRepo := deliveryServer(t, p, true)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Imported","privacy":"public"}`)
	seedReadyPeerTubeHLS(t, tcRepo, blobs, id)

	rec := getWith(srv, "/api/v1/videos/"+id+"/hls/peertube/v1-720-fragmented.mp4?br=5_4", "", "")
	assertBytes(t, rec, "fmp4")
	if len(p.calls) != 0 {
		t.Errorf("presign calls = %+v, want none", p.calls)
	}
}

// A slice has no entry in the purge set — a video's slices run to thousands of
// URLs and the edge is purged one URL per call — so what bounds an edge copy is
// its lifetime instead: five revalidated minutes, whatever the URL's ?v= says.
// A private video's slice is never shareable at all.
func TestAByteSliceIsHeldByTheEdgeForMinutesOnly(t *testing.T) {
	// A limit the slice fits under and the rendition does not: the fence
	// measures what the edge would actually hold.
	srv, blobs, tcRepo := cdnServerWithObjectLimit(t, 6)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Imported","privacy":"public"}`)
	seedReadyPeerTubeHLS(t, tcRepo, blobs, id)
	// The URL a converted playlist would name, generation tag and all.
	master := getWith(srv, "/api/v1/videos/"+id+"/hls/master.m3u8", "", "").Body.String()
	version := regexp.MustCompile(`[?&]v=([^&\s"]+)`).FindStringSubmatch(master)
	if version == nil {
		t.Fatalf("no generation tag in the master playlist:\n%s", master)
	}
	slice := "/api/v1/videos/" + id + "/hls/peertube/v1-720-fragmented.mp4?br=5_4&v=" + version[1]
	assertCDNRedirect(t, getWith(srv, slice, "", ""), slice)

	edge := "&" + delivery.EdgeOriginParam + "=" + delivery.EdgeOriginValue
	rec := getWith(srv, slice+edge, "", "")
	assertBytes(t, rec, "fmp4")
	if cc := rec.Header().Get("Cache-Control"); cc != delivery.CacheSharedShortLived {
		t.Errorf("edge fetch of a slice: Cache-Control = %q, want %q", cc, delivery.CacheSharedShortLived)
	}
	validators := map[string]string{}
	if etag := rec.Header().Get("ETag"); etag != "" {
		validators["If-None-Match"] = etag
	}
	if lm := rec.Header().Get("Last-Modified"); lm != "" {
		validators["If-Modified-Since"] = lm
	}

	if rec := sendJSONAuth(srv, http.MethodPatch, "/api/v1/videos/"+id, `{"privacy":"private"}`, tok); rec.Code != http.StatusOK {
		t.Fatalf("make private: %d %s", rec.Code, rec.Body.String())
	}
	// The revalidation that ends those minutes is refused like any other read.
	// Conditionally too: a 304 would renew the edge's copy for another window.
	rec = getWithHeaders(srv, slice+edge, validators)
	if rec.Code != http.StatusNotFound {
		t.Errorf("private video's slice, revalidated by the edge: status %d, want 404", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); strings.HasPrefix(cc, "public") {
		t.Errorf("private video's slice: Cache-Control = %q, want nothing shareable", cc)
	}
}

// seekOnly hides ReadAt, which is all a remote store's reader promises.
type seekOnly struct{ io.ReadSeeker }

func TestSliceReadSeekerPresentsTheRangeAsAWholeStream(t *testing.T) {
	r, err := newSliceReadSeeker(seekOnly{strings.NewReader("0123456789")}, objectSlice{offset: 3, length: 4})
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := r.Seek(0, io.SeekEnd); n != 4 {
		t.Errorf("size = %d, want 4", n)
	}
	if _, err := r.Seek(1, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "456" {
		t.Errorf("read from 1 = %q, %v; want 456", got, err)
	}
	if _, err := newSliceReadSeeker(seekOnly{strings.NewReader("0123")}, objectSlice{offset: 2, length: 3}); !errors.Is(err, errSliceOutOfRange) {
		t.Errorf("slice past the end: err = %v, want errSliceOutOfRange", err)
	}
}
