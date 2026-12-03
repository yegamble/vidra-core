package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/storage"
)

// The policy under test: a poster URL is long-lived ONLY when it is, byte for
// byte, the URL a purge names for the bytes the route is about to serve.
// Everything else keeps the short window it had, or is sent to that URL.
//
// The two long-lived values are spelled as literals on purpose: these tests are
// the contract a CDN operator reads, and a constant renamed in lock-step with
// its test proves nothing about the header on the wire.
// staleVersion is well-formed and no poster's.
const staleVersion = "00000000000000000000000000000000"

const (
	posterLongLived       = "private, max-age=86400"
	posterLongLivedShared = "public, max-age=86400"
	posterEdgeLifetime    = "max-age=31536000"
)

func posterPath(id, query string) string {
	p := "/api/v1/videos/" + id + "/thumbnail"
	if query == "" {
		return p
	}
	return p + "?" + query
}

// currentPosterVersion is the version of the poster the video holds right now.
func currentPosterVersion(t *testing.T, srv *Server, id string) string {
	t.Helper()
	v := srv.videosvc.ThumbnailVersion(context.Background(), uuid.MustParse(id))
	if v == "" {
		t.Fatalf("video %s has no poster version", id)
	}
	return v
}

func request(srv *Server, method, path string, headers map[string]string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// assertEdgeLifetime checks the header that only the operator's edge acts on.
func assertEdgeLifetime(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if got := rec.Header().Get("CDN-Cache-Control"); got != want {
		t.Errorf("CDN-Cache-Control = %q, want %q", got, want)
	}
}

func assertCacheControl(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if cc := rec.Header().Get("Cache-Control"); cc != want {
		t.Errorf("Cache-Control = %q, want %q", cc, want)
	}
}

// assertPosterRedirect asserts a 307 to the canonical URL of version, never
// stored, and returns the Location.
func assertPosterRedirect(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307; body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
	assertCacheControl(t, rec, delivery.CacheNoStore)
	assertEdgeLifetime(t, rec, "")
}

// A request for the current version is served its bytes with the long lifetime,
// privately to a viewer and shared to the operator's own edge — the one cache a
// purge can reach.
func TestVersionedPosterIsLongLived(t *testing.T) {
	srv, blobs, tcRepo := cdnServer(t, false, nil, false)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)
	current := "v=" + currentPosterVersion(t, srv, id)

	rec := getWith(srv, posterPath(id, current), "", "")
	assertBytes(t, rec, "poster-bytes")
	assertCacheControl(t, rec, posterLongLived)

	edge := getWith(srv, posterPath(id, current+"&"+delivery.EdgeOriginParam+"="+delivery.EdgeOriginValue), "", "")
	assertBytes(t, edge, "poster-bytes")
	assertCacheControl(t, edge, posterLongLivedShared)
	// The year is addressed to the edge alone; a viewer is never told it.
	assertEdgeLifetime(t, edge, posterEdgeLifetime)
	assertEdgeLifetime(t, rec, "")
	if len(current) != len("v=")+32 {
		t.Errorf("version %q is not 128 bits of the digest", current)
	}

	// The bare URL is untouched.
	bare := getWith(srv, posterPath(id, ""), "", "")
	assertBytes(t, bare, "poster-bytes")
	assertCacheControl(t, bare, delivery.CacheShortLived)

	// With the edge switched on a viewer is sent to it under the SAME versioned
	// URL, and the redirect keeps its own short private window: only the bytes
	// are long-lived, never the routing decision.
	setCDNDelivery(t, srv, true)
	assertCDNRedirect(t, getWith(srv, posterPath(id, current), "", ""), posterPath(id, current))
}

