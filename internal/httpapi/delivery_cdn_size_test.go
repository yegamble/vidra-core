package httpapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/vidra/vidra-core/internal/cdn"
	"github.com/vidra/vidra-core/internal/delivery"
	"github.com/vidra/vidra-core/internal/storage"
)

// cdnServerWithObjectLimit is cdnServer with the edge's largest-object limit
// set, CDN delivery on.
func cdnServerWithObjectLimit(t *testing.T, limit int64) (*Server, storage.Backend, *transcodeFakeRepo) {
	t.Helper()
	provider, err := cdn.New(cdn.Config{BaseURL: testCDNBase}, nil)
	if err != nil {
		t.Fatalf("cdn.New: %v", err)
	}
	srv, blobs, tcRepo, _, _ := videoServerFullWith(t, testConfig(), []Option{
		WithDeliveryCDN(provider.EdgeURL, provider.Purge),
		WithDeliveryCDNMaxObjectBytes(limit),
	})
	setCDNDelivery(t, srv, true)
	return srv, blobs, tcRepo
}

// TestCDNNeverTakesAnObjectTheEdgeCannotStore. The original ("video-bytes", 11
// bytes) and the imported single-file rendition are both over a 4-byte limit,
// so neither is redirected: the api-proxy serves them, Range and all. The
// original's size comes from its row; the imported rendition has no row and is
// measured in the store — the two ways a size reaches the fence.
func TestCDNNeverTakesAnObjectTheEdgeCannotStore(t *testing.T) {
	srv, blobs, tcRepo := cdnServerWithObjectLimit(t, 4)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)

	assertBytes(t, getWith(srv, "/api/v1/videos/"+id+"/original", "", ""), "video-bytes")

	imported := createPublishedVideo(t, srv, tok, "ada", `{"title":"Imported","privacy":"public"}`)
	seedReadyPeerTubeHLS(t, tcRepo, blobs, imported)
	path := "/api/v1/videos/" + imported + "/hls/peertube/v1-720-fragmented.mp4"
	if rec := getWith(srv, path, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("oversized imported rendition = %d (Location %q), want 200 from the api",
			rec.Code, rec.Header().Get("Location"))
	}
}

// TestCDNObjectLimitLeavesSmallObjectsOnTheEdge is the other half: the fence is
// about size, not class. Under the limit, the same two routes still redirect.
func TestCDNObjectLimitLeavesSmallObjectsOnTheEdge(t *testing.T) {
	srv, blobs, tcRepo := cdnServerWithObjectLimit(t, 1<<20)
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	id := publishedPublicVideo(t, srv, blobs, tcRepo, tok)

	assertCDNRedirect(t, getWith(srv, "/api/v1/videos/"+id+"/original", "", ""), "/api/v1/videos/"+id+"/original")

	imported := createPublishedVideo(t, srv, tok, "ada", `{"title":"Imported","privacy":"public"}`)
	seedReadyPeerTubeHLS(t, tcRepo, blobs, imported)
	path := "/api/v1/videos/" + imported + "/hls/peertube/v1-720-fragmented.mp4"
	assertCDNRedirect(t, getWith(srv, path, "", ""), path)
}

// countingStatter is a remote-shaped store: it can stat (S3's HEAD) but exposes
// no local path, and counts the metadata calls the fence spends.
type countingStatter struct {
	storage.Backend
	sizes map[string]int64
	stats int
}

func (c *countingStatter) Stat(_ context.Context, key string) (int64, bool, error) {
	c.stats++
	size, ok := c.sizes[key]
	return size, ok, nil
}

// edgeCandidate is a request the edge could be offered: public, anonymous.
var edgeCandidate = delivery.Request{Eligible: true}

// TestEdgeObjectSizeSpendsNoMetadataCallItCannotUse pins where the fence does
// NOT measure. Each case is a request whose answer cannot change which source
// the resolver picks, so a metadata call there is pure cost on the media path.
func TestEdgeObjectSizeSpendsNoMetadataCallItCannotUse(t *testing.T) {
	const big = "streaming-playlists/hls/v/v1-720-fragmented.mp4"
	for _, tc := range []struct {
		name  string
		cdnOn bool
		key   string
		req   delivery.Request
	}{
		{"cdn delivery switched off", false, big, edgeCandidate},
		{"edge origin fetch", true, big, delivery.Request{Eligible: true, FromEdge: true}},
		{"credentialed", true, big, delivery.Request{Eligible: true, Credentialed: true}},
		{"not eligible", true, big, delivery.Request{}},
		{"cmaf init segment", true, "hls/v/cmaf/init-0.mp4", edgeCandidate},
		{"cmaf iframe segment", true, "hls/v/cmaf/iframe-0.mp4", edgeCandidate},
		{"cmaf media segment", true, "hls/v/cmaf/chunk-0-00001.m4s", edgeCandidate},
		{"image", true, "thumbnails/v.jpg", edgeCandidate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, blobs, _ := cdnServerWithObjectLimit(t, 4)
			setCDNDelivery(t, srv, tc.cdnOn)
			store := &countingStatter{Backend: blobs, sizes: map[string]int64{tc.key: 1 << 30}}
			srv.media = store
			if got := srv.edgeObjectSize(context.Background(), mediaAsset{key: tc.key}, tc.req); got != 0 {
				t.Errorf("size = %d, want 0 (unknown)", got)
			}
			if store.stats != 0 {
				t.Errorf("metadata calls = %d, want 0", store.stats)
			}
		})
	}
}

// TestEdgeObjectSizeMeasuresOncePerObject. A player walks a single-file
// rendition in dozens of ranged requests; the store is asked once.
func TestEdgeObjectSizeMeasuresOncePerObject(t *testing.T) {
	const key = "streaming-playlists/hls/v/v1-720-fragmented.mp4"
	srv, blobs, _ := cdnServerWithObjectLimit(t, 4)
	store := &countingStatter{Backend: blobs, sizes: map[string]int64{key: 1 << 30}}
	srv.media = store
	for range 3 {
		if got := srv.edgeObjectSize(context.Background(), mediaAsset{key: key}, edgeCandidate); got != 1<<30 {
			t.Fatalf("size = %d, want %d", got, 1<<30)
		}
	}
	if store.stats != 1 {
		t.Errorf("metadata calls = %d, want 1", store.stats)
	}
}

// TestEdgeObjectSizeDoesNotRememberANonAnswer. A store that can only say
// "exists" (a migration-time fallback pair) reports size 0. That is "unknown",
// and remembering it as a measurement would switch the fence off for the object
// for the whole cache lifetime — including after the store can answer again.
func TestEdgeObjectSizeDoesNotRememberANonAnswer(t *testing.T) {
	const key = "streaming-playlists/hls/v/v1-720-fragmented.mp4"
	srv, blobs, _ := cdnServerWithObjectLimit(t, 4)
	store := &countingStatter{Backend: blobs, sizes: map[string]int64{key: 0}}
	srv.media = store
	if got := srv.edgeObjectSize(context.Background(), mediaAsset{key: key}, edgeCandidate); got != 0 {
		t.Fatalf("size = %d, want 0", got)
	}
	store.sizes[key] = 1 << 30
	if got := srv.edgeObjectSize(context.Background(), mediaAsset{key: key}, edgeCandidate); got != 1<<30 {
		t.Errorf("size after the store can answer = %d, want %d", got, 1<<30)
	}
}
