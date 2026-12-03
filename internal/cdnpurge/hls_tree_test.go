package cdnpurge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

type fakeLister struct {
	keys []string
	err  error
}

func (f fakeLister) ListKeys(_ context.Context, prefix string) ([]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []string
	for _, k := range f.keys {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			out = append(out, k)
		}
	}
	return out, nil
}

func nativePlaylist(id uuid.UUID, generation int) sqlcgen.StreamingPlaylist {
	return sqlcgen.StreamingPlaylist{
		VideoID:   id,
		MasterKey: media.HLSPrefixForGeneration(id, generation) + "/master.m3u8",
		UpdatedAt: time.Unix(1_700_000_000, 5),
	}
}

func collect(t *testing.T, lister fakeLister, tree HLSTree) ([]string, bool) {
	t.Helper()
	set := NewPathSet(0)
	complete := AddHLSTreePaths(context.Background(), lister, tree, set.Add)
	return set.Paths(), complete
}

func TestAddHLSTreePathsNamesSegmentsAndOnlySegments(t *testing.T) {
	id := uuid.New()
	sp := nativePlaylist(id, 0)
	tree, ok := HLSTreeFor(id, sp)
	if !ok {
		t.Fatal("no tree for a ladder with a master key")
	}
	prefix := media.HLSKeyPrefix(id) + "/"
	got, complete := collect(t, fakeLister{keys: []string{
		prefix + "master.m3u8", // a playlist: never at the edge
		prefix + "720p/playlist.m3u8",
		prefix + "720p/seg_0.ts",
		prefix + "720p/video.mp4", // a download derivative, named by its /download route
		prefix + "audio.m4a",
		prefix + "cmaf/init-0.mp4",
		prefix + "cmaf/stream.mpd", // a manifest
	}}, tree)
	want := []string{
		mediaroute.HLSChild(id, "720p/seg_0.ts", HLSCacheVersion(sp)),
		mediaroute.HLSChild(id, "cmaf/init-0.mp4", HLSCacheVersion(sp)),
	}
	if !slices.Equal(got, want) || !complete {
		t.Errorf("got %v complete=%v, want %v complete=true", got, complete, want)
	}
}

// Whatever the reason the tree was not enumerated, the answer is "incomplete":
// a purge built here must never read as a finished takedown it did not make.
func TestAddHLSTreePathsNeverClaimsCompleteWithoutEnumerating(t *testing.T) {
	id := uuid.New()
	sp := nativePlaylist(id, 0)
	tree, _ := HLSTreeFor(id, sp)
	prefix := media.HLSKeyPrefix(id) + "/"

	set := NewPathSet(0)
	if AddHLSTreePaths(context.Background(), nil, tree, set.Add) {
		t.Error("a nil lister reported complete")
	}
	if _, complete := collect(t, fakeLister{err: errors.New("listing failed")}, tree); complete {
		t.Error("a failed listing reported complete")
	}
	// Generation 0 is the legacy in-place layout, so a later generation sits
	// under it; its children carry an unrecorded ?v= tag and cannot be named.
	got, complete := collect(t, fakeLister{keys: []string{
		prefix + "master.m3u8",
		prefix + "720p/seg_0.ts",
		prefix + "r1/720p/seg_0.ts",
	}}, tree)
	if complete || len(got) != 1 {
		t.Errorf("a superseded generation in the store: got %v complete=%v, want one path and complete=false", got, complete)
	}
	// And the other shape: the promoted generation is rN, the old tree is a sibling.
	sp2 := nativePlaylist(id, 2)
	tree2, _ := HLSTreeFor(id, sp2)
	_, complete = collect(t, fakeLister{keys: []string{
		media.HLSPrefixForGeneration(id, 2) + "/master.m3u8",
		media.HLSPrefixForGeneration(id, 2) + "/720p/seg_0.ts",
		prefix + "720p/seg_0.ts",
	}}, tree2)
	if complete {
		t.Error("a sibling generation in the store reported complete")
	}
}

func TestAddHLSTreePathsReportsTheCapAsIncomplete(t *testing.T) {
	id := uuid.New()
	tree, _ := HLSTreeFor(id, nativePlaylist(id, 0))
	keys := []string{media.HLSKeyPrefix(id) + "/master.m3u8"}
	for i := 0; i < MaxVideoPurgePaths+10; i++ {
		keys = append(keys, fmt.Sprintf("%s/720p/seg_%d.ts", media.HLSKeyPrefix(id), i))
	}
	got, complete := collect(t, fakeLister{keys: keys}, tree)
	if complete || len(got) != MaxVideoPurgePaths {
		t.Errorf("got %d paths complete=%v, want exactly the cap and complete=false", len(got), complete)
	}
}

func TestAddHLSTreePathsServesAPeerTubeTreeThroughItsPseudoRendition(t *testing.T) {
	id := uuid.New()
	sp := sqlcgen.StreamingPlaylist{VideoID: id, MasterKey: "streaming-playlists/hls/src-uuid/master.m3u8", UpdatedAt: time.Unix(1_700_000_000, 0)}
	tree, ok := HLSTreeFor(id, sp)
	if !ok || !tree.PeerTube || tree.ListPrefix != "streaming-playlists/hls/src-uuid" {
		t.Fatalf("tree = %+v ok=%v", tree, ok)
	}
	got, complete := collect(t, fakeLister{keys: []string{
		"streaming-playlists/hls/src-uuid/master.m3u8",
		"streaming-playlists/hls/src-uuid/seg-0-720.ts",
		"streaming-playlists/hls/src-uuid/nested/seg.ts",
	}}, tree)
	want := []string{mediaroute.HLSChild(id, "peertube/seg-0-720.ts", HLSCacheVersion(sp))}
	if !slices.Equal(got, want) || !complete {
		t.Errorf("got %v complete=%v, want %v complete=true", got, complete, want)
	}
}

