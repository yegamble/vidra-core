package imagebackfill

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vidra/vidra-core/internal/imagenorm"
	"github.com/vidra/vidra-core/internal/storage"
)

// memBlobs is an in-memory storage.Backend that records every write, so a test
// can assert that nothing was written, not merely that the end state matches.
type memBlobs struct {
	mu      sync.Mutex
	objs    map[string][]byte
	puts    []string
	deletes []string
	putErr  error
	delErr  error
	ops     []string // every Put/Delete/swap/announce, in order
}

func newMem() *memBlobs { return &memBlobs{objs: map[string][]byte{}} }

func (m *memBlobs) Put(_ context.Context, key string, r io.Reader) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.putErr != nil {
		return 0, m.putErr
	}
	b, _ := io.ReadAll(r)
	m.objs[key] = b
	m.puts = append(m.puts, key)
	m.ops = append(m.ops, "put:"+key)
	return int64(len(b)), nil
}

func (m *memBlobs) Open(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objs[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memBlobs) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.delErr != nil {
		return m.delErr
	}
	delete(m.objs, key)
	m.deletes = append(m.deletes, key)
	m.ops = append(m.ops, "delete:"+key)
	return nil
}

func (m *memBlobs) Exists(_ context.Context, key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.objs[key]
	return ok, nil
}

// row is one fake table row with the compare-and-swap semantics of the SQL.
type row struct {
	ref, key, ct string
	size         int64
	class        imagenorm.Class
	owned        bool
	moved        bool // simulate a user replacing it before our swap
	swaps        int
	beforeSwap   func() // runs inside the swap, as a user's upload landing first
	afterSwap    func() // runs after a won swap, as a user's upload landing next
	keyNowErr    error  // the re-read of the row fails
	gone         bool   // the row no longer exists when re-read
}

type fakeSource struct {
	m         *memBlobs // optional: swap/announce are appended to its op log
	rows      []*row
	finished  int
	finishErr error
	mu        sync.Mutex
}

func (f *fakeSource) Name() string { return "fake" }
func (f *fakeSource) Finish(context.Context) error {
	f.finished++
	if f.m != nil {
		f.m.mu.Lock()
		f.m.ops = append(f.m.ops, "announce")
		f.m.mu.Unlock()
	}
	return f.finishErr
}

// eagerSource is a fakeSource that announces after each swap, like instance branding.
type eagerSource struct{ *fakeSource }

func (eagerSource) EagerFinish() bool { return true }

