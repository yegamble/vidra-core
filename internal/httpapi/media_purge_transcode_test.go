package httpapi

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/cdnpurge"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
	"github.com/vidra/vidra-core/internal/transcode"
)

// The per-rendition and audio downloads are served from URLs that do not
// change when a transcode regenerates the objects behind them. A re-encode, or
// an invalidation that drops the ladder, therefore left the edge answering
// with the previous encode — or with a file the origin no longer has at all.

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
	return row, nil
}

// ladderTranscoder is a capable transcoder whose every run produces the same
// two-rung ladder.
type ladderTranscoder struct{}

func (ladderTranscoder) Transcode(_ context.Context, id uuid.UUID, _ string) (media.HLSResult, error) {
	prefix := "streaming-playlists/" + id.String() + "/g2"
	return media.HLSResult{MasterKey: prefix + "/master.m3u8", Renditions: []media.HLSRendition{
		{Height: 480, Width: 640, KeyPrefix: prefix + "/480p"},
		{Height: 720, Width: 1280, KeyPrefix: prefix + "/720p"},
	}}, nil
}

// transcodePurgeServer is the purge harness with the transcode service bound to
// cdnpurge's derived-change bracket — the binding cmd/api makes. A nil
// transcoder is the "transcoding unavailable" install.
func transcodePurgeServer(t *testing.T, tc transcode.Transcoder) (*Server, *purgeRecorder, string, func(privacy string) string) {
	t.Helper()
	opt, rec := testCDNPurge(t)
	srv, blobs, tcRepo, _, videos := videoServerFullWith(t, testConfig(), []Option{opt})
	purges := cdnpurge.NewService(&queueRecorder{}, rec.purge)
	facts := derivedFactsFake{videos: videos, tc: tcRepo}
	srv.transcodesvc = transcode.NewService(tcRepo, tc, transcode.WithDerivedChangeHook(
		func(ctx context.Context, id uuid.UUID) func(context.Context) {
			return purges.DerivedChange(ctx, facts, id)
		}))
	tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
	patchSettings(t, srv, tok, `{"video_replace_enabled":true}`)
	// publish makes a published video with a ready one-rung (240p) ladder.
	publish := func(privacy string) string {
		id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"`+privacy+`"}`)
		seedReadyHLS(t, tcRepo, blobs, id)
		return id
	}
	return srv, rec, tok, publish
}

// wantDerivedPaths names the derived download routes of a ladder.
func wantDerivedPaths(id string, heights ...int) []string {
	base := "/api/v1/videos/" + id + "/download/"
	want := []string{base + "audio"}
	for _, h := range heights {
		want = append(want, base+"hls/"+strconv.Itoa(h), base+"hls/"+strconv.Itoa(h)+"?audio=false")
	}
	sort.Strings(want)
	return want
}

// An admin re-transcode replaces the ladder. The superseded height (240) is
// named as well as the new ones: its row is gone, the origin answers 404 for
// it, and the edge would otherwise go on serving the old file.
func TestAdminRetranscodePurgesTheDerivedDownloads(t *testing.T) {
	srv, rec, tok, publish := transcodePurgeServer(t, ladderTranscoder{})
	id := publish("public")

	if r := postJSONAuth(srv, "/api/v1/admin/videos/"+id+"/transcoding", `{"type":"hls"}`, tok); r.Code != http.StatusAccepted {
		t.Fatalf("run transcoding = %d; body=%s", r.Code, r.Body.String())
	}
	// Queued is not changed: the ladder still serves the previous encode.
	assertNoPurge(t, rec)
	if done, err := srv.transcodesvc.DrainJobs(context.Background(), 1); err != nil || done != 1 {
		t.Fatalf("DrainJobs = %d, %v; want 1 job done", done, err)
	}
	waitForPurge(t, rec, wantDerivedPaths(id, 240, 480, 720))
}

// With no capable transcoder a source replacement drops the ladder outright:
// the derived routes now 404 at the origin, and must stop answering at the edge.
func TestReplaceWithoutATranscoderPurgesTheDerivedDownloads(t *testing.T) {
	srv, rec, tok, publish := transcodePurgeServer(t, nil)
	id := publish("public")

	if r := replaceVideoFileReq(srv, id, "v1.mp4", "video/mp4", "v1 bytes", tok); r.Code != http.StatusOK {
		t.Fatalf("replace = %d; body=%s", r.Code, r.Body.String())
	}
	waitForPurge(t, rec, wantDerivedPaths(id, 240))
}

func TestDerivedChangeOfAPrivateVideoPurgesNothing(t *testing.T) {
	srv, rec, tok, publish := transcodePurgeServer(t, nil)
	id := publish("private")

	if r := replaceVideoFileReq(srv, id, "v1.mp4", "video/mp4", "v1 bytes", tok); r.Code != http.StatusOK {
		t.Fatalf("replace = %d; body=%s", r.Code, r.Body.String())
	}
	assertNoPurge(t, rec)
}

// A video published from its original before its first transcode finished had
// no derived routes — but a request for one in that window was answered 404,
// and the origin states no cache lifetime on that answer, so an edge that
// caches negative answers by default would hide the new files behind it. The
// first ladder is therefore purged like any other.
func TestFirstTranscodeOfAPublishedVideoPurgesTheNewDerivedDownloads(t *testing.T) {
	srv, rec, tok, _ := transcodePurgeServer(t, ladderTranscoder{})
	id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Clip","privacy":"public"}`)

	miss := getWithAuth(srv, "/api/v1/videos/"+id+"/download/audio", "")
	if miss.Code != http.StatusNotFound || miss.Header().Get("Cache-Control") != "" {
		t.Fatalf("derived route before the first transcode = %d, Cache-Control %q; want a 404 with no stated lifetime",
			miss.Code, miss.Header().Get("Cache-Control"))
	}
	if r := postJSONAuth(srv, "/api/v1/admin/videos/"+id+"/transcoding", `{"type":"hls"}`, tok); r.Code != http.StatusAccepted {
		t.Fatalf("run transcoding = %d; body=%s", r.Code, r.Body.String())
	}
	if done, err := srv.transcodesvc.DrainJobs(context.Background(), 1); err != nil || done != 1 {
		t.Fatalf("DrainJobs = %d, %v; want 1 job done", done, err)
	}
	waitForPurge(t, rec, wantDerivedPaths(id, 480, 720))
}
