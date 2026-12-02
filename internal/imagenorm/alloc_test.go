//go:build !race

package imagenorm

// Excluded from -race builds on purpose: the race runtime allocates materially
// more for the same code, so a race run could only check a watered-down bound.
// `make ci` runs this file through the `test-alloc` target without -race.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestAllocWithinWeight: the limiter's UNCLAMPED weight must cover what a
// Normalize call really allocates, or the budget protects nothing. TotalAlloc is
// cumulative, so this bounds the sum of every allocation, not just the peak. The
// tolerance is exactly 1.0: the 12.5% headroom inside the weight is the only
// slack, and a shape that exceeds it gets a larger figure in decodeBPP, never a
// looser test. Every file in testdata/ is a shape (progressive/CMYK/RGB/4:1:0
// JPEGs, 16-bit and Adam7 PNGs, WebP, and thin/tiny frames that stress MCU and
// per-call overhead), plus generated ones and 25 MP inputs.
func TestAllocWithinWeight(t *testing.T) {
	srcs := map[string][]byte{}
	files, _ := filepath.Glob("testdata/*")
	if len(files) < 30 {
		t.Fatalf("testdata went missing: %d files", len(files))
	}
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		srcs[filepath.Base(p)] = b
	}
	srcs["gen-jpeg-420"] = encJPEG(t, quadrant(2000, 2000, 255))
	srcs["gen-jpeg-420-o6"] = spliceAfterSOI(srcs["gen-jpeg-420"], exifSegment(6, binary.BigEndian))
	srcs["gen-png"] = encPNG(t, quadrant(2000, 2000, 255))
	srcs["gen-png-alpha"] = encPNG(t, quadrant(2000, 2000, 100))
	for _, d := range [][2]int{{1, 8192}, {8192, 1}, {8192, 17}, {16, 8}} {
		srcs[fmt.Sprintf("gen-jpeg-%dx%d", d[0], d[1])] = encJPEG(t, quadrant(d[0], d[1], 255))
		srcs[fmt.Sprintf("gen-png-%dx%d", d[0], d[1])] = encPNG(t, quadrant(d[0], d[1], 255))
	}
	// Ordinary maximum inputs: 25 MP must fit the default budget as every class.
	var pb bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&pb, quadrant(5000, 5000, 255)); err != nil {
		t.Fatal(err)
	}
	srcs["25MP-png"] = pb.Bytes()
	srcs["25MP-jpeg"] = encJPEG(t, quadrant(5000, 5000, 255))
	srcs["25MP-jpeg-o6"] = spliceAfterSOI(srcs["25MP-jpeg"], exifSegment(6, binary.BigEndian))

	for name, src := range srcs {
		if strings.HasPrefix(name, "seed_") {
			continue // fuzz seeds, not allocation shapes
		}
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
			t.Logf("%-26s %-7s allocated %9d B  weight %9d B  ratio %.2f", name, cname, got, w, float64(got)/float64(w))
			if got > w {
				t.Errorf("%s/%s: allocated %d B > weight %d B", name, cname, got, w)
			}
		}
	}
}

// TestConcurrentThinInputs: with the budget shrunk, many goroutines of thin and
// tiny inputs (the shape whose real cost was once ~12x its weight) must keep the
// live heap within a stated multiple of the budget. The multiple is NOT 1.0: the
// weight bounds allocation per call, but freed memory is only reclaimed at the
// next GC cycle, so with GC percent set to 25 the heap can hold the live set plus
// about a quarter again before collection, plus the runtime's own base heap and
// the parked inputs. liveMultiple = 2 leaves room for that and nothing more.
func TestConcurrentThinInputs(t *testing.T) {
	const budgetBytes, liveMultiple = 24 << 20, 2
	var inputs [][]byte
	for _, n := range []string{"thin_prog_410_8192x17.jpg", "thin_prog_444_8192x1.jpg", "thin_base_410_1x8192.jpg",
		"thin_base_444_8192x17.jpg", "thin_lossless_8192x17.webp", "thin_prog_444_16x8.jpg"} {
		b, err := os.ReadFile("testdata/" + n)
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, b)
	}
	inputs = append(inputs, encPNG(t, quadrant(8192, 17, 255)), encPNG(t, quadrant(1, 8192, 255)))
	tinySem(t, budgetBytes)
	for _, in := range inputs {
		if w := weightOf(t, Avatar, in); w > budgetBytes/4 {
			t.Fatalf("test budget too small for the inputs: weight %d", w)
		}
	}
	old := debug.SetGCPercent(25)
	defer debug.SetGCPercent(old)
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)

	stop, peak := make(chan struct{}), make(chan uint64, 1)
	go func() {
		var hi uint64
		for {
			select {
			case <-stop:
				peak <- hi
				return
			case <-time.After(2 * time.Millisecond):
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				hi = max(hi, m.HeapAlloc)
			}
		}
	}()
	var wg sync.WaitGroup
	for g := 0; g < 400; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Normalize(bg, Avatar, inputs[g%len(inputs)]); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	close(stop)
	hi := <-peak
	over := int64(hi) - int64(base.HeapAlloc)
	t.Logf("peak heap above baseline: %d MiB for a %d MiB budget (limit %dx)", over>>20, budgetBytes>>20, liveMultiple)
	if over > liveMultiple*budgetBytes {
		t.Errorf("live heap %d MiB exceeds %dx the %d MiB budget", over>>20, liveMultiple, budgetBytes>>20)
	}
}
