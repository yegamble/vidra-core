package httpapi

import (
	"net/http"
	"testing"

	"github.com/vidra/vidra-core/internal/cdn"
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
