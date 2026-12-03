package httpapi

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/cdnpurge"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/transcode"
)

// The per-rendition and audio downloads and the WebM alternate are served from
// URLs that do not change when a transcode regenerates the objects behind
// them. A re-encode, an invalidation that drops the ladder, or a dead-lettered
// job that blanks it therefore left the edge answering with the previous
// encode — or with a file the origin no longer has at all.

// derivedFactsFake answers cdnpurge.DerivedFacts from the harness's two fakes,
// the way one SQL statement answers it from the tables they stand for.
type derivedFactsFake struct {
	videos *videoFakeRepo
	tc     *transcodeFakeRepo
}

func (f derivedFactsFake) GetVideoByID(ctx context.Context, id uuid.UUID) (sqlcgen.GetVideoByIDRow, error) {
	return f.videos.GetVideoByID(ctx, id)
}

func (f derivedFactsFake) ListVideoDownloadFacts(_ context.Context, id uuid.UUID) (sqlcgen.ListVideoDownloadFactsRow, error) {
	row := sqlcgen.ListVideoDownloadFactsRow{HasPlaylist: f.tc.playlists[id].MasterKey != ""}
	for _, r := range f.tc.renditions[id] {
		row.RenditionHeights = append(row.RenditionHeights, r.Height)
	}
	row.HasWebm = slices.ContainsFunc(f.tc.files[id], func(vf sqlcgen.VideoFile) bool { return vf.Kind == "webm" })
	return row, nil
}

// ladderTranscoder is a capable transcoder whose every run produces the same
// two-rung ladder and a WebM alternate.
type ladderTranscoder struct{}

func (ladderTranscoder) Transcode(_ context.Context, id uuid.UUID, _ string) (media.HLSResult, error) {
	prefix := "streaming-playlists/" + id.String() + "/g2"
	return media.HLSResult{MasterKey: prefix + "/master.m3u8", WebMKey: prefix + "/vp9.webm", Renditions: []media.HLSRendition{
		{Height: 480, Width: 640, KeyPrefix: prefix + "/480p"},
		{Height: 720, Width: 1280, KeyPrefix: prefix + "/720p"},
	}}, nil
}

// brokenTranscoder gives the verdict that dead-letters a job on its first run.
type brokenTranscoder struct{}

func (brokenTranscoder) Transcode(context.Context, uuid.UUID, string) (media.HLSResult, error) {
	return media.HLSResult{}, media.NewPermanentError("source has no decodable stream")
}

type transcodePurge struct {
	srv   *Server
	queue *queueRecorder
	tok   string
	// publish makes a published video with a ready one-rung (240p) ladder.
	publish func(privacy string) string
}

