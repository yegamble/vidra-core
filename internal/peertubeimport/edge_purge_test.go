package peertubeimport

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/vidra/vidra-core/internal/cdnpurge"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/storage"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type failingVideoFacts struct{ err error }

func (f failingVideoFacts) GetVideoFileByKind(context.Context, sqlcgen.GetVideoFileByKindParams) (sqlcgen.VideoFile, error) {
	return sqlcgen.VideoFile{}, f.err
}

func (f failingVideoFacts) ListVideoFiles(context.Context, uuid.UUID) ([]sqlcgen.VideoFile, error) {
	return nil, f.err
}

func (f failingVideoFacts) ListVideoDownloadFacts(context.Context, uuid.UUID) (sqlcgen.ListVideoDownloadFactsRow, error) {
	return sqlcgen.ListVideoDownloadFactsRow{}, f.err
}

func (f failingVideoFacts) GetStreamingPlaylist(context.Context, uuid.UUID) (sqlcgen.StreamingPlaylist, error) {
	return sqlcgen.StreamingPlaylist{}, f.err
}

func edgePurgeTestImporter(calls *[][]string) (*Importer, *bytes.Buffer) {
	var logs bytes.Buffer
	return &Importer{
		logger: slog.New(slog.NewTextHandler(&logs, nil)),
		purgeEdge: func(_ context.Context, paths []string, _ bool) {
			*calls = append(*calls, slices.Clone(paths))
		},
	}, &logs
}

// A takedown must not wait on the read that names its cached copies: the flip
// goes ahead, the URLs that need no row are still purged, and the failure is
// said out loud — once per video, naming everything that could not be named.
func TestWithdrawnVideoPathsStillNamesWhatNeedsNoRowWhenTheReadFails(t *testing.T) {
	var calls [][]string
	im, logs := edgePurgeTestImporter(&calls)
	id := uuid.New()

	w := im.withdrawnVideoPaths(context.Background(),
		failingVideoFacts{err: errors.New("connection reset")}, id, true, false)

	for _, want := range []string{
		mediaroute.VideoThumbnail(id, ""),
		mediaroute.Video(id, "/original"),
		mediaroute.Video(id, "/download/original"),
		mediaroute.Video(id, "/storyboard.jpg"),
	} {
		if !slices.Contains(w.paths, want) {
			t.Errorf("a failed read left %s unnamed; it needs no row", want)
		}
	}
	if w.complete {
		t.Error("complete = true for a set built without its rows")
	}

	r := NewReport(false, PolicySkip, true)
	im.purgeWithdrawn(context.Background(), r, id, w)
	out := logs.String()
	if strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, id.String()) {
		t.Errorf("want exactly one warning for the video, naming it: %q", out)
	}
	for _, want := range []string{"connection reset", "poster", "download"} {
		if !strings.Contains(out, want) {
			t.Errorf("the warning does not mention %q: %q", want, out)
		}
	}
	if len(calls) != 1 || len(r.Deferred) != 1 {
		t.Errorf("hook calls = %d, report lines = %q; want one of each", len(calls), r.Deferred)
	}
}

func TestWithdrawnVideoPathsIsEmptyUnlessAPublicVideoLeaves(t *testing.T) {
	var calls [][]string
	im, _ := edgePurgeTestImporter(&calls)
	boom := failingVideoFacts{err: errors.New("must not be read")}
	for _, c := range []struct{ was, now bool }{{false, false}, {false, true}, {true, true}} {
		if w := im.withdrawnVideoPaths(context.Background(), boom, uuid.New(), c.was, c.now); len(w.paths) != 0 {
			t.Errorf("was=%v now=%v named %v, want nothing", c.was, c.now, w.paths)
		}
	}
	im.purgeEdge = nil
	if w := im.withdrawnVideoPaths(context.Background(), boom, uuid.New(), true, false); len(w.paths) != 0 {
		t.Errorf("no CDN named %v, want nothing", w.paths)
	}
}

