package video

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/mediaroute"
	"github.com/vidra/vidra-core/internal/storage"
)

// The poster and the storyboard sprite are the two media objects this service
// replaces IN PLACE at a key whose URL never changes. Everything else it writes
// is either generation-addressed (the ladder, since 0136) or removed outright,
// so these two are the only ones a shared cache can be left holding after the
// origin has moved on — measured, with the origin at one digest and the edge
// still at the previous one (docs/release-readiness.md, "A32/A33 delivery").
//
// WithMediaReplacedHook is the seam that lets a CDN invalidation see them. It is
// on the SERVICE and not on the HTTP handler for a reason these tests are the
// record of: the storyboard's write sites include the publish path, a source
// replacement and internal/storyboardbackfill's worker, and that last one runs
// in a process where no HTTP server exists at all.

type replacementLog struct {
	mu    sync.Mutex
	kinds []string
	ids   []uuid.UUID
	// replaced is the version token of the bytes each replacement displaced.
	replaced []string
}

func (r *replacementLog) hook(_ context.Context, videoID uuid.UUID, kind, replacedVersion string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, videoID)
	r.kinds = append(r.kinds, kind)
	r.replaced = append(r.replaced, replacedVersion)
}

func (r *replacementLog) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.kinds...)
}

func TestThumbnailUploadFiresTheReplacementHook(t *testing.T) {
	owner := uuid.New()
	repo := newFakeRepo(owner)
	blobs, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	log := &replacementLog{}
	svc := NewService(repo, blobs, WithMediaReplacedHook(log.hook))
	ctx := context.Background()

	v, _ := svc.CreateDraft(ctx, uuid.New(), CreateInput{Title: "t", Privacy: "public"})
	if _, err := svc.Process(ctx, v.ID, "web-videos/x.mp4"); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if _, err := svc.SetThumbnail(ctx, owner, v.ID, UploadInput{
		Filename: "poster.jpg", Reader: strings.NewReader("bytes"),
	}); err != nil {
		t.Fatalf("SetThumbnail: %v", err)
	}

	got := log.snapshot()
	if len(got) != 1 || got[0] != "thumbnail" {
		t.Fatalf("hook fired %v, want exactly [thumbnail]", got)
	}
	if log.ids[0] != v.ID {
		t.Fatalf("hook got video %s, want %s", log.ids[0], v.ID)
	}
}

// A replacement must name the bytes it DISPLACED, not the ones it wrote: the
// old poster is the one a shared cache is holding under its versioned URL, and
// once the row is rewritten nothing in the database remembers that version.
func TestThumbnailReplacementReportsTheDisplacedVersion(t *testing.T) {
	owner := uuid.New()
	blobs, _ := storage.NewLocal(t.TempDir())
	log := &replacementLog{}
	svc := NewService(newFakeRepo(owner), blobs,
		WithThumbnailer(fakeThumbnailer{jpg: []byte("frame")}),
		WithProber(fakeProber{md: media.Metadata{DurationSeconds: 10}}),
		WithMediaReplacedHook(log.hook))
	ctx := context.Background()
	version := func(body string) string {
		sum := sha256.Sum256([]byte(body))
		return mediaroute.ThumbnailVersion(hex.EncodeToString(sum[:]))
	}

	id, _ := processedVideo(t, svc, owner, 10)
	// Process generated the first poster ("frame"); an upload displaces it...
	if _, err := svc.SetThumbnail(ctx, owner, id, UploadInput{Filename: "poster.jpg", Reader: strings.NewReader("first")}); err != nil {
		t.Fatalf("SetThumbnail: %v", err)
	}
	// ...and a frame-pick displaces the upload.
	if _, err := svc.SetThumbnailFromFrame(ctx, owner, id, 1); err != nil {
		t.Fatalf("SetThumbnailFromFrame: %v", err)
	}
	if svc.ThumbnailVersion(ctx, id) != version("frame") {
		t.Fatalf("current version = %q, want that of the frame just stored", svc.ThumbnailVersion(ctx, id))
	}
	want := []string{version("frame"), version("first")}
	if len(log.replaced) != 2 || log.replaced[0] != want[0] || log.replaced[1] != want[1] {
		t.Fatalf("hook reported displaced versions %v, want %v", log.replaced, want)
	}
}

