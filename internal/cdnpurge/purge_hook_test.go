package cdnpurge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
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

// An edge that refuses everything costs one purge timeout per URL, and a
// re-sync can replace thousands of posters: without a bound the run stalls for
// hours making calls that all fail. After enough consecutive total refusals the
// hook stops calling the edge and hands the work to the durable queue.
func TestPurgeHookStopsCallingAnEdgeThatRefusesEverything(t *testing.T) {
	clock := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }
	repo := newFakeRepo(now)
	edge := &recordingEdge{reject: map[string]bool{"/bad": true}}
	hook := newTestService(t, repo, edge, now).PurgeHook()
	ctx := context.Background()

	// A success in between resets the count: only CONSECUTIVE refusals trip it.
	for i := 0; i < hookBreakerThreshold-1; i++ {
		hook(ctx, []string{"/bad"}, true)
	}
	hook(ctx, []string{"/good"}, true)
	for i := 0; i < hookBreakerThreshold; i++ {
		hook(ctx, []string{"/bad"}, true)
	}
	wantCalls := 2*hookBreakerThreshold - 1
	if edge.count("/bad") != wantCalls {
		t.Fatalf("edge saw %d refused calls before the breaker tripped, want %d", edge.count("/bad"), wantCalls)
	}

	// Tripped: no edge call, and the set goes to the queue due NOW at attempt 0,
	// so the worker's first try is not delayed by a backoff nobody earned.
	before := len(repo.rows)
	hook(ctx, []string{"/after"}, false)
	if edge.count("/after") != 0 {
		t.Error("the tripped breaker still called the edge")
	}
	if len(repo.rows) != before+1 {
		t.Fatalf("%d jobs queued after the trip, want one more than %d", len(repo.rows), before)
	}
	var found bool
	for _, r := range repo.rows {
		if len(r.urls) == 1 && r.urls[0] == "/after" {
			found = true
			if r.attempts != 0 || r.nextAttemptAt.After(clock) || r.urlSetComplete {
				t.Errorf("queued job = %+v, want attempt 0, due now, incomplete flag carried", r)
			}
		}
	}
	if !found {
		t.Error("the skipped set was not queued")
	}
}

// lockedWriter makes a log buffer safe to share between goroutines.
type lockedWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// lockedRepo serialises the fake repo, which the image passes reach from
// several goroutines through one hook.
type lockedRepo struct {
	*fakeRepo
	mu sync.Mutex
}

func (r *lockedRepo) EnqueueCDNPurgeURLs(ctx context.Context, arg sqlcgen.EnqueueCDNPurgeURLsParams) (uuid.UUID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fakeRepo.EnqueueCDNPurgeURLs(ctx, arg)
}

// The importer's image passes share one hook across workers. Under that
// concurrency the breaker must trip once — one warning, not one per worker —
// and lose no URL: everything is queued whichever side of the trip it fell on.
func TestPurgeHookBreakerTripsOnceUnderConcurrency(t *testing.T) {
	const workers, perWorker = 4, 25
	var (
		logs      lockedWriter
		mu        sync.Mutex
		edgeCalls int
		recFailed int
	)
	repo := &lockedRepo{fakeRepo: newFakeRepo(time.Now)}
	svc := NewService(repo, func(context.Context, string) error {
		mu.Lock()
		defer mu.Unlock()
		edgeCalls++
		return errors.New("cdn: purge rejected with status 503")
	}, WithLogger(slog.New(slog.NewTextHandler(&logs, nil))),
		WithRecorder(func(_, failed int, _ bool) {
			mu.Lock()
			defer mu.Unlock()
			recFailed += failed
		}))
	hook := svc.PurgeHook()

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				hook(context.Background(), []string{fmt.Sprintf("/w%d/%d", w, i)}, true)
			}
		}(w)
	}
	wg.Wait()

	const total = workers * perWorker
	if got := strings.Count(logs.buf.String(), "consecutive_refusals"); got != 1 {
		t.Errorf("the breaker announced its trip %d times, want exactly once", got)
	}
	// Calls already in flight when it trips may still reach the edge, so the
	// bound is the threshold plus at most one straggler per other worker.
	if edgeCalls < hookBreakerThreshold || edgeCalls > hookBreakerThreshold+workers-1 {
		t.Errorf("edge saw %d calls, want between %d and %d", edgeCalls, hookBreakerThreshold, hookBreakerThreshold+workers-1)
	}
	if len(repo.rows) != total {
		t.Errorf("%d jobs queued, want all %d URLs persisted", len(repo.rows), total)
	}
	// The admin counters see every URL as not-yet-purged, tripped or not.
	if recFailed != total {
		t.Errorf("recorder counted %d unpurged URLs, want %d: the tripped path must still feed it", recFailed, total)
	}
}

// A withdrawn video's ladder can name thousands of URLs. One sequential pass
// inside the hook's timeout could not finish them, and the caller has already
// committed — so a set over hookSyncMax goes to the durable queue untouched.
func TestPurgeHookQueuesAnOversizedSetInsteadOfSweepingIt(t *testing.T) {
	now := time.Now
	repo := newFakeRepo(now)
	edge := &recordingEdge{}
	hook := newTestService(t, repo, edge, now).PurgeHook()

	paths := make([]string, hookSyncMax+1)
	for i := range paths {
		paths[i] = fmt.Sprintf("/p%d", i)
	}
	hook(context.Background(), paths, true)
	if len(edge.calls) != 0 {
		t.Errorf("the edge was called %d times for an oversized set, want 0 (queued instead)", len(edge.calls))
	}
	if len(repo.rows) != 1 {
		t.Fatalf("%d queued jobs, want the whole set in one", len(repo.rows))
	}
	for _, r := range repo.rows {
		if len(r.urls) != len(paths) || r.attempts != 0 || !r.urlSetComplete {
			t.Errorf("queued job = %d urls attempts=%d complete=%v, want all %d at attempt 0, complete", len(r.urls), r.attempts, r.urlSetComplete, len(paths))
		}
	}

	// And at the threshold itself the hook still sweeps.
	repo2 := newFakeRepo(now)
	edge2 := &recordingEdge{}
	newTestService(t, repo2, edge2, now).PurgeHook()(context.Background(), paths[:hookSyncMax], true)
	if len(edge2.calls) != hookSyncMax || len(repo2.rows) != 0 {
		t.Errorf("a set of exactly hookSyncMax made %d calls and queued %d jobs, want a full sweep", len(edge2.calls), len(repo2.rows))
	}
}
