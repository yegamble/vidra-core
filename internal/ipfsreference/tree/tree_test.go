package tree

import (
	"errors"
	"math/rand/v2"
	"path"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/vidra/vidra-core/internal/ipfsreference"
	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/peertubeimport"
)

const (
	videoID      = "0b6c3f6e-7a52-4c1e-9d3a-2f0c8e1b4a77"
	otherVideoID = "5d1e2a90-3c4b-4f6a-8e7d-9a0b1c2d3e4f"
	nativePrefix = "streaming-playlists/" + videoID + "/r2/"
	nativeMaster = nativePrefix + "master.m3u8"
	// An imported PeerTube tree keeps PeerTube's own directory id and its own
	// master file name.
	importPrefix = "streaming-playlists/hls/9f8e7d6c-5b4a-4321-8fed-cba987654321/"
	importMaster = importPrefix + "u-master.m3u8"
)

var (
	tsGen     = Generation{VideoID: videoID, MasterKey: nativeMaster, Format: media.HLSFormatTS}
	cmafGen   = Generation{VideoID: videoID, MasterKey: nativeMaster, Format: media.HLSFormatCMAF}
	importGen = Generation{VideoID: videoID, MasterKey: importMaster, Format: media.HLSFormatTS}
)

// stored lists rel paths under prefix, each with a size that differs per
// object so a mix-up between objects shows.
func stored(prefix string, rels ...string) []Stored {
	out := make([]Stored, 0, len(rels))
	for i, rel := range rels {
		out = append(out, Stored{Key: prefix + rel, Size: int64(1000 + i)})
	}
	return out
}

func build(t *testing.T, gen Generation, listing []Stored) []Object {
	t.Helper()
	tr, err := Build(gen, listing)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Generation != gen {
		t.Fatalf("generation %+v, want the one given %+v", tr.Generation, gen)
	}
	return tr.Objects
}

func rels(objs []Object) []string {
	out := make([]string, 0, len(objs))
	for _, o := range objs {
		out = append(out, o.RelPath)
	}
	return out
}

