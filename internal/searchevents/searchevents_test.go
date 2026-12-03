package searchevents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeOutbox implements OutboxRepository + DrainRepository in memory.
type fakeOutbox struct {
	enqueued  []sqlcgen.EnqueueSearchEventParams
	enqErr    error
	enqCalls  int
	failEnqAt int

	docs      map[uuid.UUID]sqlcgen.GetVideoSearchDocRow
	docErr    error
	allDocs   []sqlcgen.ListVideoSearchDocsPageRow
	pageCalls int

	due             []sqlcgen.ClaimDueSearchEventsRow
	claimErr        error
	sawLeaseSeconds int32
	delivered       []int64
	rescheduled     map[int64]sqlcgen.RescheduleSearchEventParams
	deadLettered    map[int64]string
	released        []int64
	head            []sqlcgen.SearchOutboxHeadRow

	purgeCalls []string
	purgeErr   error
}

func newFakeOutbox() *fakeOutbox {
	return &fakeOutbox{
		docs:         map[uuid.UUID]sqlcgen.GetVideoSearchDocRow{},
		rescheduled:  map[int64]sqlcgen.RescheduleSearchEventParams{},
		deadLettered: map[int64]string{},
	}
}

func (f *fakeOutbox) EnqueueSearchEvent(_ context.Context, a sqlcgen.EnqueueSearchEventParams) error {
	f.enqCalls++
	if f.enqErr != nil && (f.failEnqAt == 0 || f.enqCalls == f.failEnqAt) {
		return f.enqErr
	}
	f.enqueued = append(f.enqueued, a)
	return nil
}

func (f *fakeOutbox) GetVideoSearchDoc(_ context.Context, id uuid.UUID) (sqlcgen.GetVideoSearchDocRow, error) {
	if f.docErr != nil {
		return sqlcgen.GetVideoSearchDocRow{}, f.docErr
	}
	row, ok := f.docs[id]
	if !ok {
		return sqlcgen.GetVideoSearchDocRow{}, errors.New("not found")
	}
	return row, nil
}

// PurgeUserSearchOutbox mirrors the SQL semantics of the real query exactly:
// equality on the TOP-LEVEL payload user_id (so a nested owner_id never
// matches), and the user.suppress / user.history_deleted exclusion that keeps
// the erasure instructions themselves alive. A fake that skipped either rule
// would let a handler test pass while the real erasure over- or under-deleted.
func (f *fakeOutbox) PurgeUserSearchOutbox(_ context.Context, userID string) (int64, error) {
	if f.purgeErr != nil {
		return 0, f.purgeErr
	}
	f.purgeCalls = append(f.purgeCalls, userID)
	kept := make([]sqlcgen.EnqueueSearchEventParams, 0, len(f.enqueued))
	var n int64
	for _, e := range f.enqueued {
		if outboxRowIsPurgeable(e, userID) {
			n++
			continue
		}
		kept = append(kept, e)
	}
	f.enqueued = kept
	return n, nil
}