// A set that cannot name the stream segments is a takedown that is NOT finished
// at the edge. The operator has to be able to see that in the log, per video,
// and in the report, as one line with a count.
func TestPurgeWithdrawnMakesAShortSetVisible(t *testing.T) {
	var calls [][]string
	im, logs := edgePurgeTestImporter(&calls)
	r := NewReport(false, PolicySkip, true)
	first, second := uuid.New(), uuid.New()

	im.purgeWithdrawn(context.Background(), r, first, withdrawal{paths: []string{"/a"}})
	im.purgeWithdrawn(context.Background(), r, second, withdrawal{paths: []string{"/b"}})
	im.purgeWithdrawn(context.Background(), r, uuid.New(), withdrawal{paths: []string{"/c"}, complete: true})
	im.purgeWithdrawn(context.Background(), r, uuid.New(), withdrawal{complete: true})

	if len(calls) != 3 {
		t.Fatalf("hook called %d times, want once per non-empty set", len(calls))
	}
	out := logs.String()
	if strings.Count(out, "level=WARN") != 2 || !strings.Contains(out, first.String()) || !strings.Contains(out, second.String()) {
		t.Errorf("want one warning per short set, each naming its video: %q", out)
	}
	var lines []string
	for _, d := range r.Deferred {
		if strings.Contains(d, "CDN edge") {
			lines = append(lines, d)
		}
	}
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "2 ") {
		t.Errorf("report lines about the edge = %q, want ONE line counting 2 videos", lines)
	}
	// The line has to leave the operator something to do, not only a count.
	if !strings.Contains(lines[0], "purge") {
		t.Errorf("the report line names no remedy: %q", lines[0])
	}
}

// failingDB answers every query with one error, as a dropped connection does.
type failingDB struct{ err error }

type failingRow struct{ err error }

func (r failingRow) Scan(...any) error { return r.err }

func (d failingDB) Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, d.err
}
func (d failingDB) Query(context.Context, string, ...interface{}) (pgx.Rows, error) {
	return nil, d.err
}
func (d failingDB) QueryRow(context.Context, string, ...interface{}) pgx.Row {
	return failingRow(d)
}

// An image is the opposite of a takedown: when the displaced poster's hash
// cannot be read the replacement must NOT commit, because the delete that
// follows would remove the only record of the ?v= URL to purge. The error
// aborts the transaction, the image is counted failed with no ledger entry,
// and the next run reads the hash again while its row still exists.
func TestReplacedImagePathsFailsTheReplacementWhenTheDisplacedRowCannotBeRead(t *testing.T) {
	var calls [][]string
	im, _ := edgePurgeTestImporter(&calls)
	boom := errors.New("connection reset")

	paths, err := im.replacedImagePaths(context.Background(), sqlcgen.New(failingDB{err: boom}), uuid.New(), "thumbnail")
	if !errors.Is(err, boom) || len(paths) != 0 {
		t.Errorf("paths = %v, err = %v; want the read error returned so the transaction rolls back", paths, err)
	}

	// No row is a first import, not a failure: nothing was ever served.
	paths, err = im.replacedImagePaths(context.Background(), sqlcgen.New(failingDB{err: pgx.ErrNoRows}), uuid.New(), "thumbnail")
	if err != nil || len(paths) != 0 {
		t.Errorf("first import: paths = %v, err = %v; want nothing and no error", paths, err)
	}

	// And with no CDN the read is not even attempted.
	im.purgeEdge = nil
	if _, err := im.replacedImagePaths(context.Background(), sqlcgen.New(failingDB{err: boom}), uuid.New(), "thumbnail"); err != nil {
		t.Errorf("no CDN still read the displaced row: %v", err)
	}
}

type fakeImageRows struct {
	files []sqlcgen.VideoFile
	video sqlcgen.GetVideoByIDRow
}

func (f fakeImageRows) ListVideoFiles(context.Context, uuid.UUID) ([]sqlcgen.VideoFile, error) {
	return f.files, nil
}

func (f fakeImageRows) GetVideoByID(context.Context, uuid.UUID) (sqlcgen.GetVideoByIDRow, error) {
	return f.video, nil
}

// The transaction deletes EVERY poster row, so every row's ?v= URL is erased
// from the only place that records it. Naming just the newest would leave an
// older duplicate's versioned URL cached with nothing left to purge it by.
func TestReplacedImagePathsNamesEveryPosterRowsVersion(t *testing.T) {
	var calls [][]string
	im, _ := edgePurgeTestImporter(&calls)
	id := uuid.New()
	older, newer := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	rows := fakeImageRows{
		video: sqlcgen.GetVideoByIDRow{Privacy: "public", State: "published"},
		files: []sqlcgen.VideoFile{
			{Kind: "thumbnail", Sha256: older},
			{Kind: "original", Sha256: strings.Repeat("ef", 32)},
			{Kind: "thumbnail", Sha256: newer},
		},
	}
	paths, err := im.replacedImagePaths(context.Background(), rows, id, "thumbnail")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		mediaroute.VideoThumbnail(id, ""),
		mediaroute.VideoThumbnail(id, mediaroute.ThumbnailVersion(older)),
		mediaroute.VideoThumbnail(id, mediaroute.ThumbnailVersion(newer)),
	} {
		if !slices.Contains(paths, want) {
			t.Errorf("stale set %v does not name %s", paths, want)
		}
	}
}

