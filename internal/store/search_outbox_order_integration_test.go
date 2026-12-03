//go:build integration

// Integration test: the search outbox's "oldest first" delivery contract must
// survive the RETRY path, not only the first attempt (vidra-core#267).
//
// The failure this closes: a drain fails (vidra-search briefly unreachable), so
// reconcile.begin/page/end are rescheduled 30 s out. A video.upsert enqueued a
// moment later is due immediately, and a claim that orders only among DUE rows
// delivers it first. When the delayed reconcile.end then lands, a search service
// that still treats an end as a sweep suppresses the fresh video as
// reconcile_orphan -- invisible to search for up to a day, no error anywhere.
// More generally, any later event for the same document overtaking an earlier
// one leaves the index holding stale state.
//
// A fake repository cannot prove this: which rows a claim may take while an
// older one is backing off, and how two concurrent claimers interleave, are
// database behaviours.
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/searchclient"
	"github.com/vidra/vidra-core/internal/searchevents"
	"github.com/vidra/vidra-core/internal/store"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// orderStore opens the shared integration database with an EMPTY pending queue.
//
// The claim is a global head-of-line: a pending row that is backing off holds
// back every row queued after it. A row some other test left rescheduled or
// leased would therefore hold back this test's rows, so the pending queue is
// cleared on entry and again on exit. Delivered/dead rows are history and are
// left alone.
//
// That DELETE is unscoped on purpose and would destroy real undelivered events
// on a database that mattered: like every test in this package, these run only
// against the disposable integration database (the CI service container, or a
// throwaway local one), never a shared or production one. Scoping it to this
// test's own rows is not possible -- the property under test is that FOREIGN
// pending rows ahead in the queue hold these back.
func orderStore(t *testing.T) *store.Store {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, err := store.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(st.Close)
	clear := func() {
		if _, err := st.Pool.Exec(context.Background(), `DELETE FROM search_outbox WHERE state = 'pending'`); err != nil {
			t.Fatalf("clear pending outbox: %v", err)
		}
	}
	clear()
	t.Cleanup(clear)
	return st
}

// orderSender records every event it accepts, in delivery order, and fails the
// next failNext calls with a transport error (search unreachable).
type orderSender struct {
	mu        sync.Mutex
	failNext  int
	delivered []searchevents.Envelope
	delay     time.Duration
}

func (s *orderSender) SendEvents(_ context.Context, b searchevents.EventBatch) (searchevents.EventBatchResult, error) {
	s.mu.Lock()
	if s.failNext > 0 {
		s.failNext--
		s.mu.Unlock()
		return searchevents.EventBatchResult{}, errors.New("dial tcp: connection refused")
	}
	s.mu.Unlock()
	// The delay sits OUTSIDE the lock so two concurrent drains really overlap
	// in flight; the append records the order the receiver applied them in.
	time.Sleep(s.delay)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delivered = append(s.delivered, b.Events...)
	return searchevents.EventBatchResult{Accepted: len(b.Events)}, nil
}

func (s *orderSender) types() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.delivered))
	for i, e := range s.delivered {
		out[i] = e.Type
	}
	return out
}

// elapseBackoff makes every rescheduled row due now: the stand-in for waiting
// out the 30 s first backoff without sleeping through it.
func elapseBackoff(t *testing.T, st *store.Store) {
	t.Helper()
	if _, err := st.Pool.Exec(context.Background(),
		`UPDATE search_outbox SET next_attempt_at = now() WHERE state = 'pending' AND attempts > 0`); err != nil {
		t.Fatalf("elapse backoff: %v", err)
	}
}

func drainRepo(st *store.Store) searchevents.DrainRepository { return st.SearchOutboxRepository() }

func enqueueUpsert(t *testing.T, q *sqlcgen.Queries, videoID uuid.UUID) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"video": map[string]any{"id": videoID}})
	if err := q.EnqueueSearchEvent(context.Background(), sqlcgen.EnqueueSearchEventParams{
		EventType: searchevents.TypeVideoUpsert, Payload: payload,
	}); err != nil {
		t.Fatalf("enqueue upsert: %v", err)
	}
}

