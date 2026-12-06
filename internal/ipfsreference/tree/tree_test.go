package tree

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/vidra/vidra-core/internal/ipfsreference"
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

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// stored lists rel paths under prefix, each with a recorded hash and a size
// that differs per object so a mix-up between objects shows.
func stored(prefix string, rels ...string) []Stored {
	out := make([]Stored, 0, len(rels))
	for i, rel := range rels {
		out = append(out, Stored{Key: prefix + rel, Size: int64(1000 + i), SHA256: digest(rel)})
	}
	return out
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
	objs, err := Build(videoID, nativeMaster, listing)
	if err != nil {
		t.Fatal(err)
	}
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
// The muxer's scratch master and the progressive MP4 are not playback files.
func TestBuildListsOnlyPlaybackFilesOfACMAFTree(t *testing.T) {
	listing := stored(nativePrefix,
		"master.m3u8", "cmaf/stream.mpd", "cmaf/media_0.m3u8", "cmaf/media_1.m3u8",
		"cmaf/init-0.mp4", "cmaf/init-1.mp4", "cmaf/chunk-0-00001.m4s", "cmaf/chunk-1-00001.m4s",
		"cmaf/iframe-0.m3u8", "cmaf/iframe-0.mp4",
		"cmaf/video.mp4", "cmaf/ffmpeg-master.m3u8", "audio.m4a")
	objs, err := Build(videoID, nativeMaster, listing)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"cmaf/chunk-0-00001.m4s", "cmaf/chunk-1-00001.m4s", "cmaf/iframe-0.m3u8", "cmaf/iframe-0.mp4",
		"cmaf/init-0.mp4", "cmaf/init-1.mp4", "cmaf/media_0.m3u8", "cmaf/media_1.m3u8", "cmaf/stream.mpd",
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
	objs, err := Build(videoID, importMaster, listing)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"u-360-fragmented.mp4", "u-360.m3u8", "u-720-fragmented.mp4", "u-720.m3u8", "u-master.m3u8"}
	if got := rels(objs); !slices.Equal(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
}

// A file that is not listed needs no recorded hash: only listed files are ever
// referenced, so a download without a digest must not block the tree.
func TestBuildIgnoresHashlessExcludedFiles(t *testing.T) {
	listing := stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts")
	listing = append(listing, Stored{Key: nativePrefix + "720p/video.mp4", Size: 9})
	if _, err := Build(videoID, nativeMaster, listing); err != nil {
		t.Fatal(err)
	}
}

// The wrapped directory's root CID depends on the order the files are added,
// so the same generation must always produce the same list, whatever order the
// storage listing came back in.
func TestBuildIsDeterministic(t *testing.T) {
	listing := stored(nativePrefix,
		"master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts", "720p/seg_00001.ts", "720p/seg_00010.ts",
		"1080p/playlist.m3u8", "1080p/seg_00000.ts", "cmaf/stream.mpd", "audio.m4a")
	first, err := Build(videoID, nativeMaster, listing)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20 {
		shuffled := slices.Clone(listing)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		again, err := Build(videoID, nativeMaster, shuffled)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(first, again) {
			t.Fatalf("order changed:\n%v\n%v", rels(first), rels(again))
		}
	}
}

// Every field the ledger row and the add call need is filled from the frozen
// derivations, and object ids are unique within the tree.
func TestBuildFillsReferenceFields(t *testing.T) {
	listing := stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts")
	listing[2].Size = TinyMaxBytes + 1
	objs, err := Build(videoID, nativeMaster, listing)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, o := range objs {
		if o.ObjectKey != nativePrefix+o.RelPath {
			t.Errorf("%s: object key %q", o.RelPath, o.ObjectKey)
		}
		if o.SHA256 != digest(o.RelPath) {
			t.Errorf("%s: sha256 %q is not the recorded one", o.RelPath, o.SHA256)
		}
		oid, err := ipfsreference.OID(videoID, nativeMaster, o.RelPath, o.Size, o.SHA256)
		if err != nil || o.OID != oid {
			t.Errorf("%s: oid %q, want %q (%v)", o.RelPath, o.OID, oid, err)
		}
		if url, _ := ipfsreference.OriginURL(videoID, o.OID); o.OriginURL != url || ipfsreference.CheckOriginURL(o.OriginURL) != nil {
			t.Errorf("%s: origin url %q, want %q", o.RelPath, o.OriginURL, url)
		}
		if o.Tiny != (o.Size <= TinyMaxBytes) {
			t.Errorf("%s: tiny=%v for %d bytes", o.RelPath, o.Tiny, o.Size)
		}
		if seen[o.OID] {
			t.Errorf("duplicate oid %s", o.OID)
		}
		seen[o.OID] = true
	}
	if objs[0].RelPath != "720p/playlist.m3u8" || objs[1].Tiny {
		t.Fatalf("expected the oversized segment second and not tiny: %+v", objs)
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
			Stored{Key: key, Size: 5, SHA256: digest(key)})
		if _, err := Build(videoID, nativeMaster, listing); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("key %q: err = %v, want ErrUnsafePath", key, err)
		}
	}
}

// Two entries for one key would be two files at one path in the wrapped
// directory: which one Kubo keeps is not something to leave to chance.
func TestBuildRefusesCollidingPaths(t *testing.T) {
	listing := stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts", "720p/seg_00000.ts")
	if _, err := Build(videoID, nativeMaster, listing); !errors.Is(err, ErrCollision) {
		t.Fatalf("err = %v, want ErrCollision", err)
	}
}

// The master must belong to this video's tree; a native master under another
// video's directory would publish that video's bytes under this one's id.
func TestBuildRefusesAGenerationThatIsNotThisVideos(t *testing.T) {
	cases := []struct{ video, master string }{
		{otherVideoID, nativeMaster},
		{"not-a-uuid", nativeMaster},
		{videoID, ""},
		{videoID, "master.m3u8"},
		{videoID, "streaming-playlists/" + videoID + "/../" + otherVideoID + "/master.m3u8"},
	}
	for _, c := range cases {
		if _, err := Build(c.video, c.master, stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts")); !errors.Is(err, ErrInvalidGeneration) {
			t.Errorf("Build(%q, %q): err = %v, want ErrInvalidGeneration", c.video, c.master, err)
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
		"empty segment":    zeroSegment,
	} {
		if _, err := Build(videoID, nativeMaster, listing); !errors.Is(err, ErrIncomplete) {
			t.Errorf("%s: err = %v, want ErrIncomplete", name, err)
		}
	}
}

// The object id commits to the object's sha256, and a multipart part's Abspath
// header is sent before its body, so the hash cannot be taken while the object
// streams to the node. A listed file without a recorded digest refuses the tree
// rather than being read a second time here.
func TestBuildRefusesAListedFileWithoutARecordedHash(t *testing.T) {
	for _, sum := range []string{"", "missing", digest("x")[:63], "ABCDEF" + digest("x")[6:]} {
		listing := stored(nativePrefix, "master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts")
		listing[2].SHA256 = sum
		if _, err := Build(videoID, nativeMaster, listing); !errors.Is(err, ErrNoRecordedHash) {
			t.Errorf("sha256 %q: err = %v, want ErrNoRecordedHash", sum, err)
		}
	}
}