// outboxRowIsPurgeable is the fake's copy of the WHERE clause in
// PurgeUserSearchOutbox.
func outboxRowIsPurgeable(e sqlcgen.EnqueueSearchEventParams, userID string) bool {
	if e.EventType == TypeUserSuppress || e.EventType == TypeUserHistoryDel {
		return false
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(e.Payload, &payload); err != nil {
		return false
	}
	raw, ok := payload["user_id"]
	if !ok {
		return false
	}
	var got string
	if err := json.Unmarshal(raw, &got); err != nil {
		return false
	}
	return got == userID
}

func (f *fakeOutbox) ListVideoSearchDocsPage(_ context.Context, a sqlcgen.ListVideoSearchDocsPageParams) ([]sqlcgen.ListVideoSearchDocsPageRow, error) {
	f.pageCalls++
	sorted := append([]sqlcgen.ListVideoSearchDocsPageRow{}, f.allDocs...)
	sort.Slice(sorted, func(i, j int) bool {
		return bytes.Compare(sorted[i].ID[:], sorted[j].ID[:]) < 0
	})
	var out []sqlcgen.ListVideoSearchDocsPageRow
	for _, r := range sorted {
		if bytes.Compare(r.ID[:], a.After[:]) > 0 {
			out = append(out, r)
		}
		if len(out) >= int(a.PageSize) {
			break
		}
	}
	return out, nil
}

// ClaimDueSearchEvents records the lease it was asked for so a test can assert
// the drainer requests one at all.
func (f *fakeOutbox) ClaimDueSearchEvents(_ context.Context, arg sqlcgen.ClaimDueSearchEventsParams) ([]sqlcgen.ClaimDueSearchEventsRow, error) {
	f.sawLeaseSeconds = arg.LeaseSeconds
	if f.claimErr != nil {
		return nil, f.claimErr
	}
	if int(arg.BatchSize) < len(f.due) {
		return f.due[:arg.BatchSize], nil
	}
	return f.due, nil
}

func (f *fakeOutbox) MarkSearchEventDelivered(_ context.Context, id int64) error {
	f.delivered = append(f.delivered, id)
	return nil
}

func (f *fakeOutbox) RescheduleSearchEvent(_ context.Context, a sqlcgen.RescheduleSearchEventParams) error {
	f.rescheduled[a.ID] = a
	return nil
}

func (f *fakeOutbox) DeadLetterSearchEvent(_ context.Context, a sqlcgen.DeadLetterSearchEventParams) error {
	f.deadLettered[a.ID] = a.LastError
	return nil
}

func (f *fakeOutbox) SearchOutboxHead(context.Context) ([]sqlcgen.SearchOutboxHeadRow, error) {
	return f.head, nil
}

func (f *fakeOutbox) ReleaseSearchEvents(_ context.Context, ids []int64) error {
	f.released = append(f.released, ids...)
	return nil
}

// fakeSender records batches and returns a canned result/err. sent keeps every
// batch, not just the last, because one Drain may now issue several requests.
type fakeSender struct {
	result EventBatchResult
	err    error
	calls  int
	last   EventBatch
	sent   []EventBatch
}

func (s *fakeSender) SendEvents(_ context.Context, b EventBatch) (EventBatchResult, error) {
	s.calls++
	s.last = b
	s.sent = append(s.sent, b)
	return s.result, s.err
}

type fakeMetrics struct{ enqueue, deadLetter map[string]int }

func newFakeMetrics() *fakeMetrics {
	return &fakeMetrics{enqueue: map[string]int{}, deadLetter: map[string]int{}}
}
func (m *fakeMetrics) IncSearchEnqueueFailure(t string) { m.enqueue[t]++ }
func (m *fakeMetrics) IncSearchDeadLetter(t string)     { m.deadLetter[t]++ }

// --- enqueuer tests ---

func TestEnqueueVideoUpsertBuildsFullDoc(t *testing.T) {
	repo := newFakeOutbox()
	id := uuid.New()
	cat := "15"
	lic := "7"
	dur := int32(120)
	repo.docs[id] = sqlcgen.GetVideoSearchDocRow{
		ID: id, ChannelID: uuid.New(), Title: "Hello", Description: "desc",
		Privacy: "public", State: "published", Category: &cat, License: &lic, DurationSeconds: &dur,
		ChannelHandle: "ada", ChannelName: "Ada", OwnerID: uuid.New(),
		Views: 42, Likes: 7, Tags: []string{"go", "concurrency"},
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	enq := NewEnqueuer(repo, testLogger())
	enq.EnqueueVideoUpsert(context.Background(), id)

	if len(repo.enqueued) != 1 {
		t.Fatalf("enqueued = %d, want 1", len(repo.enqueued))
	}
	ev := repo.enqueued[0]
	if ev.EventType != TypeVideoUpsert {
		t.Fatalf("type = %q, want %q", ev.EventType, TypeVideoUpsert)
	}
	var p videoUpsertPayload
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if p.Video.Title != "Hello" || p.Video.Views != 42 || p.Video.Likes != 7 {
		t.Errorf("doc = %+v", p.Video)
	}
	if p.Video.Kind != "local" || len(p.Video.Tags) != 2 {
		t.Errorf("kind/tags = %q / %v", p.Video.Kind, p.Video.Tags)
	}
	if p.Video.PublishedAt == nil {
		t.Errorf("published_at should be set for a published video")
	}
	// license rides the doc: the search service filters on it, and it is only
	// ever populated from this projection.
	if p.Video.License == nil || *p.Video.License != "7" {
		t.Errorf("license = %v, want 7", p.Video.License)
	}
}

func TestEnqueueVideoUpsertMissingDocMeteredNotFatal(t *testing.T) {
	repo := newFakeOutbox()
	m := newFakeMetrics()
	enq := NewEnqueuer(repo, testLogger(), WithMetrics(m))
	enq.EnqueueVideoUpsert(context.Background(), uuid.New()) // no doc seeded
	if len(repo.enqueued) != 0 {
		t.Fatalf("enqueued = %d, want 0", len(repo.enqueued))
	}
	if m.enqueue[TypeVideoUpsert] != 1 {
		t.Errorf("enqueue-failure metric = %d, want 1", m.enqueue[TypeVideoUpsert])
	}
}

func TestEnqueueUserPurgeEmitsSuppressAndHistory(t *testing.T) {
	repo := newFakeOutbox()
	enq := NewEnqueuer(repo, testLogger())
	uid := uuid.New()
	enq.EnqueueUserPurge(context.Background(), uid)
	if len(repo.enqueued) != 2 {
		t.Fatalf("enqueued = %d, want 2", len(repo.enqueued))
	}
	if repo.enqueued[0].EventType != TypeUserSuppress || repo.enqueued[1].EventType != TypeUserHistoryDel {
		t.Fatalf("types = %q, %q", repo.enqueued[0].EventType, repo.enqueued[1].EventType)
	}
	var sp userSuppressPayload
	_ = json.Unmarshal(repo.enqueued[0].Payload, &sp)
	if !sp.Unlisted || sp.UserID != uid {
		t.Errorf("suppress = %+v", sp)
	}
	var hp userHistoryDeletedPayload
	_ = json.Unmarshal(repo.enqueued[1].Payload, &hp)
	if hp.Scope != HistoryScopeAll {
		t.Errorf("history scope = %q, want all", hp.Scope)
	}
}

func TestNilEnqueuerIsNoop(t *testing.T) {
	var enq *Enqueuer
	// Must not panic.
	enq.EnqueueVideoUpsert(context.Background(), uuid.New())
	enq.EnqueueVideoSuppress(context.Background(), uuid.New(), SuppressDeleted)
	enq.EnqueueConfigUpdated(context.Background(), SearchConfig{})
	enq.EnqueueBehavioral(context.Background(), TypeVideoWatchProg, json.RawMessage(`{}`))
	if err := enq.enqueueWithError(context.Background(), TypeReconcileBegin, make(chan int)); err != nil {
		t.Errorf("disabled enqueue: %v", err)
	}
}

func TestRequestEnqueueFailureRemainsBestEffort(t *testing.T) {
	repo := newFakeOutbox()
	repo.enqErr = errors.New("outbox unavailable")
	metrics := newFakeMetrics()
	enq := NewEnqueuer(repo, testLogger(), WithMetrics(metrics))
	enq.EnqueueVideoSuppress(context.Background(), uuid.New(), SuppressDeleted)
	enq.EnqueueBehavioral(context.Background(), TypeVideoWatchProg, json.RawMessage(`{}`))
	if len(repo.enqueued) != 0 || repo.enqCalls != 2 {
		t.Errorf("enqueue calls/persisted = %d/%d, want 2/0", repo.enqCalls, len(repo.enqueued))
	}
	if metrics.enqueue[TypeVideoSuppress] != 1 || metrics.enqueue[TypeVideoWatchProg] != 1 {
		t.Errorf("enqueue failures = %v, want one per request-path event", metrics.enqueue)
	}
}

func TestRunReconcileEmitsBeginPagesEnd(t *testing.T) {
	repo := newFakeOutbox()
	for i := 0; i < 3; i++ {
		repo.allDocs = append(repo.allDocs, sqlcgen.ListVideoSearchDocsPageRow{
			ID: uuid.New(), Title: "v", Privacy: "public", State: "published",
			CreatedAt: time.Now(), UpdatedAt: time.Now(), Tags: []string{},
		})
	}
	enq := NewEnqueuer(repo, testLogger())
	if err := enq.RunReconcile(context.Background(), 2); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	// begin + page(2) + page(1) + end = 4 events (pageSize 2 over 3 docs).
	if len(repo.enqueued) != 4 {
		t.Fatalf("events = %d, want 4: %v", len(repo.enqueued), types(repo.enqueued))
	}
	if repo.enqueued[0].EventType != TypeReconcileBegin {
		t.Errorf("first = %q, want begin", repo.enqueued[0].EventType)
	}
	last := repo.enqueued[len(repo.enqueued)-1]
	if last.EventType != TypeReconcileEnd {
		t.Fatalf("last = %q, want end", last.EventType)
	}
	var end reconcileEndPayload
	_ = json.Unmarshal(last.Payload, &end)
	if end.Total != 3 {
		t.Errorf("total = %d, want 3", end.Total)
	}
}

func TestRunReconcileStopsOnEnqueueFailure(t *testing.T) {
	for _, tt := range []struct {
		name      string
		failAt    int
		pageCalls int
		eventType string
	}{
		{"begin", 1, 0, TypeReconcileBegin},
		{"first page", 2, 1, TypeReconcilePage},
		{"middle page", 3, 2, TypeReconcilePage},
		{"last page", 4, 3, TypeReconcilePage},
		{"end", 5, 3, TypeReconcileEnd},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := newFakeOutbox()
			for i := 0; i < 5; i++ {
				repo.allDocs = append(repo.allDocs, sqlcgen.ListVideoSearchDocsPageRow{
					ID: uuid.New(), Privacy: "public", State: "published",
				})
			}
			wantErr := errors.New("outbox unavailable")
			repo.enqErr, repo.failEnqAt = wantErr, tt.failAt
			metrics := newFakeMetrics()
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			enq := NewEnqueuer(repo, logger, WithMetrics(metrics))
			if err := enq.RunReconcile(context.Background(), 2); !errors.Is(err, wantErr) {
				t.Errorf("reconcile error = %v, want %v", err, wantErr)
			}
			if repo.enqCalls != tt.failAt || len(repo.enqueued) != tt.failAt-1 {
				t.Errorf("enqueue calls/persisted = %d/%d, want %d/%d", repo.enqCalls, len(repo.enqueued), tt.failAt, tt.failAt-1)
			}
			if repo.pageCalls != tt.pageCalls {
				t.Errorf("page reads = %d, want %d", repo.pageCalls, tt.pageCalls)
			}
			for _, event := range repo.enqueued {
				if event.EventType == TypeReconcileEnd {
					t.Error("reconcile.end persisted after an enqueue failure")
				}
			}
			if metrics.enqueue[tt.eventType] != 1 || !bytes.Contains(logs.Bytes(), []byte(wantErr.Error())) {
				t.Errorf("enqueue failure must be logged and metered: metrics=%v logs=%s", metrics.enqueue, logs.String())
			}
		})
	}
}

