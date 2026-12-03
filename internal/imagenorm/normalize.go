// Package imagenorm is the single seam that bounds and cleans user-supplied
// images. Nothing else should decode an upload.
//
// Every accepted image is decoded and re-encoded (JPEG q85 when fully opaque,
// PNG when any pixel has alpha), shrunk only if it exceeds its class bound, with
// EXIF orientation applied to the pixels. No header walk can prove a file
// carries nothing beyond its pixels, so the original bytes are never returned:
// metadata and non-image bytes do not survive, and output size is bounded by the
// pixel count, never by the input size.
//
// Preconditions for callers (these gate the WIRING changes, not this package):
//   - Cap input size per class far below the package ceiling (10-20 MiB is
//     plenty for avatars and thumbnails); the ceiling only guards this package.
//   - Rate-limit uploads per user at the handler, and per IP and per instance as
//     well: many accounts defeat a per-user limit; this package bounds one call's
//     cost, not how many calls an attacker makes.
//   - Never echo err.Error() to clients; map the sentinels: ErrBusy to a
//     retryable response, ErrTooLarge to 413, ErrUnsupported to 415. Errors here carry no
//     input-derived text but are still internal.
//   - Serve the result with the Result's content type and
//     "X-Content-Type-Options: nosniff" (pixels themselves can carry data).
//   - The budget bounds allocation, not resident memory (freed memory is
//     reclaimed at the next GC): give the process a memory limit (GOMEMLIMIT)
//     comfortably above the budget.
//   - Allow at most ONE Normalize in flight per user: an upload size cap does
//     not stop a tiny input from holding a large share of the budget.
//   - Decode is uninterruptible. Call from a worker, or with a bounded wait, and
//     map ErrBusy to a retryable response.
//   - Run it exactly once per stored image and record that you did.
//   - Federation fetches are NOT moved to a worker today: the remote-poster
//     cache normalises inline on the delivery's goroutine. That is bounded
//     instead, via BestEffortWith: a small dedicated Gate (non-blocking; a full
//     gate stores the original) and a short wait for the shared budget, so
//     remote deliveries cannot occupy the budget interactive uploads share.
//     Importers use BestEffort (long wait, their own worker limit). Any new
//     inline caller driven by remote input must do the same, or use a worker.
//   - Wait for a slot with a bounded wait and map the timeout to 503 with
//     Retry-After. Put a separate one-slot gate in front of the shared budget
//     for WebPs that carry the group term, so they queue among themselves and do
//     not head-of-line-block JPEG and PNG.
//   - Apply per-IP limits on the image routes too.
//   - Count refusals by reason (a metric per sentinel) so abuse is visible.
//   - Any x/image or toolchain bump must re-run `make test-alloc`: the weight
//     figures are measured against those decoders.
//   - Adding a decoder, output format or shape family requires extending
//     TestAllocWithinWeight with its worst shapes first, including a size just
//     over 1.25x each class bound, where the resize pre-pass runs with the
//     thinnest margin.
//   - Admission is FIFO, so one large job delays the small ones queued behind it.
//     Worst admitted wall time, one image each, measured on an Apple M2 at a
//     quiet load average of ~3: about 1.4 s for a 25 MP noise baseline JPEG or 8-bit
//     PNG (Banner), about 1.1 s for the most scan-heavy progressive JPEG admitted
//     (32 scans at 25 MP), and about 0.7 s for a hostile lossless WebP at 16 MP.
//     Earlier figures of 7-9 s were taken at a load average of 25-70 and were
//     CPU contention, not decode time. Slower or busier hosts scale accordingly.
//   - Input is assumed to be capped by the caller; this package additionally
//     refuses anything over maxInputBytes, progressive JPEGs with more than
//     maxScans scans, and sequential JPEGs that scan any component more than
//     once, because decode time scales with scans and cannot be interrupted.
//
// Behaviour and limits:
//   - Normalize is NOT byte-idempotent: re-running it recompresses a JPEG.
//   - Input is sniffed by magic bytes (JPEG, PNG, WebP); size is checked from the
//     format decoder's own header parse (side <= 8192 px, <= 25 MP) before any
//     pixel is allocated.
//   - Animation is not preserved. APNG becomes the static PNG the stdlib decodes;
//     a WebP the x/image decoder cannot decode (all animated ones) is
//     ErrUnsupported.
//   - An ICC profile is dropped and pixels are not converted to sRGB. Resizing
//     happens in gamma-encoded space. CMYK JPEGs use the stdlib's conversion.
//   - A process-wide 512 MiB budget bounds concurrent decodes. A call's weight is
//     an upper bound on its allocations derived from the header, and is never
//     clamped: a 25 MP baseline JPEG or 8-bit PNG fits as every class, while an
//     image whose weight exceeds the whole budget (for example a large
//     progressive CMYK JPEG, a 16-bit or interlaced PNG near 25 MP, or the
//     biggest Banner-class progressive JPEGs) is refused with ErrTooLarge.
//   - Every WebP that may hold lossless or alpha-compressed data carries ~38 MiB
//     of weight for coding structures its bitstream can allocate however small
//     it is (the smallest such file weighs ~45 MiB, so about 11 are in flight in
//     the default budget), plus a kept-group term that grows with its tile count
//     (4x4-pixel tiles) and saturates at ~250 MiB from 201x201 px square: a
//     lossless or transparent WebP at or above that is processed one at a time.
//     The largest admitted square (computed from the weight function) is about
//     3680x3680 (13.5 MP) as Avatar/Logo, 1920x1920 (3.7 MP) as Poster/Cover and
//     2048x2048 (4.2 MP) as Banner; at 16:9 the Poster/Cover limit is 2504x1408
//     (3.5 MP) and the Banner one 2476x1392 (3.4 MP), so a lossless or
//     transparent WebP poster above roughly 1440p is refused with ErrTooLarge
//     (the Poster/Cover box was 1280x720 until it became 1920x1920, which
//     admitted these up to 3472x3472). The Avatar/Logo limit depends on aspect
//     ratio (16:9: 14.1 MP) and Banner's is not monotone, because its resize cost
//     changes shape at the pre-shrink threshold. Lossy WebP without alpha is
//     admitted up to 25 MP.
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
	"sync"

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

