package cdnpurge

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// ctxRepo records whether the context an enqueue arrived on was still live,
// and like a real pool refuses the insert when it was not.
type ctxRepo struct {
	*fakeRepo
	enqueueCtxErrs []error
}

func (r *ctxRepo) EnqueueCDNPurgeURLs(ctx context.Context, arg sqlcgen.EnqueueCDNPurgeURLsParams) (uuid.UUID, error) {
	r.enqueueCtxErrs = append(r.enqueueCtxErrs, ctx.Err())
	if err := ctx.Err(); err != nil {
		// What a real pool does with a dead context: the insert never happens.
		return uuid.Nil, err
	}
	return r.fakeRepo.EnqueueCDNPurgeURLs(ctx, arg)
}

// "No CDN" has to reach the importer as a nil hook, not as a hook that does
// nothing: nil is what lets it skip the reads.
func TestPurgeHookIsNilWithoutAService(t *testing.T) {
	var s *Service
	if s.PurgeHook() != nil {
		t.Error("a nil service returned a non-nil purge hook")
	}
}

func TestPurgeHookPurgesAndQueuesWhatTheEdgeRefuses(t *testing.T) {
	clock := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }
	repo := newFakeRepo(now)
	edge := &recordingEdge{reject: map[string]bool{"/b": true}}
	hook := newTestService(t, repo, edge, now).PurgeHook()
	if hook == nil {
		t.Fatal("a real service returned a nil hook")
	}

	hook(context.Background(), []string{"/a", "/b"}, false)
	if edge.count("/a") != 1 || edge.count("/b") != 1 {
		t.Fatalf("edge saw %v, want one call per path", edge.calls)
	}
	if len(repo.rows) != 1 {
		t.Fatalf("%d queued jobs, want one retry for the refused URL", len(repo.rows))
	}
	for _, r := range repo.rows {
		if len(r.urls) != 1 || r.urls[0] != "/b" || r.attempts != 1 || r.urlSetComplete {
			t.Errorf("queued job = %+v, want /b at attempt 1 with the incomplete flag carried", r)
		}
	}
}

// The hook fires AFTER the importer committed the row change and its ledger
// entry, so nothing re-derives the purge later. A run cancelled at that moment
// (an operator's ^C, an api shutdown) must still make the pass and still
// persist what the edge refused.
func TestPurgeHookSurvivesACancelledRun(t *testing.T) {
	repo := &ctxRepo{fakeRepo: newFakeRepo(time.Now)}
	var purgeCtxErr error
	svc := NewService(repo, func(ctx context.Context, _ string) error {
		purgeCtxErr = ctx.Err()
		return errors.New("cdn: purge rejected with status 500")
	}, WithLogger(quietLogger()))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc.PurgeHook()(ctx, []string{"/a"}, true)

	if purgeCtxErr != nil {
		t.Errorf("the purge ran on a dead context (%v); a cancelled run drops its in-flight purges", purgeCtxErr)
	}
	if len(repo.enqueueCtxErrs) != 1 || repo.enqueueCtxErrs[0] != nil {
		t.Fatalf("retry enqueue contexts = %v, want one enqueue on a live context", repo.enqueueCtxErrs)
	}
	if len(repo.rows) != 1 {
		t.Fatalf("%d queued jobs, want the refused URL persisted", len(repo.rows))
	}
}

// An edge that hangs uses up the hook's whole time budget part-way through a
// set. What it did not get to must still reach the queue: the caller's change
// is committed, so a retry insert attempted on the context that just expired
// is a purge nothing will ever name again.
func TestPurgeHookQueuesTheRemainderWhenTheEdgeOutlivesItsBudget(t *testing.T) {
	old := hookTimeout
	hookTimeout = 30 * time.Millisecond
	t.Cleanup(func() { hookTimeout = old })

	repo := &ctxRepo{fakeRepo: newFakeRepo(time.Now)}
	svc := NewService(repo, func(ctx context.Context, _ string) error {
		<-ctx.Done() // a hanging edge: answers only when its caller gives up
		return ctx.Err()
	}, WithLogger(quietLogger()))

	svc.PurgeHook()(context.Background(), []string{"/a", "/b", "/c"}, true)

	if len(repo.enqueueCtxErrs) != 1 || repo.enqueueCtxErrs[0] != nil {
		t.Fatalf("retry enqueue contexts = %v, want one enqueue on a live context", repo.enqueueCtxErrs)
	}
	if len(repo.rows) != 1 {
		t.Fatalf("%d queued jobs, want one carrying everything the edge did not take", len(repo.rows))
	}
	for _, r := range repo.rows {
		if len(r.urls) != 3 {
			t.Errorf("queued %v, want all three unpurged URLs", r.urls)
		}
	}
}

// A CDN with no invalidation endpoint refuses every purge by definition. Its
// hook has to be nil, so the writer skips the reads and no queue row is made
// whose only possible end is the dead-letter list.
func TestPurgeHookIsNilWhenTheEdgeCannotPurge(t *testing.T) {
	repo := newFakeRepo(time.Now)
	edge := &recordingEdge{}
	if newTestService(t, repo, edge, time.Now, WithEdgeAvailable(func() bool { return false })).PurgeHook() != nil {
		t.Error("a service whose edge cannot purge returned a hook")
	}
	if newTestService(t, repo, edge, time.Now, WithEdgeAvailable(func() bool { return true })).PurgeHook() == nil {
		t.Error("a service whose edge can purge returned no hook")
	}
}
