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

	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type failingVideoFacts struct{ err error }

func (f failingVideoFacts) GetVideoFileByKind(context.Context, sqlcgen.GetVideoFileByKindParams) (sqlcgen.VideoFile, error) {
	return sqlcgen.VideoFile{}, f.err
}

func (f failingVideoFacts) ListVideoDownloadFacts(context.Context, uuid.UUID) (sqlcgen.ListVideoDownloadFactsRow, error) {
	return sqlcgen.ListVideoDownloadFactsRow{}, f.err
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
// goes ahead, the failure is said out loud, and the URLs that need no row are
// still purged.
func TestWithdrawnVideoPathsStillNamesWhatNeedsNoRowWhenTheReadFails(t *testing.T) {
	var calls [][]string
	im, logs := edgePurgeTestImporter(&calls)
	id := uuid.New()

	paths, complete := im.withdrawnVideoPaths(context.Background(),
		failingVideoFacts{err: errors.New("connection reset")}, id, true, false)

	for _, want := range []string{
		mediaroute.VideoThumbnail(id, ""),
		mediaroute.Video(id, "/original"),
		mediaroute.Video(id, "/download/original"),
		mediaroute.Video(id, "/storyboard.jpg"),
	} {
		if !slices.Contains(paths, want) {
			t.Errorf("a failed read left %s unnamed; it needs no row", want)
		}
	}
	if complete {
		t.Error("complete = true for a set built without its rows")
	}
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, id.String()) {
		t.Errorf("the failed read was not warned about with the video id: %q", out)
	}
}

func TestWithdrawnVideoPathsIsEmptyUnlessAPublicVideoLeaves(t *testing.T) {
	var calls [][]string
	im, _ := edgePurgeTestImporter(&calls)
	boom := failingVideoFacts{err: errors.New("must not be read")}
	for _, c := range []struct{ was, now bool }{{false, false}, {false, true}, {true, true}} {
		if paths, _ := im.withdrawnVideoPaths(context.Background(), boom, uuid.New(), c.was, c.now); len(paths) != 0 {
			t.Errorf("was=%v now=%v named %v, want nothing", c.was, c.now, paths)
		}
	}
	im.purgeEdge = nil
	if paths, _ := im.withdrawnVideoPaths(context.Background(), boom, uuid.New(), true, false); len(paths) != 0 {
		t.Errorf("no CDN named %v, want nothing", paths)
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

	im.purgeWithdrawn(context.Background(), r, first, []string{"/a"}, false)
	im.purgeWithdrawn(context.Background(), r, second, []string{"/b"}, false)
	im.purgeWithdrawn(context.Background(), r, uuid.New(), []string{"/c"}, true)
	im.purgeWithdrawn(context.Background(), r, uuid.New(), nil, true)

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
}
