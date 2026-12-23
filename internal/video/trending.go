package video

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// TrendingSnapshotSize is how many videos the precomputed trending order holds.
// An instance with no more than that has no snapshot: ranking so few live takes
// milliseconds and is always current.
const TrendingSnapshotSize = 10_000

// RefreshTrending recomputes the trending order the feed reads on instances
// larger than TrendingSnapshotSize. It returns how many positions changed.
func (s *Service) RefreshTrending(ctx context.Context) (int, error) {
	n, err := s.repo.RefreshTrendingSnapshot(ctx, TrendingSnapshotSize)
	return int(n), err
}

// listTrending returns a page of the local, unfiltered trending feed from the
// precomputed order. ok is false for any other sort, and when that order cannot fill the page: there is
// none (a small instance, or no refresh yet), the page lies beyond it, or this
// viewer hides too much of it. The caller then ranks live.
func (s *Service) listTrending(ctx context.Context, sort string, viewer pgtype.UUID, hideSensitive bool, limit, offset int32) (rows []sqlcgen.ListPublicVideosSortedRow, ok bool, err error) {
	if sort != "trending" || int64(offset)+int64(limit) > TrendingSnapshotSize {
		return nil, false, nil
	}
	page, err := s.repo.ListTrendingSnapshot(ctx, sqlcgen.ListTrendingSnapshotParams{
		ViewerID: viewer, HideSensitive: hideSensitive, ResultLimit: limit, ResultOffset: offset,
	})
	if err != nil || len(page) < int(limit) {
		return nil, false, err
	}
	rows = make([]sqlcgen.ListPublicVideosSortedRow, len(page))
	for i, r := range page {
		rows[i] = sqlcgen.ListPublicVideosSortedRow(r)
	}
	return rows, true, nil
}
