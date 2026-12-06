package tree

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/vidra/vidra-core/internal/media"
)

const (
	tsMaster = "#EXTM3U\n#EXT-X-VERSION:3\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720\n720p/playlist.m3u8\n" +
		"#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=200000,URI=\"720p/iframe.m3u8\"\n"
	tsVariant = "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg_00000.ts\n#EXTINF:6.0,\nseg_00001.ts\n#EXT-X-ENDLIST\n"
	tsIFrame  = "#EXTM3U\n#EXT-X-I-FRAMES-ONLY\n#EXT-X-BYTERANGE:1000@0\n#EXTINF:6.0,\niframe.ts\n#EXT-X-ENDLIST\n"
)

var tsListing = stored(nativePrefix,
	"master.m3u8", "720p/playlist.m3u8", "720p/seg_00000.ts", "720p/seg_00001.ts",
	"720p/iframe.m3u8", "720p/iframe.ts", "720p/video.mp4", "audio.m4a")

func tsBodies() map[string][]byte {
	return map[string][]byte{
		"master.m3u8":        []byte(tsMaster),
		"720p/playlist.m3u8": []byte(tsVariant),
		"720p/iframe.m3u8":   []byte(tsIFrame),
	}
}

func mustBuild(t *testing.T, gen Generation, listing []Stored) Tree {
	t.Helper()
	tr, err := Build(gen, listing)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestCheckReferencesAcceptsAClosedTSTree(t *testing.T) {
	if err := CheckReferences(mustBuild(t, tsGen, tsListing), tsBodies()); err != nil {
		t.Fatal(err)
	}
}

// The CMAF tree's HLS side: the DASH manifest is not in the tree (Build leaves
// it out: no HLS playlist references it and the verified player never asks for
// it), and every other file is reached from the master.
func TestCheckReferencesAcceptsAClosedCMAFTree(t *testing.T) {
	listing := stored(nativePrefix, "master.m3u8", "cmaf/stream.mpd", "cmaf/media_0.m3u8", "cmaf/media_1.m3u8",
		"cmaf/init-0.mp4", "cmaf/init-1.mp4", "cmaf/chunk-0-00001.m4s", "cmaf/chunk-1-00001.m4s")
	tr := mustBuild(t, cmafGen, listing)
	for _, o := range tr.Objects {
		if o.RelPath == "cmaf/stream.mpd" {
			t.Fatal("the DASH manifest is in the tree")
		}
	}
	bodies := map[string][]byte{
		"master.m3u8": []byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"a\",URI=\"cmaf/media_1.m3u8\"\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"a\"\ncmaf/media_0.m3u8\n"),
		"cmaf/media_0.m3u8": []byte("#EXTM3U\n#EXT-X-MAP:URI=\"init-0.mp4\"\n#EXTINF:6,\nchunk-0-00001.m4s\n#EXT-X-ENDLIST\n"),
		"cmaf/media_1.m3u8": []byte("#EXTM3U\n#EXT-X-MAP:URI=\"init-1.mp4\"\n#EXTINF:6,\nchunk-1-00001.m4s\n#EXT-X-ENDLIST\n"),
	}
	if err := CheckReferences(tr, bodies); err != nil {
		t.Fatal(err)
	}
}

// A reference must resolve to an entry of this tree through the same resolver
// blobverify uses: nothing absolute, rooted, escaping, cross-generation,
// escaped, of the other packaging format, or simply not there.
func TestCheckReferencesRefusesReferencesOutsideTheTree(t *testing.T) {
	for name, uri := range map[string]string{
		"absolute":         "https://cdn.example.com/x/seg_00001.ts",
		"scheme-relative":  "//cdn.example.com/seg_00001.ts",
		"rooted":           "/api/v1/videos/x/hls/720p/seg_00001.ts",
		"escaping":         "../../r1/720p/seg_00001.ts",
		"other generation": "../../r1/master.m3u8",
		"percent escape":   "seg_0000%31.ts",
		"query":            "seg_00001.ts?v=1",
		"other format":     "../cmaf/chunk-0-00001.m4s",
		"dangling":         "seg_00002.ts",
		"download":         "video.mp4",
	} {
		bodies := tsBodies()
		bodies["720p/playlist.m3u8"] = []byte("#EXTM3U\n#EXTINF:6.0,\nseg_00000.ts\n#EXTINF:6.0,\n" + uri + "\n#EXT-X-ENDLIST\n")
		if err := CheckReferences(mustBuild(t, tsGen, tsListing), bodies); !errors.Is(err, ErrDanglingReference) {
			t.Errorf("%s (%q): err = %v, want ErrDanglingReference", name, uri, err)
		}
	}
}

// Every playlist and payload in the tree must be reached from the master: an
// unreferenced file plays for nobody and would only be published.
func TestCheckReferencesRefusesUnreferencedEntries(t *testing.T) {
	bodies := tsBodies()
	bodies["720p/playlist.m3u8"] = []byte("#EXTM3U\n#EXTINF:6.0,\nseg_00000.ts\n#EXT-X-ENDLIST\n")
	if err := CheckReferences(mustBuild(t, tsGen, tsListing), bodies); !errors.Is(err, ErrUnreferenced) {
		t.Fatalf("unreferenced segment: err = %v, want ErrUnreferenced", err)
	}
	bodies = tsBodies()
	bodies["master.m3u8"] = []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n720p/playlist.m3u8\n")
	if err := CheckReferences(mustBuild(t, tsGen, tsListing), bodies); !errors.Is(err, ErrUnreferenced) {
		t.Fatalf("unreferenced playlist: err = %v, want ErrUnreferenced", err)
	}
}