func TestRunReconcileEmptyAndDisabled(t *testing.T) {
	var disabled *Enqueuer
	if err := disabled.RunReconcile(context.Background(), 0); err != nil {
		t.Fatalf("disabled reconcile: %v", err)
	}
	repo := newFakeOutbox()
	if err := NewEnqueuer(repo, testLogger()).RunReconcile(context.Background(), 0); err != nil {
		t.Fatalf("empty reconcile: %v", err)
	}
	if len(repo.enqueued) != 2 || repo.enqueued[0].EventType != TypeReconcileBegin || repo.enqueued[1].EventType != TypeReconcileEnd {
		t.Fatalf("events = %v, want begin and end", types(repo.enqueued))
	}
	var end reconcileEndPayload
	if err := json.Unmarshal(repo.enqueued[1].Payload, &end); err != nil || end.Total != 0 {
		t.Errorf("end = %+v, %v; want zero total", end, err)
	}
}

func types(evs []sqlcgen.EnqueueSearchEventParams) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.EventType
	}
	return out
}

// --- drainer tests ---

func dueRows(n int) []sqlcgen.ClaimDueSearchEventsRow {
	rows := make([]sqlcgen.ClaimDueSearchEventsRow, n)
	for i := range rows {
		rows[i] = sqlcgen.ClaimDueSearchEventsRow{
			ID: int64(i + 1), EventID: uuid.New(), EventType: TypeVideoUpsert,
			Payload: []byte(`{}`), CreatedAt: time.Now(),
		}
	}
	return rows
}