func (f *fakeSource) Page(_ context.Context, after string, n int) ([]Item, error) {
	var out []Item
	for _, r := range f.rows {
		if r.ref <= after || len(out) == n {
			continue
		}
		r := r
		out = append(out, Item{
			Ref: r.ref, Class: r.class, Key: r.key, ContentType: r.ct, Size: r.size, OwnedKey: r.owned, Cursor: r.ref,
			NewKey: func(ext string) string { return r.ref + ext },
			Current: func(context.Context) (bool, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				return !r.moved, nil
			},
			KeyNow: func(context.Context) (string, bool, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				if r.keyNowErr != nil {
					return "", false, r.keyNowErr
				}
				return r.key, !r.gone, nil
			},
			Swap: func(_ context.Context, n Replacement) (bool, error) {
				if r.beforeSwap != nil {
					r.beforeSwap()
				}
				f.mu.Lock()
				if r.moved {
					f.mu.Unlock()
					return false, nil
				}
				r.key, r.ct, r.size = n.Key, n.ContentType, n.Size
				r.swaps++
				if f.m != nil {
					f.m.mu.Lock()
					f.m.ops = append(f.m.ops, "swap")
					f.m.mu.Unlock()
				}
				f.mu.Unlock()
				if r.afterSwap != nil {
					r.afterSwap()
				}
				return true, nil
			},
		})
	}
	return out, nil
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func (m *memBlobs) seed(t *testing.T, f *fakeSource, ref string, class imagenorm.Class, data []byte) *row {
	t.Helper()
	r := &row{ref: ref, key: ref + ".jpg", ct: "image/jpeg", size: int64(len(data)), class: class, owned: true}
	m.objs[r.key] = data
	f.rows = append(f.rows, r)
	return r
}

func run(t *testing.T, apply bool, m *memBlobs, f *fakeSource, mut ...func(*Config, *Deps)) *Report {
	t.Helper()
	cfg, d := Config{Apply: apply}, Deps{Blobs: m, Sources: []Source{f}, Log: quiet()}
	for _, fn := range mut {
		fn(&cfg, &d)
	}
	rep, err := Run(context.Background(), cfg, d)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func big(t *testing.T) []byte { return jpegBytes(t, 1400, 1000) } // over the 512 avatar box

func TestDryRunReportsAndChangesNothing(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	orig := big(t)
	r := m.seed(t, f, "a1", imagenorm.Avatar, orig)
	rep := run(t, false, m, f)
	s := rep.Classes[imagenorm.Avatar]
	if s.Seen != 1 || s.Shrink != 1 || s.BytesSaved <= 0 {
		t.Fatalf("dry-run report: %+v", s)
	}
	if len(m.puts) != 0 || len(m.deletes) != 0 || r.swaps != 0 || !bytes.Equal(m.objs["a1.jpg"], orig) || f.finished != 0 {
		t.Fatalf("dry-run wrote: puts=%v deletes=%v swaps=%d", m.puts, m.deletes, r.swaps)
	}
}

func TestApplyShrinksAndSecondRunIsANoOp(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	orig := big(t)
	r := m.seed(t, f, "a1", imagenorm.Avatar, orig)
	rep := run(t, true, m, f)
	if s := rep.Classes[imagenorm.Avatar]; s.Shrink != 1 || s.Errors != 0 {
		t.Fatalf("apply: %+v", s)
	}
	stored := m.objs[r.key]
	if len(stored) == 0 || len(stored) >= len(orig) || r.size != int64(len(stored)) || r.ct != "image/jpeg" || f.finished != 1 {
		t.Fatalf("row/object not consistent: key=%s size=%d stored=%d", r.key, r.size, len(stored))
	}
	puts := len(m.puts)
	rep = run(t, true, m, f)
	if s := rep.Classes[imagenorm.Avatar]; s.Shrink != 0 || s.AlreadyFine != 1 || len(m.puts) != puts || r.swaps != 1 || f.finished != 1 {
		t.Fatalf("second run did work: %+v puts=%d swaps=%d", s, len(m.puts)-puts, r.swaps)
	}
}

func TestCleanInBoundImageIsSkippedWithoutDecoding(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	m.seed(t, f, "a1", imagenorm.Avatar, jpegBytes(t, 100, 100))
	called := false
	rep := run(t, true, m, f, func(_ *Config, d *Deps) {
		d.Normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
			called = true
			return imagenorm.Result{}, errors.New("must not decode")
		}
	})
	if called || rep.Classes[imagenorm.Avatar].AlreadyFine != 1 || len(m.puts) != 0 {
		t.Fatalf("clean image was touched: %+v", rep.Classes[imagenorm.Avatar])
	}
}

func TestMetadataBearingInBoundJPEGIsReencoded(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	r := m.seed(t, f, "a1", imagenorm.Avatar, withExifJPEG(jpegBytes(t, 100, 100)))
	rep := run(t, true, m, f)
	if rep.Classes[imagenorm.Avatar].Shrink != 1 {
		t.Fatalf("EXIF image kept: %+v", rep.Classes[imagenorm.Avatar])
	}
	if s, _ := inspect(bytes.NewReader(m.objs[r.key])); !s.clean {
		t.Fatal("rewritten image still carries metadata")
	}
}

func TestFailuresLeaveTheOriginalExactlyAsItIs(t *testing.T) {
	for name, tc := range map[string]struct {
		data   []byte
		norm   func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error)
		reason string
	}{
		"garbage": {[]byte("not an image at all"), nil, ReasonUnsupported},
		"too large": {big(t), func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
			return imagenorm.Result{}, imagenorm.ErrTooLarge
		}, ReasonTooLarge},
		"busy": {big(t), func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
			return imagenorm.Result{}, imagenorm.ErrBusy
		}, ReasonBusy},
		"panic-ish": {big(t), func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
			return imagenorm.Result{}, errors.New("boom")
		}, ReasonUnsupported},
	} {
		t.Run(name, func(t *testing.T) {
			m, f := newMem(), &fakeSource{}
			r := m.seed(t, f, "a1", imagenorm.Avatar, tc.data)
			before := append([]byte(nil), tc.data...)
			rep := run(t, true, m, f, func(_ *Config, d *Deps) {
				if tc.norm != nil {
					d.Normalize = tc.norm
				}
			})
			s := rep.Classes[imagenorm.Avatar]
			if s.Skipped[tc.reason] != 1 || s.Shrink != 0 || s.Errors != 0 {
				t.Fatalf("report: %+v", s)
			}
			if len(m.puts) != 0 || len(m.deletes) != 0 || r.swaps != 0 || !bytes.Equal(m.objs["a1.jpg"], before) {
				t.Fatal("original was modified")
			}
		})
	}
}

