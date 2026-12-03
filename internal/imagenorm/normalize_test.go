package imagenorm

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand"
	"os"
	"strings"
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
		{Poster, 3840, 2160, 1920, 1080},
		{Poster, 1080, 1920, 1080, 1920},
		{Poster, 2160, 3840, 1080, 1920},
		{Cover, 2561, 1440, 1920, 1080},
	}
	for _, c := range cases {
		r := mustNormalize(t, c.class, encPNG(t, quadrant(c.w, c.h, 255)))
		if r.Width != c.ew || r.Height != c.eh {
			t.Errorf("class %d %dx%d -> %dx%d, want %dx%d", c.class, c.w, c.h, r.Width, r.Height, c.ew, c.eh)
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

func TestAnimatedWebPUnsupported(t *testing.T) {
	src := webpWithFlags(b64(t, losslessWebPB64), 0x02, 16, 8)
	if _, err := Normalize(bg, Avatar, src); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("animated webp: %v", err)
	}
}

func TestExifOrientationApplied(t *testing.T) {
	base := encJPEG(t, quadrant(64, 32, 255)) // red block at src top-left
	for _, order := range []binary.ByteOrder{binary.BigEndian, binary.LittleEndian} {
		src := spliceAfterSOI(base, exifSegment(6, order))
		r := mustNormalize(t, Avatar, src)
		if r.ContentType != "image/jpeg" || r.Width != 32 || r.Height != 64 {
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
		if _, err := Normalize(bg, Avatar, src); !errors.Is(err, ErrUnsupported) || strings.Contains(err.Error(), "boom") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// The slot must have been released despite the panic.
	entryHook, decodeHook = func() {}, func() {}
	if _, err := Normalize(bg, Avatar, src); err != nil {
		t.Fatal(err)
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

func TestZeroDimensionHeaderIsUnsupported(t *testing.T) {
	if _, err := Normalize(bg, Avatar, forgedPNG(0, 0)); !errors.Is(err, ErrUnsupported) || errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

// Every accepted image is decoded and re-encoded: a within-bound input never
// comes back as the caller's bytes, and the output is smaller than the pixels.
func TestInBoundsIsStillReencoded(t *testing.T) {
	for name, src := range map[string][]byte{
		"png":  encPNG(t, quadrant(100, 50, 255)),
		"jpeg": encJPEG(t, quadrant(100, 50, 255)),
	} {
		r := mustNormalize(t, Avatar, src)
		if r.Width != 100 || r.Height != 50 || r.ContentType != "image/jpeg" || r.Ext != ".jpg" {
			t.Errorf("%s: %+v", name, r)
		}
		decodeDims(t, r)
	}
}

func TestRealWebPFixtures(t *testing.T) {
	for name, s := range map[string]string{"lossy": lossyWebPB64, "lossless": losslessWebPB64} {
		src := b64(t, s)
		r := mustNormalize(t, Avatar, src)
		if r.ContentType == "image/webp" || r.Width != 16 || r.Height != 8 {
			t.Errorf("%s: %+v", name, r.ContentType)
		}
		decodeDims(t, r)
		meta := webpWithFlags(src, 0x08, 16, 8, riffChunk("EXIF", []byte(secret)))
		r = mustNormalize(t, Avatar, meta)
		if bytes.Contains(r.Data, []byte(secret)) || r.Width != 16 || r.Height != 8 {
			t.Errorf("%s with EXIF kept the payload", name)
		}
		decodeDims(t, r)
	}
}

func TestAPNGIsStaticPNG(t *testing.T) {
	src := insertPNGChunk(encPNG(t, quadrant(40, 40, 255)), "acTL", []byte{0, 0, 0, 2, 0, 0, 0, 0})
	r := mustNormalize(t, Avatar, src)
	if bytes.Contains(r.Data, []byte("acTL")) {
		t.Fatal("animation chunk survived")
	}
	decodeDims(t, r)
}

// Metadata and non-image bytes do not survive, wherever the carrier hides them.
func TestHostileCarriers(t *testing.T) {
	j := encJPEG(t, quadrant(64, 32, 255))
	p := encPNG(t, quadrant(64, 32, 255))
	w := b64(t, losslessWebPB64)
	lossy := b64(t, lossyWebPB64)
	big := bytes.Repeat([]byte(secret), 3000)
	xmp := append([]byte("http://ns.adobe.com/xap/1.0/\x00"), secret...)
	beforeEOI := append(append(append([]byte{}, j[:len(j)-2]...), secret...), 0xFF, 0xD9)
	cases := map[string][]byte{
		"png eXIf":        insertPNGChunk(p, "eXIf", []byte(secret)),
		"png tEXt":        insertPNGChunk(p, "tEXt", []byte("k\x00"+secret)),
		"png iTXt":        insertPNGChunk(p, "iTXt", []byte("k\x00\x00\x00\x00\x00"+secret)),
		"png unknown":     insertPNGChunk(p, "prVt", []byte(secret)),
		"png big iCCP":    insertPNGChunk(p, "iCCP", append([]byte("p\x00\x00"), bytes.Repeat([]byte(secret), 50000)...)),
		"png trailer":     append(append([]byte{}, p...), secret...),
		"jpeg xmp":        spliceAfterSOI(j, jpegSegment(0xE1, xmp)),
		"jpeg comment":    spliceAfterSOI(j, jpegSegment(0xFE, []byte(secret))),
		"jpeg app13":      spliceAfterSOI(j, jpegSegment(0xED, []byte(secret))),
		"jpeg exif":       spliceAfterSOI(j, jpegSegment(0xE1, append([]byte("Exif\x00\x00"), secret...))),
		"jpeg big app0":   spliceAfterSOI(j, jpegSegment(0xE0, big)),
		"jpeg big app2":   spliceAfterSOI(j, jpegSegment(0xE2, big)),
		"jpeg trailer":    append(append([]byte{}, j...), secret...),
		"jpeg before EOI": beforeEOI,
		"webp exif":       webpWithFlags(w, 0x08, 16, 8, riffChunk("EXIF", []byte(secret))),
		"webp xmp":        webpWithFlags(w, 0x04, 16, 8, riffChunk("XMP ", []byte(secret))),
		"webp big iccp":   webpWithFlags(lossy, 0x20, 16, 8, riffChunk("ICCP", big)),
		"webp junk":       webpWithFlags(w, 0x00, 16, 8, riffChunk("JUNK", []byte(secret))),
		"webp after img":  riffWrap(w[12:], riffChunk("JUNK", big)),
		"webp trailer":    append(append([]byte{}, w...), secret...),
	}
	for name, src := range cases {
		r, err := Normalize(bg, Avatar, src)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if bytes.Contains(r.Data, []byte(secret)) {
			t.Errorf("%s: payload survived", name)
		}
		if max := outputBound(r); len(r.Data) > max {
			t.Errorf("%s: output %d B exceeds the %d B pixel-derived bound", name, len(r.Data), max)
		}
		decodeDims(t, r)
	}
}

// Not byte-idempotent (a JPEG is recompressed), but the output is a valid input
// of the same shape.
func TestOutputIsAValidInput(t *testing.T) {
	a := quadrant(900, 500, 255)
	b := quadrant(900, 500, 255)
	b.Pix[3] = 7
	for name, src := range map[string][]byte{"jpeg": encJPEG(t, a), "png": encPNG(t, b)} {
		r1 := mustNormalize(t, Avatar, src)
		r2 := mustNormalize(t, Avatar, r1.Data)
		if r2.Width != r1.Width || r2.Height != r1.Height || r2.ContentType != r1.ContentType {
			t.Errorf("%s: %+v then %+v", name, r1.ContentType, r2.ContentType)
		}
		decodeDims(t, r2)
	}
}

func TestSixteenBitAndInterlacedPNG(t *testing.T) {
	big := image.NewRGBA64(image.Rect(0, 0, 700, 300))
	for i := range big.Pix {
		big.Pix[i] = 0xff
	}
	r := mustNormalize(t, Avatar, encPNG(t, big))
	if r.ContentType != "image/jpeg" || r.Width != 512 || r.Height != 219 {
		t.Errorf("16-bit opaque resize: %+v", r.ContentType)
	}
	small := image.NewNRGBA64(image.Rect(0, 0, 40, 20))
	small.SetNRGBA64(3, 3, color.NRGBA64{1, 2, 3, 0x8000})
	if r := mustNormalize(t, Avatar, encPNG(t, small)); r.ContentType != "image/png" || r.Width != 40 {
		t.Errorf("16-bit alpha: %+v", r.ContentType)
	}
	if r := mustNormalize(t, Avatar, b64(t, adam7PNGB64)); r.Width != 16 || r.Height != 8 {
		t.Errorf("interlaced: %+v", r)
	}
}

func TestUnreadableOrientationStillDecodes(t *testing.T) {
	bad := jpegSegment(0xE1, append([]byte("Exif\x00\x00"), "MM\x00\x2a\xff\xff\xff\xff"...))
	r := mustNormalize(t, Avatar, spliceAfterSOI(encJPEG(t, quadrant(64, 32, 255)), bad))
	if r.Width != 64 || r.Height != 32 || bytes.Contains(r.Data, []byte("Exif")) {
		t.Fatalf("%+v", r)
	}
}

// tinySem installs a limiter of exactly n bytes.
func tinySem(t *testing.T, n int64) *semaphore.Weighted {
	t.Helper()
	ob, osem := budget, slots
	budget, slots = n, semaphore.NewWeighted(n)
	t.Cleanup(func() { budget, slots = ob, osem })
	return slots
}

func weightOf(t *testing.T, class Class, src []byte) int64 {
	t.Helper()
	cfg, err := readConfig(sniff(src), src)
	if err != nil {
		t.Fatal(err)
	}
	bw, bh, _ := bound(class)
	return weight(sniff(src), src, cfg, bw, bh)
}

func TestBudgetBlocksSecondDecodeUntilRelease(t *testing.T) {
	src := encPNG(t, quadrant(10, 10, 255))
	sem := tinySem(t, weightOf(t, Avatar, src))
	if err := sem.Acquire(bg, budget); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := Normalize(bg, Avatar, src); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("decode ran while the budget was exhausted: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	sem.Release(budget)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("decode never resumed after release")
	}
}

func TestBudgetCancelledCtxIsBusy(t *testing.T) {
	src := encPNG(t, quadrant(10, 10, 255))
	sem := tinySem(t, weightOf(t, Avatar, src))
	ctx, cancel := context.WithCancel(bg)
	cancel()
	// Already cancelled: the caller's own cancellation, not "busy".
	if _, err := Normalize(ctx, Avatar, src); !errors.Is(err, context.Canceled) || errors.Is(err, ErrBusy) {
		t.Fatalf("pre-cancelled: %v", err)
	}
	_ = sem.Acquire(bg, budget)
	ctx, cancel = context.WithTimeout(bg, 50*time.Millisecond)
	defer cancel()
	if _, err := Normalize(ctx, Avatar, src); !errors.Is(err, ErrBusy) {
		t.Fatalf("timed out waiting: %v", err)
	}
	sem.Release(budget)
}

// A weight above the WHOLE budget is refused, never clamped into admission:
// clamping let a job through whose real cost was about twice the budget.
func TestOverBudgetIsTooLargeNotClamped(t *testing.T) {
	src := encPNG(t, quadrant(100, 100, 255))
	tinySem(t, weightOf(t, Avatar, src)-1)
	if _, err := Normalize(bg, Avatar, src); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

// Ordinary maximum inputs fit the default budget as every class; the exotic
// shapes whose decode alone approaches it are refused.
func TestWeightAtTwentyFiveMegapixels(t *testing.T) {
	cfg := image.Config{Width: 5000, Height: 5000}
	load := func(name string) []byte {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, c := range []Class{Avatar, Banner, Poster, Cover, Logo} {
		bw, bh, _ := bound(c)
		for name, src := range map[string][]byte{
			"baseline jpeg": encJPEG(t, quadrant(64, 64, 255)),
			"8-bit png":     encPNG(t, quadrant(64, 64, 255)),
		} {
			if w := weight(sniff(src), src, cfg, bw, bh); w > budget {
				t.Errorf("class %d %s: weight %d MiB exceeds budget", c, name, w>>20)
			}
		}
		for _, name := range []string{"prog_cmyk.jpg", "rgba16_adam7.png"} {
			src := load(name)
			c2, _ := readConfig(sniff(src), src)
			c2.Width, c2.Height = 5000, 5000
			if w := weight(sniff(src), src, c2, bw, bh); w <= budget {
				t.Errorf("class %d %s: 25 MP weight %d MiB should be refused", c, name, w>>20)
			}
		}
	}
}

// outputBound is a true upper bound on the encoded size of an image, derived
// from its pixels alone. PNG: 4 B/px raw, one filter byte per row, deflate
// stored-block framing (5 B per 16 KiB), plus 1 KiB of chunks. JPEG: at q85 each
// of 3 components costs at most 2 B per pixel of the MCU-padded (16x16) frame,
// plus 2 KiB of tables and headers. The real figures are far lower; the point is
// that size follows pixels, never the input size.
func outputBound(r Result) int {
	w, h := r.Width, r.Height
	if r.ContentType == "image/png" {
		return 4*w*h + h + 5*(4*w*h/16384+1) + 1024
	}
	return 6*((w+15)&^15)*((h+15)&^15) + 2048
}

// scanSOS is a minimal SOS segment (1 component, spectral band 1..5) with no
// entropy data after it.
var scanSOS = []byte{0xFF, 0xDA, 0, 8, 1, 1, 0, 1, 5, 0}

func withScans(t *testing.T, jpg []byte, n int) []byte {
	t.Helper()
	out := append([]byte{}, jpg[:len(jpg)-2]...)
	for i := 0; i < n; i++ {
		out = append(out, scanSOS...)
	}
	return append(out, 0xFF, 0xD9)
}

// Decode time scales with the number of scans, not pixels, and the decoder
// cannot be interrupted: a scan count over the cap is refused up front, in time
// linear in the file size.
func TestJPEGScanCapRefusedFast(t *testing.T) {
	prog, err := os.ReadFile("testdata/prog_444.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if i := inspectJPEG(prog); !i.ok || i.scans < 2 || i.scans > maxScans {
		t.Fatalf("a normal progressive file must be under the cap: %+v", i)
	}
	r := mustNormalize(t, Avatar, prog)
	decodeDims(t, r)
	for _, n := range []int{maxScans + 1, 50000} {
		src := withScans(t, prog, n)
		start := time.Now()
		_, err := Normalize(bg, Avatar, src)
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("%d extra scans: err = %v", n, err)
		}
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Errorf("%d extra scans took %v to refuse", n, d)
		}
	}
}

func TestJPEGWalkFailsClosed(t *testing.T) {
	prog, _ := os.ReadFile("testdata/prog_444.jpg")
	for name, b := range map[string][]byte{
		"truncated":       prog[:len(prog)/2],
		"junk in header":  append(append([]byte{}, prog[:2]...), append([]byte{0x12, 0x34}, prog[2:]...)...),
		"no EOI":          prog[:len(prog)-2],
		"segment overrun": append(append([]byte{}, prog[:2]...), 0xFF, 0xE1, 0xFF, 0xFF, 1, 2),
	} {
		if inspectJPEG(b).ok {
			t.Errorf("%s: walk accepted an unparseable stream", name)
		}
	}
}

func TestInputSizeCap(t *testing.T) {
	old := maxInputBytes
	maxInputBytes = 100
	t.Cleanup(func() { maxInputBytes = old })
	if _, err := Normalize(bg, Avatar, encPNG(t, quadrant(100, 100, 255))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

// Errors reach logs and, through careless callers, clients: no budget figures,
// dimensions, decoder messages or panic values in them.
func TestErrorStringsAreBare(t *testing.T) {
	small := encPNG(t, quadrant(100, 100, 255))
	tinySem(t, weightOf(t, Avatar, small)-1)
	_, over := Normalize(bg, Avatar, small)
	_, huge := Normalize(bg, Avatar, forgedPNG(20000, 20000))
	_, bad := Normalize(bg, Avatar, small[:len(small)/2])
	for name, err := range map[string]error{"over budget": over, "dimensions": huge, "truncated": bad} {
		if err == nil || strings.ContainsAny(err.Error(), "0123456789") || strings.Contains(err.Error(), "EOF") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestJPEGInspect(t *testing.T) {
	base, _ := os.ReadFile("testdata/base_444.jpg")
	prog, _ := os.ReadFile("testdata/prog_444.jpg")
	rgb, _ := os.ReadFile("testdata/rgb2000.jpg")
	if i := inspectJPEG(base); !i.ok || !i.baseline || i.ncomp != 3 || i.scans != 1 || !i.jfif {
		t.Errorf("baseline: %+v", i)
	}
	if i := inspectJPEG(prog); !i.ok || i.baseline || i.ncomp != 3 || i.scans < 2 {
		t.Errorf("progressive: %+v", i)
	}
	if i := inspectJPEG(rgb); !i.ok || i.jfif {
		t.Errorf("RGB-encoded: %+v", i)
	}
	// The decoder's JFIF flag follows the LAST APP0, so a later marker undoes it.
	if i := inspectJPEG(lateAdobe(base)); !i.ok || i.jfif {
		t.Errorf("late Adobe, no APP0: %+v", i)
	}
	late := append(append([]byte{}, base[:len(base)-2]...), jpegSegment(0xE0, []byte("XXXXXXXX"))...)
	if i := inspectJPEG(append(late, 0xFF, 0xD9)); !i.ok || i.jfif {
		t.Errorf("later non-JFIF APP0 must clear the JFIF proof: %+v", i)
	}
}

// A sequential frame must scan each component exactly once; repeated scans
// multiply decode time without adding pixels.
func TestSequentialRepeatedScansRefused(t *testing.T) {
	base, _ := os.ReadFile("testdata/base_444.jpg")
	start := time.Now()
	if _, err := Normalize(bg, Avatar, repeatScan(base)); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Errorf("took %v to refuse", d)
	}
}

// The walk's RGB judgement must equal what the decoder actually does with the
// whole stream, including markers that arrive after the first scan.
func TestJPEGRGBJudgementMatchesDecoder(t *testing.T) {
	var files [][]byte
	for _, n := range []string{"base_444.jpg", "prog_444.jpg", "prog_420.jpg", "rgb2000.jpg", "rgb2000p.jpg"} {
		b, err := os.ReadFile("testdata/" + n)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, b, lateAdobe(b))
	}
	files = append(files, encJPEG(t, quadrant(64, 32, 255)))
	for i, b := range files {
		img, err := jpeg.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		_, isRGBA := img.(*image.RGBA)
		if info := inspectJPEG(b); !info.ok || info.rgb != isRGBA {
			t.Errorf("file %d: walk says rgb=%v, decoder produced %T", i, info.rgb, img)
		}
	}
}

// The decoder skips chunks it does not recognise, so the lossless data (main
// image or alpha) can sit behind any of them. The term may be dropped only when
// a complete walk of every chunk proves neither VP8L nor ALPH is present.
func TestWebPGroupTermTable(t *testing.T) {
	lossless := b64(t, losslessWebPB64)[12:]
	lossy := b64(t, lossyWebPB64)[12:]
	vp8x := func(flags byte) []byte { v := make([]byte, 10); v[0] = flags; return riffChunk("VP8X", v) }
	for name, tc := range map[string]struct {
		src  []byte
		want bool
	}{
		"simple lossy":                 {b64(t, lossyWebPB64), false},
		"simple lossless":              {b64(t, losslessWebPB64), true},
		"unknown chunk first":          {riffWrap(riffChunk("JUNK", []byte("x")), lossless), true},
		"ancillary chunk first":        {riffWrap(riffChunk("ICCP", []byte{1, 2}), lossless), true},
		"VP8X not first":               {riffWrap(riffChunk("JUNK", nil), vp8x(0), lossless), true},
		"lying alpha flag, none there": {riffWrap(vp8x(0x10), lossy), false},
		"alpha chunk, flag clear":      {riffWrap(vp8x(0), riffChunk("ALPH", []byte{1, 0}), lossy), true},
		"alpha chunk behind unknown":   {riffWrap(vp8x(0x10), riffChunk("JUNK", nil), riffChunk("ALPH", []byte{1}), lossy), true},
		"odd padding then lossless":    {riffWrap(riffChunk("JUNK", []byte("abc")), lossless), true},
		"lossy with metadata only":     {riffWrap(vp8x(0x08), riffChunk("EXIF", []byte("abc")), lossy), false},
		"truncated chunk header":       {append(append([]byte{}, b64(t, lossyWebPB64)...), 'J', 'U'), true},
		"chunk overruns the file":      {append([]byte("RIFF\x00\x00\x00\x00WEBPJUNK\xff\xff\xff\x7f"), 1, 2), true},
	} {
		if got := webpNeedsGroupTerm(tc.src); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

// Whatever unknown chunks precede it, a lossless file that still decodes must
// carry the term.
func TestWebPGroupTermSurvivesInsertedChunks(t *testing.T) {
	raw := manyGroupsStream(16, 8, 8, false)
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 300; i++ {
		var chunks [][]byte
		for k := rng.Intn(4); k > 0; k-- {
			cc := []byte{'J', 'U', 'N', 'K'}
			cc[rng.Intn(4)] = byte('A' + rng.Intn(26))
			if s := string(cc); s == "VP8L" || s == "VP8X" || s == "ALPH" || s == "VP8 " {
				continue
			}
			chunks = append(chunks, riffChunk(string(cc), make([]byte, rng.Intn(9))))
		}
		src := riffWrap(append(chunks, riffChunk("VP8L", raw))...)
		if _, err := decode(fmtWebP, src); err == nil && !webpNeedsGroupTerm(src) {
			t.Fatalf("iteration %d: decodable lossless file without the term", i)
		}
	}
}

// The pre-shrink intermediate is premultiplied, so a semi-transparent image must
// come out of the resized path with its colour and alpha intact (within the
// rounding a premultiplied 8-bit step costs).
func TestResizeKeepsSemiTransparentColour(t *testing.T) {
	r := mustNormalize(t, Poster, encPNG(t, quadrant(3000, 1800, 100)))
	if r.ContentType != "image/png" || r.Width != 1920 || r.Height != 1152 {
		t.Fatalf("%s %dx%d", r.ContentType, r.Width, r.Height)
	}
	img := decodeDims(t, r)
	near := func(x, y int, want color.NRGBA) {
		got := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
		d := func(a, b uint8) int { return max(int(a)-int(b), int(b)-int(a)) }
		if d(got.R, want.R) > 4 || d(got.G, want.G) > 4 || d(got.B, want.B) > 4 || d(got.A, want.A) > 1 {
			t.Errorf("(%d,%d) = %+v, want about %+v", x, y, got, want)
		}
	}
	near(20, 20, color.NRGBA{255, 0, 0, 100})    // the red block
	near(1440, 800, color.NRGBA{0, 0, 255, 100}) // the blue field
}