// A v that is not the current one is never answered with bytes: it is sent to
// the current URL, and the answer is not stored anywhere.
func TestStalePosterVersionRedirectsToCurrent(t *testing.T) {
	srv, blobs, tcRepo := cdnServer(t, false, nil, false)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)
	old := currentPosterVersion(t, srv, id)

	assertPosterRedirect(t, getWith(srv, posterPath(id, "v=0000000000000000"), "", ""), posterPath(id, "v="+old))

	// Replace the poster: the old version stops matching, the new one serves
	// the new bytes.
	if rec := uploadThumbnail(srv, id, "poster.png", "image/png", "second-poster", tok); rec.Code != http.StatusCreated {
		t.Fatalf("replace poster = %d; body=%s", rec.Code, rec.Body.String())
	}
	now := currentPosterVersion(t, srv, id)
	if now == old {
		t.Fatalf("replacing the poster kept version %q", old)
	}
	stale := getWith(srv, posterPath(id, "v="+old), "", "")
	assertPosterRedirect(t, stale, posterPath(id, "v="+now))
	fresh := getWith(srv, stale.Header().Get("Location"), "", "")
	assertBytes(t, fresh, "second-poster")
	assertCacheControl(t, fresh, posterLongLived)

	// The edge's own fetch of a stale version gets the same answer, addressed
	// absolutely: a relative Location would resolve against the edge's base.
	edge := getWith(srv, posterPath(id, "v="+old+"&"+delivery.EdgeOriginParam+"="+delivery.EdgeOriginValue), "", "")
	assertPosterRedirect(t, edge, srv.webOrigin()+posterPath(id, "v="+now))
}

// Only the exact URL a purge names is long-lived. Every other spelling that
// reaches the same bytes is a cache entry nothing could evict, so it is either
// sent to the canonical URL (v alone) or left on the short window (v among
// other parameters).
func TestPosterVersionAliasesAreNeverLongLived(t *testing.T) {
	srv, blobs, tcRepo := cdnServer(t, false, nil, false)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)
	version := currentPosterVersion(t, srv, id)
	canonical := posterPath(id, "v="+version)
	marker := delivery.EdgeOriginParam + "=" + delivery.EdgeOriginValue

	shortLived := map[string]string{
		"extra parameter":         posterPath(id, "v="+version+"&w=320"),
		"extra parameter first":   posterPath(id, "w=320&v="+version),
		"version given twice":     posterPath(id, "v="+version+"&v="+version),
		"marker with a parameter": posterPath(id, "v="+version+"&w=320&"+marker),
	}
	for name, path := range shortLived {
		t.Run(name, func(t *testing.T) {
			rec := getWith(srv, path, "", "")
			assertBytes(t, rec, "poster-bytes")
			if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "max-age=300") {
				t.Errorf("Cache-Control = %q, want the short window", cc)
			}
		})
	}

	redirected := map[string]string{
		"percent-encoded version": posterPath(id, "v=%"+strings.ToUpper(hexByte(version[0]))+version[1:]),
		"upper-case version":      posterPath(id, "v="+strings.ToUpper(version)),
		"trailing separator":      posterPath(id, "v="+version+"&"),
		"empty version":           posterPath(id, "v="),
	}
	for name, path := range redirected {
		t.Run(name, func(t *testing.T) {
			assertPosterRedirect(t, getWith(srv, path, "", ""), canonical)
		})
	}

	// The marker anywhere but where the api mints it is one more parameter.
	rec := getWith(srv, posterPath(id, marker+"&v="+version), "", "")
	assertBytes(t, rec, "poster-bytes")
	assertCacheControl(t, rec, delivery.CacheSharedShortLived)

	// A video id in any spelling but the canonical one is not a route at all,
	// so there is no second path to the same poster.
	upper := getWith(srv, "/api/v1/videos/"+strings.ToUpper(id)+"/thumbnail?v="+version, "", "")
	if upper.Code != http.StatusNotFound {
		t.Errorf("upper-case video id = %d, want 404", upper.Code)
	}
}

func hexByte(b byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[b>>4], digits[b&0x0f]})
}

