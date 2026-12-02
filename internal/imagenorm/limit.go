package imagenorm

import (
	"context"
	"fmt"
	"image"
	"image/color"

	"golang.org/x/sync/semaphore"
)

const decodeBudget = 512 << 20

// budget and slots are vars so tests can shrink them. Without a shared cap,
// N concurrent uploads of near-limit images each allocate their full decode
// and a small host is OOM-killed, taking every other request with it.
var (
	budget int64 = decodeBudget
	slots        = semaphore.NewWeighted(decodeBudget)
)

// decodeBPP is an upper bound on the bytes per pixel the format's own decoder
// allocates for this file (measured by TestAllocWithinWeight, which is the
// source of truth: raise a figure there first, never trim one to admit a file).
// The decoder's header parse supplies the colour model; the cheap-case figures
// are used only when a strict header read positively proves the cheap case.
func decodeBPP(f format, b []byte, cfg image.Config) int64 {
	switch f {
	case fmtJPEG:
		cmyk := cfg.ColorModel == color.CMYKModel
		switch {
		case jpegBaseline(b) && cmyk:
			return 12
		case jpegBaseline(b):
			return 6
		case cmyk:
			return 24 // progressive coefficient planes, 4 components
		}
		return 16 // progressive 4:4:4: three int32 coefficient planes plus the image
	case fmtPNG:
		bpp := int64(6)
		switch cfg.ColorModel {
		case color.RGBA64Model, color.NRGBA64Model, color.Gray16Model:
			bpp = 12
		}
		// IHDR is the first chunk, so the interlace byte sits at a fixed offset;
		// the stdlib has already validated it. Unreadable counts as interlaced.
		if len(b) < 29 || b[28] != 0 {
			bpp *= 2
		}
		return bpp
	}
	if cfg.ColorModel == color.NYCbCrAModel {
		return 12 // lossy with alpha
	}
	return 12 // lossless, and lossy decoder scratch
}

// weight is an upper bound on one Normalize call's total allocations, from the
// header alone: the decode, then the resize (ApproxBiLinear pre-shrink to at most
// 1.25x the output, CatmullRom's 32 B x outputWidth x sourceHeight float
// temporary, the output), plus rotation copies and the encode buffer. EXIF may
// swap the axes, so a JPEG is costed both ways and the worse wins. It is NEVER
// clamped: a weight above the whole budget is refused (ErrTooLarge) by the caller.
func weight(f format, b []byte, cfg image.Config, bw, bh int) int64 {
	w, h := int64(cfg.Width), int64(cfg.Height)
	worst := resizeCost(w, h, int64(bw), int64(bh))
	if f == fmtJPEG {
		worst = max(worst, resizeCost(h, w, int64(bw), int64(bh)))
	}
	total := w*h*decodeBPP(f, b, cfg) + worst
	return total + total/8 // headroom for allocations no formula tracks (e.g. the encoder's per-pixel boxing)
}

// resizeCost is the cost of fitting a sw x sh image into bw x bh and encoding it.
func resizeCost(sw, sh, bw, bh int64) int64 {
	tw, th := fit(int(sw), int(sh), int(bw), int(bh))
	out := int64(tw) * int64(th)
	if int64(tw) == sw && int64(th) == sh {
		return out * 20 // rotation copies (RGBA + rotated) and the encode buffer
	}
	var pre int64
	srcH := sh
	if sw > int64(tw)*5/4 || sh > int64(th)*5/4 {
		pw, ph := min(sw, int64(tw)*5/4), min(sh, int64(th)*5/4)
		pre, srcH = pw*ph*4, ph
	}
	return pre + 32*int64(tw)*srcH + out*20
}

// acquire blocks for n bytes of budget; a done ctx is ErrBusy, never a hang.
func acquire(ctx context.Context, sem *semaphore.Weighted, n int64) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%w: %v", ErrBusy, err)
	}
	if err := sem.Acquire(ctx, n); err != nil {
		return fmt.Errorf("%w: %v", ErrBusy, err)
	}
	return nil
}