func TestNeverMakesAnImageBigger(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	orig := withExifJPEG(jpegBytes(t, 100, 100))
	m.seed(t, f, "a1", imagenorm.Avatar, orig)
	rep := run(t, true, m, f, func(_ *Config, d *Deps) {
		d.Normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
			return imagenorm.Result{Data: append(append([]byte{}, orig...), make([]byte, 50)...), Ext: ".jpg", ContentType: "image/jpeg", Width: 100, Height: 100}, nil
		}
	})
	if rep.Classes[imagenorm.Avatar].Skipped[ReasonNotSmaller] != 1 || len(m.puts) != 0 || !bytes.Equal(m.objs["a1.jpg"], orig) {
		t.Fatalf("a bigger re-encode replaced the original: %+v", rep.Classes[imagenorm.Avatar])
	}
}

func TestExtensionChangeWritesNewKeyThenDropsTheOld(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	orig := big(t)
	r := m.seed(t, f, "a1", imagenorm.Avatar, orig)
	png := pngBytes(t, 10, 10)
	run(t, true, m, f, func(_ *Config, d *Deps) {
		d.Normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
			return imagenorm.Result{Data: png, Ext: ".png", ContentType: "image/png", Width: 10, Height: 10}, nil
		}
	})
	if r.key != "a1.png" || r.ct != "image/png" || !bytes.Equal(m.objs["a1.png"], png) {
		t.Fatalf("row %+v", r)
	}
	if _, old := m.objs["a1.jpg"]; old {
		t.Fatal("superseded object left behind")
	}
	// Put strictly before Delete: a row never points at nothing.
	if len(m.puts) != 1 || len(m.deletes) != 1 {
		t.Fatalf("puts=%v deletes=%v", m.puts, m.deletes)
	}
}

func TestRowReplacedByAUserIsLeftAlone(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	r := m.seed(t, f, "a1", imagenorm.Avatar, big(t))
	r.moved = true
	rep := run(t, true, m, f)
	if rep.Classes[imagenorm.Avatar].Skipped[ReasonRowChanged] != 1 || len(m.puts) != 0 {
		t.Fatalf("wrote through a stale row: %+v puts=%v", rep.Classes[imagenorm.Avatar], m.puts)
	}
}

func TestForeignAndMissingObjectsAreSkipped(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	m.seed(t, f, "a1", imagenorm.Avatar, big(t)).owned = false
	f.rows = append(f.rows, &row{ref: "a2", key: "gone.jpg", class: imagenorm.Avatar, owned: true})
	rep := run(t, true, m, f)
	s := rep.Classes[imagenorm.Avatar]
	if s.Skipped[ReasonForeignKey] != 1 || s.Skipped[ReasonMissing] != 1 || len(m.puts) != 0 {
		t.Fatalf("%+v", s)
	}
}