// A redirect can never point at the URL that produced it, and following one
// always ends at bytes: whatever v a caller sends, at most one hop.
func TestPosterRedirectNeverTargetsItself(t *testing.T) {
	srv, blobs, tcRepo := cdnServer(t, false, nil, false)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)
	version := currentPosterVersion(t, srv, id)

	for _, v := range []string{version, "", "x", strings.ToUpper(version), version + "0", version[:15], "%00", "a&b", "../" + version} {
		path := "/api/v1/videos/" + id + "/thumbnail?v=" + v
		rec := getWith(srv, path, "", "")
		if rec.Code != http.StatusTemporaryRedirect {
			continue
		}
		loc := rec.Header().Get("Location")
		if loc == path {
			t.Fatalf("v=%q redirects to itself", v)
		}
		if next := getWith(srv, loc, "", ""); next.Code != http.StatusOK {
			t.Errorf("v=%q: following %q = %d, want 200", v, loc, next.Code)
		}
	}
}

// A video an anonymous public visitor could not be handed is never long-lived
// and never redirected, whatever v says: exactly what the bare URL answers.
func TestPosterVersionOnNonPublicVideoChangesNothing(t *testing.T) {
	srv, blobs, tcRepo, _, _ := videoServerFullWith(t, testConfig(), nil)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	poster := func(id string) {
		t.Helper()
		if rec := uploadThumbnail(srv, id, "poster.png", "image/png", "poster-bytes", tok); rec.Code != http.StatusCreated {
			t.Fatalf("thumbnail upload = %d; body=%s", rec.Code, rec.Body.String())
		}
	}
	publish := func(id string) {
		t.Helper()
		if rec := uploadVideoFile(srv, id, "clip.mp4", "video/mp4", "video-bytes", tok); rec.Code != http.StatusCreated {
			t.Fatalf("publish upload = %d; body=%s", rec.Code, rec.Body.String())
		}
		seedReadyHLS(t, tcRepo, blobs, id)
	}

	unlisted := createVideo(t, srv, tok, "ada", `{"title":"Unlisted","privacy":"unlisted"}`)
	poster(unlisted)
	publish(unlisted)
	private := createVideo(t, srv, tok, "ada", `{"title":"Private","privacy":"private"}`)
	poster(private)
	publish(private)
	draft := createVideo(t, srv, tok, "ada", `{"title":"Draft","privacy":"public"}`)
	poster(draft)

	// Unlisted is readable without an account, and stays on the short window.
	for _, v := range []string{currentPosterVersion(t, srv, unlisted), staleVersion} {
		rec := getWith(srv, posterPath(unlisted, "v="+v), "", "")
		assertBytes(t, rec, "poster-bytes")
		assertCacheControl(t, rec, delivery.CacheShortLived)
	}
	// Private and unpublished are the owner's alone: hidden from everyone else,
	// and never stored for the owner.
	for _, id := range []string{private, draft} {
		for _, v := range []string{currentPosterVersion(t, srv, id), staleVersion} {
			if rec := getWith(srv, posterPath(id, "v="+v), "", ""); rec.Code != http.StatusNotFound {
				t.Errorf("anonymous GET v=%s = %d, want 404", v, rec.Code)
			}
			rec := getWith(srv, posterPath(id, "v="+v), tok, "")
			assertBytes(t, rec, "poster-bytes")
			assertCacheControl(t, rec, delivery.CacheNoStore)
		}
	}
}

// A request carrying a credential is scoped to one caller: bytes, never stored,
// never redirected — for the current version and for a stale one alike.
func TestCredentialedPosterRequestIsNeverLongLived(t *testing.T) {
	srv, blobs, tcRepo := cdnServer(t, true, nil, false)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)

	for _, v := range []string{currentPosterVersion(t, srv, id), staleVersion} {
		rec := getWith(srv, posterPath(id, "v="+v), tok, "")
		assertBytes(t, rec, "poster-bytes")
		assertCacheControl(t, rec, delivery.CacheNoStore)
	}
}