// listingBackend is a destination media store whose listing is scripted; every
// other Backend method is left nil because a purge must never call one.
type listingBackend struct {
	storage.Backend
	keys []string
	err  error
}

func (l listingBackend) ListKeys(context.Context, string) ([]string, error) { return l.keys, l.err }

type ladderFacts struct {
	playlist sqlcgen.StreamingPlaylist
}

func (f ladderFacts) ListVideoFiles(context.Context, uuid.UUID) ([]sqlcgen.VideoFile, error) {
	return nil, nil
}
func (f ladderFacts) GetVideoFileByKind(context.Context, sqlcgen.GetVideoFileByKindParams) (sqlcgen.VideoFile, error) {
	return sqlcgen.VideoFile{}, pgx.ErrNoRows
}
func (f ladderFacts) ListVideoDownloadFacts(context.Context, uuid.UUID) (sqlcgen.ListVideoDownloadFactsRow, error) {
	return sqlcgen.ListVideoDownloadFactsRow{HasPlaylist: true}, nil
}
func (f ladderFacts) GetStreamingPlaylist(context.Context, uuid.UUID) (sqlcgen.StreamingPlaylist, error) {
	return f.playlist, nil
}

// "complete" is a claim that the tree was enumerated. A destination store that
// cannot list, or whose listing fails, has enumerated nothing, so the takedown
// is reported short and the operator is told — never a silent success.
func TestWithdrawnVideoPathsOnlyClaimsCompleteWhenTheTreeWasListed(t *testing.T) {
	id := uuid.New()
	facts := ladderFacts{playlist: sqlcgen.StreamingPlaylist{VideoID: id, MasterKey: media.HLSKeyPrefix(id) + "/master.m3u8"}}
	seg := media.HLSKeyPrefix(id) + "/720p/seg_0.ts"

	var calls [][]string
	im, _ := edgePurgeTestImporter(&calls)
	im.destMedia = listingBackend{keys: []string{facts.playlist.MasterKey, seg}}
	w := im.withdrawnVideoPaths(context.Background(), facts, id, true, false)
	if !w.complete || !slices.Contains(w.paths, mediaroute.HLSChild(id, "720p/seg_0.ts", cdnpurge.HLSCacheVersion(facts.playlist))) {
		t.Errorf("listed tree: complete=%v paths=%v, want complete with the segment named", w.complete, w.paths)
	}

	im.destMedia = listingBackend{err: errors.New("bucket unreachable")}
	if w := im.withdrawnVideoPaths(context.Background(), facts, id, true, false); w.complete {
		t.Error("a failed listing reported complete")
	}
	im.destMedia = nil
	if w := im.withdrawnVideoPaths(context.Background(), facts, id, true, false); w.complete {
		t.Error("no destination store reported complete for a video with a ladder")
	}
	im.destMedia = struct{ storage.Backend }{} // a backend that cannot list
	if w := im.withdrawnVideoPaths(context.Background(), facts, id, true, false); w.complete {
		t.Error("a backend that cannot list reported complete")
	}
}

type downloadFacts struct {
	facts sqlcgen.ListVideoDownloadFactsRow
	err   error
}

func (d downloadFacts) ListVideoDownloadFacts(context.Context, uuid.UUID) (sqlcgen.ListVideoDownloadFactsRow, error) {
	return d.facts, d.err
}

// Only closing downloads on a video that STAYS served has copies gone wrong:
// opening, an unchanged flag, a video that was never served and one that leaves
// (the withdrawal's wider set covers it) all name nothing — and none reads rows.
func TestClosedDownloadPathsFences(t *testing.T) {
	var calls [][]string
	im, _ := edgePurgeTestImporter(&calls)
	boom := downloadFacts{err: errors.New("must not be read")}
	for _, c := range []struct{ stays, wasOpen, nowOpen bool }{
		{true, false, false}, {true, false, true}, {true, true, true}, {false, true, false},
	} {
		if w := im.closedDownloadPaths(context.Background(), boom, uuid.New(), c.stays, c.wasOpen, c.nowOpen); len(w.paths) != 0 {
			t.Errorf("%+v named %v, want nothing", c, w.paths)
		}
	}
	im.purgeEdge = nil
	if w := im.closedDownloadPaths(context.Background(), boom, uuid.New(), true, true, false); len(w.paths) != 0 {
		t.Errorf("no CDN named %v, want nothing", w.paths)
	}
}