func TestDrainHappyMarksAllDelivered(t *testing.T) {
	repo := newFakeOutbox()
	repo.due = dueRows(3)
	sender := &fakeSender{result: EventBatchResult{Accepted: 3}}
	d := NewDrainer(repo, sender, testLogger())
	n, err := d.Drain(context.Background(), 200)
	if err != nil || n != 3 {
		t.Fatalf("drain = %d, %v; want 3, nil", n, err)
	}
	if len(repo.delivered) != 3 {
		t.Errorf("delivered = %v, want 3", repo.delivered)
	}
	if sender.last.Events[0].SchemaVersion != SchemaVersion {
		t.Errorf("schema_version not stamped")
	}
}

// A claimed batch whose payloads exceed the per-request budget must be split
// across several requests, each within the budget. Before this, one Drain sent
// everything in a single request: on a real catalogue that was megabytes of
// reconcile pages, the receiver answered 413, and the whole batch — including
// small unrelated events sharing it — retried to the cap and dead-lettered, so
// search silently never indexed.
func TestDrainSplitsOversizedBatchAcrossRequests(t *testing.T) {
	const (
		rowPayload = 300 << 10 // 300 KiB each
		rowCount   = 8         // 2.4 MiB total, well over the 1 MiB budget
	)
	repo := newFakeOutbox()
	repo.due = dueRows(rowCount)
	for i := range repo.due {
		repo.due[i].Payload, _ = json.Marshal(strings.Repeat("x", rowPayload-2))
	}
	sender := &fakeSender{result: EventBatchResult{Accepted: rowCount}}
	d := NewDrainer(repo, sender, testLogger())

	n, err := d.Drain(context.Background(), 200)
	if err != nil {
		t.Fatalf("drain error: %v", err)
	}
	if n != rowCount {
		t.Fatalf("delivered = %d, want %d", n, rowCount)
	}
	if sender.calls < 2 {
		t.Fatalf("sent %d request(s); an oversized batch must be split", sender.calls)
	}

	seen := 0
	for i, b := range sender.sent {
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		size := len(raw)
		seen += len(b.Events)
		// A lone row over budget is allowed through (it cannot be split); any
		// request carrying more than one event must respect the budget.
		if len(b.Events) > 1 && size > maxRequestPayloadBytes {
			t.Errorf("request %d carried %d bytes over %d events, budget %d",
				i, size, len(b.Events), maxRequestPayloadBytes)
		}
	}
	if seen != rowCount {
		t.Errorf("requests carried %d events in total, want %d", seen, rowCount)
	}
}

