package video

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// snapshotRepo has a precomputed trending order of size rows and records
// whether the feed read it and whether it ranked live.
type snapshotRepo struct {
	*fakeRepo
	size       int
	read, live int
}

func (r *snapshotRepo) ListTrendingSnapshot(_ context.Context, a sqlcgen.ListTrendingSnapshotParams) ([]sqlcgen.ListTrendingSnapshotRow, error) {
	r.read++
	n := min(max(r.size-int(a.ResultOffset), 0), int(a.ResultLimit))
	return make([]sqlcgen.ListTrendingSnapshotRow, n), nil
}

func (r *snapshotRepo) ListPublicVideosRanked(ctx context.Context, a sqlcgen.ListPublicVideosRankedParams) ([]sqlcgen.ListPublicVideosRankedRow, error) {
	r.live++
	return r.fakeRepo.ListPublicVideosRanked(ctx, a)
}

func (r *snapshotRepo) ListPublicVideosRankedViewer(ctx context.Context, a sqlcgen.ListPublicVideosRankedViewerParams) ([]sqlcgen.ListPublicVideosRankedViewerRow, error) {
	r.live++
	return r.fakeRepo.ListPublicVideosRankedViewer(ctx, a)
}

// TestTrendingReadsTheSnapshotOnlyWhenItFillsThePage: a short page means the
// precomputed order ran out, not that the feed did, so it must never be served.
func TestTrendingReadsTheSnapshotOnlyWhenItFillsThePage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sort       string
		size       int
		offset     int32
		read, live int
	}{
		{"full page", "trending", TrendingSnapshotSize, 0, 1, 0},
		{"last page inside it", "trending", TrendingSnapshotSize, TrendingSnapshotSize - 24, 1, 0},
		{"page crossing its end", "trending", TrendingSnapshotSize, TrendingSnapshotSize - 23, 0, 1},
		{"viewer hides too much", "trending", 30, 24, 1, 1},
		{"no snapshot", "trending", 0, 0, 1, 1},
		{"another ranked sort", "popular", TrendingSnapshotSize, 0, 0, 1},
	} {
		for _, authed := range []bool{false, true} {
			repo := &snapshotRepo{fakeRepo: newFakeRepo(uuid.New()), size: tc.size}
			items, _, err := NewService(repo, nil).ListPublic(context.Background(), tc.sort, "local", FeedFilter{}, uuid.New(), authed, 24, tc.offset)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if repo.read != tc.read || repo.live != tc.live {
				t.Errorf("%s (authed=%v): snapshot read %d, ranked live %d; want %d, %d", tc.name, authed, repo.read, repo.live, tc.read, tc.live)
			}
			if tc.live == 0 && len(items) != 24 {
				t.Errorf("%s (authed=%v): %d items, want the snapshot's 24", tc.name, authed, len(items))
			}
		}
	}
}
