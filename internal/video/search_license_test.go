package video

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// ?license= has to narrow the page as well as the total. The count's argument
// carried it and the page's did not, so a filtered search answered "3 results"
// above a page of every licence.
func TestSearchPublicPassesTheLicenseFilterToThePage(t *testing.T) {
	repo := newFakeRepo(uuid.New())
	svc := NewService(repo, nil)
	if _, _, err := svc.SearchPublic(context.Background(), "coffee", SearchFilter{FeedFilter: FeedFilter{License: "cc-by"}}, "relevance", uuid.Nil, false, 24, 0); err != nil {
		t.Fatalf("SearchPublic: %v", err)
	}
	if got := repo.lastSearch.License; got == nil || *got != "cc-by" {
		t.Fatalf("page statement got license %v, want cc-by", got)
	}
}
