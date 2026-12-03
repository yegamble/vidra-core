package imagenorm

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"math/rand"
	"testing"
)

// quadrant paints a w x h image blue with a red block in the top-left, so any
// rotation or flip leaves the red block in a position the tests can predict.
func quadrant(w, h int, alpha uint8) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	bw, bh := w/4, h/4
	red, blue := []byte{255, 0, 0, alpha}, []byte{0, 0, 255, alpha}
	// Two template rows (with and without the red block), then bulk copies: the
	// large allocation tests would otherwise spend their time in this loop under -race.
	rows := [2][]byte{make([]byte, w*4), make([]byte, w*4)}
	for x := 0; x < w; x++ {
		copy(rows[0][x*4:], blue)
		if x < bw {
			copy(rows[1][x*4:], red)
		} else {
			copy(rows[1][x*4:], blue)
		}
	}
	for y := 0; y < h; y++ {
		if y < bh {
			copy(img.Pix[y*img.Stride:], rows[1])
		} else {
			copy(img.Pix[y*img.Stride:], rows[0])
		}
	}
	return img
}

func encJPEG(t testing.TB, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func encPNG(t testing.TB, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func pngChunk(typ string, data []byte) []byte {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
	b.WriteString(typ)
	b.Write(data)
	crc := crc32.NewIEEE()
	crc.Write([]byte(typ))
	crc.Write(data)
	_ = binary.Write(&b, binary.BigEndian, crc.Sum32())
	return b.Bytes()
}

// forgedPNG is a signature plus an IHDR claiming w x h and nothing else: the
// shape of a decompression-bomb header.
func forgedPNG(w, h uint32) []byte {
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = 8, 2
	return append([]byte("\x89PNG\r\n\x1a\n"), pngChunk("IHDR", ihdr)...)
}

// exifSegment builds an APP1 EXIF segment carrying only an Orientation tag.
func exifSegment(o uint16, order binary.ByteOrder) []byte {
	tiff := make([]byte, 8)
	if order == binary.BigEndian {
		copy(tiff, "MM")
	} else {
		copy(tiff, "II")
	}
	order.PutUint16(tiff[2:], 42)
	order.PutUint32(tiff[4:], 8)
	ifd := make([]byte, 2+12+4)
	order.PutUint16(ifd[0:], 1)
	order.PutUint16(ifd[2:], 0x0112)
	order.PutUint16(ifd[4:], 3)
	order.PutUint32(ifd[6:], 1)
	order.PutUint16(ifd[10:], o)
	payload := append([]byte("Exif\x00\x00"), append(tiff, ifd...)...)
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(payload)+2))
	return append(seg, payload...)
}

// spliceAfterSOI inserts seg right after the JPEG SOI marker.
func spliceAfterSOI(jpg, seg []byte) []byte {
	out := append([]byte{}, jpg[:2]...)
	out = append(out, seg...)
	return append(out, jpg[2:]...)
}

// Real encoder output (cwebp 1.x, 16x8 red-to-blue gradient, ImageMagick for the
// Adam7 PNG), committed as literals so no binary fixtures live in the tree.
const (
	lossyWebPB64    = "UklGRkwAAABXRUJQVlA4IEAAAADQAQCdASoQAAgAAsBMJagCdGuA/gAGwAD+8i2f419PN/StLg7/qb9frp/pJ+gSEdh//SsfvBf/BMKf8TCjy8AA"
	losslessWebPB64 = "UklGRkgAAABXRUJQVlA4TDsAAAAvD8ABAD8AEIT/bRMCgRQO0wKBxJ/xXJ5/gkmaajtGB+cDTEOykkIKKaSQQgop5P+xDhH9z+dYhqZIAgA="
	adam7PNGB64     = "iVBORw0KGgoAAAANSUhEUgAAABAAAAAICAIAAAEIE9hWAAAARklEQVQY02P8z8DAwMDACKVyGSYxwABUjAGLzDYGTwZsgFGF4TZ2if8M2AHLdhxG4ZTAbcdtBhUGUgBOK6imgZGB4T9JGgD2jw8RRpj89wAAAABJRU5ErkJggg=="
)

