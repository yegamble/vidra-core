// Package imagebackfill is the engine behind `api normalize-images`: a one-time,
// operator-run pass that re-encodes the images stored BEFORE imagenorm sat in
// front of every write path (multi-megabyte avatars, 3000 px posters).
//
// Its rules, in order of importance:
//
//   - It never loses an image. Anything it cannot decode, refuses, or would make
//     bigger is left exactly as it is and counted with a reason. It never
//     deletes an object until the row no longer references it.
//   - Dry-run is the default; Apply is explicit.
//   - It is idempotent without a ledger: an image this server's encoder wrote is
//     recognisable from its container alone (see shape.clean), and is skipped.
//   - It never writes through a stale view of a row: every swap is a
//     compare-and-swap on the values listed.
package imagebackfill

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/storage"
)

// maxBody bounds what is read of any one object, matching imagenorm's own input
// ceiling; a larger object is skipped, never streamed without limit.
const maxBody = 128 << 20

// Skip reasons. Fixed strings: they are logged and printed, and must never carry
// decoder text (it describes hostile input).
const (
	ReasonForeignKey   = "foreign_key"    // key is not the slot's own (reference-mode import): not ours to rewrite
	ReasonMissing      = "missing_object" // the row points at nothing; `verify-blobs` reports that
	ReasonTooLargeBody = "too_large_input"
	ReasonUnsupported  = "unsupported" // undecodable, or animated
	ReasonTooLarge     = "too_large"   // dimensions beyond the decode budget
	ReasonBusy         = "busy"        // decode budget not available in time
	ReasonNotSmaller   = "not_smaller" // re-encoding would not shrink it
	ReasonRowChanged   = "row_changed" // replaced by a user while the run worked
)

// Item is one stored image and how to replace it.
type Item struct {
	Ref   string // "user_avatar:<uuid>": ids only, safe to log
	Class imagenorm.Class
	// Key, ContentType, Size and Sha256 are the row's view. Size < 0 and empty
	// strings mean "the row does not record it" and are not compared.
	Key         string
	ContentType string
	Size        int64
	Sha256      string
	// OwnedKey is false when Key is not the slot's own deterministic key.
	OwnedKey bool
	Cursor   string
	// NewKey names where an image of extension ext (".jpg" or ".png") lives.
	NewKey func(ext string) string
	// Current reports whether the row still holds exactly what was listed.
	Current func(ctx context.Context) (bool, error)
	// KeyNow reports the storage key the row holds RIGHT NOW (found=false: the
	// row is gone). It is what makes cleanup after a lost swap safe: an object
	// is deleted only when the row provably does not reference it.
	KeyNow func(ctx context.Context) (key string, found bool, err error)
	// Swap points the row at the new object, only if it still holds what was
	// listed. false means it moved on and nothing was changed.
	Swap func(ctx context.Context, n Replacement) (bool, error)
}

// Replacement is the row's new state.
type Replacement struct {
	Key, ContentType, Sha256 string
	Size                     int64
}

// Source lists one table's images in keyset order.
type Source interface {
	Name() string
	// Page returns up to n items after the cursor ("" starts); empty means done.
	Page(ctx context.Context, after string, n int) ([]Item, error)
	// Finish runs once after a run that changed at least one of its rows
	// (the instance cache announcement).
	Finish(ctx context.Context) error
}

// eagerFinisher is implemented by a source whose Finish must run right after
// EACH successful swap rather than once at the end of the run: instance
// branding, which every replica holds in memory by key. The superseded object
// is not deleted until that announcement succeeded.
type eagerFinisher interface{ EagerFinish() bool }

// Config is one run's settings.
type Config struct {
	Apply       bool
	Concurrency int // clamped to [1, MaxConcurrency]
	Limit       int // images to examine; 0 = all
	Classes     map[imagenorm.Class]bool
	PageSize    int
	// OpTimeout bounds each single storage call (a read of one object, a put,
	// a delete), so a hung store cannot stall the run forever. 0 = 2 minutes.
	OpTimeout time.Duration
}

