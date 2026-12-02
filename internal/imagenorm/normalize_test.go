package imagenorm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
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

func TestForgedHugeHeaderRejectedBeforeDecode(t *testing.T) {
	for name, b := range map[string][]byte{
		"png 20000x20000":    forgedPNG(20000, 20000),
		"png side 8193":      forgedPNG(8193, 10),
		"png 5001x5001 area": forgedPNG(5001, 5001),
	} {
		if _, err := Normalize(bg, Avatar, b); !errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: err = %v, want ErrTooLarge (a decode error means the pixels were read)", name, err)
		}
	}
	// JPEG: SOI + SOF0 only, claiming 30000x30000.
	sof := []byte{0xFF, 0xD8, 0xFF, 0xC0, 0, 17, 8, 0x75, 0x30, 0x75, 0x30, 3, 1, 0x22, 0, 2, 0x11, 1, 3, 0x11, 1}
	if _, err := Normalize(bg, Avatar, sof); !errors.Is(err, ErrTooLarge) {
		t.Errorf("jpeg forged: %v", err)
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

func TestStaticWebPPassThrough(t *testing.T) {
	// 1x1 lossless WebP, the smallest widely published fixture.
	src, _ := base64.StdEncoding.DecodeString("UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA==")
	r := mustNormalize(t, Avatar, src)
	if r.Changed || r.ContentType != "image/webp" || r.Ext != ".webp" || r.Width != 1 || r.Height != 1 {
		t.Errorf("webp: %+v", r)
	}
}

// animatedWebP: RIFF + VP8X with the animation flag and a w x h canvas.
func animatedWebP(w, h int) []byte {
	b := []byte("RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00")
	b = append(b, 0x02, 0, 0, 0)
	b = append(b, byte(w-1), byte((w-1)>>8), byte((w-1)>>16), byte(h-1), byte((h-1)>>8), byte((h-1)>>16))
	return append(b, "ANIM\x06\x00\x00\x00\x00\x00\x00\x00\x00\x00"...)
}

func TestAnimatedWebPPassThrough(t *testing.T) {
	src := animatedWebP(3000, 2000)
	r := mustNormalize(t, Avatar, src)
	if r.Changed || !bytes.Equal(r.Data, src) || r.Width != 3000 || r.Height != 2000 || r.ContentType != "image/webp" {
		t.Errorf("animated webp: %+v", r)
	}
	if _, err := Normalize(bg, Avatar, animatedWebP(9000, 10)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("animated webp limits must still apply: %v", err)
	}
}

// apng inserts an acTL chunk before IDAT (or after it, if late).
func apng(t *testing.T, w, h int, late bool) []byte {
	t.Helper()
	b := encPNG(t, quadrant(w, h, 255))
	i := bytes.Index(b, []byte("IDAT")) - 4
	actl := pngChunk("acTL", []byte{0, 0, 0, 2, 0, 0, 0, 0})
	if late {
		return append(append(append([]byte{}, b[:len(b)-12]...), actl...), b[len(b)-12:]...)
	}
	return append(append(append([]byte{}, b[:i]...), actl...), b[i:]...)
}

func TestAPNGPassThrough(t *testing.T) {
	src := apng(t, 1000, 1000, false)
	r := mustNormalize(t, Avatar, src)
	if r.Changed || !bytes.Equal(r.Data, src) || r.Width != 1000 || r.ContentType != "image/png" {
		t.Errorf("apng should pass through unflattened: changed=%v %dx%d", r.Changed, r.Width, r.Height)
	}
	// acTL after IDAT is not an animation: it is a static image and gets resized.
	if r := mustNormalize(t, Avatar, apng(t, 1000, 1000, true)); !r.Changed || r.Width != 512 {
		t.Errorf("late acTL must not count as animated: %+v", r.Width)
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
		if _, has := exifInfo(r.Data); has || bytes.Contains(r.Data, []byte("Exif")) {
			t.Error("output still carries EXIF")
		}
	}
}

func TestExifWithoutRotationStillStripped(t *testing.T) {
	src := spliceAfterSOI(encJPEG(t, quadrant(64, 32, 255)), exifSegment(1, binary.BigEndian))
	r := mustNormalize(t, Avatar, src)
	if !r.Changed || r.Width != 64 || r.Height != 32 {
		t.Fatalf("%+v", r)
	}
	if _, has := exifInfo(r.Data); has {
		t.Error("EXIF survived")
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

func TestExifInfoHostileInput(t *testing.T) {
	seg := exifSegment(6, binary.BigEndian)
	for i := 0; i <= len(seg); i++ { // every truncation point
		exifInfo(append([]byte{0xFF, 0xD8}, seg[:i]...))
	}
	// IFD offset pointing outside the block, and a huge entry count.
	bad := append([]byte{}, seg...)
	binary.BigEndian.PutUint32(bad[4+2+6+4:], 0xFFFFFFF0)
	if o, _ := exifInfo(append([]byte{0xFF, 0xD8}, bad...)); o != 1 {
		t.Errorf("bad offset gave orientation %d", o)
	}
}

func TestDecoderPanicBecomesUnsupported(t *testing.T) {
	decodeHook = func() { panic("boom") }
	t.Cleanup(func() { decodeHook = func() {} })
	_, err := Normalize(bg, Avatar, encPNG(t, quadrant(10, 10, 255)))
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
	// The slot must have been released despite the panic.
	decodeHook = func() {}
	if _, err := Normalize(bg, Avatar, encPNG(t, quadrant(10, 10, 255))); err != nil {
		t.Fatal(err)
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

func TestWeightEstimate(t *testing.T) {
	cfg := image.Config{Width: 100, Height: 100}
	if w := weight(fmtPNG, cfg); w != 40000 {
		t.Errorf("png = %d", w)
	}
	if w := weight(fmtJPEG, cfg); w != 120000 {
		t.Errorf("jpeg = %d", w)
	}
	cfg.ColorModel = color.NRGBA64Model
	if w := weight(fmtPNG, cfg); w != 80000 {
		t.Errorf("png16 = %d", w)
	}
	if w := weight(fmtJPEG, image.Config{Width: 8000, Height: 3125}); w > budget {
		t.Errorf("weight %d exceeds budget", w)
	}
}

func TestUnknownClass(t *testing.T) {
	if _, err := Normalize(bg, Class(99), nil); err == nil {
		t.Fatal("want error")
	}
}
