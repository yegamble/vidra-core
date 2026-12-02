// Package imagenorm is the single seam that bounds and cleans user-supplied
// images: it sniffs the real format, rejects decompression bombs from the
// header, caps concurrent decode memory, fits the image to its class, strips
// EXIF and re-encodes. Nothing else should decode an upload.
package imagenorm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"

	_ "golang.org/x/image/webp" // registers the WebP decoder (decode only)

	xdraw "golang.org/x/image/draw"
)

// Class selects the size bound an image is fitted into.
type Class int

const (
	Avatar Class = iota
	Banner
	Poster
	Cover
	Logo
)

// Result is the normalised image. Changed=false means Data is the caller's
// original slice, untouched.
type Result struct {
	Data          []byte
	ContentType   string // "image/jpeg" | "image/png" | "image/webp" (pass-through only)
	Ext           string // ".jpg" | ".png" | ".webp"
	Width, Height int    // always the dimensions of Data
	Changed       bool
}

var (
	// ErrUnsupported: not JPEG/PNG/WebP by magic bytes, undecodable, or the decoder panicked.
	ErrUnsupported = errors.New("imagenorm: unsupported or undecodable image")
	// ErrTooLarge: header dimensions exceed the decode budget.
	ErrTooLarge = errors.New("imagenorm: image dimensions too large")
	// ErrBusy: ctx ended while waiting for a decode slot.
	ErrBusy = errors.New("imagenorm: decoder busy")
)

const (
	maxSide   = 8192
	maxPixels = 25_000_000
	jpegQ     = 85
)

// decodeHook runs inside the recovered region; tests use it to inject a panic.
var decodeHook = func() {}

func bound(c Class) (w, h int, ok bool) {
	switch c {
	case Avatar, Logo:
		return 512, 512, true
	case Banner:
		return 2048, 2048, true
	case Poster, Cover:
		return 1280, 720, true
	}
	return 0, 0, false
}

