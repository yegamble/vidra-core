package video

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// TestTotalStopsCounting pins the three things a capped total promises: it is
// exact up to CountCap, it says so when it is not, and it stays above the page
// it came with while more rows exist, so a client that pages while
// offset + len(page) < total never stops early.
func TestTotalStopsCounting(t *testing.T) {
	for _, tc := range []struct {
		name          string
		rows          int64
		limit, offset int32
		want          Total
	}{
		{"empty", 0, 24, 0, Total{}},
		{"below the cap", 9_999, 24, 0, Total{Rows: 9_999}},
		{"exactly the cap", 10_000, 24, 0, Total{Rows: 10_000}},
		{"one past the cap", 10_001, 24, 0, Total{Rows: 10_000, LowerBound: true}},
		{"far past the cap", 100_000_000, 24, 0, Total{Rows: 10_000, LowerBound: true}},
		{"a page across the cap", 100_000_000, 24, 9_990, Total{Rows: 10_015, LowerBound: true}},
		{"a page beyond the cap", 100_000_000, 100, 500_000, Total{Rows: 500_101, LowerBound: true}},
		{"the last page beyond the cap", 20_010, 24, 20_000, Total{Rows: 20_010}},
		{"a full last page beyond the cap", 20_024, 24, 20_000, Total{Rows: 20_024}},
		{"the largest offset", 1 << 40, 100, 1<<31 - 1, Total{Rows: 1<<31 + 100, LowerBound: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := countStop(tc.limit, tc.offset)
			got := totalFrom(min(tc.rows, *stop), stop) // what a LIMIT *stop count returns
			if got != tc.want {
				t.Errorf("total = %+v, want %+v", got, tc.want)
			}
			end := int64(tc.offset) + int64(tc.limit)
			if (tc.rows > end) != (got.Rows > end) {
				t.Errorf("total %d against a page ending at %d misreports whether more of the %d rows remain", got.Rows, end, tc.rows)
			}
		})
	}
}

// TestFeedAndSearchCountsAreCapped holds every route to a total (each feed
// shape, both search statements, search's count-only form) to passing the stop
// on to SQL and reporting the floor.
func TestFeedAndSearchCountsAreCapped(t *testing.T) {
	ctx := context.Background()
	want := Total{Rows: CountCap, LowerBound: true}
	viewer := uuid.New()
	for _, tc := range []struct {
		name string
		run  func(*Service) (Total, error)
	}{
		{"anonymous feed", func(s *Service) (Total, error) {
			_, n, err := s.ListPublic(ctx, "recent", "local", FeedFilter{}, uuid.Nil, false, 24, 0)
			return n, err
		}},
		{"signed-in feed", func(s *Service) (Total, error) {
			_, n, err := s.ListPublic(ctx, "trending", "local", FeedFilter{}, viewer, true, 24, 0)
			return n, err
		}},
		{"filtered feed", func(s *Service) (Total, error) {
			_, n, err := s.ListPublic(ctx, "recent", "local", FeedFilter{Category: "music"}, viewer, true, 24, 0)
			return n, err
		}},
		{"search", func(s *Service) (Total, error) {
			_, n, err := s.SearchPublic(ctx, "coffee", SearchFilter{}, "relevance", viewer, true, 24, 0)
			return n, err
		}},
		{"short search", func(s *Service) (Total, error) {
			_, n, err := s.SearchPublic(ctx, "go", SearchFilter{}, "relevance", viewer, true, 24, 0)
			return n, err
		}},
		{"search count", func(s *Service) (Total, error) {
			return s.CountSearchPublic(ctx, "coffee", SearchFilter{}, viewer, true, 24, 0)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeRepo(viewer)
			repo.corpus = 100_000_000
			got, err := tc.run(NewService(repo, nil))
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("total = %+v, want %+v", got, want)
			}
		})
	}
}
