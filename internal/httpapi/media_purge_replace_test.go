package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/cdnpurge"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/video"
)

// A source replacement stores the new file at a NEW versioned key and the
// video stays published. The edge does not cache by key: it holds the bytes
// under the route, and the two routes the original answers (/original and
// /download/original) do not change when the key does. So the superseded
// source kept being served from a shared cache for that entry's whole lifetime
// while the origin had already moved on — and neither caller invalidated it.

// switchProber fails on demand, so one server can publish a video and then
// refuse its replacement at the probe — after the new blob is stored and
// before anything is swapped.
type switchProber struct{ err *error }

func (p switchProber) Probe(context.Context, string) (media.Metadata, error) {
	return media.Metadata{DurationSeconds: 2, Width: 320, Height: 240}, *p.err
}

// replacePurgeServer is the video harness with the purge recorder mounted and
// the video service's replacement hook bound to cdnpurge's replaced-asset
// purge — the binding cmd/api makes, with the recorder standing in for the CDN.
func replacePurgeServer(t *testing.T, probeErr *error) (*Server, *purgeRecorder, string) {
	t.Helper()
	opt, rec := testCDNPurge(t)
	purges := cdnpurge.NewService(&queueRecorder{}, rec.purge)
	srv, _, _, _, _ := videoServerFullWith(t, testConfig(), []Option{opt},
		video.WithProber(switchProber{err: probeErr}),
		video.WithMediaReplacedHook(func(ctx context.Context, id uuid.UUID, kind, replaced string) {
			purges.PurgeReplacedAsset(ctx, id, kind, replaced)
		}))
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	patchSettings(t, srv, tok, `{"video_replace_enabled":true}`)
	return srv, rec, tok
}

func wantReplacedSourcePaths(id string) []string {
	want := []string{
		"/api/v1/videos/" + id + "/original",
		"/api/v1/videos/" + id + "/download/original",
	}
	sort.Strings(want)
	return want
}

func TestReplaceSourcePurgesTheSupersededOriginal(t *testing.T) {
	srv, rec, tok := replacePurgeServer(t, new(error))
	id := publishVideoWithFile(t, srv, tok, "ada", "Clip", "v0 bytes")

	if r := replaceVideoFileReq(srv, id, "v1.mp4", "video/mp4", "v1 bytes", tok); r.Code != http.StatusOK {
		t.Fatalf("replace = %d; body=%s", r.Code, r.Body.String())
	}
	waitForPurge(t, rec, wantReplacedSourcePaths(id))
	// The premise: the route really does answer with different bytes now.
	if got := replacedOriginal(t, srv, id, ""); got != "v1 bytes" {
		t.Fatalf("anonymous /original = %q, want the replacement", got)
	}
}

// The chunked shape swaps the source in the finalize worker, outside any
// request: a purge hung on the multipart handler would miss every replacement
// large enough to be sent in chunks.
func TestChunkedReplaceSourcePurgesTheSupersededOriginal(t *testing.T) {
	srv, rec, tok := replacePurgeServer(t, new(error))
	id := publishVideoWithFile(t, srv, tok, "ada", "Clip", "v0 bytes")

	body := []byte("0123456789ABCDEF") // exactly one 16-byte chunk
	r := sendJSONAuth(srv, http.MethodPost, "/api/v1/videos/"+id+"/replace-session",
		`{"size":16,"filename":"v1.mp4"}`, tok)
	if r.Code != http.StatusCreated {
		t.Fatalf("open replace session = %d; body=%s", r.Code, r.Body.String())
	}
	var sess uploadSessionResponse
	if err := json.Unmarshal(r.Body.Bytes(), &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if r := putChunkAuth(srv, sess.UploadID, 0, body, tok); r.Code != http.StatusOK {
		t.Fatalf("put chunk = %d; body=%s", r.Code, r.Body.String())
	}
	if r := completeUploadSession(srv, sess.UploadID, tok); r.Code != http.StatusAccepted {
		t.Fatalf("complete = %d; body=%s", r.Code, r.Body.String())
	}
	// Accepted is not swapped: nothing may be invalidated while the origin
	// still serves the previous source, or the edge refills from it.
	assertNoPurge(t, rec)
	if done := drainFinalize(t, srv); done != 1 {
		t.Fatalf("finalize drain completed %d jobs, want 1", done)
	}
	waitForPurge(t, rec, wantReplacedSourcePaths(id))
}

// A private video was never handed to a shared cache, so replacing its source
// must spend nothing.
func TestReplaceSourceOfAPrivateVideoPurgesNothing(t *testing.T) {
	srv, rec, tok := replacePurgeServer(t, new(error))
	id := createVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"private"}`)
	if r := uploadVideoFile(srv, id, "orig.mp4", "video/mp4", "v0 bytes", tok); r.Code != http.StatusCreated {
		t.Fatalf("publish upload = %d; body=%s", r.Code, r.Body.String())
	}
	if r := replaceVideoFileReq(srv, id, "v1.mp4", "video/mp4", "v1 bytes", tok); r.Code != http.StatusOK {
		t.Fatalf("replace = %d; body=%s", r.Code, r.Body.String())
	}
	assertNoPurge(t, rec)
}

// A replacement refused before the swap leaves the route answering with the
// same bytes the edge holds: evicting them would be a cold start for nothing.
func TestRefusedReplaceSourcePurgesNothing(t *testing.T) {
	probeErr := new(error)
	srv, rec, tok := replacePurgeServer(t, probeErr)
	id := publishVideoWithFile(t, srv, tok, "ada", "Clip", "v0 bytes")

	*probeErr = errors.New("corrupt media")
	if r := replaceVideoFileReq(srv, id, "v1.mp4", "video/mp4", "not a video", tok); r.Code < 400 {
		t.Fatalf("replace of an unplayable file = %d, want a refusal; body=%s", r.Code, r.Body.String())
	}
	assertNoPurge(t, rec)
	if got := replacedOriginal(t, srv, id, ""); got != "v0 bytes" {
		t.Fatalf("anonymous /original = %q, want the untouched source", got)
	}
}