// transcodePurgeServer is the purge harness with the transcode service bound to
// cdnpurge's derived-change bracket — the binding cmd/api makes. A nil
// transcoder is the "transcoding unavailable" install. The purge is QUEUED, so
// the queue is what the tests read.
func transcodePurgeServer(t *testing.T, tc transcode.Transcoder) transcodePurge {
	t.Helper()
	opt, rec := testCDNPurge(t)
	srv, blobs, tcRepo, _, videos := videoServerFullWith(t, testConfig(), []Option{opt})
	queue := &queueRecorder{}
	purges := cdnpurge.NewService(queue, rec.purge)
	facts := derivedFactsFake{videos: videos, tc: tcRepo}
	srv.transcodesvc = transcode.NewService(tcRepo, tc, transcode.WithDerivedChangeHook(
		func(ctx context.Context, id uuid.UUID) func(context.Context) {
			return purges.DerivedChange(ctx, facts, id)
		}))
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	patchSettings(t, srv, tok, `{"video_replace_enabled":true}`)
	return transcodePurge{srv: srv, queue: queue, tok: tok, publish: func(privacy string) string {
		id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"`+privacy+`"}`)
		seedReadyHLS(t, tcRepo, blobs, id)
		return id
	}}
}

// retranscode queues an admin re-transcode and drains it; want is how many
// jobs the drain should report done.
func (h transcodePurge) retranscode(t *testing.T, id string, want int) {
	t.Helper()
	if r := postJSONAuth(h.srv, "/api/v1/admin/videos/"+id+"/transcoding", `{"type":"hls"}`, h.tok); r.Code != http.StatusAccepted {
		t.Fatalf("run transcoding = %d; body=%s", r.Code, r.Body.String())
	}
	// Queued is not changed: the ladder still serves the previous encode.
	if got := h.queue.enqueuedURLs(); len(got) != 0 {
		t.Fatalf("queued %v before any byte changed", got)
	}
	if done, err := h.srv.transcodesvc.DrainJobs(context.Background(), 1); err != nil || done != want {
		t.Fatalf("DrainJobs = %d, %v; want %d", done, err, want)
	}
}

// wantQueued asserts the derived-change purge was queued as exactly want.
func (h transcodePurge) wantQueued(t *testing.T, want []string) {
	t.Helper()
	sort.Strings(want)
	var got [][]string
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if got = h.queue.enqueuedURLs(); len(got) > 0 {
			break
		}
	}
	if len(got) != 1 || !slices.Equal(got[0], want) {
		t.Fatalf("queued purges =\n %v\nwant one job of\n %v", got, want)
	}
}

// derivedDownloads names the derived download routes of a ladder.
func derivedDownloads(id string, heights ...int) []string {
	base := "/api/v1/videos/" + id + "/download/"
	want := []string{base + "audio"}
	for _, h := range heights {
		want = append(want, base+"hls/"+strconv.Itoa(h), base+"hls/"+strconv.Itoa(h)+"?audio=false")
	}
	return want
}

func webmPair(id string) []string {
	return []string{"/api/v1/videos/" + id + "/webm", "/api/v1/videos/" + id + "/download/webm"}
}

// An admin re-transcode replaces the ladder. The superseded height (240) is
// named as well as the new ones: its row is gone, the origin answers 404 for
// it, and the edge would otherwise go on serving the old file.
func TestAdminRetranscodePurgesTheDerivedDownloads(t *testing.T) {
	h := transcodePurgeServer(t, ladderTranscoder{})
	id := h.publish("public")
	h.retranscode(t, id, 1)
	h.wantQueued(t, append(derivedDownloads(id, 240, 480, 720), webmPair(id)...))
}

// /webm is a PLAYBACK route, fenced on visibility alone: a video with its
// downloads switched off still has it at the edge.
func TestRetranscodeOfAVideoWithDownloadsOffStillPurgesTheWebM(t *testing.T) {
	h := transcodePurgeServer(t, ladderTranscoder{})
	id := h.publish("public")
	if r := doJSON(h.srv, http.MethodPatch, "/api/v1/videos/"+id, h.tok, `{"download_enabled":false}`); r.Code != http.StatusOK {
		t.Fatalf("disable downloads = %d; body=%s", r.Code, r.Body.String())
	}
	h.retranscode(t, id, 1)
	got := h.queue.enqueuedURLs()
	if len(got) != 1 || !slices.Contains(got[0], "/api/v1/videos/"+id+"/webm") {
		t.Fatalf("queued purges = %v, want one job naming /webm", got)
	}
}

// A job that dead-letters blanks the ready playlist: the per-rendition and
// audio downloads go from 200 to 404 at the origin with no new encode at all.
func TestDeadLetteredRetranscodePurgesTheDerivedDownloads(t *testing.T) {
	h := transcodePurgeServer(t, brokenTranscoder{})
	id := h.publish("public")
	h.retranscode(t, id, 0)
	h.wantQueued(t, derivedDownloads(id, 240))
}

// With no capable transcoder a source replacement drops the ladder outright:
// the derived routes now 404 at the origin, and must stop answering at the edge.
func TestReplaceWithoutATranscoderPurgesTheDerivedDownloads(t *testing.T) {
	h := transcodePurgeServer(t, nil)
	id := h.publish("public")
	if r := replaceVideoFileReq(h.srv, id, "v1.mp4", "video/mp4", "v1 bytes", h.tok); r.Code != http.StatusOK {
		t.Fatalf("replace = %d; body=%s", r.Code, r.Body.String())
	}
	h.wantQueued(t, derivedDownloads(id, 240))
}

func TestDerivedChangeOfAPrivateVideoPurgesNothing(t *testing.T) {
	h := transcodePurgeServer(t, nil)
	id := h.publish("private")
	if r := replaceVideoFileReq(h.srv, id, "v1.mp4", "video/mp4", "v1 bytes", h.tok); r.Code != http.StatusOK {
		t.Fatalf("replace = %d; body=%s", r.Code, r.Body.String())
	}
	time.Sleep(100 * time.Millisecond)
	if got := h.queue.enqueuedURLs(); len(got) != 0 {
		t.Fatalf("queued %v, want nothing", got)
	}
}

// A video published from its original before its first transcode finished had
// no derived routes, and a request for one in that window was answered 404.
// That answer must say it is not to be stored — an edge that caches negative
// answers by default would otherwise hide the files the transcode then writes.
// The first ladder is still purged like any other: the fence, not the history,
// decides, and a few calls are cheaper than trusting every edge with a header.
func TestFirstTranscodeOfAPublishedVideoPurgesTheNewDerivedDownloads(t *testing.T) {
	h := transcodePurgeServer(t, ladderTranscoder{})
	id := createPublishedVideo(t, h.srv, h.tok, "ada", `{"title":"Clip","privacy":"public"}`)

	for _, route := range []string{"/download/audio", "/download/hls/480", "/download/webm", "/webm"} {
		miss := getWithAuth(h.srv, "/api/v1/videos/"+id+route, "")
		if miss.Code != http.StatusNotFound || miss.Header().Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s before the first transcode = %d, Cache-Control %q; want a 404 that is not to be stored",
				route, miss.Code, miss.Header().Get("Cache-Control"))
		}
	}
	h.retranscode(t, id, 1)
	h.wantQueued(t, append(derivedDownloads(id, 480, 720), webmPair(id)...))
}

// The same for a row that 404s before any handler has looked for an object: a
// video that does not exist, and one an anonymous visitor may not see.
func TestMediaRouteErrorsAreNeverStorable(t *testing.T) {
	h := transcodePurgeServer(t, nil)
	hidden := h.publish("private")
	for _, path := range []string{
		"/api/v1/videos/" + uuid.NewString() + "/download/audio",
		"/api/v1/videos/" + uuid.NewString() + "/webm",
		"/api/v1/videos/" + hidden + "/download/hls/240",
		"/api/v1/videos/" + hidden + "/webm",
		"/api/v1/videos/" + hidden + "/original",
	} {
		miss := getWithAuth(h.srv, path, "")
		if miss.Code < 400 || miss.Header().Get("Cache-Control") != "private, no-store" {
			t.Errorf("%s = %d, Cache-Control %q; want an error that is not to be stored", path, miss.Code, miss.Header().Get("Cache-Control"))
		}
	}
}
