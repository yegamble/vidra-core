package httpapi

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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

// The edge fence weighs what the edge would store. The file (9 bytes) is over
// a 4-byte limit and stays on the api; a 4-byte slice of it goes to the edge
// under its own URL, and the edge's origin fetch gets exactly the slice.
func TestCDNTakesAByteSliceOfAnObjectItCannotStoreWhole(t *testing.T) {
	srv, blobs, tcRepo := cdnServerWithObjectLimit(t, 4)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Imported","privacy":"public"}`)
	seedReadyPeerTubeHLS(t, tcRepo, blobs, id)
	path := "/api/v1/videos/" + id + "/hls/peertube/v1-720-fragmented.mp4?br=5_4"

	assertCDNRedirect(t, getWith(srv, path, "", ""), path)
	assertBytes(t, getWith(srv, path+"&"+delivery.EdgeOriginParam+"="+delivery.EdgeOriginValue, "", ""), "fmp4")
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
