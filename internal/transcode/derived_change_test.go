package transcode

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/media"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// derivedBracket records the two halves of the derived-change hook together
// with the ladder each half could see, which is the whole reason it has two.
type derivedBracket struct {
	repo   *fakeRepo
	events []string
}

func (b *derivedBracket) hook(_ context.Context, id uuid.UUID) func(context.Context) {
	b.events = append(b.events, "before:"+b.heights(id))
	return func(context.Context) { b.events = append(b.events, "after:"+b.heights(id)) }
}

// heights is the ladder as a download route would find it: the rungs, and
// "!" when the playlist that makes them servable is not ready.
func (b *derivedBracket) heights(id uuid.UUID) string {
	out := ""
	for _, r := range b.repo.renditions[id] {
		out += string(rune('0' + r.Height/100))
	}
	if sp, ok := b.repo.playlists[id]; ok && sp.State != PlaylistReady {
		out += "!"
	}
	return out
}

func seededLadder(repo *fakeRepo, id uuid.UUID) {
	repo.playlists[id] = sqlcgen.StreamingPlaylist{VideoID: id, MasterKey: "old/master.m3u8", State: PlaylistReady}
	repo.renditions[id] = []sqlcgen.VideoRendition{{VideoID: id, Height: 200}}
}

// The before-half must run while the superseded rows are still there and the
// after-half once the new ones are: a bracket that fired late would name only
// the new ladder, and a dropped rung would stay at the edge.
func TestDerivedChangeHookBracketsInvalidate(t *testing.T) {
	repo, id := newFakeRepo(), uuid.New()
	seededLadder(repo, id)
	b := &derivedBracket{repo: repo}
	if err := NewService(repo, nil, WithDerivedChangeHook(b.hook)).Invalidate(context.Background(), id); err != nil {
		t.Fatalf("Invalidate: %v", err)
	}
	if want := []string{"before:2", "after:"}; !slices.Equal(b.events, want) {
		t.Fatalf("bracket = %v, want %v", b.events, want)
	}
}

func TestDerivedChangeHookBracketsAStoredLadder(t *testing.T) {
	repo, id := newFakeRepo(), uuid.New()
	seededLadder(repo, id)
	b := &derivedBracket{repo: repo}
	tc := &fakeTranscoder{res: media.HLSResult{MasterKey: "new/master.m3u8", Renditions: []media.HLSRendition{
		{Height: 400, Width: 640, KeyPrefix: "new/400p"}, {Height: 700, Width: 1280, KeyPrefix: "new/700p"},
	}}}
	svc := NewService(repo, tc, WithDerivedChangeHook(b.hook))
	if err := svc.Enqueue(context.Background(), id, "web-videos/x.mp4"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if n, err := svc.DrainJobs(context.Background(), 1); err != nil || n != 1 {
		t.Fatalf("DrainJobs = (%d, %v), want (1, nil)", n, err)
	}
	if want := []string{"before:2", "after:47"}; !slices.Equal(b.events, want) {
		t.Fatalf("bracket = %v, want %v", b.events, want)
	}
}

// A full job stores the ladder and the web videos under ONE bracket, and the
// bracket still closes when the second store never happens: the first has
// already promoted a ladder by then. A run that produced nothing opens none.
func TestDerivedChangeHookFiresOncePerRunAndNotForAFailedEncode(t *testing.T) {
	repo, id := newFakeRepo(), uuid.New()
	b := &derivedBracket{repo: repo}
	tc := &fakeTargetTranscoder{
		hlsResult: media.HLSResult{MasterKey: "new/master.m3u8", Renditions: []media.HLSRendition{{Height: 400, Width: 640, KeyPrefix: "new/400p"}}},
		webResult: []media.WebVideoResult{{Height: 400, Width: 640, StorageKey: "web-videos/400p.mp4"}},
	}
	svc := NewService(repo, tc, WithDerivedChangeHook(b.hook))
	if _, err := svc.EnqueueTarget(context.Background(), id, "web-videos/x.mp4", TargetAll); err != nil {
		t.Fatalf("EnqueueTarget: %v", err)
	}
	if n, err := svc.DrainJobs(context.Background(), 1); err != nil || n != 1 {
		t.Fatalf("DrainJobs = (%d, %v), want (1, nil)", n, err)
	}
	if want := []string{"before:", "after:4"}; !slices.Equal(b.events, want) {
		t.Fatalf("bracket for a full job = %v, want %v", b.events, want)
	}

	repo2, id2 := newFakeRepo(), uuid.New()
	b2 := &derivedBracket{repo: repo2}
	svc2 := NewService(repo2, &fakeTranscoder{err: errors.New("boom")}, WithDerivedChangeHook(b2.hook))
	_ = svc2.Enqueue(context.Background(), id2, "web-videos/y.mp4")
	if _, err := svc2.DrainJobs(context.Background(), 1); err != nil {
		t.Fatalf("DrainJobs (failure): %v", err)
	}
	if len(b2.events) != 0 {
		t.Fatalf("bracket opened for an encode that wrote nothing: %v", b2.events)
	}
}

// A dead-lettered job blanks the playlist of a ladder that was serving: the
// derived downloads stop existing with no store at all, so the bracket must be
// around that write too. A job that will be retried changes nothing yet.
func TestDerivedChangeHookBracketsADeadLetter(t *testing.T) {
	repo, id := newFakeRepo(), uuid.New()
	seededLadder(repo, id)
	b := &derivedBracket{repo: repo}
	svc := NewService(repo, &fakeTranscoder{err: media.NewPermanentError("no decodable stream")}, WithDerivedChangeHook(b.hook))
	if err := svc.Enqueue(context.Background(), id, "web-videos/x.mp4"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, err := svc.DrainJobs(context.Background(), 1); err != nil {
		t.Fatalf("DrainJobs: %v", err)
	}
	if want := []string{"before:2", "after:2!"}; !slices.Equal(b.events, want) {
		t.Fatalf("bracket = %v, want %v", b.events, want)
	}
}

// The standalone web-video store writes only kind 'rendition' file rows, which
// no cacheable route reads: it opens no bracket.
func TestDerivedChangeHookIgnoresAStandaloneWebVideoStore(t *testing.T) {
	repo, id := newFakeRepo(), uuid.New()
	b := &derivedBracket{repo: repo}
	tc := &fakeTargetTranscoder{webResult: []media.WebVideoResult{{Height: 400, Width: 640, StorageKey: "web-videos/400p.mp4"}}}
	svc := NewService(repo, tc, WithDerivedChangeHook(b.hook))
	if _, err := svc.EnqueueTarget(context.Background(), id, "web-videos/x.mp4", TargetWebVideo); err != nil {
		t.Fatalf("EnqueueTarget: %v", err)
	}
	if n, err := svc.DrainJobs(context.Background(), 1); err != nil || n != 1 {
		t.Fatalf("DrainJobs = (%d, %v), want (1, nil)", n, err)
	}
	if len(b.events) != 0 {
		t.Fatalf("bracket opened for a store no cacheable route reads: %v", b.events)
	}
}