// The MPEG-TS packager's generation. Everything that does not play — the
// progressive and video-only MP4 downloads, the audio-only download and the VP9
// alternate — sits in the same directory and must never be listed: whatever is
// listed becomes anonymously fetchable by content id.
func TestBuildListsOnlyPlaybackFilesOfATSTree(t *testing.T) {
	listing := stored(nativePrefix,
		"master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts", "720p/seg_00001.ts",
		"720p/iframe.m3u8", "720p/iframe.ts", "360p/playlist.m3u8", "360p/seg_00000.ts",
		"720p/video.mp4", "720p/video-only.mp4", "360p/video.mp4", "audio.m4a", "vp9.webm",
		"thumbnail.jpg", "r1/master.m3u8")
	objs := build(t, tsGen, listing)
	want := []string{
		"360p/playlist.m3u8", "360p/seg_00000.ts",
		"720p/iframe.m3u8", "720p/iframe.ts", "720p/playlist.m3u8", "720p/seg_00000.ts", "720p/seg_00001.ts",
		"master.m3u8",
	}
	if got := rels(objs); !slices.Equal(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
}

// The CMAF packager's generation: one "cmaf" directory shared by HLS and DASH.
// The muxer's scratch master and the progressive MP4 are not playback files,
// and the DASH manifest is left out: no HLS playlist references it.
func TestBuildListsOnlyPlaybackFilesOfACMAFTree(t *testing.T) {
	listing := stored(nativePrefix,
		"master.m3u8", "cmaf/stream.mpd", "cmaf/media_0.m3u8", "cmaf/media_1.m3u8",
		"cmaf/init-0.mp4", "cmaf/init-1.mp4", "cmaf/chunk-0-00001.m4s", "cmaf/chunk-1-00001.m4s",
		"cmaf/iframe-0.m3u8", "cmaf/iframe-0.mp4",
		"cmaf/video.mp4", "cmaf/ffmpeg-master.m3u8", "audio.m4a")
	objs := build(t, cmafGen, listing)
	want := []string{
		"cmaf/chunk-0-00001.m4s", "cmaf/chunk-1-00001.m4s", "cmaf/iframe-0.m3u8", "cmaf/iframe-0.mp4",
		"cmaf/init-0.mp4", "cmaf/init-1.mp4", "cmaf/media_0.m3u8", "cmaf/media_1.m3u8",
		"master.m3u8",
	}
	if got := rels(objs); !slices.Equal(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
}

// An imported PeerTube tree is flat, names its master itself, and is admitted
// through the looser pattern its pass-through route serves; nested files and
// non-HLS payloads are still not listed.
func TestBuildListsOnlyPlaybackFilesOfAnImportedTree(t *testing.T) {
	listing := stored(importPrefix,
		"u-master.m3u8", "u-720.m3u8", "u-720-fragmented.mp4", "u-360.m3u8", "u-360-fragmented.mp4",
		"nested/u-720.m3u8", "vp9.webm", "u-720.json")
	objs := build(t, importGen, listing)
	want := []string{"u-360-fragmented.mp4", "u-360.m3u8", "u-720-fragmented.mp4", "u-720.m3u8", "u-master.m3u8"}
	if got := rels(objs); !slices.Equal(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
}

// An in-place generation can hold both packagings: a re-transcode in the other
// format writes beside the old one. Only the recorded format's children are
// served (the HLS route 404s the rest, blobverify refuses them), so only they
// are listed.
func TestBuildListsOnlyTheRecordedFormatOfAMixedTree(t *testing.T) {
	listing := stored(nativePrefix,
		"master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts", "720p/iframe.m3u8", "720p/iframe.ts",
		"cmaf/stream.mpd", "cmaf/media_0.m3u8", "cmaf/init-0.mp4", "cmaf/chunk-0-00001.m4s")
	if got, want := rels(build(t, tsGen, listing)), []string{
		"720p/iframe.m3u8", "720p/iframe.ts", "720p/playlist.m3u8", "720p/seg_00000.ts", "master.m3u8",
	}; !slices.Equal(got, want) {
		t.Fatalf("hls-ts listed %v, want %v", got, want)
	}
	if got, want := rels(build(t, cmafGen, listing)), []string{
		"cmaf/chunk-0-00001.m4s", "cmaf/init-0.mp4", "cmaf/media_0.m3u8", "master.m3u8",
	}; !slices.Equal(got, want) {
		t.Fatalf("cmaf listed %v, want %v", got, want)
	}
}

// A native tree builds from the storage listing alone: no content hash is
// needed (core records none for HLS objects).
func TestBuildNeedsNoContentHash(t *testing.T) {
	listing := stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts", "720p/video.mp4")
	if objs := build(t, tsGen, listing); len(objs) != 3 {
		t.Fatalf("listed %v", rels(objs))
	}
}

// The wrapped directory's root CID depends on the order the files are added,
// so the same generation must always produce the same list, whatever order the
// storage listing came back in.
func TestBuildIsDeterministic(t *testing.T) {
	listing := stored(nativePrefix,
		"master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts", "720p/seg_00001.ts", "720p/seg_00010.ts",
		"1080p/playlist.m3u8", "1080p/seg_00000.ts", "cmaf/stream.mpd", "audio.m4a")
	first, err := Build(tsGen, listing)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20 {
		shuffled := slices.Clone(listing)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		again, err := Build(tsGen, shuffled)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(first, again) {
			t.Fatalf("order changed:\n%v\n%v", rels(first.Objects), rels(again.Objects))
		}
	}
}

// Every field the ledger row and the add call need is filled from the shared
// derivations, and object ids are unique within the tree.
func TestBuildFillsReferenceFields(t *testing.T) {
	listing := stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts")
	listing[2].Size = TinyMaxBytes + 1
	tr, err := Build(tsGen, listing)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var total int64
	for _, o := range tr.Objects {
		total += o.Size
		if o.ObjectKey != nativePrefix+o.RelPath {
			t.Errorf("%s: object key %q", o.RelPath, o.ObjectKey)
		}
		oid, err := ipfsreference.OID(videoID, nativeMaster, o.RelPath, o.Size)
		if err != nil || o.OID != oid {
			t.Errorf("%s: oid %q, want %q (%v)", o.RelPath, o.OID, oid, err)
		}
		if url, _ := ipfsreference.OriginURL(videoID, o.OID); o.OriginURL != url || ipfsreference.CheckOriginURL(o.OriginURL) != nil {
			t.Errorf("%s: origin url %q, want %q", o.RelPath, o.OriginURL, url)
		}
		if o.Tiny != (o.Size <= TinyMaxBytes || path.Ext(o.RelPath) == ".m3u8") {
			t.Errorf("%s: tiny=%v for %d bytes", o.RelPath, o.Tiny, o.Size)
		}
		if seen[o.OID] {
			t.Errorf("duplicate oid %s", o.OID)
		}
		seen[o.OID] = true
	}
	if tr.Bytes != total {
		t.Errorf("bytes %d, want %d", tr.Bytes, total)
	}
	if tr.Objects[1].RelPath != "720p/seg_00000.ts" || tr.Objects[1].Tiny {
		t.Fatalf("expected the oversized segment second and not tiny: %+v", tr.Objects)
	}
}

// A key whose path could climb out of the wrapped directory, or that is not
// under the generation at all, refuses the whole tree: such a listing means
// the storage or the caller is not what this builder assumes.
func TestBuildRefusesKeysThatCouldEscapeTheTree(t *testing.T) {
	for _, key := range []string{
		nativePrefix + "../master.m3u8",
		nativePrefix + "720p/../master.m3u8",
		nativePrefix + "./master.m3u8",
		nativePrefix + "/master.m3u8",
		nativePrefix + "720p//seg_00000.ts",
		nativePrefix + "720p/",
		nativePrefix,
		"streaming-playlists/" + videoID + "/r1/master.m3u8",
	} {
		listing := append(stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts"),
			Stored{Key: key, Size: 5})
		if _, err := Build(tsGen, listing); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("key %q: err = %v, want ErrUnsafePath", key, err)
		}
	}
}

// Two entries for one key would be two files at one path in the wrapped
// directory: which one Kubo keeps is not something to leave to chance.
func TestBuildRefusesCollidingPaths(t *testing.T) {
	listing := stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts", "720p/seg_00000.ts")
	if _, err := Build(tsGen, listing); !errors.Is(err, ErrCollision) {
		t.Fatalf("err = %v, want ErrCollision", err)
	}
}

// The master must belong to this video's tree; a native master under another
// video's directory would publish that video's bytes under this one's id. An
// imported master must sit in its own directory under hls/, never directly in
// the shared one, where every imported tree would be its "generation".
func TestBuildRefusesAGenerationThatIsNotThisVideos(t *testing.T) {
	for _, gen := range []Generation{
		{otherVideoID, nativeMaster, media.HLSFormatTS},
		{"not-a-uuid", nativeMaster, media.HLSFormatTS},
		{videoID, "", media.HLSFormatTS},
		{videoID, "master.m3u8", media.HLSFormatTS},
		{videoID, "streaming-playlists/" + videoID + "/../" + otherVideoID + "/master.m3u8", media.HLSFormatTS},
		{videoID, nativeMaster, ""},
		{videoID, nativeMaster, "dash"},
		{videoID, "streaming-playlists/hls/u-master.m3u8", media.HLSFormatTS},
		{videoID, "streaming-playlists/hls/a/b/u-master.m3u8", media.HLSFormatTS},
	} {
		listing := stored(path.Dir(gen.MasterKey)+"/", "master.m3u8", "u-master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts", "u-720.m3u8", "u-720.mp4")
		if _, err := Build(gen, listing); !errors.Is(err, ErrInvalidGeneration) {
			t.Errorf("Build(%+v): err = %v, want ErrInvalidGeneration", gen, err)
		}
	}
}

// An empty or partial generation would enrol a tree that cannot play, under a
// root that would then be pinned and offered.
func TestBuildRefusesEmptyOrIncompleteGenerations(t *testing.T) {
	zeroSegment := stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts")
	zeroSegment[2].Size = 0
	for name, listing := range map[string][]Stored{
		"empty":            nil,
		"only downloads":   stored(nativePrefix, "720p/video.mp4", "audio.m4a"),
		"no master":        stored(nativePrefix, "720p/playlist.m3u8", "720p/seg_00000.ts"),
		"master only":      stored(nativePrefix, "master.m3u8"),
		"no media payload": stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8"),
		"no media list":    stored(nativePrefix, "master.m3u8", "720p/seg_00000.ts"),
		"other format":     stored(nativePrefix, "master.m3u8", "cmaf/media_0.m3u8", "cmaf/chunk-0-00001.m4s"),
		"empty segment":    zeroSegment,
	} {
		if _, err := Build(tsGen, listing); !errors.Is(err, ErrIncomplete) {
			t.Errorf("%s: err = %v, want ErrIncomplete", name, err)
		}
	}
}

// One tree is bounded in files and in bytes, each with its own error.
func TestBuildRefusesATreeAboveItsCaps(t *testing.T) {
	many := stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8")
	for i := range MaxObjects {
		many = append(many, Stored{Key: nativePrefix + "720p/seg_" + strconv.Itoa(i) + ".ts", Size: 1})
	}
	if _, err := Build(tsGen, many); !errors.Is(err, ErrTooManyObjects) {
		t.Errorf("%d objects: err = %v, want ErrTooManyObjects", len(many), err)
	}
	if _, err := Build(tsGen, many[:MaxObjects]); err != nil {
		t.Errorf("exactly %d objects: %v", MaxObjects, err)
	}
	large := stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts", "720p/seg_00001.ts")
	large[2].Size, large[3].Size = MaxBytes/2, MaxBytes/2
	if _, err := Build(tsGen, large); !errors.Is(err, ErrTooLarge) {
		t.Errorf("over %d bytes: err = %v, want ErrTooLarge", int64(MaxBytes), err)
	}
}

// The caps are the PeerTube importer's bounds on one HLS tree, not a second
// opinion about how large a tree may be.
func TestCapsEqualTheImportersTreeBounds(t *testing.T) {
	if MaxObjects != peertubeimport.MaxHLSTreeObjects || MaxBytes != peertubeimport.MaxHLSTreeBytes {
		t.Fatalf("caps %d objects / %d bytes; importer %d / %d", MaxObjects, int64(MaxBytes),
			peertubeimport.MaxHLSTreeObjects, int64(peertubeimport.MaxHLSTreeBytes))
	}
}

// Every playlist is added by copy, however large: with no recorded hash only
// the size would tie a by-reference playlist to the bytes the reference check
// read, and a long video's media playlist exceeds TinyMaxBytes.
func TestBuildCopiesEveryPlaylistWhateverItsSize(t *testing.T) {
	listing := stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts")
	listing[1].Size = TinyMaxBytes * 4
	listing[2].Size = TinyMaxBytes + 1
	for _, o := range build(t, tsGen, listing) {
		if want := o.RelPath != "720p/seg_00000.ts"; o.Tiny != want {
			t.Errorf("%s (%d bytes): tiny=%v, want %v", o.RelPath, o.Size, o.Tiny, want)
		}
	}
}

func TestPrefixIsTheMasterDirectoryAndRefusesWhatBuildRefuses(t *testing.T) {
	if p, err := Prefix(tsGen); err != nil || p != nativePrefix {
		t.Fatalf("Prefix(native) = %q, %v; want %q", p, err, nativePrefix)
	}
	if p, err := Prefix(Generation{VideoID: videoID, MasterKey: "streaming-playlists/hls/u-master.m3u8",
		Format: media.HLSFormatTS}); !errors.Is(err, ErrInvalidGeneration) {
		t.Fatalf("Prefix(master directly under hls/) = %q, %v; want ErrInvalidGeneration", p, err)
	}
}