// A playlist whose body the caller did not supply, a body for a file that is
// not a playlist of the tree, a malformed playlist, or a reference cycle
// refuses the tree.
func TestCheckReferencesRefusesMissingMalformedOrCyclicPlaylists(t *testing.T) {
	tr := mustBuild(t, tsGen, tsListing)
	missing := tsBodies()
	delete(missing, "720p/iframe.m3u8")
	extra := tsBodies()
	extra["720p/seg_00000.ts"] = []byte("#EXTM3U\n")
	malformed := tsBodies()
	malformed["720p/playlist.m3u8"] = []byte("not a playlist\nseg_00000.ts\n")
	cyclic := tsBodies()
	cyclic["720p/playlist.m3u8"] = []byte("#EXTM3U\n#EXTINF:6.0,\nseg_00000.ts\n#EXTINF:6.0,\nseg_00001.ts\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1\n../master.m3u8\n")
	for name, bodies := range map[string]map[string][]byte{
		"missing body": missing, "extra body": extra, "malformed": malformed, "cycle": cyclic,
	} {
		if err := CheckReferences(tr, bodies); !errors.Is(err, ErrBadPlaylist) {
			t.Errorf("%s: err = %v, want ErrBadPlaylist", name, err)
		}
	}
}

// An imported master is stored as the source instance wrote it. If it names
// its variants by absolute URL or by a path that is not a sibling basename,
// the tree cannot play from the node: it must be refused, not enrolled.
func TestCheckReferencesRefusesAnImportedMasterThatIsNotFlatAndRelative(t *testing.T) {
	listing := stored(importPrefix, "u-master.m3u8", "u-720.m3u8", "u-720-fragmented.mp4")
	tr := mustBuild(t, importGen, listing)
	variant := []byte("#EXTM3U\n#EXT-X-MAP:URI=\"u-720-fragmented.mp4\",BYTERANGE=\"800@0\"\n" +
		"#EXTINF:6,\n#EXT-X-BYTERANGE:1000@800\nu-720-fragmented.mp4\n#EXT-X-ENDLIST\n")
	good := map[string][]byte{"u-master.m3u8": []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nu-720.m3u8\n"), "u-720.m3u8": variant}
	if err := CheckReferences(tr, good); err != nil {
		t.Fatalf("flat relative import: %v", err)
	}
	for name, uri := range map[string]string{
		"absolute":     "https://peertube.example.com/static/streaming-playlists/hls/9f8e7d6c-5b4a-4321-8fed-cba987654321/u-720.m3u8",
		"rooted":       "/static/streaming-playlists/hls/9f8e7d6c-5b4a-4321-8fed-cba987654321/u-720.m3u8",
		"not basename": "sub/u-720.m3u8",
	} {
		bodies := map[string][]byte{"u-master.m3u8": []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n" + uri + "\n"), "u-720.m3u8": variant}
		if err := CheckReferences(tr, bodies); !errors.Is(err, ErrDanglingReference) {
			t.Errorf("%s (%q): err = %v, want ErrDanglingReference", name, uri, err)
		}
	}
}

// Real packager output, end to end. testdata/packager/{ts,cmaf} is one
// transcode per packager of the 8 s 720p clip the media integration fixtures
// use (hd720WithAudio), run through media's newPackagedFixture with ffmpeg 8.1
// on 2026-12-05: every playlist byte for byte as stored (the masters are this
// repo's own renderers' output, the media and trick-play playlists ffmpeg's
// after the packager's fix-ups), and listing.txt the stored generation's
// every key with its stored size, downloads and the DASH manifest included.
func TestCheckReferencesAcceptsRealPackagerOutput(t *testing.T) {
	for name, format := range map[string]string{"ts": media.HLSFormatTS, "cmaf": media.HLSFormatCMAF} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join("testdata", "packager", name)
			raw, err := os.ReadFile(filepath.Join(dir, "listing.txt"))
			if err != nil {
				t.Fatal(err)
			}
			var listing []Stored
			for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				if strings.HasPrefix(line, "#") {
					continue
				}
				rel, size, _ := strings.Cut(line, " ")
				n, err := strconv.ParseInt(size, 10, 64)
				if err != nil {
					t.Fatalf("listing line %q: %v", line, err)
				}
				listing = append(listing, Stored{Key: nativePrefix + rel, Size: n})
			}
			gen := Generation{VideoID: videoID, MasterKey: nativeMaster, Format: format}
			tr := mustBuild(t, gen, listing)
			bodies := map[string][]byte{}
			for _, o := range tr.Objects {
				switch {
				case strings.HasSuffix(o.RelPath, ".m3u8"):
					if bodies[o.RelPath], err = os.ReadFile(filepath.Join(dir, filepath.FromSlash(o.RelPath))); err != nil {
						t.Fatal(err)
					}
					if !o.Tiny {
						t.Errorf("playlist %s is not added by copy", o.RelPath)
					}
				case strings.HasSuffix(o.RelPath, ".mp4") && !strings.Contains(o.RelPath, "init-") && !strings.Contains(o.RelPath, "iframe-"),
					strings.HasSuffix(o.RelPath, ".m4a"), strings.HasSuffix(o.RelPath, ".mpd"):
					t.Errorf("%s is in the tree", o.RelPath)
				}
			}
			if err := CheckReferences(tr, bodies); err != nil {
				t.Fatalf("real %s tree: %v", name, err)
			}
			if len(tr.Objects) == len(listing) {
				t.Fatal("nothing was excluded; the listing should carry downloads")
			}
		})
	}
}
