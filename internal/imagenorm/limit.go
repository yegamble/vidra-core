package imagenorm

import (
	"context"
	"fmt"
	"image"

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

// weight bounds what one Normalize call allocates in total, derived from the
// header alone, so the budget protects against what is really allocated and not
// just the decode:
//   - decode: 8 B/px for PNG (covers 16-bit and Adam7 without detecting either),
//     12 B/px for JPEG (progressive coefficient planes, 4-component CMYK), 4 for WebP;
//   - resize: the ApproxBiLinear pre-shrink target (<= 1.5x the output), the
//     CatmullRom scaler's float temporary (measured ~64 B x outputWidth x
//     sourceHeight), the output, the RGBA copy plus rotated copy EXIF may
//     require (8 B per OUTPUT px: rotation happens after the shrink), and the
//     encode buffer.
//
// EXIF may swap the axes, so a JPEG is costed in both orientations and the worse
// one wins. The class bound is part of the cost, hence bw/bh. Clamped so one huge
// image waits for an empty budget instead of waiting forever.
func weight(f format, cfg image.Config, bw, bh int) int64 {
	w, h := int64(cfg.Width), int64(cfg.Height)
	px := w * h
	var total int64
	switch f {
	case fmtJPEG:
		total = px * 12
	case fmtPNG:
		total = px * 8
	default:
		total = px * 4
	}
	worst := resizeCost(w, h, int64(bw), int64(bh))
	if f == fmtJPEG {
		worst = max(worst, resizeCost(h, w, int64(bw), int64(bh)))
	}
	return min(total+worst, budget)
}

// resizeCost is the cost of fitting a sw x sh image into bw x bh (and encoding it).
func resizeCost(sw, sh, bw, bh int64) int64 {
	tw, th := fit(int(sw), int(sh), int(bw), int(bh))
	out := int64(tw) * int64(th)
	if int64(tw) == sw && int64(th) == sh {
		return out * 12 // rotation copies + encode buffer
	}
	var pre int64
	srcH := sh
	if sw > int64(tw)*3/2 || sh > int64(th)*3/2 {
		pw, ph := min(sw, int64(tw)*3/2), min(sh, int64(th)*3/2)
		pre, srcH = pw*ph*4, ph
	}
	return pre + 64*int64(tw)*srcH + out*12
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