// A single event larger than the budget is still attempted, alone, so it
// dead-letters on its own rather than taking unrelated events down with it.
func TestDrainSendsAnOversizedSingleEventAlone(t *testing.T) {
	repo := newFakeOutbox()
	repo.due = dueRows(3)
	repo.due[1].Payload, _ = json.Marshal(strings.Repeat("x", 2*maxRequestPayloadBytes))
	sender := &fakeSender{result: EventBatchResult{Accepted: 3}}
	d := NewDrainer(repo, sender, testLogger())

	if _, err := d.Drain(context.Background(), 200); err != nil {
		t.Fatalf("drain error: %v", err)
	}
	for _, b := range sender.sent {
		for _, e := range b.Events {
			if len(e.Payload) > maxRequestPayloadBytes && len(b.Events) != 1 {
				t.Fatalf("oversized event shared a request with %d others", len(b.Events)-1)
			}
		}
	}
}

func TestDrainPerEventFailureRetriesOnlyThatOne(t *testing.T) {
	repo := newFakeOutbox()
	repo.due = dueRows(3)
	badID := repo.due[1].EventID
	sender := &fakeSender{result: EventBatchResult{
		Accepted: 2,
		Failed:   []FailedEvent{{EventID: badID, Code: "bad", Message: "nope"}},
	}}
	d := NewDrainer(repo, sender, testLogger())
	n, _ := d.Drain(context.Background(), 200)
	if n != 2 {
		t.Fatalf("delivered = %d, want 2", n)
	}
	if _, ok := repo.rescheduled[2]; !ok {
		t.Errorf("row 2 should be rescheduled, got %v", repo.rescheduled)
	}
	// The receiver applied rows 1 and 3 regardless, and a deterministic
	// rejection must not stall every later event until it dead-letters.
	if repo.rescheduled[2].HoldsOrder {
		t.Error("an individually rejected event must not hold the queue")
	}
}