// The sign-in wall outranks the version: a gated poster is refused to a caller
// without an account and never stored for one with.
func TestSensitiveGatedPosterIsNeverLongLived(t *testing.T) {
	srv, blobs, tcRepo, _, _ := videoServerFullWith(t, testConfig(), nil)
	adminTok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	memberTok := registerAndToken(t, srv, `{"username":"bob","email":"bob@example.test","password":"supersecret"}`)
	id := publishedPublicVideo(t, srv, blobs, tcRepo, adminTok)
	if rec := sendJSONAuth(srv, http.MethodPatch, "/api/v1/videos/"+id, `{"is_sensitive":true}`, adminTok); rec.Code != http.StatusOK {
		t.Fatalf("flag sensitive = %d; body=%s", rec.Code, rec.Body.String())
	}
	path := posterPath(id, "v="+currentPosterVersion(t, srv, id))

	// Gate off: a sensitive public video is ordinary public media.
	assertCacheControl(t, getWith(srv, path, "", ""), posterLongLived)

	patchSettings(t, srv, adminTok, `{"sensitive_anonymous_access":"sign_in"}`)
	if rec := getWith(srv, path, "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
	if rec := getWith(srv, posterPath(id, "v=0000000000000000"), "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous, stale v = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
	rec := getWith(srv, path, memberTok, "")
	assertBytes(t, rec, "poster-bytes")
	assertCacheControl(t, rec, delivery.CacheNoStore)
}

// With no version to compare against there is nothing to redirect to: a video
// without a poster answers 404 as before, and a poster whose row carries no
// usable hash is served on the short window whatever v says.
func TestPosterWithoutAVersionIsNeverRedirected(t *testing.T) {
	srv, blobs, tcRepo, _, repo := videoServerFullWith(t, testConfig(), nil)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")

	bare := createVideo(t, srv, tok, "ada", `{"title":"No poster","privacy":"public"}`)
	for _, q := range []string{"v=0000000000000000", "v="} {
		if rec := getWith(srv, posterPath(bare, q), tok, ""); rec.Code != http.StatusNotFound {
			t.Errorf("no poster, %s = %d, want 404", q, rec.Code)
		}
	}

	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)
	for _, sum := range []string{"", "missing"} {
		files := repo.files[uuid.MustParse(id)]
		for i := range files {
			if files[i].Kind == "thumbnail" {
				files[i].Sha256 = sum
			}
		}
		for _, q := range []string{"v=0000000000000000", "v=", "v=" + mediaroute.ThumbnailVersion(strings.Repeat("a", 64))} {
			rec := getWith(srv, posterPath(id, q), "", "")
			assertBytes(t, rec, "poster-bytes")
			assertCacheControl(t, rec, delivery.CacheShortLived)
		}
	}
}

// The version is a claim about bytes, and the row can be wrong about them: the
// poster is overwritten at one stable key by writes that share no transaction
// with the row. A long lifetime is granted to the bytes that HASH to the
// version, never to whatever the key holds when the row says so.
func TestPosterWhoseBytesDisagreeWithItsRowIsNotLongLived(t *testing.T) {
	srv, blobs, tcRepo := cdnServer(t, false, nil, false)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)
	version := currentPosterVersion(t, srv, id)

	f, err := srv.videosvc.FileForView(context.Background(), uuid.MustParse(id), uuid.Nil, false, "thumbnail")
	if err != nil {
		t.Fatalf("FileForView: %v", err)
	}
	// A concurrent replacement has written its object and not yet its row.
	if _, err := blobs.Put(context.Background(), f.StorageKey, strings.NewReader("someone-elses-poster")); err != nil {
		t.Fatalf("overwrite poster object: %v", err)
	}

	rec := getWith(srv, posterPath(id, "v="+version), "", "")
	assertBytes(t, rec, "someone-elses-poster")
	assertCacheControl(t, rec, delivery.CacheShortLived)

	edge := getWith(srv, posterPath(id, "v="+version+"&"+delivery.EdgeOriginParam+"="+delivery.EdgeOriginValue), "", "")
	assertBytes(t, edge, "someone-elses-poster")
	assertCacheControl(t, edge, delivery.CacheSharedShortLived)
	assertEdgeLifetime(t, edge, "")
}