// Result is the re-encoded image.
type Result struct {
	Data          []byte
	ContentType   string // "image/jpeg" | "image/png"
	Ext           string // ".jpg" | ".png"
	Width, Height int    // always the dimensions of Data
}

var (
	// ErrUnsupported: not JPEG/PNG/WebP by magic bytes, undecodable, or the decoder panicked.
	ErrUnsupported = errors.New("imagenorm: unsupported or undecodable image")
	// ErrTooLarge: header dimensions exceed the decode budget.
	ErrTooLarge = errors.New("imagenorm: image dimensions too large")
	// ErrBusy: ctx ended while waiting for a decode slot.
	ErrBusy = errors.New("imagenorm: decoder busy")
)

// maxInputBytes is the package's own ceiling on input size. Callers enforce
// their own, tighter, upload caps; this only guarantees that nothing here scans
// or decodes an unbounded body. A 25 MP image is far below it even uncompressed.
var maxInputBytes = 128 << 20

const (
	maxSide   = 8192
	maxPixels = 25_000_000
	jpegQ     = 85
)

// Test hooks: entryHook runs at the top (header parsing included), decodeHook
// inside the decode slot; tests use them to inject panics.
var stackOnce sync.Once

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
		// A square box, not 16:9: a portrait poster (1080x1920) must not shrink
		// below the server's own auto-generated frame. Longest edge 1920, aspect
		// kept, never enlarged.
		return 1920, 1920, true
	}
	return 0, 0, false
}

