package searchevents

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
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
	// bookkeepingTimeout bounds the outcome writes (reschedule, dead-letter,
	// lease release) that must still land when the drain's own context has
	// been cancelled -- a shutdown mid-request. See detached.
	bookkeepingTimeout = 5 * time.Second
	// heldLogInterval rate-limits the "queue is held" log line: the drain
	// ticks every 5 s and a held queue can stay held for an hour.
	heldLogInterval = time.Minute
)

// DrainRepository is the outbox data access the drainer needs.
type DrainRepository interface {
	ClaimDueSearchEvents(ctx context.Context, arg sqlcgen.ClaimDueSearchEventsParams) ([]sqlcgen.ClaimDueSearchEventsRow, error)
	MarkSearchEventDelivered(ctx context.Context, id int64) error
	RescheduleSearchEvent(ctx context.Context, arg sqlcgen.RescheduleSearchEventParams) error
	DeadLetterSearchEvent(ctx context.Context, arg sqlcgen.DeadLetterSearchEventParams) error
	ReleaseSearchEvents(ctx context.Context, ids []int64) error
	SearchOutboxHead(ctx context.Context) ([]sqlcgen.SearchOutboxHeadRow, error)
}

// Sender delivers a batched envelope to the search service. searchclient.Client
// satisfies it. A returned error fails the whole request (see holdsAfter for
// which ones hold the queue); per-event problems ride EventBatchResult.Failed on
// a nil error.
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

	heldMu     sync.Mutex
	heldLogged time.Time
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
// Requests go out in id order and the drain STOPS at the first failure that
// holds the queue (holdsAfter -- a transport failure, not a 4xx): the failed
// rows now back off, and sending the requests after them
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
		d.reportHeld(ctx)
		return 0, nil
	}

	delivered := 0
	var firstErr error
	chunks := chunkByPayload(rows, maxRequestPayloadBytes)
	for i, chunk := range chunks {
		n, sendErr, held := d.sendChunk(ctx, chunk)
		delivered += n
		if sendErr != nil && firstErr == nil {
			firstErr = sendErr
		}
		if held {
			d.release(ctx, chunks[i+1:])
			return delivered, firstErr
		}
	}
	return delivered, firstErr
}

// holdsAfter reports whether rows whose whole request failed with err must hold
// every later event behind them (see the ClaimDueSearchEvents query).
//
// They do NOT hold only when the receiver refused THIS PAYLOAD -- a status in
// payloadRejections (a lone reconcile.page over the body limit answered 413, a
// framing 400) or a row that cannot even be encoded. Those are deterministic;
// holding the queue behind one would stop every upload being indexed and every
// video.suppress being delivered until it dead-lettered, hours later -- and a
// daily reconcile carrying the same bad page would repeat that daily.
//
// EVERYTHING else holds, because nothing behind these rows has been applied
// either and letting later events go first is the #267 overtake: a network
// error, a timeout, a 5xx, an open circuit breaker, a shutdown -- and every
// other 4xx. 408/429 mean "later". 401/403 are an HMAC clock skew or a secret
// or allowlist mid-rotation; 404/421/425 are a proxy during a search rollout.
// All transient, none a verdict on the payload.
func holdsAfter(err error) bool {
	var status interface{ HTTPStatus() int }
	if errors.As(err, &status) {
		return !payloadRejections[status.HTTPStatus()]
	}
	var marshalErr *json.MarshalerError
	var syntaxErr *json.SyntaxError
	if errors.As(err, &marshalErr) || errors.As(err, &syntaxErr) {
		return false
	}
	return true
}

// payloadRejections are the statuses that judge the request BODY, and so will
// come back the same on every retry. See holdsAfter.
var payloadRejections = map[int]bool{
	http.StatusBadRequest:                  true, // 400
	http.StatusRequestEntityTooLarge:       true, // 413
	http.StatusRequestURITooLong:           true, // 414
	http.StatusUnsupportedMediaType:        true, // 415
	http.StatusUnprocessableEntity:         true, // 422
	http.StatusRequestHeaderFieldsTooLarge: true, // 431
}

// detached is ctx without its cancellation, bounded by bookkeepingTimeout.
// Outcome writes run under it: when a shutdown cancels the drain mid-request,
// writing the outcome with the cancelled ctx silently fails, and the rows sit
// out their whole lease holding the queue on every deploy.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), bookkeepingTimeout)
}