// "Current" is the row the route serves from — the newest — when concurrent
// replacements have left more than one: an older row's version is stale.
func TestPosterVersionIsTheServedRowsWhenThereAreSeveral(t *testing.T) {
	srv, blobs, tcRepo, _, repo := videoServerFullWith(t, testConfig(), nil)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)
	version := currentPosterVersion(t, srv, id)

	vid := uuid.MustParse(id)
	var older = repo.files[vid][0]
	for _, f := range repo.files[vid] {
		if f.Kind == "thumbnail" {
			older = f
		}
	}
	older.ID = uuid.New()
	older.Sha256 = strings.Repeat("b", 64)
	older.CreatedAt = older.CreatedAt.Add(-1)
	repo.files[vid] = append(repo.files[vid], older)

	assertPosterRedirect(t, getWith(srv, posterPath(id, "v="+mediaroute.ThumbnailVersion(older.Sha256)), "", ""),
		posterPath(id, "v="+version))
	assertCacheControl(t, getWith(srv, posterPath(id, "v="+version), "", ""), posterLongLived)
}

// HEAD, a conditional request and a range all carry the policy of the GET they
// stand in for: a 304 that came back with a shorter lifetime than its 200 would
// quietly undo the long one at the first revalidation.
func TestVersionedPosterHeadConditionalAndRange(t *testing.T) {
	srv, blobs, tcRepo := cdnServer(t, false, nil, false)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)
	path := posterPath(id, "v="+currentPosterVersion(t, srv, id))

	full := getWith(srv, path, "", "")
	etag := full.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("a version-matched poster carries no ETag; headers=%v", full.Header())
	}

	head := request(srv, http.MethodHead, path, nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("HEAD = %d with %d body bytes, want 200 and none", head.Code, head.Body.Len())
	}
	assertCacheControl(t, head, posterLongLived)

	notModified := request(srv, http.MethodGet, path, map[string]string{"If-None-Match": etag})
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match = %d, want 304", notModified.Code)
	}
	assertCacheControl(t, notModified, posterLongLived)

	partial := request(srv, http.MethodGet, path, map[string]string{"Range": "bytes=0-5"})
	if partial.Code != http.StatusPartialContent || partial.Body.String() != "poster" {
		t.Fatalf("Range = %d %q, want 206 %q", partial.Code, partial.Body.String(), "poster")
	}
	assertCacheControl(t, partial, posterLongLived)

	// A validator from a superseded poster must not earn a 304 for the new one.
	if rec := uploadThumbnail(srv, id, "poster.png", "image/png", "second-poster", tok); rec.Code != http.StatusCreated {
		t.Fatalf("replace poster = %d; body=%s", rec.Code, rec.Body.String())
	}
	replaced := request(srv, http.MethodGet, posterPath(id, "v="+currentPosterVersion(t, srv, id)), map[string]string{"If-None-Match": etag})
	assertBytes(t, replaced, "second-poster")

	// The bare URL's own 304 keeps the bare URL's short window.
	bare := getWith(srv, posterPath(id, ""), "", "")
	if lm := bare.Header().Get("Last-Modified"); lm != "" {
		again := request(srv, http.MethodGet, posterPath(id, ""), map[string]string{"If-Modified-Since": lm})
		if again.Code != http.StatusNotModified {
			t.Fatalf("bare If-Modified-Since = %d, want 304", again.Code)
		}
		assertCacheControl(t, again, delivery.CacheShortLived)
	}
}

// A presigned redirect is a per-viewer credential for the object at a key that
// is overwritten in place, so it keeps its own short private window under the
// versioned URL too; only the api's own bytes are long-lived.
func TestVersionedPosterPresignRedirectStaysShortLived(t *testing.T) {
	p := &deliveryFakePresigner{}
	srv, blobs, tcRepo := deliveryServer(t, p, true)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)

	rec := getWith(srv, posterPath(id, "v="+currentPosterVersion(t, srv, id)), "", "")
	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307; body=%s", rec.Code, rec.Body.String())
	}
	assertCacheControl(t, rec, delivery.CachePresignedRedirect)
}

// countingStore is an object store in the shape of the remote one: no local
// path, a seekable reader, and a validator that names the version it opened.
// It counts what verification costs — opens, and reads that drain an object
// without ever seeking, which is the hash and never http.ServeContent (that
// seeks for the length before it reads a byte).
type countingStore struct {
	storage.Backend
	mu          sync.Mutex
	opens       int
	verifyReads int
	// fixedETag, when set, is the validator every object reports: a store
	// whose validator fails to tell two versions apart.
	fixedETag string
	// panicOnRead makes the next read of an object panic.
	panicOnRead bool
}