func TestHLSTreeForIgnoresAMasterKeyWithNoDirectory(t *testing.T) {
	for _, key := range []string{"", "master.m3u8"} {
		if _, ok := HLSTreeFor(uuid.New(), sqlcgen.StreamingPlaylist{MasterKey: key}); ok {
			t.Errorf("master key %q produced a tree", key)
		}
	}
}

type fakeTreeFacts struct {
	fakeVideoFacts
	playlist sqlcgen.StreamingPlaylist
	plErr    error
}

func (f fakeTreeFacts) GetStreamingPlaylist(context.Context, uuid.UUID) (sqlcgen.StreamingPlaylist, error) {
	return f.playlist, f.plErr
}

func TestVideoPathsWithTree(t *testing.T) {
	id := uuid.New()
	sp := nativePlaylist(id, 0)
	seg := mediaroute.HLSChild(id, "720p/seg_0.ts", HLSCacheVersion(sp))
	lister := fakeLister{keys: []string{media.HLSKeyPrefix(id) + "/master.m3u8", media.HLSKeyPrefix(id) + "/720p/seg_0.ts"}}
	facts := func(plErr error) fakeTreeFacts {
		return fakeTreeFacts{
			fakeVideoFacts: fakeVideoFacts{facts: sqlcgen.ListVideoDownloadFactsRow{HasPlaylist: true, RenditionHeights: []int32{720}}},
			playlist:       sp, plErr: plErr,
		}
	}

	paths, complete, err := VideoPathsWithTree(context.Background(), facts(nil), lister, id)
	if err != nil || !complete || !slices.Contains(paths, seg) || !slices.Contains(paths, mediaroute.Video(id, "/download/audio")) {
		t.Errorf("listed ladder: paths=%v complete=%v err=%v; want the segment, the recorded downloads and complete=true", paths, complete, err)
	}
	for name, c := range map[string]struct {
		lister fakeLister
		plErr  error
	}{
		"listing fails": {lister: fakeLister{err: errors.New("boom")}},
		"playlist read": {lister: lister, plErr: errors.New("boom")},
	} {
		paths, complete, err := VideoPathsWithTree(context.Background(), facts(c.plErr), c.lister, id)
		if err != nil || complete || !slices.Contains(paths, mediaroute.Video(id, "/download/audio")) {
			t.Errorf("%s: paths=%v complete=%v err=%v; want the recorded set and complete=false", name, paths, complete, err)
		}
	}
	if _, complete, _ := VideoPathsWithTree(context.Background(), facts(nil), nil, id); complete {
		t.Error("no lister: complete = true for a video with a ladder")
	}
	if _, complete, _ := VideoPathsWithTree(context.Background(), facts(pgx.ErrNoRows), nil, id); !complete {
		t.Error("a ladder that vanished between the reads left nothing to name, so the set is complete")
	}
	// No ladder at all: nothing to list, and no lister is needed.
	noLadder := fakeTreeFacts{fakeVideoFacts: fakeVideoFacts{}}
	if _, complete, err := VideoPathsWithTree(context.Background(), noLadder, nil, id); err != nil || !complete {
		t.Errorf("no ladder: complete=%v err=%v, want complete=true", complete, err)
	}
}

// ListKeys answers a prefix that holds nothing — or a store that is not the one
// the API serves from — with no keys and no error. That is not an enumerated
// tree: the master the row names was never seen, so the set is incomplete.
func TestAddHLSTreePathsEmptyListingIsNotComplete(t *testing.T) {
	id := uuid.New()
	tree, _ := HLSTreeFor(id, nativePlaylist(id, 0))
	got, complete := collect(t, fakeLister{}, tree)
	if complete || len(got) != 0 {
		t.Errorf("empty listing: got %v complete=%v, want nothing and complete=false", got, complete)
	}
	// Segments present but the master missing is the same wrong-store signal.
	prefix := media.HLSKeyPrefix(id) + "/"
	if _, complete := collect(t, fakeLister{keys: []string{prefix + "720p/seg_0.ts"}}, tree); complete {
		t.Error("a listing without the master reported complete")
	}
}

func TestVideoPathsWithTreeIsCompleteWhenTheMasterKeyHasNoDirectory(t *testing.T) {
	id := uuid.New()
	f := fakeTreeFacts{
		fakeVideoFacts: fakeVideoFacts{facts: sqlcgen.ListVideoDownloadFactsRow{HasPlaylist: true}},
		playlist:       sqlcgen.StreamingPlaylist{VideoID: id, MasterKey: "master.m3u8"},
	}
	if _, complete, err := VideoPathsWithTree(context.Background(), f, nil, id); err != nil || !complete {
		t.Errorf("complete=%v err=%v; a master with no directory names no tree, so nothing is left unnamed", complete, err)
	}
}

func TestVideoPathsWithTreeCapOnRecordedPathsIsIncomplete(t *testing.T) {
	id := uuid.New()
	heights := make([]int32, MaxVideoPurgePaths) // two URLs per rung blows the cap
	for i := range heights {
		heights[i] = int32(i + 1)
	}
	f := fakeTreeFacts{
		fakeVideoFacts: fakeVideoFacts{facts: sqlcgen.ListVideoDownloadFactsRow{HasPlaylist: true, RenditionHeights: heights}},
		playlist:       nativePlaylist(id, 0),
	}
	paths, complete, err := VideoPathsWithTree(context.Background(), f, fakeLister{}, id)
	if err != nil || complete || len(paths) != MaxVideoPurgePaths {
		t.Errorf("paths=%d complete=%v err=%v, want exactly the cap and complete=false", len(paths), complete, err)
	}
}