func TestStaleRowAfterACrashedRunIsRepaired(t *testing.T) {
	// A run died after the object write and before the row swap: the object is
	// already normalised but the row still describes the old bytes.
	m, f := newMem(), &fakeSource{}
	good := jpegBytes(t, 100, 100)
	r := m.seed(t, f, "a1", imagenorm.Avatar, good)
	r.size = 999999
	rep := run(t, true, m, f)
	if s := rep.Classes[imagenorm.Avatar]; s.Repaired != 1 || r.size != int64(len(good)) || len(m.puts) != 0 {
		t.Fatalf("not repaired: %+v size=%d puts=%v", s, r.size, m.puts)
	}
}

func TestStorageFailureIsAnErrorNotASkipAndLeavesTheRow(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	orig := big(t)
	r := m.seed(t, f, "a1", imagenorm.Avatar, orig)
	m.putErr = errors.New("disk full")
	rep := run(t, true, m, f)
	if rep.Errors() != 1 || r.swaps != 0 || !bytes.Equal(m.objs["a1.jpg"], orig) {
		t.Fatalf("errors=%d swaps=%d", rep.Errors(), r.swaps)
	}
}

func TestCancellationStopsBetweenImages(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	for i := 0; i < 5; i++ {
		m.seed(t, f, fmt.Sprintf("a%d", i), imagenorm.Avatar, big(t))
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	rep, err := Run(ctx, Config{Apply: true, PageSize: 1}, Deps{Blobs: m, Sources: []Source{f}, Log: quiet(),
		Normalize: func(c context.Context, cl imagenorm.Class, b []byte) (imagenorm.Result, error) {
			calls++
			cancel() // SIGINT arrives while the first image is being worked
			return imagenorm.Normalize(context.Background(), cl, b)
		}})
	if err != nil || !rep.Interrupted || calls != 1 {
		t.Fatalf("err=%v interrupted=%v calls=%d", err, rep.Interrupted, calls)
	}
	// The in-flight image completed consistently; the rest were not touched.
	if s := rep.Classes[imagenorm.Avatar]; s.Shrink != 1 || len(m.puts) != 1 {
		t.Fatalf("%+v puts=%v", s, m.puts)
	}
}

func TestLimitAndClassFilter(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	m.seed(t, f, "a1", imagenorm.Avatar, big(t))
	m.seed(t, f, "a2", imagenorm.Avatar, big(t))
	m.seed(t, f, "b1", imagenorm.Banner, jpegBytes(t, 100, 100))
	rep := run(t, false, m, f, func(c *Config, _ *Deps) { c.Limit = 1; c.Classes = map[imagenorm.Class]bool{imagenorm.Avatar: true} })
	if rep.Classes[imagenorm.Avatar].Seen != 1 || rep.Classes[imagenorm.Banner] != nil {
		t.Fatalf("%+v", rep.Classes)
	}
}

func TestConcurrencyIsCapped(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	for i := 0; i < 12; i++ {
		m.seed(t, f, fmt.Sprintf("a%02d", i), imagenorm.Avatar, big(t))
	}
	var mu sync.Mutex
	cur, peak := 0, 0
	run(t, true, m, f, func(c *Config, d *Deps) {
		c.Concurrency = 99
		d.Normalize = func(ctx context.Context, cl imagenorm.Class, b []byte) (imagenorm.Result, error) {
			mu.Lock()
			cur++
			peak = max(peak, cur)
			mu.Unlock()
			defer func() { mu.Lock(); cur--; mu.Unlock() }()
			return imagenorm.Normalize(ctx, cl, b)
		}
	})
	if peak > MaxConcurrency {
		t.Fatalf("peak concurrency %d > %d", peak, MaxConcurrency)
	}
}

// The restated class boxes must agree with imagenorm's: an edge exactly at the
// bound is untouched, one pixel over is shrunk.
func TestBoundsMatchImagenorm(t *testing.T) {
	for c, side := range map[imagenorm.Class]int{imagenorm.Avatar: 512, imagenorm.Logo: 512, imagenorm.Banner: 2048, imagenorm.Poster: 1920, imagenorm.Cover: 1920} {
		for _, w := range []int{side, side + 1} {
			res, err := imagenorm.Normalize(context.Background(), c, jpegBytes(t, w, 2))
			if err != nil {
				t.Fatal(err)
			}
			if got := res.Width == w; got != (w <= side) || withinBound(c, w, 2) != (w <= side) {
				t.Errorf("class %d width %d: normalised to %d, withinBound=%v", c, w, res.Width, withinBound(c, w, 2))
			}
		}
	}
}

func pngNormalizer(png []byte) func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
	return func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
		return imagenorm.Result{Data: png, Ext: ".png", ContentType: "image/png", Width: 10, Height: 10}, nil
	}
}

