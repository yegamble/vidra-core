package searchevents

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/vidra/vidra-core/internal/retry"
	"github.com/vidra/vidra-core/internal/store/sqlcgen"
)

// eventLeaseSeconds is how long a claimed row stops being due. Draining the outbox is one batched HTTP POST, so
// the lease only has to outlast one attempt; it is generous rather than tight so
// a worker killed mid-request does not have its row re-claimed while the remote
// side is still processing the first attempt. A crashed worker's row becomes due
// again on its own once the lease elapses -- that is the whole recovery
// mechanism, and it needs no boot-time sweep and no assumption about who else is
// alive.
const eventLeaseSeconds = 300

const (
	// maxDrainAttempts is how many times an event is retried before it is
	// dead-lettered (state 'dead'). MASTER-PLAN §2.3.
	maxDrainAttempts = 10
	// drainBaseBackoff is the first retry delay; it doubles each attempt.
	drainBaseBackoff = 30 * time.Second
	// maxDrainBackoff caps the exponential backoff (MASTER-PLAN §2.3: 30s→1h).
	maxDrainBackoff = time.Hour
	// maxLastErrorLen bounds the stored last_error string.
	maxLastErrorLen = 500
	// maxRequestPayloadBytes bounds ONE HTTP request to the search service.
	//
	// It is deliberately below vidra-search's default HTTP_BODY_LIMIT (2M) so
	// the two sides agree without an operator configuring either. Before this
	// bound existed the drainer sent every claimed row in a single request, and
	// on a real catalogue that request was megabytes of reconcile pages: the
	// receiver answered 413, the WHOLE batch was rescheduled — including small,
	// unrelated events that merely shared it — and after maxDrainAttempts the
	// reconcile dead-lettered. The visible symptom was search that silently
	// never indexed anything, with nothing in the API logs, because the failure
	// was entirely on the delivery side.
	//
	// Raising the receiver's limit alone does not fix it: a request large enough
	// to be accepted is then large enough to exceed the client's send deadline.
	// The payload has to be bounded, not the limit raised.
	maxRequestPayloadBytes = 1 << 20 // 1 MiB
)

// DrainRepository is the outbox data access the drainer needs.
type DrainRepository interface {
	ClaimDueSearchEvents(ctx context.Context, arg sqlcgen.ClaimDueSearchEventsParams) ([]sqlcgen.ClaimDueSearchEventsRow, error)
	MarkSearchEventDelivered(ctx context.Context, id int64) error
	RescheduleSearchEvent(ctx context.Context, arg sqlcgen.RescheduleSearchEventParams) error
	DeadLetterSearchEvent(ctx context.Context, arg sqlcgen.DeadLetterSearchEventParams) error
	ReleaseSearchEvents(ctx context.Context, ids []int64) error
}

// Sender delivers a batched envelope to the search service. searchclient.Client
// satisfies it. A returned error is a TRANSPORT/5xx failure (the whole batch
// retries); per-event problems ride EventBatchResult.Failed on a nil error.
type Sender interface {
	SendEvents(ctx context.Context, batch EventBatch) (EventBatchResult, error)
}

// DrainMetrics receives best-effort dead-letter counts (nil is fine).
type DrainMetrics interface {
	IncSearchDeadLetter(eventType string)
}

// Drainer claims due outbox rows, batches them to the search service, and marks
// them delivered — or reschedules with exponential backoff, dead-lettering after
// the attempt cap. It is driven by runSearchOutboxWorker on a ticker.
type Drainer struct {
	repo    DrainRepository
	sender  Sender
	logger  *slog.Logger
	metrics DrainMetrics
}

// DrainOption customises the Drainer.
type DrainOption func(*Drainer)

// WithDrainMetrics wires the dead-letter counter.
func WithDrainMetrics(m DrainMetrics) DrainOption { return func(d *Drainer) { d.metrics = m } }

// NewDrainer builds a Drainer. logger defaults to slog.Default().
func NewDrainer(repo DrainRepository, sender Sender, logger *slog.Logger, opts ...DrainOption) *Drainer {
	if logger == nil {
		logger = slog.Default()
	}
	d := &Drainer{repo: repo, sender: sender, logger: logger}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// Drain claims up to limit due events and delivers them in one or more batches.
// On a transport/5xx failure the affected batch is rescheduled/dead-lettered; on
// a 200 each event is marked delivered unless the search service reported it in
// Failed[], in which case only that event retries. Returns the number delivered;
// only the claim-query error is surfaced (per-event outcomes are persisted).
//
// The claimed rows are split so that no single request exceeds
// maxRequestPayloadBytes. Row COUNT is not a useful bound on its own: a
// reconcile.page carries a whole page of documents, so a batch of them is orders
// of magnitude larger than the same number of video.upsert events, and an
// unbounded request is rejected outright by the receiver's body limit. See
// maxRequestPayloadBytes.
//
// Requests go out in id order and the drain STOPS at the first transport
// failure: the failed rows now back off, and sending the requests after them
// would deliver later events ahead of earlier ones -- the overtaking the
// head-of-line claim exists to prevent (vidra-core#267). The unsent rows'
// leases are handed back so they follow the failed rows as soon as those are
// delivered, rather than sitting out the whole lease.
func (d *Drainer) Drain(ctx context.Context, limit int32) (int, error) {
	rows, err := d.repo.ClaimDueSearchEvents(ctx, sqlcgen.ClaimDueSearchEventsParams{
		BatchSize:    limit,
		LeaseSeconds: eventLeaseSeconds,
	})
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}

	delivered := 0
	chunks := chunkByPayload(rows, maxRequestPayloadBytes)
	for i, chunk := range chunks {
		n, sendErr := d.sendChunk(ctx, chunk)
		delivered += n
		if sendErr != nil {
			d.release(ctx, chunks[i+1:])
			return delivered, sendErr
		}
	}
	return delivered, nil
}

