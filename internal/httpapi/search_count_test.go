package httpapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/searchclient"
)

// hookedGateway runs a hook inside the search call.
type hookedGateway struct {
	*fakeSearchGateway
	during func() error
}

func (g hookedGateway) Search(ctx context.Context, p searchclient.SearchParams) (searchclient.SearchResponse, error) {
	resp, _ := g.fakeSearchGateway.Search(ctx, p)
	return resp, g.during()
}

// The count must run while the service ranks, not after it, and still be the
// page's total.
func TestSearchCountsWhileTheServiceRanks(t *testing.T) {
	counting := make(chan struct{})
	fake := &fakeSearchGateway{healthy: true}
	f := seedSearchCorpus(t, WithSearchClient(hookedGateway{fake, func() error {
		select {
		case <-counting:
			return nil
		case <-time.After(5 * time.Second):
			return errors.New("the count did not start while the service was ranking")
		}
	}}))
	f.repo.searchCountHook = func(context.Context) error { close(counting); return nil }
	fake.searchResp = searchclient.SearchResponse{IDs: []searchclient.ScoredID{{VideoID: uuid.MustParse(f.ids["alpha long"])}}}

	resp := f.search(t, "q=alpha")
	if got := f.titles(resp); len(got) != 1 || got[0] != "alpha long" {
		t.Fatalf("videos = %v, want the one the service ranked", got)
	}
	if resp.Total != 3 {
		t.Errorf("total = %d, want core's own 3", resp.Total)
	}
}

// A count that fails leaves the page as it is, with no total.
func TestSearchCountFailureKeepsThePage(t *testing.T) {
	fake := &fakeSearchGateway{healthy: true}
	f := seedSearchCorpus(t, WithSearchClient(fake))
	f.repo.searchCountHook = func(context.Context) error { return errors.New("boom") }
	fake.searchResp = searchclient.SearchResponse{IDs: []searchclient.ScoredID{{VideoID: uuid.MustParse(f.ids["alpha long"])}}}
	if resp := f.search(t, "q=alpha"); len(resp.Videos) != 1 || resp.Total != 1 {
		t.Errorf("videos = %d, total = %d, want 1 and the 1 listed", len(resp.Videos), resp.Total)
	}
}

// When the service fails, the count started beside it is cancelled and SQL
// answers with a page and total of its own.
func TestSearchServiceFailureCancelsTheCount(t *testing.T) {
	counting, cancelled := make(chan struct{}), false
	fake := &fakeSearchGateway{healthy: true}
	f := seedSearchCorpus(t, WithSearchClient(hookedGateway{fake, func() error {
		select {
		case <-counting:
		case <-time.After(5 * time.Second):
		}
		return errors.New("service down")
	}}))
	calls := 0
	f.repo.searchCountHook = func(ctx context.Context) error {
		if calls++; calls > 1 {
			return nil // the local page's own count
		}
		close(counting)
		select {
		case <-ctx.Done():
			cancelled = true
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return nil
		}
	}
	resp := f.search(t, "q=alpha")
	if !cancelled {
		t.Errorf("the count was left running after the service failed")
	}
	if len(resp.Videos) != 3 || resp.Total != 3 {
		t.Errorf("videos = %d, total = %d, want SQL's 3 and 3", len(resp.Videos), resp.Total)
	}
}
