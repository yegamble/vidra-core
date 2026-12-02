//go:build !race

package imagenorm

// Excluded from -race builds on purpose: the race runtime allocates materially
// more for the same code, so a race run could only check a watered-down bound.
// `make ci` runs this file through the `test-alloc` target without -race.

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"os"
	"runtime"
	"testing"
)

// TestAllocWithinWeight: the limiter's UNCLAMPED weight must cover what a
// Normalize call really allocates, or the budget protects nothing. TotalAlloc is
// cumulative, so this bounds the sum of every allocation, not just the peak.
// The testdata shapes (~2000 px, so the bytes-per-pixel ratio is what is tested)
// are the ones that once exceeded the estimate by up to 1.9x.
func TestAllocWithinWeight(t *testing.T) {
	srcs := map[string][]byte{}
	for _, n := range []string{"prog_444.jpg", "prog_420.jpg", "base_444.jpg", "prog_cmyk.jpg", "base_cmyk.jpg",
		"rgb16_adam7.png", "rgba16_adam7.png", "rgb8_adam7.png", "rgba8.png",
		"lossy.webp", "lossy_alpha.webp", "lossless.webp", "lossless_alpha.webp"} {
		b, err := os.ReadFile("testdata/" + n)
		if err != nil {
			t.Fatal(err)
		}
		srcs[n] = b
	}
	srcs["gen-jpeg-420"] = encJPEG(t, quadrant(2000, 2000, 255))
	srcs["gen-jpeg-420-o6"] = spliceAfterSOI(srcs["gen-jpeg-420"], exifSegment(6, binary.BigEndian))
	srcs["gen-png"] = encPNG(t, quadrant(2000, 2000, 255))
	srcs["gen-png-alpha"] = encPNG(t, quadrant(2000, 2000, 100))
	// Ordinary maximum inputs: 25 MP must fit the default budget as every class.
	var pb bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&pb, quadrant(5000, 5000, 255)); err != nil {
		t.Fatal(err)
	}
	srcs["25MP-png"] = pb.Bytes()
	srcs["25MP-jpeg"] = encJPEG(t, quadrant(5000, 5000, 255))
	srcs["25MP-jpeg-o6"] = spliceAfterSOI(srcs["25MP-jpeg"], exifSegment(6, binary.BigEndian))

	for name, src := range srcs {
		f := sniff(src)
		cfg, err := readConfig(f, src)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for cname, class := range map[string]Class{"avatar": Avatar, "banner": Banner, "poster": Poster} {
			bw, bh, _ := bound(class)
			w := weight(f, src, cfg, bw, bh)
			if w > budget {
				t.Errorf("%s/%s: weight %d MiB exceeds the default budget (%d MiB)", name, cname, w>>20, budget>>20)
				continue
			}
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			if _, err := Normalize(bg, class, src); err != nil {
				t.Fatalf("%s/%s: %v", name, cname, err)
			}
			runtime.ReadMemStats(&after)
			got := int64(after.TotalAlloc - before.TotalAlloc)
			t.Logf("%-16s %-7s allocated %4d MiB  weight %4d MiB  ratio %.2f", name, cname, got>>20, w>>20, float64(got)/float64(w))
			if float64(got) > float64(w)*1.25 {
				t.Errorf("%s/%s: allocated %d MiB > 1.25 x weight %d MiB", name, cname, got>>20, w>>20)
			}
		}
	}
}
