package imagenorm

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// bestEffortWait bounds the wait for the shared decode budget on the
// importer paths. There is no client waiting on an importer, so it is long; it
// exists so a stuck queue degrades to the fall-back rather than hanging an
// import. Federation uses a much shorter wait and a gate (see Options).
const bestEffortWait = 30 * time.Second

// Stored is what a non-upload ingestion path stores: the normalised image, or
// the original bytes when normalising was not possible.
type Stored struct {
	Data        []byte
	Ext         string // ".jpg" | ".png" for a normalised image, else the caller's
	ContentType string
	// Normalized reports whether Data is the re-encoded image.
	Normalized bool
	// Err is why the original was kept; nil when Normalized.
	Err error
}

// Gate is a small non-blocking admission limit placed in front of the shared
// decode budget by a caller whose input arrives from outside (federation), so
// that work cannot occupy the budget the interactive upload routes share.
type Gate struct{ slots chan struct{} }

// NewGate returns a gate admitting at most n concurrent normalisations (n >= 1).
func NewGate(n int) *Gate {
	if n < 1 {
		n = 1
	}
	return &Gate{slots: make(chan struct{}, n)}
}

// TryEnter takes a slot without blocking; false means the gate is full.
func (g *Gate) TryEnter() bool {
	select {
	case g.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// Leave releases a slot taken by TryEnter.
func (g *Gate) Leave() { <-g.slots }

// Options tunes BestEffortWith. The zero value is BestEffort's behaviour.
type Options struct {
	// Wait bounds the wait for the shared decode budget; zero means the
	// importers' long default.
	Wait time.Duration
	// Gate, when set, is tried first without blocking; a full gate keeps the
	// original at once (ErrBusy) and never waits.
	Gate *Gate
}

// BestEffort is Normalize for the paths that ingest an image nobody is waiting
// on and that must not lose the entity over a picture: an importer. A failure
// of any kind (undecodable, too large, decoder busy, panic recovered inside
// Normalize) returns the ORIGINAL bytes with the caller's ext/contentType and
// the reason in Err, and is logged — never returned as an error — so an import
// that used to succeed still succeeds.
//
// It shares Normalize's process-wide decode budget, so concurrent importers
// cannot exceed it; the bound on how many run at once is the caller's own
// worker limit.
func BestEffort(ctx context.Context, class Class, src []byte, ext, contentType string) Stored {
	return BestEffortWith(ctx, class, src, ext, contentType, Options{})
}

// BestEffortWith is BestEffort with a caller-chosen wait and optional gate.
func BestEffortWith(ctx context.Context, class Class, src []byte, ext, contentType string, o Options) Stored {
	if o.Gate != nil {
		if !o.Gate.TryEnter() {
			return keepOriginal(class, src, ext, contentType, ErrBusy)
		}
		defer o.Gate.Leave()
	}
	wait := o.Wait
	if wait <= 0 {
		wait = bestEffortWait
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	res, err := Normalize(ctx, class, src)
	if err != nil {
		return keepOriginal(class, src, ext, contentType, err)
	}
	return Stored{Data: res.Data, Ext: res.Ext, ContentType: res.ContentType, Normalized: true}
}

func keepOriginal(class Class, src []byte, ext, contentType string, err error) Stored {
	// The reason class only: the decoder's text describes hostile input. There
	// is no process-wide metrics handle in this package, so the log line is the
	// signal; the upload routes count their own refusals.
	slog.Warn("imagenorm: kept the original image",
		"class", int(class), "bytes", len(src), "reason", reasonOf(err))
	return Stored{Data: src, Ext: ext, ContentType: contentType, Err: err}
}

func reasonOf(err error) string {
	switch {
	case errors.Is(err, ErrBusy), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "busy"
	case errors.Is(err, ErrTooLarge):
		return "too_large"
	case errors.Is(err, ErrUnsupported):
		return "unsupported"
	}
	return "other"
}