func (s *countingStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	rc, err := s.Backend.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	body, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(append([]byte("etag:"), body...))
	etag := hex.EncodeToString(sum[:8])
	s.mu.Lock()
	s.opens++
	if s.fixedETag != "" {
		etag = s.fixedETag
	}
	s.mu.Unlock()
	return &countingObject{store: s, r: strings.NewReader(string(body)), etag: etag}, nil
}

func (s *countingStore) counts() (opens, verifyReads int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.opens, s.verifyReads
}

type countingObject struct {
	store   *countingStore
	r       *strings.Reader
	etag    string
	sought  bool
	counted bool
}

func (o *countingObject) Size() int64 { return o.r.Size() }

func (o *countingObject) Read(p []byte) (int, error) {
	o.store.mu.Lock()
	boom := o.store.panicOnRead
	o.store.panicOnRead = false
	o.store.mu.Unlock()
	if boom {
		panic("store read failed hard")
	}
	n, err := o.r.Read(p)
	if err == io.EOF && !o.sought && !o.counted {
		o.counted = true
		o.store.mu.Lock()
		o.store.verifyReads++
		o.store.mu.Unlock()
	}
	return n, err
}

func (o *countingObject) Seek(offset int64, whence int) (int64, error) {
	o.sought = true
	return o.r.Seek(offset, whence)
}
func (o *countingObject) Close() error       { return nil }
func (o *countingObject) ETag() string       { return o.etag }
func (o *countingObject) ModTime() time.Time { return time.Time{} }

// remotePosterServer is cdnServer with its media behind a countingStore.
func remotePosterServer(t *testing.T) (*Server, *countingStore, string, string) {
	t.Helper()
	srv, blobs, tcRepo := cdnServer(t, false, nil, false)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)
	store := &countingStore{Backend: srv.media}
	srv.media = store
	return srv, store, id, tok
}

// Verifying a poster is a whole read and a hash. It is paid once per object
// version, not once per request: an anonymous caller repeating one cheap
// request must not be able to make the origin re-read megabytes each time.
func TestVersionedPosterIsVerifiedOncePerObjectVersion(t *testing.T) {
	srv, store, id, _ := remotePosterServer(t)
	path := posterPath(id, "v="+currentPosterVersion(t, srv, id))
	edgePath := path + "&" + delivery.EdgeOriginParam + "=" + delivery.EdgeOriginValue

	first := getWith(srv, path, "", "")
	assertBytes(t, first, "poster-bytes")
	assertCacheControl(t, first, posterLongLived)
	etag := first.Header().Get("ETag")
	if _, verified := store.counts(); verified != 1 {
		t.Fatalf("first request verified %d times, want 1", verified)
	}

	for i := 0; i < 5; i++ {
		rec := getWith(srv, path, "", "")
		assertBytes(t, rec, "poster-bytes")
		assertCacheControl(t, rec, posterLongLived)
		if got := rec.Header().Get("ETag"); got != etag {
			t.Errorf("ETag = %q on a repeat, want the digest %q", got, etag)
		}
	}
	head := request(srv, http.MethodHead, path, nil)
	assertCacheControl(t, head, posterLongLived)
	partial := request(srv, http.MethodGet, path, map[string]string{"Range": "bytes=0-5"})
	if partial.Code != http.StatusPartialContent || partial.Body.String() != "poster" {
		t.Fatalf("Range = %d %q, want 206 %q", partial.Code, partial.Body.String(), "poster")
	}
	edge := getWith(srv, edgePath, "", "")
	assertBytes(t, edge, "poster-bytes")
	assertCacheControl(t, edge, posterLongLivedShared)
	assertEdgeLifetime(t, edge, posterEdgeLifetime)
	if _, verified := store.counts(); verified != 1 {
		t.Errorf("%d verifying reads after repeats, HEAD, Range and an edge fetch; want the first one only", verified)
	}

	// A caller that already holds these bytes is told so without the store
	// being touched at all.
	opensBefore, _ := store.counts()
	notModified := request(srv, http.MethodGet, edgePath, map[string]string{"If-None-Match": etag})
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match = %d, want 304", notModified.Code)
	}
	assertCacheControl(t, notModified, posterLongLivedShared)
	assertEdgeLifetime(t, notModified, posterEdgeLifetime)
	if opens, _ := store.counts(); opens != opensBefore {
		t.Errorf("a 304 for the row's own digest opened the object %d times", opens-opensBefore)
	}

	// A new object version at the key is a new verification, and one that
	// fails: what was remembered about the old version grants nothing.
	f, err := srv.videosvc.FileForView(context.Background(), uuid.MustParse(id), uuid.Nil, false, "thumbnail")
	if err != nil {
		t.Fatalf("FileForView: %v", err)
	}
	if _, err := store.Put(context.Background(), f.StorageKey, strings.NewReader("someone-elses-poster")); err != nil {
		t.Fatalf("overwrite poster object: %v", err)
	}
	swapped := getWith(srv, edgePath, "", "")
	assertBytes(t, swapped, "someone-elses-poster")
	assertCacheControl(t, swapped, delivery.CacheSharedShortLived)
	assertEdgeLifetime(t, swapped, "")
	if _, verified := store.counts(); verified != 2 {
		t.Errorf("%d verifying reads after the object changed, want 2", verified)
	}
}