// S1: the user replaced the image while we worked, with one that normalises to
// the SAME new extension. newKey is now their live object: it must survive, and
// so must the row that points at it.
func TestLostSwapNeverDeletesTheUsersLiveObjectAtTheNewKey(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	r := m.seed(t, f, "a1", imagenorm.Avatar, big(t))
	users := []byte("the user's fresh upload, already normalised")
	r.beforeSwap = func() {
		m.mu.Lock()
		m.objs["a1.png"] = users
		m.mu.Unlock()
		f.mu.Lock()
		r.key, r.moved = "a1.png", true
		f.mu.Unlock()
	}
	rep := run(t, true, m, f, func(_ *Config, d *Deps) { d.Normalize = pngNormalizer(pngBytes(t, 10, 10)) })
	if rep.Classes[imagenorm.Avatar].Skipped[ReasonRowChanged] != 1 {
		t.Fatalf("report: %+v", rep.Classes[imagenorm.Avatar])
	}
	if !bytes.Equal(m.objs["a1.png"], users) || r.key != "a1.png" || len(m.deletes) != 0 {
		t.Fatalf("live upload destroyed: deletes=%v key=%s", m.deletes, r.key)
	}
}

// The cleanup that remains: the row moved on to something that is NOT newKey,
// so the object we wrote is ours alone and is removed.
func TestLostSwapRemovesOurOwnOrphanWhenTheRowProvablyMovedElsewhere(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	r := m.seed(t, f, "a1", imagenorm.Avatar, big(t))
	r.beforeSwap = func() { f.mu.Lock(); r.moved = true; f.mu.Unlock() } // key stays a1.jpg
	run(t, true, m, f, func(_ *Config, d *Deps) { d.Normalize = pngNormalizer(pngBytes(t, 10, 10)) })
	if _, ok := m.objs["a1.png"]; ok || len(m.deletes) != 1 || m.deletes[0] != "a1.png" {
		t.Fatalf("our orphan not cleaned: deletes=%v", m.deletes)
	}
	if _, ok := m.objs["a1.jpg"]; !ok {
		t.Fatal("the row's object was deleted")
	}
}

// "In any doubt the object stays": a failed re-read and a vanished row are
// doubt, not proof that the row moved elsewhere.
func TestLostSwapLeavesTheNewObjectWhenTheRowCannotBeReRead(t *testing.T) {
	for name, set := range map[string]func(*row){
		"read error": func(r *row) { r.keyNowErr = errors.New("connection reset") },
		"row gone":   func(r *row) { r.gone = true },
	} {
		t.Run(name, func(t *testing.T) {
			m, f := newMem(), &fakeSource{}
			r := m.seed(t, f, "a1", imagenorm.Avatar, big(t))
			r.beforeSwap = func() { f.mu.Lock(); r.moved = true; set(r); f.mu.Unlock() }
			run(t, true, m, f, func(_ *Config, d *Deps) { d.Normalize = pngNormalizer(pngBytes(t, 10, 10)) })
			if _, ok := m.objs["a1.png"]; !ok || len(m.deletes) != 0 {
				t.Fatalf("deleted on doubt: deletes=%v", m.deletes)
			}
		})
	}
}

