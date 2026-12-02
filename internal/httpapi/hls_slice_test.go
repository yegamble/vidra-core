package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/storage"
)

// An imported rendition is ONE fragmented MP4 that its playlist addresses by
// byte range. Asked for by the slice URL its playlist names, a range of it must answer as a complete
// object of exactly those bytes — that is what lets a cache hold a 5 MB
// segment instead of being handed a multi-gigabyte file to range into.
func TestHLSServesAByteSliceOfAnImportedRenditionAsAWholeObject(t *testing.T) {
	srv, blobs, tcRepo, _ := videoServerEnv(t, testConfig())
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"PeerTube HLS","privacy":"public"}`)
	seedReadyPeerTubeHLS(t, tcRepo, blobs, id)
	base := "/api/v1/videos/" + id + "/hls/peertube/v1-720-fragmented.mp4" // stored bytes: "fake-fmp4"

	slice := playlistSliceURL(t, srv, blobs, id)
	rec := getHLS(srv, slice, "")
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
	req := httptest.NewRequest(http.MethodGet, slice, nil)
	req.Header.Set("Range", "bytes=1-2")
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusPartialContent || rr.Body.String() != "mp" {
		t.Fatalf("range within slice = %d body=%q, want 206/mp", rr.Code, rr.Body.String())
	}
	if cr := rr.Header().Get("Content-Range"); cr != "bytes 1-2/4" {
		t.Errorf("Content-Range = %q, want bytes 1-2/4", cr)
	}

	// Anything that is not a slice of the stored object is a miss, never a
	// truncated 200 a cache would keep. The first two are SIGNED, so it is the
	// object's own bounds that refuse them and not the missing signature.
	version := regexp.MustCompile(`&v=([^&]+)`).FindStringSubmatch(slice)
	if version == nil {
		t.Fatalf("slice URL carries no generation: %s", slice)
	}
	for _, past := range []objectSlice{{offset: 5, length: 5}, {offset: 9, length: 1}} {
		sig := srv.hlsSlices.sign(id, version[1], "v1-720-fragmented.mp4", past)
		url := fmt.Sprintf("%s?br=%d_%d&bs=%s&v=%s", base, past.offset, past.length, sig, version[1])
		rec := getHLS(srv, url, "")
		if rec.Code != http.StatusNotFound {
			t.Errorf("signed slice past the object %+v = %d, want 404", past, rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
			t.Errorf("signed slice past the object %+v Cache-Control = %q, want no-store", past, cc)
		}
	}
	for _, bad := range []string{"0_0", "-1_2", "x", "1_2_3", "0_67108865"} {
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

	rec := getWith(srv, playlistSliceURL(t, srv, blobs, id), "", "")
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
	// The URL the converted playlist names, signature and generation tag and all.
	slice := playlistSliceURL(t, srv, blobs, id)
	if !strings.Contains(slice, "&v=") {
		t.Fatalf("no generation tag in the slice URL: %s", slice)
	}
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

func TestHLSSliceSignatureBindsVideoGenerationFileAndRange(t *testing.T) {
	g, s := newHLSSliceSigner([]byte(hlsSliceTestSecret)), objectSlice{offset: 5, length: 4}
	sig := g.sign("vid", "v1", "f.mp4", s)
	if len(sig) != 22 || !g.verify(sig, "vid", "v1", "f.mp4", s) {
		t.Fatalf("sig %q does not verify", sig)
	}
	other := newHLSSliceSigner([]byte("another-secret-another-secret-123"))
	// 16 bytes are 22 characters with 4 spare bits: a lenient decoder would
	// accept 16 spellings of the last one.
	last := strings.IndexByte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", sig[21])
	nonCanonical := sig[:21] + string("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"[last|1])
	if last&1 == 1 {
		t.Fatalf("a canonical signature ends on a character with clear spare bits, got %q", sig)
	}
	for name, ok := range map[string]bool{
		"tampered":        g.verify("A"+sig[1:], "vid", "v1", "f.mp4", s) && sig[0] != 'A',
		"truncated":       g.verify(sig[:20], "vid", "v1", "f.mp4", s),
		"padded":          g.verify(sig+"==", "vid", "v1", "f.mp4", s),
		"non-canonical":   g.verify(nonCanonical, "vid", "v1", "f.mp4", s),
		"empty":           g.verify("", "vid", "v1", "f.mp4", s),
		"wrong version":   g.verify(sig, "vid", "v2", "f.mp4", s),
		"wrong video":     g.verify(sig, "vie", "v1", "f.mp4", s),
		"wrong file":      g.verify(sig, "vid", "v1", "g.mp4", s),
		"wrong offset":    g.verify(sig, "vid", "v1", "f.mp4", objectSlice{offset: 4, length: 4}),
		"wrong length":    g.verify(sig, "vid", "v1", "f.mp4", objectSlice{offset: 5, length: 5}),
		"shifted fields":  g.verify(g.sign("vi", "dv1", "f.mp4", s), "vid", "v1", "f.mp4", s),
		"wrong key":       other.verify(sig, "vid", "v1", "f.mp4", s),
		"no secret signs": newHLSSliceSigner(nil) != nil || (*hlsSliceSigner)(nil).sign("vid", "v1", "f.mp4", s) != "",
		"no secret":       (*hlsSliceSigner)(nil).verify(sig, "vid", "v1", "f.mp4", s),
	} {
		if ok {
			t.Errorf("%s: accepted", name)
		}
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

const hlsSliceTestSecret = "hls-slice-test-secret-0123456789abcdef"

// playlistSliceURL returns the URL the served variant playlist names for the
// fixture's first segment (bytes 5..8, "fmp4"): a slice is only reachable by
// the URL a playlist declared, so that is where a test gets one too.
func playlistSliceURL(t *testing.T, srv *Server, blobs storage.Backend, id string) string {
	t.Helper()
	// Fixture servers built by shared helpers have neither the switch nor a
	// secret; a deployment that serves slices has both.
	WithHLSVirtualSegments(true)(srv)
	if srv.hlsSlices == nil {
		srv.hlsSlices = newHLSSliceSigner([]byte(hlsSliceTestSecret))
	}
	key := "streaming-playlists/hls/11111111-1111-1111-1111-111111111111/v1-720.m3u8"
	if _, err := blobs.Put(context.Background(), key, strings.NewReader(byteRangePlaylist)); err != nil {
		t.Fatal(err)
	}
	base := "/api/v1/videos/" + id + "/hls/peertube/"
	body := getWith(srv, base+"v1-720.m3u8", "", "").Body.String()
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "v1-720-fragmented.mp4?br=5_4&") {
			return base + line
		}
	}
	t.Fatalf("no slice URL for the first segment in the served playlist:\n%s", body)
	return ""
}

// Any other range, spelling or parameter would be one more edge cache entry
// and one more origin read, for as many as a caller cares to invent — so the
// only slices served are the ones a playlist of this generation declared.
func TestHLSSliceServesOnlyRangesThePlaylistDeclares(t *testing.T) {
	cfg := testConfig()
	cfg.JWTSecret = hlsSliceTestSecret
	srv, blobs, tcRepo, _, _ := videoServerFullWith(t, cfg, []Option{WithHLSVirtualSegments(true)})
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Imported","privacy":"public"}`)
	seedReadyPeerTubeHLS(t, tcRepo, blobs, id)

	good := playlistSliceURL(t, srv, blobs, id)
	assertBytes(t, getWith(srv, good, "", ""), "fmp4")
	sig := regexp.MustCompile(`&bs=([^&]+)`).FindStringSubmatch(good)
	if sig == nil {
		t.Fatalf("slice URL carries no signature: %s", good)
	}
	file, query, _ := strings.Cut(good, "?")
	for name, bad := range map[string]string{
		"another range, copied signature": strings.Replace(good, "br=5_4", "br=5_3", 1),
		"no signature":                    strings.Replace(good, sig[0], "", 1),
		"tampered signature":              strings.Replace(good, sig[0], "&bs="+strings.Repeat("A", len(sig[1])), 1),
		"extra parameter":                 good + "&x=1",
		"duplicated range":                good + "&br=5_4",
		"duplicated signature":            good + sig[0],
		"escaped spelling":                strings.Replace(good, "br=5_4", "br=5%5F4", 1),
		"empty pair":                      good + "&",
		"another generation":              file + "?" + strings.Split(query, "&v=")[0] + "&v=other",
		"another file":                    strings.Replace(good, "v1-720-fragmented.mp4", "v1-init.mp4", 1),
		"token through the edge":          good + "&pt=x&" + delivery.EdgeOriginParam + "=" + delivery.EdgeOriginValue,
		"wrong edge marker":               good + "&" + delivery.EdgeOriginParam + "=other",
	} {
		rec := getWith(srv, bad, "", "")
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: %s = %d, want 404", name, bad, rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
			t.Errorf("%s: Cache-Control = %q, want no-store", name, cc)
		}
	}
	// With no br the file is the ordinary Range-served object it always was.
	assertBytes(t, getWith(srv, file, "", ""), "fake-fmp4")

	WithHLSVirtualSegments(false)(srv)
	if rec := getWith(srv, good, "", ""); rec.Code != http.StatusNotFound {
		t.Errorf("switch off: %d, want 404", rec.Code)
	}
}
