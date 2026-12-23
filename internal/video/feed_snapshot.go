package video

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// FeedSnapshotSize is how many videos each precomputed feed order (trending,
// popular) holds. An instance with no more than that has no snapshot: ranking so
// few live takes milliseconds and is always current.
const FeedSnapshotSize = 10_000

// RefreshTrending recomputes the trending order the feed reads on instances
// larger than FeedSnapshotSize. It returns how many positions changed.
func (s *Service) RefreshTrending(ctx context.Context) (int, error) {
	n, err := s.repo.RefreshTrendingSnapshot(ctx, FeedSnapshotSize)
	return int(n), err
}

// RefreshPopular is RefreshTrending for the most-viewed order.
func (s *Service) RefreshPopular(ctx context.Context) (int, error) {
	n, err := s.repo.RefreshPopularSnapshot(ctx, FeedSnapshotSize)
	return int(n), err
}

// listFeedSnapshot returns a page of the local, unfiltered trending or popular
// feed from its precomputed order. ok is false for any other sort, and when that
// order cannot fill the page: there is none (a small instance, or no refresh
// yet), the page lies beyond it, or this viewer hides too much of it. The caller
// then ranks live.
func (s *Service) listFeedSnapshot(ctx context.Context, sort string, viewer pgtype.UUID, hideSensitive bool, limit, offset int32) (rows []sqlcgen.ListPublicVideosSortedRow, ok bool, err error) {
	if (sort != "trending" && sort != "popular") || int64(offset)+int64(limit) > FeedSnapshotSize {
		return nil, false, nil
	}
	arg := sqlcgen.ListTrendingSnapshotParams{
		ViewerID: viewer, HideSensitive: hideSensitive, ResultLimit: limit, ResultOffset: offset,
	}
	if sort == "popular" {
		page, err := s.repo.ListPopularSnapshot(ctx, sqlcgen.ListPopularSnapshotParams(arg))
		rows = make([]sqlcgen.ListPublicVideosSortedRow, len(page))
		for i, r := range page {
			rows[i] = sqlcgen.ListPublicVideosSortedRow(r)
		}
		return rows, err == nil && len(page) == int(limit), err
	}
	page, err := s.repo.ListTrendingSnapshot(ctx, arg)
	rows = make([]sqlcgen.ListPublicVideosSortedRow, len(page))
	for i, r := range page {
		rows[i] = sqlcgen.ListPublicVideosSortedRow(r)
	}
	return rows, err == nil && len(page) == int(limit), err
}