// reportHeld logs, at most once per heldLogInterval, when an empty claim is
// explained by a pending head that is backing off. Without it a held queue is
// invisible: the drain returns 0, nothing errors, and only the pending depth
// gauge creeps up.
func (d *Drainer) reportHeld(ctx context.Context) {
	d.heldMu.Lock()
	if time.Since(d.heldLogged) < heldLogInterval {
		d.heldMu.Unlock()
		return
	}
	d.heldMu.Unlock()
	head, err := d.repo.SearchOutboxHead(ctx)
	if err != nil || len(head) == 0 || !head[0].HoldsOrder || !head[0].NextAttemptAt.After(time.Now()) {
		return
	}
	d.heldMu.Lock()
	d.heldLogged = time.Now()
	d.heldMu.Unlock()
	h := head[0]
	d.logger.WarnContext(ctx, "search outbox held: later events wait for an earlier one to be delivered",
		"head_id", h.ID, "event_type", h.EventType, "attempts", h.Attempts,
		"next_attempt_at", h.NextAttemptAt, "pending", h.Pending)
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
	ctx, cancel := detached(ctx)
	defer cancel()
	if err := d.repo.ReleaseSearchEvents(ctx, ids); err != nil {
		d.logger.WarnContext(ctx, "search event lease release failed", "rows", len(ids), "error", err)
	}
}

// sendChunk delivers one payload-bounded group and records each row's outcome.
// held reports that the request failed in a way that holds the queue, so the
// caller must not send anything after it.
func (d *Drainer) sendChunk(ctx context.Context, rows []sqlcgen.ClaimDueSearchEventsRow) (delivered int, err error, held bool) {
	batch := EventBatch{Events: make([]Envelope, 0, len(rows))}
	for _, r := range rows {
		batch.Events = append(batch.Events, envelopeFromRow(r))
	}

	result, sendErr := d.sender.SendEvents(ctx, batch)
	if sendErr != nil {
		if ctx.Err() != nil {
			// Shutdown, not a failure of these rows: hand the leases back
			// without spending an attempt. They are still first in line.
			d.release(ctx, [][]sqlcgen.ClaimDueSearchEventsRow{rows})
			return 0, sendErr, true
		}
		hold := holdsAfter(sendErr)
		msg := sendErr.Error()
		for _, r := range rows {
			d.recordFailure(ctx, r, msg, hold)
		}
		return 0, sendErr, hold
	}

	failed := make(map[uuid.UUID]FailedEvent, len(result.Failed))
	for _, f := range result.Failed {
		failed[f.EventID] = f
	}
	for _, r := range rows {
		if f, bad := failed[r.EventID]; bad {
			// Rejected individually: the receiver applied the rest of this
			// request regardless, and holding the queue behind a deterministic
			// rejection would stall every later event until it dead-letters.
			d.recordFailure(ctx, r, f.Code+": "+f.Message, false)
			continue
		}
		if err := d.markDelivered(ctx, r.ID); err != nil {
			d.logger.WarnContext(ctx, "search event mark-delivered failed", "id", r.ID, "error", err)
			continue
		}
		delivered++
	}
	return delivered, nil, false
}

// markDelivered records a delivery on the detached context: the receiver has
// applied the event, so a shutdown landing now must not leave the row to be
// re-sent after its lease, holding the queue meanwhile.
func (d *Drainer) markDelivered(ctx context.Context, id int64) error {
	ctx, cancel := detached(ctx)
	defer cancel()
	return d.repo.MarkSearchEventDelivered(ctx, id)
}

func envelopeFromRow(r sqlcgen.ClaimDueSearchEventsRow) Envelope {
	return Envelope{EventID: r.EventID, Type: r.EventType, OccurredAt: r.CreatedAt,
		SchemaVersion: SchemaVersion, Payload: r.Payload}
}

// chunkByPayload splits rows into groups whose encoded request stays under
// budget. A single row larger than the budget is sent alone: it cannot be split
// here, and sending it is strictly better than never attempting it — if the
// receiver rejects it (413), that row retries and dead-letters on its own
// without holding the queue (see holdsAfter) instead of taking a whole batch of
// unrelated events down with it, which is what used to happen.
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
	ctx, cancel := detached(ctx)
	defer cancel()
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
	if err := d.repo.RescheduleSearchEvent(ctx, sqlcgen.RescheduleSearchEventParams{
		ID:            row.ID,
		NextAttemptAt: time.Now().UTC().Add(drainBackoff(attempts)),
		LastError:     msg,
		HoldsOrder:    holdsOrder,
	}); err != nil {
		d.logger.WarnContext(ctx, "search event reschedule failed", "id", row.ID, "error", err)
	}
}

// drainBackoff is drainBaseBackoff * 2^(attempts-1), capped at maxDrainBackoff.
func drainBackoff(attempts int) time.Duration {
	return retry.Backoff(attempts, drainBaseBackoff, maxDrainBackoff)
}
