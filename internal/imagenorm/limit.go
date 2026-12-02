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

// weight estimates peak decode memory from the header: 4 bytes per pixel (8 for
// 16-bit PNG), plus 8 per pixel for JPEG to cover progressive coefficient
// planes that exist only while decoding. Clamped so one huge image waits for an
// empty budget instead of waiting forever.
func weight(f format, cfg image.Config) int64 {
	px := int64(cfg.Width) * int64(cfg.Height)
	w := px * 4
	switch cfg.ColorModel {
	case color.RGBA64Model, color.NRGBA64Model, color.Gray16Model:
		w *= 2
	}
	if f == fmtJPEG {
		w += px * 8
	}
	return min(w, budget)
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
