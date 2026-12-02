package imagenorm

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"
)

var bg = context.Background()

func mustNormalize(t *testing.T, c Class, src []byte) Result {
	t.Helper()
	r, err := Normalize(bg, c, src)
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return r
}

// decodeDims decodes r.Data and checks Result.Width/Height describe it (rule 10).
func decodeDims(t *testing.T, r Result) image.Image {
	t.Helper()
	img, _, err := image.Decode(bytes.NewReader(r.Data))
	if err != nil {
		t.Fatalf("output does not decode: %v", err)
	}
	if img.Bounds().Dx() != r.Width || img.Bounds().Dy() != r.Height {
		t.Fatalf("Result says %dx%d, data is %dx%d", r.Width, r.Height, img.Bounds().Dx(), img.Bounds().Dy())
	}
	return img
}

func TestSniffRejectsOtherFormats(t *testing.T) {
	for name, b := range map[string][]byte{
		"gif":         []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"),
		"svg":         []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`),
		"empty":       nil,
		"text":        []byte("hello world, not an image"),
		"riff":        []byte("RIFF\x00\x00\x00\x00WAVEfmt "),
		"pngsig-only": []byte("\x89PNG\r\n\x1a\n"),
	} {
		if _, err := Normalize(bg, Avatar, b); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: err = %v, want ErrUnsupported", name, err)
		}
	}
}

func TestTruncatedImageIsUnsupportedNotTooLarge(t *testing.T) {
	j := encJPEG(t, quadrant(64, 64, 255))
	if _, err := Normalize(bg, Avatar, j[:len(j)/2]); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("truncated jpeg: %v", err)
	}
}

func TestFitPerClass(t *testing.T) {
	cases := []struct {
		class        Class
		w, h, ew, eh int
	}{
		{Avatar, 1200, 1200, 512, 512},
		{Logo, 1000, 500, 512, 256},
		{Banner, 2400, 800, 2048, 683},
		{Banner, 600, 2200, 559, 2048},
		{Poster, 1920, 1080, 1280, 720},
		{Cover, 1423, 800, 1280, 720},
	}
	for _, c := range cases {
		r := mustNormalize(t, c.class, encPNG(t, quadrant(c.w, c.h, 255)))
		if r.Width != c.ew || r.Height != c.eh || !r.Changed {
			t.Errorf("class %d %dx%d -> %dx%d changed=%v, want %dx%d", c.class, c.w, c.h, r.Width, r.Height, r.Changed, c.ew, c.eh)
		}
		decodeDims(t, r)
	}
}

func TestOutputFormatFollowsAlpha(t *testing.T) {
	opaquePNG := mustNormalize(t, Avatar, encPNG(t, quadrant(900, 900, 255)))
	if opaquePNG.ContentType != "image/jpeg" || opaquePNG.Ext != ".jpg" {
		t.Errorf("opaque png -> %s %s", opaquePNG.ContentType, opaquePNG.Ext)
	}
	decodeDims(t, opaquePNG)

	img := quadrant(900, 900, 255)
	img.SetNRGBA(450, 450, color.NRGBA{0, 0, 0, 10})
	translucent := mustNormalize(t, Avatar, encPNG(t, img))
	if translucent.ContentType != "image/png" || translucent.Ext != ".png" {
		t.Errorf("alpha png -> %s %s", translucent.ContentType, translucent.Ext)
	}
	decodeDims(t, translucent)
}

func TestWithinBoundsIsOriginalBytes(t *testing.T) {
	for _, src := range [][]byte{encPNG(t, quadrant(100, 50, 255)), encJPEG(t, quadrant(100, 50, 255))} {
		r := mustNormalize(t, Avatar, src)
		if r.Changed || !bytes.Equal(r.Data, src) || &r.Data[0] != &src[0] || r.Width != 100 || r.Height != 50 {
			t.Errorf("within bounds should return the untouched original: %+v", r)
		}
	}
}

func TestOrientImageAll(t *testing.T) {
	// 3x2: row0 = A B C, row1 = D E F, each pixel red channel = id.
	src := image.NewRGBA(image.Rect(0, 0, 3, 2))
	for i := 0; i < 6; i++ {
		src.SetRGBA(i%3, i/3, color.RGBA{uint8(i + 1), 0, 0, 255})
	}
	want := map[int][][]uint8{
		2: {{3, 2, 1}, {6, 5, 4}},
		3: {{6, 5, 4}, {3, 2, 1}},
		4: {{4, 5, 6}, {1, 2, 3}},
		5: {{1, 4}, {2, 5}, {3, 6}},
		6: {{4, 1}, {5, 2}, {6, 3}},
		7: {{6, 3}, {5, 2}, {4, 1}},
		8: {{3, 6}, {2, 5}, {1, 4}},
	}
	for o, rows := range want {
		got := orientImage(src, o)
		if got.Rect.Dy() != len(rows) || got.Rect.Dx() != len(rows[0]) {
			t.Fatalf("o=%d dims %v", o, got.Rect)
		}
		for y, row := range rows {
			for x, v := range row {
				if got.RGBAAt(x, y).R != v {
					t.Errorf("o=%d (%d,%d) = %d want %d", o, x, y, got.RGBAAt(x, y).R, v)
				}
			}
		}
	}
}

func withBudget(t *testing.T, n int64) *semaphore.Weighted {
	t.Helper()
	ob, os := budget, slots
	budget, slots = n, semaphore.NewWeighted(n)
	t.Cleanup(func() { budget, slots = ob, os })
	return slots
}

func TestBudgetBlocksSecondDecodeUntilRelease(t *testing.T) {
	sem := withBudget(t, 1000)
	src := encPNG(t, quadrant(10, 10, 255)) // weight clamps to the whole budget
	if err := sem.Acquire(bg, 1000); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _, err := Normalize(bg, Avatar, src); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("decode ran while the budget was exhausted: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	sem.Release(1000)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("decode never resumed after release")
	}
	wg.Wait()
}

func TestBudgetCancelledCtxIsBusy(t *testing.T) {
	sem := withBudget(t, 1000)
	src := encPNG(t, quadrant(10, 10, 255))
	// Already-cancelled: must not slip through on a free budget.
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if _, err := Normalize(ctx, Avatar, src); !errors.Is(err, ErrBusy) {
		t.Fatalf("pre-cancelled: %v", err)
	}
	// Cancelled while waiting.
	_ = sem.Acquire(bg, 1000)
	ctx, cancel = context.WithTimeout(bg, 50*time.Millisecond)
	defer cancel()
	if _, err := Normalize(ctx, Avatar, src); !errors.Is(err, ErrBusy) {
		t.Fatalf("timed out waiting: %v", err)
	}
	sem.Release(1000)
}

func TestUnknownClass(t *testing.T) {
	if _, err := Normalize(bg, Class(99), nil); err == nil {
		t.Fatal("want error")
	}
}

func TestHeaderOverLimitsIsTooLarge(t *testing.T) {
	jfif := jpegSegment(0xE0, []byte("JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"))
	sof := jpegSegment(0xC0, []byte{8, 0x75, 0x30, 0x75, 0x30, 3, 1, 0x22, 0, 2, 0x11, 1, 3, 0x11, 1})
	hugeJPEG := append(append([]byte{0xFF, 0xD8}, jfif...), sof...)
	// VP8L header only: 14-bit width/height fields claiming 10000x10000.
	v := uint32(9999) | uint32(9999)<<14
	l := []byte{0x2f, byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
	hugeWebP := riffWrap(riffChunk("VP8L", l))
	for name, b := range map[string][]byte{
		"png 20000x20000":    forgedPNG(20000, 20000),
		"png side 8193":      forgedPNG(8193, 10),
		"png 5001x5001 area": forgedPNG(5001, 5001),
		"jpeg 30000x30000":   hugeJPEG,
		"webp 10000x10000":   hugeWebP,
	} {
		if _, err := Normalize(bg, Avatar, b); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: err = %v, want ErrTooLarge (a decode error means pixels were read)", name, err)
		}
	}
	// A JPEG the stdlib cannot read a header from is unsupported, never passed.
	for name, b := range map[string][]byte{
		"soi only":  {0xFF, 0xD8, 0xFF},
		"sof bogus": {0xFF, 0xD8, 0xFF, 0xC0, 0, 4, 1, 2},
	} {
		if _, err := Normalize(bg, Avatar, b); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRealWebPFixtures(t *testing.T) {
	for name, s := range map[string]string{"lossy": lossyWebPB64, "lossless": losslessWebPB64} {
		src := b64(t, s)
		r := mustNormalize(t, Avatar, src)
		if r.Changed || !bytes.Equal(r.Data, src) || r.ContentType != "image/webp" || r.Ext != ".webp" || r.Width != 16 || r.Height != 8 {
			t.Errorf("%s clean pass-through: %+v", name, r)
		}
		// With an EXIF chunk it must be decoded and re-encoded without it.
		meta := webpWithFlags(src, 0x08, 16, 8, riffChunk("EXIF", []byte(secret)))
		r = mustNormalize(t, Avatar, meta)
		if !r.Changed || r.ContentType == "image/webp" || bytes.Contains(r.Data, []byte(secret)) || r.Width != 16 || r.Height != 8 {
			t.Errorf("%s with EXIF: changed=%v ct=%s", name, r.Changed, r.ContentType)
		}
		decodeDims(t, r)
	}
}

func TestAnimatedWebPUnsupported(t *testing.T) {
	src := webpWithFlags(b64(t, losslessWebPB64), 0x02, 16, 8)
	if _, err := Normalize(bg, Avatar, src); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("animated webp: %v", err)
	}
}

func TestAPNGIsReencodedAsStaticPNG(t *testing.T) {
	src := insertPNGChunk(encPNG(t, quadrant(40, 40, 255)), "acTL", []byte{0, 0, 0, 2, 0, 0, 0, 0})
	r := mustNormalize(t, Avatar, src)
	if !r.Changed || bytes.Contains(r.Data, []byte("acTL")) {
		t.Fatalf("apng chunk survived: changed=%v", r.Changed)
	}
	decodeDims(t, r)
}

func TestMetadataStrippedAndReencoded(t *testing.T) {
	j := encJPEG(t, quadrant(64, 32, 255))
	p := encPNG(t, quadrant(64, 32, 255))
	w := b64(t, losslessWebPB64)
	xmp := append([]byte("http://ns.adobe.com/xap/1.0/\x00"), secret...)
	cases := map[string][]byte{
		"png eXIf":          insertPNGChunk(p, "eXIf", []byte(secret)),
		"png tEXt":          insertPNGChunk(p, "tEXt", []byte("k\x00"+secret)),
		"png zTXt-ish":      insertPNGChunk(p, "iTXt", []byte("k\x00\x00\x00\x00\x00"+secret)),
		"png unknown":       insertPNGChunk(p, "prVt", []byte(secret)),
		"png trailer":       append(append([]byte{}, p...), secret...),
		"jpeg xmp app1":     spliceAfterSOI(j, jpegSegment(0xE1, xmp)),
		"jpeg comment":      spliceAfterSOI(j, jpegSegment(0xFE, []byte(secret))),
		"jpeg app13":        spliceAfterSOI(j, jpegSegment(0xED, []byte(secret))),
		"jpeg trailer":      append(append([]byte{}, j...), secret...),
		"jpeg exif":         spliceAfterSOI(j, jpegSegment(0xE1, append([]byte("Exif\x00\x00"), secret...))),
		"webp exif chunk":   webpWithFlags(w, 0x08, 16, 8, riffChunk("EXIF", []byte(secret))),
		"webp xmp chunk":    webpWithFlags(w, 0x04, 16, 8, riffChunk("XMP ", []byte(secret))),
		"webp hidden chunk": webpWithFlags(w, 0x00, 16, 8, riffChunk("JUNK", []byte(secret))),
		"webp trailer":      append(append([]byte{}, w...), secret...),
	}
	for name, src := range cases {
		r, err := Normalize(bg, Avatar, src)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !r.Changed || bytes.Contains(r.Data, []byte(secret)) {
			t.Errorf("%s: changed=%v, payload present=%v", name, r.Changed, bytes.Contains(r.Data, []byte(secret)))
			continue
		}
		decodeDims(t, r)
		// What we emit must itself be clean: a second pass is a no-op.
		r2 := mustNormalize(t, Avatar, r.Data)
		if r2.Changed || !bytes.Equal(r2.Data, r.Data) {
			t.Errorf("%s: output is not idempotent", name)
		}
	}
}

func TestIdempotentOutputs(t *testing.T) {
	for name, src := range map[string][]byte{
		"jpeg": encJPEG(t, quadrant(900, 500, 255)),
		"png":  encPNG(t, func() *image.NRGBA { i := quadrant(900, 500, 255); i.Pix[3] = 7; return i }()),
	} {
		r1 := mustNormalize(t, Avatar, src)
		r2 := mustNormalize(t, Avatar, r1.Data)
		if !r1.Changed || r2.Changed || !bytes.Equal(r1.Data, r2.Data) {
			t.Errorf("%s: first changed=%v, second changed=%v equal=%v", name, r1.Changed, r2.Changed, bytes.Equal(r1.Data, r2.Data))
		}
	}
}

func TestSixteenBitAndInterlacedPNG(t *testing.T) {
	big := image.NewRGBA64(image.Rect(0, 0, 700, 300))
	for i := range big.Pix {
		big.Pix[i] = 0xff
	}
	r := mustNormalize(t, Avatar, encPNG(t, big))
	if !r.Changed || r.ContentType != "image/jpeg" || r.Width != 512 || r.Height != 219 {
		t.Errorf("16-bit opaque resize: %+v", r.ContentType)
	}
	decodeDims(t, r)
	small := image.NewNRGBA64(image.Rect(0, 0, 40, 20))
	small.SetNRGBA64(3, 3, color.NRGBA64{1, 2, 3, 0x8000})
	src := encPNG(t, small)
	if r := mustNormalize(t, Avatar, src); r.Changed || !bytes.Equal(r.Data, src) {
		t.Error("clean in-bounds 16-bit PNG should pass through")
	}
	adam := b64(t, adam7PNGB64)
	if r := mustNormalize(t, Avatar, adam); r.Changed || r.Width != 16 || r.Height != 8 {
		t.Errorf("interlaced: %+v", r)
	}
	if r := mustNormalize(t, Class(0), append(adam[:len(adam):len(adam)], 0)); !r.Changed {
		t.Error("trailing byte after IEND must force a re-encode")
	}
}

func TestExifOrientationApplied(t *testing.T) {
	base := encJPEG(t, quadrant(64, 32, 255)) // red block at src top-left
	for _, order := range []binary.ByteOrder{binary.BigEndian, binary.LittleEndian} {
		src := spliceAfterSOI(base, exifSegment(6, order))
		r := mustNormalize(t, Avatar, src)
		if !r.Changed || r.ContentType != "image/jpeg" || r.Width != 32 || r.Height != 64 {
			t.Fatalf("%v: %+v", order, r)
		}
		img := decodeDims(t, r)
		// Orientation 6 rotates 90 CW: the top-left block lands top-right.
		if c := color.NRGBAModel.Convert(img.At(28, 4)).(color.NRGBA); c.R < 200 || c.B > 80 {
			t.Errorf("expected red at top-right, got %+v", c)
		}
		if c := color.NRGBAModel.Convert(img.At(4, 4)).(color.NRGBA); c.B < 200 {
			t.Errorf("expected blue at top-left, got %+v", c)
		}
		if bytes.Contains(r.Data, []byte("Exif")) {
			t.Error("output still carries EXIF")
		}
	}
}

// Orientation is only a hint for a re-encode; if it cannot be read the image is
// still re-encoded (unrotated) rather than passed through with its EXIF.
func TestUnreadableOrientationStillReencodes(t *testing.T) {
	bad := jpegSegment(0xE1, append([]byte("Exif\x00\x00"), "MM\x00\x2a\xff\xff\xff\xff"...))
	r := mustNormalize(t, Avatar, spliceAfterSOI(encJPEG(t, quadrant(64, 32, 255)), bad))
	if !r.Changed || r.Width != 64 || r.Height != 32 || bytes.Contains(r.Data, []byte("Exif")) {
		t.Fatalf("%+v", r)
	}
}

func TestExifOrientationHostileInput(t *testing.T) {
	seg := exifSegment(6, binary.BigEndian)
	for i := 0; i <= len(seg); i++ {
		exifOrientation(append([]byte{0xFF, 0xD8}, seg[:i]...))
	}
	bad := append([]byte{}, seg...)
	binary.BigEndian.PutUint32(bad[4+2+6+4:], 0xFFFFFFF0)
	if o := exifOrientation(append([]byte{0xFF, 0xD8}, bad...)); o != 1 {
		t.Errorf("bad offset gave orientation %d", o)
	}
}

func TestPanicsAreRecoveredEverywhere(t *testing.T) {
	src := encPNG(t, quadrant(10, 10, 255))
	t.Cleanup(func() { entryHook, decodeHook = func() {}, func() {} })
	for name, set := range map[string]func(){
		"header": func() { entryHook = func() { panic("boom") } },
		"decode": func() { decodeHook = func() { panic("boom") } },
	} {
		entryHook, decodeHook = func() {}, func() {}
		set()
		if _, err := Normalize(bg, Avatar, src); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "boom") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// The slot must have been released despite the panic.
	entryHook, decodeHook = func() {}, func() {}
	if _, err := Normalize(bg, Avatar, src); err != nil {
		t.Fatal(err)
	}
}

func TestWeightIsMonotoneAndClamped(t *testing.T) {
	cfg := image.Config{Width: 100, Height: 100}
	if a, b := weight(fmtPNG, cfg, 512, 512), weight(fmtPNG, image.Config{Width: 4000, Height: 4000}, 512, 512); a >= b {
		t.Errorf("weights %d !< %d", a, b)
	}
	if w := weight(fmtJPEG, image.Config{Width: 5000, Height: 5000}, 2048, 2048); w != budget {
		t.Errorf("max image should clamp to budget, got %d", w)
	}
}

// TestAllocWithinWeight: the limiter's estimate must cover what a decode really
// allocates, or the 512 MiB budget protects nothing. TotalAlloc is cumulative,
// so this bounds the sum of every allocation, not just the peak.
func TestAllocWithinWeight(t *testing.T) {
	const side = 5000
	var pb bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&pb, quadrant(side, side, 255)); err != nil {
		t.Fatal(err)
	}
	srcs := map[string][]byte{
		"png": pb.Bytes(),
	}
	jpg := encJPEG(t, quadrant(side, side, 255))
	srcs["jpeg"] = jpg
	srcs["jpeg-o6"] = spliceAfterSOI(jpg, exifSegment(6, binary.BigEndian))
	for name, src := range srcs {
		if raceBuild && name == "jpeg" {
			continue // the rotated JPEG covers the JPEG path; saves a minute under -race
		}
		f := sniff(src)
		cfg, err := readConfig(f, src)
		if err != nil {
			t.Fatal(err)
		}
		for cname, class := range map[string]Class{"avatar": Avatar, "banner": Banner, "poster": Poster} {
			if raceBuild && class != Banner {
				continue
			}
			bw, bh, _ := bound(class)
			w := weight(f, cfg, bw, bh)
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			if _, err := Normalize(bg, class, src); err != nil {
				t.Fatal(err)
			}
			runtime.ReadMemStats(&after)
			got := int64(after.TotalAlloc - before.TotalAlloc)
			t.Logf("%s/%s: allocated %d MiB, weight %d MiB", name, cname, got>>20, w>>20)
			if float64(got) > float64(w)*allocSlack {
				t.Errorf("%s/%s: allocated %d > slack x weight %d", name, cname, got, w)
			}
		}
	}
}

// Resize and rotate together: the shrink happens first, so the target must be
// computed on the ROTATED axes.
func TestExifRotateAndResize(t *testing.T) {
	src := spliceAfterSOI(encJPEG(t, quadrant(1200, 600, 255)), exifSegment(6, binary.BigEndian))
	r := mustNormalize(t, Avatar, src)
	if r.Width != 256 || r.Height != 512 {
		t.Fatalf("got %dx%d, want 256x512", r.Width, r.Height)
	}
	img := decodeDims(t, r)
	if c := color.NRGBAModel.Convert(img.At(250, 10)).(color.NRGBA); c.R < 200 {
		t.Errorf("red block should be top-right, got %+v", c)
	}
}