func TestDrainTransportFailureReschedulesWholeBatch(t *testing.T) {
	repo := newFakeOutbox()
	repo.due = dueRows(2)
	sender := &fakeSender{err: errors.New("connection refused")}
	d := NewDrainer(repo, sender, testLogger())
	n, err := d.Drain(context.Background(), 200)
	if err == nil || n != 0 {
		t.Fatalf("drain = %d, %v; want 0, err", n, err)
	}
	if len(repo.rescheduled) != 2 {
		t.Errorf("rescheduled = %d, want 2", len(repo.rescheduled))
	}
	for id, r := range repo.rescheduled {
		if !r.HoldsOrder {
			t.Errorf("row %d was never received; it must hold every later event behind it", id)
		}
	}
}

// TestDrainStopsAtTheFirstTransportFailure: one claim split across several
// requests. When the first request fails, its rows back off -- and sending the
// later requests anyway would deliver later events ahead of them, the exact
// overtaking vidra-core#267 is about. The unsent rows are released, not
// rescheduled: they were never attempted.
func TestDrainStopsAtTheFirstTransportFailure(t *testing.T) {
	repo := newFakeOutbox()
	repo.due = dueRows(8)
	for i := range repo.due {
		repo.due[i].Payload, _ = json.Marshal(strings.Repeat("x", 300<<10))
	}
	sender := &fakeSender{err: errors.New("connection refused")}
	n, err := NewDrainer(repo, sender, testLogger()).Drain(context.Background(), 200)
	if err == nil || n != 0 {
		t.Fatalf("drain = %d, %v; want 0, err", n, err)
	}
	if sender.calls != 1 {
		t.Fatalf("sent %d requests after the first failed; later events would overtake the failed ones", sender.calls)
	}
	sent := len(sender.sent[0].Events)
	if len(repo.rescheduled) != sent {
		t.Errorf("rescheduled %d rows, want the %d that were sent", len(repo.rescheduled), sent)
	}
	if len(repo.released) != len(repo.due)-sent {
		t.Errorf("released %v, want the %d unsent rows", repo.released, len(repo.due)-sent)
	}
	for _, id := range repo.released {
		if _, ok := repo.rescheduled[id]; ok || id <= int64(sent) {
			t.Errorf("row %d was both sent and released", id)
		}
	}
}

func TestDrainDeadLettersAfterCap(t *testing.T) {
	repo := newFakeOutbox()
	rows := dueRows(1)
	rows[0].Attempts = maxDrainAttempts - 1 // one more failure hits the cap
	repo.due = rows
	sender := &fakeSender{err: errors.New("boom")}
	m := newFakeMetrics()
	d := NewDrainer(repo, sender, testLogger(), WithDrainMetrics(m))
	_, _ = d.Drain(context.Background(), 200)
	if _, ok := repo.deadLettered[1]; !ok {
		t.Fatalf("row should be dead-lettered, got %v", repo.deadLettered)
	}
	if m.deadLetter[TypeVideoUpsert] != 1 {
		t.Errorf("dead-letter metric = %d, want 1", m.deadLetter[TypeVideoUpsert])
	}
}

func TestDrainBackoffDoublesAndCaps(t *testing.T) {
	if got := drainBackoff(1); got != drainBaseBackoff {
		t.Errorf("attempt 1 = %v, want %v", got, drainBaseBackoff)
	}
	if got := drainBackoff(2); got != 2*drainBaseBackoff {
		t.Errorf("attempt 2 = %v, want %v", got, 2*drainBaseBackoff)
	}
	if got := drainBackoff(20); got != maxDrainBackoff {
		t.Errorf("attempt 20 = %v, want cap %v", got, maxDrainBackoff)
	}
}

