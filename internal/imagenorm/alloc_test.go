//go:build !race

package imagenorm

// Excluded from -race builds on purpose: the race runtime allocates materially
// more for the same code, so a race run could only check a watered-down bound.
// `make ci` runs this file through the `test-alloc` target without -race.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"
)

// overBudgetAtPoster lists the committed 2000x2000 WebP fixtures whose weight as
// Poster/Cover (1920x1920 box) is above the whole 512 MiB budget; see the
// package doc for the figures. Every other shape must fit the budget.
var overBudgetAtPoster = map[string]bool{"lossless.webp": true, "lossless_alpha.webp": true, "lossy_alpha.webp": true}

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
	// Shapes whose real cost once hid from the weight: coding metadata, a late
	// colour-transform marker, and small images with transparency.
	srcs["gen-webp-groups"] = manyGroupsWebP(208, 200, 2600)
	srcs["gen-webp-groups-small"] = manyGroupsWebP(16, 8, 8)
	// The decoder skips chunks it does not know, so the lossless data can sit
	// behind them; and groups it decodes then discards still allocate.
	raw := manyGroupsStream(208, 200, 2600, false)
	srcs["gen-webp-junk-first"] = riffWrap(riffChunk("JUNK", nil), riffChunk("VP8L", raw))
	srcs["gen-webp-iccp-first"] = riffWrap(riffChunk("ICCP", []byte{1}), riffChunk("VP8L", raw))
	vp8x := make([]byte, 10)
	vp8x[0], vp8x[4], vp8x[7] = 0x10, 207, 199
	srcs["gen-webp-alph-notfirst"] = riffWrap(riffChunk("JUNK", nil), riffChunk("VP8X", vp8x), riffChunk("ALPH", append([]byte{1}, raw[5:]...)))
	for _, d := range [][2]int{{1, 1}, {16, 16}} {
		srcs[fmt.Sprintf("gen-webp-discard-%dx%d", d[0], d[1])] = riffWrap(riffChunk("VP8L", discardedGroupsStream(d[0], d[1], 2600)))
	}
	srcs["gen-webp-fullkept"] = riffWrap(riffChunk("VP8L", fullGroupsStream(208, 200, 2600)))
	srcs["gen-webp-fullkept-small"] = riffWrap(riffChunk("VP8L", fullGroupsStream(40, 40, 100)))
	for _, d := range [][2]int{{1, 1}, {8, 8}, {64, 64}, {200, 200}} {
		srcs[fmt.Sprintf("gen-webp-unref-%dx%d", d[0], d[1])] = riffWrap(riffChunk("VP8L", manyGroupsStream(d[0], d[1], 2600, true)))
	}
	srcs["gen-late-adobe-base"] = lateAdobe(srcs["base_444.jpg"])
	srcs["gen-late-adobe-prog"] = lateAdobe(srcs["prog_444.jpg"])
	for _, d := range [][2]int{{1, 1}, {16, 8}, {1, 8192}, {8192, 1}} {
		srcs[fmt.Sprintf("gen-png-alpha-%dx%d", d[0], d[1])] = encPNG(t, quadrant(d[0], d[1], 100))
	}
	// Output-side shapes: noise defeats compression, so a re-encode of a non-resized
	// image shows its real cost. 16-bit alpha in RGBA, gray+alpha and gray+tRNS
	// forms, Adam7, plus 8-bit alpha and 16-bit opaque noise.
	for _, d := range [][2]int{{2048, 2048}, {1920, 1920}, {1080, 1920}, {1280, 720}, {1400, 1400}, {512, 512}, {300, 300}} {
		srcs[fmt.Sprintf("gen-png16-rgba-noise-%dx%d", d[0], d[1])] = rawPNG(d[0], d[1], 6, 16, 8, false, nil, noiseSample(1, 8, 6))
	}
	srcs["gen-png16-graya-noise"] = rawPNG(800, 600, 4, 16, 4, false, nil, noiseSample(2, 4, 2))
	srcs["gen-png16-gray-trns-noise"] = rawPNG(800, 600, 0, 16, 2, false, []byte{0x12, 0x34}, func() func(x, y int) []byte {
		n := noiseSample(3, 2, -1)
		return func(x, y int) []byte {
			b := n(x, y)
			if (x+y)%4 == 0 {
				b[0], b[1] = 0x12, 0x34
			}
			return b
		}
	}())
	srcs["gen-png16-rgba-adam7-noise"] = rawPNG(700, 700, 6, 16, 8, true, nil, noiseSample(4, 8, 6))
	srcs["gen-png16-rgb-noise"] = rawPNG(900, 600, 2, 16, 6, false, nil, noiseSample(5, 6, -1))
	n8 := image.NewNRGBA(image.Rect(0, 0, 900, 600))
	rand.New(rand.NewSource(6)).Read(n8.Pix)
	n8.Pix[3] = 7
	srcs["gen-png8-rgba-noise"] = encPNG(t, n8)
	// The pre-shrink rule for every new shape family: add a size just over 1.25x a
	// class bound (2561x2561 over Banner, 2401x2401 over Poster/Cover, 641x641 over
	// Avatar/Logo; 1601x901 was the 16:9 Poster/Cover box before it became 1920x1920
	// and stays as an ordinary shape), where the cheap first reduction runs with the thinnest decode
	// margin. The committed over_* JPEGs are 4:4:4, baseline and progressive;
	// each is also tried RGB-encoded (late Adobe transform 0) and rotated.
	for _, d := range [][2]int{{2561, 2561}, {2401, 2401}, {1601, 901}, {641, 641}} {
		s := fmt.Sprintf("%dx%d", d[0], d[1])
		for _, kind := range []string{"base444", "prog444"} {
			j := srcs[fmt.Sprintf("over_%s_%s.jpg", kind, s)]
			srcs["gen-over-"+kind+"-rgb-"+s] = lateAdobe(j)
			srcs["gen-over-"+kind+"-rgb-o3-"+s] = spliceAfterSOI(lateAdobe(j), exifSegment(3, binary.BigEndian))
			srcs["gen-over-"+kind+"-rgb-o6-"+s] = spliceAfterSOI(lateAdobe(j), exifSegment(6, binary.BigEndian))
			srcs["gen-over-"+kind+"-o6-"+s] = spliceAfterSOI(j, exifSegment(6, binary.BigEndian))
		}
		y := encJPEG(t, quadrant(d[0], d[1], 255))
		srcs["gen-over-jpeg420-"+s] = y
		srcs["gen-over-jpeg420-o6-"+s] = spliceAfterSOI(y, exifSegment(6, binary.BigEndian))
		srcs["gen-over-png-"+s] = encPNG(t, quadrant(d[0], d[1], 255))
		srcs["gen-over-png-rgba-"+s] = encPNG(t, quadrant(d[0], d[1], 100))
		srcs["gen-over-png16-rgba-noise-"+s] = rawPNG(d[0], d[1], 6, 16, 8, false, nil, noiseSample(9, 8, 6))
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
			if w > budget && class == Poster && overBudgetAtPoster[name] {
				// Pinned, not skipped: a 2000x2000 WebP that may hold lossless or
				// alpha data (the 250 MiB kept-group term plus a 1920-wide resize)
				// outweighs the whole budget as Poster/Cover, so it is refused.
				if _, err := Normalize(bg, class, src); !errors.Is(err, ErrTooLarge) {
					t.Errorf("%s/%s: weight %d MiB exceeds the budget but Normalize returned %v, want ErrTooLarge", name, cname, w>>20, err)
				}
				continue
			}
			if w > budget {
				t.Errorf("%s/%s: weight %d MiB exceeds the default budget (%d MiB)", name, cname, w>>20, budget>>20)
				continue
			}
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			// The alpha-only shape fails to decode AFTER its alpha plane is built;
			// the allocation is what is being measured.
			if _, err := Normalize(bg, class, src); err != nil && !strings.HasPrefix(name, "gen-webp-alph") {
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
// the parked inputs. The bound is 1.5x the budget: measured good weights peak
// near 0.65x, and the same inputs with the earlier, too-low weights peaked at
// 2.1x, so the bound separates a good weight from a bad one.
func TestConcurrentThinInputs(t *testing.T) {
	var inputs [][]byte
	for _, n := range []string{"thin_prog_410_8192x17.jpg", "thin_prog_444_8192x1.jpg", "thin_base_410_1x8192.jpg",
		"thin_base_444_8192x17.jpg", "thin_prog_444_16x8.jpg"} {
		b, err := os.ReadFile("testdata/" + n)
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, b)
	}
	inputs = append(inputs, encPNG(t, quadrant(8192, 17, 255)), encPNG(t, quadrant(1, 8192, 255)),
		encPNG(t, quadrant(1, 1, 100)), encPNG(t, quadrant(16, 8, 100)), encPNG(t, quadrant(8192, 1, 100)),
		manyGroupsWebP(16, 8, 8))
	for _, n := range []string{"base_444.jpg", "prog_444.jpg"} {
		b, err := os.ReadFile("testdata/" + n)
		if err != nil {
			t.Fatal(err)
		}
		inputs = append(inputs, lateAdobe(b))
	}
	// A budget small enough that only a few of these run at once: at the default
	// 512 MiB the mix is not constrained by admission at all and the bound would
	// pass or fail by chance.
	t.Run("mixed", func(t *testing.T) { livePeak(t, inputs, 400, 256<<20) })
	// Only the shapes whose cost hides behind the container or the group index.
	raw := manyGroupsStream(208, 200, 2600, false)
	vp8x := make([]byte, 10)
	vp8x[0], vp8x[4], vp8x[7] = 0x10, 207, 199
	thinLossless, err := os.ReadFile("testdata/thin_lossless_8192x17.webp")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("hostile-webp", func(t *testing.T) {
		livePeak(t, [][]byte{
			riffWrap(riffChunk("JUNK", nil), riffChunk("VP8L", raw)),
			riffWrap(riffChunk("JUNK", nil), riffChunk("VP8X", vp8x), riffChunk("ALPH", append([]byte{1}, raw[5:]...))),
			riffWrap(riffChunk("VP8L", manyGroupsStream(8, 8, 2600, true))),
			riffWrap(riffChunk("VP8L", discardedGroupsStream(1, 1, 2600))),
			riffWrap(riffChunk("VP8L", fullGroupsStream(208, 200, 2600))),
			manyGroupsWebP(208, 200, 2600),
			thinLossless,
		}, 40, 512<<20)
	})
}

// livePeak runs n goroutines over inputs against a shrunk budget and bounds the
// sampled live heap.
func livePeak(t *testing.T, inputs [][]byte, n int, budgetBytes int64) {
	// IMAGENORM_TEST_ADMISSION_OFF is a mutation switch for checking that this
	// test can fail: with admission disabled every subtest must exceed its limit.
	// It is unset in every normal run.
	admit := budgetBytes
	if os.Getenv("IMAGENORM_TEST_ADMISSION_OFF") != "" {
		admit = 1 << 40
	}
	tinySem(t, admit)
	for _, in := range inputs {
		if w := weightOf(t, Avatar, in); w > budgetBytes {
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
	for g := 0; g < n; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := Normalize(bg, Avatar, inputs[g%len(inputs)]); err != nil && !errors.Is(err, ErrUnsupported) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	close(stop)
	hi := <-peak
	over := int64(hi) - int64(base.HeapAlloc)
	t.Logf("peak heap above baseline: %d MiB for a %d MiB budget (limit 1.5x)", over>>20, budgetBytes>>20)
	if over*2 > 3*budgetBytes {
		t.Errorf("live heap %d MiB exceeds 1.5x the %d MiB budget", over>>20, budgetBytes>>20)
	}
}

// The per-group constants are measured, not guessed: decode a file whose every
// group is kept at the largest alphabets, and one whose groups are all dropped,
// and hold the real per-group allocation to the constant the weight uses.
func TestHuffGroupConstantsCoverDecoder(t *testing.T) {
	measure := func(src []byte) int64 {
		var a, b runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&a)
		if _, err := decode(fmtWebP, src); err != nil {
			t.Fatal(err)
		}
		runtime.ReadMemStats(&b)
		return int64(b.TotalAlloc - a.TotalAlloc)
	}
	kept := measure(riffWrap(riffChunk("VP8L", fullGroupsStream(208, 200, maxHuffGroups)))) / maxHuffGroups
	t.Logf("kept group: %d B (constant %d)", kept, keptGroupBytes)
	if kept > keptGroupBytes {
		t.Errorf("a kept group allocates %d B, above keptGroupBytes %d", kept, keptGroupBytes)
	}
	dropped := measure(riffWrap(riffChunk("VP8L", discardedGroupsStream(1, 1, maxHuffGroups)))) / maxHuffGroups
	t.Logf("discarded group: %d B (constant %d)", dropped, discardedGroupBytes)
	if dropped > discardedGroupBytes {
		t.Errorf("a discarded group allocates %d B, above discardedGroupBytes %d", dropped, discardedGroupBytes)
	}
}