// TestSearchOutboxRetryKeepsReconcileEndAheadOfLaterUpsert is the issue's
// sequence end to end through the real claim: fail the first drain, publish a
// video, let the retry deliver. The upsert must not be delivered while the
// reconcile it was queued behind is still backing off, and must land after
// reconcile.end once it is.
func TestSearchOutboxRetryKeepsReconcileEndAheadOfLaterUpsert(t *testing.T) {
	st := orderStore(t)
	q := st.Queries()
	ctx := context.Background()

	if err := searchevents.NewEnqueuer(q, nil).RunReconcile(ctx, searchevents.DefaultReconcilePageSize); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	sender := &orderSender{failNext: 1}
	d := searchevents.NewDrainer(drainRepo(st), sender, nil)

	// 1. Search is down: the whole reconcile is rescheduled with backoff.
	if _, err := d.Drain(ctx, 200); err == nil {
		t.Fatal("first drain should have failed")
	}

	// 2. A video is published while the reconcile is backing off.
	fresh := uuid.New()
	enqueueUpsert(t, q, fresh)

	// 3. Search is back, but the reconcile's backoff has not elapsed. Nothing
	// may be delivered: the upsert is queued BEHIND a pending reconcile.end.
	if _, err := d.Drain(ctx, 200); err != nil {
		t.Fatalf("drain during backoff: %v", err)
	}
	if got := sender.types(); len(got) != 0 {
		t.Fatalf("delivered %v while older events were still backing off; the upsert overtook reconcile.end", got)
	}

	// 4. The backoff elapses and the queue drains.
	elapseBackoff(t, st)
	for range 20 {
		n, err := d.Drain(ctx, 200)
		if err != nil {
			t.Fatalf("drain: %v", err)
		}
		if n == 0 {
			break
		}
	}

	got := sender.types()
	if len(got) < 3 {
		t.Fatalf("delivered %v, want begin..end then the upsert", got)
	}
	want := slices.Clone(got)
	if got[0] != searchevents.TypeReconcileBegin || got[len(got)-2] != searchevents.TypeReconcileEnd ||
		got[len(got)-1] != searchevents.TypeVideoUpsert {
		t.Fatalf("delivery order = %v, want reconcile.begin, pages..., reconcile.end, video.upsert", want)
	}
	last := sender.delivered[len(sender.delivered)-1]
	if !json.Valid(last.Payload) || !containsID(last.Payload, fresh) {
		t.Fatalf("last delivered event is not the fresh video's upsert: %s", last.Payload)
	}
}

func containsID(payload json.RawMessage, id uuid.UUID) bool {
	var p struct {
		Video struct {
			ID uuid.UUID `json:"id"`
		} `json:"video"`
	}
	return json.Unmarshal(payload, &p) == nil && p.Video.ID == id
}

