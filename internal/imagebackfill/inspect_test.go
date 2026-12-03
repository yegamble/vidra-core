package imagebackfill

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

func testImage(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 7), uint8(y * 5), uint8(x ^ y), 255})
		}
	}
	return img
}

func jpegBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, testImage(w, h), &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, testImage(w, h)); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// withExifJPEG splices an APP1 segment (what a camera's GPS block lives in)
// right after SOI.
func withExifJPEG(src []byte) []byte {
	app1 := []byte{0xFF, 0xE1, 0x00, 0x08, 'E', 'x', 'i', 'f', 0, 0}
	return append(append(append([]byte{}, src[:2]...), app1...), src[2:]...)
}

// withTextPNG splices a tEXt chunk after IHDR (8 sig + 25 IHDR bytes).
func withTextPNG(src []byte) []byte {
	chunk := []byte{0, 0, 0, 2, 't', 'E', 'X', 't', 'a', 'b', 0, 0, 0, 0}
	return append(append(append([]byte{}, src[:33]...), chunk...), src[33:]...)
}

func TestInspectRecognisesTheEncodersOwnOutput(t *testing.T) {
	for name, tc := range map[string]struct {
		data   []byte
		format string
	}{"jpeg": {jpegBytes(t, 40, 30), "jpeg"}, "png": {pngBytes(t, 40, 30), "png"}} {
		s, err := inspect(bytes.NewReader(tc.data))
		if err != nil || s.format != tc.format || !s.clean || s.w != 40 || s.h != 30 || s.size != int64(len(tc.data)) || len(s.sha) != 64 {
			t.Errorf("%s: %+v, %v", name, s, err)
		}
	}
}

func TestInspectFlagsMetadataAndTrailingBytes(t *testing.T) {
	j, p := jpegBytes(t, 20, 20), pngBytes(t, 20, 20)
	for name, data := range map[string][]byte{
		"jpeg exif":     withExifJPEG(j),
		"jpeg trailing": append(append([]byte{}, j...), 'x'),
		"png text":      withTextPNG(p),
		"png trailing":  append(append([]byte{}, p...), 'x'),
		"truncated":     j[:len(j)/2],
		"not an image":  []byte("<html>"),
	} {
		s, err := inspect(bytes.NewReader(data))
		if err != nil || s.clean || s.size != int64(len(data)) {
			t.Errorf("%s: %+v, %v", name, s, err)
		}
	}
	if s, _ := inspect(bytes.NewReader(withExifJPEG(j))); s.w != 20 || s.h != 20 {
		t.Errorf("dimensions still read past metadata: %+v", s)
	}
}
