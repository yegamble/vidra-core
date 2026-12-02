// Package imagenorm is the single seam that bounds and cleans user-supplied
// images: it sniffs the real format, rejects oversized headers before any pixel
// is allocated, caps concurrent decode memory, fits the image to its class,
// applies EXIF orientation and strips metadata. Nothing else should decode an
// upload.
//
// The original bytes are returned (Changed=false) only when the image is within
// its bound AND a strict allow-list walk of the file proves it carries nothing
// but pixels and colour data; anything the walk does not fully recognise
// (comments, EXIF/XMP, text chunks, trailing bytes, unknown chunks) is decoded
// and re-encoded instead. Re-encoding is always the safe direction.
//
// Consequences worth knowing:
//   - Animated images are not preserved. APNG is decoded as the static PNG the
//     stdlib sees; a WebP the x/image decoder cannot decode (all animated ones)
//     is ErrUnsupported.
//   - An ICC profile is dropped on re-encode (clean files keep theirs); pixels
//     are not converted to sRGB.
//   - Resizing happens in gamma-encoded space, not linear light.
//   - CMYK JPEGs are converted with the stdlib's conversion.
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
	"log/slog"
	"math"
	"runtime/debug"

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

// Test hooks: entryHook runs at the top (header parsing included), decodeHook
// inside the decode slot; tests use them to inject panics.
var (
	entryHook  = func() {}
	decodeHook = func() {}
)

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
	// First thing, so header parsing is covered too: the decoders are fed hostile
	// bytes and a panic must cost one upload, not the process.
	defer func() {
		if r := recover(); r != nil {
			slog.Error("imagenorm: recovered panic", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			res, err = Result{}, fmt.Errorf("%w: decoder panic: %v", ErrUnsupported, r)
		}
	}()
	entryHook()

	bw, bh, ok := bound(class)
	if !ok {
		return Result{}, fmt.Errorf("imagenorm: unknown class %d", class)
	}
	f := sniff(src)
	if f == fmtUnknown {
		return Result{}, ErrUnsupported
	}
	// The size check uses the decoder's own header parse, before any pixel
	// allocation.
	cfg, err := readConfig(f, src)
	if err != nil {
		return Result{}, err
	}
	if tooLarge(cfg.Width, cfg.Height) {
		return Result{}, fmt.Errorf("%w: %dx%d", ErrTooLarge, cfg.Width, cfg.Height)
	}
	if f == fmtWebP {
		if flags, ext := webpFlags(src); ext && flags&webpAnim != 0 {
			return Result{}, fmt.Errorf("%w: animated WebP", ErrUnsupported)
		}
	}

	sem, n := slots, weight(f, cfg, bw, bh)
	if err := acquire(ctx, sem, n); err != nil {
		return Result{}, err
	}
	defer sem.Release(n)
	decodeHook()

	img, err := decode(f, src)
	if err != nil {
		return Result{}, err
	}
	if tooLarge(img.Bounds().Dx(), img.Bounds().Dy()) {
		return Result{}, fmt.Errorf("%w: decoded %v", ErrTooLarge, img.Bounds())
	}
	clean := isClean(f, src)
	orient := 1
	if f == fmtJPEG && !clean {
		orient = exifOrientation(src)
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	ow, oh := w, h // dimensions after rotation
	if orient >= 5 {
		ow, oh = h, w
	}
	tw, th := fit(ow, oh, bw, bh)
	resized := tw != ow || th != oh
	if !resized && clean {
		return passthrough(f, src, w, h), nil
	}
	if resized {
		// Shrink BEFORE rotating: rotation is a pure permutation, so it commutes
		// with the resize and then only has to copy the small result.
		if orient >= 5 {
			img = scale(img, th, tw)
		} else {
			img = scale(img, tw, th)
		}
	}
	if orient != 1 {
		img = orientImage(img, orient)
	}
	data, ct, ext, err := encode(img)
	if err != nil {
		return Result{}, err
	}
	return Result{Data: data, ContentType: ct, Ext: ext, Width: img.Bounds().Dx(), Height: img.Bounds().Dy(), Changed: true}, nil
}

func tooLarge(w, h int) bool {
	return w < 1 || h < 1 || w > maxSide || h > maxSide || int64(w)*int64(h) > maxPixels
}

// scale shrinks img to tw x th. A cheap ApproxBiLinear pass first brings a large
// source to at most 1.5x the target (the scaler's temporary is ~64 B x outputWidth x sourceHeight, so every bit above 1x is memory), so the CatmullRom scaler's float temporary
// (proportional to source height) stays small; CatmullRom then does the quality work.
func scale(img image.Image, tw, th int) image.Image {
	b := img.Bounds()
	if b.Dx() > tw*3/2 || b.Dy() > th*3/2 {
		pw, ph := min(b.Dx(), tw*3/2), min(b.Dy(), th*3/2)
		pre := image.NewNRGBA(image.Rect(0, 0, pw, ph))
		xdraw.ApproxBiLinear.Scale(pre, pre.Bounds(), img, b, xdraw.Src, nil)
		img, b = pre, pre.Bounds()
	}
	dst := image.NewNRGBA(image.Rect(0, 0, tw, th))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, b, xdraw.Src, nil)
	return dst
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