// release hands back the lease on claimed rows that were never sent.
// Best-effort: if it fails, the rows simply wait out their lease, still in
// order behind the rows that failed.
func (d *Drainer) release(ctx context.Context, unsent [][]sqlcgen.ClaimDueSearchEventsRow) {
	var ids []int64
	for _, chunk := range unsent {
		for _, r := range chunk {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	if err := d.repo.ReleaseSearchEvents(ctx, ids); err != nil {
		d.logger.WarnContext(ctx, "search event lease release failed", "rows", len(ids), "error", err)
	}
}

// sendChunk delivers one payload-bounded group and records each row's outcome.
func (d *Drainer) sendChunk(ctx context.Context, rows []sqlcgen.ClaimDueSearchEventsRow) (int, error) {
	batch := EventBatch{Events: make([]Envelope, 0, len(rows))}
	for _, r := range rows {
		batch.Events = append(batch.Events, envelopeFromRow(r))
	}

	result, sendErr := d.sender.SendEvents(ctx, batch)
	if sendErr != nil {
		msg := sendErr.Error()
		// Nothing was received: these rows hold the queue until they are.
		for _, r := range rows {
			d.recordFailure(ctx, r, msg, true)
		}
		return 0, sendErr
	}

	failed := make(map[uuid.UUID]FailedEvent, len(result.Failed))
	for _, f := range result.Failed {
		failed[f.EventID] = f
	}
	delivered := 0
	for _, r := range rows {
		if f, bad := failed[r.EventID]; bad {
			// Rejected individually: the receiver applied the rest of this
			// request regardless, and holding the queue behind a deterministic
			// rejection would stall every later event until it dead-letters.
			d.recordFailure(ctx, r, f.Code+": "+f.Message, false)
			continue
		}
		if err := d.repo.MarkSearchEventDelivered(ctx, r.ID); err != nil {
			d.logger.WarnContext(ctx, "search event mark-delivered failed", "id", r.ID, "error", err)
			continue
		}
		delivered++
	}
	return delivered, nil
}

func envelopeFromRow(r sqlcgen.ClaimDueSearchEventsRow) Envelope {
	return Envelope{EventID: r.EventID, Type: r.EventType, OccurredAt: r.CreatedAt,
		SchemaVersion: SchemaVersion, Payload: r.Payload}
}

// chunkByPayload splits rows into groups whose encoded request stays under
// budget. A single row larger than the budget is sent alone: it cannot be split
// here, and sending it is strictly better than never attempting it — if the
// receiver rejects it, that row dead-letters on its own instead of taking a
// whole batch of unrelated events down with it, which is what used to happen.
func chunkByPayload(rows []sqlcgen.ClaimDueSearchEventsRow, budget int) [][]sqlcgen.ClaimDueSearchEventsRow {
	var out [][]sqlcgen.ClaimDueSearchEventsRow
	var cur []sqlcgen.ClaimDueSearchEventsRow
	const framing = len(`{"events":[]}`)
	size := framing
	for _, r := range rows {
		raw, err := json.Marshal(envelopeFromRow(r))
		n := len(raw)
		if err != nil {
			// Isolate malformed rows; the sender records their serialization error.
			n = budget + 1
		}
		if len(cur) > 0 {
			n++
		}
		if len(cur) > 0 && size+n > budget {
			out = append(out, cur)
			cur, size = nil, framing
			n--
		}
		cur = append(cur, r)
		size += n
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// recordFailure reschedules with backoff, or dead-letters after the cap.
// holdsOrder says whether later events must wait for this one (see the
// ClaimDueSearchEvents query): true when the receiver never got it.
func (d *Drainer) recordFailure(ctx context.Context, row sqlcgen.ClaimDueSearchEventsRow, msg string, holdsOrder bool) {
	if len(msg) > maxLastErrorLen {
		msg = msg[:maxLastErrorLen]
	}
	attempts := int(row.Attempts) + 1
	if attempts >= maxDrainAttempts {
		if err := d.repo.DeadLetterSearchEvent(ctx, sqlcgen.DeadLetterSearchEventParams{
			ID: row.ID, LastError: msg,
		}); err != nil {
			d.logger.WarnContext(ctx, "search event dead-letter failed", "id", row.ID, "error", err)
			return
		}
		d.logger.WarnContext(ctx, "search event dead-lettered", "id", row.ID, "event_type", row.EventType, "attempts", attempts, "last_error", msg)
		if d.metrics != nil {
			d.metrics.IncSearchDeadLetter(row.EventType)
		}
		return
	}
	_ = d.repo.RescheduleSearchEvent(ctx, sqlcgen.RescheduleSearchEventParams{
		ID:            row.ID,
		NextAttemptAt: time.Now().UTC().Add(drainBackoff(attempts)),
		LastError:     msg,
		HoldsOrder:    holdsOrder,
	})
}

// drainBackoff is drainBaseBackoff * 2^(attempts-1), capped at maxDrainBackoff.
func drainBackoff(attempts int) time.Duration {
	return retry.Backoff(attempts, drainBaseBackoff, maxDrainBackoff)
}