// The mirror image of the lost swap: we WON the swap to a1.png, and before the
// superseded a1.jpg is removed the user uploads a JPEG again. The row points
// back at a1.jpg and that object is theirs: it must survive.
func TestSupersededObjectIsKeptWhenTheRowPointsBackAtIt(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	r := m.seed(t, f, "a1", imagenorm.Avatar, big(t))
	users := []byte("the user's fresh upload at the old key")
	r.afterSwap = func() {
		m.mu.Lock()
		m.objs["a1.jpg"] = users
		m.mu.Unlock()
		f.mu.Lock()
		r.key = "a1.jpg"
		f.mu.Unlock()
	}
	rep := run(t, true, m, f, func(_ *Config, d *Deps) { d.Normalize = pngNormalizer(pngBytes(t, 10, 10)) })
	if !bytes.Equal(m.objs["a1.jpg"], users) || len(m.deletes) != 0 {
		t.Fatalf("live upload destroyed: deletes=%v", m.deletes)
	}
	if len(rep.Leftovers) != 0 {
		t.Fatalf("a live object is not a leftover: %v", rep.Leftovers)
	}
}

// When the row cannot be re-read after a won swap, the superseded object is
// kept and reported rather than deleted on a guess.
func TestSupersededObjectIsKeptAndReportedWhenTheRowCannotBeReRead(t *testing.T) {
	for name, set := range map[string]func(*row){
		"read error": func(r *row) { r.keyNowErr = errors.New("connection reset") },
		"row gone":   func(r *row) { r.gone = true },
	} {
		t.Run(name, func(t *testing.T) {
			m, f := newMem(), &fakeSource{}
			r := m.seed(t, f, "a1", imagenorm.Avatar, big(t))
			r.afterSwap = func() { f.mu.Lock(); set(r); f.mu.Unlock() }
			rep := run(t, true, m, f, func(_ *Config, d *Deps) { d.Normalize = pngNormalizer(pngBytes(t, 10, 10)) })
			if _, ok := m.objs["a1.jpg"]; !ok || len(m.deletes) != 0 || len(rep.Leftovers) != 1 {
				t.Fatalf("deletes=%v leftovers=%v", m.deletes, rep.Leftovers)
			}
		})
	}
}

// The pre-write re-hash also guards a replacement that changes the key: the
// object read is still the one a user may have replaced.
func TestReplacementBetweenReadAndPutWritesNothingWhenTheKeyChanges(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	r := m.seed(t, f, "a1", imagenorm.Avatar, big(t))
	fresh := []byte("a fresh upload at the old key")
	png := pngBytes(t, 10, 10)
	rep := run(t, true, m, f, func(_ *Config, d *Deps) {
		d.Normalize = func(context.Context, imagenorm.Class, []byte) (imagenorm.Result, error) {
			m.mu.Lock()
			m.objs["a1.jpg"] = fresh // lands while we decode
			m.mu.Unlock()
			return imagenorm.Result{Data: png, Ext: ".png", ContentType: "image/png", Width: 10, Height: 10}, nil
		}
	})
	if rep.Classes[imagenorm.Avatar].Skipped[ReasonRowChanged] != 1 || len(m.puts) != 0 || r.swaps != 0 || len(m.deletes) != 0 {
		t.Fatalf("wrote despite the replacement: %+v puts=%v deletes=%v", rep.Classes[imagenorm.Avatar], m.puts, m.deletes)
	}
}

// S2: a user's upload lands between our read and our write.
func TestReplacementBetweenReadAndPutWritesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		class imagenorm.Class
		size  int64
	}{"avatar": {imagenorm.Avatar, -1}, "cover": {imagenorm.Cover, -1}} {
		t.Run(name, func(t *testing.T) {
			m, f := newMem(), &fakeSource{}
			r := m.seed(t, f, "x1", tc.class, jpegBytes(t, 2400, 1000))
			r.size = tc.size // a cover's row records no size: the row compare is blind
			fresh := []byte("a fresh same-extension upload")
			rep := run(t, true, m, f, func(_ *Config, d *Deps) {
				d.Normalize = func(ctx context.Context, c imagenorm.Class, b []byte) (imagenorm.Result, error) {
					m.mu.Lock()
					m.objs["x1.jpg"] = fresh // lands while we decode
					m.mu.Unlock()
					return imagenorm.Normalize(ctx, c, b)
				}
			})
			if rep.Classes[tc.class].Skipped[ReasonRowChanged] != 1 || len(m.puts) != 0 || r.swaps != 0 || !bytes.Equal(m.objs["x1.jpg"], fresh) {
				t.Fatalf("overwrote the upload: %+v puts=%v", rep.Classes[tc.class], m.puts)
			}
		})
	}
}

