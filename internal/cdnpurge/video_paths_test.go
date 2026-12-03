package cdnpurge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type fakeVideoFacts struct {
	files   map[string]sqlcgen.VideoFile
	all     []sqlcgen.VideoFile // every row, for ListVideoFiles; defaults to files
	facts   sqlcgen.ListVideoDownloadFactsRow
	fileErr error
}

func (f fakeVideoFacts) GetVideoFileByKind(_ context.Context, arg sqlcgen.GetVideoFileByKindParams) (sqlcgen.VideoFile, error) {
	if f.fileErr != nil {
		return sqlcgen.VideoFile{}, f.fileErr
	}
	row, ok := f.files[arg.Kind]
	if !ok {
		return sqlcgen.VideoFile{}, pgx.ErrNoRows
	}
	return row, nil
}

func (f fakeVideoFacts) ListVideoFiles(context.Context, uuid.UUID) ([]sqlcgen.VideoFile, error) {
	if f.fileErr != nil {
		return nil, f.fileErr
	}
	if f.all != nil {
		return f.all, nil
	}
	var rows []sqlcgen.VideoFile
	for kind, row := range f.files {
		row.Kind = kind
		rows = append(rows, row)
	}
	return rows, nil
}

func (f fakeVideoFacts) ListVideoDownloadFacts(context.Context, uuid.UUID) (sqlcgen.ListVideoDownloadFactsRow, error) {
	return f.facts, nil
}

func TestVideoPathsNamesEveryRowDerivedURL(t *testing.T) {
	id := uuid.New()
	sum := strings.Repeat("ab", 32)
	got, complete, err := VideoPaths(context.Background(), fakeVideoFacts{
		files: map[string]sqlcgen.VideoFile{
			"original":       {StorageKey: "web-videos/x.mp4"},
			"thumbnail":      {StorageKey: "thumbnails/x.jpg", Sha256: sum},
			"storyboard":     {StorageKey: "storyboards/x.jpg"},
			"storyboard_vtt": {StorageKey: "storyboards/x.vtt"}, // origin-only: never at the edge
			"webm":           {StorageKey: ""},                  // a row with no object serves nothing
		},
		facts: sqlcgen.ListVideoDownloadFactsRow{HasOriginal: true},
	}, id)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		mediaroute.Video(id, "/original"),
		mediaroute.Video(id, "/download/original"),
		mediaroute.VideoThumbnail(id, ""),
		mediaroute.VideoThumbnail(id, mediaroute.ThumbnailVersion(sum)),
		mediaroute.Video(id, "/storyboard.jpg"),
	}
	if !slices.Equal(got, want) {
		t.Errorf("paths = %v\nwant    %v", got, want)
	}
	if !complete {
		t.Error("complete = false for a video with no ladder; every URL it has is named")
	}
}

// The ladder's children are named from a storage listing this function does not
// make, so a video that has one must be reported as a short set.
func TestVideoPathsIsIncompleteWhenThereIsALadder(t *testing.T) {
	id := uuid.New()
	got, complete, err := VideoPaths(context.Background(), fakeVideoFacts{
		facts: sqlcgen.ListVideoDownloadFactsRow{HasPlaylist: true, RenditionHeights: []int32{720}},
	}, id)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		mediaroute.Video(id, "/download/audio"),
		mediaroute.RenditionDownload(id, 720, true),
		mediaroute.RenditionDownload(id, 720, false),
	}
	if !slices.Equal(got, want) || complete {
		t.Errorf("paths = %v complete = %v\nwant    %v complete = false", got, complete, want)
	}
}

func TestVideoPathsSurfacesAReadFailure(t *testing.T) {
	boom := errors.New("connection reset")
	if _, _, err := VideoPaths(context.Background(), fakeVideoFacts{fileErr: boom}, uuid.New()); !errors.Is(err, boom) {
		t.Errorf("err = %v, want the read failure — a set built from a failed read is not a set", err)
	}
}

// Concurrent poster replacements leave more than one thumbnail row, and the
// edge may hold ANY of their ?v= URLs. Naming only the newest row's would let an
// older row's versioned URL survive a takedown.
func TestVideoPathsNamesEveryThumbnailRowsVersion(t *testing.T) {
	id := uuid.New()
	older, newer := strings.Repeat("ab", 32), strings.Repeat("cd", 32)
	got, _, err := VideoPaths(context.Background(), fakeVideoFacts{
		files: map[string]sqlcgen.VideoFile{"thumbnail": {StorageKey: "thumbnails/new.jpg", Sha256: newer}},
		all: []sqlcgen.VideoFile{
			{Kind: "thumbnail", StorageKey: "thumbnails/old.jpg", Sha256: older},
			{Kind: "thumbnail", StorageKey: "thumbnails/new.jpg", Sha256: newer},
		},
	}, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{older, newer} {
		if want := mediaroute.VideoThumbnail(id, mediaroute.ThumbnailVersion(v)); !slices.Contains(got, want) {
			t.Errorf("paths %v do not name %s", got, want)
		}
	}
	if !slices.Contains(got, mediaroute.VideoThumbnail(id, "")) {
		t.Errorf("paths %v lost the bare poster URL", got)
	}
}