// MaxConcurrency caps --concurrency: every decode already shares one process
// budget, so more workers only queue behind it while holding buffered bodies.
const MaxConcurrency = 4

// Deps are the run's collaborators.
type Deps struct {
	Blobs     storage.Backend
	Sources   []Source
	Normalize func(ctx context.Context, class imagenorm.Class, src []byte) (imagenorm.Result, error)
	Log       *slog.Logger
}

// ClassStats counts one imagenorm class.
type ClassStats struct {
	Seen        int            // examined
	Shrink      int            // rewritten (apply) or would be (dry-run)
	Repaired    int            // already clean, but the row's metadata was stale
	AlreadyFine int            // clean and in bound: untouched
	Skipped     map[string]int // by reason
	Errors      int            // operational failures (storage/database)
	BytesBefore int64          // of the shrunk images
	BytesSaved  int64
}

// Report is a run's outcome.
type Report struct {
	Apply       bool
	Classes     map[imagenorm.Class]*ClassStats
	Interrupted bool
	// Leftovers are superseded objects whose delete failed (or was withheld
	// because the instance announcement failed): nothing references them and
	// nothing sweeps them (media GC does not cover avatars, banners or logos),
	// so an operator removes them by hand. Keys only, never bytes.
	Leftovers []string
}

// Errors is the total of operational failures.
func (r *Report) Errors() int {
	n := 0
	for _, c := range r.Classes {
		n += c.Errors
	}
	return n
}

var classNames = map[imagenorm.Class]string{
	imagenorm.Avatar: "avatar", imagenorm.Banner: "banner", imagenorm.Poster: "poster",
	imagenorm.Cover: "cover", imagenorm.Logo: "logo",
}

// ClassByName resolves a --class value.
func ClassByName(s string) (imagenorm.Class, bool) {
	for c, n := range classNames {
		if n == strings.ToLower(strings.TrimSpace(s)) {
			return c, true
		}
	}
	return 0, false
}