// TestPurgeUserEventsPassesSubjectAndSurfacesFailure: the erasure hands the SQL
// the caller's id verbatim, and — unlike every other method on this type — it
// does NOT swallow a repository failure. There is no reconcile sweep that
// re-erases, so a silently dropped erasure would leave the data and report
// success.
func TestPurgeUserEventsPassesSubjectAndSurfacesFailure(t *testing.T) {
	repo := newFakeOutbox()
	enq := NewEnqueuer(repo, testLogger())
	uid := uuid.New()

	enq.EnqueueBehavioral(context.Background(), TypeSearchSubmitted,
		json.RawMessage(`{"query":"secret","user_id":"`+uid.String()+`"}`))
	enq.EnqueueUserHistoryDeleted(context.Background(), uid, HistoryScopeSearch)

	n, err := enq.PurgeUserEvents(context.Background(), uid)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if n != 1 {
		t.Errorf("purged %d rows, want 1 (the data row only)", n)
	}
	if len(repo.purgeCalls) != 1 || repo.purgeCalls[0] != uid.String() {
		t.Errorf("purge calls = %v, want [%s]", repo.purgeCalls, uid)
	}
	if len(repo.enqueued) != 1 || repo.enqueued[0].EventType != TypeUserHistoryDel {
		t.Errorf("remaining rows = %+v, want only the user.history_deleted instruction", repo.enqueued)
	}

	repo.purgeErr = errors.New("boom")
	if _, err := enq.PurgeUserEvents(context.Background(), uid); err == nil {
		t.Error("a failed erasure returned nil: the caller would report success having deleted nothing")
	}
}

// TestNilEnqueuerPurgeIsNoop: call sites are wired unconditionally, so a nil
// enqueuer must not panic on the erasure path either.
func TestNilEnqueuerPurgeIsNoop(t *testing.T) {
	var enq *Enqueuer
	if n, err := enq.PurgeUserEvents(context.Background(), uuid.New()); n != 0 || err != nil {
		t.Errorf("nil purge = (%d, %v), want (0, nil)", n, err)
	}
}

// statusErr stands in for searchclient.HTTPError, which this package cannot
// import (searchclient imports searchevents).
type statusErr int

func (e statusErr) Error() string   { return fmt.Sprintf("searchclient: status %d", int(e)) }
func (e statusErr) HTTPStatus() int { return int(e) }

// TestDrainRequestRejectionDoesNotHoldTheQueue: a whole request the receiver
// ANSWERED and refused is deterministic -- a lone reconcile.page over the body
// limit (413), a framing 400. Holding the queue behind it would stop every
// later event until it dead-letters, hours later. 408/429 mean "later" and
// keep holding, as do transport failures and 5xx.
func TestDrainRequestRejectionDoesNotHoldTheQueue(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		hold bool
	}{
		{"413 payload too large", statusErr(413), false},
		{"400 bad request", fmt.Errorf("wrapped: %w", statusErr(400)), false},
		{"422 unprocessable", statusErr(422), false},
		{"401 HMAC clock skew", statusErr(401), true},
		{"403 secret rotation", statusErr(403), true},
		{"404 proxy mid-rollout", statusErr(404), true},
		{"408 request timeout", statusErr(408), true},
		{"429 too many requests", statusErr(429), true},
		{"500 via status", statusErr(500), true},
		{"5xx as plain error", errors.New("searchclient: POST /internal/v1/events: status 503"), true},
		{"network", errors.New("dial tcp: connection refused"), true},
		{"unencodable row", unencodable(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeOutbox()
			repo.due = dueRows(1)
			sender := &fakeSender{err: tc.err}
			if _, err := NewDrainer(repo, sender, testLogger()).Drain(context.Background(), 200); err == nil {
				t.Fatal("a failed request must surface its error")
			}
			r, ok := repo.rescheduled[1]
			if !ok {
				t.Fatalf("row not rescheduled: %v", repo.rescheduled)
			}
			if r.HoldsOrder != tc.hold {
				t.Errorf("HoldsOrder = %v, want %v", r.HoldsOrder, tc.hold)
			}
		})
	}
}