// Normalize fits src into class and strips metadata. See the package doc.
func Normalize(ctx context.Context, class Class, src []byte) (res Result, err error) {
	bw, bh, ok := bound(class)
	if !ok {
		return Result{}, fmt.Errorf("imagenorm: unknown class %d", class)
	}
	f := sniff(src)
	if f == fmtUnknown {
		return Result{}, ErrUnsupported
	}
	// The header is checked BEFORE any pixel allocation: a 20000x20000 IHDR is
	// a few dozen bytes on the wire and gigabytes once decoded.
	cfg, err := readConfig(f, src)
	if err != nil {
		return Result{}, err
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > maxSide || cfg.Height > maxSide ||
		int64(cfg.Width)*int64(cfg.Height) > maxPixels {
		return Result{}, fmt.Errorf("%w: %dx%d", ErrTooLarge, cfg.Width, cfg.Height)
	}
	// Re-encoding an animation would silently keep only frame one.
	if isAnimated(f, src) {
		return passthrough(f, src, cfg.Width, cfg.Height), nil
	}

	sem, n := slots, weight(f, cfg)
	if err := acquire(ctx, sem, n); err != nil {
		return Result{}, err
	}
	defer sem.Release(n)
	defer func() {
		if r := recover(); r != nil {
			res, err = Result{}, fmt.Errorf("%w: decoder panic: %v", ErrUnsupported, r)
		}
	}()
	decodeHook()

	img, _, err := image.Decode(bytes.NewReader(src))
	if err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	orient, hasExif := 1, false
	if f == fmtJPEG {
		orient, hasExif = exifInfo(src)
	}
	if orient != 1 {
		img = orientImage(img, orient)
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	tw, th := fit(w, h, bw, bh)
	resized := tw != w || th != h
	if !resized && !hasExif {
		return passthrough(f, src, w, h), nil
	}
	if resized {
		dst := image.NewNRGBA(image.Rect(0, 0, tw, th))
		xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, img.Bounds(), xdraw.Src, nil)
		img = dst
	}
	data, ct, ext, err := encode(img)
	if err != nil {
		return Result{}, err
	}
	// EXIF stripping is the one case where a bigger file is still the right answer.
	return Result{Data: data, ContentType: ct, Ext: ext, Width: img.Bounds().Dx(), Height: img.Bounds().Dy(), Changed: true}, nil
}

func passthrough(f format, src []byte, w, h int) Result {
	ct, ext := f.meta()
	return Result{Data: src, ContentType: ct, Ext: ext, Width: w, Height: h}
}

// fit scales (w,h) down into (bw,bh), keeping aspect; it never upscales.
func fit(w, h, bw, bh int) (int, int) {
	if w <= bw && h <= bh {
		return w, h
	}
	s := math.Min(float64(bw)/float64(w), float64(bh)/float64(h))
	return max(1, min(bw, int(math.Round(float64(w)*s)))), max(1, min(bh, int(math.Round(float64(h)*s))))
}

// encode writes JPEG for fully opaque pixels (photos shrink ~10x), PNG when any
// alpha < 255 (JPEG would turn transparency black).
func encode(img image.Image) (data []byte, ct, ext string, err error) {
	var b bytes.Buffer
	if opaque(img) {
		err = jpeg.Encode(&b, img, &jpeg.Options{Quality: jpegQ})
		ct, ext = "image/jpeg", ".jpg"
	} else {
		err = (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&b, img)
		ct, ext = "image/png", ".png"
	}
	if err != nil {
		return nil, "", "", fmt.Errorf("imagenorm: encode: %w", err)
	}
	return b.Bytes(), ct, ext, nil
}

func opaque(img image.Image) bool {
	switch m := img.(type) {
	case *image.YCbCr, *image.Gray, *image.Gray16, *image.CMYK:
		return true
	case *image.NRGBA:
		return alphaFull(m.Pix, m.Stride, m.Rect, 4, 3, 1)
	case *image.RGBA:
		return alphaFull(m.Pix, m.Stride, m.Rect, 4, 3, 1)
	case *image.NRGBA64:
		return alphaFull(m.Pix, m.Stride, m.Rect, 8, 6, 2)
	case *image.RGBA64:
		return alphaFull(m.Pix, m.Stride, m.Rect, 8, 6, 2)
	case *image.Paletted:
		for _, c := range m.Palette {
			if _, _, _, a := c.RGBA(); a != 0xffff {
				return false
			}
		}
		return true
	}
	r := img.Bounds()
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a != 0xffff {
				return false
			}
		}
	}
	return true
}

// alphaFull checks every alpha sample (alen bytes at offset off in each bpp-byte pixel) is 0xFF.
func alphaFull(pix []uint8, stride int, r image.Rectangle, bpp, off, alen int) bool {
	for y := 0; y < r.Dy(); y++ {
		row := pix[y*stride : y*stride+r.Dx()*bpp]
		for i := off; i < len(row); i += bpp {
			for j := 0; j < alen; j++ {
				if row[i+j] != 0xff {
					return false
				}
			}
		}
	}
	return true
}

// orientImage applies EXIF orientation 2..8 to the pixels. The stdlib JPEG
// decoder ignores the tag, and a re-encode drops it, so skipping this would
// turn every portrait phone photo sideways.
func orientImage(img image.Image, o int) *image.RGBA {
	src := image.NewRGBA(img.Bounds())
	draw.Draw(src, src.Bounds(), img, img.Bounds().Min, draw.Src)
	w, h := src.Rect.Dx(), src.Rect.Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			var sx, sy int
			switch o {
			case 2:
				sx, sy = w-1-x, y
			case 3:
				sx, sy = w-1-x, h-1-y
			case 4:
				sx, sy = x, h-1-y
			case 5:
				sx, sy = y, x
			case 6:
				sx, sy = y, h-1-x
			case 7:
				sx, sy = w-1-y, h-1-x
			case 8:
				sx, sy = w-1-y, x
			default:
				sx, sy = x, y
			}
			copy(dst.Pix[y*dst.Stride+x*4:y*dst.Stride+x*4+4], src.Pix[sy*src.Stride+sx*4:sy*src.Stride+sx*4+4])
		}
	}
	return dst
}