// Verification is bounded: when every slot is taken the poster is still
// served, on the short policy, rather than queueing reads behind one another.
func TestSaturatedPosterVerificationFailsSafe(t *testing.T) {
	srv, store, id, _ := remotePosterServer(t)
	path := posterPath(id, "v="+currentPosterVersion(t, srv, id)) + "&" + delivery.EdgeOriginParam + "=" + delivery.EdgeOriginValue

	srv.pinnedPosters.mu.Lock()
	srv.pinnedPosters.reading = maxPinnedPosterReads
	srv.pinnedPosters.mu.Unlock()

	rec := getWith(srv, path, "", "")
	assertBytes(t, rec, "poster-bytes")
	assertCacheControl(t, rec, delivery.CacheSharedShortLived)
	assertEdgeLifetime(t, rec, "")
	if _, verified := store.counts(); verified != 0 {
		t.Errorf("a saturated verifier still read the object %d times", verified)
	}

	srv.pinnedPosters.mu.Lock()
	srv.pinnedPosters.reading = 0
	srv.pinnedPosters.mu.Unlock()
	after := getWith(srv, path, "", "")
	assertCacheControl(t, after, posterLongLivedShared)
	if srv.pinnedPosters.reading != 0 {
		t.Errorf("verification left %d slots held", srv.pinnedPosters.reading)
	}
}

