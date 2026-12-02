package video

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/storage"
)

// AttachOriginal has no state gate, so a file sent to a video that is already
// public and published moves it to `processing` and rewrites bytes a shared
// cache holds. WithEdgeDepartureHook is the two-phase seam for that: these
// tests pin WHEN each half runs, which the HTTP harness cannot see.

// departureLog records the state the video was in at each half of the hook.
type departureLog struct {
	svc                   *Service
	snapshotAt, purgeAt   string
	snapshots, purgeCalls int
}

func (d *departureLog) hook(ctx context.Context, videoID uuid.UUID) func() {
	d.snapshots++
	if v, err := d.svc.GetByID(ctx, videoID); err == nil {
		d.snapshotAt = v.State
	}
	return func() {
		d.purgeCalls++
		if v, err := d.svc.GetByID(ctx, videoID); err == nil {
			d.purgeAt = v.State
		}
	}
}

// refusingPutBackend fails every write once armed.
type refusingPutBackend struct {
	storage.Backend
	armed bool
}

func (b *refusingPutBackend) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	if b.armed {
		return 0, errors.New("object store is down")
	}
	return b.Backend.Put(ctx, key, r)
}

func departureFixture(t *testing.T) (*Service, *refusingPutBackend, *departureLog, uuid.UUID) {
	t.Helper()
	local, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	blobs := &refusingPutBackend{Backend: local}
	log := &departureLog{}
	svc := NewService(newFakeRepo(uuid.Nil), blobs, WithEdgeDepartureHook(log.hook))
	log.svc = svc
	return svc, blobs, log, uuid.Nil
}

func reupload(svc *Service, owner, id uuid.UUID) error {
	_, _, err := svc.AttachOriginal(context.Background(), owner, id, UploadInput{
		Filename: "clip.mp4", ContentType: "video/mp4", Reader: strings.NewReader("new bytes"),
	})
	return err
}

func TestReuploadSnapshotsBeforeAndPurgesAfterLeavingPublished(t *testing.T) {
	svc, _, log, owner := departureFixture(t)
	id, _ := processedVideo(t, svc, owner, 0)
	// The first upload was to a draft: outside the fence, so nothing was asked.
	if log.snapshots != 0 {
		t.Fatalf("a first upload took %d snapshots, want 0", log.snapshots)
	}

	if err := reupload(svc, owner, id); err != nil {
		t.Fatalf("AttachOriginal: %v", err)
	}
	if log.snapshots != 1 || log.purgeCalls != 1 {
		t.Fatalf("snapshots=%d purges=%d, want 1 and 1", log.snapshots, log.purgeCalls)
	}
	// The snapshot has to see the video while it is still published (that is
	// the only state in which its rows answer "what could the edge hold"), and
	// the purge must follow the move out of it, or the edge refills from
	// bytes that have not changed yet.
	if log.snapshotAt != "published" || log.purgeAt != "processing" {
		t.Fatalf("snapshot at %q, purge at %q; want published then processing", log.snapshotAt, log.purgeAt)
	}
}

// A write that fails after the original's row is gone has still changed what
// the origin answers, so the purge is owed even though the call returns an error.
func TestFailedReuploadStillPurges(t *testing.T) {
	svc, blobs, log, owner := departureFixture(t)
	id, _ := processedVideo(t, svc, owner, 0)

	blobs.armed = true
	if err := reupload(svc, owner, id); err == nil {
		t.Fatal("AttachOriginal succeeded against a failing object store")
	}
	if log.purgeCalls != 1 {
		t.Fatalf("purges = %d, want 1", log.purgeCalls)
	}
}

// A refusal that changes nothing purges nothing.
func TestRejectedReuploadPurgesNothing(t *testing.T) {
	svc, _, log, owner := departureFixture(t)
	id, _ := processedVideo(t, svc, owner, 0)

	_, _, err := svc.AttachOriginal(context.Background(), owner, id, UploadInput{
		Filename: "notes.txt", Reader: strings.NewReader("x"),
	})
	if !errors.Is(err, ErrUnsupportedMedia) {
		t.Fatalf("err = %v, want ErrUnsupportedMedia", err)
	}
	if log.snapshots != 0 || log.purgeCalls != 0 {
		t.Fatalf("snapshots=%d purges=%d, want none", log.snapshots, log.purgeCalls)
	}
}
