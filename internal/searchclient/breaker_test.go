package searchclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// slowService answers "fast" at once and holds any other query until the caller
// gives up. started receives a value as each held request arrives.
func slowService(t *testing.T) (c *Client, started chan struct{}, clock func(time.Duration)) {
	t.Helper()
	started = make(chan struct{}, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") != "fast" {
			started <- struct{}{}
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	now := time.Now()
	c = New(srv.URL, testSecret, WithClock(func() time.Time { return now }))
	for g := range c.timeouts {
		c.timeouts[g] = 20 * time.Millisecond
	}
	return c, started, func(d time.Duration) { now = now.Add(d) }
}

// patient gives a group time to answer a request that is not held.
func patient(c *Client, g group) { c.timeouts[g] = 5 * time.Second }

func search(c *Client, ctx context.Context, q string) error {
	_, err := c.Search(ctx, SearchParams{Query: q, Limit: 1})
	return err
}

func suggest(c *Client, ctx context.Context, q string) error {
	_, err := c.Suggestions(ctx, SuggestParams{Query: q, Limit: 1})
	return err
}

// A handful of slow queries says nothing about the others.
func TestAFewSlowSearchesDoNotStopTheRest(t *testing.T) {
	c, _, _ := slowService(t)
	for range breakerThreshold + 1 {
		if err := search(c, context.Background(), "slow"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want a timeout", err)
		}
	}
	if !c.Healthy() {
		t.Error("a few slow searches marked the service unhealthy")
	}
	patient(c, groupSearch)
	if err := search(c, context.Background(), "fast"); err != nil {
		t.Errorf("a fast search after a few slow ones: %v", err)
	}
}

// When nothing but timeouts comes back the group must still stop calling, but
// only that group: the service is answering, just not that.
func TestAGroupThatOnlyTimesOutStopsAlone(t *testing.T) {
	c, _, clock := slowService(t)
	calls := 0
	for ; calls < 100 && !errors.Is(suggest(c, context.Background(), "slow"), ErrCircuitOpen); calls++ {
	}
	if calls != breakerSlowThreshold {
		t.Fatalf("suggestions stopped after %d timeouts, want %d", calls, breakerSlowThreshold)
	}
	if !c.Healthy() {
		t.Error("slow suggestions turned everything else off")
	}
	patient(c, groupSearch)
	if err := search(c, context.Background(), "fast"); err != nil {
		t.Errorf("search while suggestions are stopped: %v", err)
	}

	clock(breakerCooldown)
	if err := suggest(c, context.Background(), "slow"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("probe error = %v, want a timeout", err)
	}
	if err := suggest(c, context.Background(), "fast"); !errors.Is(err, ErrCircuitOpen) {
		t.Errorf("after a failed probe: %v, want %v", err, ErrCircuitOpen)
	}
	clock(breakerCooldown)
	patient(c, groupSuggest)
	for range 2 {
		if err := suggest(c, context.Background(), "fast"); err != nil {
			t.Errorf("after recovery: %v", err)
		}
	}
}

// abandon starts a held request and cancels it once the service has it, as a
// viewer does by typing on or leaving the page.
func abandon(t *testing.T, c *Client, started chan struct{}) {
	t.Helper()
	patient(c, groupSuggest)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- suggest(c, ctx, "slow") }()
	select {
	case <-started:
	case err := <-done:
		cancel()
		t.Fatalf("the request was not sent: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want a cancellation", err)
	}
}

// A request its viewer abandoned says nothing about the service.
func TestAbandonedRequestsAreNotFailures(t *testing.T) {
	c, started, _ := slowService(t)
	for range 3 * breakerSlowThreshold {
		abandon(t, c, started)
	}
	if !c.Healthy() {
		t.Error("abandoned requests marked the service unhealthy")
	}
	if err := suggest(c, context.Background(), "fast"); err != nil {
		t.Errorf("after abandoned requests: %v", err)
	}
}

// An abandoned probe has no result, so the next call must be the probe. If it
// were not, the breaker would never close.
func TestAnAbandonedProbeIsReplaced(t *testing.T) {
	c, started, clock := slowService(t)
	for range breakerThreshold {
		c.breakers[groupSuggest].failure()
	}
	if c.Healthy() {
		t.Fatal("failures did not open the breaker")
	}
	clock(breakerCooldown)
	abandon(t, c, started)
	if err := suggest(c, context.Background(), "fast"); err != nil {
		t.Errorf("after an abandoned probe: %v", err)
	}
}

// Timeouts and failures add up, and a failure marks the service down even when
// timeouts did the rest.
func TestTimeoutsAndFailuresAddUp(t *testing.T) {
	b := newBreaker(time.Now)
	for range breakerThreshold - 1 {
		b.failure()
	}
	for i := range breakerSlowThreshold / breakerThreshold {
		if b.isOpen() {
			t.Fatalf("open after %d timeouts", i)
		}
		b.slow()
	}
	if !b.isOpen() || b.isDown() {
		t.Errorf("open %v, down %v; want open, and not down as the last call timed out", b.isOpen(), b.isDown())
	}
	b.failure() // a call that was already under way
	if !b.isDown() {
		t.Error("a failure while open did not mark the service down")
	}
	b.success()
	if b.isOpen() || b.isDown() {
		t.Error("a success did not close the breaker")
	}
	for range breakerSlowThreshold {
		b.slow()
	}
	if !b.isOpen() || b.isDown() {
		t.Error("an outage that is over made later timeouts look like one")
	}
}