// http.ServeContent answers some requests with an error of its own — a Range
// nothing satisfies, a precondition that fails. Those are not the verified
// bytes, so nothing about them may be kept: not the edge's year, and not the
// day either. Checked on both ways a verified poster is served: read and hashed
// (local storage) and remembered (a store with a validator).
func TestPosterErrorResponsesCarryNoLifetime(t *testing.T) {
	local, blobs, tcRepo := cdnServer(t, false, nil, false)
	tok := createChannelFor(t, local, "ada", "ada@example.test", "ada")
	localID := publishedPublicVideo(t, local, blobs, tcRepo, tok)
	remote, _, remoteID, _ := remotePosterServer(t)

	for _, tc := range []struct {
		name string
		srv  *Server
		id   string
	}{{"verified on every request", local, localID}, {"remembered", remote, remoteID}} {
		t.Run(tc.name, func(t *testing.T) {
			path := posterPath(tc.id, "v="+currentPosterVersion(t, tc.srv, tc.id)) + "&" + delivery.EdgeOriginParam + "=" + delivery.EdgeOriginValue
			// Prime, so the second server answers from what it remembered.
			ok := getWith(tc.srv, path, "", "")
			assertEdgeLifetime(t, ok, posterEdgeLifetime)
			etag := ok.Header().Get("ETag")

			for _, bad := range []struct {
				name    string
				headers map[string]string
				want    int
			}{
				{"a Range past the end", map[string]string{"Range": "bytes=9999999-"}, http.StatusRequestedRangeNotSatisfiable},
				{"a Range that is not one", map[string]string{"Range": "bytes=abc"}, http.StatusRequestedRangeNotSatisfiable},
				{"an If-Match that does not", map[string]string{"If-Match": `"nope"`}, http.StatusPreconditionFailed},
			} {
				rec := request(tc.srv, http.MethodGet, path, bad.headers)
				if rec.Code != bad.want {
					t.Errorf("%s: status = %d, want %d", bad.name, rec.Code, bad.want)
				}
				if got := rec.Header().Get("CDN-Cache-Control"); got != "" {
					t.Errorf("%s: CDN-Cache-Control = %q on a %d", bad.name, got, rec.Code)
				}
				if got := rec.Header().Get("Cache-Control"); got != delivery.CacheNoStore {
					t.Errorf("%s: Cache-Control = %q on a %d, want %q", bad.name, got, rec.Code, delivery.CacheNoStore)
				}
			}

			// The answers that ARE the verified bytes, or vouch for them, keep it.
			for _, good := range []struct {
				name, method string
				headers      map[string]string
				want         int
			}{
				{"GET", http.MethodGet, nil, http.StatusOK},
				{"HEAD", http.MethodHead, nil, http.StatusOK},
				{"Range", http.MethodGet, map[string]string{"Range": "bytes=0-5"}, http.StatusPartialContent},
				{"If-None-Match", http.MethodGet, map[string]string{"If-None-Match": etag}, http.StatusNotModified},
				{"If-None-Match among others", http.MethodGet, map[string]string{"If-None-Match": `"other", ` + etag}, http.StatusNotModified},
			} {
				rec := request(tc.srv, good.method, path, good.headers)
				if rec.Code != good.want {
					t.Errorf("%s: status = %d, want %d", good.name, rec.Code, good.want)
				}
				assertCacheControl(t, rec, posterLongLivedShared)
				assertEdgeLifetime(t, rec, posterEdgeLifetime)
			}
		})
	}
}

// A verifying read that panics must give its slot back: four leaked slots
// would demote every poster on the instance until restart.
func TestPosterVerificationSlotSurvivesAPanic(t *testing.T) {
	srv, store, id, _ := remotePosterServer(t)
	path := posterPath(id, "v="+currentPosterVersion(t, srv, id))

	store.mu.Lock()
	store.panicOnRead = true
	store.mu.Unlock()
	func() {
		defer func() { _ = recover() }()
		_ = getWith(srv, path, "", "")
	}()
	srv.pinnedPosters.mu.Lock()
	held := srv.pinnedPosters.reading
	srv.pinnedPosters.mu.Unlock()
	if held != 0 {
		t.Errorf("a panicking read left %d verification slots held", held)
	}
}

// What is remembered is one object version, and a validator alone is a store's
// say-so: the length is remembered beside it, so a store whose validator fails
// to tell two versions apart still cannot pass a different-sized object off as
// the verified one.
func TestRememberedPosterIsNotTrustedAtADifferentSize(t *testing.T) {
	srv, store, id, _ := remotePosterServer(t)
	store.fixedETag = "same-for-everything"
	path := posterPath(id, "v="+currentPosterVersion(t, srv, id))

	assertCacheControl(t, getWith(srv, path, "", ""), posterLongLived)
	f, err := srv.videosvc.FileForView(context.Background(), uuid.MustParse(id), uuid.Nil, false, "thumbnail")
	if err != nil {
		t.Fatalf("FileForView: %v", err)
	}
	if _, err := store.Put(context.Background(), f.StorageKey, strings.NewReader("someone-elses-poster")); err != nil {
		t.Fatalf("overwrite poster object: %v", err)
	}
	rec := getWith(srv, path, "", "")
	assertBytes(t, rec, "someone-elses-poster")
	assertCacheControl(t, rec, delivery.CacheShortLived)
}