// Normalize fits src into class and strips metadata. See the package doc.
func Normalize(ctx context.Context, class Class, src []byte) (res Result, err error) {
	// First thing, so header parsing is covered too: the decoders are fed hostile
	// bytes and a panic must cost one upload, not the process.
	defer func() {
		if r := recover(); r != nil {
			// The panic value can quote input bytes, so it never enters the
			// error. The stack is logged once per process: hostile input must
			// not be able to amplify the log.
			stackOnce.Do(func() {
				slog.Error("imagenorm: first recovered panic", "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			})
			slog.Warn("imagenorm: recovered decoder panic")
			res, err = Result{}, fmt.Errorf("%w: decoder panic", ErrUnsupported)
		}
	}()
	entryHook()

	bw, bh, ok := bound(class)
	if !ok {
		return Result{}, fmt.Errorf("imagenorm: unknown class %d", class)
	}
	if len(src) > maxInputBytes {
		return Result{}, fmt.Errorf("%w: input size", ErrTooLarge)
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
	if cfg.Width < 1 || cfg.Height < 1 {
		return Result{}, fmt.Errorf("%w: dimensions", ErrUnsupported)
	}
	if tooLarge(cfg.Width, cfg.Height) {
		return Result{}, fmt.Errorf("%w: dimensions", ErrTooLarge)
	}
	if f == fmtJPEG {
		if info := inspectJPEG(src); !info.ok || info.scans > maxScans {
			return Result{}, fmt.Errorf("%w: scan structure", ErrUnsupported)
		}
	}
	if f == fmtWebP && webpAnimated(src) {
		return Result{}, fmt.Errorf("%w: animated WebP", ErrUnsupported)
	}

	sem, n := slots, weight(f, src, cfg, bw, bh)
	if n > budget {
		return Result{}, fmt.Errorf("%w: decode budget", ErrTooLarge)
	}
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
		return Result{}, fmt.Errorf("%w: decoded dimensions", ErrTooLarge)
	}
	orient := 1
	if f == fmtJPEG {
		orient = exifOrientation(src)
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	ow, oh := w, h // dimensions after rotation
	if orient >= 5 {
		ow, oh = h, w
	}
	tw, th := fit(ow, oh, bw, bh)
	resized := tw != ow || th != oh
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
	return Result{Data: data, ContentType: ct, Ext: ext, Width: img.Bounds().Dx(), Height: img.Bounds().Dy()}, nil
}

func tooLarge(w, h int) bool {
	return w > maxSide || h > maxSide || int64(w)*int64(h) > maxPixels
}

// scale shrinks img to tw x th. A cheap ApproxBiLinear pass first brings a large
// source to at most 1.25x the target, because the CatmullRom scaler's float
// temporary is 32 B x outputWidth x sourceHeight: every bit of source height
// above the target is memory. CatmullRom then does the quality work.
func scale(img image.Image, tw, th int) image.Image {
	b := img.Bounds()
	if b.Dx() > tw*5/4 || b.Dy() > th*5/4 {
		pw, ph := min(b.Dx(), tw*5/4), min(b.Dy(), th*5/4)
		// RGBA, not NRGBA: x/image/draw has a no-allocation fast path into an
		// *image.RGBA destination for every source type, but into NRGBA it sets
		// pixels one at a time through interfaces (~16 B per output pixel). The
		// intermediate is therefore premultiplied; the final NRGBA step undoes it.
		pre := image.NewRGBA(image.Rect(0, 0, pw, ph))
		xdraw.ApproxBiLinear.Scale(pre, pre.Bounds(), img, b, xdraw.Src, nil)
		img, b = pre, pre.Bounds()
	}
	dst := image.NewNRGBA(image.Rect(0, 0, tw, th))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), img, b, xdraw.Src, nil)
	return dst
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
		// Anything but 8-bit NRGBA or a palette (16-bit RGBA, gray+alpha, ...) would
		// be written at its own depth: twice the bytes, a per-pixel interface
		// conversion, and a buffer that doubles as it grows. 8-bit NRGBA is what
		// the output promises and what the weight costs.
		switch img.(type) {
		case *image.NRGBA, *image.Paletted:
		default:
			dst := image.NewNRGBA(img.Bounds())
			draw.Draw(dst, dst.Bounds(), img, img.Bounds().Min, draw.Src)
			img = dst
		}
		r := img.Bounds()
		b.Grow(4*r.Dx()*r.Dy() + r.Dx()*r.Dy()/256 + r.Dy() + 64<<10) // raw size + deflate framing: one allocation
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