func TestClosedDownloadPathsNamesOnlyDownloadRoutes(t *testing.T) {
	var calls [][]string
	im, _ := edgePurgeTestImporter(&calls)
	id := uuid.New()
	w := im.closedDownloadPaths(context.Background(), downloadFacts{facts: sqlcgen.ListVideoDownloadFactsRow{
		HasOriginal: true, HasPlaylist: true, RenditionHeights: []int32{720},
	}}, id, true, true, false)
	want := []string{
		mediaroute.Video(id, "/download/original"),
		mediaroute.Video(id, "/download/audio"),
		mediaroute.RenditionDownload(id, 720, true),
		mediaroute.RenditionDownload(id, 720, false),
	}
	if !w.complete || len(w.paths) != len(want) {
		t.Fatalf("complete=%v paths=%v, want %v", w.complete, w.paths, want)
	}
	for _, p := range want {
		if !slices.Contains(w.paths, p) {
			t.Errorf("missing %s", p)
		}
	}
}

// A takedown-style rule: a failed read must not stop the purge, and must say it
// is short rather than read as finished.
func TestClosedDownloadPathsFallsBackAndSaysSoWhenTheReadFails(t *testing.T) {
	var calls [][]string
	im, logs := edgePurgeTestImporter(&calls)
	id := uuid.New()
	w := im.closedDownloadPaths(context.Background(), downloadFacts{err: errors.New("connection reset")}, id, true, true, false)
	if w.complete || !slices.Contains(w.paths, mediaroute.Video(id, "/download/original")) || !slices.Contains(w.paths, mediaroute.Video(id, "/download/audio")) {
		t.Fatalf("complete=%v paths=%v, want the routes any video may have, flagged incomplete", w.complete, w.paths)
	}
	r := NewReport(false, PolicySkip, true)
	im.purgeClosedDownloads(context.Background(), r, id, w)
	if len(calls) != 1 || strings.Count(logs.String(), "level=WARN") != 1 || !strings.Contains(logs.String(), id.String()) {
		t.Errorf("calls=%d logs=%q, want one purge and one warning naming the video", len(calls), logs.String())
	}
	if len(r.Deferred) != 1 || !strings.HasPrefix(r.Deferred[0], "1 ") {
		t.Errorf("report lines = %q, want one counted line for the unfinished purge", r.Deferred)
	}
}

func TestReplacedActorImagePath(t *testing.T) {
	var calls [][]string
	im, _ := edgePurgeTestImporter(&calls)
	user, channel := uuid.New(), uuid.New()

	if p, err := im.replacedActorImagePath(context.Background(), actorImageTarget{userID: user, imageKind: "avatar", action: actorImageReplace}); err != nil || p != mediaroute.UserImage(user, "avatar") {
		t.Errorf("replace a user avatar: %q, %v", p, err)
	}
	// An empty slot answers a private 404, which no shared cache holds.
	for _, a := range []actorImageAction{actorImageWrite, actorImageUpToDate, actorImageOperatorOwned, actorImageCleared} {
		if p, err := im.replacedActorImagePath(context.Background(), actorImageTarget{userID: user, imageKind: "avatar", action: a}); err != nil || p != "" {
			t.Errorf("action %v named %q (%v), want nothing", a, p, err)
		}
	}
	// A channel is addressed by handle; a failed read stops the replacement
	// rather than overwriting the image with its edge copy unnamed.
	boom := errors.New("connection reset")
	im.q = sqlcgen.New(failingDB{err: boom})
	if _, err := im.replacedActorImagePath(context.Background(), actorImageTarget{channelID: channel, imageKind: "banner", action: actorImageReplace}); !errors.Is(err, boom) {
		t.Errorf("channel handle read failure = %v, want it returned", err)
	}
	im.purgeEdge = nil
	if p, err := im.replacedActorImagePath(context.Background(), actorImageTarget{channelID: channel, imageKind: "banner", action: actorImageReplace}); err != nil || p != "" {
		t.Errorf("no CDN read the channel: %q, %v", p, err)
	}
}
