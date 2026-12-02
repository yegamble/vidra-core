package httpapi

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

const byteRangePlaylist = "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:4\n" +
	"#EXT-X-MAP:URI=\"v1-720-fragmented.mp4\",BYTERANGE=\"5@0\"\n" +
	"#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@5\nv1-720-fragmented.mp4\n" +
	"#EXTINF:4.0,\n#EXT-X-BYTERANGE:3\nv1-720-fragmented.mp4\n" +
	"#EXT-X-ENDLIST\n"

// stubSliceSign stands in for the signer: the rewrite's job is where the
// signature goes, and for which file and range it was asked.
func stubSliceSign(file string, s objectSlice) string {
	return fmt.Sprintf("%s.%d.%d", file, s.offset, s.length)
}

// Each byte range becomes a URL of its own and the range tags go, so the
// playlist reads as ordinary one-file-per-segment HLS. A range with no offset
// starts where the previous range of the same file ended (RFC 8216 §4.3.2.2).
func TestVirtualizeByteRangesNamesEachRangeInItsURL(t *testing.T) {
	want := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:4\n" +
		"#EXT-X-MAP:URI=\"v1-720-fragmented.mp4?br=0_5&bs=v1-720-fragmented.mp4.0.5\"\n" +
		"#EXTINF:4.0,\nv1-720-fragmented.mp4?br=5_4&bs=v1-720-fragmented.mp4.5.4\n" +
		"#EXTINF:4.0,\nv1-720-fragmented.mp4?br=9_3&bs=v1-720-fragmented.mp4.9.3\n" +
		"#EXT-X-ENDLIST\n"
	if got := string(virtualizeByteRanges([]byte(byteRangePlaylist), stubSliceSign)); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	crlf := strings.ReplaceAll(byteRangePlaylist, "\n", "\r\n")
	if got := string(virtualizeByteRanges([]byte(crlf), stubSliceSign)); got != strings.ReplaceAll(want, "\n", "\r\n") {
		t.Errorf("CRLF playlist:\n%q", got)
	}
}

// Attribute order is free, so the range must come out cleanly wherever it sits.
func TestVirtualizeByteRangesRemovesAMapRangeInAnyAttributeOrder(t *testing.T) {
	for in, want := range map[string]string{
		`#EXT-X-MAP:BYTERANGE="5@0",URI="v.mp4"`:       `#EXT-X-MAP:URI="v.mp4?br=0_5&bs=v.mp4.0.5"`,
		`#EXT-X-MAP:URI="v.mp4",BYTERANGE="5@0"`:       `#EXT-X-MAP:URI="v.mp4?br=0_5&bs=v.mp4.0.5"`,
		`#EXT-X-MAP:X-A=1,BYTERANGE="5@0",URI="v.mp4"`: `#EXT-X-MAP:X-A=1,URI="v.mp4?br=0_5&bs=v.mp4.0.5"`,
	} {
		if got, ok := virtualizeMapTag(in, stubSliceSign); !ok || got != want {
			t.Errorf("%s → %s (ok=%v), want %s", in, got, ok, want)
		}
	}
}

// All or nothing: a playlist this cannot convert whole is returned exactly as
// stored, because the byte ranges it already carries still play.
func TestVirtualizeByteRangesLeavesWhatItCannotConvertWhole(t *testing.T) {
	for name, playlist := range map[string]string{
		"no byte ranges":         "#EXTM3U\n#EXTINF:4.0,\nseg-0.m4s\n#EXT-X-ENDLIST\n",
		"range over the cap":     "#EXTM3U\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:67108865@0\nv.mp4\n",
		"malformed range":        "#EXTM3U\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@x\nv.mp4\n",
		"zero length":            "#EXTM3U\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:0@5\nv.mp4\n",
		"no offset, no previous": "#EXTM3U\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:4\nv.mp4\n",
		"offset continues another file": "#EXTM3U\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@0\na.mp4\n" +
			"#EXTINF:4.0,\n#EXT-X-BYTERANGE:4\nb.mp4\n",
		"uri already has a query": "#EXTM3U\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@0\nv.mp4?x=1\n",
		"absolute uri":            "#EXTM3U\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@0\nhttps://cdn.example.com/v.mp4\n",
		"range with no uri":       "#EXTM3U\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@0\n#EXT-X-ENDLIST\n",
		"mixed: one segment whole": "#EXTM3U\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@0\nv.mp4\n" +
			"#EXTINF:4.0,\nv.mp4\n",
		"uri with a path":     "#EXTM3U\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@0\n./v.mp4\n",
		"padded uri":          "#EXTM3U\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@0\nv.mp4 \n",
		"low-latency part":    "#EXTM3U\n#EXT-X-PART:DURATION=1,URI=\"v.mp4\",BYTERANGE=\"4@0\"\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@0\nv.mp4\n",
		"map with two ranges": "#EXTM3U\n#EXT-X-MAP:URI=\"v.mp4\",BYTERANGE=\"5@0\",BYTERANGE=\"5@0\"\n#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@5\nv.mp4\n",
		"map range malformed": "#EXTM3U\n#EXT-X-MAP:URI=\"v.mp4\",BYTERANGE=\"5\"\n" +
			"#EXTINF:4.0,\n#EXT-X-BYTERANGE:4@5\nv.mp4\n",
	} {
		if got := string(virtualizeByteRanges([]byte(playlist), stubSliceSign)); got != playlist {
			t.Errorf("%s: playlist was changed:\n%s", name, got)
		}
	}
}

// The switch is off unless the operator turns it on, and when on it reaches
// only the imported tree's variant playlists; the slice URLs it emits are
// served, and carry the generation tag like any other reference.
func TestImportedVariantPlaylistAddressesSegmentsAsSlicesWhenEnabled(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		cfg := testConfig()
		cfg.JWTSecret = hlsSliceTestSecret
		srv, blobs, tcRepo, _, _ := videoServerFullWith(t, cfg, []Option{WithHLSVirtualSegments(enabled)})
		tok := createChannelFor(t, srv, "ada", "ada@example.test", "ada")
		id := createPublishedVideo(t, srv, tok, "ada", `{"title":"Imported","privacy":"public"}`)
		seedReadyPeerTubeHLS(t, tcRepo, blobs, id)
		key := "streaming-playlists/hls/11111111-1111-1111-1111-111111111111/v1-720.m3u8"
		if _, err := blobs.Put(context.Background(), key, strings.NewReader(byteRangePlaylist)); err != nil {
			t.Fatal(err)
		}
		base := "/api/v1/videos/" + id + "/hls/peertube/"
		body := getWith(srv, base+"v1-720.m3u8", "", "").Body.String()
		if got := strings.Contains(body, "#EXT-X-BYTERANGE"); got == enabled {
			t.Fatalf("enabled=%v: byte-range tags present = %v\n%s", enabled, got, body)
		}
		if !enabled {
			continue
		}
		var segment string
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, "v1-720-fragmented.mp4?br=5_4&bs=") && strings.Contains(line, "&v=") {
				segment = line
			}
		}
		if segment == "" {
			t.Fatalf("no versioned slice URL for the first segment:\n%s", body)
		}
		assertBytes(t, getWith(srv, base+segment, "", ""), "fmp4")
		// The option reaches nothing but that playlist.
		if master := getWith(srv, "/api/v1/videos/"+id+"/hls/master.m3u8", "", "").Body.String(); strings.Contains(master, "?br=") {
			t.Errorf("master playlist carries a slice URL:\n%s", master)
		}
	}
}