const secret = "SECRETPAYLOAD-4711"

func b64(t testing.TB, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// insertPNGChunk puts a chunk right before the first IDAT.
func insertPNGChunk(png []byte, typ string, data []byte) []byte {
	i := bytes.Index(png, []byte("IDAT")) - 4
	return append(append(append([]byte{}, png[:i]...), pngChunk(typ, data)...), png[i:]...)
}

func jpegSegment(marker byte, payload []byte) []byte {
	seg := []byte{0xFF, marker, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(payload)+2))
	return append(seg, payload...)
}

func riffChunk(fourcc string, data []byte) []byte {
	b := append([]byte(fourcc), 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(data)))
	b = append(b, data...)
	if len(data)%2 == 1 {
		b = append(b, 0)
	}
	return b
}

func riffWrap(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c...)
	}
	b := append([]byte("RIFF\x00\x00\x00\x00"), body...)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(body)))
	return b
}

// webpWithFlags wraps a simple WebP's bitstream chunk in a VP8X container.
func webpWithFlags(simple []byte, flags byte, w, h int, extra ...[]byte) []byte {
	vp8x := make([]byte, 10)
	vp8x[0] = flags
	vp8x[4], vp8x[5], vp8x[6] = byte(w-1), byte((w-1)>>8), byte((w-1)>>16)
	vp8x[7], vp8x[8], vp8x[9] = byte(h-1), byte((h-1)>>8), byte((h-1)>>16)
	chunks := append([][]byte{riffChunk("VP8X", vp8x)}, extra...)
	return riffWrap(append(chunks, simple[12:])...)
}

// rawPNG assembles a PNG from raw sample bytes. The Go encoder writes neither
// Adam7 nor 16-bit gray+alpha, and a compressible gradient hides output-side
// cost, so the allocation tests build their noisy fixtures by hand.
func rawPNG(w, h int, colorType, depth byte, bpp int, interlaced bool, trns []byte, sample func(x, y int) []byte) []byte {
	var raw bytes.Buffer
	pass := func(x0, y0, dx, dy int) {
		for y := y0; y < h; y += dy {
			if x0 >= w {
				return
			}
			raw.WriteByte(0)
			for x := x0; x < w; x += dx {
				raw.Write(sample(x, y)[:bpp])
			}
		}
	}
	if interlaced {
		for _, p := range [][4]int{{0, 0, 8, 8}, {4, 0, 8, 8}, {0, 4, 4, 8}, {2, 0, 4, 4}, {0, 2, 2, 4}, {1, 0, 2, 2}, {0, 1, 1, 2}} {
			pass(p[0], p[1], p[2], p[3])
		}
	} else {
		pass(0, 0, 1, 1)
	}
	var z bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&z, zlib.NoCompression)
	zw.Write(raw.Bytes())
	zw.Close()
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], uint32(w))
	binary.BigEndian.PutUint32(ihdr[4:], uint32(h))
	ihdr[8], ihdr[9] = depth, colorType
	if interlaced {
		ihdr[12] = 1
	}
	out := append([]byte("\x89PNG\r\n\x1a\n"), pngChunk("IHDR", ihdr)...)
	if trns != nil {
		out = append(out, pngChunk("tRNS", trns)...)
	}
	out = append(out, pngChunk("IDAT", z.Bytes())...)
	return append(out, pngChunk("IEND", nil)...)
}

// noiseSample returns random bytes per pixel; alphaAt >= 0 forces the 16-bit
// alpha at that offset to be non-opaque.
func noiseSample(seed int64, bpp, alphaAt int) func(x, y int) []byte {
	r := rand.New(rand.NewSource(seed))
	buf := make([]byte, bpp)
	return func(x, y int) []byte {
		r.Read(buf)
		if alphaAt >= 0 && buf[alphaAt] == 0xff && buf[alphaAt+1] == 0xff {
			buf[alphaAt+1] = 0xfe
		}
		return buf
	}
}