// A PRIVATE video's poster was never handed to a shared cache — delivery's own
// Eligible fence is public AND published — so replacing it must spend nothing.
func TestPrivateVideoThumbnailDoesNotFireTheHook(t *testing.T) {
	owner := uuid.New()
	blobs, _ := storage.NewLocal(t.TempDir())
	log := &replacementLog{}
	svc := NewService(newFakeRepo(owner), blobs, WithMediaReplacedHook(log.hook))
	ctx := context.Background()

	v, _ := svc.CreateDraft(ctx, uuid.New(), CreateInput{Title: "t", Privacy: "private"})
	if _, err := svc.Process(ctx, v.ID, "web-videos/x.mp4"); err != nil {
		t.Fatalf("Process: %v", err)
	}
	if _, err := svc.SetThumbnail(ctx, owner, v.ID, UploadInput{
		Filename: "poster.jpg", Reader: strings.NewReader("bytes"),
	}); err != nil {
		t.Fatalf("SetThumbnail: %v", err)
	}
	if got := log.snapshot(); len(got) != 0 {
		t.Fatalf("hook fired %v for a private video, want nothing", got)
	}
}

// An UNPUBLISHED (draft) video is the other half of the same fence.
func TestDraftThumbnailDoesNotFireTheHook(t *testing.T) {
	owner := uuid.New()
	blobs, _ := storage.NewLocal(t.TempDir())
	log := &replacementLog{}
	svc := NewService(newFakeRepo(owner), blobs, WithMediaReplacedHook(log.hook))
	ctx := context.Background()

	v, _ := svc.CreateDraft(ctx, uuid.New(), CreateInput{Title: "t", Privacy: "public"})
	if _, err := svc.SetThumbnail(ctx, owner, v.ID, UploadInput{
		Filename: "poster.jpg", Reader: strings.NewReader("bytes"),
	}); err != nil {
		t.Fatalf("SetThumbnail: %v", err)
	}
	if got := log.snapshot(); len(got) != 0 {
		t.Fatalf("hook fired %v for an unpublished draft, want nothing", got)
	}
}

// The storyboard is the write site a per-handler hook would have missed: this
// is GenerateStoryboard, which the backfill worker calls directly.
func TestStoryboardRegenerationFiresTheReplacementHook(t *testing.T) {
	owner := uuid.New()
	blobs, _ := storage.NewLocal(t.TempDir())
	log := &replacementLog{}
	svc := NewService(newFakeRepo(owner), blobs,
		WithStoryboarder(fakeStoryboarder{sprite: []byte("sheet"), vtt: []byte("WEBVTT")}),
		WithMediaReplacedHook(log.hook))
	ctx := context.Background()

	v, _ := svc.CreateDraft(ctx, uuid.New(), CreateInput{Title: "t", Privacy: "public"})
	if _, err := svc.Process(ctx, v.ID, "web-videos/x.mp4"); err != nil {
		t.Fatalf("Process: %v", err)
	}
	before := len(log.snapshot())

	if err := svc.GenerateStoryboard(ctx, v.ID, "web-videos/x.mp4", 10); err != nil {
		t.Fatalf("GenerateStoryboard: %v", err)
	}
	got := log.snapshot()
	if len(got) != before+1 || got[len(got)-1] != "storyboard" {
		t.Fatalf("hook fired %v, want a trailing [storyboard]", got)
	}
}

// A FAILED generation replaces nothing, so it must invalidate nothing: purging a
// live sprite because a regeneration failed would cold-start every viewer's seek
// preview to fix a problem that did not happen.
func TestFailedStoryboardGenerationDoesNotFireTheHook(t *testing.T) {
	owner := uuid.New()
	blobs, _ := storage.NewLocal(t.TempDir())
	log := &replacementLog{}
	svc := NewService(newFakeRepo(owner), blobs,
		WithStoryboarder(fakeStoryboarder{err: errStoryboardTest}),
		WithMediaReplacedHook(log.hook))
	ctx := context.Background()

	v, _ := svc.CreateDraft(ctx, uuid.New(), CreateInput{Title: "t", Privacy: "public"})
	_ = svc.GenerateStoryboard(ctx, v.ID, "web-videos/x.mp4", 10)
	for _, k := range log.snapshot() {
		if k == "storyboard" {
			t.Fatal("a failed storyboard generation fired the replacement hook")
		}
	}
}

// errStoryboardTest is the generator failure used above; a package-level value
// so the assertion is about the hook, not about error identity.
var errStoryboardTest = errors.New("ffmpeg boom")
