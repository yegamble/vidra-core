package imagenorm

import (
	"context"
	"log/slog"
	"time"
)

// bestEffortWait bounds the wait for the shared decode budget on the
// non-upload paths (importers, federation fetches). There is no client
// waiting on these, so it is long; it exists so a stuck queue degrades to the
// fall-back rather than hanging an import.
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

// BestEffort is Normalize for the paths that ingest an image nobody is waiting
// on and that must not lose the entity over a picture: an importer, or a
// federation fetch. A failure of any kind (undecodable, too large, decoder
// busy, panic recovered inside Normalize) returns the ORIGINAL bytes with the
// caller's ext/contentType and the reason in Err, and is logged — never
// returned as an error — so an import that used to succeed still succeeds.
//
// It shares Normalize's process-wide decode budget, so concurrent importers
// cannot exceed it; the bound on how many run at once is the caller's own
// worker limit.
func BestEffort(ctx context.Context, class Class, src []byte, ext, contentType string) Stored {
	ctx, cancel := context.WithTimeout(ctx, bestEffortWait)
	defer cancel()
	res, err := Normalize(ctx, class, src)
	if err != nil {
		// The reason class only: the decoder's text describes hostile input.
		slog.Warn("imagenorm: kept the original image", "class", int(class), "bytes", len(src))
		return Stored{Data: src, Ext: ext, ContentType: contentType, Err: err}
	}
	return Stored{Data: res.Data, Ext: res.Ext, ContentType: res.ContentType, Normalized: true}
}