// Text renders the report for an operator.
func (r *Report) Text() string {
	var b strings.Builder
	mode, verb := "DRY RUN (nothing was changed; pass --apply to write)", "would shrink"
	if r.Apply {
		mode, verb = "APPLIED", "shrunk"
	}
	fmt.Fprintf(&b, "normalize-images: %s\n", mode)
	var cs []imagenorm.Class
	for c := range r.Classes {
		cs = append(cs, c)
	}
	sort.Slice(cs, func(i, j int) bool { return cs[i] < cs[j] })
	var saved int64
	for _, c := range cs {
		s := r.Classes[c]
		saved += s.BytesSaved
		fmt.Fprintf(&b, "  %-7s candidates=%d %s=%d already-fine=%d repaired=%d errors=%d saved=%s\n",
			classNames[c], s.Seen, verb, s.Shrink, s.AlreadyFine, s.Repaired, s.Errors, humanBytes(s.BytesSaved))
		var rs []string
		for k := range s.Skipped {
			rs = append(rs, k)
		}
		sort.Strings(rs)
		for _, k := range rs {
			fmt.Fprintf(&b, "          skipped %-16s %d\n", k, s.Skipped[k])
		}
	}
	fmt.Fprintf(&b, "  total saved: %s\n", humanBytes(saved))
	if n := len(r.Leftovers); n > 0 {
		fmt.Fprintf(&b, "  LEFTOVER OBJECTS: %d superseded object(s) were not deleted and nothing references them; remove by hand:\n", n)
		for i, k := range r.Leftovers {
			if i == 20 {
				fmt.Fprintf(&b, "          ... and %d more (see the log, field old_key)\n", n-20)
				break
			}
			fmt.Fprintf(&b, "          %s\n", k)
		}
	}
	if r.Interrupted {
		b.WriteString("  INTERRUPTED: stopped between images; re-run to continue (finished images are skipped).\n")
	}
	return b.String()
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20 || n <= -(1<<20):
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10 || n <= -(1<<10):
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

type runner struct {
	cfg     Config
	d       Deps
	mu      sync.Mutex
	rep     *Report
	changed map[string]bool // sources with a change
}

// Run walks every source. It returns a report even when interrupted (ctx
// cancelled between images); the error is reserved for failing to list.
func Run(ctx context.Context, cfg Config, d Deps) (*Report, error) {
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	if cfg.Concurrency > MaxConcurrency {
		cfg.Concurrency = MaxConcurrency
	}
	if cfg.PageSize < 1 {
		cfg.PageSize = 100
	}
	if d.Normalize == nil {
		d.Normalize = imagenorm.Normalize
	}
	if cfg.OpTimeout <= 0 {
		cfg.OpTimeout = 2 * time.Minute
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	r := &runner{cfg: cfg, d: d, rep: &Report{Apply: cfg.Apply, Classes: map[imagenorm.Class]*ClassStats{}}, changed: map[string]bool{}}
	examined := 0
	for _, src := range d.Sources {
		after := ""
		for {
			if ctx.Err() != nil {
				r.rep.Interrupted = true
				return r.rep, r.finish(ctx, d.Sources)
			}
			items, err := src.Page(ctx, after, cfg.PageSize)
			if err != nil {
				if ctx.Err() != nil {
					r.rep.Interrupted = true
					return r.rep, r.finish(ctx, d.Sources)
				}
				return r.rep, fmt.Errorf("list %s: %w", src.Name(), err)
			}
			if len(items) == 0 {
				break
			}
			after = items[len(items)-1].Cursor
			sem := make(chan struct{}, cfg.Concurrency)
			var wg sync.WaitGroup
			for _, it := range items {
				if cfg.Classes != nil && !cfg.Classes[it.Class] {
					continue
				}
				if cfg.Limit > 0 && examined >= cfg.Limit {
					break
				}
				if ctx.Err() != nil {
					break
				}
				examined++
				sem <- struct{}{}
				wg.Add(1)
				go func(it Item) {
					defer func() { <-sem; wg.Done() }()
					r.one(ctx, src, it)
				}(it)
			}
			wg.Wait()
			if cfg.Limit > 0 && examined >= cfg.Limit {
				return r.rep, r.finish(ctx, d.Sources)
			}
		}
	}
	if ctx.Err() != nil {
		r.rep.Interrupted = true
	}
	return r.rep, r.finish(ctx, d.Sources)
}

// finish announces changes to sources that cache (instance branding). It uses
// a fresh context: an interrupted run that already wrote must still announce.
func (r *runner) finish(ctx context.Context, srcs []Source) error {
	var errs []error
	for _, s := range srcs {
		if r.changed[s.Name()] {
			if err := s.Finish(context.WithoutCancel(ctx)); err != nil {
				errs = append(errs, fmt.Errorf("finish %s: %w", s.Name(), err))
			}
		}
	}
	return errors.Join(errs...)
}

func (r *runner) stats(c imagenorm.Class) *ClassStats {
	s := r.rep.Classes[c]
	if s == nil {
		s = &ClassStats{Skipped: map[string]int{}}
		r.rep.Classes[c] = s
	}
	return s
}

func (r *runner) count(it Item, f func(*ClassStats)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f(r.stats(it.Class))
}

func (r *runner) skip(it Item, reason string) {
	r.count(it, func(s *ClassStats) { s.Skipped[reason]++ })
}

func (r *runner) fail(it Item, what string, err error) {
	// The error text may carry storage paths or driver detail but never image
	// bytes; ids only are logged for the image itself.
	r.d.Log.Error("normalize-images: operational failure", "image", it.Ref, "step", what, "error", err)
	r.count(it, func(s *ClassStats) { s.Errors++ })
}

func (r *runner) read(ctx context.Context, key string, f func(io.Reader) error) error {
	ctx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
	defer cancel()
	rc, err := r.d.Blobs.Open(ctx, key)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	return f(io.LimitReader(rc, maxBody+1))
}

func contentTypeOf(format string) string {
	if format == "png" {
		return "image/png"
	}
	return "image/jpeg"
}

// withinBound mirrors imagenorm's class boxes; imagenorm exposes the decision
// only as a side effect of Normalize, so the numbers are restated here and
// pinned by TestBoundsMatchImagenorm.
func withinBound(c imagenorm.Class, w, h int) bool {
	m := 1920
	switch c {
	case imagenorm.Avatar, imagenorm.Logo:
		m = 512
	case imagenorm.Banner:
		m = 2048
	}
	return w <= m && h <= m
}

func (r *runner) one(ctx context.Context, source Source, it Item) {
	r.count(it, func(s *ClassStats) { s.Seen++ })
	if !it.OwnedKey {
		r.skip(it, ReasonForeignKey)
		return
	}
	var sh shape
	err := r.read(ctx, it.Key, func(rd io.Reader) (e error) { sh, e = inspect(rd); return })
	switch {
	case errors.Is(err, storage.ErrNotFound):
		r.skip(it, ReasonMissing)
		return
	case ctx.Err() != nil:
		return
	case err != nil:
		r.fail(it, "read", err)
		return
	case sh.size > maxBody:
		r.skip(it, ReasonTooLargeBody)
		return
	}

	if sh.clean && (sh.format == "jpeg" || sh.format == "png") && withinBound(it.Class, sh.w, sh.h) {
		ct := contentTypeOf(sh.format)
		stale := (it.Size >= 0 && it.Size != sh.size) || (it.Sha256 != "" && it.Sha256 != sh.sha) || (it.ContentType != "" && it.ContentType != ct)
		if !stale {
			r.count(it, func(s *ClassStats) { s.AlreadyFine++ })
			return
		}
		// The object is already what we would write, but the row disagrees:
		// the signature of a run that died between the object write and the
		// row update. Finish that update.
		r.apply(ctx, source, it, it.Key, Replacement{Key: it.Key, ContentType: ct, Sha256: sh.sha, Size: sh.size}, 0, 0, true, nil)
		return
	}

	var data []byte
	err = r.read(ctx, it.Key, func(rd io.Reader) (e error) { data, e = io.ReadAll(rd); return })
	if err != nil {
		if ctx.Err() == nil {
			r.fail(it, "read", err)
		}
		return
	}
	res, err := r.d.Normalize(ctx, it.Class, data)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return
	case errors.Is(err, imagenorm.ErrTooLarge):
		r.skip(it, ReasonTooLarge)
		return
	case errors.Is(err, imagenorm.ErrBusy), errors.Is(err, context.DeadlineExceeded):
		r.skip(it, ReasonBusy)
		return
	default: // ErrUnsupported, or anything else the decoder refused
		r.skip(it, ReasonUnsupported)
		return
	}
	// Never make an image bigger. The one exception is an image that was out of
	// its bound: shrinking its dimensions is the point.
	shrankDims := sh.w > 0 && (res.Width < sh.w || res.Height < sh.h)
	if int64(len(res.Data)) >= sh.size && !shrankDims {
		r.skip(it, ReasonNotSmaller)
		return
	}
	sum := sha256.Sum256(res.Data)
	r.apply(ctx, source, it, it.NewKey(res.Ext), Replacement{
		Key: it.NewKey(res.Ext), ContentType: res.ContentType, Sha256: hex.EncodeToString(sum[:]), Size: int64(len(res.Data)),
	}, sh.size, int64(len(res.Data)), false, &putPlan{data: res.Data, srcSha: sha256.Sum256(data)})
}

// putPlan is the object write of one change: the new bytes, and the hash of the
// OLD bytes they were derived from, which is re-checked against the store right
// before the write.
type putPlan struct {
	data   []byte
	srcSha [32]byte
}

// hashObject streams key through SHA-256 (bounded by maxBody, never buffered).
func (r *runner) hashObject(ctx context.Context, key string) (sum [32]byte, err error) {
	h := sha256.New()
	err = r.read(ctx, key, func(rd io.Reader) error { _, e := io.Copy(h, rd); return e })
	copy(sum[:], h.Sum(nil))
	return sum, err
}

// apply records the change and, under Apply, performs it.
//
// Order of writes, and what each crash window leaves:
//
//  1. Current: re-read the row; if it moved, stop.
//  2. Re-hash the stored object and compare with the bytes that were decoded;
//     a mismatch means the object was replaced since it was read: write nothing.
//  3. Put the new object. Same key: an atomic overwrite (local rename / S3 PUT).
//     New key (the extension changed): an unreferenced extra object.
//  4. Swap the row (compare-and-swap). Only now do readers see new metadata.
//  5. Announce, for sources that cache by key (instance branding).
//  6. Delete the superseded object (new-key case only), best effort, and only
//     after 4 and 5.
//
// Dying after 3 with a same key leaves new bytes under the old row's size/hash:
// the next run sees a clean in-bound image whose row disagrees and repairs the
// row (the "repaired" counter). Dying after 3 with a new key leaves an orphan
// the next run recreates and overwrites. Dying after 4 leaves the old object
// orphaned. At no point is a row without an object to serve.
//
// Remaining window, stated plainly: between step 2's hash and step 3's Put
// (milliseconds) a user's upload can still be overwritten, because the upload
// path shares no lock with this command. Run it off-peak.
func (r *runner) apply(ctx context.Context, src Source, it Item, newKey string, n Replacement, before, after int64, repair bool, put *putPlan) {
	if !r.cfg.Apply {
		r.count(it, func(s *ClassStats) {
			if repair {
				s.Repaired++
				return
			}
			s.Shrink++
			s.BytesBefore += before
			s.BytesSaved += before - after
		})
		return
	}
	cur, err := it.Current(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.fail(it, "recheck", err)
		}
		return
	}
	if !cur {
		r.skip(it, ReasonRowChanged)
		return
	}
	if put != nil {
		// The row compare cannot see a same-size replacement, and a playlist
		// cover's row holds only the extension: compare the BYTES.
		now, err := r.hashObject(ctx, it.Key)
		switch {
		case errors.Is(err, storage.ErrNotFound):
			r.skip(it, ReasonRowChanged)
			return
		case err != nil:
			if ctx.Err() == nil {
				r.fail(it, "rehash", err)
			}
			return
		case now != put.srcSha:
			r.d.Log.Warn("normalize-images: object replaced since it was read; left alone", "image", it.Ref)
			r.skip(it, ReasonRowChanged)
			return
		}
		pctx, cancel := context.WithTimeout(ctx, r.cfg.OpTimeout)
		_, err = r.d.Blobs.Put(pctx, newKey, bytes.NewReader(put.data))
		cancel()
		if err != nil {
			r.fail(it, "put", err)
			return
		}
	}
	// A swap must not be abandoned half way by a SIGINT: the object is already
	// written, and the row is what makes it visible. Interruption is honoured
	// between images, not inside one.
	sctx, scancel := r.detached(ctx)
	ok, err := it.Swap(sctx, n)
	scancel()
	if err != nil {
		r.fail(it, "swap", err)
		return
	}
	if !ok {
		r.cleanAfterLostSwap(ctx, it, newKey, put != nil)
		r.skip(it, ReasonRowChanged)
		return
	}
	announced := true
	if ef, eager := src.(eagerFinisher); eager && ef.EagerFinish() {
		// Replicas hold this row's key in memory: tell them BEFORE the old
		// object goes, or they serve a 404 until the end-of-run announcement.
		if err := src.Finish(context.WithoutCancel(ctx)); err != nil {
			announced = false
			r.d.Log.Error("normalize-images: announcement failed; the superseded object is kept", "image", it.Ref, "error", err)
		}
	}
	r.mu.Lock()
	if !announced || !isEager(src) {
		r.changed[src.Name()] = true // the end-of-run Finish (re)announces
	}
	r.mu.Unlock()
	if put != nil && newKey != it.Key {
		if !announced {
			r.leftover(it, it.Key, errors.New("withheld: announcement failed"))
		} else {
			r.removeSuperseded(ctx, it)
		}
	}
	r.count(it, func(s *ClassStats) {
		if repair {
			s.Repaired++
			return
		}
		s.Shrink++
		s.BytesBefore += before
		s.BytesSaved += before - after
	})
	r.d.Log.Info("normalize-images: rewrote image", "image", it.Ref, "repair", repair,
		"bytes_before", before, "bytes_after", after, "content_type", n.ContentType)
}

