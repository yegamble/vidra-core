package imagenorm

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"os"
	"testing"

	"golang.org/x/sync/semaphore"
)

// FuzzExifOrientation only has to not panic and keep orientation in 1..8.
func FuzzExifOrientation(f *testing.F) {
	be := exifSegment(6, binary.BigEndian)
	le := exifSegment(8, binary.LittleEndian)
	f.Add(append([]byte{0xFF, 0xD8}, be...))
	f.Add(append([]byte{0xFF, 0xD8}, le...))
	f.Add(append([]byte{0xFF, 0xD8}, be[:len(be)/2]...))
	f.Add([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0xFF, 0xFF, 'E', 'x', 'i', 'f', 0, 0, 'M', 'M'})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		if o := exifOrientation(b); o < 1 || o > 8 {
			t.Fatalf("orientation %d out of range", o)
		}
	})
}

// FuzzNormalize: no panic, and any success decodes to the reported size inside
// the class bound. A small budget keeps hostile headers from allocating much.
func FuzzNormalize(f *testing.F) {
	ob, osem := budget, slots
	budget, slots = 64<<20, semaphore.NewWeighted(64<<20)
	f.Cleanup(func() { budget, slots = ob, osem })

	j := encJPEG(f, quadrant(40, 24, 255))
	f.Add(j, uint8(0))
	f.Add(spliceAfterSOI(j, exifSegment(6, binary.BigEndian)), uint8(0))
	f.Add(encPNG(f, quadrant(700, 20, 255)), uint8(2))
	f.Add(encPNG(f, quadrant(30, 30, 100)), uint8(1))
	f.Add(b64(f, lossyWebPB64), uint8(3))
	f.Add(b64(f, losslessWebPB64), uint8(4))
	f.Add(b64(f, adam7PNGB64), uint8(0))
	f.Add(forgedPNG(20000, 20000), uint8(0))
	// Small seeds for the decoder paths the heavy fixtures cover (progressive CMYK,
	// 16-bit Adam7, progressive RGB, 4:1:0), so the fuzzer can mutate them.
	for i, n := range []string{"seed_prog_cmyk.jpg", "seed_rgb16_adam7.png", "seed_prog_rgb.jpg", "seed_410.jpg", "rgb2000p.jpg"} {
		if b, err := os.ReadFile("testdata/" + n); err == nil && len(b) <= 1<<16 {
			f.Add(b, uint8(i))
		}
	}
	f.Fuzz(func(t *testing.T, data []byte, c uint8) {
		if len(data) > 1<<16 {
			return
		}
		class := Class(c % 5)
		r, err := Normalize(context.Background(), class, data)
		if err != nil {
			return
		}
		img, _, err := image.Decode(bytes.NewReader(r.Data))
		if err != nil {
			t.Fatalf("output does not decode: %v", err)
		}
		bw, bh, _ := bound(class)
		if img.Bounds().Dx() != r.Width || img.Bounds().Dy() != r.Height || r.Width > bw || r.Height > bh {
			t.Fatalf("got %dx%d (decoded %v) for bound %dx%d", r.Width, r.Height, img.Bounds(), bw, bh)
		}
	})
}
