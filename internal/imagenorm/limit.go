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
		info := inspectJPEG(b)
		cmyk := cfg.ColorModel == color.CMYKModel
		switch {
		case cmyk && info.ok && info.baseline:
			return 12
		case cmyk:
			return 24 // progressive coefficient planes, 4 components
		}
		bpp := int64(16) // progressive 4:4:4: three int32 coefficient planes plus the image
		if info.ok && info.baseline {
			bpp = 6
		}
		// A 3-component JPEG becomes an extra RGBA copy when the decoder judges it
		// RGB-encoded. That judgement uses the decoder's FINAL marker state (an
		// Adobe marker after the first scan counts), which the header read does
		// not see, so the walk replays the decoder's own rule over the whole
		// stream. A stream that did not parse is charged.
		if cfg.ColorModel == color.RGBAModel || !info.ok || info.rgb {
			bpp += 4
		}
		return bpp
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
	return 12 // WebP: lossy with alpha, lossless, and decoder scratch
}

// Per-group costs of the lossless decoder (see huffGroupCost).
const (
	maxHuffGroups       = 2600
	keptGroupBytes      = 96 << 10
	discardedGroupBytes = 15 << 10
)

// huffGroupCost is what a lossless WebP's Huffman groups can cost, however few
// pixels or input bytes it has: the decoder allocates per group from the
// bitstream's own coding metadata.
//   - KEPT groups (those a 4x4-pixel tile references) number at most
//     min(2600, tiles); one with all five trees at full symbol count measured
//     ~82 KiB, so 96 KiB each.
//   - The decoder also DECODES every group up to the highest index any tile
//     references and discards the unreferenced ones, and a discarded group still
//     allocates its code-length arrays and tables (~14.4 KiB measured with a complete
//     code-length code at the largest alphabet, 15 KiB used). A
//     group can be encoded in tens of BITS, so no input-size bound is sound: a
//     one-pixel file can cost all 2600 of them. The charge is flat.
//
// The consequence is deliberate: every WebP that may hold lossless or
// alpha-compressed data carries 2600 x 15 KiB (~38 MiB) of weight, so about 11
// of them are in flight at once in the default 512 MiB budget.
func huffGroupCost(w, h int64) int64 {
	kept := min(maxHuffGroups, (w+3)/4*((h+3)/4)) * keptGroupBytes
	return kept + maxHuffGroups*discardedGroupBytes
}

// callFloor is a fixed per-call cost: decoder state, Huffman and scaler tables,
// encoder buffers and the Result itself are paid however small the image is, and
// thousands of tiny concurrent jobs add up. The PNG encoder alone is ~830 KiB per
// call at any compression level (measured; BestSpeed is worse), so the floor is
// sized for a transparent 1x1 plus the decoder and scaler state around it.
const callFloor = 1536 << 10

// weight is an upper bound on one Normalize call's total allocations, from the
// header alone: the decode, then the resize (ApproxBiLinear pre-shrink to at most
// 1.25x the output, CatmullRom's 32 B x outputWidth x sourceHeight float
// temporary, the output), plus rotation copies and the encode buffer. EXIF may
// swap the axes, so a JPEG is costed both ways and the worse wins. It is NEVER
// clamped: a weight above the whole budget is refused (ErrTooLarge) by the caller.
func weight(f format, b []byte, cfg image.Config, bw, bh int) int64 {
	w, h := int64(cfg.Width), int64(cfg.Height)
	// The decoder works in whole blocks: a JPEG's planes are rounded up to its MCU
	// (at most 32x32 for any legal sampling) and a lossy WebP's to 16x16
	// macroblocks, which for thin images dwarfs the pixel count. Only ever round up.
	dw, dh := w, h
	switch f {
	case fmtJPEG:
		dw, dh = (w+31)&^31, (h+31)&^31
	case fmtWebP:
		dw, dh = (w+15)&^15, (h+15)&^15
	}
	worst := resizeCost(w, h, int64(bw), int64(bh))
	if f == fmtJPEG {
		worst = max(worst, resizeCost(h, w, int64(bw), int64(bh)))
	}
	total := dw*dh*decodeBPP(f, b, cfg) + worst + callFloor
	if f == fmtWebP && webpNeedsGroupTerm(b) {
		total += huffGroupCost(w, h)
	}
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
	// Already cancelled is the caller's own doing, not contention.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("imagenorm: %w", err)
	}
	if err := sem.Acquire(ctx, n); err != nil {
		return ErrBusy
	}
	return nil
}