// detached is the context for a step that must not be abandoned half way by a
// SIGINT or the run deadline, yet must not hang the run on a stuck call either.
func (r *runner) detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), r.cfg.OpTimeout)
}

// removeSuperseded deletes the object the row pointed at before a won swap to
// a different key. The row is re-read first: a user who uploads again between
// the swap and this delete, with an image that normalises to the OLD
// extension, has written this very key and pointed the row back at it, and
// deleting it would destroy a live upload. Only a row that provably references
// another key lets the delete go ahead; a failed re-read or a vanished row
// keeps the object and reports it.
func (r *runner) removeSuperseded(ctx context.Context, it Item) {
	kctx, kcancel := r.detached(ctx)
	now, found, err := it.KeyNow(kctx)
	kcancel()
	switch {
	case err != nil:
		r.leftover(it, it.Key, fmt.Errorf("withheld: row could not be re-read: %w", err))
		return
	case !found:
		r.leftover(it, it.Key, errors.New("withheld: row no longer exists"))
		return
	case now == it.Key:
		r.d.Log.Warn("normalize-images: row points back at the superseded key; it is live again and is kept", "image", it.Ref)
		return
	}
	dctx, cancel := r.detached(ctx)
	defer cancel()
	if err := r.d.Blobs.Delete(dctx, it.Key); err != nil {
		r.leftover(it, it.Key, err)
	}
}