// Put strictly before swap, swap before announce, announce before Delete: a
// reviewer moved the delete ahead of the put and nothing failed.
func TestWriteOrderIsPutSwapAnnounceDelete(t *testing.T) {
	m := newMem()
	f := &fakeSource{m: m}
	m.seed(t, f, "a1", imagenorm.Avatar, big(t))
	rep, err := Run(context.Background(), Config{Apply: true}, Deps{Blobs: m, Sources: []Source{eagerSource{f}}, Log: quiet(),
		Normalize: pngNormalizer(pngBytes(t, 10, 10))})
	if err != nil || rep.Errors() != 0 {
		t.Fatal(err, rep.Errors())
	}
	want := []string{"put:a1.png", "swap", "announce", "delete:a1.jpg"}
	if fmt.Sprint(m.ops) != fmt.Sprint(want) {
		t.Fatalf("ops = %v, want %v", m.ops, want)
	}
	if f.finished != 1 {
		t.Fatalf("announced %d times (once per swap, not again at the end)", f.finished)
	}
}

// S3: when the announcement fails the old object stays (replicas may still hold
// its key), the end-of-run Finish retries, and it is reported as a leftover.
func TestFailedAnnouncementKeepsTheOldInstanceObject(t *testing.T) {
	m := newMem()
	f := &fakeSource{m: m, finishErr: errors.New("settings version unreachable")}
	m.seed(t, f, "a1", imagenorm.Avatar, big(t))
	rep, _ := Run(context.Background(), Config{Apply: true}, Deps{Blobs: m, Sources: []Source{eagerSource{f}}, Log: quiet(),
		Normalize: pngNormalizer(pngBytes(t, 10, 10))})
	if _, ok := m.objs["a1.jpg"]; !ok || len(m.deletes) != 0 || len(rep.Leftovers) != 1 || f.finished != 2 {
		t.Fatalf("deletes=%v leftovers=%v finished=%d", m.deletes, rep.Leftovers, f.finished)
	}
}

// S5: a failed delete of the superseded object is reported by KEY.
func TestFailedOldObjectDeleteIsLoggedByKeyAndCounted(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	m.seed(t, f, "a1", imagenorm.Avatar, big(t))
	m.delErr = errors.New("permission denied")
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	rep, _ := Run(context.Background(), Config{Apply: true}, Deps{Blobs: m, Sources: []Source{f}, Log: log, Normalize: pngNormalizer(pngBytes(t, 10, 10))})
	if len(rep.Leftovers) != 1 || rep.Leftovers[0] != "a1.jpg" || !bytes.Contains(buf.Bytes(), []byte("old_key=a1.jpg")) {
		t.Fatalf("leftovers=%v log=%s", rep.Leftovers, buf.String())
	}
	if !strings.Contains(rep.Text(), "LEFTOVER OBJECTS: 1") {
		t.Fatal(rep.Text())
	}
}

// A storage call that never returns must not stall the run forever.
func TestStorageCallsAreBoundedByAnOperationTimeout(t *testing.T) {
	m, f := newMem(), &fakeSource{}
	m.seed(t, f, "a1", imagenorm.Avatar, big(t))
	h := hangingBlobs{m}
	done := make(chan struct{})
	go func() {
		_, _ = Run(context.Background(), Config{Apply: true, OpTimeout: 50 * time.Millisecond}, Deps{Blobs: h, Sources: []Source{f}, Log: quiet()})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run hung on a stalled store")
	}
}

type hangingBlobs struct{ *memBlobs }

func (hangingBlobs) Open(ctx context.Context, _ string) (io.ReadCloser, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