// TestSearchOutboxConcurrentDrainersDeliverInEnqueueOrder: two api instances
// drain the same outbox. Leases keep their claims disjoint, but disjoint is not
// ordered -- instance B taking rows 6-10 while A is still sending 1-5 lets B's
// events land first. The receiver must see the queue in id order regardless of
// how many drainers there are.
func TestSearchOutboxConcurrentDrainersDeliverInEnqueueOrder(t *testing.T) {
	st := orderStore(t)
	q := st.Queries()
	ctx := context.Background()

	const total = 40
	marker := "order-race-" + uuid.NewString()
	for i := range total {
		if err := q.EnqueueSearchEvent(ctx, sqlcgen.EnqueueSearchEventParams{
			EventType: marker, Payload: []byte(fmt.Sprintf(`{"seq":%d}`, i)),
		}); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}
	sender := &orderSender{delay: 15 * time.Millisecond}
	pending := func() int {
		var n int
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM search_outbox WHERE event_type = $1 AND state = 'pending'`, marker).Scan(&n); err != nil {
			t.Errorf("count pending: %v", err)
			return 0
		}
		return n
	}
	// Each drainer runs until the queue is EMPTY, not for a fixed number of
	// passes: a slow runner must not end the test early with rows undelivered.
	deadline := time.Now().Add(60 * time.Second)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := searchevents.NewDrainer(drainRepo(st), sender, nil)
			for pending() > 0 {
				if time.Now().After(deadline) {
					t.Errorf("queue not empty after 60 s: %d pending", pending())
					return
				}
				if _, err := d.Drain(ctx, 5); err != nil {
					t.Errorf("drain: %v", err)
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}
	wg.Wait()

	sender.mu.Lock()
	defer sender.mu.Unlock()
	if len(sender.delivered) != total {
		t.Fatalf("delivered %d events, want %d (each exactly once)", len(sender.delivered), total)
	}
	for i, e := range sender.delivered {
		var p struct{ Seq int }
		if err := json.Unmarshal(e.Payload, &p); err != nil || p.Seq != i {
			t.Fatalf("delivery %d carried seq %d: two drainers interleaved the queue out of order", i, p.Seq)
		}
	}
}

// TestSearchOutboxHeadOfLineReleasesOnDeadLetterAndRejection pins down what does
// and does not hold the queue, at the claim itself:
//   - a row backing off after a TRANSPORT failure holds back everything after it;
//   - a row the receiver REJECTED individually does not (the receiver already
//     applied the events behind it, and a deterministic rejection would
//     otherwise stall the whole queue until it dead-letters);
//   - a dead-lettered row is no longer pending and releases the queue.
func TestSearchOutboxHeadOfLineReleasesOnDeadLetterAndRejection(t *testing.T) {
	st := orderStore(t)
	q := st.Queries()
	repo := st.SearchOutboxRepository()
	ctx := context.Background()

	marker := "hol-" + uuid.NewString()
	for range 2 {
		if err := q.EnqueueSearchEvent(ctx, sqlcgen.EnqueueSearchEventParams{EventType: marker, Payload: []byte(`{}`)}); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}
	var head, tail int64
	if err := st.Pool.QueryRow(ctx, `SELECT min(id), max(id) FROM search_outbox WHERE event_type = $1`, marker).Scan(&head, &tail); err != nil {
		t.Fatalf("ids: %v", err)
	}
	claim := func() []int64 {
		t.Helper()
		rows, err := repo.ClaimDueSearchEvents(ctx, sqlcgen.ClaimDueSearchEventsParams{BatchSize: 10, LeaseSeconds: 1})
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		ids := make([]int64, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		// Hand every claimed row straight back so the next step starts clean.
		_, _ = st.Pool.Exec(ctx, `UPDATE search_outbox SET next_attempt_at = now() WHERE id = ANY($1)`, ids)
		return ids
	}
	reschedule := func(holds bool) {
		t.Helper()
		if err := q.RescheduleSearchEvent(ctx, sqlcgen.RescheduleSearchEventParams{
			ID: head, NextAttemptAt: time.Now().Add(time.Hour), LastError: "x", HoldsOrder: holds,
		}); err != nil {
			t.Fatalf("reschedule: %v", err)
		}
	}

	reschedule(true)
	if got := claim(); len(got) != 0 {
		t.Fatalf("claimed %v while row %d was backing off after a transport failure", got, head)
	}
	reschedule(false)
	if got := claim(); !slices.Equal(got, []int64{tail}) {
		t.Fatalf("claimed %v, want [%d]: a receiver-rejected row must not hold the queue", got, tail)
	}
	// Once the rejected row is retried it is IN FLIGHT again: its lease must
	// hold the queue like any other, or a second drainer sends the tail first.
	if _, err := st.Pool.Exec(ctx, `UPDATE search_outbox SET next_attempt_at = now() WHERE id = $1`, head); err != nil {
		t.Fatalf("elapse: %v", err)
	}
	inFlight, err := repo.ClaimDueSearchEvents(ctx, sqlcgen.ClaimDueSearchEventsParams{BatchSize: 1, LeaseSeconds: 300})
	if err != nil || len(inFlight) != 1 || inFlight[0].ID != head {
		t.Fatalf("retry claim = %+v, %v; want the rejected row alone", inFlight, err)
	}
	if got := claim(); len(got) != 0 {
		t.Fatalf("claimed %v while the retried row %d was in flight", got, head)
	}
	reschedule(true)
	if err := q.DeadLetterSearchEvent(ctx, sqlcgen.DeadLetterSearchEventParams{ID: head, LastError: "gave up"}); err != nil {
		t.Fatalf("dead-letter: %v", err)
	}
	if got := claim(); !slices.Equal(got, []int64{tail}) {
		t.Fatalf("claimed %v, want [%d]: a dead-lettered head must release the queue", got, tail)
	}
}

// TestSearchOutboxRejectedRequestDoesNotHoldTheQueue: the receiver ANSWERED and
// refused a whole request (a lone reconcile.page over its body limit -> 413).
// That is deterministic; holding the queue behind it would stop every later
// event until it dead-letters hours later. Uses the real client error type, so
// it also pins searchclient.HTTPError to the interface the drainer reads.
func TestSearchOutboxRejectedRequestDoesNotHoldTheQueue(t *testing.T) {
	st := orderStore(t)
	q := st.Queries()
	ctx := context.Background()

	marker := "rejected-" + uuid.NewString()
	for i := range 2 {
		if err := q.EnqueueSearchEvent(ctx, sqlcgen.EnqueueSearchEventParams{
			EventType: marker, Payload: []byte(fmt.Sprintf(`{"seq":%d}`, i)),
		}); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}
	sender := &statusOnceSender{status: 413, next: &orderSender{}}
	d := searchevents.NewDrainer(drainRepo(st), sender, nil)
	if _, err := d.Drain(ctx, 1); err == nil {
		t.Fatal("the 413 must surface")
	}
	if _, err := d.Drain(ctx, 200); err != nil {
		t.Fatalf("drain: %v", err)
	}
	got := sender.next.delivered
	if len(got) != 1 || string(got[0].Payload) != `{"seq": 1}` && string(got[0].Payload) != `{"seq":1}` {
		t.Fatalf("delivered %+v, want only the event behind the rejected one", got)
	}
}

type statusOnceSender struct {
	status int
	used   bool
	next   *orderSender
}

func (s *statusOnceSender) SendEvents(ctx context.Context, b searchevents.EventBatch) (searchevents.EventBatchResult, error) {
	if !s.used {
		s.used = true
		return searchevents.EventBatchResult{}, &searchclient.HTTPError{Status: s.status}
	}
	return s.next.SendEvents(ctx, b)
}