func isEager(s Source) bool {
	ef, ok := s.(eagerFinisher)
	return ok && ef.EagerFinish()
}

// leftover records a superseded object that stays behind. The old KEY is
// logged so an operator can delete it by hand; media GC does not sweep
// avatars, banners or logos.
func (r *runner) leftover(it Item, oldKey string, err error) {
	r.d.Log.Warn("normalize-images: superseded object not deleted; remove it by hand", "image", it.Ref, "old_key", oldKey, "error", err)
	r.mu.Lock()
	r.rep.Leftovers = append(r.rep.Leftovers, oldKey)
	r.mu.Unlock()
}

// cleanAfterLostSwap handles a compare-and-swap that reported "the row moved
// on". With a changed key, the object just written at newKey is deleted ONLY
// when the row is re-read and provably does not reference it: a user who
// replaced the image meanwhile with one that normalises to the same extension
// owns newKey now, and deleting it would destroy a live upload. In any doubt
// (read error, row gone, key equal) the object stays: an orphan is harmless, a
// deleted live image is not.
func (r *runner) cleanAfterLostSwap(ctx context.Context, it Item, newKey string, wrote bool) {
	if !wrote {
		return
	}
	if newKey == it.Key {
		r.d.Log.Warn("normalize-images: row replaced concurrently after the object was written; re-run to converge", "image", it.Ref)
		return
	}
	kctx, kcancel := r.detached(ctx)
	now, found, err := it.KeyNow(kctx)
	kcancel()
	if err != nil || !found || now == newKey {
		r.d.Log.Warn("normalize-images: lost the swap; the new object is left in place (it may be live)", "image", it.Ref, "new_key", newKey, "found", found, "error", err)
		return
	}
	dctx, cancel := r.detached(ctx)
	defer cancel()
	if err := r.d.Blobs.Delete(dctx, newKey); err != nil {
		r.leftover(it, newKey, err)
	}
}
