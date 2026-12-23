package video

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
)

// The index-driven search statements cost in proportion to what they match,
// but only when the pattern yields a trigram. A query without a run of three
// letters or digits makes them walk the whole GIN index, which measured slower
// than the corpus scan they replaced, so those queries must keep the scan.
func TestSearchHasTrigram(t *testing.T) {
	for q, want := range map[string]bool{
		"guitar":  true,
		"abc":     true,
		"a1b":     true,
		"über":    true,
		"ab":      false,
		"a":       false,
		"":        false,
		"ab cd":   false, // the space breaks the run
		"ab%cd":   false, // LIKE wildcards are not literal characters
		"ab_cd":   false,
		`ab\cd`:   false,
		"go lang": true,
		"100%":    true,
		"--abc--": true,
		"é é é":   false,
	} {
		if got := searchHasTrigram(q); got != want {
			t.Errorf("searchHasTrigram(%q) = %v, want %v", q, got, want)
		}
	}
}

func TestSearchRoutesShortQueriesToTheScanStatements(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"guitar", []string{"search", "count"}},
		{"gu", []string{"search_scan", "count_scan"}},
	} {
		repo := newFakeRepo(uuid.New())
		svc := NewService(repo, nil)
		if _, _, err := svc.SearchPublic(ctx, tc.query, SearchFilter{}, "relevance", uuid.Nil, false, 24, 0); err != nil {
			t.Fatalf("SearchPublic(%q): %v", tc.query, err)
		}
		if !slices.Equal(repo.searchCalls, tc.want) {
			t.Errorf("SearchPublic(%q) ran %v, want %v", tc.query, repo.searchCalls, tc.want)
		}
		repo.searchCalls = nil
		if _, err := svc.CountSearchPublic(ctx, tc.query, SearchFilter{}, uuid.New(), true, 24, 0); err != nil {
			t.Fatalf("CountSearchPublic(%q): %v", tc.query, err)
		}
		if !slices.Equal(repo.searchCalls, tc.want[1:]) {
			t.Errorf("CountSearchPublic(%q) ran %v, want %v", tc.query, repo.searchCalls, tc.want[1:])
		}
	}
}