// TestDrainContinuesPastANonHoldingRequestFailure: a 413 on one request does
// not hold the queue, so the requests after it in the same drain still go out.
func TestDrainContinuesPastANonHoldingRequestFailure(t *testing.T) {
	repo := newFakeOutbox()
	repo.due = dueRows(2)
	repo.due[0].Payload, _ = json.Marshal(strings.Repeat("x", 2*maxRequestPayloadBytes))
	sender := &seqSender{errs: []error{statusErr(413), nil}}
	n, _ := NewDrainer(repo, sender, testLogger()).Drain(context.Background(), 200)
	if sender.calls != 2 || n != 1 {
		t.Fatalf("calls=%d delivered=%d, want 2 and 1", sender.calls, n)
	}
	if len(repo.released) != 0 {
		t.Errorf("released %v after a non-holding failure", repo.released)
	}
}

type seqSender struct {
	errs  []error
	calls int
}

func (s *seqSender) SendEvents(_ context.Context, b EventBatch) (EventBatchResult, error) {
	s.calls++
	if len(s.errs) > 0 {
		err := s.errs[0]
		s.errs = s.errs[1:]
		if err != nil {
			return EventBatchResult{}, err
		}
	}
	return EventBatchResult{Accepted: len(b.Events)}, nil
}

// cancelSender cancels the drain's context mid-request, as a shutdown does.
type cancelSender struct{ cancel context.CancelFunc }

func (s *cancelSender) SendEvents(ctx context.Context, _ EventBatch) (EventBatchResult, error) {
	s.cancel()
	return EventBatchResult{}, ctx.Err()
}

// TestDrainShutdownReleasesWithoutSpendingAnAttempt: a deploy cancels the drain
// mid-request. Recording that as a failure with the cancelled ctx used to fail
// silently, leaving the rows to sit out the 300 s lease holding the queue; and
// it is not the rows' failure anyway. They are released, unattempted, through a
// context that is still live.
func TestDrainShutdownReleasesWithoutSpendingAnAttempt(t *testing.T) {
	repo := &ctxCheckingOutbox{fakeOutbox: newFakeOutbox()}
	repo.due = dueRows(2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _ = NewDrainer(repo, &cancelSender{cancel: cancel}, testLogger()).Drain(ctx, 200)
	if len(repo.rescheduled) != 0 {
		t.Errorf("shutdown spent an attempt on %v", repo.rescheduled)
	}
	if len(repo.released) != 2 {
		t.Errorf("released %v, want both rows", repo.released)
	}
	if repo.sawCancelled {
		t.Error("release ran with the cancelled context; it would fail silently")
	}
}

type ctxCheckingOutbox struct {
	*fakeOutbox
	sawCancelled bool
}

func (f *ctxCheckingOutbox) ReleaseSearchEvents(ctx context.Context, ids []int64) error {
	if ctx.Err() != nil {
		f.sawCancelled = true
		return ctx.Err()
	}
	return f.fakeOutbox.ReleaseSearchEvents(ctx, ids)
}

// TestDrainLogsAHeldQueueOnce: an empty claim behind a backing-off head is
// otherwise invisible. It is logged, naming the head, and rate-limited.
func TestDrainLogsAHeldQueueOnce(t *testing.T) {
	repo := newFakeOutbox()
	repo.head = []sqlcgen.SearchOutboxHeadRow{{ID: 42, EventType: TypeReconcileEnd, Attempts: 3,
		NextAttemptAt: time.Now().Add(time.Minute), HoldsOrder: true, Pending: 7}}
	var logs bytes.Buffer
	d := NewDrainer(repo, &fakeSender{}, slog.New(slog.NewTextHandler(&logs, nil)))
	for range 3 {
		if _, err := d.Drain(context.Background(), 200); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Count(logs.String(), "search outbox held"); got != 1 {
		t.Fatalf("held log lines = %d, want 1:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "head_id=42") {
		t.Errorf("log does not name the head row: %s", logs.String())
	}
}

// unencodable is the error json.Marshal really returns for a row whose payload
// is not valid JSON, as the search client would hand it back.
func unencodable() error {
	_, err := json.Marshal(json.RawMessage("{"))
	return err
}
