package video

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/storage"
)

// The replacement hook is fenced to videos an edge could be holding. These are
// the edges of that fence around a source replacement, where the row can change
// between the read that opens ReplaceSource and the swap that ends it — a
// chunked replacement re-uploads, hashes, scans and probes a whole file in
// between, which is minutes.

// midwayProber stands in for that work: while it runs, something else edits
// the video row.
type midwayProber struct {
	repo  *fakeRepo
	video uuid.UUID
	edit  func(v *privacyRow)
}

// privacyRow is the slice of the row these tests mutate midway.
type privacyRow struct {
	Privacy string
	OwnerID uuid.UUID
}

func (p *midwayProber) Probe(context.Context, string) (media.Metadata, error) {
	v := p.repo.videos[p.video]
	row := privacyRow{Privacy: v.Privacy, OwnerID: v.OwnerID}
	p.edit(&row)
	v.Privacy, v.OwnerID = row.Privacy, row.OwnerID
	p.repo.videos[p.video] = v
	return media.Metadata{DurationSeconds: 5}, nil
}

// replaceWithMidwayEdit publishes a video at startPrivacy, replaces its source
// while edit lands midway, and returns the kinds the hook fired for.
func replaceWithMidwayEdit(t *testing.T, startPrivacy string, edit func(*privacyRow)) ([]string, error) {
	t.Helper()
	owner := uuid.New()
	repo := newFakeRepo(owner)
	blobs, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id := publishWithOriginal(t, NewService(repo, blobs), owner, "old source bytes")
	v := repo.videos[id]
	v.Privacy = startPrivacy
	repo.videos[id] = v

	log := &replacementLog{}
	svc := NewService(repo, blobs, WithMediaReplacedHook(log.hook),
		WithProber(&midwayProber{repo: repo, video: id, edit: edit}))
	_, _, err = svc.ReplaceSource(context.Background(), owner, id, UploadInput{
		Filename: "v2.mp4", ContentType: "video/mp4", Reader: strings.NewReader("replacement"),
	}, false)
	return log.snapshot(), err
}

func TestReplaceSourceFencesTheHookOnTheRowAtTheSwap(t *testing.T) {
	for _, tc := range []struct {
		name, start string
		edit        func(*privacyRow)
		want        []string
	}{
		{"public throughout", "public", func(*privacyRow) {}, []string{"original"}},
		// The case the opening read gets wrong: the video went public while the
		// file was being stored, so an edge may already hold the OLD original,
		// and a fence on the stale row would skip the purge that evicts it.
		{"made public midway", "private", func(v *privacyRow) { v.Privacy = "public" }, []string{"original"}},
		{"private throughout", "private", func(*privacyRow) {}, nil},
		// Unlisted is reachable by link but is never handed to a shared cache.
		{"unlisted throughout", "unlisted", func(*privacyRow) {}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := replaceWithMidwayEdit(t, tc.start, tc.edit)
			if err != nil {
				t.Fatalf("ReplaceSource: %v", err)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("hook fired %v, want %v", got, tc.want)
			}
		})
	}
}

// A lost ownership race swaps nothing, so the routes still answer with the
// bytes the edge holds and there is nothing to evict.
func TestReplaceSourceThatLosesTheOwnershipRaceFiresNoHook(t *testing.T) {
	got, err := replaceWithMidwayEdit(t, "public", func(v *privacyRow) { v.OwnerID = uuid.New() })
	if !errors.Is(err, ErrReplaceConflict) {
		t.Fatalf("ReplaceSource = %v, want ErrReplaceConflict", err)
	}
	if len(got) != 0 {
		t.Fatalf("hook fired %v for a replacement that swapped nothing", got)
	}
}
